package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"html"
	"log"
	"net/http"
	"regexp"
	"strings"
	"time"

	"myslotmate-backend/internal/lib/event"
	"myslotmate-backend/internal/models"

	"github.com/google/uuid"
	"github.com/lib/pq"
)

// Booking a direct UPI event. The guest holds a seat for a short time, pays
// the host's UPI and tells us; the host checks their account and answers.
// Only the host's answer confirms the booking and sends the ticket: we can't
// see the money ourselves, so nothing here ever confirms on its own.
//
// Every change locks the event row first, then the payment row, so seats are
// counted against the same lock CreateBooking uses.

const (
	upiPayWindow = 15 * time.Minute
	// Kept a little longer than the guest's clock shows, so an "I've paid"
	// sent in the last second still finds its seat.
	upiPayGrace = 30 * time.Second
	// How long the host has before our team hears about it.
	upiAnswerWindow = 12 * time.Hour
	// A guest may correct their number and ask again, but not forever.
	upiMaxClaims = 3
)

// SiteURL is the public site root for links in UPI payment emails.
var SiteURL = "https://myslotmate.com"

// TeamEmail hears about UPI payments our team has to look at: one address or
// several with commas (ADMIN_EMAIL). Empty: nobody.
var TeamEmail string

// UPI apps show the bank reference (UTR) as 12 digits.
var upiReferenceRe = regexp.MustCompile(`^[0-9]{12}$`)

var errUPIBookingNotFound = upiErr(http.StatusNotFound, "not_found", "Booking not found.")

// UPIToConfirm is a guest payment waiting for the host, one they answered "not
// received" and may still change, or one that has to go back to the guest.
type UPIToConfirm struct {
	BookingID      uuid.UUID               `json:"booking_id"`
	Status         models.UPIPaymentStatus `json:"status"`
	EventID        uuid.UUID               `json:"event_id"`
	EventTitle     string                  `json:"event_title"`
	OccurrenceDate time.Time               `json:"occurrence_date"`
	GuestName      string                  `json:"guest_name"`
	Quantity       int                     `json:"quantity"`
	AmountCents    int64                   `json:"amount_cents"`
	UPIID          string                  `json:"upi_id"`
	Reference      *string                 `json:"reference"`
	ClaimedAt      *time.Time              `json:"claimed_at"`
	// The host's refund. CanDispute: they never confirmed getting this money,
	// so they may still say it didn't arrive.
	RefundDueAt     *time.Time `json:"refund_due_at"`
	RefundReference *string    `json:"refund_reference"`
	DisputeBy       *string    `json:"dispute_by"`
	CanDispute      bool       `json:"can_dispute"`
	HasProof        bool       `json:"has_proof"`
}

type UPIPayments struct {
	Payments []UPIToConfirm `json:"payments"`
	// ReceivedCents is everything the host has confirmed on their own UPI.
	ReceivedCents int64 `json:"received_cents"`
	// Paused: a refund is overdue, so guests can't book this host's UPI events.
	Paused bool `json:"paused"`
}

// ── Reading ──────────────────────────────────────────────────────────────

func (s *bookingService) attachUPI(ctx context.Context, b ...*models.Booking) error {
	return s.bookingRepo.AttachUPIPayments(ctx, b...)
}

// hidesFromGuest is a held seat nobody paid for: noise in the guest's list
// once they can no longer finish paying.
func hidesFromGuest(p *models.UPIPayment, now time.Time) bool {
	if p == nil {
		return false
	}
	return p.Status == models.UPICancelled && p.DisputeBy == nil ||
		p.Status == models.UPIExpired && now.Sub(p.ExpiresAt) > 24*time.Hour
}

