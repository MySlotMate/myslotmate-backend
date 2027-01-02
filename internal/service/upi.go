package service

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"regexp"
	"strings"
	"time"

	"myslotmate-backend/internal/lib/messagecentral"
	"myslotmate-backend/internal/models"
	"myslotmate-backend/internal/repository"

	"github.com/google/uuid"
)

// Direct UPI: guests pay the host's own UPI account, so the money never
// reaches Myslotmate. There is no guest fee, no payout and no refund we can
// make on these events; the host does both. It needs Pro, except that a host's
// first one-time event is free to try.

// ErrDirectUPI refuses a payment through Myslotmate for a direct UPI event.
var ErrDirectUPI = errors.New("guests pay the host directly for this event")

type UPIService struct {
	db        *sql.DB
	users     repository.UserRepository
	hosts     repository.HostRepository
	otp       messagecentral.Client
	jwtSecret string
}

func NewUPIService(db *sql.DB, ur repository.UserRepository, hr repository.HostRepository, otp messagecentral.Client, jwtSecret string) *UPIService {
	return &UPIService{db: db, users: ur, hosts: hr, otp: otp, jwtSecret: jwtSecret}
}

type UPIStatus struct {
	UPIID     *string    `json:"upi_id"`
	PayeeName *string    `json:"payee_name"`
	UpdatedAt *time.Time `json:"updated_at"`
	// FreeEventID is the event using the free try; nil while it is unused.
	FreeEventID *uuid.UUID `json:"free_event_id"`
}

type UPIUpdate struct {
	UPIID     string `json:"upi_id"`
	PayeeName string `json:"payee_name"`
	// The phone code, needed only to change a saved UPI ID.
	SessionID string `json:"session_id"`
	OTP       string `json:"otp"`
}

// A UPI handle (after the @) never has a dot, which also catches emails.
var upiIDRe = regexp.MustCompile(`^[a-z0-9._-]{2,256}@[a-z][a-z0-9]{1,63}$`)

var otpRe = regexp.MustCompile(`^[0-9]{4,8}$`)

func upiErr(status int, code, msg string) error { return &ProError{status, code, msg} }

func (s *UPIService) host(ctx context.Context, userID uuid.UUID) (*models.Host, error) {
	h, err := s.hosts.GetByUserID(ctx, userID)
	if err != nil {
		return nil, err
	}
	if h == nil || h.ApplicationStatus != models.HostApplicationApproved {
		return nil, upiErr(http.StatusForbidden, "not_verified", "Get verified to take payments.")
	}
	return h, nil
}

func (s *UPIService) Status(ctx context.Context, userID uuid.UUID) (*UPIStatus, error) {
	h, err := s.host(ctx, userID)
	if err != nil {
		return nil, err
	}
	return s.status(ctx, h.ID)
}

func (s *UPIService) status(ctx context.Context, hostID uuid.UUID) (*UPIStatus, error) {
	out := &UPIStatus{}
	err := s.db.QueryRowContext(ctx, `SELECT upi_id, payee_name, updated_at FROM host_upi WHERE host_id = $1`, hostID).
		Scan(&out.UPIID, &out.PayeeName, &out.UpdatedAt)
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	var id uuid.UUID
	err = s.db.QueryRowContext(ctx, `SELECT id FROM events WHERE host_id = $1 AND payment_mode = 'upi' AND NOT is_free ORDER BY created_at LIMIT 1`, hostID).Scan(&id)
	if err == nil {
		out.FreeEventID = &id
	} else if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	return out, nil
}

// verifiedPhone is the number codes go to: only one the host has proved is theirs.
func (s *UPIService) verifiedPhone(ctx context.Context, userID uuid.UUID) (string, error) {
	u, err := s.users.GetByID(ctx, userID)
	if err != nil {
		return "", err
	}
	if u == nil || u.PhnNumber == "" || !u.IsPhoneVerified {
		return "", upiErr(http.StatusConflict, "phone_not_verified", "Verify your phone number in your profile first.")
	}
	return u.PhnNumber, nil
}

// SendCode texts the host a code for changing their UPI ID.
func (s *UPIService) SendCode(ctx context.Context, userID uuid.UUID) (string, error) {
	if _, err := s.host(ctx, userID); err != nil {
		return "", err
	}
	phone, err := s.verifiedPhone(ctx, userID)
	if err != nil {
		return "", err
	}
	normalized, ok := loginPhone(phone)
	if !ok || s.jwtSecret == "" {
		return "", errors.New("can't send a code to this phone")
	}
	id, err := s.otp.SendOTP(ctx, normalized)
	if err != nil {
		return "", err
	}
	return sealOTPSession(s.jwtSecret, id, normalized), nil
}

