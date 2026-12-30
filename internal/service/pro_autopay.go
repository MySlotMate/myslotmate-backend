package service

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log"
	"net/http"
	"time"

	"myslotmate-backend/internal/lib/payment"

	"github.com/google/uuid"
)

// Automatic renewal of Pro. The host approves a Razorpay subscription once (UPI
// Autopay or a card) and Razorpay charges every month or year. Each charge
// reaches us as a subscription.charged webhook and adds time, like a one-time
// payment does. The host can turn it off at any time and keeps the time paid for.

// ProAutopay is the host's automatic renewal, as the website shows it.
type ProAutopay struct {
	Status       string     `json:"status"` // active, retrying, paused, failed
	Plan         string     `json:"plan"`
	AmountCents  int64      `json:"amount_cents"`
	NextChargeAt *time.Time `json:"next_charge_at"`
}

// ProAutopayOrder opens the Razorpay checkout that approves the renewal.
type ProAutopayOrder struct {
	AutopayID      uuid.UUID  `json:"autopay_id"`
	KeyID          string     `json:"key_id"`
	SubscriptionID string     `json:"subscription_id"`
	AmountCents    int64      `json:"amount_cents"`
	StartsAt       *time.Time `json:"starts_at"` // first charge; null = charged now
}

// ProAutopayEvent is one report about a subscription, from the webhook or from
// a checkout whose signature was checked.
type ProAutopayEvent struct {
	Event          string // Razorpay's event name, or proAutopayApproved
	SubscriptionID string
	At             time.Time // when it happened
	ChargeAt       time.Time // the next charge, when known
	PaidCount      int       // charges made so far
	// Only on subscription.charged.
	PaymentID   string
	OrderID     string
	AmountPaise int64
}

const proAutopayApproved = "checkout.approved"

// proAutopayStatus is the status each event leads to. Others change nothing.
var proAutopayStatus = map[string]string{
	proAutopayApproved:           "active",
	"subscription.authenticated": "active",
	"subscription.activated":     "active",
	"subscription.charged":       "active",
	"subscription.resumed":       "active",
	"subscription.pending":       "retrying",
	"subscription.halted":        "failed",
	"subscription.paused":        "paused",
	"subscription.cancelled":     "cancelled",
	"subscription.completed":     "ended",
}

func proAutopayLive(status string) bool {
	return status == "active" || status == "retrying" || status == "paused"
}