// ListHostUPIPayments is the owner's list: the money lands in their account,
// so a co-host can't answer for it.
func (s *bookingService) ListHostUPIPayments(ctx context.Context, userID uuid.UUID) (*UPIPayments, error) {
	out := &UPIPayments{Payments: []UPIToConfirm{}}
	rows, err := s.db.QueryContext(ctx, `
		SELECT p.booking_id, p.status, e.id, e.title, b.occurrence_date, u.name, b.quantity, p.amount_cents, p.upi_id, p.reference, p.claimed_at,
		       p.refund_due_at, p.refund_reference, p.dispute_by, p.status = 'refund_due' AND p.answered_at IS NULL, p.proof_key IS NOT NULL
		  FROM upi_payments p
		  JOIN bookings b ON b.id = p.booking_id
		  JOIN events e ON e.id = b.event_id
		  JOIN hosts h ON h.id = e.host_id
		  JOIN users u ON u.id = b.user_id
		 WHERE h.user_id = $1
		   AND (p.status IN ('claimed', 'refund_due', 'refund_sent', 'refund_disputed') OR p.status = 'not_received' AND b.occurrence_date > now())
		 ORDER BY p.status = 'claimed' DESC, COALESCE(p.refund_due_at, p.claimed_at)`, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var p UPIToConfirm
		if err := rows.Scan(&p.BookingID, &p.Status, &p.EventID, &p.EventTitle, &p.OccurrenceDate, &p.GuestName, &p.Quantity, &p.AmountCents, &p.UPIID, &p.Reference, &p.ClaimedAt,
			&p.RefundDueAt, &p.RefundReference, &p.DisputeBy, &p.CanDispute, &p.HasProof); err != nil {
			return nil, err
		}
		out.Payments = append(out.Payments, p)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	err = s.db.QueryRowContext(ctx, `
		SELECT COALESCE(SUM(p.amount_cents), 0) FROM upi_payments p
		  JOIN bookings b ON b.id = p.booking_id JOIN events e ON e.id = b.event_id JOIN hosts h ON h.id = e.host_id
		 WHERE h.user_id = $1 AND p.status = 'received'`, userID).Scan(&out.ReceivedCents)
	if err != nil {
		return nil, err
	}
	host, err := s.hostRepo.GetByUserID(ctx, userID)
	if err == nil && host != nil {
		out.Paused, err = s.upiPaused(ctx, host.ID)
	}
	return out, err
}

// ── Holding a seat ───────────────────────────────────────────────────────

// hostUPI is the account guests of this host pay.
func (s *bookingService) hostUPI(ctx context.Context, hostID uuid.UUID) (*models.UPIPayment, error) {
	p := &models.UPIPayment{Status: models.UPIWaiting}
	err := s.db.QueryRowContext(ctx, `SELECT upi_id, payee_name FROM host_upi WHERE host_id = $1`, hostID).Scan(&p.UPIID, &p.PayeeName)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, ErrDirectUPI
	}
	return p, err
}

// startUPIPayment stores the payment for a seat just held in this transaction.
func startUPIPayment(ctx context.Context, tx *sql.Tx, b *models.Booking, p *models.UPIPayment) error {
	p.BookingID = b.ID
	p.ExpiresAt = time.Now().Add(upiPayWindow)
	_, err := tx.ExecContext(ctx, `INSERT INTO upi_payments (booking_id, amount_cents, upi_id, payee_name, expires_at) VALUES ($1, $2, $3, $4, $5)`,
		p.BookingID, p.AmountCents, p.UPIID, p.PayeeName, p.ExpiresAt)
	b.DirectPayment = p
	return err
}

// dropHeldSeats gives up seats this guest is already holding on the event, so
// going back and choosing again never locks them (or others) out.
func (s *bookingService) dropHeldSeats(ctx context.Context, userID, eventID uuid.UUID) error {
	ids, err := s.upiBookingIDs(ctx, `SELECT p.booking_id FROM upi_payments p JOIN bookings b ON b.id = p.booking_id
		WHERE b.user_id = $1 AND b.event_id = $2 AND p.status = 'waiting'`, userID, eventID)
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := s.releaseHeldSeat(ctx, id, models.UPICancelled, false); err != nil {
			return err
		}
	}
	return nil
}

