package repository

import (
	"context"
	"database/sql"
	"fmt"
	"myslotmate-backend/internal/lib/event"
	"myslotmate-backend/internal/lib/recurrence"
	"myslotmate-backend/internal/models"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"
)

// applyRecurrence rolls a past recurring event's `time` (and `end_time`) forward
// to the next future occurrence so the frontend's "hide if past" filter still
// shows it. Non-recurring events and recurring events whose stored time is
// already in the future are left untouched.
func applyRecurrence(e *models.Event) {
	if e == nil {
		return
	}
	now := time.Now()

	// A recurring one-on-one event's sessions come from its weekly windows, not
	// from `time`. Its RRULE says only "weekly", so stepping it in 7-day hops
	// would pin `time` to whichever weekday the event was first created on —
	// which stops being a real session the moment the host edits their windows.
	// Derive the anchor from the windows instead, so it is always the next
	// genuinely bookable session.
	if e.SessionType == models.SessionTypeOneOnOne && event.HasWeeklyWindows(e.SessionWindows) {
		duration := 60
		if e.DurationMinutes != nil && *e.DurationMinutes > 0 {
			duration = *e.DurationMinutes
		}
		if next, ok := event.NextWeeklySession(e.SessionWindows, duration, e.BreakMinutes, now); ok {
			e.Time = next
			end := next.Add(time.Duration(duration) * time.Minute)
			e.EndTime = &end
		}
		return
	}

	if !e.IsRecurring || e.RecurrenceRule == nil {
		return
	}
	if !e.Time.Before(now) {
		return
	}
	next, ok := recurrence.NextOccurrence(*e.RecurrenceRule, e.Time, now)
	if !ok {
		return
	}
	if e.EndTime != nil {
		duration := e.EndTime.Sub(e.Time)
		newEnd := next.Add(duration)
		e.EndTime = &newEnd
	}
	e.Time = next
}

type EventRepository interface {
	// CountUpcomingLiveByHost counts the host's live events that still have a
	// session to book, leaving out excludeID (the event being published).
	CountUpcomingLiveByHost(ctx context.Context, hostID, excludeID uuid.UUID) (int, error)
	// SessionSummaries fills LastSessionAt, Ended and BookedSeats on events.
	SessionSummaries(ctx context.Context, events []*models.Event) error
	Create(ctx context.Context, event *models.Event) error
	Update(ctx context.Context, event *models.Event) error
	Delete(ctx context.Context, id uuid.UUID) error
	GetByID(ctx context.Context, id uuid.UUID) (*models.Event, error)
	GetBySlug(ctx context.Context, slug string) (*models.Event, error)
	SlugExists(ctx context.Context, slug string) (bool, error)
	// SlugExistsExcluding reports whether a slug is taken by an event other
	// than excludeID — used when updating an event's own slug.
	SlugExistsExcluding(ctx context.Context, slug string, excludeID uuid.UUID) (bool, error)
	ListByHostID(ctx context.Context, hostID uuid.UUID) ([]*models.Event, error)
	// ListManageableByHostID adds the experiences this host co-hosts. Use it for
	// management screens only — never for stats, ratings or earnings.
	ListManageableByHostID(ctx context.Context, hostID uuid.UUID) ([]*models.Event, error)
	ListByHostIDFiltered(ctx context.Context, hostID uuid.UUID, status *models.EventStatus, search string, sortBy string, limit, offset int) ([]*models.Event, error)
	ListByDateRange(ctx context.Context, hostID uuid.UUID, start, end time.Time) ([]*models.Event, error)
	ListTodayByHostID(ctx context.Context, hostID uuid.UUID, dayStart, dayEnd time.Time) ([]*models.Event, error)
	ListByHostIDForIDs(ctx context.Context, hostID uuid.UUID) ([]uuid.UUID, error)
	ListPublished(ctx context.Context, limit, offset int) ([]*models.Event, error)
	// ListPublicByHost is a host's public profile list: live/paused, non-private
	// events they own (not co-host), past included, newest start first. A
	// non-nil before keeps only events starting strictly earlier (paging).
	ListPublicByHost(ctx context.Context, hostID uuid.UUID, before *time.Time, limit int) ([]*models.Event, error)
	// HostCanManage reports whether this host may act on the event: they own it,
	// or they are an accepted co-host of it. Every host-side ownership check
	// routes through here, so co-hosting does not have to be re-implemented in
	// each service.
	HostCanManage(ctx context.Context, eventID, hostID uuid.UUID) (bool, error)
	// AcceptedCoHostIDs lists the hosts who accepted a co-host invite for the
	// event, oldest first, for the public "Hosted by" section.
	AcceptedCoHostIDs(ctx context.Context, eventID uuid.UUID) ([]uuid.UUID, error)
	// HasOpenBoost reports whether the event has a Boost request, proposal or
	// live Boost (anything not yet ended, declined or cancelled).
	HasOpenBoost(ctx context.Context, eventID uuid.UUID) (bool, error)
	UpdateStatus(ctx context.Context, id uuid.UUID, status models.EventStatus) error
	// SetStateCode stores the venue's GST state code; "" clears it.
	SetStateCode(ctx context.Context, id uuid.UUID, code string) error
	IncrementBookingCount(ctx context.Context, eventID uuid.UUID, quantity int) error
	IncrementReviewCount(ctx context.Context, eventID uuid.UUID) error
	UpdateAverageRating(ctx context.Context, eventID uuid.UUID, avgRating float64) error
}

