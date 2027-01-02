package repository

import (
	"context"
	"database/sql"
	"encoding/json"
	"time"

	"github.com/google/uuid"
)

// HostEnquiry is a question from someone thinking about hosting.
type HostEnquiry struct {
	ID          uuid.UUID  `json:"id"`
	Name        string     `json:"name"`
	Email       string     `json:"email"`
	Phone       string     `json:"phone"`
	Whatsapp    string     `json:"whatsapp"`
	City        string     `json:"city"`
	Message     string     `json:"message"`
	UTM         UTM        `json:"utm"`
	ContactedAt *time.Time `json:"contacted_at"`
	ContactedBy *string    `json:"contacted_by"`
	CreatedAt   time.Time  `json:"created_at"`
}

type HostEnquiryRepository struct{ db *sql.DB }

func NewHostEnquiryRepository(db *sql.DB) *HostEnquiryRepository {
	return &HostEnquiryRepository{db: db}
}

func (r *HostEnquiryRepository) Create(ctx context.Context, e *HostEnquiry) error {
	utm, err := json.Marshal(e.UTM)
	if err != nil {
		return err
	}
	return r.db.QueryRowContext(ctx, `
		INSERT INTO host_enquiries (name, email, phone, whatsapp, city, message, utm)
		VALUES ($1, $2, $3, $4, $5, $6, $7) RETURNING id, created_at`,
		e.Name, e.Email, e.Phone, e.Whatsapp, e.City, e.Message, string(utm)).Scan(&e.ID, &e.CreatedAt)
}

// List returns the newest enquiries first.
// ponytail: capped at 1,000; add paging when the list gets near it.
func (r *HostEnquiryRepository) List(ctx context.Context) ([]HostEnquiry, error) {
	rows, err := r.db.QueryContext(ctx, `
		SELECT id, name, email, phone, whatsapp, city, message, utm, contacted_at, contacted_by, created_at
		  FROM host_enquiries ORDER BY created_at DESC LIMIT 1000`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []HostEnquiry{}
	for rows.Next() {
		var e HostEnquiry
		var utm []byte
		if err := rows.Scan(&e.ID, &e.Name, &e.Email, &e.Phone, &e.Whatsapp, &e.City, &e.Message, &utm,
			&e.ContactedAt, &e.ContactedBy, &e.CreatedAt); err != nil {
			return nil, err
		}
		if err := json.Unmarshal(utm, &e.UTM); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

// SetContacted marks an enquiry as handled, or puts it back. False = no such enquiry.
func (r *HostEnquiryRepository) SetContacted(ctx context.Context, id uuid.UUID, contacted bool, by string) (bool, error) {
	res, err := r.db.ExecContext(ctx, `
		UPDATE host_enquiries
		   SET contacted_at = CASE WHEN $2 THEN NOW() END,
		       contacted_by = CASE WHEN $2 THEN $3::text END
		 WHERE id = $1`, id, contacted, by)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}
