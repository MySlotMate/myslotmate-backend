package repository

import (
	"context"
	"database/sql"
	"myslotmate-backend/internal/models"
	"strings"
	"time"

	"github.com/google/uuid"
)

// UserRepository defines the interface for user data access (Abstract Factory / Repository Pattern)
// This interface allows swapping implementations (e.g., PostgreSQL, Mock for testing)
type UserRepository interface {
	// PhoneVerifiedAt is when the user last passed the phone OTP (nil if never).
	PhoneVerifiedAt(ctx context.Context, id uuid.UUID) (*time.Time, error)
	Create(ctx context.Context, user *models.User) error
	GetByEmail(ctx context.Context, email string) (*models.User, error)
	SetAuthUID(ctx context.Context, id uuid.UUID, authUID string) error
	GetByPhone(ctx context.Context, phone string) (*models.User, error)
	GetByID(ctx context.Context, id uuid.UUID) (*models.User, error)
	ExistsByEmail(ctx context.Context, email string) (bool, error)
	SetVerified(ctx context.Context, id uuid.UUID) error
	Update(ctx context.Context, user *models.User) error
	GetByAuthUID(ctx context.Context, authUID string) (*models.User, error)
	UpdateOTP(ctx context.Context, id uuid.UUID, otp string, expiresAt time.Time) error
	SetPhoneVerified(ctx context.Context, id uuid.UUID) error
	// FillEmail sets the email only when the user has none yet.
	FillEmail(ctx context.Context, id uuid.UUID, email string) error
	// SetVerifiedPhone stores a phone the user just proved they hold (OTP).
	SetVerifiedPhone(ctx context.Context, id uuid.UUID, phone string) error
}

// postgresUserRepository is the concrete implementation
type postgresUserRepository struct {
	db *sql.DB
}

// NewUserRepository Factory for creating a UserRepository
func NewUserRepository(db *sql.DB) UserRepository {
	return &postgresUserRepository{db: db}
}

func (r *postgresUserRepository) SetVerified(ctx context.Context, id uuid.UUID) error {
	query := `UPDATE users SET is_verified = true, verified_at = NOW(), updated_at = NOW() WHERE id = $1`
	_, err := r.db.ExecContext(ctx, query, id)
	return err
}

func (r *postgresUserRepository) UpdateOTP(ctx context.Context, id uuid.UUID, otp string, expiresAt time.Time) error {
	query := `UPDATE users SET otp = $2, otp_expires_at = $3, updated_at = NOW() WHERE id = $1`
	_, err := r.db.ExecContext(ctx, query, id, otp, expiresAt)
	return err
}

func (r *postgresUserRepository) FillEmail(ctx context.Context, id uuid.UUID, email string) error {
	_, err := r.db.ExecContext(ctx,
		`UPDATE users SET email = $2, updated_at = NOW() WHERE id = $1 AND (email IS NULL OR email = '')`,
		id, email)
	return err
}

func (r *postgresUserRepository) SetVerifiedPhone(ctx context.Context, id uuid.UUID, phone string) error {
	_, err := r.db.ExecContext(ctx,
		`UPDATE users SET phn_number = $2, is_phone_verified = true, phone_verified_at = NOW(), updated_at = NOW() WHERE id = $1`,
		id, phone)
	return err
}

func (r *postgresUserRepository) SetPhoneVerified(ctx context.Context, id uuid.UUID) error {
	query := `UPDATE users SET is_phone_verified = true, phone_verified_at = NOW(), updated_at = NOW() WHERE id = $1`
	_, err := r.db.ExecContext(ctx, query, id)
	return err
}

func (r *postgresUserRepository) Create(ctx context.Context, user *models.User) error {
	query := `
		INSERT INTO users (id, auth_uid, name, email, phn_number, avatar_url, city, is_verified, created_at, updated_at)
		VALUES ($1, $2, $3, $4, $5, $6, $7, $8, $9, $10)
	`
	if user.ID == uuid.Nil {
		user.ID = uuid.New()
	}

	_, err := r.db.ExecContext(ctx, query,
		user.ID,
		user.AuthUID,
		user.Name,
		user.Email,
		user.PhnNumber,
		user.AvatarURL,
		user.City,
		user.IsVerified,
		user.CreatedAt,
		user.UpdatedAt,
	)
	return err
}

