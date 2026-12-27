package repository

import (
	"context"
	"database/sql"
	"fmt"
	"myslotmate-backend/internal/models"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
)

type BookingRepository interface {
	Create(ctx context.Context, booking *models.Booking) error
	GetByID(ctx context.Context, id uuid.UUID) (*models.Booking, error)
	ListByUserID(ctx context.Context, userID uuid.UUID) ([]*models.Booking, error)
	ListByEventID(ctx context.Context, eventID uuid.UUID) ([]*models.Booking, error)
	// ListByPassID returns the live bookings a monthly pass has taken seats for.
	ListByPassID(ctx context.Context, passID uuid.UUID) ([]*models.Booking, error)
	ListByEventOccurrence(ctx context.Context, eventID uuid.UUID, occurrenceDate time.Time) ([]*models.Booking, error)
	ListAttendeesByEventID(ctx context.Context, eventID uuid.UUID) ([]*models.Attendee, error)
	ListAttendeesByEventOccurrence(ctx context.Context, eventID uuid.UUID, occurrenceDate time.Time) ([]*models.Attendee, error)
	// AttachUPIPayments fills DirectPayment on bookings paid straight to the host.
	AttachUPIPayments(ctx context.Context, bookings ...*models.Booking) error
	// HasUPIRefundDue reports whether a guest of this event is still waiting for
	// their direct UPI payment back.
	HasUPIRefundDue(ctx context.Context, eventID uuid.UUID) (bool, error)
	GetTotalBookedQuantity(ctx context.Context, eventID uuid.UUID) (int, error)
	GetTotalBookedQuantityForOccurrence(ctx context.Context, eventID uuid.UUID, occurrenceDate time.Time) (int, error)
	// HasActiveBookingForOccurrence reports whether the user already holds an
	// active (pending/confirmed) booking for this exact event occurrence. Used to
	// stop the same guest (matched by phone) double-booking the same slot.
	HasActiveBookingForOccurrence(ctx context.Context, userID, eventID uuid.UUID, occurrenceDate time.Time) (bool, error)
	GetBookedQuantitySince(ctx context.Context, eventID uuid.UUID, since time.Time) (int, error)
	UpdateStatus(ctx context.Context, id uuid.UUID, status models.BookingStatus) error
	UpdatePaymentID(ctx context.Context, id uuid.UUID, paymentID uuid.UUID) error
	ListRecentCancelledByEventIDs(ctx context.Context, eventIDs []uuid.UUID, limit int) ([]*models.Booking, error)
	CountConfirmedByEventIDs(ctx context.Context, eventIDs []uuid.UUID) (int, error)
	MarkWhatsappNotificationSent(ctx context.Context, id uuid.UUID) error
	ClaimWhatsappNotification(ctx context.Context, id uuid.UUID) (bool, error)
	ReleaseWhatsappNotification(ctx context.Context, id uuid.UUID) error
	MarkEmailNotificationSent(ctx context.Context, id uuid.UUID) error
	MarkEmailReminderNotificationSent(ctx context.Context, id uuid.UUID) error
	MarkWhatsappReminderNotificationSent(ctx context.Context, id uuid.UUID) error
	// ClaimWhatsappReminder and ReleaseWhatsappReminder are the reminder twins of
	// the two ticket calls above: one server sends, a failed send is given back.
	ClaimWhatsappReminder(ctx context.Context, id uuid.UUID) (bool, error)
	ReleaseWhatsappReminder(ctx context.Context, id uuid.UUID) error
	// ListPendingReminderNotifications returns bookings whose session starts
	// within the given time and still lack a reminder, soonest first.
	ListPendingReminderNotifications(ctx context.Context, within time.Duration, limit int) ([]*models.Booking, error)
	// ListMissedWhatsappTickets returns recent guest bookings for upcoming
	// sessions whose WhatsApp ticket never went out.
	ListMissedWhatsappTickets(ctx context.Context, limit int) ([]*models.Booking, error)
	// GetWhatsappPhone is the number to message a guest on: their account's
	// phone, else the WhatsApp or contact number they gave as an attendee.
	GetWhatsappPhone(ctx context.Context, userID uuid.UUID) (string, error)
	GetOccupancyForEvents(ctx context.Context, eventIDs []uuid.UUID, since time.Time) (map[uuid.UUID]map[string]int, error)
	// GetHostEarningsBreakdown computes the host's earnings from the bookings
	// table — the authoritative source. Cancelled / refunded bookings are
	// naturally excluded (status != 'confirmed'), so the result is already
	// "lifetime net of refunds". Splits earnings by whether each booking's
	// event has happened yet (`occurrence_date < NOW()`) for the available-vs-
	// pending distinction.
	GetHostEarningsBreakdown(ctx context.Context, hostID uuid.UUID) (*HostEarningsBreakdown, error)
	// ListHostSales returns every booking made on any of this host's events,
	// joined with the buyer (users) and event (events) for display in the
	// earnings dashboard. Newest first. Includes cancelled / refunded bookings
	// so the host can see the full picture. When fromDate is non-nil, only
	// bookings created at or after that timestamp are returned.
	ListHostSales(ctx context.Context, hostID uuid.UUID, limit, offset int, fromDate *time.Time) ([]*HostSale, error)
	// GetScanTarget loads the one booking a scanned ticket refers to, joined with
	// the fields the door needs to judge it: the owning host, the event title and
	// the guest's name. Returns nil when no such booking exists.
	GetScanTarget(ctx context.Context, bookingID uuid.UUID) (*BookingScanTarget, error)
	// CheckInGuests admits `count` more guests against a booking. The whole
	// decision is expressed as one guarded UPDATE — host ownership, event and
	// occurrence match, confirmed status and remaining capacity are all re-checked
	// in the WHERE clause, so two doors scanning the same ticket at once can never
	// admit more guests than were paid for. Reports how many rows matched (0 or 1);
	// 0 means some condition failed and the caller should re-read to explain why.
	CheckInGuests(ctx context.Context, p CheckInParams) (int, error)
	// WithTx returns a copy of the repository bound to the given transaction.
	WithTx(tx *sql.Tx) BookingRepository
}

