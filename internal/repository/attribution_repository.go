package repository

import (
	"context"
	"database/sql"
	"strings"
	"time"

	"github.com/google/uuid"
)

// UTM is the set of ad tags a guest's landing link carried (utm_* query
// parameters, e.g. from a Meta ad).
type UTM struct {
	Source   string `json:"utm_source,omitempty"`
	Medium   string `json:"utm_medium,omitempty"`
	Campaign string `json:"utm_campaign,omitempty"`
	Term     string `json:"utm_term,omitempty"`
	Content  string `json:"utm_content,omitempty"`
	ID       string `json:"utm_id,omitempty"`
}

// Clean trims every tag, caps it at 200 characters and reports whether any
// tag is left. The tags come straight from a public URL.
func (u *UTM) Clean() bool {
	has := false
	for _, f := range []*string{&u.Source, &u.Medium, &u.Campaign, &u.Term, &u.Content, &u.ID} {
		s := strings.TrimSpace(*f)
		if r := []rune(s); len(r) > 200 {
			s = string(r[:200])
		}
		*f = s
		if s != "" {
			has = true
		}
	}
	return has
}

// AttributionRow is one campaign / ad set / ad line of the report.
type AttributionRow struct {
	Source       string `json:"utm_source"`
	Medium       string `json:"utm_medium"`
	Campaign     string `json:"utm_campaign"`
	Term         string `json:"utm_term"`
	Content      string `json:"utm_content"`
	Bookings     int    `json:"bookings"`
	Tickets      int    `json:"tickets"`
	RevenueCents int64  `json:"revenue_cents"`
	Cancelled    int    `json:"cancelled"`
}

type AttributionRepository interface {
	// Save stores the tags for a booking; a second save for the same booking
	// (idempotent retry) is ignored.
	Save(ctx context.Context, bookingID uuid.UUID, u UTM) error
	// Report groups attributed bookings made in [from, to); nil means open.
	Report(ctx context.Context, from, to *time.Time) ([]AttributionRow, error)
}

type postgresAttributionRepository struct{ db *sql.DB }

func NewAttributionRepository(db *sql.DB) AttributionRepository {
	return &postgresAttributionRepository{db: db}
}

func nullIfEmpty(s string) interface{} {
	if s == "" {
		return nil
	}
	return s
}

func (r *postgresAttributionRepository) Save(ctx context.Context, bookingID uuid.UUID, u UTM) error {
	_, err := r.db.ExecContext(ctx, `INSERT INTO booking_attributions
		(booking_id, utm_source, utm_medium, utm_campaign, utm_term, utm_content, utm_id)
		VALUES ($1, $2, $3, $4, $5, $6, $7) ON CONFLICT (booking_id) DO NOTHING`,
		bookingID, nullIfEmpty(u.Source), nullIfEmpty(u.Medium), nullIfEmpty(u.Campaign),
		nullIfEmpty(u.Term), nullIfEmpty(u.Content), nullIfEmpty(u.ID))
	return err
}

func (r *postgresAttributionRepository) Report(ctx context.Context, from, to *time.Time) ([]AttributionRow, error) {
	rows, err := r.db.QueryContext(ctx, `SELECT
			COALESCE(a.utm_source, ''), COALESCE(a.utm_medium, ''), COALESCE(a.utm_campaign, ''),
			COALESCE(a.utm_term, ''), COALESCE(a.utm_content, ''),
			COUNT(*) FILTER (WHERE b.status = 'confirmed'),
			COALESCE(SUM(b.quantity) FILTER (WHERE b.status = 'confirmed'), 0)::bigint,
			COALESCE(SUM(COALESCE(b.amount_cents, 0)) FILTER (WHERE b.status = 'confirmed'), 0)::bigint,
			COUNT(*) FILTER (WHERE b.status IN ('cancelled', 'refunded'))
		FROM booking_attributions a
		JOIN bookings b ON b.id = a.booking_id
		WHERE ($1::timestamptz IS NULL OR b.created_at >= $1)
		  AND ($2::timestamptz IS NULL OR b.created_at < $2)
		GROUP BY 1, 2, 3, 4, 5
		ORDER BY 8 DESC, 6 DESC`, from, to)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []AttributionRow{}
	for rows.Next() {
		var a AttributionRow
		if err := rows.Scan(&a.Source, &a.Medium, &a.Campaign, &a.Term, &a.Content,
			&a.Bookings, &a.Tickets, &a.RevenueCents, &a.Cancelled); err != nil {
			return nil, err
		}
		out = append(out, a)
	}
	return out, rows.Err()
}
