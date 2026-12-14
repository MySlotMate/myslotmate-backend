package service

import (
	"context"
	"database/sql"
	"errors"
	"net/http"
	"os"
	"testing"
	"time"

	"myslotmate-backend/internal/models"
	"myslotmate-backend/internal/repository"

	"github.com/google/uuid"
	_ "github.com/lib/pq"
)

// Promoter links against a real Postgres with the migrations applied.
// Skipped unless TEST_DATABASE_URL is set; fresh ids, so a shared scratch DB is fine.

type promoterFixture struct {
	db  *sql.DB
	svc *PromoterService
}

func promoterDB(t *testing.T) *promoterFixture {
	t.Helper()
	url := os.Getenv("TEST_DATABASE_URL")
	if url == "" {
		t.Skip("TEST_DATABASE_URL not set")
	}
	db, err := sql.Open("postgres", url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { db.Close() })
	setPromoterSettings(t, db, `{"enabled": true}`)
	return &promoterFixture{db: db, svc: NewPromoterService(db, repository.NewUserRepository(db))}
}

func setPromoterSettings(t *testing.T, db *sql.DB, value string) {
	t.Helper()
	mustExec(t, db, `INSERT INTO platform_settings (key, value, updated_at) VALUES ($1, $2, now())
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value, updated_at = now()`, PromoterSettingsKey, value)
}

func (f *promoterFixture) user(t *testing.T) uuid.UUID {
	u := uuid.New()
	tag := u.String()[:8]
	mustExec(t, f.db, `INSERT INTO users (id, auth_uid, email, phn_number) VALUES ($1, $2, $3, $4)`,
		u, "uid-"+tag, tag+"@test.local", "9"+u.String()[:9])
	return u
}

// host adds a host with one event at `at` (one-time, 60 minutes).
func (f *promoterFixture) host(t *testing.T, at time.Time) (userID, hostID, eventID uuid.UUID) {
	userID, hostID, eventID = f.user(t), uuid.New(), uuid.New()
	tag := hostID.String()[:8]
	mustExec(t, f.db, `INSERT INTO hosts (id, user_id, slug, first_name, last_name, application_status) VALUES ($1, $2, $3, 'Test', 'Host', 'approved')`,
		hostID, userID, "host-"+tag)
	f.event(t, hostID, eventID, at)
	return
}

func (f *promoterFixture) event(t *testing.T, hostID, eventID uuid.UUID, at time.Time) {
	tag := eventID.String()[:8]
	mustExec(t, f.db, `INSERT INTO events (id, host_id, title, slug, time, duration_minutes, status, price_cents)
		VALUES ($1, $2, 'Jam '||$3::text, 'jam-'||$3::text, $4, 60, 'live', 50000)`, eventID, hostID, tag, at)
}

func (f *promoterFixture) promoter(t *testing.T, hostID uuid.UUID, kind string, value int, eventID *uuid.UUID) (uuid.UUID, uuid.UUID, string) {
	t.Helper()
	pu := f.user(t)
	code := "P" + uuid.NewString()[:8]
	code = code[:9]
	email := ""
	f.db.QueryRow(`SELECT email FROM users WHERE id = $1`, pu).Scan(&email)
	id, err := f.svc.Create(context.Background(), hostID, PromoterInput{UserEmail: email, Code: code,
		CommissionKind: &kind, CommissionValue: &value, EventID: eventID})
	if err != nil {
		t.Fatalf("create promoter: %v", err)
	}
	var coupon uuid.UUID
	f.db.QueryRow(`SELECT coupon_id FROM promoters WHERE id = $1`, id).Scan(&coupon)
	return id, pu, code
}

// book stores a confirmed booking and runs Attribute on it.
func (f *promoterFixture) book(t *testing.T, eventID, userID uuid.UUID, qty int, ticket, payout int64, coupon *uuid.UUID, ref string) uuid.UUID {
	t.Helper()
	b := &models.Booking{ID: uuid.New(), EventID: eventID, UserID: userID, Quantity: qty, CouponID: coupon}
	if ticket > 0 {
		b.TicketCents, b.HostPayoutCents = &ticket, &payout
	}
	mustExec(t, f.db, `INSERT INTO bookings (id, event_id, user_id, quantity, occurrence_date, status, amount_cents, ticket_cents, host_payout_cents, coupon_id)
		SELECT $1, $2, $3, $4, e.time, 'confirmed', $5, $6, $7, $8 FROM events e WHERE e.id = $2`,
		b.ID, eventID, userID, qty, ticket, b.TicketCents, b.HostPayoutCents, coupon)
	if err := f.svc.Attribute(context.Background(), b, ref); err != nil {
		t.Fatalf("attribute: %v", err)
	}
	return b.ID
}

