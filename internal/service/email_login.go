package service

import (
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"math/big"
	"net/mail"
	"strconv"
	"strings"
	"time"

	"myslotmate-backend/internal/auth"
	"myslotmate-backend/internal/lib/event"
	"myslotmate-backend/internal/models"

	"github.com/google/uuid"
)

// Email login: sign in or sign up with an email address and a one-time code,
// so a phone number is never required. Same shape as the phone-OTP login
// (send → session_id, verify → token + Firebase custom token + user), so the
// web and mobile apps handle both the same way.
//
// Stateless: the code is never stored. The session_id is
// "<expiryUnix>.<nonce>.<mac>", the MAC covering the email, expiry, nonce and
// the code that was mailed. Verifying recomputes it with the code the user
// typed, so a session only ever works for the email it was sent to.

const (
	emailOTPTTL    = 10 * time.Minute
	emailOTPDigits = 6
	// Placeholder auth_uid for an account created by email login. SignUp treats
	// it like the phone placeholder, so a later Google sign-in with the same
	// (verified) email adopts this row instead of failing as a duplicate.
	emailAuthUIDPrefix = "email:"
)

// isPlaceholderAuthUID reports whether a user row has never been signed into
// through Firebase (created by phone-OTP, email-OTP or an admin).
func isPlaceholderAuthUID(uid string) bool {
	return strings.HasPrefix(uid, placeholderAuthUIDPrefix) || strings.HasPrefix(uid, emailAuthUIDPrefix)
}

// loginEmail normalizes an email for login: trimmed, lower-cased, and a single
// plain address (no display name).
func loginEmail(raw string) (string, bool) {
	email := strings.ToLower(strings.TrimSpace(raw))
	if email == "" || len(email) > 254 {
		return "", false
	}
	addr, err := mail.ParseAddress(email)
	if err != nil || addr.Address != email || !strings.Contains(email[strings.LastIndex(email, "@")+1:], ".") {
		return "", false
	}
	return email, true
}

// codeSessionMAC signs a mailed/texted code for one purpose and subject, e.g.
// subject "email-login|<email>" or "add-email|<userID>|<email>", so a session
// issued for one never opens another.
func codeSessionMAC(secret, subject, expiry, nonce, code string) string {
	m := hmac.New(sha256.New, []byte(secret))
	m.Write([]byte(subject + "|" + expiry + "|" + nonce + "|" + code))
	return base64.RawURLEncoding.EncodeToString(m.Sum(nil))
}

func emailLoginSubject(email string) string { return "email-login|" + email }

func randomDigits(n int) (string, error) {
	var b strings.Builder
	for i := 0; i < n; i++ {
		d, err := rand.Int(rand.Reader, big.NewInt(10))
		if err != nil {
			return "", err
		}
		b.WriteByte(byte('0' + d.Int64()))
	}
	return b.String(), nil
}

// sealEmailOTPSession returns the client-facing session id for code mailed to
// email (already normalized), valid until expiry.
func sealEmailOTPSession(secret, email, code string, expiry time.Time) (string, error) {
	return sealCodeSession(secret, emailLoginSubject(email), code, expiry)
}

func sealCodeSession(secret, subject, code string, expiry time.Time) (string, error) {
	nonceBytes := make([]byte, 12)
	if _, err := rand.Read(nonceBytes); err != nil {
		return "", err
	}
	exp := strconv.FormatInt(expiry.Unix(), 10)
	nonce := base64.RawURLEncoding.EncodeToString(nonceBytes)
	return exp + "." + nonce + "." + codeSessionMAC(secret, subject, exp, nonce, code), nil
}

// openEmailOTPSession reports whether code is the one mailed to email for this
// session, and the session has not expired.
func openEmailOTPSession(secret, sessionID, email, code string, now time.Time) bool {
	return openCodeSession(secret, sessionID, emailLoginSubject(email), code, now)
}

func openCodeSession(secret, sessionID, subject, code string, now time.Time) bool {
	parts := strings.Split(sessionID, ".")
	if len(parts) != 3 || secret == "" {
		return false
	}
	expUnix, err := strconv.ParseInt(parts[0], 10, 64)
	if err != nil || now.After(time.Unix(expUnix, 0)) {
		return false
	}
	want := codeSessionMAC(secret, subject, parts[0], parts[1], code)
	return hmac.Equal([]byte(parts[2]), []byte(want))
}

