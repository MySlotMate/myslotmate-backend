package notification

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"mime/multipart"
	"net"
	"net/http"
	"net/textproto"
	"strings"
	"time"

	"myslotmate-backend/internal/repository"

	"github.com/google/uuid"
)

// KapsoClient handles integration with Kapso AI for WhatsApp notifications
type KapsoClient struct {
	apiKey        string
	phoneNumberID string
	httpClient    *http.Client
	baseURL       string

	// OnResult hears about every message handed to Kapso: its WhatsApp id, or
	// the error when it was refused. Nil = nobody listens.
	OnResult func(ctx context.Context, r SendResult)
}

// SendResult is the outcome of one send. No error means Kapso took the message,
// not that it arrived: delivery is reported later through Kapso's webhook.
type SendResult struct {
	Kind      string    // repository.WhatsappKind*
	BookingID uuid.UUID // uuid.Nil when the message isn't about a booking
	MessageID string
	Err       error
}

// ErrMaybeSent means Kapso never answered, so the message may be on its way.
// Sending it again could deliver it twice.
var ErrMaybeSent = errors.New("no answer from Kapso; the message may have been sent")

// refusedError is Kapso or WhatsApp turning a message down (HTTP 4xx): it was
// certainly not sent, and the same request would be refused again.
type refusedError struct{ msg string }

func (e *refusedError) Error() string { return e.msg }

type sendRefKey struct{}

// forBooking labels the sends made with the returned context, so a later
// delivery failure can be traced back to the booking.
func forBooking(ctx context.Context, kind string, bookingID uuid.UUID) context.Context {
	return context.WithValue(ctx, sendRefKey{}, SendResult{Kind: kind, BookingID: bookingID})
}

func (c *KapsoClient) report(ctx context.Context, messageID string, err error) {
	if c.OnResult == nil {
		return
	}
	r, ok := ctx.Value(sendRefKey{}).(SendResult)
	if !ok {
		r.Kind = repository.WhatsappKindOther
	}
	r.MessageID, r.Err = messageID, err
	// Record it even when the caller has given up waiting.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 5*time.Second)
	defer cancel()
	c.OnResult(ctx, r)
}

// NewKapsoClient creates and returns a new KapsoClient
func NewKapsoClient(apiKey, phoneNumberID string) *KapsoClient {
	return &KapsoClient{
		apiKey:        apiKey,
		phoneNumberID: phoneNumberID,
		baseURL:       "https://api.kapso.ai/meta/whatsapp/v24.0",
		httpClient: &http.Client{
			Timeout: 30 * time.Second,
		},
	}
}

// formatKapsoPhone formats a phone number for the Kapso WhatsApp API.
// It removes any non-digit character, strips a leading 0, and adds 91 (for India) if the length is 10.
func formatKapsoPhone(phone string) string {
	cleaned := ""
	for _, ch := range phone {
		if ch >= '0' && ch <= '9' {
			cleaned += string(ch)
		}
	}

	// Remove leading zero if present
	if strings.HasPrefix(cleaned, "0") {
		cleaned = cleaned[1:]
	}

	// If length is 10, prefix with 91 (India)
	if len(cleaned) == 10 {
		cleaned = "91" + cleaned
	}

	return cleaned
}

func escapeQuotes(s string) string {
	return strings.NewReplacer("\\", "\\\\", `"`, "\\\"").Replace(s)
}

