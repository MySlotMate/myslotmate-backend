-- +migrate Up
-- One row per WhatsApp message we hand to Kapso. Kapso answers 200 before
-- WhatsApp has accepted the message, so 'accepted' is not proof of delivery:
-- the Kapso webhook moves the row to delivered, read or failed.
-- No phone number or message text is stored here.
CREATE TABLE IF NOT EXISTS whatsapp_messages (
    id          TEXT PRIMARY KEY,                -- WhatsApp message id, or 'local:<uuid>' when the send was refused outright
    kind        TEXT NOT NULL DEFAULT 'other',   -- ticket | reminder | other
    booking_id  UUID REFERENCES bookings(id) ON DELETE CASCADE,
    status      TEXT NOT NULL DEFAULT 'accepted' CHECK (status IN ('accepted', 'delivered', 'read', 'failed')),
    error_code  INTEGER,                         -- WhatsApp's code, e.g. 131047 = outside the 24-hour window
    error_title TEXT,
    created_at  TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at  TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS whatsapp_messages_booking_idx ON whatsapp_messages (booking_id, kind) WHERE booking_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS whatsapp_messages_failed_idx ON whatsapp_messages (created_at) WHERE status = 'failed';

-- +migrate Down
DROP TABLE IF EXISTS whatsapp_messages;