func (r *postgresUserRepository) Update(ctx context.Context, user *models.User) error {
	query := `
		UPDATE users SET name = $2, avatar_url = $3, city = $4, updated_at = $5
		WHERE id = $1
	`
	_, err := r.db.ExecContext(ctx, query,
		user.ID,
		user.Name,
		user.AvatarURL,
		user.City,
		user.UpdatedAt,
	)
	return err
}

// SetAuthUID re-points a user row at a different auth identity. Used when a
// placeholder row (auth_uid "phone:<number>", created by an admin or by a
// phone-OTP login) is claimed by a real Firebase sign-in for the same email.
func (r *postgresUserRepository) SetAuthUID(ctx context.Context, id uuid.UUID, authUID string) error {
	_, err := r.db.ExecContext(ctx,
		`UPDATE users SET auth_uid = $2, updated_at = now() WHERE id = $1`, id, authUID)
	return err
}

const userColumns = `id, auth_uid, name, email, phn_number, avatar_url, city, is_verified, is_phone_verified, otp, otp_expires_at, verified_at, created_at, updated_at`

func scanUser(row interface {
	Scan(dest ...interface{}) error
}) (*models.User, error) {
	user := &models.User{}
	err := row.Scan(
		&user.ID,
		&user.AuthUID,
		&user.Name,
		&user.Email,
		&user.PhnNumber,
		&user.AvatarURL,
		&user.City,
		&user.IsVerified,
		&user.IsPhoneVerified,
		&user.OTP,
		&user.OTPExpiresAt,
		&user.VerifiedAt,
		&user.CreatedAt,
		&user.UpdatedAt,
	)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return user, nil
}

func (r *postgresUserRepository) GetByEmail(ctx context.Context, email string) (*models.User, error) {
	query := `SELECT ` + userColumns + ` FROM users WHERE email = $1`
	return scanUser(r.db.QueryRowContext(ctx, query, email))
}

// GetByPhone returns the oldest user with the given phone number, or (nil, nil)
// if none exists. Walk-in/on-spot bookings reuse an existing guest by phone so
// the same person isn't duplicated across repeat visits.
func (r *postgresUserRepository) GetByPhone(ctx context.Context, phone string) (*models.User, error) {
	// Extract the last 10 digits
	var sb strings.Builder
	for _, char := range phone {
		if char >= '0' && char <= '9' {
			sb.WriteRune(char)
		}
	}
	digits := sb.String()
	var clean10 string
	if len(digits) >= 10 {
		clean10 = digits[len(digits)-10:]
	}

	if clean10 == "" {
		query := `SELECT ` + userColumns + ` FROM users WHERE phn_number = $1 ORDER BY created_at ASC LIMIT 1`
		return scanUser(r.db.QueryRowContext(ctx, query, phone))
	}

	query := `SELECT ` + userColumns + ` FROM users 
              WHERE phn_number = $1 
                 OR phn_number = $2 
                 OR phn_number = '+91' || $2 
                 OR phn_number = '91' || $2 
                 OR phn_number = '0' || $2 
                 OR RIGHT(REGEXP_REPLACE(phn_number, '[^0-9]', '', 'g'), 10) = $2
              ORDER BY created_at ASC LIMIT 1`
	return scanUser(r.db.QueryRowContext(ctx, query, phone, clean10))
}

func (r *postgresUserRepository) GetByID(ctx context.Context, id uuid.UUID) (*models.User, error) {
	query := `SELECT ` + userColumns + ` FROM users WHERE id = $1`
	return scanUser(r.db.QueryRowContext(ctx, query, id))
}

func (r *postgresUserRepository) GetByAuthUID(ctx context.Context, authUID string) (*models.User, error) {
	query := `SELECT ` + userColumns + ` FROM users WHERE auth_uid = $1`
	return scanUser(r.db.QueryRowContext(ctx, query, authUID))
}

func (r *postgresUserRepository) ExistsByEmail(ctx context.Context, email string) (bool, error) {
	var exists bool
	query := `SELECT EXISTS(SELECT 1 FROM users WHERE email = $1)`
	err := r.db.QueryRowContext(ctx, query, email).Scan(&exists)
	return exists, err
}

// PhoneVerifiedAt is when the user last passed the phone OTP (nil if never).
func (r *postgresUserRepository) PhoneVerifiedAt(ctx context.Context, id uuid.UUID) (*time.Time, error) {
	var t *time.Time
	err := r.db.QueryRowContext(ctx, `SELECT phone_verified_at FROM users WHERE id = $1`, id).Scan(&t)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	return t, err
}