// BookingScanTarget is a booking plus the context needed to validate a ticket
// at the door — who owns the event, what it is, and who the booking is for.
type BookingScanTarget struct {
	models.Booking
	HostID     uuid.UUID
	EventTitle string
	GuestName  string
	GuestEmail string
}

// CheckInParams are the conditions a check-in must satisfy. EventID and
// OccurrenceDate come from the session the host opened (the event they are
// manning), not from the scanned ticket — that is what stops a ticket for one
// event being admitted at another.
type CheckInParams struct {
	BookingID      uuid.UUID
	HostID         uuid.UUID
	EventID        uuid.UUID
	OccurrenceDate time.Time
	Count          int
}

// HostEarningsBreakdown is the live, booking-derived view of a host's earnings,
// used by the earnings dashboard and the withdrawal-availability gate.
//
//	TotalCents = EventPassedCents + EventUpcomingCents (always).
type HostEarningsBreakdown struct {
	TotalCents         int64 // lifetime net (refunds deducted, kept Boost commission deducted)
	EventPassedCents   int64 // confirmed bookings whose event has happened, less kept Boost commission — eligible to withdraw
	EventUpcomingCents int64 // confirmed bookings whose event is upcoming — locked
	// Boost commission the host still owes on bookings they cancelled
	// (boost_commission_kept). Already taken off TotalCents and EventPassedCents.
	BoostKeptCents int64
}

// HostSale is one booking row joined with its buyer + event, used by the
// host's "Sales" panel — answers "who bought what for how much."
type HostSale struct {
	BookingID       uuid.UUID
	EventID         uuid.UUID
	EventTitle      string
	BuyerUserID     uuid.UUID
	BuyerName       string
	BuyerEmail      string
	BuyerAvatarURL  *string
	OccurrenceDate  time.Time
	Quantity        int
	AmountCents     int64
	DirectUPI       bool   // paid to the host's own UPI; AmountCents is then that payment
	UPIStatus       string // that payment's status: received, or how far its refund is
	NetEarningCents *int64 // host's share before TCS/TDS — nil for free bookings
	HostPayoutCents *int64 // what the host is paid: net less TCS/TDS (falls back to net for older bookings)
	TcsCents        int64  // GST TCS stamped on this booking
	TdsCents        int64  // income-tax TDS stamped on this booking
	// Event Boost commission taken from the host's share (0 when not boosted).
	BoostCommissionCents int64
	ServiceFeeCents      *int64
	Status               models.BookingStatus
	CreatedAt            time.Time
	CancelledAt          *time.Time
}

type postgresBookingRepository struct {
	db DBTX
}

func NewBookingRepository(db *sql.DB) BookingRepository {
	return &postgresBookingRepository{db: db}
}

func (r *postgresBookingRepository) WithTx(tx *sql.Tx) BookingRepository {
	return &postgresBookingRepository{db: tx}
}