func (s *bookingService) upiBookingIDs(ctx context.Context, q string, args ...any) ([]uuid.UUID, error) {
	rows, err := s.db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

// ── Changing a payment ───────────────────────────────────────────────────

// lockedUPI is a payment with its event and row locked.
type lockedUPI struct {
	models.UPIPayment
	UserID, EventID, HostID uuid.UUID
	OccurrenceDate          time.Time
	Quantity, Capacity      int
	EventStatus             string
	TierID, CouponID        *uuid.UUID
	Claims                  int
}

func lockUPI(ctx context.Context, tx *sql.Tx, bookingID uuid.UUID) (*lockedUPI, error) {
	p := &lockedUPI{}
	p.BookingID = bookingID
	err := tx.QueryRowContext(ctx, `SELECT e.id, e.host_id, e.capacity, e.status FROM events e
		WHERE e.id = (SELECT event_id FROM bookings WHERE id = $1) FOR UPDATE`, bookingID).
		Scan(&p.EventID, &p.HostID, &p.Capacity, &p.EventStatus)
	if err == nil {
		err = tx.QueryRowContext(ctx, `SELECT p.status, p.amount_cents, p.upi_id, p.payee_name, p.reference, p.expires_at, p.claimed_at, p.answered_at, p.refund_reference, p.claims,
			b.user_id, b.occurrence_date, b.quantity, b.price_tier_id, b.coupon_id
			FROM upi_payments p JOIN bookings b ON b.id = p.booking_id WHERE p.booking_id = $1 FOR UPDATE OF p`, bookingID).
			Scan(&p.Status, &p.AmountCents, &p.UPIID, &p.PayeeName, &p.Reference, &p.ExpiresAt, &p.ClaimedAt, &p.AnsweredAt, &p.RefundReference, &p.Claims,
				&p.UserID, &p.OccurrenceDate, &p.Quantity, &p.TierID, &p.CouponID)
	}
	if errors.Is(err, sql.ErrNoRows) {
		return nil, errUPIBookingNotFound
	}
	return p, err
}

// releaseSeat cancels the booking and gives a used code back.
func (p *lockedUPI) releaseSeat(ctx context.Context, tx *sql.Tx) error {
	if _, err := tx.ExecContext(ctx, `UPDATE bookings SET status = 'cancelled', cancelled_at = now() WHERE id = $1`, p.BookingID); err != nil {
		return err
	}
	return returnCoupon(ctx, tx, p.CouponID)
}

func returnCoupon(ctx context.Context, tx *sql.Tx, id *uuid.UUID) error {
	if id == nil {
		return nil
	}
	_, err := tx.ExecContext(ctx, `UPDATE coupons SET times_redeemed = GREATEST(times_redeemed - 1, 0), updated_at = now() WHERE id = $1`, *id)
	return err
}

// takeSeatBack re-holds a released seat, or reports false when the event has
// no room (or is over) by now.
func (p *lockedUPI) takeSeatBack(ctx context.Context, tx *sql.Tx) (bool, error) {
	if p.EventStatus != string(models.EventStatusLive) || !p.OccurrenceDate.After(time.Now()) {
		return false, nil
	}
	if err := checkSeats(ctx, tx, p.EventID, p.OccurrenceDate, p.Quantity, p.Capacity, p.TierID); errors.Is(err, errEventFull) || errors.Is(err, errTicketSoldOut) {
		return false, nil
	} else if err != nil {
		return false, err
	}
	if _, err := tx.ExecContext(ctx, `UPDATE bookings SET status = 'pending', cancelled_at = NULL WHERE id = $1`, p.BookingID); err != nil {
		return false, err
	}
	if p.CouponID != nil {
		// Past the cap is fine: this is the same redemption coming back.
		if _, err := tx.ExecContext(ctx, `UPDATE coupons SET times_redeemed = times_redeemed + 1, updated_at = now() WHERE id = $1`, *p.CouponID); err != nil {
			return false, err
		}
	}
	return true, nil
}

// releaseHeldSeat ends an unpaid hold. onlyIfDue re-checks the clock under the
// lock for the timer.
func (s *bookingService) releaseHeldSeat(ctx context.Context, bookingID uuid.UUID, to models.UPIPaymentStatus, onlyIfDue bool) error {
	return s.inTx(ctx, func(tx *sql.Tx) error {
		p, err := lockUPI(ctx, tx, bookingID)
		if err != nil || p.Status != models.UPIWaiting {
			return err
		}
		if onlyIfDue && time.Since(p.ExpiresAt) < upiPayGrace {
			return nil
		}
		if _, err := tx.ExecContext(ctx, `UPDATE upi_payments SET status = $2, updated_at = now() WHERE booking_id = $1`, bookingID, to); err != nil {
			return err
		}
		return p.releaseSeat(ctx, tx)
	})
}

func (s *bookingService) inTx(ctx context.Context, fn func(*sql.Tx) error) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()
	if err := fn(tx); err != nil {
		return err
	}
	return tx.Commit()
}

