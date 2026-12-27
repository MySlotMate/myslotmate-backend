package controller

import (
	"encoding/json"
	"io"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"myslotmate-backend/internal/lib/payment"
	"myslotmate-backend/internal/lib/payout"
	"myslotmate-backend/internal/models"
	"myslotmate-backend/internal/repository"
	"myslotmate-backend/internal/service"

	"github.com/go-chi/chi/v5"
	"github.com/google/uuid"
)

// WebhookController handles callbacks from external payment providers.
type WebhookController struct {
	payoutService   service.PayoutService
	userService     service.UserService
	payoutProvider  payout.Provider
	paymentProvider payment.Provider
	boosts          *service.BoostService // Boost ad budget payments; nil = none
	pro             *service.ProService   // Pro plan payments; nil = none
	whatsapp        repository.WhatsappMessageRepository
	kapsoSecret     string // empty = delivery reports are refused
}

// WithPro routes Pro plan payments to the Pro service before the wallet.
func (c *WebhookController) WithPro(p *service.ProService) *WebhookController {
	c.pro = p
	return c
}

// WithBoost routes Boost budget payments (checkout orders and payment links)
// to the Boost service before the wallet.
func (c *WebhookController) WithBoost(b *service.BoostService) *WebhookController {
	c.boosts = b
	return c
}

// paymentNotes decodes a payment's notes, which Razorpay sends as an object,
// or as [] when there are none.
func paymentNotes(raw json.RawMessage) map[string]string {
	out := map[string]string{}
	_ = json.Unmarshal(raw, &out)
	return out
}

func NewWebhookController(ps service.PayoutService, us service.UserService, payoutProv payout.Provider, paymentProv payment.Provider) *WebhookController {
	return &WebhookController{
		payoutService:   ps,
		userService:     us,
		payoutProvider:  payoutProv,
		paymentProvider: paymentProv,
	}
}

func (c *WebhookController) RegisterRoutes(r chi.Router) {
	r.Route("/webhooks", func(r chi.Router) {
		r.Post("/payout", c.HandlePayoutWebhook)
		r.Post("/payment", c.HandlePaymentWebhook)
		r.Post("/kapso", c.HandleKapsoWebhook)
	})
}

// ── Cashfree payout webhook structures ─────────────────────────────────────

type CashfreeTransferEntity struct {
	TransferID   string `json:"transfer_id"`
	ReferenceID  string `json:"reference_id"`
	Status       string `json:"status"`
	Message      string `json:"message"`
	Reason       string `json:"reason"`
	ErrorMessage string `json:"error_message"`
}

// CashfreePayoutWebhookEvent handles common Cashfree webhook payload shapes.
type CashfreePayoutWebhookEvent struct {
	Event        string                  `json:"event"`
	Type         string                  `json:"type"`
	TransferID   string                  `json:"transfer_id"`
	ReferenceID  string                  `json:"reference_id"`
	Status       string                  `json:"status"`
	Message      string                  `json:"message"`
	Reason       string                  `json:"reason"`
	ErrorMessage string                  `json:"error_message"`
	Data         *CashfreeTransferEntity `json:"data,omitempty"`
	Transfer     *CashfreeTransferEntity `json:"transfer,omitempty"`
}

// mapCashfreeWebhookStatus converts Cashfree event/status to internal status.
func mapCashfreeWebhookStatus(eventName string, status string) string {
	switch strings.ToUpper(strings.TrimSpace(eventName)) {
	case "TRANSFER_SUCCESS", "PAYOUT_SUCCESS", "PAYOUT_PROCESSED":
		return "completed"
	case "TRANSFER_FAILED", "PAYOUT_FAILED":
		return "failed"
	case "TRANSFER_REVERSED", "PAYOUT_REVERSED", "PAYOUT_RETURNED":
		return "reversed"
	case "TRANSFER_PENDING", "TRANSFER_PROCESSING", "PAYOUT_PENDING", "PAYOUT_PROCESSING":
		return "processing"
	}

	switch strings.ToUpper(strings.TrimSpace(status)) {
	case "SUCCESS", "COMPLETED", "PROCESSED":
		return "completed"
	case "FAILED", "REJECTED", "CANCELLED", "CANCELED":
		return "failed"
	case "REVERSED", "RETURNED":
		return "reversed"
	case "PENDING", "PROCESSING", "QUEUED", "INITIATED":
		return "processing"
	default:
		return ""
	}
}