func (r *postgresBookingRepository) ListHostSales(ctx context.Context, hostID uuid.UUID, limit, offset int, fromDate *time.Time) ([]*HostSale, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	if offset < 0 {
		offset = 0
	}
	var fromArg sql.NullTime
	if fromDate != nil {
		fromArg = sql.NullTime{Time: *fromDate, Valid: true}
	}
	const query = `
		SELECT
			b.id,           b.event_id,     e.title,
			b.user_id,      u.name,         u.email,         u.avatar_url,
			b.occurrence_date, b.quantity,
			COALESCE(p.amount_cents, b.amount_cents), p.booking_id IS NOT NULL, COALESCE(p.status, ''), b.net_earning_cents, b.service_fee_cents,
			b.status,       b.created_at,   b.cancelled_at,
			COALESCE(b.host_payout_cents, b.net_earning_cents),
			b.tcs_cents, b.tds_cents, b.boost_commission_cents
		FROM bookings b
		JOIN events e ON e.id = b.event_id
		JOIN users  u ON u.id = b.user_id
		LEFT JOIN upi_payments p ON p.booking_id = b.id
		WHERE e.host_id = $1
		  AND (p.booking_id IS NULL OR p.status IN ('received', 'refund_due', 'refund_sent', 'refund_disputed', 'refunded'))
		  AND ($4::timestamptz IS NULL OR b.created_at >= $4)
		ORDER BY b.created_at DESC
		LIMIT $2 OFFSET $3`
	rows, err := r.db.QueryContext(ctx, query, hostID, limit, offset, fromArg)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var sales []*HostSale
	for rows.Next() {
		s := &HostSale{}
		var amount sql.NullInt64
		if err := rows.Scan(
			&s.BookingID, &s.EventID, &s.EventTitle,
			&s.BuyerUserID, &s.BuyerName, &s.BuyerEmail, &s.BuyerAvatarURL,
			&s.OccurrenceDate, &s.Quantity,
			&amount, &s.DirectUPI, &s.UPIStatus, &s.NetEarningCents, &s.ServiceFeeCents,
			&s.Status, &s.CreatedAt, &s.CancelledAt,
			&s.HostPayoutCents, &s.TcsCents, &s.TdsCents, &s.BoostCommissionCents,
		); err != nil {
			return nil, err
		}
		if amount.Valid {
			s.AmountCents = amount.Int64
		}
		sales = append(sales, s)
	}
	return sales, rows.Err()
}

func (r *postgresBookingRepository) GetHostEarningsBreakdown(ctx context.Context, hostID uuid.UUID) (*HostEarningsBreakdown, error) {
	const query = `
		SELECT
			COALESCE(SUM(COALESCE(b.host_payout_cents, b.net_earning_cents)) FILTER (WHERE b.status = 'confirmed'), 0)::BIGINT AS total,
			COALESCE(SUM(COALESCE(b.host_payout_cents, b.net_earning_cents)) FILTER (WHERE b.status = 'confirmed' AND b.occurrence_date <  NOW()), 0)::BIGINT AS event_passed,
			COALESCE(SUM(COALESCE(b.host_payout_cents, b.net_earning_cents)) FILTER (WHERE b.status = 'confirmed' AND b.occurrence_date >= NOW()), 0)::BIGINT AS event_upcoming,
			COALESCE(SUM(b.boost_commission_cents) FILTER (WHERE b.boost_commission_kept), 0)::BIGINT AS boost_kept
		FROM bookings b
		JOIN events   e ON e.id = b.event_id
		WHERE e.host_id = $1
		  AND (b.status = 'confirmed' OR b.boost_commission_kept)`
	var b HostEarningsBreakdown
	if err := r.db.QueryRowContext(ctx, query, hostID).Scan(&b.TotalCents, &b.EventPassedCents, &b.EventUpcomingCents, &b.BoostKeptCents); err != nil {
		return nil, err
	}
	// Owed now, so it comes off what is withdrawable today and the lifetime net.
	b.TotalCents -= b.BoostKeptCents
	b.EventPassedCents -= b.BoostKeptCents
	return &b, nil
}

