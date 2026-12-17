package pool

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"agyrelay/internal/agy"
	"agyrelay/internal/agy/agytest"
)

func TestMain(m *testing.M) {
	if os.Getenv(agytest.EnvRun) == "1" {
		agytest.Main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

func TestProxyEnvAndBlocking(t *testing.T) {
	p, err := New(Config{TurnsPerAccount: 1, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	extra := []string{"X=1", "HTTPS_PROXY=http://ignored:1"}
	a, err := p.Add(AccountConfig{Name: "a", Home: filepath.Join(t.TempDir(), "a"), Env: extra, Proxy: "http://a:token@127.0.0.1:7890"})
	if err != nil {
		t.Fatal(err)
	}
	want := append(slices.Clone(extra), "HTTPS_PROXY=http://a:token@127.0.0.1:7890", "HTTP_PROXY=http://a:token@127.0.0.1:7890")
	if got := a.Env(); !slices.Equal(got, want) {
		t.Fatalf("env = %q, want %q", got, want)
	}

	a.SetBlocked(errors.New("no route"))
	if _, err := p.Pick("u", GroupGemini, nil, nil); err == nil || a.Status().Blocked != "no route" {
		t.Fatalf("blocked account picked: %v", err)
	}
	a.SetBlocked(nil)
	got, err := p.Pick("u", GroupGemini, nil, nil)
	if err != nil || got != a {
		t.Fatalf("unblocked pick = %v, %v", got, err)
	}
	a.Release()

	a.SetVerification(true, "https://accounts.google.com/x")
	if _, err := p.Pick("u", GroupGemini, nil, nil); !errors.Is(err, ErrNoAccount) || !a.Status().Verify || a.Status().VerifyURL != "https://accounts.google.com/x" {
		t.Fatalf("account awaiting verification picked: %v, %+v", err, a.Status())
	}
	a.SetVerification(false, "")
	if got, err := p.Pick("u", GroupGemini, nil, nil); err != nil || got != a {
		t.Fatalf("verified pick = %v, %v", got, err)
	}
	a.Release()

	a.Disable(errors.New("sign-in required"))
	if _, err := p.Pick("u", GroupGemini, nil, nil); !errors.Is(err, ErrNoAccount) || a.Status().Disabled == "" {
		t.Fatalf("disabled account picked: %v, %+v", err, a.Status())
	}
	a.Enable()
	if got, err := p.Pick("u", GroupGemini, nil, nil); err != nil || got != a || a.Status().Disabled != "" {
		t.Fatalf("enabled pick = %v, %v, %+v", got, err, a.Status())
	}
	a.Release()

	const locErr = "FAILED_PRECONDITION (code 400): User location is not supported for the API use."
	if !a.PauseWithReason(locErr) {
		t.Fatal("first PauseWithReason should report change")
	}
	if a.PauseWithReason(locErr) {
		t.Fatal("duplicate PauseWithReason should report no change")
	}
	if _, err := p.Pick("u", GroupGemini, nil, nil); !errors.Is(err, ErrNoAccount) || !a.Status().Paused || a.Status().PauseReason != locErr {
		t.Fatalf("auto-paused account picked: %v, %+v", err, a.Status())
	}
	if err := a.Available(GroupGemini); err == nil {
		t.Fatal("auto-paused account should be unavailable")
	}
	a.SetPaused(false)
	if got, err := p.Pick("u", GroupGemini, nil, nil); err != nil || got != a || a.Status().Paused || a.Status().PauseReason != "" {
		t.Fatalf("resumed pick = %v, %v, %+v", got, err, a.Status())
	}
	a.Release()
}

func TestPriorityAndAllowedModels(t *testing.T) {
	p, err := New(Config{TurnsPerAccount: 1, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	low, err := p.Add(AccountConfig{Name: "low", Home: filepath.Join(dir, "low")})
	if err != nil {
		t.Fatal(err)
	}
	high, err := p.Add(AccountConfig{Name: "high", Home: filepath.Join(dir, "high")})
	if err != nil {
		t.Fatal(err)
	}
	high.SetRouting(10, false, []string{"gemini-3.8-flash"})
	low.SetRouting(-1, true, nil)

	if high.Dedicated() || !low.Dedicated() {
		t.Fatalf("dedicated: high=%v low=%v, want false/true", high.Dedicated(), low.Dedicated())
	}
	if !low.InRotation() {
		t.Fatal("dedicated account must remain in rotation")
	}
	low.SetRouting(-1, false, nil)
	if low.Dedicated() {
		t.Fatal("dedicated flag was not cleared")
	}

	if !high.AllowsModel("gemini-3.8-flash") || high.AllowsModel("claude-opus-5-5") {
		t.Fatalf("high allowed = %v", high.AllowedModels())
	}
	if !low.AllowsModel("claude-opus-5-5") {
		t.Fatalf("low allowed = %v", low.AllowedModels())
	}

	// Higher priority wins for every user while a turn slot is free.
	for _, user := range []string{"u1", "u2", "u3", "u4"} {
		got, err := p.Pick(user, GroupGemini, nil, nil)
		if err != nil || got != high {
			t.Fatalf("pick(%s) = %v, %v; want high", user, got, err)
		}
		got.Release()
	}

	// With high's slot full, Pick moves to low.
	first, err := p.Pick("u1", GroupGemini, nil, nil)
	if err != nil || first != high {
		t.Fatalf("first pick = %v, %v", first, err)
	}
	second, err := p.Pick("u1", GroupGemini, nil, nil)
	if err != nil || second != low {
		t.Fatalf("second pick with high busy = %v, %v; want low", second, err)
	}
	second.Release()
	first.Release()
}

func TestQuotaGroup(t *testing.T) {
	for model, want := range map[string]string{
		"gemini-4-argon":    GroupGemini,
		"gemini-4-carbon":   GroupGemini,
		"gemini-3.8-flash":  GroupGemini,
		"gemini-4-hydrogen": GroupGemini,
		"gemini-4-neon":     GroupGemini,
		"claude-sonnet-5-5": GroupClaudeGPT,
		"gpt-oss-120b":      GroupClaudeGPT,
	} {
		if got := QuotaGroup(model); got != want {
			t.Errorf("QuotaGroup(%s) = %s, want %s", model, got, want)
		}
	}
}

func TestCooldownSetAndSync(t *testing.T) {
	p, err := New(Config{TurnsPerAccount: 1, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	a, err := p.Add(AccountConfig{Name: "a", Home: filepath.Join(t.TempDir(), "a")})
	if err != nil {
		t.Fatal(err)
	}

	longUntil := time.Now().Add(5 * 24 * time.Hour)
	shortUntil := time.Now().Add(2 * time.Hour)
	a.Cool(GroupGemini, longUntil)
	a.Cool(GroupClaudeGPT, longUntil)

	// SyncCooldowns clears groups with quota available and shortens groups whose
	// only remaining exhaustion is a shorter window (e.g. weekly reset, 5h at 0).
	asOf := time.Now()
	a.SyncCooldowns(map[string]time.Time{GroupGemini: shortUntil}, asOf)
	st := a.Status()
	if got := st.Cooldowns[GroupGemini]; !got.Equal(shortUntil) {
		t.Fatalf("gemini cooldown = %v, want %v", got, shortUntil)
	}
	if _, ok := st.Cooldowns[GroupClaudeGPT]; ok {
		t.Fatalf("claude-gpt cooldown not cleared: %v", st.Cooldowns)
	}

	// A brand-new cooldown recorded after asOf (while the quota RPC was in
	// flight) is kept when SyncCooldowns omits it, unless the sample extends it.
	inFlightStart := time.Now()
	time.Sleep(2 * time.Millisecond)
	freshUntil := time.Now().Add(3 * time.Hour)
	a.Cool(GroupClaudeGPT, freshUntil)

	a.SyncCooldowns(map[string]time.Time{}, inFlightStart)
	st = a.Status()
	if _, ok := st.Cooldowns[GroupGemini]; ok {
		t.Fatalf("older gemini cooldown not cleared: %v", st.Cooldowns)
	}
	if got := st.Cooldowns[GroupClaudeGPT]; !got.Equal(freshUntil) {
		t.Fatalf("in-flight claude-gpt cooldown lost: got %v, want %v", got, freshUntil)
	}

	// Extending an in-flight cooldown still takes the later reset time.
	laterUntil := freshUntil.Add(time.Hour)
	a.SetCooldown(GroupClaudeGPT, laterUntil, inFlightStart)
	if got := a.Status().Cooldowns[GroupClaudeGPT]; !got.Equal(laterUntil) {
		t.Fatalf("extended cooldown = %v, want %v", got, laterUntil)
	}

	// Re-writing the same deadline keeps the original SetAt so debounce timers
	// do not reset on repeated exhausted refreshes.
	origSetAt := a.Cooldowns()[GroupClaudeGPT].SetAt
	if origSetAt.IsZero() {
		t.Fatal("Cooldowns() returned zero SetAt")
	}
	time.Sleep(2 * time.Millisecond)
	a.SetCooldown(GroupClaudeGPT, laterUntil, time.Now())
	if got := a.Cooldowns()[GroupClaudeGPT].SetAt; !got.Equal(origSetAt) {
		t.Fatalf("unchanged SetCooldown bumped SetAt: got %v, want %v", got, origSetAt)
	}

	// SetCooldown with zero clears the cooldown once asOf is past its setAt.
	a.SetCooldown(GroupClaudeGPT, time.Time{}, time.Now())
	if len(a.Status().Cooldowns) != 0 || len(a.Cooldowns()) != 0 {
		t.Fatalf("cooldowns after clear = %v, want empty", a.Status().Cooldowns)
	}
}

func TestProcCancelsWaitWithoutAbortingSharedStart(t *testing.T) {
	p, err := New(Config{
		Bin:             os.Args[0],
		TurnsPerAccount: 1,
		Log:             slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)

	a, err := p.Add(AccountConfig{
		Name: "a",
		Home: filepath.Join(t.TempDir(), "a"),
		Env:  []string{agytest.EnvRun + "=1", "FAKE_AGY_INIT_DELAY=150ms"},
	})
	if err != nil {
		t.Fatal(err)
	}
	profile := agy.Profile{Name: "agent-test"}

	// An already-cancelled ctx must return immediately without starting agy.
	cancelledCtx, cancelNow := context.WithCancel(context.Background())
	cancelNow()
	if _, err := a.Proc(cancelledCtx, profile); !errors.Is(err, context.Canceled) {
		t.Fatalf("Proc(cancelled) err = %v, want context.Canceled", err)
	}
	if len(a.LiveProcs()) != 0 {
		t.Fatalf("cancelled Proc started a process: %v", a.LiveProcs())
	}

	// Caller 1 starts the shared proc and cancels early; caller 2 waits on the
	// same start and must still receive the live process.
	ctx1, cancel1 := context.WithTimeout(context.Background(), 30*time.Millisecond)
	defer cancel1()

	type res struct {
		proc    *agy.Proc
		err     error
		elapsed time.Duration
	}
	ch1 := make(chan res, 1)
	go func() {
		start := time.Now()
		proc, err := a.Proc(ctx1, profile)
		ch1 <- res{proc, err, time.Since(start)}
	}()

	time.Sleep(10 * time.Millisecond)
	ch2 := make(chan res, 1)
	go func() {
		start := time.Now()
		proc, err := a.Proc(context.Background(), profile)
		ch2 <- res{proc, err, time.Since(start)}
	}()

	r1 := <-ch1
	if !errors.Is(r1.err, context.DeadlineExceeded) {
		t.Fatalf("caller 1 err = %v, want DeadlineExceeded", r1.err)
	}
	if r1.elapsed > 120*time.Millisecond {
		t.Fatalf("caller 1 waited %v for slow init instead of cancelling", r1.elapsed)
	}

	r2 := <-ch2
	if r2.err != nil || r2.proc == nil || !r2.proc.Alive() {
		t.Fatalf("caller 2 = (%v, %v), want live shared proc", r2.proc, r2.err)
	}
	t.Cleanup(func() {
		r2.proc.Kill()
		<-r2.proc.Done()
	})
}

func TestAuthRecheckLifecycle(t *testing.T) {
	p, err := New(Config{TurnsPerAccount: 1, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	a, err := p.Add(AccountConfig{Name: "a", Home: t.TempDir()})
	if err != nil {
		t.Fatal(err)
	}

	// Entering authRecheck takes the account out of rotation without disabling it.
	epoch, started := a.BeginAuthRecheck(errors.New("proxy 502"))
	if !started || epoch == 0 {
		t.Fatalf("BeginAuthRecheck = (%d, %v), want (>0, true)", epoch, started)
	}
	if st := a.Status(); st.Disabled != "" || st.AuthRecheck != "proxy 502" {
		t.Fatalf("status during recheck = %+v", st)
	}
	if a.InRotation() || a.Available(GroupGemini) == nil {
		t.Fatal("rechecking account must be out of rotation and unavailable")
	}
	if _, err := p.Pick("u", GroupGemini, nil, nil); !errors.Is(err, ErrNoAccount) {
		t.Fatalf("Pick during recheck = %v, want ErrNoAccount", err)
	}
	// Duplicate BeginAuthRecheck keeps the same epoch and reports started=false.
	epoch2, started2 := a.BeginAuthRecheck(errors.New("second failure"))
	if started2 || epoch2 != epoch {
		t.Fatalf("second BeginAuthRecheck = (%d, %v), want (%d, false)", epoch2, started2, epoch)
	}
	// Enable() alone must NOT clear authRecheck (prevents SampleRunning false recovery).
	a.Enable()
	if !a.AuthRecheckActive(epoch) || a.InRotation() {
		t.Fatal("Enable() must not clear authRecheck")
	}
	// UpdateAuthRecheck updates the reason only for the active epoch.
	if !a.UpdateAuthRecheck(epoch, errors.New("timeout")) || a.Status().AuthRecheck != "timeout" {
		t.Fatalf("UpdateAuthRecheck failed: %+v", a.Status())
	}
	if a.UpdateAuthRecheck(epoch+99, errors.New("stale")) || a.Status().AuthRecheck != "timeout" {
		t.Fatal("stale epoch updated authRecheck")
	}

	// SignedIn clears authRecheck and fences stale epoch DisableIfAuthRecheck.
	a.SignedIn()
	if !a.InRotation() || a.Status().AuthRecheck != "" || a.AuthRecheckActive(epoch) {
		t.Fatalf("after SignedIn: inRotation=%v status=%+v", a.InRotation(), a.Status())
	}
	if a.DisableIfAuthRecheck(epoch, errors.New("stale exhausted")) {
		t.Fatal("stale epoch disabled signed-in account")
	}
	if a.Status().Disabled != "" {
		t.Fatalf("account disabled by stale epoch: %+v", a.Status())
	}

	// A disabled account must never be downgraded into authRecheck.
	a.Disable(errors.New("invalid_grant"))
	if ep, ok := a.BeginAuthRecheck(errors.New("network")); ok || ep != 0 {
		t.Fatalf("BeginAuthRecheck on disabled = (%d, %v), want (0, false)", ep, ok)
	}
	if st := a.Status(); st.Disabled != "invalid_grant" || st.AuthRecheck != "" {
		t.Fatalf("disabled status altered: %+v", st)
	}

	// Exhausted recheck transitions cleanly to Disabled.
	a.Enable()
	epoch, started = a.BeginAuthRecheck(errors.New("network"))
	if !started {
		t.Fatal("expected recheck to start after Enable")
	}
	if !a.DisableIfAuthRecheck(epoch, errors.New("still failing")) {
		t.Fatal("DisableIfAuthRecheck failed on active epoch")
	}
	if st := a.Status(); st.Disabled != "still failing" || st.AuthRecheck != "" {
		t.Fatalf("status after exhausted recheck = %+v", st)
	}

	// ClearAuthRecheck returns account to rotation when epoch matches (or epoch==0).
	a.Enable()
	epoch, started = a.BeginAuthRecheck(errors.New("network"))
	if !started {
		t.Fatal("expected recheck to start")
	}
	if a.ClearAuthRecheck(epoch + 1) {
		t.Fatal("stale epoch cleared authRecheck")
	}
	if !a.ClearAuthRecheck(epoch) || !a.InRotation() || a.Status().AuthRecheck != "" {
		t.Fatalf("ClearAuthRecheck failed: inRotation=%v status=%+v", a.InRotation(), a.Status())
	}
}

func TestTryAcquireSlotBypassesUnavailableStates(t *testing.T) {
	p, err := New(Config{TurnsPerAccount: 1, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	a, err := p.Add(AccountConfig{Name: "a", Home: filepath.Join(t.TempDir(), "a")})
	if err != nil {
		t.Fatal(err)
	}
	a.PauseWithReason("TOS_VIOLATION")
	a.Disable(errors.New("sign-in"))
	a.SetBlocked(errors.New("no route"))
	a.SetVerification(true, "https://accounts.google.com/v")
	a.Cool(GroupGemini, time.Now().Add(time.Hour))

	if err := a.TryAcquire(GroupGemini); err == nil {
		t.Fatal("TryAcquire succeeded on unavailable account")
	}
	if err := a.TryAcquireSlot(); err != nil {
		t.Fatalf("TryAcquireSlot failed on unavailable account: %v", err)
	}
	if err := a.TryAcquireSlot(); !errors.Is(err, ErrSlotBusy) {
		t.Fatalf("second TryAcquireSlot err = %v, want ErrSlotBusy", err)
	}
	a.Release()

	if err := p.Remove(a.ID()); err != nil {
		t.Fatal(err)
	}
	if err := a.TryAcquireSlot(); err == nil {
		t.Fatal("TryAcquireSlot succeeded on removed account")
	}
}

func TestQuotaResetWeightFormulaAndEdgeCases(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	cfg := ResetRouting{Enabled: true, MaxWeight: 5, StopPercent: 10}

	assertClose := func(name string, got, want float64) {
		t.Helper()
		if math.Abs(got-want) > 1e-6 {
			t.Errorf("%s: weight = %.6f, want %.6f", name, got, want)
		}
	}

	activeHint := QuotaHint{
		SampledAt:       now.Add(-time.Hour),
		WeeklyResetAt:   now.Add(24 * time.Hour),
		WeeklyRemaining: 0.60,
	}

	// Disabled or missing weekly reset time stays at 1.0.
	assertClose("disabled", quotaResetWeight(activeHint, ResetRouting{Enabled: false, MaxWeight: 5, StopPercent: 10}, now), 1.0)
	assertClose("zero_reset", quotaResetWeight(QuotaHint{}, cfg, now), 1.0)

	// An expired reset_at from an unsampled idle account already refilled to a new 7d cycle.
	pastHint := activeHint
	pastHint.WeeklyResetAt = now.Add(-time.Minute)
	assertClose("past_reset", quotaResetWeight(pastHint, cfg, now), 1.0)
	atResetHint := activeHint
	atResetHint.WeeklyResetAt = now
	assertClose("at_reset", quotaResetWeight(atResetHint, cfg, now), 1.0)

	// An untouched 100% weekly pool (rolling 7d reset timer) stays at 1.0 even days later.
	sampled := now.Add(-4 * 24 * time.Hour)
	untouched := QuotaHint{
		SampledAt:       sampled,
		WeeklyResetAt:   sampled.Add(7 * 24 * time.Hour),
		WeeklyRemaining: 1.0,
	}
	assertClose("untouched_full_pool", quotaResetWeight(untouched, cfg, now), 1.0)

	// Full-week curve (StartHours = 168): c = 168 / (5 - 1) = 42, weight = 210 / (hours_left + 42).
	for _, tc := range []struct {
		name      string
		hoursLeft float64
		want      float64
	}{
		{"7d", 168, 1.0},
		{"3d", 72, 210.0 / 114.0},
		{"1d", 24, 210.0 / 66.0},
		{"6h", 6, 210.0 / 48.0},
	} {
		h := activeHint
		h.WeeklyResetAt = now.Add(time.Duration(tc.hoursLeft * float64(time.Hour)))
		assertClose("168h_"+tc.name, quotaResetWeight(h, cfg, now), tc.want)
	}

	// Custom start window (StartHours = 72): flat 1.0 at >= 72h, then c = 72 / (5 - 1) = 18, weight = 90 / (hours_left + 18).
	cfg72 := ResetRouting{Enabled: true, StartHours: 72, MaxWeight: 5, StopPercent: 10}
	for _, tc := range []struct {
		name      string
		hoursLeft float64
		want      float64
	}{
		{"7d_flat", 168, 1.0},
		{"4d_flat", 96, 1.0},
		{"3d_knee", 72, 1.0},
		{"2d", 48, 90.0 / 66.0},
		{"1d", 24, 90.0 / 42.0},
		{"6h", 6, 90.0 / 24.0},
	} {
		h := activeHint
		h.WeeklyResetAt = now.Add(time.Duration(tc.hoursLeft * float64(time.Hour)))
		assertClose("72h_"+tc.name, quotaResetWeight(h, cfg72, now), tc.want)
	}

	// Low-quota threshold: < 10% in either weekly or active 5h bucket drops back to 1.0.
	lowWeekly := activeHint
	lowWeekly.WeeklyRemaining = 0.09
	assertClose("low_weekly", quotaResetWeight(lowWeekly, cfg, now), 1.0)

	atThreshold := activeHint
	atThreshold.WeeklyRemaining = 0.10
	assertClose("at_threshold", quotaResetWeight(atThreshold, cfg, now), 210.0/66.0)

	lowActive5h := activeHint
	lowActive5h.Buckets = []QuotaBucketHint{
		{Remaining: 0.60, ResetAt: activeHint.WeeklyResetAt},
		{Remaining: 0.05, ResetAt: now.Add(2 * time.Hour)},
	}
	assertClose("low_active_5h", quotaResetWeight(lowActive5h, cfg, now), 1.0)

	// A 5h bucket whose reset_at already passed no longer blocks boosting.
	expired5h := activeHint
	expired5h.Buckets = []QuotaBucketHint{
		{Remaining: 0.60, ResetAt: activeHint.WeeklyResetAt},
		{Remaining: 0.05, ResetAt: now.Add(-time.Hour)},
	}
	assertClose("expired_5h", quotaResetWeight(expired5h, cfg, now), 210.0/66.0)

	// StopPercent = 0 disables low-quota protection.
	noStopCfg := ResetRouting{Enabled: true, MaxWeight: 5, StopPercent: 0}
	assertClose("stop_disabled", quotaResetWeight(lowWeekly, noStopCfg, now), 210.0/66.0)
}

func TestPickResetRoutingBiasAndPriorityPrecedence(t *testing.T) {
	now := time.Date(2026, 12, 13, 12, 0, 0, 0, time.UTC)
	dir := t.TempDir()
	p, err := New(Config{
		TurnsPerAccount: 4,
		Log:             slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	if err != nil {
		t.Fatal(err)
	}
	p.now = func() time.Time { return now }

	soon, err := p.Add(AccountConfig{ID: "acct-soon", Name: "soon", Home: filepath.Join(dir, "soon")})
	if err != nil {
		t.Fatal(err)
	}
	fresh, err := p.Add(AccountConfig{ID: "acct-fresh", Name: "fresh", Home: filepath.Join(dir, "fresh")})
	if err != nil {
		t.Fatal(err)
	}

	soon.SetQuotaHints(map[string]QuotaHint{
		GroupGemini: {
			SampledAt:       now.Add(-10 * time.Minute),
			WeeklyResetAt:   now.Add(24 * time.Hour), // weight = 210/66 = 3.1818
			WeeklyRemaining: 0.55,
		},
	})
	fresh.SetQuotaHints(map[string]QuotaHint{
		GroupGemini: {
			SampledAt:       now.Add(-10 * time.Minute),
			WeeklyResetAt:   now.Add(7 * 24 * time.Hour),
			WeeklyRemaining: 1.0, // untouched 100% -> weight = 1.0
		},
	})

	countPicks := func(group string) (soonCount int, picks []*Account) {
		const trials = 1200
		picks = make([]*Account, trials)
		for i := range trials {
			sess := fmt.Sprintf("keyhash\x00conv-%d", i)
			got, err := p.Pick(sess, group, nil, nil)
			if err != nil {
				t.Fatalf("Pick(%d): %v", i, err)
			}
			got.Release()
			picks[i] = got
			if got == soon {
				soonCount++
			}
		}
		return soonCount, picks
	}

	// Disabled by default: ~50/50 split.
	offSoon, offPicks := countPicks(GroupGemini)
	if offSoon < 520 || offSoon > 680 {
		t.Fatalf("disabled soon picks = %d/1200, want ~600", offSoon)
	}

	// Enabled (start 72h, max 5x, stop 10%): soon at 24h has weight 90/42 = 2.1429 -> share 2.1429/3.1429 = 68.18% (~818/1200).
	p.SetResetRouting(ResetRouting{Enabled: true, StartHours: 72, MaxWeight: 5, StopPercent: 10})
	onSoon, _ := countPicks(GroupGemini)
	if onSoon < 745 || onSoon > 890 {
		t.Fatalf("enabled (72h window) soon picks = %d/1200, want ~818 (68%%)", onSoon)
	}

	// When StartHours is shorter than soon's remaining 24h, both accounts stay at 1x and match disabled picks verbatim.
	p.SetResetRouting(ResetRouting{Enabled: true, StartHours: 12, MaxWeight: 5, StopPercent: 10})
	outsideWindowSoon, outsideWindowPicks := countPicks(GroupGemini)
	if outsideWindowSoon != offSoon || !slices.Equal(outsideWindowPicks, offPicks) {
		t.Fatalf("outside-start-window picks diverged from unweighted rendezvous: %d vs %d", outsideWindowSoon, offSoon)
	}
	p.SetResetRouting(ResetRouting{Enabled: true, StartHours: 72, MaxWeight: 5, StopPercent: 10})

	// Another quota group without expiring hints remains unweighted and matches disabled picks verbatim.
	claudeSoon, claudePicks := countPicks(GroupClaudeGPT)
	if claudeSoon != offSoon || !slices.Equal(claudePicks, offPicks) {
		t.Fatalf("unhinted group picks diverged from unweighted rendezvous: %d vs %d", claudeSoon, offSoon)
	}

	// Explicit account priority strictly overrides reset-proximity bias.
	fresh.SetRouting(1, false, nil)
	for i := range 20 {
		got, err := p.Pick(fmt.Sprintf("u\x00%d", i), GroupGemini, nil, nil)
		if err != nil || got != fresh {
			t.Fatalf("priority pick(%d) = %v, %v; want fresh", i, got, err)
		}
		got.Release()
	}
	fresh.SetRouting(0, false, nil)

	// Pass 2 (all slots filled with idle sessions) preserves oldest-idle eviction order.
	p.SetTurnsPerAccount(1)
	idle := map[string]IdleSessions{
		soon.ID():  {Count: 1, Oldest: now.Add(-time.Minute)},
		fresh.ID(): {Count: 1, Oldest: now.Add(-4 * time.Minute)},
	}
	got, err := p.Pick("u\x00idle", GroupGemini, nil, idle)
	if err != nil || got != fresh {
		t.Fatalf("full-idle pick = %v, %v; want fresh (oldest idle)", got, err)
	}
	got.Release()
}