// parsePayoutWebhookEvent decodes a Cashfree Payouts webhook body into the event
// struct. Alerts arrive as JSON; transfer events (TRANSFER_SUCCESS / _FAILED /
// _REVERSED) arrive as x-www-form-urlencoded (e.g.
// event=TRANSFER_FAILED&transferId=...&referenceId=...&reason=...). Form keys use
// camelCase, so map them explicitly.
func parsePayoutWebhookEvent(body []byte) (CashfreePayoutWebhookEvent, error) {
	var event CashfreePayoutWebhookEvent

	if strings.HasPrefix(strings.TrimSpace(string(body)), "{") {
		return event, json.Unmarshal(body, &event)
	}

	vals, err := url.ParseQuery(string(body))
	if err != nil {
		return event, err
	}
	event.Event = pickFirst(vals.Get("event"), vals.Get("type"))
	event.Type = vals.Get("type")
	event.TransferID = pickFirst(vals.Get("transferId"), vals.Get("transfer_id"))
	event.ReferenceID = pickFirst(vals.Get("referenceId"), vals.Get("reference_id"))
	event.Status = pickFirst(vals.Get("status"), vals.Get("event"))
	event.Reason = vals.Get("reason")
	event.ErrorMessage = pickFirst(vals.Get("errorMsg"), vals.Get("error_message"), vals.Get("reason"))
	return event, nil
}

func pickFirst(values ...string) string {
	for _, value := range values {
		trimmed := strings.TrimSpace(value)
		if trimmed != "" {
			return trimmed
		}
	}
	return ""
}

