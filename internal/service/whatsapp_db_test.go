package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"myslotmate-backend/internal/lib/notification"
	"myslotmate-backend/internal/models"
	"myslotmate-backend/internal/repository"

	"github.com/google/uuid"
)

// ticketNotifier stands in for Kapso; every other method would panic.
type ticketNotifier struct {
	notification.NotificationService
	sent map[uuid.UUID]int
	err  error
}

func (n *ticketNotifier) GetKapsoClient() *notification.KapsoClient {
	return notification.NewKapsoClient("k", "1")
}

func (n *ticketNotifier) SendBookingConfirmationWhatsappWithPDF(_ context.Context, b *models.Booking, _ *models.User, _ *models.Event, _ string, pdf []byte) error {
	if string(pdf[:5]) != "%PDF-" {
		return errors.New("not a PDF")
	}
	n.sent[b.ID]++
	return n.err
}

// WhatsApp bookkeeping against a real Postgres (skipped unless TEST_DATABASE_URL is set).
func TestWhatsappTicketsAndReminders(t *testing.T) {
	f := upiBooking(t, 50)
	ctx := context.Background()
	repo := repository.NewBookingRepository(f.db)
	msgs := repository.NewWhatsappMessageRepository(f.db)
	n := &ticketNotifier{sent: map[uuid.UUID]int{}}
	f.svc.notificationService = n

	// book adds a confirmed booking made 10 minutes ago; the update trigger would
	// move updated_at, so it is set at insert.
	book := func(source string, startsIn time.Duration, phone string) uuid.UUID {
		id, guest := uuid.New(), f.guest()
		if phone != "" {
			mustExec(t, f.db, `INSERT INTO attendee_profiles (user_id, whatsapp_number) VALUES ($1, $2)`, guest, phone)
		}
		mustExec(t, f.db, `INSERT INTO bookings (id, event_id, user_id, occurrence_date, quantity, status, idempotency_key, source, created_at, updated_at)
			VALUES ($1, $2, $3, now() + make_interval(secs => $4), 1, 'confirmed', $5, $6, now() - interval '10 minutes', now() - interval '10 minutes')`,
			id, f.eventID, guest, startsIn.Seconds(), id.String(), source)
		return id
	}
	flag := func(id uuid.UUID, col string) (v bool) {
		t.Helper()
		if err := f.db.QueryRow(`SELECT `+col+` FROM bookings WHERE id = $1`, id).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}
	sweep := func() {
		t.Helper()
		if _, err := f.svc.SendMissedTickets(ctx); err != nil {
			t.Fatal(err)
		}
	}
	age := func(id uuid.UUID) { // pretend 10 minutes passed since the last change
		t.Helper()
		mustExec(t, f.db, `ALTER TABLE bookings DISABLE TRIGGER bookings_updated_at`)
		mustExec(t, f.db, `UPDATE bookings SET updated_at = now() - interval '10 minutes' WHERE id = $1`, id)
		mustExec(t, f.db, `ALTER TABLE bookings ENABLE TRIGGER bookings_updated_at`)
	}

	// Tickets: only guest bookings for upcoming sessions, once, on the attendee form's number.
	missed := book("online", 48*time.Hour, "9876543210")
	noPhone := book("online", 48*time.Hour, "")
	walkIn := book("walk_in", 48*time.Hour, "9876543211")
	past := book("online", -time.Hour, "9876543212")
	sweep()
	sweep()
	if n.sent[missed] != 1 || n.sent[noPhone]+n.sent[walkIn]+n.sent[past] != 0 {
		t.Fatalf("wrong tickets sent: %v", n.sent)
	}

	// WhatsApp refuses it later: the flag clears once and the ticket goes again.
	if err := msgs.RecordSend(ctx, "wamid."+missed.String(), "ticket", missed, nil); err != nil {
		t.Fatal(err)
	}
	if kind, err := msgs.MarkFailed(ctx, "wamid."+missed.String(), 131026, "Undeliverable"); err != nil || kind != "ticket" {
		t.Fatalf("mark failed: %q %v", kind, err)
	}
	if flag(missed, "notification_sent_whatsapp") {
		t.Fatal("a failed ticket still counts as sent")
	}
	age(missed)
	sweep()
	if n.sent[missed] != 2 {
		t.Fatalf("failed ticket not retried: %d", n.sent[missed])
	}
	if kind, _ := msgs.MarkFailed(ctx, "wamid."+missed.String(), 131026, "Undeliverable"); kind != "" || !flag(missed, "notification_sent_whatsapp") {
		t.Fatal("a repeated webhook cleared the flag again")
	}

	// A copy that arrived outweighs another that failed.
	if err := msgs.RecordSend(ctx, "ok."+missed.String(), "ticket", missed, nil); err != nil {
		t.Fatal(err)
	}
	if err := msgs.MarkStatus(ctx, "ok."+missed.String(), "delivered"); err != nil {
		t.Fatal(err)
	}
	_ = msgs.RecordSend(ctx, "late."+missed.String(), "ticket", missed, nil)
	if _, err := msgs.MarkFailed(ctx, "late."+missed.String(), 1, "x"); err != nil || !flag(missed, "notification_sent_whatsapp") {
		t.Fatalf("delivered ticket marked unsent (%v)", err)
	}

	// Three refusals end the retries; a timeout ends them at once.
	bad := book("online", 48*time.Hour, "9876543213")
	n.err = errors.New("refused")
	for range 5 {
		sweep()
		_ = msgs.RecordSend(ctx, "", "ticket", bad, n.err)
		age(bad)
	}
	if n.sent[bad] != 3 {
		t.Fatalf("want 3 tries, got %d", n.sent[bad])
	}
	slow := book("online", 48*time.Hour, "9876543214")
	n.err = notification.ErrMaybeSent
	sweep()
	age(slow)
	sweep()
	if n.sent[slow] != 1 {
		t.Fatalf("a ticket that may have been sent went out again: %d", n.sent[slow])
	}

	// Reminders go by the booked session, not the event's first date (30 days
	// away here), soonest first, and one server claims each.
	later, soon := book("online", 60*time.Minute, ""), book("online", 20*time.Minute, "")
	list, err := repo.ListPendingReminderNotifications(ctx, 90*time.Minute, 500)
	if err != nil {
		t.Fatal(err)
	}
	var got []uuid.UUID
	for _, b := range list {
		switch b.ID {
		case later, soon:
			got = append(got, b.ID)
		case missed, past, walkIn:
			t.Fatal("reminder listed for a session outside the window")
		}
	}
	if len(got) != 2 || got[0] != soon {
		t.Fatalf("want soon then later, got %v", got)
	}
	for i, want := range []bool{true, false} {
		if ok, err := repo.ClaimWhatsappReminder(ctx, soon); err != nil || ok != want {
			t.Fatalf("claim %d: %v %v", i, ok, err)
		}
	}
}

func TestRenderTicketPDF(t *testing.T) {
	loc := "Uzan Bazar, Guwahati"
	b := &models.Booking{ID: uuid.New(), Quantity: 2, OccurrenceDate: time.Date(2026, 12, 28, 5, 30, 0, 0, time.UTC)}
	for _, title := range []string{"Pottery for Beginners", "মাটিৰ কাম 🎨 – café"} {
		pdf, err := renderTicketPDF(b, &models.Event{ID: uuid.New(), Title: title, Location: &loc}, "Asha")
		if err != nil || len(pdf) < 1000 {
			t.Fatalf("%q: %d bytes, %v", title, len(pdf), err)
		}
	}
}
