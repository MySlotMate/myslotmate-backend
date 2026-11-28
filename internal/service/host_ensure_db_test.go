package service

import (
	"context"
	"database/sql"
	"os"
	"sync"
	"testing"

	"github.com/google/uuid"
	_ "github.com/lib/pq"

	"myslotmate-backend/internal/models"
	"myslotmate-backend/internal/repository"
)

// EnsureHost against a real Postgres: the minimal row must satisfy every
// hosts constraint, and two racing calls must end with one row. Skipped
// unless TEST_DATABASE_URL points at a migrated database.
func TestEnsureHost_DB(t *testing.T) {
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	db, err := sql.Open("postgres", url)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	ctx := context.Background()
	uid := uuid.New()
	if _, err := db.ExecContext(ctx, `INSERT INTO users (id, auth_uid, name, phn_number, email, city)
		VALUES ($1, $2, 'Asha Rani Das', '', $3, 'Guwahati')`, uid, "test-"+uid.String(), uid.String()+"@example.test"); err != nil {
		t.Fatal(err)
	}
	defer db.ExecContext(ctx, `DELETE FROM users WHERE id = $1`, uid)

	users, hosts := repository.NewUserRepository(db), repository.NewHostRepository(db)
	var wg sync.WaitGroup
	got := make([]*models.Host, 2)
	errs := make([]error, 2)
	for i := range got {
		wg.Add(1)
		go func(i int) { defer wg.Done(); got[i], errs[i] = EnsureHost(ctx, users, hosts, uid) }(i)
	}
	wg.Wait()
	for i := range got {
		if errs[i] != nil || got[i] == nil {
			t.Fatalf("call %d: %v", i, errs[i])
		}
	}
	if got[0].ID != got[1].ID {
		t.Fatalf("racing calls made two hosts: %s, %s", got[0].ID, got[1].ID)
	}
	h := got[0]
	if h.ApplicationStatus != models.HostApplicationDraft || h.FirstName != "Asha" || h.LastName != "Rani Das" || h.City != "Guwahati" || h.Slug == "" {
		t.Fatalf("unexpected host: %+v", h)
	}
	var accounts int
	db.QueryRowContext(ctx, `SELECT count(*) FROM hosts WHERE user_id = $1 AND account_id IS NOT NULL`, uid).Scan(&accounts)
	if accounts != 1 {
		t.Fatalf("host account not created by trigger")
	}
}
