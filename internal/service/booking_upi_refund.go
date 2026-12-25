package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"strings"
	"time"

	"myslotmate-backend/internal/models"

	"github.com/google/uuid"
	"github.com/lib/pq"
)

// Refunding a direct UPI payment. The host sends the money back themselves and
// gives its transaction number; the guest says whether it arrived. We can't
// see either payment, so whenever the two disagree our team decides, and only
// a refund nobody disputes can pause the host.

const (
	// A host with a refund open longer than this takes no new UPI bookings.
	upiRefundWindow = 3 * 24 * time.Hour
	// A guest who says nothing this long after the host's refund has it.
	upiRefundCheckWindow = 7 * 24 * time.Hour
)

const upiPausedSQL = `EXISTS (SELECT 1 FROM upi_payments p JOIN bookings b ON b.id = p.booking_id JOIN events e ON e.id = b.event_id
	WHERE e.host_id = $1 AND p.status = 'refund_due' AND p.refund_due_at < $2)`

func (s *bookingService) upiPaused(ctx context.Context, hostID uuid.UUID) (bool, error) {
	var paused bool
	err := s.db.QueryRowContext(ctx, `SELECT `+upiPausedSQL, hostID, time.Now().Add(-upiRefundWindow)).Scan(&paused)
	return paused, err
}

var errUPIChanged = upiErr(http.StatusConflict, "booking_closed", "This booking has changed. Refresh to see it.")

// changeUPI runs one change on a locked payment and returns the booking after it.
func (s *bookingService) changeUPI(ctx context.Context, bookingID uuid.UUID, fn func(*sql.Tx, *lockedUPI) (bool, error)) (*models.Booking, bool, error) {
	changed := false
	err := s.inTx(ctx, func(tx *sql.Tx) error {
		p, err := lockUPI(ctx, tx, bookingID)
		if err != nil {
			return err
		}
		changed, err = fn(tx, p)
		return err
	})
	if err != nil {
		return nil, false, err
	}
	b, err := s.GetBooking(ctx, bookingID)
	return b, changed, err
}

func (s *bookingService) ownsUPI(ctx context.Context, userID uuid.UUID, p *lockedUPI) error {
	host, err := s.hostRepo.GetByUserID(ctx, userID)
	if err != nil {
		return err
	}
	if host == nil || p.HostID != host.ID {
		return errUPIBookingNotFound
	}
	return nil
}

// RefundUPIPayment is the host saying they sent the money back.
func (s *bookingService) RefundUPIPayment(ctx context.Context, userID, bookingID uuid.UUID, reference string) (*models.Booking, error) {
	ref := strings.Join(strings.Fields(reference), "")
	if !upiReferenceRe.MatchString(ref) {
		return nil, upiErr(http.StatusBadRequest, "invalid_reference", "Enter the 12-digit UPI transaction number.")
	}
	b, changed, err := s.changeUPI(ctx, bookingID, func(tx *sql.Tx, p *lockedUPI) (bool, error) {
		if err := s.ownsUPI(ctx, userID, p); err != nil {
			return false, err
		}
		switch p.Status {
		case models.UPIRefundDue, models.UPIRefundDisputed:
		case models.UPIRefundSent:
			if p.RefundReference != nil && *p.RefundReference == ref {
				return false, nil
			}
		default:
			return false, errUPIChanged
		}
		if p.Reference != nil && *p.Reference == ref {
			return false, upiErr(http.StatusBadRequest, "same_reference", "That's the guest's payment. Enter the number of the refund you sent.")
		}
		// The number a guest already told us never arrived settles nothing.
		if p.Status == models.UPIRefundDisputed && p.RefundReference != nil && *p.RefundReference == ref {
			return false, upiErr(http.StatusConflict, "refund_disputed", "The guest didn't get this one. Our team is checking it.")
		}
		_, err := tx.ExecContext(ctx, `UPDATE upi_payments SET status = 'refund_sent', refund_reference = $2, refund_sent_at = now(), dispute_by = NULL,
			alerted_at = NULL, updated_at = now() WHERE booking_id = $1`, bookingID, ref)
		return err == nil, err
	})
	if err == nil && changed {
		s.notifyUPIAsync(b, upiMailRefundSent)
	}
	return b, err
}