// UploadMedia uploads media (like a PDF ticket) to Kapso meta API.
// Returns the uploaded media ID.
func (c *KapsoClient) UploadMedia(ctx context.Context, fileName string, fileBytes []byte) (id string, err error) {
	defer func() {
		if err != nil {
			c.report(ctx, "", err)
		}
	}()
	body := &bytes.Buffer{}
	writer := multipart.NewWriter(body)

	// Add messaging_product field
	if err := writer.WriteField("messaging_product", "whatsapp"); err != nil {
		return "", fmt.Errorf("failed to write form field: %w", err)
	}

	// Add file field with explicit Content-Type
	h := make(textproto.MIMEHeader)
	h.Set("Content-Disposition", fmt.Sprintf(`form-data; name="file"; filename="%s"`, escapeQuotes(fileName)))
	h.Set("Content-Type", "application/pdf")
	part, err := writer.CreatePart(h)
	if err != nil {
		return "", fmt.Errorf("failed to create form file: %w", err)
	}
	if _, err := part.Write(fileBytes); err != nil {
		return "", fmt.Errorf("failed to write file to part: %w", err)
	}

	if err := writer.Close(); err != nil {
		return "", fmt.Errorf("failed to close writer: %w", err)
	}

	url := fmt.Sprintf("%s/%s/media", c.baseURL, c.phoneNumberID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, body)
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("X-API-Key", c.apiKey)
	req.Header.Set("Content-Type", writer.FormDataContentType())

	resp, err := c.httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("http request failed: %w", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		return "", fmt.Errorf("upload media returned status %d: %s", resp.StatusCode, string(respBody))
	}

	var res struct {
		ID string `json:"id"`
	}
	if err := json.Unmarshal(respBody, &res); err != nil {
		return "", fmt.Errorf("failed to parse upload response: %w", err)
	}

	if res.ID == "" {
		return "", fmt.Errorf("empty media ID in response")
	}

	return res.ID, nil
}

// SendDocumentMessage sends a document message to a user
func (c *KapsoClient) SendDocumentMessage(ctx context.Context, to string, mediaID string, filename string, caption string) error {
	payload := map[string]interface{}{
		"messaging_product": "whatsapp",
		"recipient_type":    "individual",
		"to":                formatKapsoPhone(to),
		"type":              "document",
		"document": map[string]string{
			"id":       mediaID,
			"caption":  caption,
			"filename": filename,
		},
	}

	return c.sendPayload(ctx, payload)
}

// SendTextMessage sends a text message to a user
func (c *KapsoClient) SendTextMessage(ctx context.Context, to string, body string) error {
	payload := map[string]interface{}{
		"messaging_product": "whatsapp",
		"recipient_type":    "individual",
		"to":                formatKapsoPhone(to),
		"type":              "text",
		"text": map[string]string{
			"body": body,
		},
	}

	return c.sendPayload(ctx, payload)
}

// TemplateComponent represents a component in a WhatsApp template message
type TemplateComponent struct {
	Type       string              `json:"type"` // "header", "body", "button"
	SubType    string              `json:"sub_type,omitempty"`
	Index      string              `json:"index,omitempty"`
	Parameters []TemplateParameter `json:"parameters"`
}

// TemplateParameter represents a parameter inside a TemplateComponent
type TemplateParameter struct {
	Type          string            `json:"type"` // "text", "currency", "date_time", "image", "document", "video"
	Text          string            `json:"text,omitempty"`
	ParameterName string            `json:"parameter_name,omitempty"` // For templates that use named parameters
	Currency      *TemplateCurrency `json:"currency,omitempty"`
	DateTime      *TemplateDateTime `json:"date_time,omitempty"`
	Image         *TemplateMedia    `json:"image,omitempty"`
	Document      *TemplateMedia    `json:"document,omitempty"`
	Video         *TemplateMedia    `json:"video,omitempty"`
}

// TemplateCurrency represents currency parameter structure
type TemplateCurrency struct {
	FallbackValue string `json:"fallback_value"`
	Code          string `json:"code"`
	Amount1000    int    `json:"amount_1000"`
}

// TemplateDateTime represents datetime parameter structure
type TemplateDateTime struct {
	FallbackValue string `json:"fallback_value"`
}

// TemplateMedia represents media parameters structure (ID or external link)
type TemplateMedia struct {
	ID       string `json:"id,omitempty"`
	Link     string `json:"link,omitempty"`
	Filename string `json:"filename,omitempty"`
}