func (c *WebhookController) HandlePayoutWebhook(w http.ResponseWriter, r *http.Request) {
	// 1. Read body
	body, err := io.ReadAll(r.Body)
	if err != nil {
		RespondError(w, http.StatusBadRequest, "Failed to read request body")
		return
	}
	defer r.Body.Close()

	// TEMPORARY diagnostic: log EVERY inbound payout webhook (headers + raw body)
	// so we can confirm whether Cashfree delivers real TRANSFER_* events and what
	// their payload/signature looks like. Remove once transfer webhooks are
	// confirmed finalizing. The signing secret is never logged.
	{
		hdrs := make([]string, 0, len(r.Header))
		for k := range r.Header {
			hdrs = append(hdrs, k)
		}
		sort.Strings(hdrs)
		bodyPreview := payout.RedactAccountNumbers(string(body))
		if len(bodyPreview) > 1500 {
			bodyPreview = bodyPreview[:1500]
		}
		log.Printf("[webhook/payout] INBOUND headers=%v body=%s", hdrs, bodyPreview)
	}

	// 2. Verify Cashfree webhook signature
	signature := pickFirst(
		r.Header.Get("x-webhook-signature"),
		r.Header.Get("X-Webhook-Signature"),
		r.Header.Get("x-cashfree-signature"),
		r.Header.Get("X-Cashfree-Signature"),
	)
	// Cashfree signs timestamp+body; the timestamp arrives in this header.
	timestamp := pickFirst(
		r.Header.Get("x-webhook-timestamp"),
		r.Header.Get("X-Webhook-Timestamp"),
	)
	if !c.payoutProvider.ValidateWebhookSignature(body, signature, timestamp) {
		log.Printf("[webhook/payout] signature rejected (body_len=%d)", len(body))
		RespondError(w, http.StatusUnauthorized, "Invalid webhook signature")
		return
	}

	// 3. Parse Cashfree webhook event — alerts arrive as JSON, transfer events as
	// x-www-form-urlencoded, so handle both.
	event, err := parsePayoutWebhookEvent(body)
	if err != nil {
		RespondError(w, http.StatusBadRequest, "Invalid webhook payload")
		return
	}

	// 4. Map event/status to internal status
	eventName := pickFirst(event.Event, event.Type)
	status := mapCashfreeWebhookStatus(eventName, pickFirst(
		event.Status,
		func() string {
			if event.Data != nil {
				return event.Data.Status
			}
			return ""
		}(),
		func() string {
			if event.Transfer != nil {
				return event.Transfer.Status
			}
			return ""
		}(),
	))
	if status == "" {
		// Unrecognised event — acknowledge so provider doesn't retry
		log.Printf("[webhook] ignoring unhandled cashfree event: %s", eventName)
		RespondSuccess(w, http.StatusOK, map[string]string{"message": "event ignored"})
		return
	}

	// 5. Extract our payment ID from transfer/reference ID.
	paymentIDString := pickFirst(
		event.TransferID,
		event.ReferenceID,
		func() string {
			if event.Data != nil {
				return pickFirst(event.Data.TransferID, event.Data.ReferenceID)
			}
			return ""
		}(),
		func() string {
			if event.Transfer != nil {
				return pickFirst(event.Transfer.TransferID, event.Transfer.ReferenceID)
			}
			return ""
		}(),
	)

	paymentID, err := uuid.Parse(paymentIDString)
	if err != nil {
		log.Printf("[webhook] could not parse transfer/reference ID as UUID: %s", paymentIDString)
		RespondError(w, http.StatusBadRequest, "Invalid transfer/reference ID in payout event")
		return
	}

	// 6. Build error message from available fields
	errMsg := pickFirst(
		event.ErrorMessage,
		event.Reason,
		event.Message,
		func() string {
			if event.Data != nil {
				return pickFirst(event.Data.ErrorMessage, event.Data.Reason, event.Data.Message)
			}
			return ""
		}(),
		func() string {
			if event.Transfer != nil {
				return pickFirst(event.Transfer.ErrorMessage, event.Transfer.Reason, event.Transfer.Message)
			}
			return ""
		}(),
	)

	// 7. Delegate to service layer
	if err := c.payoutService.HandlePayoutWebhook(r.Context(), paymentID, status, errMsg); err != nil {
		log.Printf("[webhook] error processing payout webhook for payment %s: %v", paymentID, err)
		RespondError(w, http.StatusInternalServerError, "Failed to process webhook")
		return
	}

	RespondSuccess(w, http.StatusOK, map[string]string{"message": "webhook processed"})
}

// ── Payment (collection) webhook ────────────────────────────────────────────

// RazorpayPaymentWebhookEvent is the top-level payload for payment.captured /
// payment.failed / refund.processed / refund.failed events. Razorpay puts the
// refund entity under payload.refund instead of payload.payment, so the struct
// carries both.
type RazorpayPaymentWebhookEvent struct {
	Entity    string `json:"entity"` // "event"
	AccountID string `json:"account_id"`
	Event     string `json:"event"` // payment.captured, refund.processed, refund.failed, ...
	Payload   struct {
		Payment struct {
			Entity struct {
				ID      string `json:"id"`       // pay_xxxxx
				OrderID string `json:"order_id"` // order_xxxxx
				// Set on subscription charges, which come as invoices.
				InvoiceID string `json:"invoice_id"`
				Amount  int64  `json:"amount"`
				Status  string `json:"status"` // captured, failed
				// Razorpay sends {} or [] here, so it's decoded leniently (paymentNotes).
				Notes json.RawMessage `json:"notes"`
			} `json:"entity"`
		} `json:"payment"`
		Subscription struct {
			Entity struct {
				ID        string `json:"id"` // sub_xxxxx
				ChargeAt  int64  `json:"charge_at"`
				PaidCount int    `json:"paid_count"`
			} `json:"entity"`
		} `json:"subscription"`
		PaymentLink struct {
			Entity struct {
				ID string `json:"id"` // plink_xxxxx
			} `json:"entity"`
		} `json:"payment_link"`
		Order struct {
			Entity struct {
				ID string `json:"id"`
			} `json:"entity"`
		} `json:"order"`
		Refund struct {
			Entity struct {
				ID                   string `json:"id"`         // rfnd_xxxxx
				PaymentID            string `json:"payment_id"` // pay_xxxxx of the original payment
				Amount               int64  `json:"amount"`
				Status               string `json:"status"` // pending, processed, failed
				ErrorCode            string `json:"error_code"`
				ErrorDescription     string `json:"error_description"`
			} `json:"entity"`
		} `json:"refund"`
	} `json:"payload"`
	CreatedAt int64 `json:"created_at"`
}