// autopay is the host's renewal to show: the running one, or one that failed
// and has not been replaced. Nil when there is none.
func (s *ProService) autopay(ctx context.Context, hostID uuid.UUID) (*ProAutopay, error) {
	var a ProAutopay
	err := s.db.QueryRowContext(ctx, `SELECT status, plan, amount_cents, next_charge_at FROM host_pro_autopay
		WHERE host_id = $1 AND status IN ('active', 'retrying', 'paused', 'failed')
		ORDER BY status = 'failed', created_at DESC LIMIT 1`, hostID).Scan(&a.Status, &a.Plan, &a.AmountCents, &a.NextChargeAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return &a, err
}

// refuseIfAutopay stops a second payment while a renewal is running.
func (s *ProService) refuseIfAutopay(ctx context.Context, hostID uuid.UUID) error {
	a, err := s.autopay(ctx, hostID)
	if err != nil {
		return err
	}
	if a != nil && proAutopayLive(a.Status) {
		return &ProError{http.StatusConflict, "autopay_on", "Automatic renewal is already on. Turn it off first to pay another way."}
	}
	return nil
}

// StartAutopay prepares the renewal for the host to approve. Time already paid
// for is kept: the first charge is then when it runs out.
func (s *ProService) StartAutopay(ctx context.Context, userID uuid.UUID, planID string) (*ProAutopayOrder, error) {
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
	// Close earlier tries, so only the newest can be approved.
	if err := s.cancelAutopays(ctx, h.ID, "'created', 'failed'"); err != nil {
		log.Printf("[pro] host %s: close earlier autopay: %v", h.ID, err)
	}

	gatewayPlan, err := s.gatewayPlan(ctx, plan)
	if err != nil {
		return nil, err
	}
	now := time.Now()
	var startsAt *time.Time
	var until time.Time
	err = s.db.QueryRowContext(ctx, `SELECT active_until FROM host_pro WHERE host_id = $1`, h.ID).Scan(&until)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	// Under a day left counts as now: banks need a day's notice of a charge.
	if until.After(now.Add(24 * time.Hour)) {
		startsAt = &until
	}
	id := uuid.New()
	req := payment.SubscriptionRequest{PlanID: gatewayPlan, Cycles: 120 / plan.Months, ExpireBy: now.Add(time.Hour),
		Notes: map[string]string{"pro_autopay_id": id.String(), "plan": plan.ID}}
	if startsAt != nil {
		req.StartAt = *startsAt
	}
	subID, err := s.payments.CreateSubscription(ctx, req)
	if err != nil {
		return nil, fmt.Errorf("create subscription: %w", err)
	}
	if _, err := s.db.ExecContext(ctx, `INSERT INTO host_pro_autopay (id, host_id, plan, amount_cents, razorpay_subscription_id, starts_at)
		VALUES ($1, $2, $3, $4, $5, $6)`, id, h.ID, plan.ID, plan.TotalCents, subID, startsAt); err != nil {
		return nil, err
	}
	return &ProAutopayOrder{AutopayID: id, KeyID: s.payments.GetKeyID(), SubscriptionID: subID, AmountCents: plan.TotalCents, StartsAt: startsAt}, nil
}

// gatewayPlan is Razorpay's plan for our total with GST, made on first use.
func (s *ProService) gatewayPlan(ctx context.Context, plan *ProPlan) (string, error) {
	key := s.payments.GetKeyID()
	var id string
	find := func() error {
		return s.db.QueryRowContext(ctx, `SELECT razorpay_plan_id FROM host_pro_gateway_plans WHERE key_id = $1 AND plan = $2 AND amount_cents = $3`,
			key, plan.ID, plan.TotalCents).Scan(&id)
	}
	err := find()
	if !errors.Is(err, sql.ErrNoRows) {
		return id, err
	}
	if id, err = s.payments.CreatePlan(ctx, payment.PlanRequest{Period: plan.ID, Name: "Myslotmate Pro, " + plan.ID, AmountCents: plan.TotalCents}); err != nil {
		return "", fmt.Errorf("create plan: %w", err)
	}
	if _, err = s.db.ExecContext(ctx, `INSERT INTO host_pro_gateway_plans (key_id, plan, amount_cents, razorpay_plan_id)
		VALUES ($1, $2, $3, $4) ON CONFLICT DO NOTHING`, key, plan.ID, plan.TotalCents, id); err != nil {
		return "", err
	}
	return id, find()
}

// VerifyAutopay checks the checkout signature and turns the renewal on. When
// the first charge was due now, that payment also starts Pro.
func (s *ProService) VerifyAutopay(ctx context.Context, userID, autopayID uuid.UUID, req VerifyRequest) (*ProStatus, error) {
	var subID, planID string
	var amount int64
	var startsAt *time.Time
	err := s.db.QueryRowContext(ctx, `SELECT a.razorpay_subscription_id, a.plan, a.amount_cents, a.starts_at FROM host_pro_autopay a
		JOIN hosts h ON h.id = a.host_id WHERE a.id = $1 AND h.user_id = $2`, autopayID, userID).Scan(&subID, &planID, &amount, &startsAt)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, &ProError{http.StatusNotFound, "payment_not_found", "Payment not found."}
	}
	if err != nil {
		return nil, err
	}
	if !s.payments.VerifySubscriptionSignature(req.PaymentID, subID, req.Signature) {
		return nil, &ProError{http.StatusBadRequest, "invalid_signature", "The payment couldn't be verified."}
	}
	// Razorpay stamps events in whole seconds; keep more here and one from the
	// same second would look older than this.
	ev := ProAutopayEvent{Event: proAutopayApproved, SubscriptionID: subID, At: time.Now().Truncate(time.Second)}
	if startsAt != nil {
		ev.ChargeAt = *startsAt
	} else {
		plan := proPlan(planID)
		if plan == nil {
			return nil, fmt.Errorf("pro autopay %s: unknown plan %q", autopayID, planID)
		}
		ev.ChargeAt = ev.At.AddDate(0, plan.Months, 0)
		ev.PaymentID, ev.PaidCount, ev.AmountPaise = req.PaymentID, 1, amount
	}
	if _, err := s.HandleAutopayEvent(ctx, ev); err != nil {
		return nil, err
	}
	return s.Status(ctx, userID)
}

// CancelAutopay turns the renewal off. Pro stays until the time paid for ends.
func (s *ProService) CancelAutopay(ctx context.Context, userID uuid.UUID) (*ProStatus, error) {
	h, err := s.hosts.GetByUserID(ctx, userID)
	if err != nil {
		return nil, err
	}
	if h != nil {
		if err := s.cancelAutopays(ctx, h.ID, "'created', 'active', 'retrying', 'paused', 'failed'"); err != nil {
			log.Printf("[pro] host %s: cancel autopay: %v", h.ID, err)
			return nil, &ProError{http.StatusBadGateway, "autopay_not_cancelled", "We couldn't turn off automatic renewal just now. Please try again."}
		}
	}
	return s.Status(ctx, userID)
}

