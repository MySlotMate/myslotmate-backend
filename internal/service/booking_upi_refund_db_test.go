package service

import (
	"context"
	"testing"

	"myslotmate-backend/internal/models"
	"myslotmate-backend/internal/repository"

	"github.com/google/uuid"
)

func (f *upiBookingFixture) paid(guest uuid.UUID, confirmed bool) *models.Booking {
	f.t.Helper()
	b := f.mustHold(guest, 1)
	_, err := f.svc.ClaimUPIPayment(context.Background(), guest, b.ID, newRef())
	if err == nil && confirmed {
		_, err = f.svc.AnswerUPIPayment(context.Background(), f.userID, b.ID, true)
	}
	if err != nil {
		f.t.Fatal(err)
	}
	return b
}

func (f *upiBookingFixture) leave(guest uuid.UUID, id uuid.UUID) {
	f.t.Helper()
	if _, err := f.svc.CancelBooking(context.Background(), id, guest, RefundDestinationWallet); err != nil {
		f.t.Fatal(err)
	}
	f.is(id, "cancelled", "refund_due")
}

func (f *upiBookingFixture) paused() bool {
	f.t.Helper()
	list, err := f.svc.ListHostUPIPayments(context.Background(), f.userID)
	if err != nil {
		f.t.Fatal(err)
	}
	return list.Paused
}

func TestUPIRefundIsSentAndConfirmed(t *testing.T) {
	f := upiBooking(t, 5)
	ctx := context.Background()
	guest, other := f.guest(), f.guest()
	b := f.paid(guest, true)
	if _, err := f.svc.RefundUPIPayment(ctx, f.userID, b.ID, newRef()); proCode(err) != "booking_closed" {
		t.Fatalf("refunded a live booking: %v", err)
	}
	f.leave(guest, b.ID)

	b, _ = f.svc.GetBooking(ctx, b.ID)
	for want, try := range map[string]func() error{
		"invalid_reference": func() error { _, err := f.svc.RefundUPIPayment(ctx, f.userID, b.ID, "12"); return err },
		"same_reference": func() error {
			_, err := f.svc.RefundUPIPayment(ctx, f.userID, b.ID, *b.DirectPayment.Reference)
			return err
		},
		"not_found": func() error { _, err := f.svc.RefundUPIPayment(ctx, other, b.ID, newRef()); return err },
		// They confirmed this payment, so they can't now say it never came.
		"payment_confirmed": func() error { _, err := f.svc.DisputeUPIRefund(ctx, f.userID, b.ID); return err },
		"booking_closed":    func() error { _, err := f.svc.ConfirmUPIRefund(ctx, guest, b.ID, false); return err },
	} {
		if err := try(); proCode(err) != want {
			t.Fatalf("want %s, got %v", want, err)
		}
	}
	if _, err := f.svc.ConfirmUPIRefund(ctx, other, b.ID, true); proCode(err) != "not_found" {
		t.Fatalf("another guest answered: %v", err)
	}
	if _, err := f.svc.RefundUPIPayment(ctx, f.userID, b.ID, newRef()); err != nil {
		t.Fatal(err)
	}
	f.is(b.ID, "cancelled", "refund_sent")
	if due, err := repository.NewBookingRepository(f.db).HasUPIRefundDue(ctx, f.eventID); err != nil || !due {
		t.Fatalf("event could be deleted before the guest checked: %v %v", due, err)
	}
	if _, err := f.svc.ConfirmUPIRefund(ctx, guest, b.ID, true); err != nil {
		t.Fatal(err)
	}
	f.is(b.ID, "cancelled", "refunded")
	if due, err := repository.NewBookingRepository(f.db).HasUPIRefundDue(ctx, f.eventID); err != nil || due {
		t.Fatalf("still blocked after the refund: %v %v", due, err)
	}

	// A guest who never answers: closed after a week, not before.
	quiet := f.paid(other, true)
	f.leave(other, quiet.ID)
	if _, err := f.svc.RefundUPIPayment(ctx, f.userID, quiet.ID, newRef()); err != nil {
		t.Fatal(err)
	}
	for _, c := range []struct {
		age  string
		want models.UPIPaymentStatus
	}{{"6 days", "refund_sent"}, {"8 days", "refunded"}} {
		mustExec(t, f.db, `UPDATE upi_payments SET refund_sent_at = now() - $2::interval WHERE booking_id = $1`, quiet.ID, c.age)
		if err := f.svc.closeUPIRefunds(ctx); err != nil {
			t.Fatal(err)
		}
		f.is(quiet.ID, "cancelled", c.want)
	}
}