func (c *WebhookController) HandlePaymentWebhook(w http.ResponseWriter, r *http.Request) {
	body, err := io.ReadAll(r.Body)
	if err != nil {
		RespondError(w, http.StatusBadRequest, "Failed to read request body")
		return
	}
	defer r.Body.Close()

	signature := r.Header.Get("X-Razorpay-Signature")
	if !c.paymentProvider.ValidateWebhookSignature(body, signature) {
		RespondError(w, http.StatusUnauthorized, "Invalid webhook signature")
		return
	}

	var event RazorpayPaymentWebhookEvent
	if err := json.Unmarshal(body, &event); err != nil {
		RespondError(w, http.StatusBadRequest, "Invalid webhook payload")
		return
	}

	if strings.HasPrefix(event.Event, "subscription.") {
		c.handleSubscription(w, r, &event)
		return
	}

	switch event.Event {
	case "payment.captured":
		orderID := event.Payload.Payment.Entity.OrderID
		paymentID := event.Payload.Payment.Entity.ID
		if orderID == "" || paymentID == "" {
			RespondError(w, http.StatusBadRequest, "Missing order_id or payment id in webhook payload")
			return
		}
		if c.pro != nil {
			handled, err := c.pro.HandleGatewayPayment(r.Context(), orderID, paymentID, event.Payload.Payment.Entity.Amount)
			if err != nil {
				log.Printf("[webhook/payment] pro payment for order %s: %v", orderID, err)
				RespondError(w, http.StatusInternalServerError, "Failed to process payment webhook")
				return
			}
			if handled {
				RespondSuccess(w, http.StatusOK, map[string]string{"message": "pro payment processed"})
				return
			}
		}
		if c.boosts != nil {
			handled, err := c.boosts.HandleGatewayPayment(r.Context(), orderID, "", paymentID,
				event.Payload.Payment.Entity.Amount, paymentNotes(event.Payload.Payment.Entity.Notes))
			if err != nil {
				log.Printf("[webhook/payment] boost payment for order %s: %v", orderID, err)
				RespondError(w, http.StatusInternalServerError, "Failed to process payment webhook")
				return
			}
			if handled {
				RespondSuccess(w, http.StatusOK, map[string]string{"message": "boost payment processed"})
				return
			}
		}
		// A Pro renewal is recorded from subscription.charged, not from here.
		if event.Payload.Payment.Entity.InvoiceID != "" || paymentNotes(event.Payload.Payment.Entity.Notes)["pro_autopay_id"] != "" {
			RespondSuccess(w, http.StatusOK, map[string]string{"message": "subscription payment, handled by its own event"})
			return
		}
		if err := c.userService.CreditWalletFromWebhook(r.Context(), orderID, paymentID); err != nil {
			log.Printf("[webhook/payment] error crediting wallet for order %s: %v", orderID, err)
			RespondError(w, http.StatusInternalServerError, "Failed to process payment webhook")
			return
		}
		RespondSuccess(w, http.StatusOK, map[string]string{"message": "payment webhook processed"})

	case "payment_link.paid":
		// Only Boost budgets use payment links.
		linkID := event.Payload.PaymentLink.Entity.ID
		if c.boosts == nil || linkID == "" {
			RespondSuccess(w, http.StatusOK, map[string]string{"message": "event ignored"})
			return
		}
		orderID := event.Payload.Order.Entity.ID
		if orderID == "" {
			orderID = event.Payload.Payment.Entity.OrderID
		}
		handled, err := c.boosts.HandleGatewayPayment(r.Context(), orderID, linkID, event.Payload.Payment.Entity.ID,
			event.Payload.Payment.Entity.Amount, paymentNotes(event.Payload.Payment.Entity.Notes))
		if err != nil {
			log.Printf("[webhook/payment] boost payment link %s: %v", linkID, err)
			RespondError(w, http.StatusInternalServerError, "Failed to process payment webhook")
			return
		}
		if !handled {
			log.Printf("[webhook/payment] payment link %s is not a Boost payment; ignored", linkID)
		}
		RespondSuccess(w, http.StatusOK, map[string]string{"message": "payment link processed"})

	case "refund.processed", "refund.failed":
		refundID := event.Payload.Refund.Entity.ID
		if refundID == "" {
			RespondError(w, http.StatusBadRequest, "Missing refund id in webhook payload")
			return
		}
		// Map the Razorpay refund status to our PaymentStatus.
		newStatus := models.PaymentStatusCompleted
		reason := ""
		if event.Event == "refund.failed" {
			newStatus = models.PaymentStatusFailed
			reason = event.Payload.Refund.Entity.ErrorDescription
			if reason == "" {
				reason = event.Payload.Refund.Entity.ErrorCode
			}
		}
		if err := c.userService.ApplyRefundWebhook(r.Context(), refundID, newStatus, reason); err != nil {
			log.Printf("[webhook/payment] error applying refund webhook %s: %v", refundID, err)
			RespondError(w, http.StatusInternalServerError, "Failed to process refund webhook")
			return
		}
		RespondSuccess(w, http.StatusOK, map[string]string{"message": "refund webhook processed"})

	default:
		// Other event types (payment.failed, etc.) are not yet handled; respond
		// 200 so Razorpay stops retrying.
		log.Printf("[webhook/payment] ignoring event: %s", event.Event)
		RespondSuccess(w, http.StatusOK, map[string]string{"message": "event ignored"})
	}
}

