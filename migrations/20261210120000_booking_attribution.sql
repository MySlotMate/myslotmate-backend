-- +migrate Up
-- Ad attribution: the UTM tags on the link a guest arrived from (e.g. a Meta
-- ad), saved with the booking it led to. One row per booking at most; bookings
-- without UTM tags have no row. Written best-effort after the booking, never
-- part of the money transaction.
CREATE TABLE IF NOT EXISTS booking_attributions (
    booking_id   UUID PRIMARY KEY REFERENCES bookings(id) ON DELETE CASCADE,
    utm_source   TEXT,
    utm_medium   TEXT,
    utm_campaign TEXT,
    utm_term     TEXT,
    utm_content  TEXT,
    utm_id       TEXT,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_booking_attributions_campaign ON booking_attributions (utm_campaign);

-- +migrate Down
DROP TABLE IF EXISTS booking_attributions;