// DisputeUPIRefund is the host saying the money they are asked to return never
// arrived. Only possible while they haven't confirmed getting it.
func (s *bookingService) DisputeUPIRefund(ctx context.Context, userID, bookingID uuid.UUID) (*models.Booking, error) {
	b, changed, err := s.changeUPI(ctx, bookingID, func(tx *sql.Tx, p *lockedUPI) (bool, error) {
		if err := s.ownsUPI(ctx, userID, p); err != nil {
			return false, err
		}
		if p.Status == models.UPIRefundDisputed {
			return false, nil
		}
		if p.Status != models.UPIRefundDue {
			return false, errUPIChanged
		}
		if p.AnsweredAt != nil {
			return false, upiErr(http.StatusConflict, "payment_confirmed", "This payment was already confirmed, so it has to go back to the guest.")
		}
		return true, disputeUPI(ctx, tx, bookingID, "host")
	})
	if err == nil && changed {
		s.notifyUPIAsync(b, upiMailTeamDispute)
	}
	return b, err
}

// ConfirmUPIRefund is the guest saying whether the refund arrived.
func (s *bookingService) ConfirmUPIRefund(ctx context.Context, userID, bookingID uuid.UUID, received bool) (*models.Booking, error) {
	b, changed, err := s.changeUPI(ctx, bookingID, func(tx *sql.Tx, p *lockedUPI) (bool, error) {
		if p.UserID != userID {
			return false, errUPIBookingNotFound
		}
		switch {
		case p.Status == models.UPIRefunded && received,
			p.Status == models.UPIRefundDisputed && !received:
			return false, nil
		case received && (p.Status == models.UPIRefundSent || p.Status == models.UPIRefundDue || p.Status == models.UPIRefundDisputed):
			_, err := tx.ExecContext(ctx, `UPDATE upi_payments SET status = 'refunded', alerted_at = NULL, updated_at = now() WHERE booking_id = $1`, bookingID)
			return true, err
		case !received && p.Status == models.UPIRefundSent:
			return true, disputeUPI(ctx, tx, bookingID, "guest")
		}
		return false, errUPIChanged
	})
	if err == nil && changed && !received {
		s.notifyUPIAsync(b, upiMailTeamDispute)
	}
	return b, err
}

func disputeUPI(ctx context.Context, tx *sql.Tx, bookingID uuid.UUID, by string) error {
	_, err := tx.ExecContext(ctx, `UPDATE upi_payments SET status = 'refund_disputed', dispute_by = $2, alerted_at = now(), updated_at = now() WHERE booking_id = $1`, bookingID, by)
	return err
}

// ── Our team ─────────────────────────────────────────────────────────────

// AdminUPIPayment is a direct UPI payment as the admin sees it.
type AdminUPIPayment struct {
	BookingID       uuid.UUID               `json:"booking_id"`
	Status          models.UPIPaymentStatus `json:"status"`
	EventID         uuid.UUID               `json:"event_id"`
	EventTitle      string                  `json:"event_title"`
	OccurrenceDate  time.Time               `json:"occurrence_date"`
	Quantity        int                     `json:"quantity"`
	AmountCents     int64                   `json:"amount_cents"`
	UPIID           string                  `json:"upi_id"`
	PayeeName       string                  `json:"payee_name"`
	Reference       *string                 `json:"reference"`
	ClaimedAt       *time.Time              `json:"claimed_at"`
	AnsweredAt      *time.Time              `json:"answered_at"`
	RefundDueAt     *time.Time              `json:"refund_due_at"`
	RefundReference *string                 `json:"refund_reference"`
	RefundSentAt    *time.Time              `json:"refund_sent_at"`
	DisputeBy       *string                 `json:"dispute_by"`
	// AlertedAt is set while the payment needs our team.
	AlertedAt  *time.Time `json:"alerted_at"`
	TeamNote   *string    `json:"team_note"`
	TeamBy     *string    `json:"team_by"`
	TeamAt     *time.Time `json:"team_at"`
	UpdatedAt  time.Time  `json:"updated_at"`
	HostID     uuid.UUID  `json:"host_id"`
	HostName   string     `json:"host_name"`
	HostPhone  *string    `json:"host_phone"`
	HostEmail  *string    `json:"host_email"`
	GuestName  string     `json:"guest_name"`
	GuestPhone *string    `json:"guest_phone"`
	GuestEmail *string    `json:"guest_email"`
	// HostPaused: an overdue refund stops this host's new UPI bookings.
	HostPaused bool `json:"host_paused"`
}

