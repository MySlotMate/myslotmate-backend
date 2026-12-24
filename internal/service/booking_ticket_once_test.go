package service

import (
	"context"
	"errors"
	"testing"

	"github.com/google/uuid"
)

type fakeClaimer struct{ sent bool }

func (f *fakeClaimer) ClaimWhatsappNotification(context.Context, uuid.UUID) (bool, error) {
	if f.sent {
		return false, nil
	}
	f.sent = true
	return true, nil
}

func (f *fakeClaimer) ReleaseWhatsappNotification(context.Context, uuid.UUID) error {
	f.sent = false
	return nil
}

func TestSendTicketOnce(t *testing.T) {
	repo, calls := &fakeClaimer{}, 0
	fail := errors.New("kapso down")
	result := fail
	send := func(context.Context) error { calls++; return result }

	if err := sendTicketOnce(context.Background(), repo, uuid.New(), send); !errors.Is(err, fail) {
		t.Fatalf("want send error, got %v", err)
	}
	result = nil
	for range 3 {
		if err := sendTicketOnce(context.Background(), repo, uuid.New(), send); err != nil {
			t.Fatal(err)
		}
	}
	if calls != 2 {
		t.Fatalf("want 1 failed + 1 successful send, got %d calls", calls)
	}
}
