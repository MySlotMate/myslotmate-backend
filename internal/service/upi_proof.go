package service

import (
	"context"
	"database/sql"
	"errors"
	"net/http"

	"github.com/google/uuid"
)

// UPIProofFolder is where guests' payment screenshots go. It sits under
// hosts/government-ids/ because the bucket policy makes everything else public.
const UPIProofFolder = "hosts/government-ids/upi-proofs/"

var errNoProof = &ProError{http.StatusNotFound, "no_screenshot", "There is no screenshot for this payment."}

// SetProof records the screenshot the guest uploaded for their own booking,
// while the payment can still be claimed or is waiting for the host.
func (s *UPIService) SetProof(ctx context.Context, guestID, bookingID uuid.UUID, key string) error {
	res, err := s.db.ExecContext(ctx, `UPDATE upi_payments p SET proof_key = $3, updated_at = now() FROM bookings b
		WHERE b.id = p.booking_id AND p.booking_id = $1 AND b.user_id = $2
		AND p.status IN ('waiting', 'claimed', 'not_received', 'expired')`, bookingID, guestID, key)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return errors.Join(err, &ProError{http.StatusNotFound, "not_found", "No payment to add a screenshot to."})
	}
	return nil
}

// ProofKey is the screenshot's key, for the event owner only.
func (s *UPIService) ProofKey(ctx context.Context, hostUserID, bookingID uuid.UUID) (string, error) {
	var key string
	err := s.db.QueryRowContext(ctx, `SELECT p.proof_key FROM upi_payments p
		JOIN bookings b ON b.id = p.booking_id JOIN events e ON e.id = b.event_id JOIN hosts h ON h.id = e.host_id
		WHERE p.booking_id = $1 AND h.user_id = $2 AND p.proof_key IS NOT NULL`, bookingID, hostUserID).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return "", errNoProof
	}
	return key, err
}
