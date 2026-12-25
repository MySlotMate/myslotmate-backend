// encrypt-account-numbers rewrites the bank account numbers that were saved
// before encryption existed. Run it once, after BOTH backends are on the
// version that can decrypt and have PAYOUT_ENCRYPTION_KEY set — see
// docs/payout-account-encryption.md for the order.
//
// Run from the backend root (needs DATABASE_URL and PAYOUT_ENCRYPTION_KEY):
//
//	go run ./cmd/encrypt-account-numbers          # check only, writes nothing
//	go run ./cmd/encrypt-account-numbers -apply   # write it
//
// It is one transaction: all rows or none. Running it again changes nothing.
// It prints counts and row ids, never an account number.
package main

import (
	"context"
	"database/sql"
	"errors"
	"flag"
	"fmt"
	"log"
	"net/url"
	"time"

	"myslotmate-backend/internal/config"
	"myslotmate-backend/internal/db"
	"myslotmate-backend/internal/lib/payout"
)

func main() {
	apply := flag.Bool("apply", false, "write the encrypted values (default: check only)")
	flag.Parse()

	cfg, err := config.Load() // reads .env too
	if err != nil {
		log.Fatalf("load config: %v", err)
	}
	if cfg.Database.URL == "" {
		log.Fatal("DATABASE_URL is not set")
	}
	accounts, err := payout.NewAccountCipher(cfg.Cashfree.AccountEncryptionKey)
	if err != nil {
		log.Fatal(err)
	}
	// Say which database this is, without the password.
	if u, err := url.Parse(cfg.Database.URL); err == nil {
		log.Printf("database: %s%s", u.Host, u.Path)
	}

	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Minute)
	defer cancel()
	sqlDB, err := db.OpenWithContext(ctx, cfg.Database.URL)
	if err != nil {
		log.Fatalf("db connection failed: %v", err)
	}
	defer sqlDB.Close()

	res, err := encryptAll(ctx, sqlDB, accounts, *apply)
	if err != nil {
		log.Fatalf("nothing was changed: %v", err)
	}
	log.Printf("already encrypted: %d, plain: %d", res.already, res.plain)
	switch {
	case *apply:
		log.Printf("done: encrypted %d rows", res.plain)
	case res.plain > 0:
		log.Print("check only, nothing written. Run again with -apply to encrypt the plain rows")
	default:
		log.Print("nothing to do")
	}
}

type result struct{ already, plain int }

// encryptAll encrypts every plain account number in one transaction. Any row
// that already is encrypted must open with this key: if one does not, the key
// is not the one the backends use, and nothing is written.
func encryptAll(ctx context.Context, sqlDB *sql.DB, accounts *payout.AccountCipher, apply bool) (result, error) {
	var res result
	if !accounts.HasKey() {
		return res, payout.ErrNoAccountKey
	}
	tx, err := sqlDB.BeginTx(ctx, nil)
	if err != nil {
		return res, err
	}
	defer func() { _ = tx.Rollback() }() // no-op after Commit

	query := `SELECT id, account_number_encrypted FROM payout_methods
		WHERE COALESCE(account_number_encrypted, '') <> '' ORDER BY id`
	if apply {
		query += ` FOR UPDATE`
	}
	rows, err := tx.QueryContext(ctx, query)
	if err != nil {
		return res, err
	}
	defer rows.Close()
	plain := map[string]string{}
	for rows.Next() {
		var id, stored string
		if err := rows.Scan(&id, &stored); err != nil {
			return res, err
		}
		if !payout.IsEncryptedAccount(stored) {
			plain[id] = stored
			continue
		}
		if _, err := accounts.Decrypt(stored); err != nil {
			return res, fmt.Errorf("row %s: %w", id, err)
		}
		res.already++
	}
	if err := rows.Err(); err != nil {
		return res, err
	}
	res.plain = len(plain)

	for id, number := range plain {
		sealed, err := accounts.Encrypt(number)
		if err != nil {
			return res, err
		}
		if back, err := accounts.Decrypt(sealed); err != nil || back != number {
			return res, fmt.Errorf("row %s: %w", id, errors.New("encrypted value did not read back"))
		}
		if !apply {
			continue
		}
		if _, err := tx.ExecContext(ctx,
			`UPDATE payout_methods SET account_number_encrypted = $1 WHERE id = $2`, sealed, id); err != nil {
			return res, fmt.Errorf("row %s: %w", id, err)
		}
	}
	if !apply {
		return res, nil
	}
	return res, tx.Commit()
}
