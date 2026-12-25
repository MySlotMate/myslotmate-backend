-- +migrate Up
-- Host Pro: a paid plan (monthly or yearly) that unlocks co-hosting, codes and
-- offers, private events and guest list upload. Paid up front through Razorpay;
-- each payment adds time to active_until (automatic renewal: host_pro_autopay).
CREATE TABLE IF NOT EXISTS host_pro (
    host_id      UUID PRIMARY KEY REFERENCES hosts(id) ON DELETE CASCADE,
    plan         TEXT NOT NULL CHECK (plan IN ('monthly', 'yearly')),
    active_until TIMESTAMPTZ NOT NULL,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at   TIMESTAMPTZ NOT NULL DEFAULT now()
);

-- One row per checkout. amount_cents is what the host pays, GST included.
CREATE TABLE IF NOT EXISTS host_pro_payments (
    id                  UUID PRIMARY KEY,
    host_id             UUID NOT NULL REFERENCES hosts(id) ON DELETE CASCADE,
    plan                TEXT NOT NULL CHECK (plan IN ('monthly', 'yearly')),
    amount_cents        BIGINT NOT NULL CHECK (amount_cents > 0),
    razorpay_order_id   TEXT NOT NULL UNIQUE,
    razorpay_payment_id TEXT UNIQUE,
    status              TEXT NOT NULL DEFAULT 'created' CHECK (status IN ('created', 'paid')),
    period_from         TIMESTAMPTZ,
    period_until        TIMESTAMPTZ,
    created_at          TIMESTAMPTZ NOT NULL DEFAULT now(),
    paid_at             TIMESTAMPTZ
);
CREATE INDEX IF NOT EXISTS host_pro_payments_host_idx ON host_pro_payments (host_id, created_at DESC);

-- The tax invoice for a Pro payment. source_id is the host_pro_payments row.
ALTER TABLE invoices DROP CONSTRAINT IF EXISTS invoices_source_type_check;
ALTER TABLE invoices ADD CONSTRAINT invoices_source_type_check
    CHECK (source_type IN ('booking', 'pass', 'host_commission', 'boost_budget', 'host_pro'));
CREATE UNIQUE INDEX IF NOT EXISTS invoices_host_pro_payment_uq
    ON invoices (source_id, kind) WHERE source_type = 'host_pro';

-- +migrate Down
DROP INDEX IF EXISTS invoices_host_pro_payment_uq;
ALTER TABLE invoices DROP CONSTRAINT IF EXISTS invoices_source_type_check;
ALTER TABLE invoices ADD CONSTRAINT invoices_source_type_check
    CHECK (source_type IN ('booking', 'pass', 'host_commission', 'boost_budget'));
DROP TABLE IF EXISTS host_pro_payments;
DROP TABLE IF EXISTS host_pro;
