package notification

import (
	"bytes"
	"crypto/tls"
	"encoding/base64"
	"fmt"
	"html"
	"mime"
	"mime/multipart"
	"myslotmate-backend/internal/config"
	"net"
	"net/smtp"
	"net/textproto"
	"strconv"
	"time"
)

// smtpTimeout bounds a whole send. Without it a blocked port (Render free
// instances block 25/465/587) hangs the caller until the proxy gives up.
const smtpTimeout = 15 * time.Second

// from is the sender address: SMTP_FROM, else the login user.
func (s *EmailService) from() string {
	if s.cfg.From != "" {
		return s.cfg.From
	}
	return s.cfg.User
}

// send delivers msg over SMTP with a deadline. Ports 465/2465 use implicit
// TLS; any other port upgrades with STARTTLS when offered.
func (s *EmailService) send(to string, msg []byte) error {
	addr := net.JoinHostPort(s.cfg.Host, strconv.Itoa(s.cfg.Port))
	dialer := &net.Dialer{Timeout: smtpTimeout}
	var conn net.Conn
	var err error
	if s.cfg.Port == 465 || s.cfg.Port == 2465 {
		conn, err = tls.DialWithDialer(dialer, "tcp", addr, &tls.Config{ServerName: s.cfg.Host})
	} else {
		conn, err = dialer.Dial("tcp", addr)
	}
	if err != nil {
		return err
	}
	defer conn.Close()
	_ = conn.SetDeadline(time.Now().Add(smtpTimeout))

	c, err := smtp.NewClient(conn, s.cfg.Host)
	if err != nil {
		return err
	}
	defer c.Close()
	if ok, _ := c.Extension("STARTTLS"); ok {
		if err := c.StartTLS(&tls.Config{ServerName: s.cfg.Host}); err != nil {
			return err
		}
	}
	if err := c.Auth(smtp.PlainAuth("", s.cfg.User, s.cfg.Password, s.cfg.Host)); err != nil {
		return err
	}
	if err := c.Mail(s.from()); err != nil {
		return err
	}
	if err := c.Rcpt(to); err != nil {
		return err
	}
	w, err := c.Data()
	if err != nil {
		return err
	}
	if _, err := w.Write(msg); err != nil {
		return err
	}
	if err := w.Close(); err != nil {
		return err
	}
	return c.Quit()
}

// EmailService handles sending emails via SMTP
type EmailService struct {
	cfg *config.SMTPConfig
}

// NewEmailService creates a new email service
func NewEmailService(cfg *config.SMTPConfig) *EmailService {
	return &EmailService{
		cfg: cfg,
	}
}

// SendEmail sends an email to the specified recipient
func (s *EmailService) SendEmail(to, subject, htmlBody string) error {
	if s.cfg.Host == "" || s.cfg.User == "" || s.cfg.Password == "" {
		return fmt.Errorf("SMTP configuration incomplete")
	}

	// Create email content
	header := fmt.Sprintf("From: %s <%s>\r\nTo: %s\r\nSubject: %s\r\nMIME-Version: 1.0\r\nContent-Type: text/html; charset=\"UTF-8\"\r\n\r\n",
		s.cfg.FromName, s.from(), to, subject)

	body := header + htmlBody

	if err := s.send(to, []byte(body)); err != nil {
		return fmt.Errorf("failed to send email: %w", err)
	}

	return nil
}

// Attachment is a file sent with an email.
type Attachment struct {
	Filename    string
	ContentType string
	Data        []byte
}

// SendEmailWithAttachments sends an HTML email with files attached
// (multipart/mixed). With no attachments it is the same as SendEmail.
func (s *EmailService) SendEmailWithAttachments(to, subject, htmlBody string, files ...Attachment) error {
	if len(files) == 0 {
		return s.SendEmail(to, subject, htmlBody)
	}
	if s.cfg.Host == "" || s.cfg.User == "" || s.cfg.Password == "" {
		return fmt.Errorf("SMTP configuration incomplete")
	}
	msg, err := buildMultipartEmail(fmt.Sprintf("%s <%s>", s.cfg.FromName, s.from()), to, subject, htmlBody, files)
	if err != nil {
		return err
	}
	if err := s.send(to, msg); err != nil {
		return fmt.Errorf("failed to send email: %w", err)
	}
	return nil
}

