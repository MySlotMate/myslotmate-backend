package service

import (
	"context"
	"net/http"

	"github.com/google/uuid"
)

// The admin's switch for selling Pro, platform_settings "pro":
//
//	{"mode": "off" | "pilot" | "all", "host_ids": [...]}
//
// pilot opens it to the hosts in host_ids only. Missing or unreadable is off.
//
// Where Pro isn't open to a host, there is nothing to unlock: the tools it
// covers stay free, as before Pro, and direct UPI, which came with Pro, can't
// be turned on. A plan a host already pays for keeps working either way.
// Node reads the same row in src/modules/pro/pro.ts.

// proOpenSQL reports whether Pro is open to the host in $1.
const proOpenSQL = `EXISTS (SELECT 1 FROM platform_settings WHERE key = 'pro' AND (value->>'mode' = 'all'
	OR (value->>'mode' = 'pilot' AND value->'host_ids' ? $1::uuid::text)))`

var errProClosed = &ProError{http.StatusForbidden, "pro_not_open", "Pro isn't open to you yet."}

// open reports whether this host can buy Pro. uuid.Nil is someone who hasn't
// hosted yet: they are in no pilot.
func (s *ProService) open(ctx context.Context, hostID uuid.UUID) (open bool, err error) {
	err = s.db.QueryRowContext(ctx, `SELECT `+proOpenSQL, hostID).Scan(&open)
	return open, err
}

func (s *ProService) refuseIfClosed(ctx context.Context, hostID uuid.UUID) error {
	if open, err := s.open(ctx, hostID); err != nil {
		return err
	} else if !open {
		return errProClosed
	}
	return nil
}
