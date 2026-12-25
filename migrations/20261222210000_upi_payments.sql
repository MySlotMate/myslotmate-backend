-- +migrate Up
-- One row per booking paid straight to the host's UPI. We never hold this
-- money, so there are no wallet, ledger or payout rows for it: this is the
-- only record of what the guest says they paid and what the host answered.
CREATE TABLE IF NOT EXISTS upi_payments (
    booking_id   UUID PRIMARY KEY REFERENCES bookings(id) ON DELETE CASCADE,
    amount_cents BIGINT NOT NULL CHECK (amount_cents > 0),
    -- The account shown to this guest, kept even if the host changes theirs.
    upi_id       TEXT NOT NULL,
    payee_name   TEXT NOT NULL,
    -- waiting:      seat held until expires_at while the guest pays
    -- claimed:      the guest says they paid; the seat waits for the host
    -- received:     the host confirmed, so the booking is confirmed
    -- not_received: the host didn't find it; the seat is released
    -- expired:      the guest ran out of time; the seat is released
    -- cancelled:    given up before paying
    -- refund_due:   the host has money for a seat the guest no longer has
    status       TEXT NOT NULL DEFAULT 'waiting' CHECK (status IN
        ('waiting', 'claimed', 'received', 'not_received', 'expired', 'cancelled', 'refund_due')),
    reference    TEXT,                          -- the guest's 12-digit UPI transaction number
    claims       INT NOT NULL DEFAULT 0,        -- times the guest said they paid
    expires_at   TIMESTAMPTZ NOT NULL,
    claimed_at   TIMESTAMPTZ,
    answered_at  TIMESTAMPTZ,
    alerted_at   TIMESTAMPTZ,                   -- when our team heard the host hadn't answered
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- One transaction can't pay for two bookings.
CREATE UNIQUE INDEX IF NOT EXISTS upi_payments_reference_idx ON upi_payments (reference)
    WHERE status IN ('claimed', 'received', 'refund_due');
-- The two timers only look at unfinished payments.
CREATE INDEX IF NOT EXISTS upi_payments_open_idx ON upi_payments (status, expires_at)
    WHERE status IN ('waiting', 'claimed');

-- +migrate Down
DROP TABLE IF EXISTS upi_payments;
