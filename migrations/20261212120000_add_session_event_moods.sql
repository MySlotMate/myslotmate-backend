-- +migrate Up
-- 1:1 session categories as event moods. The website's session picker sends
-- these (career, tutoring, ... mindfulness), but the enum and the Go model only
-- knew the experience moods, so every 1:1 session failed to save with
-- "invalid event mood".

ALTER TYPE event_mood ADD VALUE IF NOT EXISTS 'career';
ALTER TYPE event_mood ADD VALUE IF NOT EXISTS 'tutoring';
ALTER TYPE event_mood ADD VALUE IF NOT EXISTS 'languages';
ALTER TYPE event_mood ADD VALUE IF NOT EXISTS 'music';
ALTER TYPE event_mood ADD VALUE IF NOT EXISTS 'coaching';
ALTER TYPE event_mood ADD VALUE IF NOT EXISTS 'mindfulness';
ALTER TYPE event_mood ADD VALUE IF NOT EXISTS 'design';
ALTER TYPE event_mood ADD VALUE IF NOT EXISTS 'tech';
ALTER TYPE event_mood ADD VALUE IF NOT EXISTS 'business';
ALTER TYPE event_mood ADD VALUE IF NOT EXISTS 'cooking';

-- +migrate Down
-- PostgreSQL cannot remove enum values; leaving them is harmless.
