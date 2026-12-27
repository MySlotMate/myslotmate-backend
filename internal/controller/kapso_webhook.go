package controller

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"io"
	"log"
	"net/http"

	"myslotmate-backend/internal/repository"
)

// WithKapso accepts Kapso's delivery reports, signed with secret.
func (c *WebhookController) WithKapso(repo repository.WhatsappMessageRepository, secret string) *WebhookController {
	c.whatsapp, c.kapsoSecret = repo, secret
	return c
}

// kapsoMessageEvent is the part we use of whatsapp.message.delivered, .read and
// .failed. https://docs.kapso.ai/docs/platform/webhooks/message-events
type kapsoMessageEvent struct {
	Message struct {
		ID    string `json:"id"`
		Kapso struct {
			Direction string `json:"direction"`
			Status    string `json:"status"`
			Statuses  []struct {
				Status string `json:"status"`
				Errors []struct {
					Code    int    `json:"code"`
					Title   string `json:"title"`
					Message string `json:"message"`
				} `json:"errors"`
			} `json:"statuses"`
		} `json:"kapso"`
	} `json:"message"`
}

// HandleKapsoWebhook records whether a WhatsApp message really arrived. Kapso
// answers 200 when it takes a message, and WhatsApp may still refuse it later;
// this is the only place that refusal is reported.
func (c *WebhookController) HandleKapsoWebhook(w http.ResponseWriter, r *http.Request) {
	if c.kapsoSecret == "" || c.whatsapp == nil {
		RespondError(w, http.StatusServiceUnavailable, "KAPSO_WEBHOOK_SECRET is not set")
		return
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, 1<<20))
	if err != nil {
		RespondError(w, http.StatusBadRequest, "Failed to read request body")
		return
	}
	mac := hmac.New(sha256.New, []byte(c.kapsoSecret))
	mac.Write(body)
	if !hmac.Equal([]byte(hex.EncodeToString(mac.Sum(nil))), []byte(r.Header.Get("X-Webhook-Signature"))) {
		RespondError(w, http.StatusUnauthorized, "Invalid webhook signature")
		return
	}

	var ev kapsoMessageEvent
	if err := json.Unmarshal(body, &ev); err != nil {
		RespondError(w, http.StatusBadRequest, "Invalid JSON")
		return
	}
	m := ev.Message
	if m.ID != "" && m.Kapso.Direction != "inbound" {
		switch m.Kapso.Status {
		case "failed":
			var code int
			title := "unknown error"
			for _, s := range m.Kapso.Statuses {
				if s.Status == "failed" && len(s.Errors) > 0 {
					code, title = s.Errors[0].Code, pickFirst(s.Errors[0].Title, s.Errors[0].Message, title)
				}
			}
			var kind string
			if kind, err = c.whatsapp.MarkFailed(r.Context(), m.ID, code, title); err == nil && kind != "" {
				log.Printf("[webhook/kapso] %s message %s was not delivered: %d %s", kind, m.ID, code, title)
			}
		case "delivered", "read":
			err = c.whatsapp.MarkStatus(r.Context(), m.ID, m.Kapso.Status)
		}
	}
	if err != nil {
		// Not 200, so Kapso tries again.
		log.Printf("[webhook/kapso] store status of %s: %v", m.ID, err)
		RespondError(w, http.StatusInternalServerError, "Could not store the status")
		return
	}
	RespondSuccess(w, http.StatusOK, map[string]bool{"received": true})
}
