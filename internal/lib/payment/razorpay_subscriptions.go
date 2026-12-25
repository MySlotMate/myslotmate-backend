package payment

import (
	"bytes"
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"
)

// Recurring payments with Razorpay Subscriptions: the customer approves once
// (UPI Autopay or a card) and Razorpay charges on schedule.
// API docs: https://razorpay.com/docs/api/payments/subscriptions

// PlanRequest is a price charged every period. Razorpay plans can't be edited.
type PlanRequest struct {
	Period      string // "monthly" or "yearly"
	Name        string
	AmountCents int64
}

// SubscriptionRequest starts a customer on a plan.
type SubscriptionRequest struct {
	PlanID   string
	Cycles   int       // how many charges, at most
	StartAt  time.Time // first charge; zero = as soon as the customer approves
	ExpireBy time.Time // last moment to approve
	Notes    map[string]string
}

// CreatePlan returns the new plan's id (plan_xxxxx).
func (p *RazorpayProvider) CreatePlan(ctx context.Context, req PlanRequest) (string, error) {
	var out struct {
		ID string `json:"id"`
	}
	err := p.call(ctx, http.MethodPost, "/plans", map[string]any{"period": req.Period, "interval": 1,
		"item": map[string]any{"name": req.Name, "amount": req.AmountCents, "currency": "INR"}}, &out)
	return out.ID, err
}

// CreateSubscription returns the new subscription's id (sub_xxxxx). Nothing is
// charged until the customer approves it in checkout.
func (p *RazorpayProvider) CreateSubscription(ctx context.Context, req SubscriptionRequest) (string, error) {
	payload := map[string]any{"plan_id": req.PlanID, "total_count": req.Cycles, "quantity": 1,
		"customer_notify": true, "expire_by": req.ExpireBy.Unix(), "notes": req.Notes}
	if !req.StartAt.IsZero() {
		payload["start_at"] = req.StartAt.Unix()
	}
	var out struct {
		ID string `json:"id"`
	}
	err := p.call(ctx, http.MethodPost, "/subscriptions", payload, &out)
	return out.ID, err
}

// CancelSubscription stops all future charges now. Cancelling one that is
// already over is not an error.
func (p *RazorpayProvider) CancelSubscription(ctx context.Context, id string) error {
	err := p.call(ctx, http.MethodPost, "/subscriptions/"+id+"/cancel", map[string]any{"cancel_at_cycle_end": false}, nil)
	if err == nil {
		return nil
	}
	var sub struct {
		Status string `json:"status"`
	}
	if p.call(ctx, http.MethodGet, "/subscriptions/"+id, nil, &sub) == nil {
		switch sub.Status {
		case "cancelled", "completed", "expired":
			return nil
		}
	}
	return err
}

// VerifySubscriptionSignature checks what checkout returns after approval.
// Razorpay signs payment_id|subscription_id here, the reverse of an order.
func (p *RazorpayProvider) VerifySubscriptionSignature(paymentID, subscriptionID, signature string) bool {
	mac := hmac.New(sha256.New, []byte(p.cfg.KeySecret))
	mac.Write([]byte(paymentID + "|" + subscriptionID))
	return hmac.Equal([]byte(hex.EncodeToString(mac.Sum(nil))), []byte(signature))
}

func (p *RazorpayProvider) call(ctx context.Context, method, path string, payload, out any) error {
	var body io.Reader
	if payload != nil {
		b, err := json.Marshal(payload)
		if err != nil {
			return err
		}
		body = bytes.NewReader(b)
	}
	req, err := http.NewRequestWithContext(ctx, method, razorpayBaseURL+path, body)
	if err != nil {
		return err
	}
	req.SetBasicAuth(p.cfg.KeyID, p.cfg.KeySecret)
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		return fmt.Errorf("razorpay API call failed: %w", err)
	}
	defer resp.Body.Close()
	b, err := io.ReadAll(resp.Body)
	if err != nil {
		return err
	}
	if resp.StatusCode >= 400 {
		return fmt.Errorf("razorpay %s %s (HTTP %d): %s", method, path, resp.StatusCode, b)
	}
	if out == nil {
		return nil
	}
	return json.Unmarshal(b, out)
}