// ClaimUPIPayment is the guest's "I've paid", with the transaction number
// their UPI app shows. It never confirms anything: it asks the host to look.
func (s *bookingService) ClaimUPIPayment(ctx context.Context, userID, bookingID uuid.UUID, reference string) (*models.Booking, error) {
	ref := strings.Join(strings.Fields(reference), "")
	if !upiReferenceRe.MatchString(ref) {
		return nil, upiErr(http.StatusBadRequest, "invalid_reference", "Enter the 12-digit UPI transaction number.")
	}
	changed := false
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		p, err := lockUPI(ctx, tx, bookingID)
		if err != nil {
			return err
		}
		if p.UserID != userID {
			return errUPIBookingNotFound
		}
		to := models.UPIClaimed
		switch p.Status {
		case models.UPIReceived:
			return nil
		case models.UPIClaimed:
			if p.Reference != nil && *p.Reference == ref {
				return nil
			}
		case models.UPIWaiting:
		case models.UPIExpired, models.UPINotReceived:
			back, err := p.takeSeatBack(ctx, tx)
			if err != nil {
				return err
			}
			if !back && p.Status == models.UPINotReceived {
				return upiErr(http.StatusConflict, "event_full", "This event is full now. Write to support@myslotmate.com about your payment.")
			}
			if !back {
				to = models.UPIRefundDue // paid too late: the host owes it back
			}
		default:
			return upiErr(http.StatusConflict, "booking_closed", "This booking is cancelled. Write to support@myslotmate.com about your payment.")
		}
		if p.Claims >= upiMaxClaims {
			return upiErr(http.StatusConflict, "too_many_tries", "That's three tries. Write to support@myslotmate.com and we'll help.")
		}
		_, err = tx.ExecContext(ctx, `UPDATE upi_payments SET status = $2, reference = $3, claims = claims + 1,
			claimed_at = now(), answered_at = NULL, alerted_at = NULL, updated_at = now(),
			refund_due_at = CASE WHEN $2 = 'refund_due' THEN now() END WHERE booking_id = $1`, bookingID, to, ref)
		var pe *pq.Error
		if errors.As(err, &pe) && pe.Code == "23505" {
			return upiErr(http.StatusConflict, "reference_used", "That transaction number is already used for another booking.")
		}
		changed = err == nil
		return err
	})
	if err != nil {
		return nil, err
	}
	b, err := s.GetBooking(ctx, bookingID)
	if err == nil && changed {
		kind := upiMailClaimed
		if b.DirectPayment.Status == models.UPIRefundDue {
			kind = upiMailRefundDue
		}
		s.notifyUPIAsync(b, kind)
	}
	return b, err
}