// handleSubscription passes a subscription event to Pro, the only product with
// automatic renewal.
func (c *WebhookController) handleSubscription(w http.ResponseWriter, r *http.Request, event *RazorpayPaymentWebhookEvent) {
	sub, pay := event.Payload.Subscription.Entity, event.Payload.Payment.Entity
	if c.pro == nil || sub.ID == "" {
		RespondSuccess(w, http.StatusOK, map[string]string{"message": "event ignored"})
		return
	}
	ev := service.ProAutopayEvent{Event: event.Event, SubscriptionID: sub.ID, At: time.Unix(event.CreatedAt, 0),
		PaidCount: sub.PaidCount, PaymentID: pay.ID, OrderID: pay.OrderID, AmountPaise: pay.Amount}
	if sub.ChargeAt > 0 {
		ev.ChargeAt = time.Unix(sub.ChargeAt, 0)
	}
	handled, err := c.pro.HandleAutopayEvent(r.Context(), ev)
	if err != nil {
		log.Printf("[webhook/payment] %s for %s: %v", event.Event, sub.ID, err)
		RespondError(w, http.StatusInternalServerError, "Failed to process subscription webhook")
		return
	}
	if !handled {
		log.Printf("[webhook/payment] %s for %s ignored", event.Event, sub.ID)
	}
	RespondSuccess(w, http.StatusOK, map[string]string{"message": "subscription event processed"})
}