type postgresEventRepository struct {
	db *sql.DB
}

func NewEventRepository(db *sql.DB) EventRepository {
	return &postgresEventRepository{db: db}
}

var eventColumns = `id, host_id,
	title, hook_line, mood, description,
	cover_image_url, gallery_urls,
	is_online, meeting_link, location, location_lat, location_lng, google_maps_url, duration_minutes, min_group_size, max_group_size, capacity,
	languages, level,
	price_cents, is_free, time, end_time, is_recurring, recurrence_rule,
	cancellation_policy, status, published_at, paused_at, paused_from, paused_dates,
	ai_suggestion, avg_rating, total_bookings, total_reviews,
	created_at, updated_at,
	requires_attendee_details, attendee_fields,
	terms_and_conditions, slug,
	is_private, access_passkey, passkey_grants_free,
	schedule_type, custom_dates,
	session_type, break_minutes, session_windows,
	private_access_mode,
	monthly_pass_price_cents, monthly_pass_session_limit, monthly_pass_capacity,
	payment_mode`

func scanEvent(row interface {
	Scan(dest ...interface{}) error
}) (*models.Event, error) {
	e := &models.Event{}
	err := row.Scan(
		&e.ID, &e.HostID,
		&e.Title, &e.HookLine, &e.Mood, &e.Description,
		&e.CoverImageURL, &e.GalleryURLs,
		&e.IsOnline, &e.MeetingLink, &e.Location, &e.LocationLat, &e.LocationLng, &e.GoogleMapsURL, &e.DurationMinutes, &e.MinGroupSize, &e.MaxGroupSize, &e.Capacity,
		&e.Languages, &e.Level,
		&e.PriceCents, &e.IsFree, &e.Time, &e.EndTime, &e.IsRecurring, &e.RecurrenceRule,
		&e.CancellationPolicy, &e.Status, &e.PublishedAt, &e.PausedAt, &e.PausedFrom, &e.PausedDates,
		&e.AISuggestion, &e.AvgRating, &e.TotalBookings, &e.TotalReviews,
		&e.CreatedAt, &e.UpdatedAt,
		&e.RequiresAttendeeDetails, &e.AttendeeFields,
		&e.TermsAndConditions, &e.Slug,
		&e.IsPrivate, &e.AccessPasskey, &e.PasskeyGrantsFree,
		&e.ScheduleType, &e.CustomDates,
		&e.SessionType, &e.BreakMinutes, &e.SessionWindows,
		&e.PrivateAccessMode,
		&e.MonthlyPassPriceCents, &e.MonthlyPassSessionLimit, &e.MonthlyPassCapacity,
		&e.PaymentMode,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	normalizedMood, err := models.NormalizeEventMood(e.Mood)
	if err != nil {
		return nil, err
	}
	e.Mood = normalizedMood
	applyRecurrence(e)
	return e, nil
}

func (r *postgresEventRepository) Create(ctx context.Context, event *models.Event) error {
	query := `
		INSERT INTO events (
			id, host_id,
			title, hook_line, mood, description,
			cover_image_url, gallery_urls,
			is_online, meeting_link, location, location_lat, location_lng, google_maps_url, duration_minutes, min_group_size, max_group_size, capacity,
			languages, level,
			price_cents, is_free, time, end_time, is_recurring, recurrence_rule,
			cancellation_policy, status, published_at, paused_from, paused_dates,
			ai_suggestion,
			created_at, updated_at,
			requires_attendee_details, attendee_fields,
			terms_and_conditions, slug,
			is_private, access_passkey, passkey_grants_free,
			schedule_type, custom_dates,
			session_type, break_minutes, session_windows,
			private_access_mode,
			monthly_pass_price_cents, monthly_pass_session_limit, monthly_pass_capacity,
			payment_mode
		) VALUES (
			$1, $2,
			$3, $4, $5, $6,
			$7, $8,
			$9, $10, $11, $12, $13, $14, $15, $16, $17, $18,
			$19, $20,
			$21, $22, $23, $24, $25, $26,
			$27, $28, $29, $30, $31,
			$32,
			$33, $34,
			$35, $36,
			$37, $38,
			$39, $40, $41,
			$42, $43,
			$44, $45, $46,
			$47,
			$48, $49, $50,
			$51
		)
	`
	if event.ID == uuid.Nil {
		event.ID = uuid.New()
	}
	if event.ScheduleType == "" {
		event.ScheduleType = models.ScheduleTypeOneTime
	}
	if event.SessionType == "" {
		event.SessionType = models.SessionTypeGroup
	}
	if event.PrivateAccessMode == "" {
		event.PrivateAccessMode = models.PrivateAccessModePasskey
	}
	if event.PaymentMode == "" {
		event.PaymentMode = models.PaymentModePlatform
	}
	_, err := r.db.ExecContext(ctx, query,
		event.ID, event.HostID,
		event.Title, event.HookLine, event.Mood, event.Description,
		event.CoverImageURL, pq.Array(event.GalleryURLs),
		event.IsOnline, event.MeetingLink, event.Location, event.LocationLat, event.LocationLng, event.GoogleMapsURL, event.DurationMinutes, event.MinGroupSize, event.MaxGroupSize, event.Capacity,
		pq.Array(nonNilStrings(event.Languages)), event.Level,
		event.PriceCents, event.IsFree, event.Time, event.EndTime, event.IsRecurring, event.RecurrenceRule,
		event.CancellationPolicy, event.Status, event.PublishedAt, event.PausedFrom, pq.Array(event.PausedDates),
		event.AISuggestion,
		event.CreatedAt, event.UpdatedAt,
		event.RequiresAttendeeDetails, pq.Array(event.AttendeeFields),
		event.TermsAndConditions, event.Slug,
		event.IsPrivate, event.AccessPasskey, event.PasskeyGrantsFree,
		event.ScheduleType, pq.Array(event.CustomDates),
		event.SessionType, event.BreakMinutes, event.SessionWindows,
		event.PrivateAccessMode,
		event.MonthlyPassPriceCents, event.MonthlyPassSessionLimit, event.MonthlyPassCapacity,
		event.PaymentMode,
	)
	return err
}

func (r *postgresEventRepository) Update(ctx context.Context, event *models.Event) error {
	query := `
		UPDATE events SET
			title = $1, hook_line = $2, mood = $3, description = $4,
			cover_image_url = $5, gallery_urls = $6,
			is_online = $7, meeting_link = $8, location = $9, location_lat = $10, location_lng = $11, google_maps_url = $12, duration_minutes = $13, min_group_size = $14, max_group_size = $15, capacity = $16,
			languages = $17, level = $18,
			price_cents = $19, is_free = $20, time = $21, end_time = $22, is_recurring = $23, recurrence_rule = $24,
			cancellation_policy = $25, status = $26, published_at = $27, paused_at = $28, paused_from = $29, paused_dates = $30,
			ai_suggestion = $31, avg_rating = $32, total_bookings = $33,
			requires_attendee_details = $34, attendee_fields = $35,
			terms_and_conditions = $36, slug = $37,
			is_private = $38, access_passkey = $39, passkey_grants_free = $40,
			schedule_type = $41, custom_dates = $42,
			session_type = $43, break_minutes = $44, session_windows = $45,
			private_access_mode = $46,
			monthly_pass_price_cents = $47, monthly_pass_session_limit = $48, monthly_pass_capacity = $49,
			payment_mode = $50
		WHERE id = $51
	`
	if event.ScheduleType == "" {
		event.ScheduleType = models.ScheduleTypeOneTime
	}
	if event.SessionType == "" {
		event.SessionType = models.SessionTypeGroup
	}
	if event.PrivateAccessMode == "" {
		event.PrivateAccessMode = models.PrivateAccessModePasskey
	}
	if event.PaymentMode == "" {
		event.PaymentMode = models.PaymentModePlatform
	}
	_, err := r.db.ExecContext(ctx, query,
		event.Title, event.HookLine, event.Mood, event.Description,
		event.CoverImageURL, pq.Array(event.GalleryURLs),
		event.IsOnline, event.MeetingLink, event.Location, event.LocationLat, event.LocationLng, event.GoogleMapsURL, event.DurationMinutes, event.MinGroupSize, event.MaxGroupSize, event.Capacity,
		pq.Array(nonNilStrings(event.Languages)), event.Level,
		event.PriceCents, event.IsFree, event.Time, event.EndTime, event.IsRecurring, event.RecurrenceRule,
		event.CancellationPolicy, event.Status, event.PublishedAt, event.PausedAt, event.PausedFrom, pq.Array(event.PausedDates),
		event.AISuggestion, event.AvgRating, event.TotalBookings,
		event.RequiresAttendeeDetails, pq.Array(event.AttendeeFields),
		event.TermsAndConditions, event.Slug,
		event.IsPrivate, event.AccessPasskey, event.PasskeyGrantsFree,
		event.ScheduleType, pq.Array(event.CustomDates),
		event.SessionType, event.BreakMinutes, event.SessionWindows,
		event.PrivateAccessMode,
		event.MonthlyPassPriceCents, event.MonthlyPassSessionLimit, event.MonthlyPassCapacity,
		event.PaymentMode,
		event.ID,
	)
	return err
}

func (r *postgresEventRepository) Delete(ctx context.Context, id uuid.UUID) error {
	query := `DELETE FROM events WHERE id = $1`
	_, err := r.db.ExecContext(ctx, query, id)
	return err
}

func (r *postgresEventRepository) GetBySlug(ctx context.Context, slug string) (*models.Event, error) {
	query := `SELECT ` + eventColumns + ` FROM events WHERE slug = $1`
	return scanEvent(r.db.QueryRowContext(ctx, query, slug))
}

func (r *postgresEventRepository) SlugExists(ctx context.Context, slug string) (bool, error) {
	var exists bool
	err := r.db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM events WHERE slug = $1)`, slug).Scan(&exists)
	return exists, err
}

func (r *postgresEventRepository) SlugExistsExcluding(ctx context.Context, slug string, excludeID uuid.UUID) (bool, error) {
	var exists bool
	err := r.db.QueryRowContext(ctx,
		`SELECT EXISTS(SELECT 1 FROM events WHERE slug = $1 AND id <> $2)`,
		slug, excludeID,
	).Scan(&exists)
	return exists, err
}

func (r *postgresEventRepository) GetByID(ctx context.Context, id uuid.UUID) (*models.Event, error) {
	query := `SELECT ` + eventColumns + ` FROM events WHERE id = $1`
	return scanEvent(r.db.QueryRowContext(ctx, query, id))
}

// hostManagesEvent is the SQL half of HostCanManage: the host owns the event, or
// holds an accepted co-host invitation for it. $1 is the host id. Used by the
// host-side list queries so a shared event shows up in the co-host's dashboard.
//
// Deliberately NOT used by any earnings query — money stays with the owner.
const hostManagesEvent = `(events.host_id = $1 OR EXISTS (
	SELECT 1 FROM event_co_hosts ch
	WHERE ch.event_id = events.id AND ch.host_id = $1 AND ch.status = 'accepted'))`

func (r *postgresEventRepository) AcceptedCoHostIDs(ctx context.Context, eventID uuid.UUID) ([]uuid.UUID, error) {
	rows, err := r.db.QueryContext(ctx,
		`SELECT host_id FROM event_co_hosts WHERE event_id = $1 AND status = 'accepted' ORDER BY created_at`, eventID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (r *postgresEventRepository) HostCanManage(ctx context.Context, eventID, hostID uuid.UUID) (bool, error) {
	const query = `SELECT EXISTS (
		SELECT 1 FROM events
		WHERE events.id = $2 AND ` + hostManagesEvent + `)`
	var ok bool
	err := r.db.QueryRowContext(ctx, query, hostID, eventID).Scan(&ok)
	return ok, err
}

func (r *postgresEventRepository) HasOpenBoost(ctx context.Context, eventID uuid.UUID) (bool, error) {
	var ok bool
	err := r.db.QueryRowContext(ctx, `SELECT EXISTS (
		SELECT 1 FROM event_boosts WHERE event_id = $1 AND status IN ('under_review', 'quote_ready', 'live'))`, eventID).Scan(&ok)
	return ok, err
}

func (r *postgresEventRepository) ListByHostID(ctx context.Context, hostID uuid.UUID) ([]*models.Event, error) {
	query := `SELECT ` + eventColumns + ` FROM events WHERE host_id = $1 ORDER BY created_at DESC`
	fmt.Printf("[EVENT_REPO] ListByHostID: hostID=%s\n", hostID)
	return r.scanEvents(ctx, query, hostID)
}

// ListManageableByHostID is ListByHostID widened to the experiences a host may
// MANAGE — their own plus any they co-host. Kept separate on purpose: every
// stats, ratings and earnings caller must stay owner-only, or a co-host's
// figures would count money and reviews that are not theirs.
func (r *postgresEventRepository) ListManageableByHostID(ctx context.Context, hostID uuid.UUID) ([]*models.Event, error) {
	query := `SELECT ` + eventColumns + ` FROM events WHERE ` + hostManagesEvent + ` ORDER BY created_at DESC`
	return r.scanEvents(ctx, query, hostID)
}

func (r *postgresEventRepository) ListByHostIDFiltered(ctx context.Context, hostID uuid.UUID, status *models.EventStatus, search string, sortBy string, limit, offset int) ([]*models.Event, error) {
	args := []interface{}{hostID}
	conditions := []string{hostManagesEvent}
	idx := 2

	if status != nil {
		conditions = append(conditions, fmt.Sprintf("status = $%d", idx))
		args = append(args, *status)
		idx++
	}
	if search != "" {
		conditions = append(conditions, fmt.Sprintf("title ILIKE $%d", idx))
		args = append(args, "%"+search+"%")
		idx++
	}

	orderBy := "created_at DESC"
	if sortBy == "oldest" {
		orderBy = "created_at ASC"
	}

	query := fmt.Sprintf(`SELECT %s FROM events WHERE %s ORDER BY %s LIMIT $%d OFFSET $%d`,
		eventColumns, strings.Join(conditions, " AND "), orderBy, idx, idx+1)
	args = append(args, limit, offset)

	return r.scanEvents(ctx, query, args...)
}

func (r *postgresEventRepository) ListByDateRange(ctx context.Context, hostID uuid.UUID, start, end time.Time) ([]*models.Event, error) {
	query := `SELECT ` + eventColumns + ` FROM events WHERE ` + hostManagesEvent + ` AND time >= $2 AND time < $3 ORDER BY time ASC`
	return r.scanEvents(ctx, query, hostID, start, end)
}

func (r *postgresEventRepository) ListTodayByHostID(ctx context.Context, hostID uuid.UUID, dayStart, dayEnd time.Time) ([]*models.Event, error) {
	query := `SELECT ` + eventColumns + ` FROM events WHERE ` + hostManagesEvent + ` AND time >= $2 AND time < $3 AND status = 'live' ORDER BY time ASC`
	return r.scanEvents(ctx, query, hostID, dayStart, dayEnd)
}

func (r *postgresEventRepository) ListByHostIDForIDs(ctx context.Context, hostID uuid.UUID) ([]uuid.UUID, error) {
	query := `SELECT id FROM events WHERE host_id = $1`
	rows, err := r.db.QueryContext(ctx, query, hostID)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var ids []uuid.UUID
	for rows.Next() {
		var id uuid.UUID
		if err := rows.Scan(&id); err != nil {
			return nil, err
		}
		ids = append(ids, id)
	}
	return ids, rows.Err()
}

func (r *postgresEventRepository) UpdateStatus(ctx context.Context, id uuid.UUID, status models.EventStatus) error {
	var query string
	switch status {
	case models.EventStatusLive:
		query = `UPDATE events SET status = $1, published_at = NOW(), paused_at = NULL WHERE id = $2`
	case models.EventStatusPaused:
		query = `UPDATE events SET status = $1, paused_at = NOW() WHERE id = $2`
	default:
		query = `UPDATE events SET status = $1 WHERE id = $2`
	}
	_, err := r.db.ExecContext(ctx, query, status, id)
	return err
}

func (r *postgresEventRepository) ListPublished(ctx context.Context, limit, offset int) ([]*models.Event, error) {
	// Drop finished one-off events here, before LIMIT: otherwise a page fills
	// with past events and pushes older-created but still-bookable ones (e.g.
	// weekly trips) off the default 20-row page.
	query := `SELECT ` + eventColumns + ` FROM events e
		WHERE status IN ('live', 'paused')
		  AND host_id IN (SELECT id FROM hosts WHERE is_active = TRUE)
		  AND NOT ` + eventExpiredSQL + `
		ORDER BY created_at DESC LIMIT $1 OFFSET $2`
	return r.scanEvents(ctx, query, limit, offset)
}

func (r *postgresEventRepository) ListPublicByHost(ctx context.Context, hostID uuid.UUID, before *time.Time, limit int) ([]*models.Event, error) {
	query := `SELECT ` + eventColumns + ` FROM events
		WHERE host_id = $1
		  AND status IN ('live', 'paused')
		  AND is_private = FALSE
		  AND ($2::timestamptz IS NULL OR time < $2)
		ORDER BY time DESC NULLS LAST, created_at DESC
		LIMIT $3`
	return r.scanEvents(ctx, query, hostID, before, limit)
}

func (r *postgresEventRepository) scanEvents(ctx context.Context, query string, args ...interface{}) ([]*models.Event, error) {
	rows, err := r.db.QueryContext(ctx, query, args...)
	if err != nil {
		fmt.Printf("[EVENT_REPO] scanEvents ERROR: %v\n", err)
		return nil, err
	}
	defer rows.Close()

	events := []*models.Event{}
	for rows.Next() {
		// Scan through scanEvent so the column list has exactly one reader —
		// this function used to keep its own copy of the field order, which
		// silently broke every list endpoint whenever a column was added.
		e, err := scanEvent(rows)
		if err != nil {
			fmt.Printf("[EVENT_REPO] scanEvents Scan ERROR: %v\n", err)
			return nil, err
		}
		fmt.Printf("[EVENT_REPO] scanEvents: Found event - id=%s, title=%s, hostID=%s, status=%v\n",
			e.ID, e.Title, e.HostID, e.Status)
		events = append(events, e)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	fmt.Printf("[EVENT_REPO] scanEvents: Total events found: %d\n", len(events))
	return events, nil
}

// IncrementBookingCount atomically increments the total_bookings counter for an event.
func (r *postgresEventRepository) IncrementBookingCount(ctx context.Context, eventID uuid.UUID, quantity int) error {
	query := `UPDATE events SET total_bookings = total_bookings + $1 WHERE id = $2`
	_, err := r.db.ExecContext(ctx, query, quantity, eventID)
	return err
}

// IncrementReviewCount atomically increments the total_reviews counter for an event.
func (r *postgresEventRepository) IncrementReviewCount(ctx context.Context, eventID uuid.UUID) error {
	query := `UPDATE events SET total_reviews = total_reviews + 1 WHERE id = $1`
	_, err := r.db.ExecContext(ctx, query, eventID)
	return err
}

// UpdateAverageRating updates the average rating for an event.
func (r *postgresEventRepository) UpdateAverageRating(ctx context.Context, eventID uuid.UUID, avgRating float64) error {
	query := `UPDATE events SET avg_rating = $1, updated_at = now() WHERE id = $2`
	_, err := r.db.ExecContext(ctx, query, avgRating, eventID)
	return err
}

func (r *postgresEventRepository) SetStateCode(ctx context.Context, id uuid.UUID, code string) error {
	_, err := r.db.ExecContext(ctx, `UPDATE events SET state_code = NULLIF($1, '') WHERE id = $2`, code, id)
	return err
}

// nonNilStrings writes a missing list as an empty array: the column is
// NOT NULL DEFAULT '{}', but an explicit NULL from pq.Array(nil) bypasses
// the default and fails the insert (events created without languages).
func nonNilStrings(s []string) []string {
	if s == nil {
		return []string{}
	}
	return s
}

// nextOccurrenceSQL is when event e can next be booked; NULL means it has
// ended. Same expression as the Node backend's NEXT_OCCURRENCE
// (src/lib/feed-sql.ts): custom_dates are checked one by one because e.time
// only holds the first date, and recurring events never end.
const nextOccurrenceSQL = `coalesce(
	(SELECT min(d::timestamptz) FROM unnest(e.custom_dates) d WHERE d::timestamptz > now()),
	CASE WHEN e.time > now() THEN e.time END,
	CASE WHEN e.is_recurring THEN now() END)`

func (r *postgresEventRepository) CountUpcomingLiveByHost(ctx context.Context, hostID, excludeID uuid.UUID) (int, error) {
	var n int
	err := r.db.QueryRowContext(ctx, `SELECT count(*) FROM events e
		WHERE e.host_id = $1 AND e.id <> $2 AND e.status = 'live' AND `+nextOccurrenceSQL+` IS NOT NULL`,
		hostID, excludeID).Scan(&n)
	return n, err
}

func (r *postgresEventRepository) SessionSummaries(ctx context.Context, events []*models.Event) error {
	if len(events) == 0 {
		return nil
	}
	ids := make([]uuid.UUID, len(events))
	byID := make(map[uuid.UUID]*models.Event, len(events))
	for i, e := range events {
		ids[i] = e.ID
		byID[e.ID] = e
	}
	rows, err := r.db.QueryContext(ctx, `SELECT e.id,
		CASE WHEN e.is_recurring THEN NULL ELSE greatest(coalesce(e.end_time, e.time),
			(SELECT max(d::timestamptz) FROM unnest(e.custom_dates) d)) END,
		`+nextOccurrenceSQL+` IS NULL,
		coalesce((SELECT max(s) FROM (SELECT sum(b.quantity) AS s FROM bookings b
			WHERE b.event_id = e.id AND b.status IN ('pending', 'confirmed')
			GROUP BY b.occurrence_date) x), 0)::int
		FROM events e WHERE e.id = ANY($1)`, pq.Array(ids))
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var id uuid.UUID
		var last sql.NullTime
		var ended bool
		var booked int
		if err := rows.Scan(&id, &last, &ended, &booked); err != nil {
			return err
		}
		e := byID[id]
		if last.Valid {
			t := last.Time
			e.LastSessionAt = &t
		}
		e.Ended, e.BookedSeats = &ended, &booked
	}
	return rows.Err()
}
