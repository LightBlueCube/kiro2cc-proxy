package control

import (
	"context"
	"errors"
	"testing"
	"time"

	"agyrelay/internal/agy/agytest"
	"agyrelay/internal/pool"
	"agyrelay/internal/store"
)

func TestTestAccountRepliesAndRecordsUnderTestKey(t *testing.T) {
	e := newWarmupEnv(t)
	ctx := context.Background()

	acct, err := e.ctl.AddAccount(ctx, "main", []string{agytest.EnvRun + "=1"}, "")
	if err != nil {
		t.Fatal(err)
	}

	var input *InputError
	if _, err := e.ctl.TestAccount(ctx, acct.ID(), "no-such-model"); !errors.As(err, &input) {
		t.Fatalf("test before refresh with unknown model: err = %v, want InputError", err)
	}

	// Testing before the first refresh falls back to the relay catalog and
	// populates the account's own catalog from session/new.
	beforeRefresh, err := e.ctl.TestAccount(ctx, acct.ID(), "")
	if err != nil || beforeRefresh.Reply != "reply to: who are you" || beforeRefresh.Slug == "" {
		t.Fatalf("test before refresh = %+v, %v", beforeRefresh, err)
	}
	if len(e.ctl.AccountModels(acct.ID())) == 0 {
		t.Fatal("account models remained empty after TestAccount opened a session")
	}

	if _, err := e.monitor.Refresh(ctx, acct); err != nil {
		t.Fatal(err)
	}

	chosen, err := e.ctl.TestAccount(ctx, acct.ID(), "")
	if err != nil || chosen.Reply != "reply to: who are you" || chosen.Slug == "" {
		t.Fatalf("test with the cheapest model = %+v, %v", chosen, err)
	}

	explicit, err := e.ctl.TestAccount(ctx, acct.ID(), "claude-opus-5-5")
	if err != nil || explicit.Model != "claude-opus-5-5" || explicit.Slug != "claude-opus-5-5-high" {
		t.Fatalf("test with claude-opus-5-5 = %+v, %v", explicit, err)
	}

	if _, err := e.ctl.TestAccount(ctx, acct.ID(), "no-such-model"); !errors.As(err, &input) {
		t.Fatalf("test with an unoffered model: err = %v, want InputError", err)
	}
	if _, err := e.ctl.TestAccount(ctx, "missing", ""); !errors.Is(err, store.ErrNotFound) {
		t.Fatalf("test of an unknown account: err = %v, want ErrNotFound", err)
	}

	reqs, err := e.st.Requests(ctx, store.RequestFilter{KeyHash: store.SystemKeyTest}, 0, 10)
	if err != nil || len(reqs) != 3 {
		t.Fatalf("test requests = %+v, %v; want 3", reqs, err)
	}
	for _, r := range reqs {
		if r.KeyName != accountTestKeyName || r.Status != store.StatusOK || r.API != "" || r.Mode != "" {
			t.Errorf("unexpected test request row: %+v", r)
		}
	}
	if spends, err := e.st.KeySpends(ctx, ""); err != nil || len(spends) != 0 {
		t.Fatalf("key_usage = %+v, %v; want empty", spends, err)
	}
}

