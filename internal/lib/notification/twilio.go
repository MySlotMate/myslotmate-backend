package notification

import (
	"context"
	"errors"
	"fmt"
	"log"
	"myslotmate-backend/internal/config"
	"myslotmate-backend/internal/lib/timeutil"
	"myslotmate-backend/internal/models"
	"myslotmate-backend/internal/repository"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/twilio/twilio-go"
	twilioapiv2010 "github.com/twilio/twilio-go/rest/api/v2010"
)

// BookingFeeReceipt returns a booking's platform fee receipt PDF to attach to
// its confirmation email, or nil when it has none. Set at startup by the
// billing service (this package can't import it).
var BookingFeeReceipt func(ctx context.Context, bookingID uuid.UUID) (*Attachment, error)

// TwilioNotificationService handles SMS and WhatsApp notifications via Twilio
type TwilioNotificationService struct {
	cfg         *config.TwilioConfig
	client      *twilio.RestClient
	bookingRepo repository.BookingRepository
	eventRepo   repository.EventRepository
	userRepo    repository.UserRepository
	emailSvc    *EmailService
	kapsoClient *KapsoClient
	kapsoCfg    *config.KapsoConfig

	// FrontendBaseURL is the public site root for links in messages
	// (FRONTEND_BASE_URL). Empty falls back to https://myslotmate.com.
	FrontendBaseURL string
}

// siteURL is the public site root, without a trailing slash.
func (s *TwilioNotificationService) siteURL() string {
	if u := strings.TrimRight(s.FrontendBaseURL, "/"); u != "" {
		return u
	}
	return "https://myslotmate.com"
}

// formatPhoneNumber ensures phone number has country code (+91 for India)
// Input: "9876543210" or "09876543210"
// Output: "+919876543210"
func formatPhoneNumber(phoneNumber string) string {
	// Remove any spaces or special characters except digits and +
	phoneNumber = strings.TrimSpace(phoneNumber)

	// If already has +91, return as is
	if strings.HasPrefix(phoneNumber, "+91") {
		return phoneNumber
	}

	// If starts with 0, remove it (common Indian format)
	if strings.HasPrefix(phoneNumber, "0") {
		phoneNumber = phoneNumber[1:]
	}

	// If starts with +, just ensure it's formatted right (shouldn't happen for India but handle it)
	if strings.HasPrefix(phoneNumber, "+") {
		return phoneNumber
	}

	// Add +91 prefix for India
	return "+91" + phoneNumber
}

// NotificationService interface defines methods for sending notifications
type NotificationService interface {
	SendBookingConfirmationWhatsapp(ctx context.Context, booking *models.Booking, user *models.User, event *models.Event) error
	SendBookingConfirmationWhatsappWithPDF(ctx context.Context, booking *models.Booking, user *models.User, event *models.Event, fileName string, pdfBytes []byte) error
	SendBookingConfirmationEmail(ctx context.Context, booking *models.Booking, user *models.User, event *models.Event) error
	SendEventReminderWhatsapp(ctx context.Context, booking *models.Booking, user *models.User, event *models.Event) error
	SendEventReminderEmail(ctx context.Context, booking *models.Booking, user *models.User, event *models.Event) error
	SendSMS(ctx context.Context, to string, body string) error
	GetKapsoClient() *KapsoClient
	SendCustomEmail(ctx context.Context, to string, subject string, htmlBody string) error
	SendAdminHostPendingAlert(ctx context.Context, hostName string, hostCity string, hostPhone string, adminPhoneNumbers []string) error
	// SendAnnouncementWhatsapp sends an admin's own words to a guest of an event.
	SendAnnouncementWhatsapp(ctx context.Context, phone, userName, eventTitle, message string) error
	// RSVP join requests — see the implementations for the delivery strategy.
	SendJoinRequestReceivedWhatsapp(ctx context.Context, hostPhone, hostName, guestName, eventTitle string) error
	SendJoinRequestApprovedWhatsapp(ctx context.Context, guestPhone, guestName, eventTitle string) error
	// SendEventPromoWhatsapp markets an upcoming event to a user who has not
	// booked anything — template only, no plain-text fallback (see the comment
	// on the implementation).
	SendEventPromoWhatsapp(ctx context.Context, phone, userName, eventTitle, eventSlug, imageURL string) error
	// SendPassConfirmationWhatsapp tells a guest their monthly pass is live and
	// how many sessions it holds (0 = every session until it expires).
	SendPassConfirmationWhatsapp(ctx context.Context, phone, userName, eventTitle string, sessionsIncluded int, validUntil time.Time) error
	// SendPassExpiringWhatsapp reminds a guest to use the sessions left on a
	// pass before it runs out (sessionsLeft 0 = unlimited pass).
	SendPassExpiringWhatsapp(ctx context.Context, phone, userName, eventTitle, eventSlug string, sessionsLeft int, validUntil time.Time) error
}

