package service

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"myslotmate-backend/internal/lib/event"
	"myslotmate-backend/internal/models"
	"myslotmate-backend/internal/repository"

	"github.com/google/uuid"
)

type upiBookingFixture struct {
	*boostFixture
	svc *bookingService
	t   *testing.T
}

// upiBooking is a live ₹800 direct UPI event with the given seats.
func upiBooking(t *testing.T, seats int) *upiBookingFixture {
	f := boostDB(t)
	db := f.db
	mustExec(t, db, `INSERT INTO host_upi (host_id, upi_id, payee_name) VALUES ($1, 'asha@okaxis', 'Asha')`, f.hostID)
	mustExec(t, db, `UPDATE events SET payment_mode = 'upi', capacity = $2 WHERE id = $1`, f.eventID, seats)
	svc := NewBookingService(db, repository.NewBookingRepository(db), repository.NewEventRepository(db), repository.NewAccountRepository(db),
		repository.NewPaymentRepository(db), repository.NewPayoutRepository(db), repository.NewHostRepository(db), repository.NewUserRepository(db),
		repository.NewTransactionLedgerRepository(db), repository.NewEventPriceTierRepository(db), repository.NewAttendeeProfileRepository(db),
		repository.NewCouponRepository(db), nil, nil, nil, event.GetDispatcher(), nil).(*bookingService)
	return &upiBookingFixture{f, svc, t}
}

func (f *upiBookingFixture) guest() uuid.UUID {
	u, _, _ := f.newHost(f.t, false)
	return u
}

func (f *upiBookingFixture) hold(guest uuid.UUID, qty int) (*models.Booking, error) {
	return f.svc.CreateBooking(context.Background(), guest, BookingCreateRequest{EventID: f.eventID, Quantity: qty, DirectUPI: true, AutoConfirm: true, Notify: true})
}

func (f *upiBookingFixture) mustHold(guest uuid.UUID, qty int) *models.Booking {
	f.t.Helper()
	b, err := f.hold(guest, qty)
	if err != nil {
		f.t.Fatal(err)
	}
	return b
}

func (f *upiBookingFixture) is(id uuid.UUID, booking models.BookingStatus, pay models.UPIPaymentStatus) {
	f.t.Helper()
	b, err := f.svc.GetBooking(context.Background(), id)
	if err != nil {
		f.t.Fatal(err)
	}
	if b.Status != booking || b.DirectPayment.Status != pay {
		f.t.Fatalf("want %s/%s, got %s/%s", booking, pay, b.Status, b.DirectPayment.Status)
	}
}

func (f *upiBookingFixture) runOut(id uuid.UUID) {
	f.t.Helper()
	mustExec(f.t, f.db, `UPDATE upi_payments SET expires_at = now() - interval '1 minute' WHERE booking_id = $1`, id)
	if err := f.svc.expireUPIHolds(context.Background()); err != nil {
		f.t.Fatal(err)
	}
}

func newRef() string { return "123" + uniqueDigits(uuid.New()) }