// SendTemplateMessage sends a WhatsApp template message
func (c *KapsoClient) SendTemplateMessage(ctx context.Context, to string, templateName string, languageCode string, components []TemplateComponent) error {
	payload := map[string]interface{}{
		"messaging_product": "whatsapp",
		"recipient_type":    "individual",
		"to":                formatKapsoPhone(to),
		"type":              "template",
		"template": map[string]interface{}{
			"name": templateName,
			"language": map[string]string{
				"code": languageCode,
			},
			"components": components,
		},
	}

	return c.sendPayload(ctx, payload)
}

// sendPayload sends JSON payload to Kapso meta messages API
func (c *KapsoClient) sendPayload(ctx context.Context, payload interface{}) error {
	id, err := c.postMessage(ctx, payload)
	c.report(ctx, id, err)
	return err
}

// postMessage returns the WhatsApp id of the accepted message.
func (c *KapsoClient) postMessage(ctx context.Context, payload interface{}) (string, error) {
	body, err := json.Marshal(payload)
	if err != nil {
		return "", fmt.Errorf("failed to marshal request: %w", err)
	}

	url := fmt.Sprintf("%s/%s/messages", c.baseURL, c.phoneNumberID)
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(body))
	if err != nil {
		return "", fmt.Errorf("failed to create request: %w", err)
	}

	req.Header.Set("X-API-Key", c.apiKey)
	req.Header.Set("Content-Type", "application/json")

	resp, err := c.httpClient.Do(req)
	if err != nil {
		var ne net.Error
		if errors.As(err, &ne) && ne.Timeout() {
			return "", fmt.Errorf("%w: %v", ErrMaybeSent, err)
		}
		return "", fmt.Errorf("http request failed: %w", err)
	}
	defer resp.Body.Close()

	respBody, _ := io.ReadAll(resp.Body)
	if resp.StatusCode != http.StatusOK && resp.StatusCode != http.StatusCreated {
		msg := fmt.Sprintf("send message returned status %d: %s", resp.StatusCode, string(respBody))
		if resp.StatusCode/100 == 4 && resp.StatusCode != http.StatusTooManyRequests {
			return "", &refusedError{msg}
		}
		return "", errors.New(msg)
	}

	var res struct {
		Messages []struct {
			ID string `json:"id"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(respBody, &res); err != nil || len(res.Messages) == 0 || res.Messages[0].ID == "" {
		// The message was taken, so this is not a failure to retry; it just
		// can't be tracked.
		log.Printf("[KAPSO] accepted a message without a readable id")
		return "", nil
	}
	return res.Messages[0].ID, nil
}

// SendTicketTemplateMessage sends a booking ticket template message
func (c *KapsoClient) SendTicketTemplateMessage(ctx context.Context, to string, mediaID string, filename string, templateName string, languageCode string, userName string, eventName string) error {
	components := []TemplateComponent{
		{
			Type: "header",
			Parameters: []TemplateParameter{
				{
					Type: "document",
					Document: &TemplateMedia{
						ID:       mediaID,
						Filename: filename,
					},
				},
			},
		},
		{
			Type: "body",
			Parameters: []TemplateParameter{
				textParam("name", userName),
				textParam("event_name", eventName),
			},
		},
	}

	return c.SendTemplateMessage(ctx, to, templateName, languageCode, components)
}

// SendBodyTemplateMessage sends a template whose only variables are named text
// parameters in its body.
func (c *KapsoClient) SendBodyTemplateMessage(ctx context.Context, to, templateName, languageCode string, params ...TemplateParameter) error {
	return c.SendTemplateMessage(ctx, to, templateName, languageCode, []TemplateComponent{{Type: "body", Parameters: params}})
}

// textParam is a named text parameter. WhatsApp refuses a template whose
// parameter is empty or holds line breaks, tabs or long runs of spaces, so the
// value is flattened to one line first.
func textParam(name, value string) TemplateParameter {
	value = strings.Join(strings.Fields(value), " ")
	if value == "" {
		value = "-"
		if name == "name" {
			value = "there"
		}
	}
	return TemplateParameter{Type: "text", ParameterName: name, Text: value}
}