func TestUPIOverdueRefundPausesTheHost(t *testing.T) {
	f := upiBooking(t, 9)
	ctx := context.Background()
	guest, next := f.guest(), f.guest()
	b := f.paid(guest, true)
	waiting := f.paid(f.guest(), false)
	f.leave(guest, b.ID)
	age := func(id uuid.UUID, days string) {
		mustExec(t, f.db, `UPDATE upi_payments SET refund_due_at = now() - $2::interval WHERE booking_id = $1`, id, days)
	}
	age(b.ID, "2 days")
	if f.paused() {
		t.Fatal("paused before three days")
	}
	age(b.ID, "73 hours")
	if !f.paused() {
		t.Fatal("not paused after three days")
	}
	if _, err := f.hold(next, 1); proCode(err) != "upi_paused" {
		t.Fatalf("booked a paused host: %v", err)
	}
	// Guests who already paid aren't stuck.
	if _, err := f.svc.AnswerUPIPayment(ctx, f.userID, waiting.ID, true); err != nil {
		t.Fatal(err)
	}
	// Overdue: our team is told once.
	for i := 0; i < 2; i++ {
		if err := f.svc.chaseUPIRefunds(ctx); err != nil {
			t.Fatal(err)
		}
	}
	if p := f.admin(b.ID); p.AlertedAt == nil || !p.HostPaused {
		t.Fatalf("overdue refund not flagged: %+v", p)
	}
	if _, err := f.svc.RefundUPIPayment(ctx, f.userID, b.ID, newRef()); err != nil {
		t.Fatal(err)
	}
	if f.paused() {
		t.Fatal("still paused after the refund")
	}
	// The guest objecting goes to our team; it doesn't pause the host by itself.
	if _, err := f.svc.ConfirmUPIRefund(ctx, guest, b.ID, false); err != nil {
		t.Fatal(err)
	}
	f.is(b.ID, "cancelled", "refund_disputed")
	if f.paused() {
		t.Fatal("a guest alone paused the host")
	}
	if p := f.admin(b.ID); p.AlertedAt == nil || p.DisputeBy == nil || *p.DisputeBy != "guest" {
		t.Fatalf("dispute not flagged: %+v", p)
	}
	b, _ = f.svc.GetBooking(ctx, b.ID)
	if _, err := f.svc.RefundUPIPayment(ctx, f.userID, b.ID, *b.DirectPayment.RefundReference); proCode(err) != "refund_disputed" {
		t.Fatalf("the same number closed the dispute: %v", err)
	}
	if err := f.svc.AdminDecideUPIRefund(ctx, "team", b.ID, "refund_due", " "); proCode(err) != "note_required" {
		t.Fatalf("decided without a note: %v", err)
	}
	if err := f.svc.AdminDecideUPIRefund(ctx, "team", b.ID, "refund_due", "Bank shows nothing arrived"); err != nil {
		t.Fatal(err)
	}
	f.is(b.ID, "cancelled", "refund_due")
	if f.paused() {
		t.Fatal("the three days didn't start again")
	}
	if err := f.svc.AdminDecideUPIRefund(ctx, "team", b.ID, "refunded", "Guest confirmed by phone"); err != nil {
		t.Fatal(err)
	}
	f.is(b.ID, "cancelled", "refunded")
}

func (f *upiBookingFixture) admin(id uuid.UUID) AdminUPIPayment {
	f.t.Helper()
	list, err := f.svc.AdminListUPIPayments(context.Background())
	if err != nil {
		f.t.Fatal(err)
	}
	for _, p := range list {
		if p.BookingID == id {
			return p
		}
	}
	f.t.Fatalf("%s not in the admin list", id)
	return AdminUPIPayment{}
}

// A made-up payment must not make the host owe money they never got.
func TestUPIHostNeverGotTheMoney(t *testing.T) {
	f := upiBooking(t, 5)
	ctx := context.Background()
	guest := f.guest()
	b := f.paid(guest, false)
	f.leave(guest, b.ID)
	if _, err := f.svc.DisputeUPIRefund(ctx, guest, b.ID); proCode(err) != "not_found" {
		t.Fatalf("a guest disputed as host: %v", err)
	}
	if _, err := f.svc.DisputeUPIRefund(ctx, f.userID, b.ID); err != nil {
		t.Fatal(err)
	}
	mustExec(t, f.db, `UPDATE upi_payments SET refund_due_at = now() - interval '9 days' WHERE booking_id = $1`, b.ID)
	if f.paused() {
		t.Fatal("paused while our team decides")
	}
	if err := f.svc.AdminDecideUPIRefund(ctx, "team", b.ID, "refund_due", "Guest sent a bank screenshot"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.DisputeUPIRefund(ctx, f.userID, b.ID); proCode(err) != "payment_confirmed" {
		t.Fatalf("disputed again after our decision: %v", err)
	}
	if err := f.svc.AdminDecideUPIRefund(ctx, "team", b.ID, "no_refund", "Screenshot was fake"); err != nil {
		t.Fatal(err)
	}
	f.is(b.ID, "cancelled", "cancelled")
	// The guest can still see how it ended.
	list, err := f.svc.GetUserBookings(ctx, guest)
	if err != nil || len(list) != 1 {
		t.Fatalf("closed booking hidden from the guest: %d %v", len(list), err)
	}
	if _, err := f.svc.ClaimUPIPayment(ctx, guest, b.ID, newRef()); proCode(err) != "booking_closed" {
		t.Fatalf("claimed a closed booking: %v", err)
	}
}
