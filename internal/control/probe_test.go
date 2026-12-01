package control

import (
	"context"
	"errors"
	"strings"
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
	if _, err := e.ctl.TestAccount(ctx, acct.ID(), ""); !errors.As(err, &input) {
		t.Fatalf("test before the models are known: err = %v, want InputError", err)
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
	if err != nil || len(reqs) != 2 {
		t.Fatalf("test requests = %+v, %v; want 2", reqs, err)
	}
	for _, r := range reqs {
		if r.KeyName != accountTestKeyName || r.Status != store.StatusOK || r.API != "" || r.Mode != "" {
			t.Errorf("unexpected test request row: %+v", r)
		}
	}
	if spends, err := e.st.KeySpends(ctx, ""); err != nil || len(spends) != 0 {
		t.Fatalf("key_usage = %+v, %v; want empty", spends, err)
	}

	if err := e.ctl.SetAccountPaused(ctx, acct.ID(), true); err != nil {
		t.Fatal(err)
	}
	if _, err := e.ctl.TestAccount(ctx, acct.ID(), ""); !errors.As(err, &input) {
		t.Fatalf("test of a paused account: err = %v, want InputError", err)
	}
}

func TestTestAccountUnavailableDoesNotRepeatLastError(t *testing.T) {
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
		name   string
		enter  func()
		leave  func()
		want   []string
		forbid []string
	}{
		{
			name:   "auto paused",
			enter:  func() { acct.PauseWithReason("HTTP 403 PERMISSION_DENIED: TOS_VIOLATION") },
			leave:  func() { acct.SetPaused(false) },
			want:   []string{"not available", "paused automatically", "resume"},
			forbid: []string{"PERMISSION_DENIED", "TOS_VIOLATION"},
		},
		{
			name:  "manually paused",
			enter: func() { acct.SetPaused(true) },
			leave: func() { acct.SetPaused(false) },
			want:  []string{"not available", "paused", "resume"},
		},
		{
			name:   "needs sign-in",
			enter:  func() { acct.Disable(errors.New("LAST_AUTH_FAILURE")) },
			leave:  func() { acct.Enable() },
			want:   []string{"not available", "needs sign-in"},
			forbid: []string{"LAST_AUTH_FAILURE"},
		},
		{
			name:   "rechecking sign-in",
			enter:  func() { acct.BeginAuthRecheck(errors.New("LAST_PROXY_502")) },
			leave:  func() { acct.ClearAuthRecheck(0) },
			want:   []string{"not available", "rechecking sign-in"},
			forbid: []string{"LAST_PROXY_502"},
		},
		{
			name:   "no proxy",
			enter:  func() { acct.SetBlocked(errors.New("LAST_NO_ROUTE")) },
			leave:  func() { acct.SetBlocked(nil) },
			want:   []string{"not available", "no proxy"},
			forbid: []string{"LAST_NO_ROUTE"},
		},
		{
			name:   "needs verification",
			enter:  func() { acct.SetVerification(true, "https://accounts.google.com/v") },
			leave:  func() { acct.SetVerification(false, "") },
			want:   []string{"not available", "needs verification"},
			forbid: []string{"Google asks", "accounts.google.com"},
		},
		{
			name:  "cooling down",
			enter: func() { acct.Cool(pool.GroupGemini, time.Now().Add(time.Hour)) },
			leave: func() { acct.SetCooldown(pool.GroupGemini, time.Time{}, time.Now().Add(time.Second)) },
			want:  []string{"not available", "cooling down"},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tc.enter()
			defer tc.leave()
			var input *InputError
			_, err := e.ctl.TestAccount(ctx, acct.ID(), "")
			if !errors.As(err, &input) {
				t.Fatalf("err = %v, want *InputError", err)
			}
			for _, w := range tc.want {
				if !strings.Contains(input.Message, w) {
					t.Errorf("error %q missing %q", input.Message, w)
				}
			}
			for _, f := range tc.forbid {
				if strings.Contains(input.Message, f) {
					t.Errorf("error %q must not repeat %q", input.Message, f)
				}
			}
		})
	}
}
