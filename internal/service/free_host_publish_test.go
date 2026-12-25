package service

import (
	"context"
	"errors"
	"testing"

	"myslotmate-backend/internal/models"
	"myslotmate-backend/internal/repository"

	"github.com/google/uuid"
)

type publishHosts struct {
	repository.HostRepository
	status models.HostApplicationStatus
}

func (f publishHosts) GetByID(_ context.Context, id uuid.UUID) (*models.Host, error) {
	return &models.Host{ID: id, ApplicationStatus: f.status}, nil
}

type publishTiers struct {
	repository.EventPriceTierRepository
	prices []int64
}

func (f publishTiers) ListByEventID(context.Context, uuid.UUID) ([]models.EventPriceTier, error) {
	out := make([]models.EventPriceTier, len(f.prices))
	for i, p := range f.prices {
		out[i].PriceCents, out[i].IsActive = p, true
	}
	return out, nil
}

type publishEvents struct {
	repository.EventRepository
	evt  models.Event
	live int
}

func (f *publishEvents) GetByID(context.Context, uuid.UUID) (*models.Event, error) {
	e := f.evt
	return &e, nil
}
func (f *publishEvents) CountUpcomingLiveByHost(context.Context, uuid.UUID, uuid.UUID) (int, error) {
	return f.live, nil
}
func (f *publishEvents) UpdateStatus(_ context.Context, _ uuid.UUID, s models.EventStatus) error {
	f.evt.Status = s
	return nil
}
func (f *publishEvents) Update(_ context.Context, e *models.Event) error {
	f.evt = *e
	return nil
}

// A paid draft or paused event must not go live while its host isn't approved.
func TestPublishAndResumeNeedApprovalForPaidEvents(t *testing.T) {
	price := int64(500)
	cases := []struct {
		name   string
		status models.HostApplicationStatus
		price  *int64
		tiers  []int64
		live   int
		want   bool // refused
	}{
		{"approved, paid", models.HostApplicationApproved, &price, nil, 9, false},
		{"rejected, paid", models.HostApplicationRejected, &price, nil, 0, true},
		{"pending, paid tier", models.HostApplicationPending, nil, []int64{0, 300}, 0, true},
		{"draft host, free", models.HostApplicationDraft, nil, nil, 0, false},
		{"draft host, free, at the live limit", models.HostApplicationDraft, nil, nil, 3, true},
	}
	for _, c := range cases {
		for _, action := range []string{"publish", "resume"} {
			hostID := uuid.New()
			start := models.EventStatusDraft
			if action == "resume" {
				start = models.EventStatusPaused
			}
			events := &publishEvents{live: c.live, evt: models.Event{ID: uuid.New(), HostID: hostID, PriceCents: c.price, Status: start}}
			s := &eventService{eventRepo: events, hostRepo: publishHosts{status: c.status}, tierRepo: publishTiers{prices: c.tiers}}
			var err error
			if action == "publish" {
				_, err = s.PublishEvent(context.Background(), events.evt.ID, hostID)
			} else {
				_, err = s.ResumeEvent(context.Background(), events.evt.ID, hostID)
			}
			if got := errors.Is(err, ErrFreeHostLimit); got != c.want {
				t.Errorf("%s %s: refused=%v, want %v (err %v)", action, c.name, got, c.want, err)
			}
			if live := events.evt.Status == models.EventStatusLive; live == c.want {
				t.Errorf("%s %s: live=%v", action, c.name, live)
			}
		}
	}
}