// AnswerUPIPayment is the host saying whether the money arrived.
func (s *bookingService) AnswerUPIPayment(ctx context.Context, userID, bookingID uuid.UUID, received bool) (*models.Booking, error) {
	host, err := s.hostRepo.GetByUserID(ctx, userID)
	if err != nil {
		return nil, err
	}
	changed := false
	err = s.inTx(ctx, func(tx *sql.Tx) error {
		p, err := lockUPI(ctx, tx, bookingID)
		if err != nil {
			return err
		}
		if host == nil || p.HostID != host.ID {
			return errUPIBookingNotFound
		}
		to := models.UPINotReceived
		if received {
			to = models.UPIReceived
		}
		if p.Status == to {
			return nil
		}
		switch {
		case p.Status == models.UPIClaimed && !received:
			err = p.releaseSeat(ctx, tx)
		case p.Status == models.UPINotReceived && received:
			// The host found it after all. The seat may be gone by now.
			var back bool
			if back, err = p.takeSeatBack(ctx, tx); err == nil && !back {
				return upiErr(http.StatusConflict, "event_full", "There's no seat left for this guest. Please send their money back.")
			}
		case p.Status == models.UPIClaimed || p.Status == models.UPIWaiting && received:
		default:
			return upiErr(http.StatusConflict, "booking_closed", "This booking has changed. Refresh to see it.")
		}
		if err != nil {
			return err
		}
		if received {
			if _, err := tx.ExecContext(ctx, `UPDATE bookings SET status = 'confirmed' WHERE id = $1`, bookingID); err != nil {
				return err
			}
		}
		_, err = tx.ExecContext(ctx, `UPDATE upi_payments SET status = $2, answered_at = now(), updated_at = now() WHERE booking_id = $1`, bookingID, to)
		changed = err == nil
		return err
	})
	if err != nil {
		return nil, err
	}
	b, err := s.GetBooking(ctx, bookingID)
	if err != nil || !changed {
		return b, err
	}
	if !received {
		s.notifyUPIAsync(b, upiMailNotReceived)
		return b, nil
	}
	if err := s.eventRepo.IncrementBookingCount(ctx, b.EventID, b.Quantity); err != nil {
		log.Printf("[UPI] booking %s: count: %v", b.ID, err) // the counter is only a cache
	}
	s.sendConfirmationNotificationsAsync(b)
	s.dispatcher.Publish(event.BookingConfirmed, b)
	return b, nil
}

// cancelUPIPayment settles the UPI side of a cancelled booking, inside its
// transaction: nothing was paid, the host owes it back, or the guest left too
// late for a refund and the host keeps it.
func cancelUPIPayment(ctx context.Context, tx *sql.Tx, b *models.Booking, hostCancel bool) error {
	var status models.UPIPaymentStatus
	var policy *string
	err := tx.QueryRowContext(ctx, `SELECT p.status, e.cancellation_policy::text FROM upi_payments p
		JOIN bookings b ON b.id = p.booking_id JOIN events e ON e.id = b.event_id WHERE p.booking_id = $1 FOR UPDATE OF p`, b.ID).Scan(&status, &policy)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		return err
	}
	to := status
	switch status {
	case models.UPIWaiting:
		to = models.UPICancelled
		if err := returnCoupon(ctx, tx, b.CouponID); err != nil {
			return err
		}
	case models.UPIClaimed:
		to = models.UPIRefundDue
	case models.UPIReceived:
		if hostCancel || RefundDueOnCancel(policy, b.OccurrenceDate, time.Now()) {
			to = models.UPIRefundDue
		}
	}
	_, err = tx.ExecContext(ctx, `UPDATE upi_payments SET status = $2, alerted_at = NULL, updated_at = now(),
		refund_due_at = CASE WHEN $2 = 'refund_due' THEN now() ELSE refund_due_at END WHERE booking_id = $1`, b.ID, string(to))
	if b.DirectPayment != nil {
		b.DirectPayment.Status = to
	}
	return err
}

