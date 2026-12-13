package service

import (
	"testing"
	"time"
)

func TestPromoterCommissionCents(t *testing.T) {
	cases := []struct {
		name          string
		kind          string
		value         int
		basis, payout int64
		qty           int
		want          int64
	}{
		{"10% of ticket", PromoterPercent, 10, 50000, 45000, 2, 5000},
		{"percent floors", PromoterPercent, 7, 999, 900, 1, 69},
		{"flat times tickets", PromoterFlat, 5000, 30000, 27000, 3, 15000},
		{"capped at host payout", PromoterFlat, 500000, 10000, 9000, 1, 9000},
		{"free booking earns nothing", PromoterPercent, 10, 0, 0, 1, 0},
		{"no payout earns nothing", PromoterFlat, 100, 1000, 0, 1, 0},
		{"unknown kind", "bogus", 10, 1000, 900, 1, 0},
	}
	for _, c := range cases {
		if got := PromoterCommissionCents(c.kind, c.value, c.basis, c.qty, c.payout); got != c.want {
			t.Errorf("%s: got %d, want %d", c.name, got, c.want)
		}
	}
}

func TestNormalizePromoterCode(t *testing.T) {
	ok := map[string]string{"riya": "RIYA", " Riya2026 ": "RIYA2026", "abc": "ABC", "ABCDEFGHIJKLMNOP": "ABCDEFGHIJKLMNOP"}
	for in, want := range ok {
		if got, valid := NormalizePromoterCode(in); !valid || got != want {
			t.Errorf("%q: got %q %v, want %q", in, got, valid, want)
		}
	}
	for _, bad := range []string{"", "ab", "ABCDEFGHIJKLMNOPQ", "RI-YA", "RIYA!", "explore", "Admin", "रिया"} {
		if _, valid := NormalizePromoterCode(bad); valid {
			t.Errorf("%q should be refused", bad)
		}
	}
}

func TestValidCommission(t *testing.T) {
	for _, c := range []struct {
		kind  string
		value int
		ok    bool
	}{
		{PromoterPercent, 1, true}, {PromoterPercent, 50, true}, {PromoterPercent, 0, false}, {PromoterPercent, 51, false},
		{PromoterFlat, 100, true}, {PromoterFlat, 500000, true}, {PromoterFlat, 99, false}, {PromoterFlat, 500001, false},
		{"x", 10, false},
	} {
		if err := validCommission(c.kind, c.value); (err == nil) != c.ok {
			t.Errorf("%s %d: err=%v", c.kind, c.value, err)
		}
	}
}

func TestDiscountOrNil(t *testing.T) {
	zero, fifty, big := 0, 50, 51
	if v, err := discountOrNil(&zero); v != nil || err != nil {
		t.Errorf("0%% should store NULL (coupon check is 1-99), got %v %v", v, err)
	}
	if v, err := discountOrNil(&fifty); v != 50 || err != nil {
		t.Errorf("50%%: got %v %v", v, err)
	}
	if _, err := discountOrNil(&big); err == nil {
		t.Error("51% should be refused")
	}
}

func TestFirstClickOncePerHour(t *testing.T) {
	s := NewPromoterService(nil, nil, true)
	now := time.Now()
	if !s.firstClick("1.2.3.4|RIYA", now) {
		t.Fatal("first click should count")
	}
	if s.firstClick("1.2.3.4|RIYA", now.Add(59*time.Minute)) {
		t.Error("second click within the hour should not count")
	}
	if !s.firstClick("5.6.7.8|RIYA", now) {
		t.Error("another IP should count")
	}
	if !s.firstClick("1.2.3.4|RIYA", now.Add(61*time.Minute)) {
		t.Error("a click after an hour should count")
	}
}
