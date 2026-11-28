package service

import (
	"context"
	"errors"
	"strings"
	"time"

	"github.com/google/uuid"
	"github.com/lib/pq"

	"myslotmate-backend/internal/lib/slug"
	"myslotmate-backend/internal/models"
	"myslotmate-backend/internal/repository"
)

// EnsureHost returns the user's host row, creating a minimal draft one the
// first time someone hosts. Every signed-in user may host free events; a host
// application (and admin approval) only unlocks paid tickets and payouts. The
// row is a plain draft, so a later application updates it in place
// (saveHostApplication allows editing a draft). Accounts and earnings rows are
// created by the hosts INSERT triggers.
func EnsureHost(ctx context.Context, users repository.UserRepository, hosts repository.HostRepository, userID uuid.UUID) (*models.Host, error) {
	if h, err := hosts.GetByUserID(ctx, userID); err != nil || h != nil {
		return h, err
	}
	user, err := users.GetByID(ctx, userID)
	if err != nil {
		return nil, err
	}
	if user == nil {
		return nil, errors.New("user not found")
	}

	first, last := splitName(user.Name)
	city := ""
	if user.City != nil {
		city = *user.City
	}
	now := time.Now()
	h := &models.Host{
		ID:                uuid.New(),
		UserID:            userID,
		FirstName:         first,
		LastName:          last,
		PhnNumber:         user.PhnNumber,
		City:              city,
		AvatarURL:         user.AvatarURL,
		ApplicationStatus: models.HostApplicationDraft,
		Moods:             pq.StringArray{},
		PreferredDays:     pq.StringArray{},
		CreatedAt:         now,
		UpdatedAt:         now,
	}
	// Blank answers, but host_type must be set: hosts_host_type_check refuses ''.
	h.HostApplicationAnswers = HostApplicationRequest{}.answers()
	h.Slug, err = slug.Disambiguate(slug.Make(user.Name, "host"), func(c string) (bool, error) {
		return hosts.SlugExists(ctx, c)
	})
	if err != nil {
		return nil, err
	}
	if err := hosts.Create(ctx, h); err != nil {
		// Two first-host requests racing (dashboard ensure + event create):
		// hosts.user_id is UNIQUE, so the loser re-reads the winner's row.
		if existing, gerr := hosts.GetByUserID(ctx, userID); gerr == nil && existing != nil {
			return existing, nil
		}
		return nil, err
	}
	return h, nil
}

// splitName turns users.name into first/last: the first word, then the rest.
func splitName(name string) (string, string) {
	parts := strings.Fields(name)
	if len(parts) == 0 {
		return "", ""
	}
	return parts[0], strings.Join(parts[1:], " ")
}

func (s *hostService) EnsureHost(ctx context.Context, userID uuid.UUID) (*models.Host, error) {
	return EnsureHost(ctx, s.userRepo, s.hostRepo, userID)
}
