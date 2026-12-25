-- +migrate Up
-- Automatic renewal of Host Pro through a Razorpay subscription (UPI Autopay
-- or a card). Razorpay charges on its own schedule and tells us by webhook;
-- each charge becomes a host_pro_payments row and adds time to host_pro.

-- Razorpay's own plan for each price. Made on first use; a new price or a new
-- key (test or live) gets a new one, because Razorpay plans can't be edited.
CREATE TABLE IF NOT EXISTS host_pro_gateway_plans (
    key_id           TEXT NOT NULL,
    plan             TEXT NOT NULL CHECK (plan IN ('monthly', 'yearly')),
    amount_cents     BIGINT NOT NULL CHECK (amount_cents > 0),
    razorpay_plan_id TEXT NOT NULL,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT now(),
    PRIMARY KEY (key_id, plan, amount_cents)
);

-- created: waiting for the host to approve it. active: renewing. retrying: a
-- charge failed and Razorpay is trying again. paused: the host paused it in
-- their UPI app. failed: Razorpay gave up. cancelled, ended: over.
CREATE TABLE IF NOT EXISTS host_pro_autopay (
    id                       UUID PRIMARY KEY,
    host_id                  UUID NOT NULL REFERENCES hosts(id) ON DELETE CASCADE,
    plan                     TEXT NOT NULL CHECK (plan IN ('monthly', 'yearly')),
    amount_cents             BIGINT NOT NULL CHECK (amount_cents > 0),
    razorpay_subscription_id TEXT NOT NULL UNIQUE,
    status                   TEXT NOT NULL DEFAULT 'created'
        CHECK (status IN ('created', 'active', 'retrying', 'paused', 'failed', 'cancelled', 'ended')),
    starts_at                TIMESTAMPTZ, -- first charge; null = charged on approval
    next_charge_at           TIMESTAMPTZ,
    last_event_at            TIMESTAMPTZ, -- newest gateway event applied; older ones don't change the status
    created_at               TIMESTAMPTZ NOT NULL DEFAULT now(),
    updated_at               TIMESTAMPTZ NOT NULL DEFAULT now()
);
CREATE INDEX IF NOT EXISTS host_pro_autopay_host_idx ON host_pro_autopay (host_id, created_at DESC);
-- One running autopay per host, so nobody is charged twice.
CREATE UNIQUE INDEX IF NOT EXISTS host_pro_autopay_live_uq
    ON host_pro_autopay (host_id) WHERE status IN ('active', 'retrying', 'paused');

-- An autopay charge has no order when the checkout reports it first.
ALTER TABLE host_pro_payments ALTER COLUMN razorpay_order_id DROP NOT NULL;
ALTER TABLE host_pro_payments ADD COLUMN IF NOT EXISTS autopay_id UUID REFERENCES host_pro_autopay(id) ON DELETE SET NULL;
ALTER TABLE host_pro_payments ADD COLUMN IF NOT EXISTS autopay_cycle INT;
CREATE UNIQUE INDEX IF NOT EXISTS host_pro_payments_autopay_cycle_uq
    ON host_pro_payments (autopay_id, autopay_cycle);

-- Is this host on Pro? A renewal can land up to 3 days late while Razorpay
-- retries, so Pro stays on for 4 days past the end while autopay is running.
CREATE OR REPLACE FUNCTION host_pro_active(h UUID) RETURNS BOOLEAN LANGUAGE sql STABLE AS
$$ SELECT EXISTS (SELECT 1 FROM host_pro p WHERE p.host_id = h AND (p.active_until > now()
    OR p.active_until > now() - interval '4 days' AND EXISTS (
        SELECT 1 FROM host_pro_autopay a WHERE a.host_id = h AND a.status IN ('active', 'retrying')))) $$;

-- +migrate Down
DROP FUNCTION IF EXISTS host_pro_active(UUID);
DROP INDEX IF EXISTS host_pro_payments_autopay_cycle_uq;
-- Payments that came through autopay have no order id; give them a stand-in so
-- the column can be required again without losing the record.
UPDATE host_pro_payments SET razorpay_order_id = 'autopay_' || id WHERE razorpay_order_id IS NULL;
ALTER TABLE host_pro_payments DROP COLUMN IF EXISTS autopay_cycle;
ALTER TABLE host_pro_payments DROP COLUMN IF EXISTS autopay_id;
ALTER TABLE host_pro_payments ALTER COLUMN razorpay_order_id SET NOT NULL;
DROP TABLE IF EXISTS host_pro_autopay;
DROP TABLE IF EXISTS host_pro_gateway_plans;
