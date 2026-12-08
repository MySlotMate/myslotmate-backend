package service

import (
	"context"
	"crypto/hmac"
	"errors"
	"fmt"
	"strings"
	"time"

	"myslotmate-backend/internal/models"

	"github.com/google/uuid"
)

// Adding a second way to log in to an existing account: an email to a phone
// account, or a phone to an email/Google account. Both are saved only after
// the person proves they hold it with a one-time code, so one account can be
// reached by phone, email or Google, and nobody can attach someone else's
// email or phone to their own account.
//
// If the email or phone already belongs to another account, nothing is
// attached or merged: the person is told to log in with it instead.

// ErrContactTaken: the email or phone is already on another account.
var ErrContactTaken = errors.New("taken")

// ContactTakenError carries the message shown to the person.
type ContactTakenError struct{ Msg string }

func (e *ContactTakenError) Error() string { return e.Msg }
func (e *ContactTakenError) Unwrap() error { return ErrContactTaken }

func addEmailSubject(userID uuid.UUID, email string) string {
	return "add-email|" + userID.String() + "|" + email
}

func addPhoneSubject(userID uuid.UUID, phone string) string {
	return "add-phone|" + userID.String() + "|" + phone
}

func (s *userService) mustUser(ctx context.Context, userID uuid.UUID) (*models.User, error) {
	user, err := s.repo.GetByID(ctx, userID)
	if err != nil {
		return nil, err
	}
	if user == nil {
		return nil, errors.New("user not found")
	}
	return user, nil
}

// checkEmailFree fails when the email is on an account other than userID's.
func (s *userService) checkEmailFree(ctx context.Context, userID uuid.UUID, email string) error {
	other, err := s.repo.GetByEmail(ctx, email)
	if err != nil {
		return err
	}
	if other != nil && other.ID != userID {
		return &ContactTakenError{"This email already has a Myslotmate account. Log out and log in with it instead."}
	}
	return nil
}

// checkPhoneFree fails when the phone is on an account other than userID's.
func (s *userService) checkPhoneFree(ctx context.Context, userID uuid.UUID, phone string) error {
	other, err := s.repo.GetByPhone(ctx, phone)
	if err != nil {
		return err
	}
	if other != nil && other.ID != userID {
		return &ContactTakenError{"This phone number already has a Myslotmate account. Log out and log in with it instead."}
	}
	return nil
}

// SendAddEmailOTP emails a code to an address the caller wants on their
// account. Only for an account with no email yet.
func (s *userService) SendAddEmailOTP(ctx context.Context, userID uuid.UUID, rawEmail string) (string, error) {
	if s.jwtSecret == "" {
		return "", errors.New("login is not configured")
	}
	email, ok := loginEmail(rawEmail)
	if !ok {
		return "", errors.New("enter a valid email address")
	}
	user, err := s.mustUser(ctx, userID)
	if err != nil {
		return "", err
	}
	if user.Email != "" {
		return "", errors.New("your account already has an email")
	}
	if err := s.checkEmailFree(ctx, userID, email); err != nil {
		return "", err
	}
	code, err := randomDigits(emailOTPDigits)
	if err != nil {
		return "", err
	}
	sessionID, err := sealCodeSession(s.jwtSecret, addEmailSubject(userID, email), code, time.Now().Add(emailOTPTTL))
	if err != nil {
		return "", err
	}
	if err := s.mailCode(ctx, email, code, "add this email to your Myslotmate account"); err != nil {
		return "", err
	}
	return sessionID, nil
}

// VerifyAddEmailOTP checks the code and saves the email on the account.
func (s *userService) VerifyAddEmailOTP(ctx context.Context, userID uuid.UUID, rawEmail, sessionID, otp string) (*models.User, error) {
	email, ok := loginEmail(rawEmail)
	if !ok || sessionID == "" || otp == "" {
		return nil, errors.New("email, session_id, and otp are required")
	}
	if !openCodeSession(s.jwtSecret, sessionID, addEmailSubject(userID, email), strings.TrimSpace(otp), time.Now()) {
		return nil, errors.New("invalid or expired code")
	}
	// Checked again: another account may have taken it since the code went out.
	if err := s.checkEmailFree(ctx, userID, email); err != nil {
		return nil, err
	}
	if err := s.repo.FillEmail(ctx, userID, email); err != nil {
		return nil, err
	}
	user, err := s.mustUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	if user.Email != email {
		return nil, errors.New("your account already has an email")
	}
	return user, nil
}

// SendAddPhoneOTP texts a code to a number the caller wants on their account.
// Allowed when the account has no phone, or only one that was never verified
// (typed at sign-up); a verified phone is not replaced here.
func (s *userService) SendAddPhoneOTP(ctx context.Context, userID uuid.UUID, rawPhone string) (string, error) {
	if s.jwtSecret == "" {
		return "", errors.New("login is not configured")
	}
	phone, ok := loginPhone(rawPhone)
	if !ok {
		return "", errors.New("phone must be a 10-digit Indian mobile number")
	}
	user, err := s.mustUser(ctx, userID)
	if err != nil {
		return "", err
	}
	if user.PhnNumber != "" && user.IsPhoneVerified {
		return "", errors.New("your account already has a verified phone number")
	}
	if err := s.checkPhoneFree(ctx, userID, phone); err != nil {
		return "", err
	}
	verificationID, err := s.otpClient.SendOTP(ctx, phone)
	if err != nil {
		return "", err
	}
	return verificationID + "." + otpSessionMAC(s.jwtSecret, verificationID, addPhoneSubject(userID, phone)), nil
}

// VerifyAddPhoneOTP checks the code and saves the phone, marked verified.
func (s *userService) VerifyAddPhoneOTP(ctx context.Context, userID uuid.UUID, rawPhone, sessionID, otp string) (*models.User, error) {
	phone, ok := loginPhone(rawPhone)
	if !ok || sessionID == "" || otp == "" {
		return nil, errors.New("phone, session_id, and otp are required")
	}
	i := strings.LastIndex(sessionID, ".")
	if i <= 0 || s.jwtSecret == "" {
		return nil, errors.New("invalid or expired code")
	}
	verificationID, mac := sessionID[:i], sessionID[i+1:]
	want := otpSessionMAC(s.jwtSecret, verificationID, addPhoneSubject(userID, phone))
	if !hmac.Equal([]byte(mac), []byte(want)) {
		return nil, errors.New("invalid or expired code")
	}
	verified, err := s.otpClient.VerifyOTP(ctx, verificationID, strings.TrimSpace(otp))
	if err != nil {
		return nil, err
	}
	if !verified {
		return nil, errors.New("invalid or expired code")
	}
	if err := s.checkPhoneFree(ctx, userID, phone); err != nil {
		return nil, err
	}
	user, err := s.mustUser(ctx, userID)
	if err != nil {
		return nil, err
	}
	if user.PhnNumber != "" && user.IsPhoneVerified && user.PhnNumber != phone {
		return nil, errors.New("your account already has a verified phone number")
	}
	if err := s.repo.SetVerifiedPhone(ctx, userID, phone); err != nil {
		return nil, fmt.Errorf("failed to save phone: %w", err)
	}
	return s.mustUser(ctx, userID)
}
