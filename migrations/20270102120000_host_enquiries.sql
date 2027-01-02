-- +migrate Up
-- Questions from people thinking about hosting, sent from the ads page
-- (/for-hosts). Separate from host applications: no account is needed.
CREATE TABLE IF NOT EXISTS host_enquiries (
    id           UUID PRIMARY KEY DEFAULT gen_random_uuid(),
    name         TEXT NOT NULL,
    email        TEXT NOT NULL,
    phone        TEXT NOT NULL, -- +91XXXXXXXXXX
    whatsapp     TEXT NOT NULL, -- +91XXXXXXXXXX, often the same as phone
    city         TEXT NOT NULL,
    message      TEXT NOT NULL DEFAULT '',
    utm          JSONB NOT NULL DEFAULT '{}', -- the ad they came from
    contacted_at TIMESTAMPTZ,
    contacted_by TEXT,
    created_at   TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
CREATE INDEX IF NOT EXISTS idx_host_enquiries_created ON host_enquiries (created_at DESC);

-- +migrate Down
DROP TABLE IF EXISTS host_enquiries;