// ── Timers ───────────────────────────────────────────────────────────────

// RunUPITimers releases unpaid seats, chases unanswered payments and overdue
// refunds, and closes refunds nobody objected to.
func (s *bookingService) RunUPITimers(ctx context.Context) {
	t := time.NewTicker(time.Minute)
	defer t.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-t.C:
			tick, cancel := context.WithTimeout(ctx, 50*time.Second)
			if err := s.expireUPIHolds(tick); err != nil {
				log.Printf("[UPI] release unpaid seats: %v", err)
			}
			if err := s.chaseUPIAnswers(tick); err != nil {
				log.Printf("[UPI] chase hosts: %v", err)
			}
			if err := s.closeUPIRefunds(tick); err != nil {
				log.Printf("[UPI] close refunds: %v", err)
			}
			if err := s.chaseUPIRefunds(tick); err != nil {
				log.Printf("[UPI] chase refunds: %v", err)
			}
			cancel()
		}
	}
}

func (s *bookingService) expireUPIHolds(ctx context.Context) error {
	ids, err := s.upiBookingIDs(ctx, `SELECT booking_id FROM upi_payments WHERE status = 'waiting' AND expires_at < $1 LIMIT 500`, time.Now().Add(-upiPayGrace))
	for _, id := range ids {
		if e := s.releaseHeldSeat(ctx, id, models.UPIExpired, true); e != nil {
			err = errors.Join(err, e) // one stuck booking must not hold up the rest
		}
	}
	return err
}

// chaseUPIAnswers emails the host again and our team, once per claim. The
// ticket is never sent without the host's answer.
func (s *bookingService) chaseUPIAnswers(ctx context.Context) error {
	ids, err := s.upiBookingIDs(ctx, `UPDATE upi_payments SET alerted_at = now() WHERE status = 'claimed' AND alerted_at IS NULL AND claimed_at < $1 RETURNING booking_id`, time.Now().Add(-upiAnswerWindow))
	if err != nil {
		return err
	}
	for _, id := range ids {
		b, err := s.GetBooking(ctx, id)
		if err != nil || b == nil {
			continue
		}
		s.notifyUPIAsync(b, upiMailReminder)
		s.emailTeam(ctx, "A host hasn't confirmed a UPI payment",
			fmt.Sprintf("Booking %s has waited over 12 hours for the host's answer. Please contact the host. See UPI payments in Admin.", b.ID))
	}
	return nil
}

// ── Emails ───────────────────────────────────────────────────────────────

type upiMail int

const (
	upiMailClaimed upiMail = iota
	upiMailReminder
	upiMailNotReceived
	upiMailRefundDue     // to the host: send it back
	upiMailRefundOverdue // to the host: still not sent, so new bookings stopped
	upiMailRefundSent    // to the guest: did it arrive?
	upiMailTeamDispute   // to our team: the two sides disagree
)