// AdminListUPIPayments is everything still open, plus what closed in the last
// 60 days. Those needing our team come first.
func (s *bookingService) AdminListUPIPayments(ctx context.Context) ([]AdminUPIPayment, error) {
	rows, err := s.db.QueryContext(ctx, `
		SELECT p.booking_id, p.status, e.id, e.title, b.occurrence_date, b.quantity, p.amount_cents, p.upi_id, p.payee_name, p.reference,
		       p.claimed_at, p.answered_at, p.refund_due_at, p.refund_reference, p.refund_sent_at, p.dispute_by, p.alerted_at,
		       p.team_note, p.team_by, p.team_at, p.updated_at,
		       h.id, trim(concat_ws(' ', h.first_name, h.last_name)), COALESCE(NULLIF(h.phn_number, ''), hu.phn_number), hu.email,
		       COALESCE(u.name, ''), u.phn_number, u.email,
		       bool_or(p.status = 'refund_due' AND p.refund_due_at < $1) OVER (PARTITION BY h.id)
		  FROM upi_payments p
		  JOIN bookings b ON b.id = p.booking_id
		  JOIN events e ON e.id = b.event_id
		  JOIN hosts h ON h.id = e.host_id
		  JOIN users hu ON hu.id = h.user_id
		  JOIN users u ON u.id = b.user_id
		 WHERE p.status IN ('claimed', 'refund_due', 'refund_sent', 'refund_disputed')
		    OR (p.status IN ('not_received', 'refunded') OR p.status = 'cancelled' AND p.dispute_by IS NOT NULL) AND p.updated_at > now() - interval '60 days'
		 ORDER BY p.alerted_at IS NULL, p.updated_at DESC
		 LIMIT 1000`, time.Now().Add(-upiRefundWindow))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AdminUPIPayment{}
	for rows.Next() {
		var p AdminUPIPayment
		if err := rows.Scan(&p.BookingID, &p.Status, &p.EventID, &p.EventTitle, &p.OccurrenceDate, &p.Quantity, &p.AmountCents, &p.UPIID, &p.PayeeName, &p.Reference,
			&p.ClaimedAt, &p.AnsweredAt, &p.RefundDueAt, &p.RefundReference, &p.RefundSentAt, &p.DisputeBy, &p.AlertedAt,
			&p.TeamNote, &p.TeamBy, &p.TeamAt, &p.UpdatedAt,
			&p.HostID, &p.HostName, &p.HostPhone, &p.HostEmail, &p.GuestName, &p.GuestPhone, &p.GuestEmail, &p.HostPaused); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// AdminDecideUPIRefund records our team's decision. It never confirms a
// booking or sends a ticket; that stays with the host.
func (s *bookingService) AdminDecideUPIRefund(ctx context.Context, admin string, bookingID uuid.UUID, outcome, note string) error {
	note = strings.TrimSpace(note)
	if note == "" || len(note) > 1000 {
		return upiErr(http.StatusBadRequest, "note_required", "Write a short note about what you checked.")
	}
	from := map[string][]models.UPIPaymentStatus{
		// The host must send the money (again); their three days start now.
		"refund_due": {models.UPINotReceived, models.UPIRefundSent, models.UPIRefundDisputed, models.UPIRefunded},
		"refunded":   {models.UPIRefundDue, models.UPIRefundSent, models.UPIRefundDisputed},
		"no_refund":  {models.UPIRefundDue, models.UPIRefundDisputed},
	}[outcome]
	if from == nil {
		return upiErr(http.StatusBadRequest, "invalid_outcome", "Choose what happens to the refund.")
	}
	to := map[string]models.UPIPaymentStatus{"refund_due": models.UPIRefundDue, "refunded": models.UPIRefunded, "no_refund": models.UPICancelled}[outcome]
	b, _, err := s.changeUPI(ctx, bookingID, func(tx *sql.Tx, p *lockedUPI) (bool, error) {
		ok := false
		for _, st := range from {
			ok = ok || st == p.Status
		}
		if !ok {
			return false, errUPIChanged
		}
		// answered_at settles that the host has the money, so they can't dispute
		// it a second time. A closed "no refund" always carries dispute_by.
		_, err := tx.ExecContext(ctx, `UPDATE upi_payments SET status = $2, team_note = $3, team_by = $4, team_at = now(), alerted_at = NULL, updated_at = now(),
			answered_at   = CASE WHEN $2 = 'refund_due' THEN COALESCE(answered_at, now()) ELSE answered_at END,
			refund_due_at = CASE WHEN $2 = 'refund_due' THEN now() ELSE refund_due_at END,
			dispute_by    = CASE $2 WHEN 'refund_due' THEN NULL WHEN 'cancelled' THEN COALESCE(dispute_by, 'host') ELSE dispute_by END
			WHERE booking_id = $1`, bookingID, string(to), note, admin)
		var pe *pq.Error
		if errors.As(err, &pe) && pe.Code == "23505" {
			return false, upiErr(http.StatusConflict, "reference_used", "Another booking already uses this guest's transaction number.")
		}
		return true, err
	})
	if err != nil {
		return err
	}
	if to == models.UPIRefundDue {
		s.notifyUPIAsync(b, upiMailRefundDue)
	}
	return nil
}

// ── Timers ───────────────────────────────────────────────────────────────

// closeUPIRefunds finishes refunds no guest objected to.
func (s *bookingService) closeUPIRefunds(ctx context.Context) error {
	_, err := s.db.ExecContext(ctx, `UPDATE upi_payments SET status = 'refunded', updated_at = now() WHERE status = 'refund_sent' AND refund_sent_at < $1`,
		time.Now().Add(-upiRefundCheckWindow))
	return err
}

// chaseUPIRefunds tells the host and our team, once, that a refund is overdue
// and the host's new UPI bookings have stopped.
func (s *bookingService) chaseUPIRefunds(ctx context.Context) error {
	ids, err := s.upiBookingIDs(ctx, `UPDATE upi_payments SET alerted_at = now() WHERE status = 'refund_due' AND alerted_at IS NULL AND refund_due_at < $1 RETURNING booking_id`,
		time.Now().Add(-upiRefundWindow))
	if err != nil {
		return err
	}
	told := map[uuid.UUID]bool{} // one cancelled event can leave many refunds
	for _, id := range ids {
		b, err := s.GetBooking(ctx, id)
		if err != nil || b == nil {
			log.Printf("[UPI] overdue refund %s: %v", id, err)
			continue
		}
		if told[b.EventID] {
			continue
		}
		told[b.EventID] = true
		s.notifyUPIAsync(b, upiMailRefundOverdue)
		s.emailTeam(ctx, "A host hasn't sent a UPI refund",
			fmt.Sprintf("The refund for booking %s has been due for over 3 days. The host's new UPI bookings are paused. See UPI payments in Admin.", id))
	}
	return nil
}
