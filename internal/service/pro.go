package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"net/http"
	"strings"
	"time"

	"myslotmate-backend/internal/lib/payment"
	"myslotmate-backend/internal/models"
	"myslotmate-backend/internal/repository"

	"github.com/google/uuid"
)

// Host Pro: a plan any host can buy to unlock co-hosting, coupons and discounts,
// private events and guest list upload. It is separate from verification:
// Pro never lets an unapproved host charge guests (see free_host.go).
//
// The lock is on making something new. What a host already has (a private
// event, codes, co-hosts) keeps working when Pro ends, so guests who already
// hold a code or an invite are never turned away.

// ProPlan is one way to pay. PriceCents is before GST; the host is charged
// TotalCents. Both are filled in by plans.
type ProPlan struct {
	ID         string `json:"id"`
	PriceCents int64  `json:"price_cents"`
	GSTCents   int64  `json:"gst_cents"`
	TotalCents int64  `json:"total_cents"`
	Months     int    `json:"months"`
}

// ProPlans: ₹199 a month, or ₹1,999 a year (16% less than 12 months). GST is
// extra. The website's public pages repeat these in src/lib/pro.ts.
var ProPlans = []ProPlan{
	{ID: "monthly", PriceCents: 19900, Months: 1},
	{ID: "yearly", PriceCents: 199900, Months: 12},
}

func proPlan(id string) *ProPlan {
	for i := range ProPlans {
		if ProPlans[i].ID == id {
			return &ProPlans[i]
		}
	}
	return nil
}

// plans is ProPlans with GST added, at the rate our invoices use.
func (s *ProService) plans(ctx context.Context) ([]ProPlan, error) {
	settings, err := repository.NewBillingRepository(s.db).GetSettings(ctx)
	if err != nil {
		return nil, fmt.Errorf("pro: load GST rate: %w", err)
	}
	out := make([]ProPlan, len(ProPlans))
	for i, p := range ProPlans {
		p.GSTCents = budgetGST(p.PriceCents, settings.GSTRateBps)
		p.TotalCents = p.PriceCents + p.GSTCents
		out[i] = p
	}
	return out, nil
}

// quote is the plan a host asked to buy, with its total.
func (s *ProService) quote(ctx context.Context, id string) (*ProPlan, error) {
	plans, err := s.plans(ctx)
	if err != nil {
		return nil, err
	}
	for i := range plans {
		if plans[i].ID == id {
			return &plans[i], nil
		}
	}
	return nil, &ProError{http.StatusBadRequest, "unknown_plan", "Choose the monthly or yearly plan."}
}

// ProFeature is a feature locked behind Pro; the value finishes the sentence
// "… with Pro" shown to a host without it.
type ProFeature string

const (
	ProCoHosting    ProFeature = "Invite co-hosts"
	ProCodes        ProFeature = "Create coupons and discounts"
	ProPrivateEvent ProFeature = "Make events private"
	ProGuestUpload  ProFeature = "Upload a guest list"
	ProDirectUPI    ProFeature = "Get paid straight to your UPI"
)

// ProError is a refusal the website can act on by its code.
type ProError struct {
	Status  int
	Code    string
	Message string
}

func (e *ProError) Error() string { return e.Message }

// ProPayments is the part of the payment provider Pro needs.
type ProPayments interface {
	CreateOrder(ctx context.Context, req payment.OrderRequest) (*payment.OrderResponse, error)
	VerifyPaymentSignature(req payment.VerifyRequest) bool
	GetKeyID() string

	CreatePlan(ctx context.Context, req payment.PlanRequest) (string, error)
	CreateSubscription(ctx context.Context, req payment.SubscriptionRequest) (string, error)
	CancelSubscription(ctx context.Context, id string) error
	VerifySubscriptionSignature(paymentID, subscriptionID, signature string) bool
}

type ProService struct {
	db       *sql.DB
	users    repository.UserRepository
	hosts    repository.HostRepository
	payments ProPayments
}

func NewProService(db *sql.DB, ur repository.UserRepository, hr repository.HostRepository, p ProPayments) *ProService {
	return &ProService{db: db, users: ur, hosts: hr, payments: p}
}

// ProPayment is one paid period, for the host's payment list.
type ProPayment struct {
	ID          uuid.UUID `json:"id"`
	Plan        string    `json:"plan"`
	AmountCents int64     `json:"amount_cents"`
	PaidAt      time.Time `json:"paid_at"`
	PeriodFrom  time.Time `json:"period_from"`
	PeriodUntil time.Time `json:"period_until"`
	// The tax invoice, when billing is on.
	InvoiceID     *uuid.UUID `json:"invoice_id"`
	InvoiceNumber *string    `json:"invoice_number"`
}

