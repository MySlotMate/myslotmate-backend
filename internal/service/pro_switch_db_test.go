package service

import (
	"context"
	"testing"

	"myslotmate-backend/internal/lib/messagecentral"
	"myslotmate-backend/internal/models"
	"myslotmate-backend/internal/repository"
)

// Who the admin has opened Pro to, against a real Postgres (skipped unless
// TEST_DATABASE_URL is set).
func TestProSwitch(t *testing.T) {
	f := boostDB(t)
	ctx := context.Background()
	users, hosts := repository.NewUserRepository(f.db), repository.NewHostRepository(f.db)
	s := NewProService(f.db, users, hosts, f.pay)
	upi := NewUPIService(f.db, users, hosts, messagecentral.NewClient("mock", ""), "secret")
	mustExec(t, f.db, `INSERT INTO host_upi (host_id, upi_id, payee_name) VALUES ($1, 'asha@okaxis', 'Asha')`, f.hostID)
	set := func(json string) { setProSwitch(t, f, json) }
	t.Cleanup(func() { set(`{"mode":"all"}`) })

	evt, err := repository.NewEventRepository(f.db).GetByID(ctx, f.eventID)
	if err != nil {
		t.Fatal(err)
	}
	evt.PaymentMode, evt.IsFree, evt.ScheduleType = models.PaymentModeUPI, false, models.ScheduleTypeOneTime

	closed := func(why string) {
		t.Helper()
		if err := s.Require(ctx, f.hostID, ProCodes); err != nil {
			t.Fatalf("%s: a tool that was free is locked: %v", why, err)
		}
		if _, err := s.Checkout(ctx, f.userID, "monthly"); proCode(err) != "pro_not_open" {
			t.Fatalf("%s: checkout: %v", why, err)
		}
		if _, err := s.StartAutopay(ctx, f.userID, "monthly"); proCode(err) != "pro_not_open" {
			t.Fatalf("%s: autopay: %v", why, err)
		}
		if err := upi.checkEvent(ctx, nil, evt, f.hostID); proCode(err) != "upi_not_open" {
			t.Fatalf("%s: direct UPI: %v", why, err)
		}
		if st, err := s.Status(ctx, f.userID); err != nil || st.Available {
			t.Fatalf("%s: status %+v %v", why, st, err)
		}
	}
	mustExec(t, f.db, `DELETE FROM platform_settings WHERE key = 'pro'`)
	closed("no setting")
	other, _, _ := f.newHost(t, false)
	for _, v := range []string{`{}`, `[]`, `{"mode":"off","host_ids":["` + f.hostID.String() + `"]}`, `{"mode":"pilot"}`, `{"mode":"pilot","host_ids":[]}`,
		`{"mode":"pilot","host_ids":["` + other.String() + `"]}`} {
		set(v)
		closed(v)
	}

	for _, v := range []string{`{"mode":"pilot","host_ids":["` + f.hostID.String() + `"]}`, `{"mode":"all"}`} {
		set(v)
		if err := s.Require(ctx, f.hostID, ProCodes); proCode(err) != "pro_required" {
			t.Fatalf("%s: %v", v, err)
		}
		if _, err := s.Checkout(ctx, f.userID, "monthly"); err != nil {
			t.Fatalf("%s: checkout: %v", v, err)
		}
		if err := upi.checkEvent(ctx, nil, evt, f.hostID); err != nil {
			t.Fatalf("%s: free try: %v", v, err)
		}
		if st, err := s.Status(ctx, f.userID); err != nil || !st.Available {
			t.Fatalf("%s: status %+v %v", v, st, err)
		}
	}

	// Paid, then switched off: the plan and direct UPI keep working.
	mustExec(t, f.db, `INSERT INTO host_pro (host_id, plan, active_until) VALUES ($1, 'monthly', now() + interval '20 days')`, f.hostID)
	set(`{"mode":"off"}`)
	if st, err := s.Status(ctx, f.userID); err != nil || st.Available || !st.Active {
		t.Fatalf("paid host: %+v %v", st, err)
	}
	if err := upi.checkEvent(ctx, nil, evt, f.hostID); err != nil {
		t.Fatalf("paid host's direct UPI: %v", err)
	}
	// An event already on direct UPI stays editable without a plan.
	mustExec(t, f.db, `DELETE FROM host_pro WHERE host_id = $1`, f.hostID)
	if err := upi.checkEvent(ctx, evt, evt, f.hostID); err != nil {
		t.Fatalf("existing direct UPI event: %v", err)
	}
}

func setProSwitch(t *testing.T, f *boostFixture, json string) {
	t.Helper()
	mustExec(t, f.db, `INSERT INTO platform_settings (key, value) VALUES ('pro', $1::jsonb)
		ON CONFLICT (key) DO UPDATE SET value = EXCLUDED.value`, json)
}