// Save stores the host's UPI ID. Changing a saved one needs a phone code, so
// someone inside the account can't quietly send guests' money elsewhere.
func (s *UPIService) Save(ctx context.Context, userID uuid.UUID, in UPIUpdate) (*UPIStatus, error) {
	h, err := s.host(ctx, userID)
	if err != nil {
		return nil, err
	}
	upiID := strings.ToLower(strings.TrimSpace(in.UPIID))
	name := strings.Join(strings.Fields(in.PayeeName), " ")
	if !upiIDRe.MatchString(upiID) {
		return nil, upiErr(http.StatusBadRequest, "invalid_upi_id", "Enter a UPI ID like name@bank.")
	}
	if n := len([]rune(name)); n < 2 || n > 60 {
		return nil, upiErr(http.StatusBadRequest, "invalid_payee_name", "Enter the name on your UPI account.")
	}
	cur, err := s.status(ctx, h.ID)
	if err != nil {
		return nil, err
	}
	if cur.UPIID != nil && *cur.UPIID == upiID && *cur.PayeeName == name {
		return cur, nil
	}
	if cur.UPIID == nil {
		// DO NOTHING, not an update: if another request saved one meanwhile,
		// this one would be a change and needs a code.
		res, err := s.db.ExecContext(ctx, `INSERT INTO host_upi (host_id, upi_id, payee_name) VALUES ($1, $2, $3) ON CONFLICT (host_id) DO NOTHING`, h.ID, upiID, name)
		if err != nil {
			return nil, err
		}
		if n, err := res.RowsAffected(); err != nil {
			return nil, err
		} else if n == 0 {
			return nil, upiErr(http.StatusConflict, "code_required", "Enter the code we send to your phone.")
		}
		return s.status(ctx, h.ID)
	}

	if in.SessionID == "" || in.OTP == "" {
		return nil, upiErr(http.StatusConflict, "code_required", "Enter the code we send to your phone.")
	}
	phone, err := s.verifiedPhone(ctx, userID)
	if err != nil {
		return nil, err
	}
	wrong := upiErr(http.StatusBadRequest, "wrong_code", "That code isn't right or has expired.")
	id, ok := openOTPSession(s.jwtSecret, in.SessionID, phone)
	if !ok || s.jwtSecret == "" {
		return nil, wrong
	}
	code := strings.TrimSpace(in.OTP)
	if !otpRe.MatchString(code) { // it goes into the provider's URL
		return nil, wrong
	}
	if good, err := s.otp.VerifyOTP(ctx, id, code); err != nil || !good {
		return nil, wrong
	}
	if _, err := s.db.ExecContext(ctx, `UPDATE host_upi SET upi_id = $2, payee_name = $3, updated_at = now() WHERE host_id = $1`, h.ID, upiID, name); err != nil {
		return nil, err
	}
	return s.status(ctx, h.ID)
}

func paidByUPI(e *models.Event) bool {
	return e != nil && !e.IsFree && e.PaymentMode == models.PaymentModeUPI
}

// checkEvent refuses a direct UPI setting the event can't have. before is nil
// on create; caller is the host making the change (the owner or a co-host).
// Only what an edit changes is checked, so an event set up on Pro stays
// editable after the plan ends.
func (s *UPIService) checkEvent(ctx context.Context, before, after *models.Event, caller uuid.UUID) error {
	was, now := paidByUPI(before), paidByUPI(after)
	if before != nil && was != now {
		if caller != after.HostID {
			return upiErr(http.StatusForbidden, "owner_only", "Only the event's host can change how guests pay.")
		}
		// Free to paid (or back) has no payments to mix up.
		if !before.IsFree && !after.IsFree {
			var booked bool
			if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (SELECT 1 FROM bookings WHERE event_id = $1 AND status IN ('pending', 'confirmed'))`, after.ID).Scan(&booked); err != nil {
				return err
			}
			if booked {
				return upiErr(http.StatusConflict, "event_booked", "Guests have already booked, so how they pay can't change.")
			}
		}
	}
	if !now {
		return nil
	}
	if after.MonthlyPassPriceCents != nil && *after.MonthlyPassPriceCents > 0 {
		return upiErr(http.StatusBadRequest, "upi_no_pass", "Monthly passes need payment through Myslotmate.")
	}
	if was && before.ScheduleType == after.ScheduleType {
		return nil
	}

	var hasUPI, pro, usedTry, open bool
	if err := s.db.QueryRowContext(ctx, `SELECT
		EXISTS (SELECT 1 FROM host_upi WHERE host_id = $1),
		host_pro_active($1),
		EXISTS (SELECT 1 FROM events WHERE host_id = $1 AND id <> $2 AND payment_mode = 'upi' AND NOT is_free),
		`+proOpenSQL,
		after.HostID, after.ID).Scan(&hasUPI, &pro, &usedTry, &open); err != nil {
		return err
	}
	if !open && !pro {
		return upiErr(http.StatusForbidden, "upi_not_open", "Direct UPI payments aren't open to you yet.")
	}
	if !hasUPI {
		return upiErr(http.StatusConflict, "upi_not_set_up", "Add your UPI ID first.")
	}
	if pro || (!usedTry && after.ScheduleType == models.ScheduleTypeOneTime) {
		return nil
	}
	return upiErr(http.StatusForbidden, "pro_required", string(ProDirectUPI)+" with Pro.")
}