func (r *postgresBookingRepository) GetScanTarget(ctx context.Context, bookingID uuid.UUID) (*BookingScanTarget, error) {
	const query = `
		SELECT
			b.id, b.event_id, b.user_id, b.occurrence_date, b.quantity, b.status,
			b.checked_in_count, b.last_checked_in_at,
			e.host_id, e.title, u.name, u.email
		FROM bookings b
		JOIN events e ON e.id = b.event_id
		JOIN users  u ON u.id = b.user_id
		WHERE b.id = $1`
	t := &BookingScanTarget{}
	err := r.db.QueryRowContext(ctx, query, bookingID).Scan(
		&t.ID, &t.EventID, &t.UserID, &t.OccurrenceDate, &t.Quantity, &t.Status,
		&t.CheckedInCount, &t.LastCheckedInAt,
		&t.HostID, &t.EventTitle, &t.GuestName, &t.GuestEmail,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return t, nil
}

func (r *postgresBookingRepository) CheckInGuests(ctx context.Context, p CheckInParams) (int, error) {
	// Every condition the verify step checks is repeated here so the write is
	// safe on its own, independent of what verify saw a moment earlier.
	const query = `
		UPDATE bookings b
		SET checked_in_count   = b.checked_in_count + $5,
		    last_checked_in_at = now(),
		    updated_at         = now()
		FROM events e
		WHERE b.id              = $1
		  AND e.id              = b.event_id
		  AND (e.host_id = $2 OR EXISTS (
		        SELECT 1 FROM event_co_hosts ch
		        WHERE ch.event_id = e.id AND ch.host_id = $2 AND ch.status = 'accepted'))
		  AND b.event_id        = $3
		  AND b.occurrence_date = $4
		  AND b.status          = 'confirmed'
		  AND b.checked_in_count + $5 <= b.quantity`
	res, err := r.db.ExecContext(ctx, query, p.BookingID, p.HostID, p.EventID, p.OccurrenceDate, p.Count)
	if err != nil {
		return 0, err
	}
	affected, err := res.RowsAffected()
	if err != nil {
		return 0, err
	}
	return int(affected), nil
}

// bookingColumns is the canonical column list for SELECT queries.
const bookingColumns = `id, event_id, user_id, occurrence_date, quantity, status, payment_id, idempotency_key, amount_cents, service_fee_cents, net_earning_cents, created_at, updated_at, cancelled_at, notification_sent_whatsapp, notification_sent_email, reminder_notification_sent_email, reminder_notification_sent_at, reminder_notification_sent_whatsapp, reminder_whatsapp_sent_at, price_tier_id, unit_price_cents, checked_in_count, last_checked_in_at, coupon_id, source, import_job_id, pass_id, ticket_cents, platform_fee_gst_cents, tcs_cents, tcs_interstate, tds_cents, host_payout_cents, boost_id, boost_rate_bps, boost_commission_cents, boost_commission_gst_cents`

// scanBooking scans a single row into a Booking struct.
func scanBooking(scanner interface {
	Scan(dest ...interface{}) error
}) (*models.Booking, error) {
	b := &models.Booking{}
	err := scanner.Scan(
		&b.ID, &b.EventID, &b.UserID, &b.OccurrenceDate, &b.Quantity, &b.Status, &b.PaymentID, &b.IdempotencyKey, &b.AmountCents, &b.ServiceFeeCents, &b.NetEarningCents, &b.CreatedAt, &b.UpdatedAt, &b.CancelledAt, &b.NotificationSentWhatsapp, &b.NotificationSentEmail, &b.ReminderNotificationSentEmail, &b.ReminderNotificationSentAt, &b.ReminderNotificationSentWhatsapp, &b.ReminderWhatsappSentAt, &b.PriceTierID, &b.UnitPriceCents, &b.CheckedInCount, &b.LastCheckedInAt, &b.CouponID, &b.Source, &b.ImportJobID, &b.PassID,
		&b.TicketCents, &b.PlatformFeeGSTCents, &b.TCSCents, &b.TCSInterstate, &b.TDSCents, &b.HostPayoutCents,
		&b.BoostID, &b.BoostRateBps, &b.BoostCommissionCents, &b.BoostCommissionGSTCents,
	)
	if err != nil {
		return nil, err
	}
	return b, nil
}

// scanBookingRows scans multiple rows into a slice of Booking pointers.
func scanBookingRows(rows *sql.Rows) ([]*models.Booking, error) {
	var bookings []*models.Booking
	for rows.Next() {
		b, err := scanBooking(rows)
		if err != nil {
			return nil, err
		}
		bookings = append(bookings, b)
	}
	return bookings, rows.Err()
}

func (r *postgresBookingRepository) Create(ctx context.Context, booking *models.Booking) error {
	query := `
		INSERT INTO bookings (id, event_id, user_id, occurrence_date, quantity, status, payment_id, idempotency_key, amount_cents, service_fee_cents, net_earning_cents, notification_sent_whatsapp, notification_sent_email, reminder_notification_sent_email, reminder_notification_sent_whatsapp, created_at, updated_at, price_tier_id, unit_price_cents, coupon_id, source, import_job_id, pass_id, ticket_cents, platform_fee_gst_cents, tcs_cents, tcs_interstate, tds_cents, host_payout_cents, boost_id, boost_rate_bps, boost_commission_cents, boost_commission_gst_cents)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10, $11, $12, $13, $14, $15, $16, $17, $18, $19, $20, $21, $22, $23, $24, $25, $26, $27, $28, $29, $30, $31, $32, $33)
	`
	if booking.ID == uuid.Nil {
		booking.ID = uuid.New()
	}
	_, err := r.db.ExecContext(ctx, query,
		booking.ID, booking.EventID, booking.UserID, booking.OccurrenceDate, booking.Quantity, booking.Status, booking.PaymentID, booking.IdempotencyKey, booking.AmountCents, booking.ServiceFeeCents, booking.NetEarningCents, booking.NotificationSentWhatsapp, booking.NotificationSentEmail, booking.ReminderNotificationSentEmail, booking.ReminderNotificationSentWhatsapp, booking.CreatedAt, booking.UpdatedAt, booking.PriceTierID, booking.UnitPriceCents, booking.CouponID, booking.Source, booking.ImportJobID, booking.PassID,
		booking.TicketCents, booking.PlatformFeeGSTCents, booking.TCSCents, booking.TCSInterstate, booking.TDSCents, booking.HostPayoutCents,
		booking.BoostID, booking.BoostRateBps, booking.BoostCommissionCents, booking.BoostCommissionGSTCents,
	)
	return err
}

func (r *postgresBookingRepository) GetByID(ctx context.Context, id uuid.UUID) (*models.Booking, error) {
	query := `SELECT ` + bookingColumns + ` FROM bookings WHERE id = $1`
	b, err := scanBooking(r.db.QueryRowContext(ctx, query, id))
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return b, nil
}

func (r *postgresBookingRepository) ListByUserID(ctx context.Context, userID uuid.UUID) ([]*models.Booking, error) {
	query := `SELECT ` + bookingColumns + ` FROM bookings WHERE user_id = $1`
	rows, err := r.db.QueryContext(ctx, query, userID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanBookingRows(rows)
}

func (r *postgresBookingRepository) ListByPassID(ctx context.Context, passID uuid.UUID) ([]*models.Booking, error) {
	query := `SELECT ` + bookingColumns + `
		FROM bookings WHERE pass_id = $1 AND status IN ('pending', 'confirmed')
		ORDER BY occurrence_date ASC`
	rows, err := r.db.QueryContext(ctx, query, passID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanBookingRows(rows)
}

func (r *postgresBookingRepository) ListByEventID(ctx context.Context, eventID uuid.UUID) ([]*models.Booking, error) {
	query := `SELECT ` + bookingColumns + `
		FROM bookings WHERE event_id = $1 AND status IN ('pending', 'confirmed') ORDER BY created_at ASC`
	rows, err := r.db.QueryContext(ctx, query, eventID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanBookingRows(rows)
}

// attendeeColumns extends bookingColumns with the joined user fields.
const attendeeColumns = `b.id, b.event_id, b.user_id, b.occurrence_date, b.quantity, b.status, b.payment_id, b.idempotency_key, b.amount_cents, b.service_fee_cents, b.net_earning_cents, b.created_at, b.updated_at, b.cancelled_at, b.notification_sent_whatsapp, b.notification_sent_email, b.reminder_notification_sent_email, b.reminder_notification_sent_at, b.reminder_notification_sent_whatsapp, b.reminder_whatsapp_sent_at, b.price_tier_id, b.unit_price_cents, b.source, b.import_job_id, b.pass_id, u.name AS user_name, u.email AS user_email, u.phn_number AS user_phone, u.avatar_url AS user_avatar_url`

func scanAttendeeRows(rows *sql.Rows) ([]*models.Attendee, error) {
	var attendees []*models.Attendee
	for rows.Next() {
		a := &models.Attendee{}
		if err := rows.Scan(
			&a.ID, &a.EventID, &a.UserID, &a.OccurrenceDate, &a.Quantity, &a.Status, &a.PaymentID, &a.IdempotencyKey, &a.AmountCents, &a.ServiceFeeCents, &a.NetEarningCents, &a.CreatedAt, &a.UpdatedAt, &a.CancelledAt, &a.NotificationSentWhatsapp, &a.NotificationSentEmail, &a.ReminderNotificationSentEmail, &a.ReminderNotificationSentAt, &a.ReminderNotificationSentWhatsapp, &a.ReminderWhatsappSentAt, &a.PriceTierID, &a.UnitPriceCents, &a.Source, &a.ImportJobID, &a.PassID,
			&a.UserName, &a.UserEmail, &a.UserPhone, &a.UserAvatarURL,
		); err != nil {
			return nil, err
		}
		attendees = append(attendees, a)
	}
	return attendees, rows.Err()
}

func (r *postgresBookingRepository) ListAttendeesByEventID(ctx context.Context, eventID uuid.UUID) ([]*models.Attendee, error) {
	query := `SELECT ` + attendeeColumns + `
		FROM bookings b JOIN users u ON u.id = b.user_id
		WHERE b.event_id = $1 AND b.status IN ('pending', 'confirmed') ORDER BY b.created_at ASC`
	rows, err := r.db.QueryContext(ctx, query, eventID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanAttendeeRows(rows)
}

func (r *postgresBookingRepository) ListAttendeesByEventOccurrence(ctx context.Context, eventID uuid.UUID, occurrenceDate time.Time) ([]*models.Attendee, error) {
	query := `SELECT ` + attendeeColumns + `
		FROM bookings b JOIN users u ON u.id = b.user_id
		WHERE b.event_id = $1 AND b.occurrence_date = $2 AND b.status IN ('pending', 'confirmed') ORDER BY b.created_at ASC`
	rows, err := r.db.QueryContext(ctx, query, eventID, occurrenceDate)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanAttendeeRows(rows)
}

func (r *postgresBookingRepository) ListByEventOccurrence(ctx context.Context, eventID uuid.UUID, occurrenceDate time.Time) ([]*models.Booking, error) {
	query := `SELECT ` + bookingColumns + `
		FROM bookings WHERE event_id = $1 AND occurrence_date = $2 AND status IN ('pending', 'confirmed') ORDER BY created_at ASC`
	rows, err := r.db.QueryContext(ctx, query, eventID, occurrenceDate)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanBookingRows(rows)
}

// GetTotalBookedQuantity returns the total booked quantity for an event across ALL occurrences.
// Kept for backward compatibility with non-recurring events and aggregate views.
func (r *postgresBookingRepository) GetTotalBookedQuantity(ctx context.Context, eventID uuid.UUID) (int, error) {
	query := `SELECT COALESCE(SUM(quantity), 0) FROM bookings WHERE event_id = $1 AND status IN ('pending', 'confirmed')`
	var total int
	err := r.db.QueryRowContext(ctx, query, eventID).Scan(&total)
	return total, err
}

// GetTotalBookedQuantityForOccurrence returns the total booked quantity for a specific
// date/occurrence of an event. This is the key fix for recurring event capacity tracking.
func (r *postgresBookingRepository) GetTotalBookedQuantityForOccurrence(ctx context.Context, eventID uuid.UUID, occurrenceDate time.Time) (int, error) {
	query := `SELECT COALESCE(SUM(quantity), 0) FROM bookings WHERE event_id = $1 AND occurrence_date = $2 AND status IN ('pending', 'confirmed')`
	var total int
	err := r.db.QueryRowContext(ctx, query, eventID, occurrenceDate).Scan(&total)
	return total, err
}

// HasActiveBookingForOccurrence reports whether userID already has a
// pending/confirmed booking for the exact (eventID, occurrenceDate) slot.
func (r *postgresBookingRepository) HasActiveBookingForOccurrence(ctx context.Context, userID, eventID uuid.UUID, occurrenceDate time.Time) (bool, error) {
	const query = `SELECT EXISTS(
		SELECT 1 FROM bookings
		WHERE user_id = $1 AND event_id = $2 AND occurrence_date = $3
		  AND status IN ('pending', 'confirmed')
	)`
	var exists bool
	err := r.db.QueryRowContext(ctx, query, userID, eventID, occurrenceDate).Scan(&exists)
	return exists, err
}

// GetBookedQuantitySince returns the total booked quantity (people count, summing
// quantity per booking) for an event since the given timestamp. Used to surface
// recent booking activity like "N people booked this week".
func (r *postgresBookingRepository) GetBookedQuantitySince(ctx context.Context, eventID uuid.UUID, since time.Time) (int, error) {
	query := `SELECT COALESCE(SUM(quantity), 0) FROM bookings WHERE event_id = $1 AND created_at >= $2 AND status IN ('pending', 'confirmed')`
	var total int
	err := r.db.QueryRowContext(ctx, query, eventID, since).Scan(&total)
	return total, err
}

func (r *postgresBookingRepository) UpdateStatus(ctx context.Context, id uuid.UUID, status models.BookingStatus) error {
	query := `UPDATE bookings SET status = $1 WHERE id = $2`
	if status == models.BookingStatusCancelled || status == models.BookingStatusRefunded {
		query = `UPDATE bookings SET status = $1, cancelled_at = NOW() WHERE id = $2`
	}
	_, err := r.db.ExecContext(ctx, query, status, id)
	return err
}

// UpdatePaymentID links a booking row to its payment record (bookings.payment_id).
func (r *postgresBookingRepository) UpdatePaymentID(ctx context.Context, id uuid.UUID, paymentID uuid.UUID) error {
	query := `UPDATE bookings SET payment_id = $1, updated_at = NOW() WHERE id = $2`
	_, err := r.db.ExecContext(ctx, query, paymentID, id)
	return err
}

func (r *postgresBookingRepository) ListRecentCancelledByEventIDs(ctx context.Context, eventIDs []uuid.UUID, limit int) ([]*models.Booking, error) {
	if len(eventIDs) == 0 {
		return nil, nil
	}
	query := `SELECT ` + bookingColumns + `
		FROM bookings WHERE event_id = ANY($1) AND status = 'cancelled'
		  -- "Recent" = last 7 days; otherwise one old cancellation stayed in the host's
		  -- notifications forever.
		  AND cancelled_at > now() - interval '7 days'
		  -- a direct UPI seat nobody paid for, or the host turned down, isn't a guest cancelling
		  AND NOT EXISTS (SELECT 1 FROM upi_payments p WHERE p.booking_id = bookings.id AND p.status IN ('expired', 'cancelled', 'not_received'))
		ORDER BY cancelled_at DESC LIMIT $2`
	rows, err := r.db.QueryContext(ctx, query, pq.Array(eventIDs), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanBookingRows(rows)
}

func (r *postgresBookingRepository) CountConfirmedByEventIDs(ctx context.Context, eventIDs []uuid.UUID) (int, error) {
	if len(eventIDs) == 0 {
		return 0, nil
	}
	var count int
	query := `SELECT COUNT(*) FROM bookings WHERE event_id = ANY($1) AND status = 'confirmed'`
	err := r.db.QueryRowContext(ctx, query, pq.Array(eventIDs)).Scan(&count)
	return count, err
}

func (r *postgresBookingRepository) MarkWhatsappNotificationSent(ctx context.Context, id uuid.UUID) error {
	query := `UPDATE bookings SET notification_sent_whatsapp = true WHERE id = $1`
	_, err := r.db.ExecContext(ctx, query, id)
	return err
}

// ClaimWhatsappNotification flips the sent flag and reports whether this caller
// flipped it, so only one of several concurrent auto-sends goes out.
func (r *postgresBookingRepository) ClaimWhatsappNotification(ctx context.Context, id uuid.UUID) (bool, error) {
	query := `UPDATE bookings SET notification_sent_whatsapp = true WHERE id = $1 AND notification_sent_whatsapp IS NOT TRUE`
	res, err := r.db.ExecContext(ctx, query, id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

// ReleaseWhatsappNotification undoes a claim after a failed send.
func (r *postgresBookingRepository) ReleaseWhatsappNotification(ctx context.Context, id uuid.UUID) error {
	query := `UPDATE bookings SET notification_sent_whatsapp = false WHERE id = $1`
	_, err := r.db.ExecContext(ctx, query, id)
	return err
}

func (r *postgresBookingRepository) MarkEmailReminderNotificationSent(ctx context.Context, id uuid.UUID) error {
	query := `UPDATE bookings SET reminder_notification_sent_email = true, reminder_notification_sent_at = NOW() WHERE id = $1`
	_, err := r.db.ExecContext(ctx, query, id)
	return err
}

// ClaimWhatsappReminder marks the reminder sent and reports whether this caller
// did it, so two running servers (as during a deploy) can't both send it.
func (r *postgresBookingRepository) ClaimWhatsappReminder(ctx context.Context, id uuid.UUID) (bool, error) {
	res, err := r.db.ExecContext(ctx, `UPDATE bookings SET reminder_notification_sent_whatsapp = true, reminder_whatsapp_sent_at = NOW()
		WHERE id = $1 AND reminder_notification_sent_whatsapp IS NOT TRUE
		  AND `+fmt.Sprintf(whatsappTriesLeft, WhatsappKindReminder), id)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n == 1, err
}

func (r *postgresBookingRepository) ReleaseWhatsappReminder(ctx context.Context, id uuid.UUID) error {
	_, err := r.db.ExecContext(ctx, `UPDATE bookings SET reminder_notification_sent_whatsapp = false, reminder_whatsapp_sent_at = NULL WHERE id = $1`, id)
	return err
}

// whatsappTriesLeft stops retrying a booking's message after 3 failures, so a
// number that isn't on WhatsApp isn't messaged every few minutes.
const whatsappTriesLeft = `(SELECT count(*) FROM whatsapp_messages m
		WHERE m.booking_id = bookings.id AND m.kind = '%s' AND m.status = 'failed') < 3`

func (r *postgresBookingRepository) ListPendingReminderNotifications(ctx context.Context, within time.Duration, limit int) ([]*models.Booking, error) {
	// Select bookings where AT LEAST ONE channel reminder is still unsent.
	// Gating on email alone caused WhatsApp to be re-sent on every tick for
	// users without an email (the email send fails before the email flag is set).
	//
	// Only sessions about to start are read. Without that, old bookings that
	// never got a reminder filled the limit and new ones were never reached.
	query := `SELECT ` + bookingColumns + `
		FROM bookings
		WHERE status IN ('pending', 'confirmed')
		  AND occurrence_date > now() AND occurrence_date <= now() + make_interval(secs => $1)
		  AND (reminder_notification_sent_email = false
		    OR (reminder_notification_sent_whatsapp = false AND ` + fmt.Sprintf(whatsappTriesLeft, WhatsappKindReminder) + `))
		  -- no "see you soon" for a seat the host hasn't confirmed payment for
		  AND NOT (status = 'pending' AND EXISTS (SELECT 1 FROM upi_payments p WHERE p.booking_id = bookings.id))
		ORDER BY occurrence_date, id
		LIMIT $2`
	rows, err := r.db.QueryContext(ctx, query, within.Seconds(), limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanBookingRows(rows)
}

func (r *postgresBookingRepository) ListMissedWhatsappTickets(ctx context.Context, limit int) ([]*models.Booking, error) {
	// The guest's own page sends the ticket within seconds, so 5 quiet minutes
	// mean it didn't. Walk-ins and imports are left out: the host decides there.
	query := `SELECT ` + bookingColumns + `
		FROM bookings
		WHERE status = 'confirmed' AND source = 'online' AND notification_sent_whatsapp = false
		  AND occurrence_date > now()
		  AND created_at > now() - interval '3 days' AND updated_at < now() - interval '5 minutes'
		  AND ` + fmt.Sprintf(whatsappTriesLeft, WhatsappKindTicket) + `
		  AND EXISTS (SELECT 1 FROM users u LEFT JOIN attendee_profiles ap ON ap.user_id = u.id
		      WHERE u.id = bookings.user_id AND ` + whatsappPhone + ` IS NOT NULL)
		ORDER BY occurrence_date, id
		LIMIT $1`
	rows, err := r.db.QueryContext(ctx, query, limit)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	return scanBookingRows(rows)
}

const whatsappPhone = `COALESCE(NULLIF(trim(u.phn_number), ''), NULLIF(trim(ap.whatsapp_number), ''), NULLIF(trim(ap.contact_number), ''))`

func (r *postgresBookingRepository) GetWhatsappPhone(ctx context.Context, userID uuid.UUID) (string, error) {
	var phone sql.NullString
	err := r.db.QueryRowContext(ctx, `SELECT `+whatsappPhone+`
		FROM users u LEFT JOIN attendee_profiles ap ON ap.user_id = u.id WHERE u.id = $1`, userID).Scan(&phone)
	if err == sql.ErrNoRows {
		return "", nil
	}
	return phone.String, err
}

func (r *postgresBookingRepository) MarkEmailNotificationSent(ctx context.Context, id uuid.UUID) error {
	query := `UPDATE bookings SET notification_sent_email = true WHERE id = $1`
	_, err := r.db.ExecContext(ctx, query, id)
	return err
}

func (r *postgresBookingRepository) MarkWhatsappReminderNotificationSent(ctx context.Context, id uuid.UUID) error {
	query := `UPDATE bookings SET reminder_notification_sent_whatsapp = true, reminder_whatsapp_sent_at = NOW() WHERE id = $1`
	_, err := r.db.ExecContext(ctx, query, id)
	return err
}
func (r *postgresBookingRepository) GetOccupancyForEvents(ctx context.Context, eventIDs []uuid.UUID, since time.Time) (map[uuid.UUID]map[string]int, error) {
	if len(eventIDs) == 0 {
		return make(map[uuid.UUID]map[string]int), nil
	}

	query := `
		SELECT event_id, occurrence_date, SUM(quantity)
		FROM bookings
		WHERE event_id = ANY($1) AND occurrence_date >= $2 AND status IN ('pending', 'confirmed')
		GROUP BY event_id, occurrence_date
	`

	rows, err := r.db.QueryContext(ctx, query, pq.Array(eventIDs), since)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	result := make(map[uuid.UUID]map[string]int)
	for rows.Next() {
		var eid uuid.UUID
		var date time.Time
		var qty int
		if err := rows.Scan(&eid, &date, &qty); err != nil {
			return nil, err
		}

		if _, ok := result[eid]; !ok {
			result[eid] = make(map[string]int)
		}
		// Key on the UTC instant. Callers look this up with occurrence times that
		// came from different sources — some scanned from TIMESTAMPTZ (which the
		// driver hands back in the connection's zone), some parsed out of the
		// custom_dates strings (UTC). RFC3339 renders the same instant with
		// different offsets in those two zones, so normalising to UTC on both
		// sides is what makes the lookup actually hit.
		result[eid][date.UTC().Format(time.RFC3339)] = qty
	}
	return result, rows.Err()
}