// devOTP reports whether OTPs run in developer mock mode (no SMS provider
// configured). Then an email code that cannot be mailed is printed to the
// server log instead, so email login works on a laptop without SMTP.
func (s *userService) devOTP() bool {
	m, ok := s.otpClient.(interface{ IsMock() bool })
	return ok && m.IsMock()
}

// SendEmailLoginOTP mails a one-time code and returns a session id bound to
// this email.
func (s *userService) SendEmailLoginOTP(ctx context.Context, rawEmail string) (string, error) {
	if s.jwtSecret == "" {
		return "", errors.New("login is not configured")
	}
	email, ok := loginEmail(rawEmail)
	if !ok {
		return "", errors.New("enter a valid email address")
	}
	code, err := randomDigits(emailOTPDigits)
	if err != nil {
		return "", err
	}
	sessionID, err := sealEmailOTPSession(s.jwtSecret, email, code, time.Now().Add(emailOTPTTL))
	if err != nil {
		return "", err
	}

	if err := s.mailCode(ctx, email, code, "log in to Myslotmate"); err != nil {
		return "", err
	}
	return sessionID, nil
}

// VerifyEmailLoginOTP checks the code, then finds the account for this email
// or creates one (email only, no phone). Returns the same triple as
// VerifyLoginOTP: user, signed token, Firebase custom token.
func (s *userService) VerifyEmailLoginOTP(ctx context.Context, rawEmail, sessionID, otp string, profile LoginProfile) (*models.User, string, string, error) {
	email, ok := loginEmail(rawEmail)
	if !ok || sessionID == "" || otp == "" {
		return nil, "", "", errors.New("email, session_id, and otp are required")
	}
	if !openEmailOTPSession(s.jwtSecret, sessionID, email, strings.TrimSpace(otp), time.Now()) {
		return nil, "", "", errors.New("invalid or expired code")
	}

	user, err := s.repo.GetByEmail(ctx, email)
	if err != nil {
		return nil, "", "", fmt.Errorf("failed to lookup user: %w", err)
	}
	if user == nil {
		name := strings.TrimSpace(profile.Name)
		if name == "" {
			name = "Guest User"
		}
		user = &models.User{
			ID:         uuid.New(),
			AuthUID:    emailAuthUIDPrefix + email,
			Name:       name,
			Email:      email,
			IsVerified: false,
			CreatedAt:  time.Now(),
			UpdatedAt:  time.Now(),
		}
		if err := s.repo.Create(ctx, user); err != nil {
			return nil, "", "", fmt.Errorf("failed to create user: %w", err)
		}
		s.dispatcher.Publish(event.UserCreated, user)
	} else {
		s.fillProfileGaps(ctx, user, LoginProfile{Name: profile.Name})
	}

	token, _, err := auth.IssueUserToken(s.jwtSecret, user.AuthUID, user.Email, user.PhnNumber, 30*24*time.Hour)
	if err != nil {
		return nil, "", "", fmt.Errorf("failed to issue JWT token: %w", err)
	}

	var firebaseCustomToken string
	if s.firebaseAuth != nil {
		fbToken, err := s.firebaseAuth.CustomToken(ctx, user.AuthUID)
		if err != nil {
			fmt.Printf("[FIREBASE] Warning: failed to generate custom token: %v\n", err)
		} else {
			firebaseCustomToken = fbToken
		}
	}
	return user, token, firebaseCustomToken, nil
}

// mailCode emails a one-time code. When mail can't be sent and OTPs run in
// mock mode, the code is printed to the log instead (local development).
func (s *userService) mailCode(ctx context.Context, email, code, purpose string) error {
	subject := fmt.Sprintf("%s is your Myslotmate code", code)
	body := fmt.Sprintf(`<div style="font-family:Arial,sans-serif;max-width:480px;margin:0 auto;padding:24px;color:#111">
<p>Use this code to %s:</p>
<p style="font-size:32px;font-weight:bold;letter-spacing:8px;margin:24px 0">%s</p>
<p>It expires in 10 minutes. If you didn't ask for it, you can ignore this email.</p>
</div>`, purpose, code)

	var sendErr error
	if s.notifService == nil {
		sendErr = errors.New("email is not configured")
	} else {
		sendErr = s.notifService.SendCustomEmail(ctx, email, subject, body)
	}
	if sendErr != nil {
		if s.devOTP() {
			fmt.Printf("[EMAIL OTP DEV] could not mail the code (%v). Code for %s: %s\n", sendErr, email, code)
			return nil
		}
		fmt.Printf("[EMAIL OTP] send to %s failed: %v\n", email, sendErr)
		return errors.New("could not send the code, please try again")
	}
	return nil
}