// NewTwilioNotificationService creates a new Twilio notification service
func NewTwilioNotificationService(
	cfg *config.TwilioConfig,
	emailCfg *config.SMTPConfig,
	kapsoCfg *config.KapsoConfig,
	bookingRepo repository.BookingRepository,
	eventRepo repository.EventRepository,
	userRepo repository.UserRepository,
	onKapsoResult func(context.Context, SendResult),
) *TwilioNotificationService {
	client := twilio.NewRestClientWithParams(twilio.ClientParams{
		Username: cfg.AccountSID,
		Password: cfg.AuthToken,
	})

	var kapsoClient *KapsoClient
	if kapsoCfg != nil && kapsoCfg.APIKey != "" && kapsoCfg.PhoneNumberID != "" {
		kapsoClient = NewKapsoClient(kapsoCfg.APIKey, kapsoCfg.PhoneNumberID)
		kapsoClient.OnResult = onKapsoResult
	}

	return &TwilioNotificationService{
		cfg:         cfg,
		client:      client,
		bookingRepo: bookingRepo,
		eventRepo:   eventRepo,
		userRepo:    userRepo,
		emailSvc:    NewEmailService(emailCfg),
		kapsoClient: kapsoClient,
		kapsoCfg:    kapsoCfg,
	}
}

// sessionTime is when the booked session starts. A repeating event has many
// sessions; event.Time is only the first.
func sessionTime(booking *models.Booking, event *models.Event) time.Time {
	if booking.OccurrenceDate.IsZero() {
		return event.Time
	}
	return booking.OccurrenceDate
}

// guestPhone is the number to message a guest on. Guests who signed in by email
// may have given one only on the attendee form.
func (s *TwilioNotificationService) guestPhone(ctx context.Context, user *models.User) (string, error) {
	if p := strings.TrimSpace(user.PhnNumber); p != "" {
		return p, nil
	}
	p, err := s.bookingRepo.GetWhatsappPhone(ctx, user.ID)
	if err != nil {
		return "", fmt.Errorf("look up guest phone: %w", err)
	}
	if p == "" {
		return "", errors.New("user phone not available")
	}
	return p, nil
}

// SendBookingConfirmationWhatsapp sends booking confirmation via WhatsApp
// Message includes event name, time, and booking details
func (s *TwilioNotificationService) SendBookingConfirmationWhatsapp(ctx context.Context, booking *models.Booking, user *models.User, event *models.Event) error {
	phone, err := s.guestPhone(ctx, user)
	if err != nil {
		return err
	}

	// Format message with booking details
	message := fmt.Sprintf(
		"🎉 Booking Confirmed!\n\nEvent: %s\nTime: %s\nTickets: %d\n\nThank you for booking with MySlotMate!",
		event.Title,
		timeutil.FormatEventTime(sessionTime(booking, event)),
		booking.Quantity,
	)

	if s.kapsoClient != nil {
		if err := s.kapsoClient.SendTextMessage(ctx, phone, message); err != nil {
			return fmt.Errorf("failed to send WhatsApp message via Kapso: %w", err)
		}
	} else {
		if s.cfg.WhatsappNumber == "" {
			return fmt.Errorf("WhatsApp number not configured")
		}
		// Send WhatsApp message via Twilio with formatted phone number
		params := &twilioapiv2010.CreateMessageParams{}
		params.SetFrom("whatsapp:" + formatPhoneNumber(s.cfg.WhatsappNumber))
		params.SetTo("whatsapp:" + formatPhoneNumber(phone))
		params.SetBody(message)

		_, err := s.client.Api.CreateMessage(params)
		if err != nil {
			return fmt.Errorf("failed to send WhatsApp message via Twilio: %w", err)
		}
	}

	// Mark notification as sent in database
	if err := s.bookingRepo.MarkWhatsappNotificationSent(ctx, booking.ID); err != nil {
		return fmt.Errorf("failed to mark WhatsApp notification as sent: %w", err)
	}

	return nil
}