// cancelAutopays stops the host's subscriptions in the given statuses (an SQL
// list, never user input). Razorpay goes first, so a row never says cancelled
// while the host can still be charged.
func (s *ProService) cancelAutopays(ctx context.Context, hostID uuid.UUID, statuses string) error {
	rows, err := s.db.QueryContext(ctx, `SELECT razorpay_subscription_id FROM host_pro_autopay WHERE host_id = $1 AND status IN (`+statuses+`)`, hostID)
	if err != nil {
		return err
	}
	var subs []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			rows.Close()
			return err
		}
		subs = append(subs, id)
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return err
	}
	for _, id := range subs {
		if err := s.payments.CancelSubscription(ctx, id); err != nil {
			return err
		}
		if _, err := s.db.ExecContext(ctx, `UPDATE host_pro_autopay SET status = 'cancelled', next_charge_at = NULL, updated_at = now()
			WHERE razorpay_subscription_id = $1`, id); err != nil {
			return err
		}
	}
	return nil
}

// HandleAutopayEvent applies one report. Safe to repeat and to receive out of
// order: a charge counts once, and an older event never undoes a newer status.
// handled is false when the subscription isn't a Pro renewal.
func (s *ProService) HandleAutopayEvent(ctx context.Context, ev ProAutopayEvent) (handled bool, err error) {
	next, known := proAutopayStatus[ev.Event]
	if !known {
		return false, nil
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()

	var id, hostID uuid.UUID
	var planID, status string
	var amount int64
	var startsAt, lastEvent *time.Time
	// Locking the host too keeps two approvals from both going live.
	err = tx.QueryRowContext(ctx, `SELECT a.id, a.host_id, a.plan, a.amount_cents, a.status, a.starts_at, a.last_event_at
		FROM host_pro_autopay a JOIN hosts h ON h.id = a.host_id
		WHERE a.razorpay_subscription_id = $1 FOR UPDATE`, ev.SubscriptionID).Scan(&id, &hostID, &planID, &amount, &status, &startsAt, &lastEvent)
	if errors.Is(err, sql.ErrNoRows) {
		return false, nil
	}
	if err != nil {
		return false, err
	}

	// Money taken always adds time, whatever state the renewal is in.
	if ev.PaymentID != "" && (ev.Event == "subscription.charged" || ev.Event == proAutopayApproved) {
		if err = s.addAutopayCharge(ctx, tx, id, hostID, planID, amount, startsAt != nil, ev); err != nil {
			return true, err
		}
	}

	over := status == "cancelled" || status == "ended"
	stale := lastEvent != nil && ev.At.Before(*lastEvent)
	stopAtGateway := false
	if proAutopayLive(next) && !stale {
		if over {
			// We turned it off but Razorpay is still running it.
			stopAtGateway = status == "cancelled"
		} else if !proAutopayLive(status) {
			var other bool
			if err = tx.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM host_pro_autopay WHERE host_id = $1 AND id <> $2
				AND status IN ('active', 'retrying', 'paused'))`, hostID, id).Scan(&other); err != nil {
				return true, err
			}
			if other {
				next, stopAtGateway = "cancelled", true
			}
		}
	}
	if stopAtGateway {
		if err = s.payments.CancelSubscription(ctx, ev.SubscriptionID); err != nil {
			return true, err // the webhook comes again
		}
	}
	if !over && !stale {
		var chargeAt *time.Time
		if proAutopayLive(next) && !ev.ChargeAt.IsZero() {
			chargeAt = &ev.ChargeAt
		}
		if _, err = tx.ExecContext(ctx, `UPDATE host_pro_autopay SET status = $2, last_event_at = $3, updated_at = now(),
			next_charge_at = CASE WHEN $2 IN ('active', 'retrying', 'paused') THEN COALESCE($4, next_charge_at) END WHERE id = $1`,
			id, next, ev.At, chargeAt); err != nil {
			return true, err
		}
	}
	return true, tx.Commit()
}

// addAutopayCharge records one charge and adds its time, once.
func (s *ProService) addAutopayCharge(ctx context.Context, tx *sql.Tx, autopayID, hostID uuid.UUID, planID string, amount int64, startedLater bool, ev ProAutopayEvent) error {
	if ev.AmountPaise != amount {
		return fmt.Errorf("pro autopay %s: charged %d paise, expected %d", autopayID, ev.AmountPaise, amount)
	}
	// A payment is known by its Razorpay id, and by which charge it was.
	id := uuid.New()
	res, err := tx.ExecContext(ctx, `INSERT INTO host_pro_payments (id, host_id, plan, amount_cents, razorpay_order_id, razorpay_payment_id, autopay_id, autopay_cycle)
		VALUES ($1, $2, $3, $4, NULLIF($5, ''), $6, $7, NULLIF($8, 0)) ON CONFLICT DO NOTHING`,
		id, hostID, planID, amount, ev.OrderID, ev.PaymentID, autopayID, ev.PaidCount)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return err
	}
	// A renewal that lands late continues from the old end date. The first
	// charge of a renewal started today does not: Pro was off until now.
	return s.grant(ctx, tx, id, ev.PaymentID, startedLater || ev.PaidCount > 1)
}
