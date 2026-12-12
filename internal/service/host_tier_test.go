package service

import (
	"testing"
	"time"

	"myslotmate-backend/internal/models"
)

// A professional application makes the host professional on first approval
// only; a later re-approval keeps the admin's Host type choice.
func TestApprovedTierFirstApprovalOnly(t *testing.T) {
	h := &models.Host{}
	h.HostType = models.HostTypeProfessional
	applyApprovedTier(h)
	if !h.IsProfessional {
		t.Fatal("first approval of a professional application should set professional")
	}

	now := time.Now()
	h.ApprovedAt = &now
	h.IsProfessional = false // admin switched them to Community
	applyApprovedTier(h)
	if h.IsProfessional {
		t.Fatal("re-approval must not undo the admin's Community choice")
	}

	c := &models.Host{}
	c.HostType = models.HostTypeCommunity
	applyApprovedTier(c)
	if c.IsProfessional {
		t.Fatal("a community application never sets professional")
	}
}