type ProStatus struct {
	// Available: Pro is open to this host (see pro_switch.go). When it isn't
	// and there is no active plan, the website shows no Pro at all.
	Available   bool         `json:"available"`
	Active      bool         `json:"active"`
	Plan        *string      `json:"plan"`
	ActiveUntil *time.Time   `json:"active_until"`
	Autopay     *ProAutopay  `json:"autopay"`
	Plans       []ProPlan    `json:"plans"`
	Payments    []ProPayment `json:"payments"`
}

// Status is the host's plan. Someone who has not hosted yet has none.
func (s *ProService) Status(ctx context.Context, userID uuid.UUID) (*ProStatus, error) {
	plans, err := s.plans(ctx)
	if err != nil {
		return nil, err
	}
	out := &ProStatus{Plans: plans, Payments: []ProPayment{}}
	h, err := s.hosts.GetByUserID(ctx, userID)
	if err != nil {
		return nil, err
	}
	if h == nil {
		out.Available, err = s.open(ctx, uuid.Nil)
		return out, err
	}
	if out.Available, err = s.open(ctx, h.ID); err != nil {
		return nil, err
	}
	var plan string
	var until time.Time
	var active bool
	err = s.db.QueryRowContext(ctx, `SELECT plan, active_until, host_pro_active(host_id) FROM host_pro WHERE host_id = $1`, h.ID).Scan(&plan, &until, &active)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if err == nil {
		out.Plan, out.ActiveUntil, out.Active = &plan, &until, active
	}
	if out.Autopay, err = s.autopay(ctx, h.ID); err != nil {
		return nil, err
	}
	rows, err := s.db.QueryContext(ctx, `
		SELECT p.id, p.plan, p.amount_cents, p.paid_at, p.period_from, p.period_until, i.id, i.number
		FROM host_pro_payments p
		LEFT JOIN invoices i ON i.source_type = 'host_pro' AND i.source_id = p.id AND i.kind = 'invoice'
		WHERE p.host_id = $1 AND p.status = 'paid' ORDER BY p.paid_at DESC`, h.ID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var p ProPayment
		if err := rows.Scan(&p.ID, &p.Plan, &p.AmountCents, &p.PaidAt, &p.PeriodFrom, &p.PeriodUntil, &p.InvoiceID, &p.InvoiceNumber); err != nil {
			return nil, err
		}
		out.Payments = append(out.Payments, p)
	}
	return out, rows.Err()
}

// Require refuses a host without an active plan, once Pro is open to them.
func (s *ProService) Require(ctx context.Context, hostID uuid.UUID, f ProFeature) error {
	var ok bool
	if err := s.db.QueryRowContext(ctx, `SELECT host_pro_active($1) OR NOT `+proOpenSQL, hostID).Scan(&ok); err != nil {
		return err
	}
	if !ok {
		return &ProError{http.StatusForbidden, "pro_required", string(f) + " with Pro."}
	}
	return nil
}

// ProOrder opens the Razorpay checkout.
type ProOrder struct {
	PaymentID   uuid.UUID `json:"payment_id"`
	KeyID       string    `json:"key_id"`
	OrderID     string    `json:"order_id"`
	AmountCents int64     `json:"amount_cents"`
	Currency    string    `json:"currency"`
}