// SendPassConfirmationWhatsapp confirms a monthly pass in a single message:
// how many sessions it holds and when it runs out. Nothing is booked yet — the
// guest picks each session and uses one from the pass at checkout.
func (s *TwilioNotificationService) SendPassConfirmationWhatsapp(ctx context.Context, phone, userName, eventTitle string, sessionsIncluded int, validUntil time.Time) error {
	sessions := "unlimited sessions"
	if sessionsIncluded == 1 {
		sessions = "1 session"
	} else if sessionsIncluded > 1 {
		sessions = fmt.Sprintf("%d sessions", sessionsIncluded)
	}
	message := fmt.Sprintf(
		"%s! 🎟️ Your Monthly Pass for %s is active.\n\nYou have %s to use until %s. Pick any session and choose \"Use my pass\" at checkout — nothing more to pay.\n\nSee you there!",
		passGreeting(userName),
		eventTitle,
		sessions,
		timeutil.FormatEventTime(validUntil),
	)
	name, lang := s.template(func(c *config.KapsoConfig) (string, string) {
		return c.PassConfirmTemplateName, c.PassConfirmTemplateLang
	})
	return s.sendWhatsAppWithTemplateFallback(ctx, "PASS", phone, message, name, lang,
		textParam("name", userName), textParam("event_name", eventTitle),
		textParam("sessions", sessions), textParam("valid_until", timeutil.FormatEventTime(validUntil)))
}

// SendPassExpiringWhatsapp reminds a guest that their pass runs out soon and
// how many sessions are still on it.
func (s *TwilioNotificationService) SendPassExpiringWhatsapp(ctx context.Context, phone, userName, eventTitle, eventSlug string, sessionsLeft int, validUntil time.Time) error {
	left := "sessions"
	if sessionsLeft == 1 {
		left = "1 session left"
	} else if sessionsLeft > 1 {
		left = fmt.Sprintf("%d sessions left", sessionsLeft)
	}
	link := s.siteURL() + "/experience/" + eventSlug
	message := fmt.Sprintf(
		"%s! ⏳ Your Monthly Pass for %s ends on %s.\n\nYou still have %s on it — book before it expires:\n%s",
		passGreeting(userName),
		eventTitle,
		timeutil.FormatEventTime(validUntil),
		left,
		link,
	)
	name, lang := s.template(func(c *config.KapsoConfig) (string, string) {
		return c.PassExpiringTemplateName, c.PassExpiringTemplateLang
	})
	return s.sendWhatsAppWithTemplateFallback(ctx, "PASS", phone, message, name, lang,
		textParam("name", userName), textParam("event_name", eventTitle),
		textParam("sessions", left), textParam("valid_until", timeutil.FormatEventTime(validUntil)),
		textParam("link", link))
}

func passGreeting(userName string) string {
	if userName != "" {
		return "Hi " + userName
	}
	return "Hi"
}

// template reads a template's name and language from the Kapso settings.
func (s *TwilioNotificationService) template(pick func(*config.KapsoConfig) (name, lang string)) (string, string) {
	if s.kapsoCfg == nil {
		return "", ""
	}
	return pick(s.kapsoCfg)
}

// SendAnnouncementWhatsapp sends an admin's own words to a guest of an event.
func (s *TwilioNotificationService) SendAnnouncementWhatsapp(ctx context.Context, phone, userName, eventTitle, message string) error {
	name, lang := s.template(func(c *config.KapsoConfig) (string, string) {
		return c.AnnouncementTemplateName, c.AnnouncementTemplateLang
	})
	return s.sendWhatsAppWithTemplateFallback(ctx, "ANNOUNCEMENT", phone, message, name, lang,
		textParam("name", userName), textParam("event_name", eventTitle), textParam("message", message))
}

