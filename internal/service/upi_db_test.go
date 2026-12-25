package service

import (
	"context"
	"testing"

	"myslotmate-backend/internal/lib/messagecentral"
	"myslotmate-backend/internal/models"
	"myslotmate-backend/internal/repository"

	"github.com/google/uuid"
)

func upiFixture(t *testing.T) (*boostFixture, *UPIService) {
	f := boostDB(t)
	mustExec(t, f.db, `UPDATE users SET phn_number = $2, is_phone_verified = true WHERE id = $1`, f.userID, "+919"+uniqueDigits(f.userID))
	return f, NewUPIService(f.db, repository.NewUserRepository(f.db), repository.NewHostRepository(f.db), messagecentral.NewClient("mock", ""), "secret")
}

func uniqueDigits(id uuid.UUID) string {
	b := make([]byte, 9)
	for i := range b {
		b[i] = '0' + id[i]%10
	}
	return string(b)
}

// Against a real Postgres (skipped unless TEST_DATABASE_URL is set).
func TestUPISaveNeedsCodeToChange(t *testing.T) {
	f, s := upiFixture(t)
	ctx := context.Background()

	for _, bad := range []string{"", "asha", "asha@gmail.com", "a b@okaxis", "asha@"} {
		if _, err := s.Save(ctx, f.userID, UPIUpdate{UPIID: bad, PayeeName: "Asha"}); proCode(err) != "invalid_upi_id" {
			t.Fatalf("%q: got %v", bad, err)
		}
	}
	st, err := s.Save(ctx, f.userID, UPIUpdate{UPIID: " Asha.K@OKaxis ", PayeeName: " Asha   K "})
	if err != nil || *st.UPIID != "asha.k@okaxis" || *st.PayeeName != "Asha K" {
		t.Fatalf("first save: %+v %v", st, err)
	}
	change := UPIUpdate{UPIID: "other@okaxis", PayeeName: "Asha K"}
	if _, err := s.Save(ctx, f.userID, change); proCode(err) != "code_required" {
		t.Fatalf("change without code: %v", err)
	}
	change.SessionID, err = s.SendCode(ctx, f.userID)
	if err != nil {
		t.Fatal(err)
	}
	change.OTP = "000000"
	if _, err := s.Save(ctx, f.userID, change); proCode(err) != "wrong_code" {
		t.Fatalf("wrong code: %v", err)
	}
	// A code sent to another phone can't change this host's account.
	good := change.SessionID
	change.SessionID, change.OTP = sealOTPSession("secret", "mock-session-id-+919999999999", "+919999999999"), "123456"
	if _, err := s.Save(ctx, f.userID, change); proCode(err) != "wrong_code" {
		t.Fatalf("someone else's code: %v", err)
	}
	change.SessionID = good
	if st, err = s.Save(ctx, f.userID, change); err != nil || *st.UPIID != "other@okaxis" {
		t.Fatalf("change with code: %+v %v", st, err)
	}

	mustExec(t, f.db, `UPDATE hosts SET application_status = 'pending' WHERE id = $1`, f.hostID)
	if _, err := s.Status(ctx, f.userID); proCode(err) != "not_verified" {
		t.Fatalf("unverified host: %v", err)
	}
}

func TestUPIEventRules(t *testing.T) {
	f, s := upiFixture(t)
	ctx := context.Background()
	events := repository.NewEventRepository(f.db)
	evt, err := events.GetByID(ctx, f.eventID)
	if err != nil {
		t.Fatal(err)
	}
	if evt.PaymentMode != models.PaymentModePlatform {
		t.Fatalf("existing event mode %q", evt.PaymentMode)
	}
	with := func(e models.Event, mut func(*models.Event)) *models.Event { mut(&e); return &e }
	upi := func(e *models.Event) { e.PaymentMode = models.PaymentModeUPI }
	want := func(label, code string, err error) {
		t.Helper()
		if code == "" && err != nil || code != "" && proCode(err) != code {
			t.Fatalf("%s: want %q, got %v", label, code, err)
		}
	}

	direct := with(*evt, upi)
	want("no UPI ID", "upi_not_set_up", s.checkEvent(ctx, evt, direct, f.hostID))
	if _, err := s.Save(ctx, f.userID, UPIUpdate{UPIID: "asha@okaxis", PayeeName: "Asha"}); err != nil {
		t.Fatal(err)
	}
	want("co-host", "owner_only", s.checkEvent(ctx, evt, direct, uuid.New()))
	want("free try", "", s.checkEvent(ctx, evt, direct, f.hostID))
	repeating := with(*direct, func(e *models.Event) { e.ScheduleType = models.ScheduleTypeRecurring })
	want("repeating free try", "pro_required", s.checkEvent(ctx, evt, repeating, f.hostID))
	price := int64(100)
	want("pass", "upi_no_pass", s.checkEvent(ctx, evt, with(*direct, func(e *models.Event) { e.MonthlyPassPriceCents = &price }), f.hostID))

	if err := events.Update(ctx, direct); err != nil {
		t.Fatal(err)
	}
	if got, _ := events.GetByID(ctx, f.eventID); got.PaymentMode != models.PaymentModeUPI {
		t.Fatalf("not saved: %q", got.PaymentMode)
	}
	want("ordinary edit", "", s.checkEvent(ctx, direct, direct, f.hostID))
	want("stretching the free try", "pro_required", s.checkEvent(ctx, direct, repeating, f.hostID))
	second := with(*direct, func(e *models.Event) { e.ID = uuid.New() })
	want("second event", "pro_required", s.checkEvent(ctx, nil, second, f.hostID))
	mustExec(t, f.db, `INSERT INTO host_pro (host_id, plan, active_until) VALUES ($1, 'monthly', now() + interval '1 day')`, f.hostID)
	want("second event on Pro", "", s.checkEvent(ctx, nil, second, f.hostID))

	guest, _, _ := f.newHost(t, false)
	mustExec(t, f.db, `INSERT INTO bookings (id, user_id, event_id, quantity, status, idempotency_key, occurrence_date) VALUES ($1, $2, $3, 1, 'confirmed', $4, now())`,
		uuid.New(), guest, f.eventID, uuid.NewString())
	want("booked", "event_booked", s.checkEvent(ctx, direct, evt, f.hostID))
	want("booked, ordinary edit", "", s.checkEvent(ctx, direct, direct, f.hostID))
}
