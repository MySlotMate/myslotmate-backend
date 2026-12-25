package repository

import (
	"context"
	"database/sql"
	"errors"

	"github.com/google/uuid"
)

// Kinds of WhatsApp message that belong to a booking and are retried when they
// fail. Everything else is recorded as WhatsappKindOther.
const (
	WhatsappKindTicket   = "ticket"
	WhatsappKindReminder = "reminder"
	WhatsappKindOther    = "other"
)

// WhatsappMessageRepository records what we handed to Kapso and what WhatsApp
// later said happened to it.
type WhatsappMessageRepository interface {
	// RecordSend stores one attempt. An attempt that was refused outright has no
	// messageID; sendErr then says why. bookingID is uuid.Nil when there is none.
	RecordSend(ctx context.Context, messageID, kind string, bookingID uuid.UUID, sendErr error) error
	// MarkFailed stores a late failure and, unless another copy got through,
	// clears the booking's sent flag so the message can be tried again. It
	// reports the message's kind, or "" when the failure was already known.
	MarkFailed(ctx context.Context, messageID string, code int, title string) (string, error)
	// MarkStatus stores 'delivered' or 'read' for a message we sent.
	MarkStatus(ctx context.Context, messageID, status string) error
}

type postgresWhatsappMessageRepository struct{ db *sql.DB }

func NewWhatsappMessageRepository(db *sql.DB) WhatsappMessageRepository {
	return &postgresWhatsappMessageRepository{db: db}
}

func (r *postgresWhatsappMessageRepository) RecordSend(ctx context.Context, messageID, kind string, bookingID uuid.UUID, sendErr error) error {
	booking := uuid.NullUUID{UUID: bookingID, Valid: bookingID != uuid.Nil}
	if sendErr != nil {
		msg := []rune(sendErr.Error())
		if len(msg) > 300 {
			msg = msg[:300]
		}
		_, err := r.db.ExecContext(ctx, `INSERT INTO whatsapp_messages (id, kind, booking_id, status, error_title)
			VALUES ($1, $2, $3, 'failed', $4)`, "local:"+uuid.NewString(), kind, booking, string(msg))
		return err
	}
	// The webhook can beat us here; keep the status it stored.
	_, err := r.db.ExecContext(ctx, `INSERT INTO whatsapp_messages (id, kind, booking_id) VALUES ($1, $2, $3)
		ON CONFLICT (id) DO UPDATE SET kind = EXCLUDED.kind, booking_id = EXCLUDED.booking_id`, messageID, kind, booking)
	return err
}

func (r *postgresWhatsappMessageRepository) MarkFailed(ctx context.Context, messageID string, code int, title string) (string, error) {
	tx, err := r.db.BeginTx(ctx, nil)
	if err != nil {
		return "", err
	}
	defer func() { _ = tx.Rollback() }()

	var kind string
	var booking uuid.NullUUID
	// Kapso retries webhooks, so only the first report of a failure counts.
	err = tx.QueryRowContext(ctx, `INSERT INTO whatsapp_messages (id, status, error_code, error_title)
		VALUES ($1, 'failed', NULLIF($2, 0), $3)
		ON CONFLICT (id) DO UPDATE SET status = 'failed', error_code = EXCLUDED.error_code,
			error_title = EXCLUDED.error_title, updated_at = now()
		WHERE whatsapp_messages.status = 'accepted'
		RETURNING kind, booking_id`, messageID, code, title).Scan(&kind, &booking)
	if errors.Is(err, sql.ErrNoRows) {
		return "", nil
	}
	if err != nil {
		return "", err
	}

	column := map[string]string{
		WhatsappKindTicket:   "notification_sent_whatsapp",
		WhatsappKindReminder: "reminder_notification_sent_whatsapp",
	}[kind]
	if booking.Valid && column != "" {
		if _, err := tx.ExecContext(ctx, `UPDATE bookings SET `+column+` = false
			WHERE id = $1 AND NOT EXISTS (SELECT 1 FROM whatsapp_messages m
				WHERE m.booking_id = $1 AND m.kind = $2 AND m.status <> 'failed')`, booking.UUID, kind); err != nil {
			return "", err
		}
	}
	return kind, tx.Commit()
}

func (r *postgresWhatsappMessageRepository) MarkStatus(ctx context.Context, messageID, status string) error {
	_, err := r.db.ExecContext(ctx, `UPDATE whatsapp_messages SET status = $2, updated_at = now()
		WHERE id = $1 AND status IN ('accepted', 'delivered')`, messageID, status)
	return err
}
