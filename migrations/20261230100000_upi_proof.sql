-- +migrate Up
-- The guest's optional payment screenshot, for the host to compare. It is not
-- proof of payment. Holds the S3 key only; the file is private.
ALTER TABLE upi_payments ADD COLUMN IF NOT EXISTS proof_key TEXT;

-- +migrate Down
ALTER TABLE upi_payments DROP COLUMN IF EXISTS proof_key;
