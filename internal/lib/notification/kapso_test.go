package notification

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"myslotmate-backend/internal/config"

	"github.com/google/uuid"
)

// fakeKapso records the messages it is sent and answers with reply.
func fakeKapso(t *testing.T, reply func(msg map[string]any, w http.ResponseWriter)) (*TwilioNotificationService, *[]map[string]any, *[]SendResult) {
	t.Helper()
	var msgs []map[string]any
	var results []SendResult
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		var m map[string]any
		_ = json.NewDecoder(r.Body).Decode(&m)
		msgs = append(msgs, m)
		reply(m, w)
	}))
	t.Cleanup(srv.Close)
	c := NewKapsoClient("k", "1")
	c.baseURL = srv.URL
	c.httpClient.Timeout = 200 * time.Millisecond
	c.OnResult = func(_ context.Context, r SendResult) { results = append(results, r) }
	return &TwilioNotificationService{kapsoClient: c, kapsoCfg: &config.KapsoConfig{AnnouncementTemplateName: "event_announcement", AnnouncementTemplateLang: "en_US"}}, &msgs, &results
}

func TestAnnouncementUsesTemplateFirst(t *testing.T) {
	s, msgs, results := fakeKapso(t, func(_ map[string]any, w http.ResponseWriter) {
		_, _ = w.Write([]byte(`{"messages":[{"id":"wamid.1"}]}`))
	})
	if err := s.SendAnnouncementWhatsapp(context.Background(), "9876543210", "", "Jam", "Line one\n\nLine    two"); err != nil {
		t.Fatal(err)
	}
	if len(*msgs) != 1 || (*msgs)[0]["type"] != "template" {
		t.Fatalf("want one template message, got %v", *msgs)
	}
	body, _ := json.Marshal((*msgs)[0])
	// WhatsApp refuses empty values and line breaks inside a template variable.
	for _, want := range []string{`"text":"there"`, `"text":"Line one Line two"`} {
		if !strings.Contains(string(body), want) {
			t.Errorf("missing %s in %s", want, body)
		}
	}
	if (*results)[0].MessageID != "wamid.1" {
		t.Errorf("message id not reported: %+v", (*results)[0])
	}
}

func TestRefusedTemplateFallsBackToText(t *testing.T) {
	s, msgs, _ := fakeKapso(t, func(m map[string]any, w http.ResponseWriter) {
		if m["type"] == "template" {
			w.WriteHeader(http.StatusNotFound)
			return
		}
		_, _ = w.Write([]byte(`{"messages":[{"id":"wamid.2"}]}`))
	})
	if err := s.SendAnnouncementWhatsapp(context.Background(), "9876543210", "Asha", "Jam", "Hi"); err != nil {
		t.Fatal(err)
	}
	if len(*msgs) != 2 || (*msgs)[1]["type"] != "text" {
		t.Fatalf("want template then text, got %v", *msgs)
	}
}

// Kapso may have taken a message it never answered for: don't send another.
func TestTimeoutSendsNothingElse(t *testing.T) {
	s, msgs, results := fakeKapso(t, func(map[string]any, http.ResponseWriter) { time.Sleep(400 * time.Millisecond) })
	ctx := forBooking(context.Background(), "ticket", uuid.New())
	err := s.SendAnnouncementWhatsapp(ctx, "9876543210", "Asha", "Jam", "Hi")
	if !errors.Is(err, ErrMaybeSent) {
		t.Fatalf("want ErrMaybeSent, got %v", err)
	}
	if len(*msgs) != 1 {
		t.Fatalf("want 1 message, got %d", len(*msgs))
	}
	if r := (*results)[0]; r.Kind != "ticket" || r.BookingID == uuid.Nil || r.Err == nil {
		t.Errorf("result not tied to the booking: %+v", r)
	}
}