func TestUPIBookingNeedsTheHost(t *testing.T) {
	f := upiBooking(t, 2)
	ctx := context.Background()
	guest := f.guest()

	// An app that can't show the UPI step is refused, not given a held seat.
	if _, err := f.svc.CreateBooking(ctx, guest, BookingCreateRequest{EventID: f.eventID, Quantity: 1, AutoConfirm: true}); !errors.Is(err, ErrDirectUPI) {
		t.Fatalf("old app: %v", err)
	}
	b := f.mustHold(guest, 2)
	if b.DirectPayment == nil || b.DirectPayment.AmountCents != 160000 || b.DirectPayment.UPIID != "asha@okaxis" || *b.AmountCents != 0 || *b.ServiceFeeCents != 0 {
		t.Fatalf("held booking: %+v %+v", b, b.DirectPayment)
	}
	f.is(b.ID, "pending", "waiting")
	if _, err := f.hold(f.guest(), 1); err == nil {
		t.Fatal("seat sold twice")
	}
	// The guest can't confirm it themselves.
	if _, err := f.svc.ConfirmBooking(ctx, b.ID); !errors.Is(err, ErrDirectUPI) {
		t.Fatalf("self-confirm: %v", err)
	}
	for _, bad := range []string{"", "12345", "12345678901a", "1234567890123"} {
		if _, err := f.svc.ClaimUPIPayment(ctx, guest, b.ID, bad); proCode(err) != "invalid_reference" {
			t.Fatalf("%q: %v", bad, err)
		}
	}
	ref := newRef()
	if _, err := f.svc.ClaimUPIPayment(ctx, f.userID, b.ID, ref); proCode(err) != "not_found" {
		t.Fatalf("someone else's claim: %v", err)
	}
	if _, err := f.svc.ClaimUPIPayment(ctx, guest, b.ID, ref[:4]+" "+ref[4:]); err != nil {
		t.Fatal(err)
	}
	f.runOut(b.ID) // the clock no longer matters once they've paid
	f.is(b.ID, "pending", "claimed")

	stranger, _, _ := f.newHost(t, false)
	for _, who := range []uuid.UUID{guest, stranger} {
		if _, err := f.svc.AnswerUPIPayment(ctx, who, b.ID, true); proCode(err) != "not_found" {
			t.Fatalf("answered by someone else: %v", err)
		}
	}
	if l, err := f.svc.ListHostUPIPayments(ctx, f.userID); err != nil || len(l.Payments) != 1 || *l.Payments[0].Reference != ref || l.ReceivedCents != 0 {
		t.Fatalf("host list: %+v %v", l, err)
	}
	for range 2 { // a double click changes nothing
		if _, err := f.svc.AnswerUPIPayment(ctx, f.userID, b.ID, true); err != nil {
			t.Fatal(err)
		}
	}
	f.is(b.ID, "confirmed", "received")
	var count, ledger int
	if err := f.db.QueryRow(`SELECT total_bookings, (SELECT count(*) FROM transaction_ledger WHERE reference_id IN ($2, $1)) FROM events WHERE id = $1`, f.eventID, b.ID).Scan(&count, &ledger); err != nil || count != 2 || ledger != 0 {
		t.Fatalf("count %d ledger %d %v", count, ledger, err)
	}
	if l, _ := f.svc.ListHostUPIPayments(ctx, f.userID); len(l.Payments) != 0 || l.ReceivedCents != 160000 {
		t.Fatalf("after: %+v", l)
	}
	if _, err := f.svc.AnswerUPIPayment(ctx, f.userID, b.ID, false); proCode(err) != "booking_closed" {
		t.Fatalf("taking a ticket back: %v", err)
	}
	// Cancelling in time leaves the host owing the money, and frees the seats.
	if _, err := f.svc.CancelBooking(ctx, b.ID, guest, RefundDestinationWallet); err != nil {
		t.Fatal(err)
	}
	f.is(b.ID, "cancelled", "refund_due")
	f.mustHold(f.guest(), 2)
}

func TestUPIUnpaidSeatIsReleased(t *testing.T) {
	f := upiBooking(t, 1)
	ctx := context.Background()
	guest, other := f.guest(), f.guest()

	first := f.mustHold(guest, 1)
	second := f.mustHold(guest, 1) // going back and choosing again
	f.is(first.ID, "cancelled", "cancelled")
	f.runOut(second.ID)
	f.is(second.ID, "cancelled", "expired")

	// Paid a little late, seat still free.
	if _, err := f.svc.ClaimUPIPayment(ctx, guest, second.ID, newRef()); err != nil {
		t.Fatal(err)
	}
	f.is(second.ID, "pending", "claimed")
	if _, err := f.svc.AnswerUPIPayment(ctx, f.userID, second.ID, false); err != nil {
		t.Fatal(err)
	}
	f.is(second.ID, "cancelled", "not_received")

	// Someone else has the seat now, so neither side can bring it back.
	theirs := f.mustHold(other, 1)
	if _, err := f.svc.AnswerUPIPayment(ctx, f.userID, second.ID, true); proCode(err) != "event_full" {
		t.Fatalf("host: %v", err)
	}
	if _, err := f.svc.ClaimUPIPayment(ctx, guest, second.ID, newRef()); proCode(err) != "event_full" {
		t.Fatalf("guest: %v", err)
	}
	f.runOut(theirs.ID)
	if _, err := f.svc.AnswerUPIPayment(ctx, f.userID, second.ID, true); err != nil {
		t.Fatal(err)
	}
	f.is(second.ID, "confirmed", "received")

	// Paid too late for a seat: the host owes it back.
	if _, err := f.svc.ClaimUPIPayment(ctx, other, theirs.ID, newRef()); err != nil {
		t.Fatal(err)
	}
	f.is(theirs.ID, "cancelled", "refund_due")

	list, err := f.svc.GetUserBookings(ctx, guest)
	if err != nil || len(list) != 1 || list[0].ID != second.ID {
		t.Fatalf("guest sees %d bookings, %v", len(list), err)
	}
}

