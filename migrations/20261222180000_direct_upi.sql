-- +migrate Up
-- Direct UPI: a verified host can have guests pay their own UPI account
-- instead of paying through Myslotmate. We never hold that money.
CREATE TABLE IF NOT EXISTS host_upi (
    host_id    UUID PRIMARY KEY REFERENCES hosts(id) ON DELETE CASCADE,
    upi_id     TEXT NOT NULL,
    payee_name TEXT NOT NULL,
    created_at TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- 'platform': guests pay through Myslotmate. 'upi': straight to the host.
ALTER TABLE events ADD COLUMN IF NOT EXISTS payment_mode TEXT NOT NULL DEFAULT 'platform'
    CHECK (payment_mode IN ('platform', 'upi'));

-- +migrate Down
ALTER TABLE events DROP COLUMN IF EXISTS payment_mode;
DROP TABLE IF EXISTS host_upi;
