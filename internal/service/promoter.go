package service

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"regexp"
	"strings"
	"sync"
	"time"

	"myslotmate-backend/internal/models"
	"myslotmate-backend/internal/repository"

	"github.com/google/uuid"
	"github.com/lib/pq"
)

// Promoter links (Phase 1, docs: "Promoter links: Phase 1 spec"). A host gives
// a promoter a link (/r/CODE) and a matching host code; bookings that came from
// either save the commission the host owes. The host pays the promoter outside
// the site and marks it paid — no money moves through Myslotmate, so nothing
// here touches wallets or the ledger.

const (
	PromoterPercent = "percent"
	PromoterFlat    = "flat"

	promoterMaxPercent   = 50
	promoterMaxFlatCents = 500000 // ₹5,000 per ticket
	promoterMaxDiscount  = 50
)

var promoterCodeRe = regexp.MustCompile(`^[A-Z0-9]{3,16}$`)

// reservedPromoterCodes are words the site's own pages use; a code may not
// shadow them.
var reservedPromoterCodes = map[string]bool{
	"ABOUT": true, "ACTIVITIES": true, "ADMIN": true, "API": true, "BECOMEHOST": true, "BLOG": true,
	"BLOGS": true, "DEMO": true, "EXPERIENCE": true, "EXPERIENCES": true, "EXPLORE": true, "HOST": true,
	"HOSTS": true, "HOSTGUIDE": true, "HOSTWITHUS": true, "LOGIN": true, "NOTIFICATIONS": true,
	"PRIVACY": true, "PROFILE": true, "SAVED": true, "SIGNUP": true, "SUPPORT": true, "TERMS": true,
	"WALLET": true, "MYSLOTMATE": true, "HELP": true,
}

// NormalizePromoterCode upper-cases a code and reports whether it is allowed:
// A–Z and 0–9 only, 3–16 characters, not a site word.
func NormalizePromoterCode(code string) (string, bool) {
	c := strings.ToUpper(strings.TrimSpace(code))
	return c, promoterCodeRe.MatchString(c) && !reservedPromoterCodes[c]
}

// PromoterCommissionCents is what the host owes for one booking. basis is the
// ticket value after any discount (ticket_cents: never the guest fee or
// taxes); the result never exceeds what the host earns on the booking.
func PromoterCommissionCents(kind string, value int, basisCents int64, quantity int, hostPayoutCents int64) int64 {
	if basisCents <= 0 || hostPayoutCents <= 0 {
		return 0
	}
	var c int64
	switch kind {
	case PromoterPercent:
		c = basisCents * int64(value) / 100
	case PromoterFlat:
		c = int64(value) * int64(quantity)
	}
	if c > hostPayoutCents {
		c = hostPayoutCents
	}
	if c < 0 {
		return 0
	}
	return c
}

// promoterStatusSQL works the commission status out when read, so no job is
// needed (aliases: c = booking_promoter_commissions, b = bookings, e = events).
// A cancel or refund wins over everything; earned = confirmed and the session
// (its occurrence, for repeating events) ended more than 48 hours ago.
const promoterStatusSQL = `CASE
	WHEN b.status IN ('cancelled', 'refunded') THEN 'cancelled'
	WHEN c.paid_at IS NOT NULL THEN 'paid'
	WHEN b.status = 'confirmed' AND GREATEST(
		COALESCE(b.occurrence_date, e.time) + make_interval(mins => COALESCE(e.duration_minutes, 0)),
		CASE WHEN e.is_recurring THEN NULL ELSE COALESCE(e.end_time, e.time) END
	) + interval '48 hours' < now() THEN 'earned'
	ELSE 'pending' END`

// PromoterError is a refusal with an HTTP status for the controller.
type PromoterError struct {
	Status int
	Msg    string
}

func (e *PromoterError) Error() string { return e.Msg }

func promoterErr(status int, msg string) error { return &PromoterError{Status: status, Msg: msg} }

// PromoterSettingsKey is the platform_settings row the admin turns the
// feature on with: {"enabled": true, "host_ids": [...]}. An empty host_ids
// means every host; a list limits it to those hosts (the pilot).
const PromoterSettingsKey = "promoters"

