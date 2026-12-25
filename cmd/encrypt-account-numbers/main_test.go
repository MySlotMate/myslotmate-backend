package main

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"testing"

	"myslotmate-backend/internal/db"
	"myslotmate-backend/internal/lib/payout"
)

const (
	key      = "BwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwcHBwc="
	wrongKey = "CAgICAgICAgICAgICAgICAgICAgICAgICAgICAgICAg="
	number   = "000123456789"
)

func cipherFor(t *testing.T, k string) *payout.AccountCipher {
	t.Helper()
	c, err := payout.NewAccountCipher(k)
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func TestEncryptAll_NeedsKey(t *testing.T) {
	if _, err := encryptAll(context.Background(), nil, cipherFor(t, ""), true); !errors.Is(err, payout.ErrNoAccountKey) {
		t.Fatal(err)
	}
}

// Against a real Postgres (skipped unless TEST_DATABASE_URL is set). It works in
// a temporary table of the same name, so real payout_methods rows are never seen.
func TestEncryptAll(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	ctx := context.Background()
	conn, err := db.OpenWithContext(ctx, url)
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	conn.SetMaxOpenConns(1) // the temporary table belongs to one connection
	good := cipherFor(t, key)
	sealed, _ := good.Encrypt(number)
	if _, err := conn.Exec(`CREATE TEMP TABLE payout_methods (id uuid DEFAULT gen_random_uuid(), account_number_encrypted text)`); err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Exec(`INSERT INTO payout_methods (account_number_encrypted) VALUES ($1), ($1), ($2), (NULL), ('')`, number, sealed); err != nil {
		t.Fatal(err)
	}

	res, err := encryptAll(ctx, conn, good, false)
	if err != nil || res != (result{already: 1, plain: 2}) || countPlain(t, conn) != 2 {
		t.Fatalf("check only: %+v, %v, plain left %d", res, err, countPlain(t, conn))
	}
	if _, err := encryptAll(ctx, conn, cipherFor(t, wrongKey), true); !errors.Is(err, payout.ErrAccountDecrypt) || countPlain(t, conn) != 2 {
		t.Fatalf("wrong key must change nothing: %v", err)
	}
	if res, err := encryptAll(ctx, conn, good, true); err != nil || res.plain != 2 || countPlain(t, conn) != 0 {
		t.Fatalf("apply: %+v, %v", res, err)
	}
	rows, err := conn.Query(`SELECT account_number_encrypted FROM payout_methods WHERE account_number_encrypted <> ''`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for rows.Next() {
		var stored string
		if err := rows.Scan(&stored); err != nil {
			t.Fatal(err)
		}
		if got, err := good.Decrypt(stored); err != nil || got != number {
			t.Fatalf("row reads back %q, %v", got, err)
		}
		n++
	}
	if n != 3 {
		t.Fatalf("%d rows, want 3", n)
	}
	if res, err := encryptAll(ctx, conn, good, true); err != nil || res != (result{already: 3}) {
		t.Fatalf("second run: %+v, %v", res, err)
	}
}

func countPlain(t *testing.T, conn *sql.DB) (n int) {
	t.Helper()
	if err := conn.QueryRow(`SELECT count(*) FROM payout_methods WHERE account_number_encrypted <> '' AND account_number_encrypted NOT LIKE 'enc:%'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}