func (s *ProService) Checkout(ctx context.Context, userID uuid.UUID, planID string) (*ProOrder, error) {
	plan, err := s.quote(ctx, planID)
	if err != nil {
		return nil, err
	}
	h, err := EnsureHost(ctx, s.users, s.hosts, userID)
	if err != nil {
		return nil, err
	}
	if err := s.refuseIfClosed(ctx, h.ID); err != nil {
		return nil, err
	}
	if err := s.refuseIfAutopay(ctx, h.ID); err != nil {
		return nil, err
	}
	id := uuid.New()
	order, err := s.payments.CreateOrder(ctx, payment.OrderRequest{AmountCents: plan.TotalCents, Currency: "INR",
		ReceiptID: "pro_" + strings.ReplaceAll(id.String(), "-", ""),
		Notes:     map[string]string{"pro_payment_id": id.String(), "plan": plan.ID}})
	if err != nil {
		return nil, fmt.Errorf("create order: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO host_pro_payments (id, host_id, plan, amount_cents, razorpay_order_id) VALUES ($1, $2, $3, $4, $5)`,
		id, h.ID, plan.ID, plan.TotalCents, order.OrderID); err != nil {
		return nil, err
	}
	return &ProOrder{PaymentID: id, KeyID: s.payments.GetKeyID(), OrderID: order.OrderID, AmountCents: plan.TotalCents, Currency: "INR"}, nil
}

// Verify checks the checkout signature and starts (or extends) Pro.
func (s *ProService) Verify(ctx context.Context, userID, paymentID uuid.UUID, req VerifyRequest) (*ProStatus, error) {
	var orderID string
	err := s.db.QueryRowContext(ctx, `SELECT p.razorpay_order_id FROM host_pro_payments p JOIN hosts h ON h.id = p.host_id
		WHERE p.id = $1 AND h.user_id = $2`, paymentID, userID).Scan(&orderID)
	if errors.Is(err, sql.ErrNoRows) || err == nil && orderID != req.OrderID {
		return nil, &ProError{http.StatusNotFound, "payment_not_found", "Payment not found."}
	}
	if err != nil {
		return nil, err
	}
	if !s.payments.VerifyPaymentSignature(payment.VerifyRequest{OrderID: req.OrderID, PaymentID: req.PaymentID, Signature: req.Signature}) {
		return nil, &ProError{http.StatusBadRequest, "invalid_signature", "The payment couldn't be verified."}
	}
	if _, err := s.markPaid(ctx, req.OrderID, req.PaymentID, 0); err != nil {
		return nil, err
	}
	return s.Status(ctx, userID)
}

// HandleGatewayPayment is the webhook path, for a host who paid but closed the
// page. handled is false when the order isn't a Pro payment.
func (s *ProService) HandleGatewayPayment(ctx context.Context, orderID, gatewayPaymentID string, amountPaise int64) (bool, error) {
	return s.markPaid(ctx, orderID, gatewayPaymentID, amountPaise)
}

// markPaid records the payment and adds its months. Safe to repeat: only the
// first call for a payment adds time. amountPaise 0 means not reported.
func (s *ProService) markPaid(ctx context.Context, orderID, gatewayPaymentID string, amountPaise int64) (found bool, err error) {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	var id uuid.UUID
	var status string
	var amount int64
	err = tx.QueryRowContext(ctx, `SELECT id, amount_cents, status FROM host_pro_payments
		WHERE razorpay_order_id = $1 FOR UPDATE`, orderID).Scan(&id, &amount, &status)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	if status == "paid" {
		return true, nil
	}
	if amountPaise > 0 && amountPaise != amount {
		return true, fmt.Errorf("pro payment %s: paid %d paise, expected %d", id, amountPaise, amount)
	}
	if err = s.grant(ctx, tx, id, gatewayPaymentID, false); err != nil {
		return true, err
	}
	// Paying by hand settles a renewal that failed.
	if _, err = tx.ExecContext(ctx, `UPDATE host_pro_autopay SET status = 'ended', updated_at = now()
		WHERE status = 'failed' AND host_id = (SELECT host_id FROM host_pro_payments WHERE id = $1)`, id); err != nil {
		return true, err
	}
	return true, tx.Commit()
}

// grant marks a payment paid, adds its months and issues the invoice.
// lateRenewal continues from an end date up to 4 days ago (as long as
// host_pro_active keeps Pro on), so late charges don't shift the dates.
func (s *ProService) grant(ctx context.Context, tx *sql.Tx, id uuid.UUID, gatewayPaymentID string, lateRenewal bool) error {
	var hostID, userID uuid.UUID
	var planID string
	var amount int64
	if err := tx.QueryRowContext(ctx, `SELECT p.host_id, h.user_id, p.plan, p.amount_cents
		FROM host_pro_payments p JOIN hosts h ON h.id = p.host_id WHERE p.id = $1`, id).Scan(&hostID, &userID, &planID, &amount); err != nil {
		return err
	}
	plan := proPlan(planID)
	if plan == nil {
		return fmt.Errorf("pro payment %s: unknown plan %q", id, planID)
	}
	graceDays := 0
	if lateRenewal {
		graceDays = 4
	}

	// The upsert locks the host's row, so two payments at once both count.
	// Time left is kept: a new period starts when the current one ends.
	var from, until time.Time
	if err := tx.QueryRowContext(ctx, `
		INSERT INTO host_pro (host_id, plan, active_until) VALUES ($1, $2, now() + make_interval(months => $3))
		ON CONFLICT (host_id) DO UPDATE SET plan = EXCLUDED.plan, updated_at = now(),
			active_until = CASE WHEN host_pro.active_until > now() - make_interval(days => $4) THEN host_pro.active_until ELSE now() END + make_interval(months => $3)
		RETURNING active_until`, hostID, plan.ID, plan.Months, graceDays).Scan(&until); err != nil {
		return err
	}
	if err := tx.QueryRowContext(ctx, `
		UPDATE host_pro_payments SET status = 'paid', razorpay_payment_id = $2, paid_at = now(),
			period_until = $3::timestamptz, period_from = $3::timestamptz - make_interval(months => $4)
		WHERE id = $1 RETURNING period_from`, id, gatewayPaymentID, until, plan.Months).Scan(&from); err != nil {
		return err
	}
	_, err := issueFeeInvoice(ctx, tx, FeeSale{SourceType: models.InvoiceSourceHostPro, SourceID: id, UserID: userID, FeeCents: amount,
		Description: fmt.Sprintf("Myslotmate Pro, %s: %s to %s", plan.ID, from.In(istZone).Format("2 Jan 2006"), until.In(istZone).Format("2 Jan 2006"))})
	return err
}
