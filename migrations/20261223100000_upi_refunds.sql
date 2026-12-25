-- +migrate Up
-- Refunds of direct UPI payments. The host sends the money back from their own
-- account, so, as with the payment itself, we only record what each side says:
--   refund_due:      the host has to send it back; overdue refunds pause them
--   refund_sent:     the host gave the refund's transaction number
--   refund_disputed: one side disagrees and our team decides (dispute_by)
--   refunded:        the guest has it (they said so, didn't object in time, or
--                    our team checked)
-- 'cancelled' with dispute_by set means our team found nothing to return.
ALTER TABLE upi_payments DROP CONSTRAINT IF EXISTS upi_payments_status_check;
ALTER TABLE upi_payments ADD CONSTRAINT upi_payments_status_check CHECK (status IN
    ('waiting', 'claimed', 'received', 'not_received', 'expired', 'cancelled',
     'refund_due', 'refund_sent', 'refund_disputed', 'refunded'));

ALTER TABLE upi_payments
    ADD COLUMN IF NOT EXISTS refund_due_at    TIMESTAMPTZ,       -- the host's time to pay runs from here
    ADD COLUMN IF NOT EXISTS refund_reference TEXT,              -- the refund's 12-digit transaction number
    ADD COLUMN IF NOT EXISTS refund_sent_at   TIMESTAMPTZ,
    ADD COLUMN IF NOT EXISTS dispute_by       TEXT CHECK (dispute_by IN ('host', 'guest')),
    ADD COLUMN IF NOT EXISTS team_note        TEXT,              -- why our team decided as it did
    ADD COLUMN IF NOT EXISTS team_by          TEXT,
    ADD COLUMN IF NOT EXISTS team_at          TIMESTAMPTZ;
UPDATE upi_payments SET refund_due_at = updated_at WHERE status = 'refund_due' AND refund_due_at IS NULL;

DROP INDEX IF EXISTS upi_payments_reference_idx;
CREATE UNIQUE INDEX upi_payments_reference_idx ON upi_payments (reference)
    WHERE status IN ('claimed', 'received', 'refund_due', 'refund_sent', 'refund_disputed', 'refunded');
DROP INDEX IF EXISTS upi_payments_open_idx;
CREATE INDEX upi_payments_open_idx ON upi_payments (status, expires_at)
    WHERE status IN ('waiting', 'claimed', 'refund_due', 'refund_sent', 'refund_disputed');

-- +migrate Down
UPDATE upi_payments SET status = 'refund_due' WHERE status IN ('refund_sent', 'refund_disputed');
UPDATE upi_payments SET status = 'cancelled' WHERE status = 'refunded';
DROP INDEX IF EXISTS upi_payments_reference_idx;
CREATE UNIQUE INDEX upi_payments_reference_idx ON upi_payments (reference)
    WHERE status IN ('claimed', 'received', 'refund_due');
DROP INDEX IF EXISTS upi_payments_open_idx;
CREATE INDEX upi_payments_open_idx ON upi_payments (status, expires_at)
    WHERE status IN ('waiting', 'claimed');
ALTER TABLE upi_payments
    DROP COLUMN IF EXISTS refund_due_at, DROP COLUMN IF EXISTS refund_reference, DROP COLUMN IF EXISTS refund_sent_at,
    DROP COLUMN IF EXISTS dispute_by, DROP COLUMN IF EXISTS team_note, DROP COLUMN IF EXISTS team_by, DROP COLUMN IF EXISTS team_at;
ALTER TABLE upi_payments DROP CONSTRAINT IF EXISTS upi_payments_status_check;
ALTER TABLE upi_payments ADD CONSTRAINT upi_payments_status_check CHECK (status IN
    ('waiting', 'claimed', 'received', 'not_received', 'expired', 'cancelled', 'refund_due'));