// SendBookingConfirmationEmail sends booking confirmation via email
func (s *TwilioNotificationService) SendBookingConfirmationEmail(ctx context.Context, booking *models.Booking, user *models.User, event *models.Event) error {
	if user.Email == "" {
		return fmt.Errorf("user email not available")
	}

	// The platform fee receipt, when the booking has one. A missing receipt
	// never blocks the confirmation.
	var files []Attachment
	if BookingFeeReceipt != nil {
		if f, err := BookingFeeReceipt(ctx, booking.ID); err != nil {
			log.Printf("[EMAIL] fee receipt for booking %s not attached: %v", booking.ID, err)
		} else if f != nil {
			files = append(files, *f)
		}
	}

	err := s.emailSvc.SendBookingConfirmationEmail(
		user.Email,
		user.Name,
		event.Title,
		timeutil.FormatEventTime(sessionTime(booking, event)),
		fmt.Sprintf("%d", booking.Quantity),
		files...,
	)
	if err != nil {
		return fmt.Errorf("failed to send confirmation email: %w", err)
	}

	// Mark notification as sent in database
	if err := s.bookingRepo.MarkEmailNotificationSent(ctx, booking.ID); err != nil {
		return fmt.Errorf("failed to mark email notification as sent: %w", err)
	}

	return nil
}

// SendEventReminderWhatsapp sends event reminder via WhatsApp
// Called 1-2 hours before event start
func (s *TwilioNotificationService) SendEventReminderWhatsapp(ctx context.Context, booking *models.Booking, user *models.User, event *models.Event) error {
	phone, err := s.guestPhone(ctx, user)
	if err != nil {
		return err
	}

	eventTimeStr := timeutil.FormatEventTime(sessionTime(booking, event))

	if s.kapsoClient != nil {
		templateName := "event_reminder"
		if s.kapsoCfg != nil && s.kapsoCfg.ReminderTemplateName != "" {
			templateName = s.kapsoCfg.ReminderTemplateName
		}
		templateLang := "en_US"
		if s.kapsoCfg != nil && s.kapsoCfg.ReminderTemplateLang != "" {
			templateLang = s.kapsoCfg.ReminderTemplateLang
		}

		// userName, eventTitle, eventTime, in the template's order. The names are
		// needed only when the approved template uses named variables.
		params := []TemplateParameter{textParam("name", user.Name), textParam("", event.Title), textParam("", eventTimeStr)}
		for i := range params {
			params[i].ParameterName = ""
			if s.kapsoCfg != nil && len(s.kapsoCfg.ReminderTemplateParams) == len(params) {
				params[i].ParameterName = s.kapsoCfg.ReminderTemplateParams[i]
			}
		}

		if err := s.kapsoClient.SendBodyTemplateMessage(forBooking(ctx, repository.WhatsappKindReminder, booking.ID), phone, templateName, templateLang, params...); err != nil {
			return fmt.Errorf("failed to send reminder WhatsApp via Kapso: %w", err)
		}
	} else {
		if s.cfg.WhatsappNumber == "" {
			return fmt.Errorf("WhatsApp number not configured")
		}

		message := fmt.Sprintf(
			"⏰ Event Starting Soon!\n\nEvent: %s\nTime: %s\n\nYour booking is confirmed. See you soon!",
			event.Title,
			eventTimeStr,
		)

		// Send WhatsApp reminder via Twilio with formatted phone number
		params := &twilioapiv2010.CreateMessageParams{}
		params.SetFrom("whatsapp:" + formatPhoneNumber(s.cfg.WhatsappNumber))
		params.SetTo("whatsapp:" + formatPhoneNumber(phone))
		params.SetBody(message)

		_, err := s.client.Api.CreateMessage(params)
		if err != nil {
			return fmt.Errorf("failed to send reminder WhatsApp via Twilio: %w", err)
		}
	}

	// Mark reminder notification as sent in database
	if err := s.bookingRepo.MarkWhatsappReminderNotificationSent(ctx, booking.ID); err != nil {
		return fmt.Errorf("failed to mark reminder WhatsApp as sent: %w", err)
	}

	return nil
}

// SendSMS sends a plain text SMS via Twilio
func (s *TwilioNotificationService) SendSMS(ctx context.Context, to string, body string) error {
	if s.cfg.PhoneNumber == "" {
		return fmt.Errorf("Twilio phone number not configured")
	}

	params := &twilioapiv2010.CreateMessageParams{}
	params.SetFrom(s.cfg.PhoneNumber)
	params.SetTo(formatPhoneNumber(to))
	params.SetBody(body)

	_, err := s.client.Api.CreateMessage(params)
	if err != nil {
		return fmt.Errorf("failed to send SMS: %w", err)
	}

	return nil
}