func (s *bookingService) notifyUPIAsync(b *models.Booking, kind upiMail) {
	if s.notificationService == nil || b == nil || b.DirectPayment == nil {
		return
	}
	go func() {
		ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
		defer cancel()
		evt, err := s.eventRepo.GetByID(ctx, b.EventID)
		if err != nil || evt == nil {
			return
		}
		guest, err := s.userRepo.GetByID(ctx, b.UserID)
		if err != nil || guest == nil {
			return
		}
		amount, ref := rupeesText(b.DirectPayment.AmountCents), ""
		if b.DirectPayment.Reference != nil {
			ref = *b.DirectPayment.Reference
		}
		if kind == upiMailNotReceived {
			s.sendUPIEmail(ctx, guest.Email, "The host couldn't find your payment",
				fmt.Sprintf("The host of %s didn't find a payment of %s with number %s, so your seat was released. If you paid, check the number and send it again.", evt.Title, amount, ref),
				"Check my booking", "/bookings/"+b.ID.String()+"/pay")
			return
		}
		if kind == upiMailRefundSent {
			refundRef := ""
			if b.DirectPayment.RefundReference != nil {
				refundRef = *b.DirectPayment.RefundReference
			}
			s.sendUPIEmail(ctx, guest.Email, fmt.Sprintf("Did you get your %s back?", amount),
				fmt.Sprintf("The host of %s says they sent your %s back, with transaction number %s. Check your bank account and tell us within 7 days if it didn't arrive.", evt.Title, amount, refundRef),
				"Check my refund", "/bookings/"+b.ID.String()+"/pay")
			return
		}
		if kind == upiMailTeamDispute {
			says := "The guest says the refund didn't arrive"
			if b.DirectPayment.DisputeBy != nil && *b.DirectPayment.DisputeBy == "host" {
				says = "The host says the guest's payment never arrived"
			}
			s.emailTeam(ctx, "A UPI refund needs your decision",
				fmt.Sprintf("%s: booking %s, %s for %s. Decide it under UPI payments in Admin.", says, b.ID, amount, evt.Title))
			return
		}
		host, err := s.hostRepo.GetByID(ctx, evt.HostID)
		if err != nil || host == nil {
			return
		}
		owner, err := s.userRepo.GetByID(ctx, host.UserID)
		if err != nil || owner == nil {
			return
		}
		name := guest.Name
		if name == "" {
			name = "A guest"
		}
		if kind == upiMailRefundDue || kind == upiMailRefundOverdue {
			subject := fmt.Sprintf("Send %s back to %s", amount, name)
			text := fmt.Sprintf("%s's booking for %s is cancelled, and they paid your UPI with transaction number %s. Send %s back within 3 days, then add the refund's transaction number. If it takes longer, guests can't book your UPI events until it's done.", name, evt.Title, ref, amount)
			if kind == upiMailRefundOverdue {
				subject = "Your UPI bookings are paused"
				text = fmt.Sprintf("%s is still waiting for %s back from %s. Guests can't book your UPI events until you send it and add the refund's transaction number.", name, amount, evt.Title)
			}
			s.sendUPIEmail(ctx, owner.Email, subject, text, "Open refunds", "/host-dashboard/bookings")
			return
		}
		subject := fmt.Sprintf("Did you get %s from %s?", amount, name)
		if kind == upiMailReminder {
			subject = "Still waiting: " + subject
		}
		s.sendUPIEmail(ctx, owner.Email, subject,
			fmt.Sprintf("%s says they paid %s for %s. Look for transaction number %s in your UPI app, then tell us if it arrived. They get their ticket once you confirm.", name, amount, evt.Title, ref),
			"Confirm payment", "/host-dashboard/bookings")
	}()
}

func (s *bookingService) emailTeam(ctx context.Context, subject, text string) {
	for _, to := range strings.Split(TeamEmail, ",") {
		s.sendUPIEmail(ctx, strings.TrimSpace(to), subject, text, "", "")
	}
}

func (s *bookingService) sendUPIEmail(ctx context.Context, to, subject, text, button, path string) {
	if s.notificationService == nil || to == "" {
		return
	}
	body := `<div style="font-family:Arial,sans-serif;font-size:15px;line-height:1.6;color:#1f2937"><p>` + html.EscapeString(text) + `</p>`
	if button != "" {
		body += `<p><a href="` + SiteURL + path + `" style="display:inline-block;background:#7c3aed;color:#fff;padding:10px 20px;border-radius:999px;text-decoration:none">` + button + `</a></p>`
	}
	if err := s.notificationService.SendCustomEmail(ctx, to, subject, body+`<p>Myslotmate</p></div>`); err != nil {
		log.Printf("[UPI] email: %v", err)
	}
}
