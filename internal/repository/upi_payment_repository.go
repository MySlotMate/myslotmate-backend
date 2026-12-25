package repository

import (
	"context"

	"myslotmate-backend/internal/models"

	"github.com/google/uuid"
	"github.com/lib/pq"
)

func (r *postgresBookingRepository) AttachUPIPayments(ctx context.Context, bookings ...*models.Booking) error {
	if len(bookings) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, 0, len(bookings))
	for _, b := range bookings {
		ids = append(ids, b.ID)
	}
	rows, err := r.db.QueryContext(ctx, `SELECT booking_id, status, amount_cents, upi_id, payee_name, reference, expires_at, claimed_at, answered_at, refund_reference, refund_sent_at, dispute_by
		FROM upi_payments WHERE booking_id = ANY($1)`, pq.Array(ids))
	if err != nil {
		return err
	}
	defer rows.Close()
	found := map[uuid.UUID]*models.UPIPayment{}
	for rows.Next() {
		p := &models.UPIPayment{}
		if err := rows.Scan(&p.BookingID, &p.Status, &p.AmountCents, &p.UPIID, &p.PayeeName, &p.Reference, &p.ExpiresAt, &p.ClaimedAt, &p.AnsweredAt, &p.RefundReference, &p.RefundSentAt, &p.DisputeBy); err != nil {
			return err
		}
		found[p.BookingID] = p
	}
	for _, b := range bookings {
		b.DirectPayment = found[b.ID]
	}
	return rows.Err()
}

func (r *postgresBookingRepository) HasUPIRefundDue(ctx context.Context, eventID uuid.UUID) (bool, error) {
	var due bool
	err := r.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM upi_payments p JOIN bookings b ON b.id = p.booking_id
		WHERE b.event_id = $1 AND p.status IN ('refund_due', 'refund_sent', 'refund_disputed'))`, eventID).Scan(&due)
	return due, err
}
