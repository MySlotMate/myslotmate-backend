package models

import (
	"time"

	"github.com/google/uuid"
)

// UPIPaymentStatus is explained state by state in the upi_payments migration.
type UPIPaymentStatus string

const (
	UPIWaiting     UPIPaymentStatus = "waiting"
	UPIClaimed     UPIPaymentStatus = "claimed"
	UPIReceived    UPIPaymentStatus = "received"
	UPINotReceived UPIPaymentStatus = "not_received"
	UPIExpired     UPIPaymentStatus = "expired"
	UPICancelled   UPIPaymentStatus = "cancelled"
	UPIRefundDue   UPIPaymentStatus = "refund_due"
	// The rest are explained in the upi_refunds migration.
	UPIRefundSent     UPIPaymentStatus = "refund_sent"
	UPIRefundDisputed UPIPaymentStatus = "refund_disputed"
	UPIRefunded       UPIPaymentStatus = "refunded"
)

// UPIPayment is a booking's payment straight to the host's UPI.
type UPIPayment struct {
	BookingID   uuid.UUID        `json:"-"`
	Status      UPIPaymentStatus `json:"status"`
	AmountCents int64            `json:"amount_cents"`
	UPIID       string           `json:"upi_id"`
	PayeeName   string           `json:"payee_name"`
	Reference   *string          `json:"reference"`
	ExpiresAt   time.Time        `json:"expires_at"`
	ClaimedAt   *time.Time       `json:"claimed_at"`
	AnsweredAt  *time.Time       `json:"answered_at"`
	// The host's refund, and who disagreed about it ("host" or "guest").
	RefundReference *string    `json:"refund_reference"`
	RefundSentAt    *time.Time `json:"refund_sent_at"`
	DisputeBy       *string    `json:"dispute_by"`
}
