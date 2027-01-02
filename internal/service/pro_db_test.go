package service

import (
	"context"
	"errors"
	"testing"
	"time"

	"myslotmate-backend/internal/repository"

	"github.com/google/uuid"
)

func proCode(err error) string {
	var pe *ProError
	if errors.As(err, &pe) {
		return pe.Code
	}
	return ""
}

// Buying Pro against a real Postgres (skipped unless TEST_DATABASE_URL is set).
func TestProCheckoutUnlocksOnceAndExtends(t *testing.T) {
	f := boostDB(t)
	ctx := context.Background()
	s := NewProService(f.db, repository.NewUserRepository(f.db), repository.NewHostRepository(f.db), f.pay)

	if err := s.Require(ctx, f.hostID, ProCodes); proCode(err) != "pro_required" {
		t.Fatalf("free host: want pro_required, got %v", err)
	}
	if _, err := s.Checkout(ctx, f.userID, "weekly"); proCode(err) != "unknown_plan" {
		t.Fatalf("unknown plan: got %v", err)
	}
	o, err := s.Checkout(ctx, f.userID, "monthly")
	if err != nil {
		t.Fatal(err)
	}
	if o.AmountCents != 23482 { // ₹199 + 18% GST
		t.Fatalf("monthly amount %d", o.AmountCents)
	}
	if err := s.Require(ctx, f.hostID, ProCodes); err == nil {
		t.Fatal("an unpaid checkout unlocked Pro")
	}

	good := VerifyRequest{OrderID: o.OrderID, PaymentID: "pay_" + uuid.NewString(), Signature: "good"}
	bad := good
	bad.Signature = "bad"
	if _, err := s.Verify(ctx, f.userID, o.PaymentID, bad); proCode(err) != "invalid_signature" {
		t.Fatalf("bad signature: got %v", err)
	}
	otherUser, _, _ := f.newHost(t, false)
	if _, err := s.Verify(ctx, otherUser, o.PaymentID, good); proCode(err) != "payment_not_found" {
		t.Fatalf("someone else's payment: got %v", err)
	}
	if found, err := s.HandleGatewayPayment(ctx, o.OrderID, good.PaymentID, 100); !found || err == nil {
		t.Fatalf("wrong amount accepted: %v %v", found, err)
	}

	st, err := s.Verify(ctx, f.userID, o.PaymentID, good)
	if err != nil || !st.Active || len(st.Payments) != 1 {
		t.Fatalf("verify: %+v %v", st, err)
	}
	first := *st.ActiveUntil
	// The webhook for the same payment adds nothing.
	if found, err := s.HandleGatewayPayment(ctx, o.OrderID, good.PaymentID, 23482); !found || err != nil {
		t.Fatalf("webhook: %v %v", found, err)
	}
	if st, _ = s.Status(ctx, f.userID); !st.ActiveUntil.Equal(first) {
		t.Fatalf("paid once but extended: %v then %v", first, st.ActiveUntil)
	}
	if err := s.Require(ctx, f.hostID, ProCodes); err != nil {
		t.Fatalf("Pro host refused: %v", err)
	}

	// Paying again keeps the time left. This one arrives by webhook only.
	y, err := s.Checkout(ctx, f.userID, "yearly")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := s.HandleGatewayPayment(ctx, y.OrderID, "pay_"+uuid.NewString(), y.AmountCents); err != nil {
		t.Fatal(err)
	}
	st, _ = s.Status(ctx, f.userID)
	if days := st.ActiveUntil.Sub(first).Hours() / 24; days < 364 || days > 367 {
		t.Fatalf("yearly added %.1f days", days)
	}

	mustExec(t, f.db, `UPDATE host_pro SET active_until = now() - interval '1 minute' WHERE host_id = $1`, f.hostID)
	if err := s.Require(ctx, f.hostID, ProCodes); proCode(err) != "pro_required" {
		t.Fatalf("expired: got %v", err)
	}
	if st, _ = s.Status(ctx, f.userID); st.Active || st.ActiveUntil.After(time.Now()) {
		t.Fatalf("expired plan reported active: %+v", st)
	}
	if found, err := s.HandleGatewayPayment(ctx, "order_unknown", "pay_x", 1); found || err != nil {
		t.Fatalf("unknown order: %v %v", found, err)
	}
}