// SendEventReminderEmail sends event reminder via email
// Called 1-2 hours before event start
func (s *TwilioNotificationService) SendEventReminderEmail(ctx context.Context, booking *models.Booking, user *models.User, event *models.Event) error {
	if user.Email == "" {
		return fmt.Errorf("user email not available")
	}

	// Send email reminder
	err := s.emailSvc.SendEventReminderEmail(
		user.Email,
		user.Name,
		event.Title,
		timeutil.FormatEventTime(sessionTime(booking, event)),
	)
	if err != nil {
		return fmt.Errorf("failed to send reminder email: %w", err)
	}

	// Mark reminder notification as sent in database
	if err := s.bookingRepo.MarkEmailReminderNotificationSent(ctx, booking.ID); err != nil {
		return fmt.Errorf("failed to mark reminder email as sent: %w", err)
	}

	return nil
}

// SendBookingConfirmationWhatsappWithPDF uploads the booking ticket PDF to Kapso and sends it to the user.
// If Kapso is not configured, it falls back to sending a text confirmation.
func (s *TwilioNotificationService) SendBookingConfirmationWhatsappWithPDF(ctx context.Context, booking *models.Booking, user *models.User, event *models.Event, fileName string, pdfBytes []byte) error {
	if s.kapsoClient == nil {
		return s.SendBookingConfirmationWhatsapp(ctx, booking, user, event)
	}

	phone, err := s.guestPhone(ctx, user)
	if err != nil {
		return err
	}

	sendCtx := forBooking(ctx, repository.WhatsappKindTicket, booking.ID)
	mediaID, err := s.kapsoClient.UploadMedia(sendCtx, fileName, pdfBytes)
	if err != nil {
		return fmt.Errorf("failed to upload ticket PDF to Kapso: %w", err)
	}

	templateName := "ticket_confirmation"
	if s.kapsoCfg != nil && s.kapsoCfg.TicketTemplateName != "" {
		templateName = s.kapsoCfg.TicketTemplateName
	}
	templateLang := "en_US"
	if s.kapsoCfg != nil && s.kapsoCfg.TicketTemplateLang != "" {
		templateLang = s.kapsoCfg.TicketTemplateLang
	}

	err = s.kapsoClient.SendTicketTemplateMessage(
		sendCtx,
		phone,
		mediaID,
		fileName,
		templateName,
		templateLang,
		user.Name,
		event.Title,
	)
	if err != nil {
		return fmt.Errorf("failed to send ticket WhatsApp via Kapso: %w", err)
	}

	if err := s.bookingRepo.MarkWhatsappNotificationSent(ctx, booking.ID); err != nil {
		return fmt.Errorf("failed to mark WhatsApp notification as sent: %w", err)
	}

	return nil
}

// GetKapsoClient returns the initialized KapsoClient or nil if not configured.
func (s *TwilioNotificationService) GetKapsoClient() *KapsoClient {
	return s.kapsoClient
}

// SendCustomEmail sends a custom styled email to the user
func (s *TwilioNotificationService) SendCustomEmail(ctx context.Context, to string, subject string, htmlBody string) error {
	if s.emailSvc == nil {
		return fmt.Errorf("email service not initialized")
	}
	return s.emailSvc.SendEmail(to, subject, htmlBody)
}

// SendAdminHostPendingAlert sends a Kapso WhatsApp alert message to configured admin phone numbers when a host submits a pending application
func (s *TwilioNotificationService) SendAdminHostPendingAlert(ctx context.Context, hostName string, hostCity string, hostPhone string, adminPhoneNumbers []string) error {
	if len(adminPhoneNumbers) == 0 {
		log.Println("[ADMIN_ALERT] No active admin phone numbers configured for host pending alert")
		return nil
	}

	message := fmt.Sprintf(
		"🚨 NEW HOST APPLICATION PENDING APPROVAL!\n\nHost Name: %s\nCity: %s\nPhone: %s\n\nPlease log in to the Admin Dashboard to review and approve/reject.",
		hostName,
		hostCity,
		hostPhone,
	)

	name, lang := s.template(func(c *config.KapsoConfig) (string, string) { return c.HostAlertTemplateName, c.HostAlertTemplateLang })
	var errs []error
	for _, adminPhone := range adminPhoneNumbers {
		if strings.TrimSpace(adminPhone) == "" {
			continue
		}
		errs = append(errs, s.sendWhatsAppWithTemplateFallback(ctx, "ADMIN_ALERT", adminPhone, message, name, lang,
			textParam("name", hostName), textParam("city", hostCity), textParam("phone", hostPhone)))
	}
	return errors.Join(errs...)
}