type PromoterSettings struct {
	Enabled bool        `json:"enabled"`
	HostIDs []uuid.UUID `json:"host_ids"`
}

// ForHost reports whether hostID may use promoters.
func (p PromoterSettings) ForHost(hostID uuid.UUID) bool {
	if !p.Enabled {
		return false
	}
	if len(p.HostIDs) == 0 {
		return true
	}
	for _, id := range p.HostIDs {
		if id == hostID {
			return true
		}
	}
	return false
}

type PromoterService struct {
	db    *sql.DB
	users repository.UserRepository

	setMu     sync.Mutex
	settings  PromoterSettings
	settingAt time.Time

	clickMu   sync.Mutex
	clickSeen map[string]time.Time
}

func NewPromoterService(db *sql.DB, users repository.UserRepository) *PromoterService {
	return &PromoterService{db: db, users: users, clickSeen: map[string]time.Time{}}
}

// Settings is the admin's switch, re-read at most every 30 seconds. Missing
// or unreadable means off.
func (s *PromoterService) Settings(ctx context.Context) PromoterSettings {
	if s == nil || s.db == nil {
		return PromoterSettings{}
	}
	s.setMu.Lock()
	defer s.setMu.Unlock()
	if time.Since(s.settingAt) < 30*time.Second {
		return s.settings
	}
	var raw []byte
	var next PromoterSettings
	err := s.db.QueryRowContext(ctx, `SELECT value FROM platform_settings WHERE key = $1`, PromoterSettingsKey).Scan(&raw)
	if err == nil {
		_ = json.Unmarshal(raw, &next)
	}
	if err != nil && !errors.Is(err, sql.ErrNoRows) {
		return s.settings // keep the last good value through a blip
	}
	s.settings, s.settingAt = next, time.Now()
	return next
}

// Enabled reports whether the feature is on at all.
func (s *PromoterService) Enabled(ctx context.Context) bool { return s.Settings(ctx).Enabled }

// HostEnabled reports whether this host may use promoters.
func (s *PromoterService) HostEnabled(ctx context.Context, hostID uuid.UUID) bool {
	return s.Settings(ctx).ForHost(hostID)
}

type promoterMatch struct {
	id, hostID, userID uuid.UUID
	kind               string
	value              int
}

// Attribute saves the promoter credit for a booking that was just made. A
// promoter code used at checkout (the booking's coupon) beats the saved link
// ref; a ref that isn't this host's, or doesn't cover this event, is ignored.
// Best-effort: the caller only logs an error, the booking stands.
func (s *PromoterService) Attribute(ctx context.Context, b *models.Booking, ref string) error {
	if !s.Enabled(ctx) || b == nil || b.TicketCents == nil || *b.TicketCents <= 0 ||
		b.HostPayoutCents == nil || *b.HostPayoutCents <= 0 {
		return nil
	}
	const cols = `p.id, p.host_id, p.user_id, p.commission_kind, p.commission_value`
	scan := func(row *sql.Row) (*promoterMatch, error) {
		m := &promoterMatch{}
		err := row.Scan(&m.id, &m.hostID, &m.userID, &m.kind, &m.value)
		if errors.Is(err, sql.ErrNoRows) {
			return nil, nil
		}
		return m, err
	}

	var m *promoterMatch
	source := "code"
	if b.CouponID != nil {
		var err error
		m, err = scan(s.db.QueryRowContext(ctx, `SELECT `+cols+`
			FROM coupons cp JOIN promoters p ON p.id = cp.promoter_id
			WHERE cp.id = $1 AND p.is_active`, *b.CouponID))
		if err != nil {
			return err
		}
	}
	if m == nil {
		code, ok := NormalizePromoterCode(ref)
		if !ok {
			return nil
		}
		var err error
		source = "link"
		m, err = scan(s.db.QueryRowContext(ctx, `SELECT `+cols+`
			FROM promoters p JOIN events e ON e.id = $2
			WHERE lower(p.code) = lower($1) AND p.is_active AND p.host_id = e.host_id
			  AND (p.event_id IS NULL OR p.event_id = e.id)`, code, b.EventID))
		if err != nil || m == nil {
			return err
		}
	}

	if !s.HostEnabled(ctx, m.hostID) {
		return nil
	}
	// No credit on the promoter's own booking, the host's, or a co-host's.
	if b.UserID == m.userID {
		return nil
	}
	var insider bool
	if err := s.db.QueryRowContext(ctx, `SELECT EXISTS (
			SELECT 1 FROM hosts h WHERE h.id = $1 AND h.user_id = $3
			UNION ALL
			SELECT 1 FROM event_co_hosts ch JOIN hosts h ON h.id = ch.host_id
			WHERE ch.event_id = $2 AND ch.status = 'accepted' AND h.user_id = $3)`,
		m.hostID, b.EventID, b.UserID).Scan(&insider); err != nil {
		return err
	}
	if insider {
		return nil
	}

	cents := PromoterCommissionCents(m.kind, m.value, *b.TicketCents, b.Quantity, *b.HostPayoutCents)
	if cents <= 0 {
		return nil
	}
	_, err := s.db.ExecContext(ctx, `INSERT INTO booking_promoter_commissions
		(booking_id, promoter_id, source, basis_cents, commission_kind, commission_value, commission_cents)
		VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT (booking_id) DO NOTHING`,
		b.ID, m.id, source, *b.TicketCents, m.kind, m.value, cents)
	return err
}

