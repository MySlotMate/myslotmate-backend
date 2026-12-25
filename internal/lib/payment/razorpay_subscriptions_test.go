package payment

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestSubscriptions(t *testing.T) {
	var got map[string]any
	status := "active"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if u, p, _ := r.BasicAuth(); u != "key" || p != "secret" {
			t.Errorf("auth %q %q", u, p)
		}
		got = nil
		_ = json.NewDecoder(r.Body).Decode(&got)
		switch r.Method + " " + r.URL.Path {
		case "POST /plans":
			_, _ = w.Write([]byte(`{"id":"plan_1"}`))
		case "POST /subscriptions":
			_, _ = w.Write([]byte(`{"id":"sub_1","status":"created"}`))
		case "POST /subscriptions/sub_1/cancel":
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"description":"not cancellable"}}`))
		case "GET /subscriptions/sub_1":
			_, _ = w.Write([]byte(`{"id":"sub_1","status":"` + status + `"}`))
		default:
			t.Errorf("unexpected %s %s", r.Method, r.URL.Path)
		}
	}))
	defer srv.Close()
	old := razorpayBaseURL
	razorpayBaseURL = srv.URL
	defer func() { razorpayBaseURL = old }()

	p := NewRazorpayProvider(RazorpayConfig{KeyID: "key", KeySecret: "secret"})
	ctx := context.Background()
	if id, err := p.CreatePlan(ctx, PlanRequest{Period: "monthly", Name: "Pro", AmountCents: 19900}); err != nil || id != "plan_1" || got["period"] != "monthly" {
		t.Fatalf("plan: %q %v %v", id, err, got)
	}
	if id, err := p.CreateSubscription(ctx, SubscriptionRequest{PlanID: "plan_1", Cycles: 120, ExpireBy: time.Unix(100, 0)}); err != nil || id != "sub_1" {
		t.Fatalf("subscription: %q %v", id, err)
	}
	if _, set := got["start_at"]; set || got["total_count"] != float64(120) {
		t.Fatalf("payload %v", got)
	}
	if err := p.CancelSubscription(ctx, "sub_1"); err == nil {
		t.Fatal("a refused cancel on a running subscription must be an error")
	}
	status = "cancelled"
	if err := p.CancelSubscription(ctx, "sub_1"); err != nil {
		t.Fatalf("already cancelled: %v", err)
	}
	mac := hmac.New(sha256.New, []byte("secret"))
	mac.Write([]byte("pay_1|sub_1"))
	sig := hex.EncodeToString(mac.Sum(nil))
	if !p.VerifySubscriptionSignature("pay_1", "sub_1", sig) || p.VerifySubscriptionSignature("pay_2", "sub_1", sig) {
		t.Fatal("signature check")
	}
}
