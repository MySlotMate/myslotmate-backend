package service

import (
	"errors"
	"testing"

	"myslotmate-backend/internal/models"
)

func TestCheckFreeHostEvent(t *testing.T) {
	p := func(v int64) *int64 { return &v }
	free := &models.Event{IsFree: true, Capacity: 20}
	cases := []struct {
		name          string
		before        *models.Event
		bTiers        []int64
		after         *models.Event
		aTiers        []int64
		wantForbidden bool
	}{
		{"free create ok", nil, nil, free, nil, false},
		{"price on create", nil, nil, &models.Event{PriceCents: p(500), Capacity: 10}, nil, true},
		{"paid tier on create", nil, nil, free, []int64{0, 300}, true},
		{"monthly pass", nil, nil, &models.Event{MonthlyPassPriceCents: p(900), Capacity: 10}, nil, true},
		{"zero price tier is free", nil, nil, free, []int64{0}, false},
		{"51 guests on create", nil, nil, &models.Event{Capacity: 51}, nil, true},
		{"50 guests ok", nil, nil, &models.Event{Capacity: 50}, nil, false},
		{"free to paid on edit", free, nil, &models.Event{PriceCents: p(100), Capacity: 20}, nil, true},
		{"already paid legacy edit ok", &models.Event{PriceCents: p(100), Capacity: 80}, nil, &models.Event{PriceCents: p(100), Capacity: 80}, nil, false},
		{"legacy 80 raised to 90", &models.Event{Capacity: 80}, nil, &models.Event{Capacity: 90}, nil, true},
		{"legacy 80 lowered to 60 ok", &models.Event{Capacity: 80}, nil, &models.Event{Capacity: 60}, nil, false},
	}
	for _, c := range cases {
		err := checkFreeHostEvent(c.before, c.bTiers, c.after, c.aTiers)
		if got := errors.Is(err, ErrFreeHostLimit); got != c.wantForbidden {
			t.Errorf("%s: forbidden=%v, want %v (err %v)", c.name, got, c.wantForbidden, err)
		}
	}
}

func TestSplitName(t *testing.T) {
	for in, want := range map[string][2]string{"": {"", ""}, "Asha": {"Asha", ""}, " Asha  Rani Das ": {"Asha", "Rani Das"}} {
		if f, l := splitName(in); f != want[0] || l != want[1] {
			t.Errorf("splitName(%q) = %q,%q", in, f, l)
		}
	}
}