// PromoterTarget is where a /r/CODE link goes.
type PromoterTarget struct {
	Code      string `json:"code"`
	EventSlug string `json:"event_slug,omitempty"`
	HostSlug  string `json:"host_slug"`
}

// Resolve finds where a link goes and counts a click, at most one per IP per
// code per hour. Clicks are for the report only and never affect money.
func (s *PromoterService) Resolve(ctx context.Context, code, ip string) (*PromoterTarget, error) {
	c, ok := NormalizePromoterCode(code)
	if !ok {
		return nil, nil
	}
	var id, hostID uuid.UUID
	var t PromoterTarget
	var eventSlug sql.NullString
	err := s.db.QueryRowContext(ctx, `SELECT p.id, p.host_id, p.code, ev.slug, h.slug
		FROM promoters p JOIN hosts h ON h.id = p.host_id LEFT JOIN events ev ON ev.id = p.event_id
		WHERE lower(p.code) = lower($1) AND p.is_active`, c).Scan(&id, &hostID, &t.Code, &eventSlug, &t.HostSlug)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	if !s.HostEnabled(ctx, hostID) {
		return nil, nil
	}
	t.EventSlug = eventSlug.String
	if s.firstClick(ip+"|"+t.Code, time.Now()) {
		_, err = s.db.ExecContext(ctx, `INSERT INTO promoter_click_days (promoter_id, day, clicks)
			VALUES ($1, (now() AT TIME ZONE 'Asia/Kolkata')::date, 1)
			ON CONFLICT (promoter_id, day) DO UPDATE SET clicks = promoter_click_days.clicks + 1`, id)
	}
	return &t, err
}

// firstClick reports whether key hasn't clicked in the last hour.
// ponytail: in-memory, so the dedupe is per process; move to a table if the
// API runs several instances and click counts start to matter.
func (s *PromoterService) firstClick(key string, now time.Time) bool {
	s.clickMu.Lock()
	defer s.clickMu.Unlock()
	if len(s.clickSeen) > 50000 {
		for k, t := range s.clickSeen {
			if now.Sub(t) >= time.Hour {
				delete(s.clickSeen, k)
			}
		}
	}
	if t, ok := s.clickSeen[key]; ok && now.Sub(t) < time.Hour {
		return false
	}
	s.clickSeen[key] = now
	return true
}

// PromoterInput is the add / change form. Nil fields are left as they are on a
// change.
type PromoterInput struct {
	UserPhone       string     `json:"user_phone,omitempty"`
	UserEmail       string     `json:"user_email,omitempty"`
	Code            string     `json:"code,omitempty"`
	EventID         *uuid.UUID `json:"event_id,omitempty"`
	AllEvents       *bool      `json:"all_events,omitempty"` // PATCH: true clears event_id
	CommissionKind  *string    `json:"commission_kind,omitempty"`
	CommissionValue *int       `json:"commission_value,omitempty"`
	DiscountPercent *int       `json:"discount_percent,omitempty"` // 0–50; 0 = none
	IsActive        *bool      `json:"is_active,omitempty"`
}

