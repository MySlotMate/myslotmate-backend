-- +migrate Up
-- Promoter links (Phase 1): a host gives a promoter a tracking link
-- (myslotmate.com/r/CODE) and a matching host code. A booking that came from
-- either saves the commission the host owes that promoter. The host pays the
-- promoter outside the site and marks it paid; no money moves through
-- Myslotmate. Written best-effort after the booking, never part of the money
-- transaction (same as booking_attributions).
CREATE TABLE IF NOT EXISTS promoters (
    id               UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    host_id          UUID NOT NULL REFERENCES hosts(id) ON DELETE CASCADE,
    user_id          UUID NOT NULL REFERENCES users(id) ON DELETE CASCADE,
    event_id         UUID REFERENCES events(id) ON DELETE CASCADE, -- NULL = all the host's events
    code             TEXT NOT NULL CHECK (code ~ '^[A-Za-z0-9]{3,16}$'),
    commission_kind  TEXT NOT NULL CHECK (commission_kind IN ('percent', 'flat')),
    -- percent: whole percent 1-50; flat: paise per ticket, ₹1-₹5,000.
    commission_value INT NOT NULL CHECK (
        (commission_kind = 'percent' AND commission_value BETWEEN 1 AND 50) OR
        (commission_kind = 'flat' AND commission_value BETWEEN 100 AND 500000)),
    coupon_id        UUID REFERENCES coupons(id) ON DELETE SET NULL,
    is_active        BOOLEAN NOT NULL DEFAULT TRUE,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    updated_at       TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
-- Codes are unique across the whole site, case-insensitive.
CREATE UNIQUE INDEX IF NOT EXISTS promoters_code_key ON promoters (lower(code));
-- One active promoter per host and user.
CREATE UNIQUE INDEX IF NOT EXISTS promoters_host_user_active_key ON promoters (host_id, user_id) WHERE is_active;
CREATE INDEX IF NOT EXISTS idx_promoters_user ON promoters (user_id);

CREATE TABLE IF NOT EXISTS promoter_click_days (
    promoter_id UUID NOT NULL REFERENCES promoters(id) ON DELETE CASCADE,
    day         DATE NOT NULL,
    clicks      INT NOT NULL DEFAULT 0,
    PRIMARY KEY (promoter_id, day)
);

CREATE TABLE IF NOT EXISTS booking_promoter_commissions (
    booking_id       UUID PRIMARY KEY REFERENCES bookings(id) ON DELETE CASCADE,
    promoter_id      UUID NOT NULL REFERENCES promoters(id) ON DELETE CASCADE,
    source           TEXT NOT NULL CHECK (source IN ('link', 'code')),
    basis_cents      BIGINT NOT NULL,
    commission_kind  TEXT NOT NULL,
    commission_value INT NOT NULL,
    commission_cents BIGINT NOT NULL CHECK (commission_cents > 0),
    paid_at          TIMESTAMPTZ,
    paid_note        TEXT,
    paid_by          UUID REFERENCES users(id) ON DELETE SET NULL,
    created_at       TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_bpc_promoter ON booking_promoter_commissions (promoter_id);

-- The host code linked to a promoter. Ordinary host-code endpoints must not
-- rename or delete it; the promoter endpoints own it.
ALTER TABLE coupons ADD COLUMN IF NOT EXISTS promoter_id UUID REFERENCES promoters(id) ON DELETE CASCADE;
CREATE INDEX IF NOT EXISTS idx_coupons_promoter ON coupons (promoter_id) WHERE promoter_id IS NOT NULL;

-- +migrate Down
ALTER TABLE coupons DROP COLUMN IF EXISTS promoter_id;
DROP TABLE IF EXISTS booking_promoter_commissions;
DROP TABLE IF EXISTS promoter_click_days;
DROP TABLE IF EXISTS promoters;
