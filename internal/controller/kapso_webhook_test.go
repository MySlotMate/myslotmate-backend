package controller

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"myslotmate-backend/internal/models"

	"github.com/google/uuid"
)

type fakeWhatsappRepo struct{ calls []string }

func (f *fakeWhatsappRepo) RecordSend(context.Context, string, string, uuid.UUID, error) error {
	return nil
}
func (f *fakeWhatsappRepo) MarkFailed(_ context.Context, id string, code int, title string) (string, error) {
	f.calls = append(f.calls, fmt.Sprintf("failed %s %d %s", id, code, title))
	return "ticket", nil
}
func (f *fakeWhatsappRepo) MarkStatus(_ context.Context, id, status string) error {
	f.calls = append(f.calls, status+" "+id)
	return nil
}

func TestKapsoWebhook(t *testing.T) {
	// The failed example from Kapso's docs, shortened.
	failed := `{"message":{"id":"wamid.789","kapso":{"direction":"outbound","status":"failed","statuses":[
		{"id":"wamid.789","status":"sent"},
		{"id":"wamid.789","status":"failed","errors":[{"code":131047,"title":"Re-engagement message","message":"More than 24 hours"}]}]}}}`
	delivered := `{"message":{"id":"wamid.1","kapso":{"direction":"outbound","status":"delivered"}}}`
	sign := func(body string) string {
		m := hmac.New(sha256.New, []byte("s3cret"))
		m.Write([]byte(body))
		return hex.EncodeToString(m.Sum(nil))
	}
	for _, tc := range []struct {
		name, secret, body, sig string
		code                    int
		call                    string
	}{
		{"failed", "s3cret", failed, sign(failed), 200, "failed wamid.789 131047 Re-engagement message"},
		{"delivered", "s3cret", delivered, sign(delivered), 200, "delivered wamid.1"},
		{"bad signature", "s3cret", failed, sign("other"), 401, ""},
		{"no signature", "s3cret", failed, "", 401, ""},
		{"no secret set", "", failed, sign(failed), 503, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := &fakeWhatsappRepo{}
			c := (&WebhookController{}).WithKapso(repo, tc.secret)
			r := httptest.NewRequest(http.MethodPost, "/webhooks/kapso", strings.NewReader(tc.body))
			r.Header.Set("X-Webhook-Signature", tc.sig)
			w := httptest.NewRecorder()
			c.HandleKapsoWebhook(w, r)
			if w.Code != tc.code || strings.Join(repo.calls, ";") != tc.call {
				t.Fatalf("got %d %q, want %d %q", w.Code, repo.calls, tc.code, tc.call)
			}
		})
	}
}

func TestBulkNotifyTargets(t *testing.T) {
	now := time.Now()
	asha, ravi := uuid.New(), uuid.New()
	mk := func(u uuid.UUID, in time.Duration, st models.BookingStatus) *models.Booking {
		return &models.Booking{UserID: u, OccurrenceDate: now.Add(in), Status: st}
	}
	all := []*models.Booking{
		mk(asha, -48*time.Hour, models.BookingStatusConfirmed),
		mk(asha, time.Hour, models.BookingStatusConfirmed),
		mk(asha, 24*time.Hour, models.BookingStatusConfirmed),
		mk(ravi, time.Hour, models.BookingStatusCancelled),
		mk(ravi, time.Hour, models.BookingStatusPending),
	}
	if n := len(bulkNotifyTargets(all, true, now)); n != 2 {
		t.Errorf("announcement: want each guest once (2), got %d", n)
	}
	if n := len(bulkNotifyTargets(all, false, now)); n != 3 {
		t.Errorf("reminder: want 3 upcoming sessions, got %d", n)
	}
}