func validCommission(kind string, value int) error {
	switch kind {
	case PromoterPercent:
		if value < 1 || value > promoterMaxPercent {
			return promoterErr(http.StatusBadRequest, "Commission must be a whole percentage from 1 to 50.")
		}
	case PromoterFlat:
		if value < 100 || value > promoterMaxFlatCents {
			return promoterErr(http.StatusBadRequest, "A fixed commission must be from ₹1 to ₹5,000 per ticket.")
		}
	default:
		return promoterErr(http.StatusBadRequest, "commission_kind must be percent or flat.")
	}
	return nil
}

// discountOrNil maps the 0–50 guest discount to the coupon column (1–99 or NULL).
func discountOrNil(d *int) (interface{}, error) {
	if d == nil || *d == 0 {
		return nil, nil
	}
	if *d < 0 || *d > promoterMaxDiscount {
		return nil, promoterErr(http.StatusBadRequest, "The guest discount must be from 0 to 50%.")
	}
	return *d, nil
}

func (s *PromoterService) checkEvent(ctx context.Context, q interface {
	QueryRowContext(context.Context, string, ...interface{}) *sql.Row
}, hostID uuid.UUID, eventID *uuid.UUID) error {
	if eventID == nil {
		return nil
	}
	var owner uuid.UUID
	err := q.QueryRowContext(ctx, `SELECT host_id FROM events WHERE id = $1`, *eventID).Scan(&owner)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && owner != hostID) {
		return promoterErr(http.StatusBadRequest, "That event isn't one of yours.")
	}
	return err
}

// Create adds a promoter and its linked host code, in one transaction.
func (s *PromoterService) Create(ctx context.Context, hostID uuid.UUID, in PromoterInput) (uuid.UUID, error) {
	code, ok := NormalizePromoterCode(in.Code)
	if !ok {
		return uuid.Nil, promoterErr(http.StatusBadRequest, "Codes are 3–16 letters or digits, and can't be a word the site uses.")
	}
	if in.CommissionKind == nil || in.CommissionValue == nil {
		return uuid.Nil, promoterErr(http.StatusBadRequest, "Choose a commission.")
	}
	if err := validCommission(*in.CommissionKind, *in.CommissionValue); err != nil {
		return uuid.Nil, err
	}
	discount, err := discountOrNil(in.DiscountPercent)
	if err != nil {
		return uuid.Nil, err
	}
	if err := s.checkEvent(ctx, s.db, hostID, in.EventID); err != nil {
		return uuid.Nil, err
	}

	// Find the promoter's account.
	var u *models.User
	phone, email := strings.TrimSpace(in.UserPhone), strings.TrimSpace(in.UserEmail)
	switch {
	case email != "":
		u, err = s.users.GetByEmail(ctx, strings.ToLower(email))
		if err == nil && u == nil && email != strings.ToLower(email) {
			u, err = s.users.GetByEmail(ctx, email)
		}
	case phone != "":
		u, err = s.users.GetByPhone(ctx, phone)
	default:
		return uuid.Nil, promoterErr(http.StatusBadRequest, "Enter the promoter's phone or email.")
	}
	if err != nil {
		return uuid.Nil, err
	}
	if u == nil {
		return uuid.Nil, promoterErr(http.StatusNotFound, "No Myslotmate account has that phone or email. Ask the promoter to sign up first.")
	}
	userID := u.ID
	var hostUserID uuid.UUID
	if err := s.db.QueryRowContext(ctx, `SELECT user_id FROM hosts WHERE id = $1`, hostID).Scan(&hostUserID); err != nil {
		return uuid.Nil, err
	}
	if userID == hostUserID {
		return uuid.Nil, promoterErr(http.StatusBadRequest, "You can't be your own promoter.")
	}

	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return uuid.Nil, err
	}
	defer tx.Rollback()
	id, couponID := uuid.New(), uuid.New()
	if _, err := tx.ExecContext(ctx, `INSERT INTO promoters (id, host_id, user_id, event_id, code, commission_kind, commission_value)
		VALUES ($1, $2, $3, $4, $5, $6, $7)`, id, hostID, userID, in.EventID, code, *in.CommissionKind, *in.CommissionValue); err != nil {
		return uuid.Nil, promoterUniqueErr(err)
	}
	// Unlimited uses, so every guest (and a repeat guest) can use it.
	if _, err := tx.ExecContext(ctx, `INSERT INTO coupons (id, host_id, event_id, code, grants_free, discount_percent, is_active, promoter_id)
		VALUES ($1, $2, $3, $4, false, $5, true, $6)`, couponID, hostID, in.EventID, code, discount, id); err != nil {
		return uuid.Nil, promoterUniqueErr(err)
	}
	if _, err := tx.ExecContext(ctx, `UPDATE promoters SET coupon_id = $1 WHERE id = $2`, couponID, id); err != nil {
		return uuid.Nil, err
	}
	return id, tx.Commit()
}