func TestUPIReferenceAndTries(t *testing.T) {
	f := upiBooking(t, 5)
	ctx := context.Background()
	a, b := f.guest(), f.guest()
	ba, bb := f.mustHold(a, 1), f.mustHold(b, 1)
	ref := newRef()
	if _, err := f.svc.ClaimUPIPayment(ctx, a, ba.ID, ref); err != nil {
		t.Fatal(err)
	}
	if _, err := f.svc.ClaimUPIPayment(ctx, b, bb.ID, ref); proCode(err) != "reference_used" {
		t.Fatalf("same number twice: %v", err)
	}
	f.is(bb.ID, "pending", "waiting")
	for range 2 {
		if _, err := f.svc.ClaimUPIPayment(ctx, a, ba.ID, newRef()); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := f.svc.ClaimUPIPayment(ctx, a, ba.ID, newRef()); proCode(err) != "too_many_tries" {
		t.Fatalf("fourth number: %v", err)
	}

	// Our team is told once, and the ticket still waits for the host.
	mustExec(t, f.db, `UPDATE upi_payments SET claimed_at = now() - interval '13 hours' WHERE booking_id = $1`, ba.ID)
	if err := f.svc.chaseUPIAnswers(ctx); err != nil {
		t.Fatal(err)
	}
	var alerted bool
	if err := f.db.QueryRow(`SELECT alerted_at IS NOT NULL FROM upi_payments WHERE booking_id = $1`, ba.ID).Scan(&alerted); err != nil || !alerted {
		t.Fatalf("not alerted: %v", err)
	}
	f.is(ba.ID, "pending", "claimed")
}

func TestUPICancelAndCoupon(t *testing.T) {
	f := upiBooking(t, 5)
	ctx := context.Background()
	guest := f.guest()
	coupon := uuid.New()
	mustExec(t, f.db, `INSERT INTO coupons (id, host_id, event_id, code, discount_percent, grants_free, max_redemptions, times_redeemed) VALUES ($1, $2, $3, $4, 25, false, 1, 0)`, coupon, f.hostID, f.eventID, "C"+uuid.NewString()[:7])
	var code string
	_ = f.db.QueryRow(`SELECT code FROM coupons WHERE id = $1`, coupon).Scan(&code)
	used := func(want int) {
		t.Helper()
		var n int
		if err := f.db.QueryRow(`SELECT times_redeemed FROM coupons WHERE id = $1`, coupon).Scan(&n); err != nil || n != want {
			t.Fatalf("code used %d times, want %d (%v)", n, want, err)
		}
	}
	b, err := f.svc.CreateBooking(ctx, guest, BookingCreateRequest{EventID: f.eventID, Quantity: 1, CouponCode: code, DirectUPI: true})
	if err != nil || b.DirectPayment.AmountCents != 60000 {
		t.Fatalf("25%% off ₹800: %+v %v", b, err)
	}
	used(1)
	f.runOut(b.ID)
	used(0) // an unpaid seat doesn't burn the code
	if _, err := f.svc.ClaimUPIPayment(ctx, guest, b.ID, newRef()); err != nil {
		t.Fatal(err)
	}
	used(1)
	// The host cancels while they still had to answer: assume it was paid.
	if _, err := f.svc.CancelBookingByHost(ctx, b.ID); err != nil {
		t.Fatal(err)
	}
	f.is(b.ID, "cancelled", "refund_due")
	// Money the host owes back stays on record: the event can't be deleted.
	evts := NewEventService(repository.NewEventRepository(f.db), repository.NewBookingRepository(f.db), nil, nil, nil, nil, event.GetDispatcher(), f.svc, repository.NewHostRepository(f.db), nil)
	if err := evts.DeleteEvent(ctx, f.eventID, f.hostID); proCode(err) != "refunds_due" {
		t.Fatalf("deleted with a refund due: %v", err)
	}
	if sales, err := repository.NewBookingRepository(f.db).ListHostSales(ctx, f.hostID, 10, 0, nil); err != nil || len(sales) != 1 || !sales[0].DirectUPI || sales[0].UPIStatus != "refund_due" {
		t.Fatalf("sales: %+v %v", sales, err)
	}

	// Leaving after the refund window: the host keeps the money.
	late := f.mustHold(guest, 1)
	if _, err := f.svc.AnswerUPIPayment(ctx, f.userID, late.ID, true); err != nil { // host spotted it first
		t.Fatal(err)
	}
	mustExec(t, f.db, `UPDATE bookings SET occurrence_date = now() + interval '1 hour' WHERE id = $1`, late.ID)
	if _, err := f.svc.CancelBooking(ctx, late.ID, guest, RefundDestinationWallet); err != nil {
		t.Fatal(err)
	}
	f.is(late.ID, "cancelled", "received")
}

// Many guests after one seat: exactly one gets it.
func TestUPILastSeatRace(t *testing.T) {
	f := upiBooking(t, 1)
	guests := make([]uuid.UUID, 8)
	for i := range guests {
		guests[i] = f.guest()
	}
	var wg sync.WaitGroup
	won := make(chan uuid.UUID, len(guests))
	for _, g := range guests {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if b, err := f.hold(g, 1); err == nil {
				won <- b.ID
			}
		}()
	}
	wg.Wait()
	if len(won) != 1 {
		t.Fatalf("%d guests hold the one seat", len(won))
	}
	// The host confirming while the guest cancels must end in one clear state.
	id := <-won
	var guest uuid.UUID
	_ = f.db.QueryRow(`SELECT user_id FROM bookings WHERE id = $1`, id).Scan(&guest)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	if _, err := f.svc.ClaimUPIPayment(ctx, guest, id, newRef()); err != nil {
		t.Fatal(err)
	}
	wg.Add(2)
	go func() { defer wg.Done(); _, _ = f.svc.AnswerUPIPayment(ctx, f.userID, id, true) }()
	go func() { defer wg.Done(); _, _ = f.svc.CancelBooking(ctx, id, guest, RefundDestinationWallet) }()
	wg.Wait()
	f.is(id, "cancelled", "refund_due")
}

func TestUPIProof(t *testing.T) {
	f := upiBooking(t, 2)
	ctx := context.Background()
	guest := f.guest()
	b := f.mustHold(guest, 1)
	u := NewUPIService(f.db, nil, nil, nil, "")
	stranger := f.guest()
	if err := u.CanAddProof(ctx, stranger, b.ID); proCode(err) != "not_found" {
		t.Fatalf("another user may store a screenshot: %v", err)
	}
	if err := u.CanAddProof(ctx, guest, b.ID); err != nil {
		t.Fatalf("the guest may not store a screenshot: %v", err)
	}
	if err := u.SetProof(ctx, stranger, b.ID, "upi-proofs/x"); err == nil {
		t.Fatal("another user added a screenshot")
	}
	if err := u.SetProof(ctx, guest, b.ID, "upi-proofs/x"); err != nil {
		t.Fatal(err)
	}
	if _, err := u.ProofKey(ctx, guest, b.ID); err == nil {
		t.Fatal("the guest is not the event owner")
	}
	if key, err := u.ProofKey(ctx, f.userID, b.ID); err != nil || key != "upi-proofs/x" {
		t.Fatal(key, err)
	}
}
