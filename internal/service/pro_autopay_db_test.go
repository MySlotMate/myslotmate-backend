package service

import (
	"context"
	"testing"
	"time"

	"myslotmate-backend/internal/repository"

	"github.com/google/uuid"
)

func daysBetween(a, b time.Time) float64 { return b.Sub(a).Hours() / 24 }

// Automatic renewal against a real Postgres (skipped unless TEST_DATABASE_URL is set).
func TestProAutopay(t *testing.T) {
	f := boostDB(t)
	ctx := context.Background()
	s := NewProService(f.db, repository.NewUserRepository(f.db), repository.NewHostRepository(f.db), f.pay)
	status := func() *ProStatus {
		t.Helper()
		st, err := s.Status(ctx, f.userID)
		if err != nil {
			t.Fatal(err)
		}
		return st
	}
	event := func(name, sub string, at time.Time, cycle int, pay string) {
		t.Helper()
		ev := ProAutopayEvent{Event: name, SubscriptionID: sub, At: at, ChargeAt: at.AddDate(0, 1, 0), PaidCount: cycle}
		if pay != "" {
			ev.PaymentID, ev.OrderID, ev.AmountPaise = pay, "order_"+uuid.NewString()[:12], 19900
		}
		if handled, err := s.HandleAutopayEvent(ctx, ev); !handled || err != nil {
			t.Fatalf("%s: handled %v, %v", name, handled, err)
		}
	}

	// Started with no time left: charged on approval.
	o, err := s.StartAutopay(ctx, f.userID, "monthly")
	if err != nil {
		t.Fatal(err)
	}
	if o.StartsAt != nil || !f.pay.subs[0].StartAt.IsZero() || f.pay.subs[0].Cycles != 120 {
		t.Fatalf("want an immediate start: %+v %+v", o, f.pay.subs[0])
	}
	if status().Active {
		t.Fatal("an unapproved autopay unlocked Pro")
	}
	pay1 := "pay_" + uuid.NewString()
	if _, err := s.VerifyAutopay(ctx, f.userID, o.AutopayID, VerifyRequest{PaymentID: pay1, Signature: "bad"}); proCode(err) != "invalid_signature" {
		t.Fatalf("bad signature: %v", err)
	}
	other, _, _ := f.newHost(t, false)
	if _, err := s.VerifyAutopay(ctx, other, o.AutopayID, VerifyRequest{PaymentID: pay1, Signature: "good"}); proCode(err) != "payment_not_found" {
		t.Fatalf("someone else's autopay: %v", err)
	}
	st, err := s.VerifyAutopay(ctx, f.userID, o.AutopayID, VerifyRequest{PaymentID: pay1, Signature: "good"})
	if err != nil || !st.Active || st.Autopay == nil || st.Autopay.Status != "active" || len(st.Payments) != 1 {
		t.Fatalf("approved: %+v %v", st, err)
	}
	var stamp time.Time
	if err := f.db.QueryRow(`SELECT last_event_at FROM host_pro_autopay WHERE id = $1`, o.AutopayID).Scan(&stamp); err != nil || stamp.Nanosecond() != 0 {
		t.Fatalf("approval must be stamped in whole seconds, like Razorpay's events: %v %v", stamp, err)
	}
	first := *st.ActiveUntil

	// The webhook for the same first charge adds nothing, however often it comes.
	now := time.Now()
	event("subscription.charged", o.SubscriptionID, now, 1, pay1)
	event("subscription.charged", o.SubscriptionID, now, 1, pay1)
	if st = status(); !st.ActiveUntil.Equal(first) || len(st.Payments) != 1 {
		t.Fatalf("first charge counted twice: %+v", st)
	}

	// No second payment while it is running.
	if _, err := s.Checkout(ctx, f.userID, "yearly"); proCode(err) != "autopay_on" {
		t.Fatalf("one-time payment during autopay: %v", err)
	}
	if _, err := s.StartAutopay(ctx, f.userID, "yearly"); proCode(err) != "autopay_on" {
		t.Fatalf("second autopay: %v", err)
	}

	// The end date passed and the charge failed: Pro stays on while Razorpay
	// retries, and the late renewal continues from the old end date.
	mustExec(t, f.db, `UPDATE host_pro SET active_until = now() - interval '2 days' WHERE host_id = $1`, f.hostID)
	end := *status().ActiveUntil
	event("subscription.pending", o.SubscriptionID, now.Add(time.Minute), 1, "")
	if st = status(); !st.Active || st.Autopay.Status != "retrying" || s.Require(ctx, f.hostID, ProCodes) != nil {
		t.Fatalf("Pro stopped during retries: %+v", st)
	}
	event("subscription.charged", o.SubscriptionID, now.Add(2*time.Minute), 2, "pay_"+uuid.NewString())
	st = status()
	if d := daysBetween(end, *st.ActiveUntil); st.Autopay.Status != "active" || d < 27 || d > 32 {
		t.Fatalf("late renewal moved the end by %.1f days: %+v", d, st)
	}
	// An old failure notice arriving late changes nothing.
	event("subscription.pending", o.SubscriptionID, now.Add(time.Minute), 1, "")
	if st = status(); st.Autopay.Status != "active" {
		t.Fatalf("stale event applied: %+v", st.Autopay)
	}
	// A charge for the wrong amount is not accepted.
	if _, err := s.HandleAutopayEvent(ctx, ProAutopayEvent{Event: "subscription.charged", SubscriptionID: o.SubscriptionID,
		At: now.Add(3 * time.Minute), PaidCount: 3, PaymentID: "pay_x", AmountPaise: 100}); err == nil {
		t.Fatal("wrong amount accepted")
	}

	// Turning it off: only once Razorpay agrees, and the paid time stays.
	f.pay.refuse = true
	if _, err := s.CancelAutopay(ctx, f.userID); proCode(err) != "autopay_not_cancelled" || status().Autopay == nil {
		t.Fatalf("said off while the gateway refused: %v", err)
	}
	f.pay.refuse = false
	until := *status().ActiveUntil
	if st, err = s.CancelAutopay(ctx, f.userID); err != nil || st.Autopay != nil || !st.Active || !st.ActiveUntil.Equal(until) {
		t.Fatalf("cancel: %+v %v", st, err)
	}
	// A charge already on its way still adds time, but doesn't turn it back
	// on, and Razorpay is told to stop again.
	n := f.pay.cancelled[o.SubscriptionID]
	event("subscription.charged", o.SubscriptionID, time.Now().Add(time.Hour), 3, "pay_"+uuid.NewString())
	if st = status(); st.Autopay != nil || !st.ActiveUntil.After(until) || f.pay.cancelled[o.SubscriptionID] != n+1 {
		t.Fatalf("charge after cancel: %+v", st)
	}

	// Started with time left: nothing now, first charge at the end date.
	until = *status().ActiveUntil
	a, err := s.StartAutopay(ctx, f.userID, "monthly")
	if err != nil || a.StartsAt == nil || !a.StartsAt.Equal(until) {
		t.Fatalf("start with time left: %+v %v", a, err)
	}
	// A second try replaces the first; if both get approved only one runs.
	b, err := s.StartAutopay(ctx, f.userID, "monthly")
	if err != nil || f.pay.cancelled[a.SubscriptionID] != 1 || f.pay.plans > 1 {
		t.Fatalf("second try: %v, cancelled %v, plans %d", err, f.pay.cancelled, f.pay.plans)
	}
	if st, err = s.VerifyAutopay(ctx, f.userID, b.AutopayID, VerifyRequest{PaymentID: "pay_check", Signature: "good"}); err != nil ||
		!st.ActiveUntil.Equal(until) || st.Autopay == nil || !st.Autopay.NextChargeAt.Equal(until) {
		t.Fatalf("approval with time left: %+v %v", st, err)
	}
	mustExec(t, f.db, `UPDATE host_pro_autopay SET status = 'created', last_event_at = NULL WHERE id = $1`, a.AutopayID)
	event("subscription.authenticated", a.SubscriptionID, time.Now(), 0, "")
	var live int
	if err := f.db.QueryRow(`SELECT count(*) FROM host_pro_autopay WHERE host_id = $1 AND status IN ('active','retrying','paused')`, f.hostID).Scan(&live); err != nil || live != 1 || f.pay.cancelled[a.SubscriptionID] != 2 {
		t.Fatalf("%d autopays running, cancelled %v, %v", live, f.pay.cancelled, err)
	}

	// Razorpay gives up: Pro ends with the paid time, and paying once clears it.
	mustExec(t, f.db, `UPDATE host_pro SET active_until = now() - interval '1 day' WHERE host_id = $1`, f.hostID)
	event("subscription.halted", b.SubscriptionID, time.Now().Add(time.Hour), 0, "")
	if st = status(); st.Active || st.Autopay == nil || st.Autopay.Status != "failed" {
		t.Fatalf("halted: %+v", st)
	}
	p, err := s.Checkout(ctx, f.userID, "monthly")
	if err != nil {
		t.Fatal(err)
	}
	if st, err = s.Verify(ctx, f.userID, p.PaymentID, VerifyRequest{OrderID: p.OrderID, PaymentID: "pay_" + uuid.NewString(), Signature: "good"}); err != nil || !st.Active || st.Autopay != nil {
		t.Fatalf("paid by hand after a failure: %+v %v", st, err)
	}
	if d := daysBetween(time.Now(), *st.ActiveUntil); d < 27.5 {
		t.Fatalf("paying after a gap gave only %.1f days", d)
	}
	if handled, err := s.HandleAutopayEvent(ctx, ProAutopayEvent{Event: "subscription.charged", SubscriptionID: "sub_unknown"}); handled || err != nil {
		t.Fatalf("unknown subscription: %v %v", handled, err)
	}
}