// buildMultipartEmail writes the raw message: an HTML part, then each file
// base64-encoded in 76-character lines.
func buildMultipartEmail(from, to, subject, htmlBody string, files []Attachment) ([]byte, error) {
	var buf bytes.Buffer
	w := multipart.NewWriter(&buf)
	fmt.Fprintf(&buf, "From: %s\r\nTo: %s\r\nSubject: %s\r\nMIME-Version: 1.0\r\nContent-Type: multipart/mixed; boundary=%q\r\n\r\n",
		from, to, mime.QEncoding.Encode("utf-8", subject), w.Boundary())

	h := textproto.MIMEHeader{}
	h.Set("Content-Type", `text/html; charset="UTF-8"`)
	h.Set("Content-Transfer-Encoding", "8bit")
	part, err := w.CreatePart(h)
	if err != nil {
		return nil, err
	}
	if _, err := part.Write([]byte(htmlBody)); err != nil {
		return nil, err
	}

	for _, f := range files {
		h := textproto.MIMEHeader{}
		h.Set("Content-Type", fmt.Sprintf("%s; name=%q", f.ContentType, f.Filename))
		h.Set("Content-Transfer-Encoding", "base64")
		h.Set("Content-Disposition", fmt.Sprintf("attachment; filename=%q", f.Filename))
		part, err := w.CreatePart(h)
		if err != nil {
			return nil, err
		}
		enc := base64.StdEncoding.EncodeToString(f.Data)
		for len(enc) > 76 {
			if _, err := part.Write([]byte(enc[:76] + "\r\n")); err != nil {
				return nil, err
			}
			enc = enc[76:]
		}
		if _, err := part.Write([]byte(enc + "\r\n")); err != nil {
			return nil, err
		}
	}
	if err := w.Close(); err != nil {
		return nil, err
	}
	return buf.Bytes(), nil
}

// SendBookingConfirmationEmail sends the booking confirmation. Files (the
// platform fee receipt) are attached when given.
func (s *EmailService) SendBookingConfirmationEmail(to, userName, eventTitle, eventTime, quantity string, files ...Attachment) error {
	subject := "Booking Confirmed - MySlotMate"
	receipt := ""
	if len(files) > 0 {
		receipt = `<p>Your platform fee receipt is attached as a PDF. You can also download it any time from My Journey.</p>`
	}
	name, title := html.EscapeString(userName), html.EscapeString(eventTitle)
	htmlBody := fmt.Sprintf(`
<html>
<body style="font-family: Arial, sans-serif; line-height: 1.6; color: #333;">
	<h2>🎉 Booking Confirmed!</h2>
	<p>Hi %s,</p>
	<p>Your booking for <strong>%s</strong> has been confirmed!</p>
	<div style="background-color: #f5f5f5; padding: 15px; border-radius: 5px; margin: 20px 0;">
		<p><strong>Event:</strong> %s</p>
		<p><strong>Date & Time:</strong> %s</p>
		<p><strong>Tickets:</strong> %s</p>
	</div>
	%s
	<p>Thank you for using MySlotMate!</p>
	<p>If you have any questions, please contact our support team.</p>
	<hr style="margin: 30px 0;">
	<p style="font-size: 12px; color: #666;">MySlotMate - Event Management Made Easy</p>
</body>
</html>
`, name, title, title, html.EscapeString(eventTime), html.EscapeString(quantity), receipt)

	return s.SendEmailWithAttachments(to, subject, htmlBody, files...)
}

// SendEventReminderEmail sends event reminder email
func (s *EmailService) SendEventReminderEmail(to, userName, eventTitle, eventTime string) error {
	subject := "Upcoming Event Reminder - MySlotMate"
	htmlBody := fmt.Sprintf(`
<html>
<body style="font-family: Arial, sans-serif; line-height: 1.6; color: #333;">
	<h2>📅 Upcoming Event Reminder</h2>
	<p>Hi %s,</p>
	<p>This is a reminder that your event "<strong>%s</strong>" is scheduled for %s.</p>
	<p>Please review your event details and ensure all preparations are in place for a smooth experience.</p>
	<p>We wish you a successful event! 🎉</p>
	<hr style="margin: 30px 0;">
	<p style="font-size: 12px; color: #666;">MySlotMate - Event Management Made Easy</p>
</body>
</html>
`, userName, eventTitle, eventTime)

	return s.SendEmail(to, subject, htmlBody)
}