func TestTestAccountBypassesPausedAndDisabledStates(t *testing.T) {
	e := newWarmupEnv(t)
	ctx := context.Background()

	acct, err := e.ctl.AddAccount(ctx, "main", []string{agytest.EnvRun + "=1"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := e.monitor.Refresh(ctx, acct); err != nil {
		t.Fatal(err)
	}

	cases := []struct {
		name  string
		enter func()
		check func(t *testing.T)
		leave func()
	}{
		{
			name:  "auto paused",
			enter: func() { acct.PauseWithReason("HTTP 403 PERMISSION_DENIED: TOS_VIOLATION") },
			check: func(t *testing.T) {
				if st := acct.Status(); !st.Paused || st.PauseReason == "" {
					t.Fatalf("TestAccount cleared auto-pause: %+v", st)
				}
			},
			leave: func() { acct.SetPaused(false) },
		},
		{
			name:  "manually paused",
			enter: func() { acct.SetPaused(true) },
			check: func(t *testing.T) {
				if !acct.Status().Paused {
					t.Fatal("TestAccount cleared manual pause")
				}
			},
			leave: func() { acct.SetPaused(false) },
		},
		{
			name:  "needs sign-in",
			enter: func() { acct.Disable(errors.New("LAST_AUTH_FAILURE")) },
			check: func(t *testing.T) {
				if st := acct.Status(); st.Disabled != "" {
					t.Fatalf("TestAccount did not re-enable recovered account: %+v", st)
				}
			},
			leave: func() {},
		},
		{
			name:  "rechecking sign-in",
			enter: func() { e.monitor.RecheckAuth(acct, errors.New("LAST_PROXY_502")) },
			check: func(t *testing.T) {
				if st := acct.Status(); st.AuthRecheck != "" {
					t.Fatalf("TestAccount did not clear recovered authRecheck: %+v", st)
				}
			},
			leave: func() { e.monitor.CancelAuthRecheck(acct.ID()) },
		},
		{
			name:  "no proxy",
			enter: func() { acct.SetBlocked(errors.New("LAST_NO_ROUTE")) },
			check: func(t *testing.T) {},
			leave: func() { acct.SetBlocked(nil) },
		},
		{
			name:  "needs verification",
			enter: func() { acct.SetVerification(true, "https://accounts.google.com/v") },
			check: func(t *testing.T) {},
			leave: func() { acct.SetVerification(false, "") },
		},
		{
			name:  "cooling down",
			enter: func() { acct.Cool(pool.GroupGemini, time.Now().Add(time.Hour)) },
			check: func(t *testing.T) {},
			leave: func() { acct.SetCooldown(pool.GroupGemini, time.Time{}, time.Now().Add(time.Second)) },
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.enter()
			defer tc.leave()
			res, err := e.ctl.TestAccount(ctx, acct.ID(), "")
			if err != nil || res.Reply != "reply to: who are you" {
				t.Fatalf("TestAccount(%s) = %+v, %v", tc.name, res, err)
			}
			tc.check(t)
		})
	}
}

func TestRefreshAndTestRestartIdleVerifyingAccount(t *testing.T) {
	e := newWarmupEnv(t)
	ctx := context.Background()

	acct, err := e.ctl.AddAccount(ctx, "main", []string{agytest.EnvRun + "=1"}, "")
	if err != nil {
		t.Fatal(err)
	}
	if err := e.ctl.RefreshAccount(ctx, acct.ID()); err != nil {
		t.Fatal(err)
	}
	procs := acct.LiveProcs()
	if len(procs) != 1 {
		t.Fatalf("live procs = %d, want 1", len(procs))
	}
	initialPID := procs[0].PID()

	// Healthy RefreshAccount keeps the existing agy process.
	if err := e.ctl.RefreshAccount(ctx, acct.ID()); err != nil {
		t.Fatal(err)
	}
	if after := acct.LiveProcs(); len(after) != 1 || after[0].PID() != initialPID {
		t.Fatalf("healthy refresh restarted agy: before %d, after %v", initialPID, after)
	}

	// RefreshAccount while Verify is set restarts the idle agy process so a
	// cached HTTP 200 loadCodeAssist response is discarded.
	acct.SetVerification(true, "https://accounts.google.com/v")
	if err := e.ctl.RefreshAccount(ctx, acct.ID()); err != nil {
		t.Fatal(err)
	}
	afterRefresh := acct.LiveProcs()
	if len(afterRefresh) != 1 || afterRefresh[0].PID() == initialPID {
		t.Fatalf("verifying refresh did not restart agy: before %d, after %v", initialPID, afterRefresh)
	}
	refreshPID := afterRefresh[0].PID()

	// TestAccount while Verify is set also restarts the idle agy process.
	acct.SetVerification(true, "https://accounts.google.com/v")
	if _, err := e.ctl.TestAccount(ctx, acct.ID(), ""); err != nil {
		t.Fatal(err)
	}
	afterTest := acct.LiveProcs()
	if len(afterTest) != 1 || afterTest[0].PID() == refreshPID {
		t.Fatalf("verifying test did not restart agy: before %d, after %v", refreshPID, afterTest)
	}
}