// ── RSVP join requests ──────────────────────────────────────────────────────
//
// Two WhatsApp messages carry the RSVP flow: the host is told someone applied,
// and the guest is told the answer. Both go out as an approved template first;
// see sendWhatsAppWithTemplateFallback.
//
// Both are best-effort by design: a request must still be recorded, and an
// approval must still stand, if WhatsApp is down or the template is missing.

// sendWhatsAppWithTemplateFallback is the shared delivery path for messages we
// start ourselves: RSVP, passes, announcements and admin alerts. `tag` only
// labels the logs.
//
// The template is tried FIRST, not as a fallback, because these are
// business-initiated messages: nobody has necessarily messaged us recently, so
// there is usually no open 24-hour session window and a plain text is rejected.
//
// Trying text first cannot work here, and the reason is worth spelling out:
// Kapso ACCEPTS the message (HTTP 200) and forwards it to Meta, which rejects
// it asynchronously with error 131047 "re-engagement message". Nothing about
// that failure is visible in the HTTP response, so a text-then-template retry
// never fires — the send looks successful and the message silently never
// arrives. A template works whether or not a window is open.
//
// Plain text remains as the fallback for the case the template itself is
// rejected synchronously (wrong name, not approved yet, parameter mismatch) —
// then an in-window recipient still gets something.
func (s *TwilioNotificationService) sendWhatsAppWithTemplateFallback(
	ctx context.Context,
	tag, to, message string,
	templateName, templateLang string,
	params ...TemplateParameter,
) error {
	to = strings.TrimSpace(to)
	if to == "" {
		return errors.New("no phone number on file")
	}

	if s.kapsoClient != nil {
		via := "template " + templateName
		err := s.kapsoClient.SendBodyTemplateMessage(ctx, to, templateName, templateLang, params...)
		// Only when the template was refused: after a timeout it may have gone out.
		if refused := (*refusedError)(nil); errors.As(err, &refused) {
			log.Printf("[%s] Template %q failed (%v) — falling back to plain text\n",
				tag, templateName, err)
			via = "plain text (arrives only if they messaged us in the last 24 hours)"
			err = s.kapsoClient.SendTextMessage(ctx, to, message)
		}
		if err != nil {
			log.Printf("[%s] WhatsApp to %s failed: %v\n", tag, to, err)
			return err
		}
		log.Printf("[%s] WhatsApp handed over for %s via %s\n", tag, to, via)
		return nil
	}

	if s.cfg != nil && s.cfg.WhatsappNumber != "" {
		params := &twilioapiv2010.CreateMessageParams{}
		params.SetFrom("whatsapp:" + formatPhoneNumber(s.cfg.WhatsappNumber))
		params.SetTo("whatsapp:" + formatPhoneNumber(to))
		params.SetBody(message)
		if _, err := s.client.Api.CreateMessage(params); err != nil {
			log.Printf("[%s] Twilio WhatsApp to %s failed: %v\n", tag, to, err)
			return err
		}
		log.Printf("[%s] Twilio WhatsApp sent to %s\n", tag, to)
		return nil
	}

	log.Printf("[%s] Neither Kapso nor Twilio WhatsApp is configured\n", tag)
	return nil
}

// SendJoinRequestReceivedWhatsapp tells a host that a guest has asked to join
// one of their request-only experiences.
func (s *TwilioNotificationService) SendJoinRequestReceivedWhatsapp(
	ctx context.Context, hostPhone, hostName, guestName, eventTitle string,
) error {
	message := fmt.Sprintf(
		"👋 New request to join!\n\n%s has asked to join *%s*.\n\nOpen your MySlotMate dashboard → Requests to approve or decline.",
		guestName, eventTitle,
	)
	templateName, templateLang := "join_request_received", "en_US"
	if s.kapsoCfg != nil {
		if s.kapsoCfg.JoinRequestTemplateName != "" {
			templateName = s.kapsoCfg.JoinRequestTemplateName
		}
		if s.kapsoCfg.JoinRequestTemplateLang != "" {
			templateLang = s.kapsoCfg.JoinRequestTemplateLang
		}
	}
	return s.sendWhatsAppWithTemplateFallback(
		ctx, "JOIN_REQUEST", hostPhone, message, templateName, templateLang,
		textParam("name", guestName), textParam("event_name", eventTitle),
	)
}