func promoterUniqueErr(err error) error {
	var pqErr *pq.Error
	if errors.As(err, &pqErr) && pqErr.Code == "23505" {
		if strings.Contains(pqErr.Constraint, "host_user") {
			return promoterErr(http.StatusConflict, "This person is already one of your promoters.")
		}
		return promoterErr(http.StatusConflict, "That code is taken. Try another.")
	}
	return err
}

// Update changes the commission, events, discount or on/off. The new rate
// applies to new bookings only: each booking keeps the rate copied onto it.
func (s *PromoterService) Update(ctx context.Context, hostID, id uuid.UUID, in PromoterInput) error {
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return err
	}
	defer tx.Rollback()
	var kind string
	var value int
	var eventID *uuid.UUID
	var couponID *uuid.UUID
	var active bool
	err = tx.QueryRowContext(ctx, `SELECT commission_kind, commission_value, event_id, coupon_id, is_active
		FROM promoters WHERE id = $1 AND host_id = $2 FOR UPDATE`, id, hostID).Scan(&kind, &value, &eventID, &couponID, &active)
	if errors.Is(err, sql.ErrNoRows) {
		return promoterErr(http.StatusNotFound, "Promoter not found.")
	}
	if err != nil {
		return err
	}
	if in.CommissionKind != nil {
		kind = *in.CommissionKind
	}
	if in.CommissionValue != nil {
		value = *in.CommissionValue
	}
	if err := validCommission(kind, value); err != nil {
		return err
	}
	if in.AllEvents != nil && *in.AllEvents {
		eventID = nil
	} else if in.EventID != nil {
		if err := s.checkEvent(ctx, tx, hostID, in.EventID); err != nil {
			return err
		}
		eventID = in.EventID
	}
	if in.IsActive != nil {
		active = *in.IsActive
	}
	if _, err := tx.ExecContext(ctx, `UPDATE promoters SET commission_kind = $1, commission_value = $2,
		event_id = $3, is_active = $4, updated_at = now() WHERE id = $5`, kind, value, eventID, active, id); err != nil {
		return promoterUniqueErr(err)
	}
	if couponID != nil {
		// The linked code follows the promoter: same events, off when they're off.
		if _, err := tx.ExecContext(ctx, `UPDATE coupons SET event_id = $1, is_active = $2, updated_at = now() WHERE id = $3`,
			eventID, active, *couponID); err != nil {
			return err
		}
		if in.DiscountPercent != nil {
			d, err := discountOrNil(in.DiscountPercent)
			if err != nil {
				return err
			}
			if _, err := tx.ExecContext(ctx, `UPDATE coupons SET discount_percent = $1 WHERE id = $2`, d, *couponID); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// PromoterSummary is one promoter with totals for a period.
type PromoterSummary struct {
	ID              uuid.UUID  `json:"id"`
	HostID          uuid.UUID  `json:"host_id"`
	HostName        string     `json:"host_name"`
	HostSlug        string     `json:"host_slug"`
	UserID          uuid.UUID  `json:"user_id"`
	UserName        string     `json:"user_name"`
	EventID         *uuid.UUID `json:"event_id,omitempty"`
	EventTitle      *string    `json:"event_title,omitempty"`
	EventSlug       *string    `json:"event_slug,omitempty"`
	Code            string     `json:"code"`
	CommissionKind  string     `json:"commission_kind"`
	CommissionValue int        `json:"commission_value"`
	DiscountPercent int        `json:"discount_percent"`
	IsActive        bool       `json:"is_active"`
	CreatedAt       time.Time  `json:"created_at"`
	Clicks          int64      `json:"clicks"`
	Bookings        int64      `json:"bookings"`
	Tickets         int64      `json:"tickets"`
	SalesCents      int64      `json:"sales_cents"`
	PendingCents    int64      `json:"pending_cents"`
	EarnedCents     int64      `json:"earned_cents"`
	PaidCents       int64      `json:"paid_cents"`
}

// PromoterBooking is one booking behind a promoter's totals.
type PromoterBooking struct {
	BookingID       uuid.UUID  `json:"booking_id"`
	PromoterID      uuid.UUID  `json:"promoter_id"`
	EventTitle      string     `json:"event_title"`
	OccurrenceDate  *time.Time `json:"occurrence_date,omitempty"`
	BookedAt        time.Time  `json:"booked_at"`
	Tickets         int        `json:"tickets"`
	Source          string     `json:"source"`
	BasisCents      int64      `json:"basis_cents"`
	CommissionCents int64      `json:"commission_cents"`
	Status          string     `json:"status"`
	PaidAt          *time.Time `json:"paid_at,omitempty"`
	PaidNote        *string    `json:"paid_note,omitempty"`
}

// PromoterFilter narrows a summary; nil fields are open.
type PromoterFilter struct {
	HostID, UserID, PromoterID *uuid.UUID
	From, To                   *time.Time
}

// Summaries lists promoters with clicks, bookings and commission by status.
// Bookings count by when they were made; clicks by IST day.
func (s *PromoterService) Summaries(ctx context.Context, f PromoterFilter) ([]PromoterSummary, error) {
	rows, err := s.db.QueryContext(ctx, `WITH x AS (
			SELECT c.promoter_id, b.quantity, c.basis_cents, c.commission_cents, `+promoterStatusSQL+` AS st
			FROM booking_promoter_commissions c
			JOIN bookings b ON b.id = c.booking_id JOIN events e ON e.id = b.event_id
			WHERE ($1::timestamptz IS NULL OR b.created_at >= $1) AND ($2::timestamptz IS NULL OR b.created_at < $2)
		)
		SELECT p.id, p.host_id, TRIM(h.first_name || ' ' || h.last_name), h.slug, p.user_id, COALESCE(u.name, ''),
			p.event_id, ev.title, ev.slug, p.code, p.commission_kind, p.commission_value,
			COALESCE(cp.discount_percent, 0), p.is_active, p.created_at,
			COALESCE((SELECT SUM(d.clicks) FROM promoter_click_days d WHERE d.promoter_id = p.id
				AND ($1::timestamptz IS NULL OR d.day >= ($1::timestamptz AT TIME ZONE 'Asia/Kolkata')::date)
				AND ($2::timestamptz IS NULL OR d.day < ($2::timestamptz AT TIME ZONE 'Asia/Kolkata')::date)), 0)::bigint,
			COUNT(x.st) FILTER (WHERE x.st <> 'cancelled'),
			COALESCE(SUM(x.quantity) FILTER (WHERE x.st <> 'cancelled'), 0)::bigint,
			COALESCE(SUM(x.basis_cents) FILTER (WHERE x.st <> 'cancelled'), 0)::bigint,
			COALESCE(SUM(x.commission_cents) FILTER (WHERE x.st = 'pending'), 0)::bigint,
			COALESCE(SUM(x.commission_cents) FILTER (WHERE x.st = 'earned'), 0)::bigint,
			COALESCE(SUM(x.commission_cents) FILTER (WHERE x.st = 'paid'), 0)::bigint
		FROM promoters p
		JOIN hosts h ON h.id = p.host_id JOIN users u ON u.id = p.user_id
		LEFT JOIN events ev ON ev.id = p.event_id
		LEFT JOIN coupons cp ON cp.id = p.coupon_id
		LEFT JOIN x ON x.promoter_id = p.id
		WHERE ($3::uuid IS NULL OR p.host_id = $3) AND ($4::uuid IS NULL OR p.user_id = $4)
		  AND ($5::uuid IS NULL OR p.id = $5)
		GROUP BY p.id, h.id, u.id, ev.id, cp.id
		ORDER BY p.is_active DESC, p.created_at DESC`, f.From, f.To, f.HostID, f.UserID, f.PromoterID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PromoterSummary{}
	for rows.Next() {
		var p PromoterSummary
		if err := rows.Scan(&p.ID, &p.HostID, &p.HostName, &p.HostSlug, &p.UserID, &p.UserName,
			&p.EventID, &p.EventTitle, &p.EventSlug, &p.Code, &p.CommissionKind, &p.CommissionValue,
			&p.DiscountPercent, &p.IsActive, &p.CreatedAt, &p.Clicks, &p.Bookings, &p.Tickets, &p.SalesCents,
			&p.PendingCents, &p.EarnedCents, &p.PaidCents); err != nil {
			return nil, err
		}
		out = append(out, p)
	}
	return out, rows.Err()
}

// Bookings lists the bookings behind the summaries, newest first.
func (s *PromoterService) Bookings(ctx context.Context, f PromoterFilter) ([]PromoterBooking, error) {
	rows, err := s.db.QueryContext(ctx, `SELECT b.id, c.promoter_id, e.title, b.occurrence_date, b.created_at,
			b.quantity, c.source, c.basis_cents, c.commission_cents, `+promoterStatusSQL+`, c.paid_at, c.paid_note
		FROM booking_promoter_commissions c
		JOIN promoters p ON p.id = c.promoter_id
		JOIN bookings b ON b.id = c.booking_id JOIN events e ON e.id = b.event_id
		WHERE ($1::timestamptz IS NULL OR b.created_at >= $1) AND ($2::timestamptz IS NULL OR b.created_at < $2)
		  AND ($3::uuid IS NULL OR p.host_id = $3) AND ($4::uuid IS NULL OR p.user_id = $4)
		  AND ($5::uuid IS NULL OR p.id = $5)
		ORDER BY b.created_at DESC LIMIT 2000`, f.From, f.To, f.HostID, f.UserID, f.PromoterID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []PromoterBooking{}
	for rows.Next() {
		var b PromoterBooking
		if err := rows.Scan(&b.BookingID, &b.PromoterID, &b.EventTitle, &b.OccurrenceDate, &b.BookedAt,
			&b.Tickets, &b.Source, &b.BasisCents, &b.CommissionCents, &b.Status, &b.PaidAt, &b.PaidNote); err != nil {
			return nil, err
		}
		out = append(out, b)
	}
	return out, rows.Err()
}

// MarkPaid marks a promoter's earned commission paid. All or nothing: if any
// booking isn't this host's promoter's, or isn't earned yet (pending,
// cancelled, already paid), nothing is marked.
func (s *PromoterService) MarkPaid(ctx context.Context, hostID, promoterID, by uuid.UUID, bookingIDs []uuid.UUID, note string) (int, error) {
	if len(bookingIDs) == 0 {
		return 0, promoterErr(http.StatusBadRequest, "Choose the bookings to mark paid.")
	}
	seen := map[uuid.UUID]bool{}
	for _, id := range bookingIDs {
		seen[id] = true
	}
	note = strings.TrimSpace(note)
	if r := []rune(note); len(r) > 200 {
		note = string(r[:200])
	}
	tx, err := s.db.BeginTx(ctx, nil)
	if err != nil {
		return 0, err
	}
	defer tx.Rollback()
	res, err := tx.ExecContext(ctx, `UPDATE booking_promoter_commissions c
		SET paid_at = now(), paid_note = NULLIF($4, ''), paid_by = $5
		FROM bookings b, events e, promoters p
		WHERE c.booking_id = ANY($1::uuid[]) AND c.promoter_id = $2 AND p.id = c.promoter_id AND p.host_id = $3
		  AND b.id = c.booking_id AND e.id = b.event_id
		  AND (`+promoterStatusSQL+`) = 'earned'`, pq.Array(keys(seen)), promoterID, hostID, note, by)
	if err != nil {
		return 0, err
	}
	n, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	if int(n) != len(seen) {
		return 0, promoterErr(http.StatusConflict, fmt.Sprintf(
			"Only earned commission can be marked paid. %d of %d bookings aren't earned yet, are cancelled, are already paid, or aren't this promoter's.",
			len(seen)-int(n), len(seen)))
	}
	return int(n), tx.Commit()
}

func keys(m map[uuid.UUID]bool) []uuid.UUID {
	out := make([]uuid.UUID, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	return out
}