type commissionRow struct {
	promoter uuid.UUID
	source   string
	cents    int64
}

func (f *promoterFixture) row(t *testing.T, bookingID uuid.UUID) *commissionRow {
	r := &commissionRow{}
	err := f.db.QueryRow(`SELECT promoter_id, source, commission_cents FROM booking_promoter_commissions WHERE booking_id = $1`, bookingID).
		Scan(&r.promoter, &r.source, &r.cents)
	if errors.Is(err, sql.ErrNoRows) {
		return nil
	}
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func (f *promoterFixture) couponOf(t *testing.T, promoterID uuid.UUID) *uuid.UUID {
	var c uuid.UUID
	if err := f.db.QueryRow(`SELECT coupon_id FROM promoters WHERE id = $1`, promoterID).Scan(&c); err != nil {
		t.Fatal(err)
	}
	return &c
}

func TestPromoterAttributeRules(t *testing.T) {
	f := promoterDB(t)
	hostUser, hostID, eventID := f.host(t, time.Now().Add(72*time.Hour))
	riya, riyaUser, riyaCode := f.promoter(t, hostID, PromoterPercent, 10, nil)
	amit, _, _ := f.promoter(t, hostID, PromoterFlat, 5000, nil)
	guest := f.user(t)

	// Link credit, correct amount: 10% of ₹1,000.
	b := f.book(t, eventID, guest, 2, 100000, 90000, nil, riyaCode)
	if r := f.row(t, b); r == nil || r.promoter != riya || r.source != "link" || r.cents != 10000 {
		t.Fatalf("link credit: %+v", r)
	}
	// A promoter code at checkout beats a saved link from another promoter; flat × tickets.
	b = f.book(t, eventID, guest, 3, 150000, 135000, f.couponOf(t, amit), riyaCode)
	if r := f.row(t, b); r == nil || r.promoter != amit || r.source != "code" || r.cents != 15000 {
		t.Fatalf("code beats link: %+v", r)
	}
	// Capped at what the host earns.
	b = f.book(t, eventID, guest, 10, 10000, 9000, f.couponOf(t, amit), "")
	if r := f.row(t, b); r == nil || r.cents != 9000 {
		t.Fatalf("cap: %+v", r)
	}
	// Another host's ref, or one for another event, is ignored.
	_, otherHost, otherEvent := f.host(t, time.Now().Add(72*time.Hour))
	_, _, otherCode := f.promoter(t, otherHost, PromoterPercent, 10, nil)
	if r := f.row(t, f.book(t, eventID, guest, 1, 50000, 45000, nil, otherCode)); r != nil {
		t.Fatalf("other host's code credited: %+v", r)
	}
	secondEvent := uuid.New()
	f.event(t, hostID, secondEvent, time.Now().Add(72*time.Hour))
	_, _, scopedCode := f.promoter(t, hostID, PromoterPercent, 10, &secondEvent)
	if r := f.row(t, f.book(t, eventID, guest, 1, 50000, 45000, nil, scopedCode)); r != nil {
		t.Fatalf("code for another event credited: %+v", r)
	}
	_ = otherEvent
	// No row for the promoter's own, the host's, a co-host's, or a free booking.
	coHostUser, coHost, _ := f.host(t, time.Now())
	mustExec(t, f.db, `INSERT INTO event_co_hosts (event_id, host_id, invited_by_host_id, status) VALUES ($1, $2, $3, 'accepted')`, eventID, coHost, hostID)
	for name, u := range map[string]uuid.UUID{"own": riyaUser, "host": hostUser, "co-host": coHostUser} {
		if r := f.row(t, f.book(t, eventID, u, 1, 50000, 45000, nil, riyaCode)); r != nil {
			t.Errorf("%s booking credited: %+v", name, r)
		}
	}
	if r := f.row(t, f.book(t, eventID, guest, 1, 0, 0, nil, riyaCode)); r != nil {
		t.Errorf("free booking credited: %+v", r)
	}
	// A rate change only affects new bookings.
	newRate := 20
	if err := f.svc.Update(context.Background(), hostID, riya, PromoterInput{CommissionValue: &newRate}); err != nil {
		t.Fatal(err)
	}
	first := f.book(t, eventID, guest, 1, 100000, 90000, nil, riyaCode)
	if r := f.row(t, first); r.cents != 20000 {
		t.Errorf("new rate: %+v", r)
	}
	var old int64
	f.db.QueryRow(`SELECT commission_cents FROM booking_promoter_commissions WHERE promoter_id = $1 ORDER BY created_at LIMIT 1`, riya).Scan(&old)
	if old != 10000 {
		t.Errorf("old booking changed to %d", old)
	}
}

func TestPromoterStatusAndMarkPaid(t *testing.T) {
	f := promoterDB(t)
	ctx := context.Background()
	hostUser, hostID, pastEvent := f.host(t, time.Now().Add(-72*time.Hour))
	futureEvent := uuid.New()
	f.event(t, hostID, futureEvent, time.Now().Add(72*time.Hour))
	p, _, code := f.promoter(t, hostID, PromoterPercent, 10, nil)
	guest := f.user(t)

	earned := f.book(t, pastEvent, guest, 1, 100000, 90000, nil, code)
	pending := f.book(t, futureEvent, guest, 1, 100000, 90000, nil, code)
	cancelled := f.book(t, pastEvent, guest, 1, 100000, 90000, nil, code)
	mustExec(t, f.db, `UPDATE bookings SET status = 'cancelled' WHERE id = $1`, cancelled)

	status := func() map[uuid.UUID]string {
		bs, err := f.svc.Bookings(ctx, PromoterFilter{PromoterID: &p})
		if err != nil {
			t.Fatal(err)
		}
		m := map[uuid.UUID]string{}
		for _, b := range bs {
			m[b.BookingID] = b.Status
		}
		return m
	}
	if s := status(); s[earned] != "earned" || s[pending] != "pending" || s[cancelled] != "cancelled" {
		t.Fatalf("statuses: %v", s)
	}

	// mark-paid refuses pending, cancelled, and another host's promoter — all or nothing.
	for name, ids := range map[string][]uuid.UUID{"pending": {earned, pending}, "cancelled": {cancelled}} {
		if _, err := f.svc.MarkPaid(ctx, hostID, p, hostUser, ids, "UPI"); !isConflict(err) {
			t.Errorf("%s: want 409, got %v", name, err)
		}
	}
	_, otherHost, _ := f.host(t, time.Now())
	if _, err := f.svc.MarkPaid(ctx, otherHost, p, hostUser, []uuid.UUID{earned}, ""); !isConflict(err) {
		t.Errorf("other host: want 409, got %v", err)
	}
	if s := status(); s[earned] != "earned" {
		t.Fatalf("refused mark-paid changed status: %v", s)
	}
	if n, err := f.svc.MarkPaid(ctx, hostID, p, hostUser, []uuid.UUID{earned}, "UPI, 20 Dec"); err != nil || n != 1 {
		t.Fatalf("mark paid: %d %v", n, err)
	}
	if s := status(); s[earned] != "paid" {
		t.Fatalf("after mark-paid: %v", s)
	}
	// Totals.
	sums, err := f.svc.Summaries(ctx, PromoterFilter{HostID: &hostID})
	if err != nil || len(sums) != 1 {
		t.Fatalf("summaries: %v %v", sums, err)
	}
	if s := sums[0]; s.Bookings != 2 || s.PaidCents != 10000 || s.PendingCents != 10000 || s.EarnedCents != 0 {
		t.Errorf("totals: %+v", s)
	}
	// Turning a promoter off deactivates the linked code too.
	off := false
	if err := f.svc.Update(ctx, hostID, p, PromoterInput{IsActive: &off}); err != nil {
		t.Fatal(err)
	}
	var active bool
	f.db.QueryRow(`SELECT is_active FROM coupons WHERE promoter_id = $1`, p).Scan(&active)
	if active {
		t.Error("linked code still active")
	}
}

func TestPromoterCreateAndResolve(t *testing.T) {
	f := promoterDB(t)
	ctx := context.Background()
	hostUser, hostID, eventID := f.host(t, time.Now().Add(72*time.Hour))
	pct := PromoterPercent
	ten := 10
	var hostEmail string
	f.db.QueryRow(`SELECT email FROM users WHERE id = $1`, hostUser).Scan(&hostEmail)
	if _, err := f.svc.Create(ctx, hostID, PromoterInput{UserEmail: hostEmail, Code: "SELF" + hostID.String()[:4],
		CommissionKind: &pct, CommissionValue: &ten}); err == nil {
		t.Error("host became their own promoter")
	}
	p, pu, code := f.promoter(t, hostID, PromoterPercent, 10, &eventID)
	var email string
	f.db.QueryRow(`SELECT email FROM users WHERE id = $1`, pu).Scan(&email)
	// Same code on another host: taken (codes are site-wide). Same person again: refused.
	_, otherHost, _ := f.host(t, time.Now())
	if _, err := f.svc.Create(ctx, otherHost, PromoterInput{UserEmail: email, Code: code, CommissionKind: &pct, CommissionValue: &ten}); !isConflict(err) {
		t.Errorf("duplicate code: %v", err)
	}
	if _, err := f.svc.Create(ctx, hostID, PromoterInput{UserEmail: email, Code: "X" + code, CommissionKind: &pct, CommissionValue: &ten}); !isConflict(err) {
		t.Errorf("duplicate promoter: %v", err)
	}
	tgt, err := f.svc.Resolve(ctx, code, "1.1.1.1")
	if err != nil || tgt == nil || tgt.EventSlug == "" {
		t.Fatalf("resolve: %+v %v", tgt, err)
	}
	f.svc.Resolve(ctx, code, "1.1.1.1")
	f.svc.Resolve(ctx, code, "2.2.2.2")
	sums, _ := f.svc.Summaries(ctx, PromoterFilter{PromoterID: &p})
	if len(sums) != 1 || sums[0].Clicks != 2 {
		t.Errorf("clicks: %+v", sums)
	}
	if tgt, _ := f.svc.Resolve(ctx, "NOPE"+code, "1.1.1.1"); tgt != nil {
		t.Error("unknown code resolved")
	}
}

func isConflict(err error) bool {
	var pe *PromoterError
	return errors.As(err, &pe) && pe.Status == http.StatusConflict
}

// A promoter's code is posted publicly, so it must never open a private event.
func TestPromoterCodeIsNotAnAccessCode(t *testing.T) {
	f := promoterDB(t)
	_, hostID, _ := f.host(t, time.Now().Add(72*time.Hour))
	p, _, _ := f.promoter(t, hostID, PromoterPercent, 10, nil)
	plain := uuid.New()
	mustExec(t, f.db, `INSERT INTO coupons (id, host_id, code, grants_free) VALUES ($1, $2, $3, false)`, plain, hostID, "PLAIN"+plain.String()[:6])
	bs := &bookingService{db: f.db}
	if !bs.isPromoterCoupon(context.Background(), *f.couponOf(t, p)) {
		t.Error("promoter code not recognised")
	}
	if bs.isPromoterCoupon(context.Background(), plain) {
		t.Error("plain host code treated as a promoter code")
	}
}

// The admin's switch: off means nothing is credited; a host list limits it.
func TestPromoterAdminSwitch(t *testing.T) {
	f := promoterDB(t)
	ctx := context.Background()
	_, pilotHost, pilotEvent := f.host(t, time.Now().Add(72*time.Hour))
	_, otherHost, otherEvent := f.host(t, time.Now().Add(72*time.Hour))
	_, _, pilotCode := f.promoter(t, pilotHost, PromoterPercent, 10, nil)
	_, _, otherCode := f.promoter(t, otherHost, PromoterPercent, 10, nil)
	guest := f.user(t)

	setPromoterSettings(t, f.db, `{"enabled": true, "host_ids": ["`+pilotHost.String()+`"]}`)
	f.svc = NewPromoterService(f.db, repository.NewUserRepository(f.db))
	if r := f.row(t, f.book(t, pilotEvent, guest, 1, 50000, 45000, nil, pilotCode)); r == nil {
		t.Error("pilot host's booking not credited")
	}
	if r := f.row(t, f.book(t, otherEvent, guest, 1, 50000, 45000, nil, otherCode)); r != nil {
		t.Error("host outside the pilot credited")
	}
	if tgt, _ := f.svc.Resolve(ctx, otherCode, "9.9.9.9"); tgt != nil {
		t.Error("link of a host outside the pilot resolved")
	}

	setPromoterSettings(t, f.db, `{"enabled": false}`)
	f.svc = NewPromoterService(f.db, repository.NewUserRepository(f.db))
	if r := f.row(t, f.book(t, pilotEvent, guest, 1, 50000, 45000, nil, pilotCode)); r != nil {
		t.Error("credited while switched off")
	}
	setPromoterSettings(t, f.db, `{"enabled": true}`)
}