// SendJoinRequestApprovedWhatsapp tells a guest their request was accepted.
//
// Deliberately explicit that approval is not a booking: the guest still has to
// come back and book, and nothing is held for them until they do.
func (s *TwilioNotificationService) SendJoinRequestApprovedWhatsapp(
	ctx context.Context, guestPhone, guestName, eventTitle string,
) error {
	message := fmt.Sprintf(
		"🎉 You're approved!\n\nHi %s, the host has accepted your request to join *%s*.\n\nHead back to MySlotMate to book your spot — it isn't held until you do.",
		guestName, eventTitle,
	)
	templateName, templateLang := "join_request_approved", "en_US"
	if s.kapsoCfg != nil {
		if s.kapsoCfg.JoinApprovedTemplateName != "" {
			templateName = s.kapsoCfg.JoinApprovedTemplateName
		}
		if s.kapsoCfg.JoinApprovedTemplateLang != "" {
			templateLang = s.kapsoCfg.JoinApprovedTemplateLang
		}
	}
	return s.sendWhatsAppWithTemplateFallback(
		ctx, "JOIN_APPROVED", guestPhone, message, templateName, templateLang,
		textParam("name", guestName), textParam("event_name", eventTitle),
	)
}

// SendEventPromoWhatsapp sends a marketing template about an upcoming event to
// a user who has no relationship with it — no booking, no recent message.
//
// Unlike sendWhatsAppWithTemplateFallback, this deliberately has NO plain-text
// fallback. These recipients have no open 24-hour session window, so a text is
// rejected by Meta as a re-engagement message (131047) after Kapso has already
// returned 200 — it would look sent and never arrive. Worse, unsolicited
// marketing text is the policy violation that gets a number rated down. If the
// template is missing or unapproved, the correct outcome is a logged failure.
func (s *TwilioNotificationService) SendEventPromoWhatsapp(
	ctx context.Context, phone, userName, eventTitle, eventSlug, imageURL string,
) error {
	phone = strings.TrimSpace(phone)
	if phone == "" {
		return nil
	}
	if s.kapsoClient == nil {
		return fmt.Errorf("kapso client not configured")
	}

	templateName, templateLang := "event_promo", "en_US"
	if s.kapsoCfg != nil {
		if s.kapsoCfg.MarketingTemplateName != "" {
			templateName = s.kapsoCfg.MarketingTemplateName
		}
		if s.kapsoCfg.MarketingTemplateLang != "" {
			templateLang = s.kapsoCfg.MarketingTemplateLang
		}
	}

	if userName == "" {
		userName = "there"
	}
	// An IMAGE header is all-or-nothing: the approved template either declares
	// one — and then the parameter is mandatory — or it does not, and sending a
	// header is a parameter mismatch. The config flag tracks which template is
	// live, so a missing cover image is a refusal rather than a failed send.
	wantImage := s.kapsoCfg != nil && s.kapsoCfg.MarketingTemplateHasImage
	if wantImage && imageURL == "" {
		return fmt.Errorf("template %q expects an image header but the event has no cover image", templateName)
	}

	// Body takes named params; the URL button takes ONE positional param, which
	// Meta appends to the template's fixed URL prefix (…/experience/). Sending
	// the slug is what makes the link open this event rather than the homepage.
	var components []TemplateComponent
	if wantImage {
		components = append(components, TemplateComponent{
			Type: "header",
			Parameters: []TemplateParameter{
				{Type: "image", Image: &TemplateMedia{Link: imageURL}},
			},
		})
	}
	components = append(components, TemplateComponent{
		Type: "body",
		Parameters: []TemplateParameter{
			textParam("name", userName),
			textParam("event_name", eventTitle),
		},
	})
	if eventSlug != "" {
		components = append(components, TemplateComponent{
			Type:    "button",
			SubType: "url",
			Index:   "0",
			Parameters: []TemplateParameter{
				{Type: "text", Text: eventSlug},
			},
		})
	}

	err := s.kapsoClient.SendTemplateMessage(ctx, phone, templateName, templateLang, components)
	if err != nil {
		log.Printf("[EVENT_PROMO] Template %q to %s failed: %v\n", templateName, phone, err)
		return err
	}
	log.Printf("[EVENT_PROMO] WhatsApp sent to %s via template %q\n", phone, templateName)
	return nil
}
