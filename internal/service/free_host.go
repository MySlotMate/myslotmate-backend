package service

import (
	"context"
	"errors"
	"fmt"

	"github.com/google/uuid"

	"myslotmate-backend/internal/models"
)

// Free hosting: any signed-in user may host, but until their host
// application is approved their events are free, capped in size, and only a
// few can be live at once. Approval (verification) lifts all three. Same
// numbers as the Node backend (src/modules/event/free-host.ts) and the website.
const (
	FreeHostMaxCapacity   = 50
	FreeHostMaxLiveEvents = 3
)

// ErrFreeHostLimit wraps every free-host refusal so controllers can answer 403.
var ErrFreeHostLimit = errors.New("free host limit")

func freeHostErr(msg string) error { return fmt.Errorf("%w: %s", ErrFreeHostLimit, msg) }

// eventIsPaid: a ticket price, a paid tier, or a monthly pass.
func eventIsPaid(e *models.Event, tierPrices []int64) bool {
	if e.PriceCents != nil && *e.PriceCents > 0 {
		return true
	}
	if e.MonthlyPassPriceCents != nil && *e.MonthlyPassPriceCents > 0 {
		return true
	}
	for _, p := range tierPrices {
		if p > 0 {
			return true
		}
	}
	return false
}

// checkFreeHostEvent refuses only what a change introduces, so an unapproved
// host whose older event already breaks a rule can still fix a typo on it.
// before is nil on create.
func checkFreeHostEvent(before *models.Event, beforeTiers []int64, after *models.Event, afterTiers []int64) error {
	if eventIsPaid(after, afterTiers) && (before == nil || !eventIsPaid(before, beforeTiers)) {
		return freeHostErr("paid tickets and passes open once you're a verified host. Make this experience free, or get verified")
	}
	if after.Capacity > FreeHostMaxCapacity && (before == nil || after.Capacity > before.Capacity) {
		return freeHostErr(fmt.Sprintf("free hosts can have up to %d guests per experience. Get verified for more", FreeHostMaxCapacity))
	}
	return nil
}

// isFreeHost reports whether the event owner is not yet approved.
func (s *eventService) isFreeHost(ctx context.Context, hostID uuid.UUID) (bool, error) {
	if s.hostRepo == nil {
		return false, nil
	}
	h, err := s.hostRepo.GetByID(ctx, hostID)
	if err != nil {
		return false, err
	}
	return h != nil && h.ApplicationStatus != models.HostApplicationApproved, nil
}

// checkFreeHostGoingLive is called whenever an event becomes live (create as
// live, publish, resume). Ended events don't count toward the cap.
// ponytail: count-then-write with no lock, so two publishes at the same instant
// can reach 4 live. Lock the host row (SELECT ... FOR UPDATE) if that matters.
func (s *eventService) checkFreeHostGoingLive(ctx context.Context, ownerID, eventID uuid.UUID) error {
	free, err := s.isFreeHost(ctx, ownerID)
	if err != nil || !free {
		return err
	}
	n, err := s.eventRepo.CountUpcomingLiveByHost(ctx, ownerID, eventID)
	if err != nil {
		return err
	}
	if n >= FreeHostMaxLiveEvents {
		return freeHostErr(fmt.Sprintf("free hosts can have %d live experiences at a time. Pause one or get verified", FreeHostMaxLiveEvents))
	}
	return nil
}

func tierInputPrices(in []PriceTierInput) []int64 {
	out := make([]int64, len(in))
	for i, t := range in {
		out[i] = t.PriceCents
	}
	return out
}

func tierModelPrices(in []models.EventPriceTier) []int64 {
	out := make([]int64, 0, len(in))
	for _, t := range in {
		if t.IsActive {
			out = append(out, t.PriceCents)
		}
	}
	return out
}
