package usage

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"os"
	"path/filepath"
	"testing"
	"time"

	"agyrelay/internal/agy"
	"agyrelay/internal/agy/agytest"
	"agyrelay/internal/gateway"
	"agyrelay/internal/pool"
	"agyrelay/internal/store"
)

func TestMain(m *testing.M) {
	if os.Getenv(agytest.EnvRun) == "1" {
		agytest.Main()
		os.Exit(0)
	}
	os.Exit(m.Run())
}

// monitorEnv is a Monitor over one fake agy account "a"; quotaReads counts
// the quota reads its agy served.
type monitorEnv struct {
	st         *store.Store
	p          *pool.Pool
	monitor    *Monitor
	quotaReads func() int
}

func newMonitorEnv(t *testing.T) monitorEnv {
	t.Helper()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "acp.jsonl")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	st, err := store.Open(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	p, err := pool.New(pool.Config{Bin: os.Args[0], TurnsPerAccount: 1, Log: log, Accounts: []pool.AccountConfig{{
		Name: "a", Home: filepath.Join(dir, "home"), Env: []string{agytest.EnvRun + "=1", "FAKE_AGY_LOG=" + logPath},
	}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	monitor := NewMonitor(MonitorConfig{Store: st, Pool: p, Profile: gateway.IdleProfile(), OnSample: NewAttributor(st, log).Attribute, Log: log})
	quotaReads := func() int {
		t.Helper()
		f, err := os.Open(logPath)
		if os.IsNotExist(err) {
			return 0
		}
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		n := 0
		for scanner := bufio.NewScanner(f); scanner.Scan(); {
			var line struct{ Method string }
			if err := json.Unmarshal(scanner.Bytes(), &line); err != nil {
				t.Fatal(err)
			}
			if line.Method == "ls/RetrieveUserQuotaSummary" {
				n++
			}
		}
		return n
	}
	return monitorEnv{st: st, p: p, monitor: monitor, quotaReads: quotaReads}
}

// SettleSoon samples once after a burst of requests, never starting agy.
func TestSettleSoon(t *testing.T) {
	e := newMonitorEnv(t)
	monitor, p, quotaReads := e.monitor, e.p, e.quotaReads
	defer func(d time.Duration) { settleDelay = d }(settleDelay)
	settleDelay = 50 * time.Millisecond

	// Without a running agy there is nothing to sample.
	monitor.SettleSoon("a")
	time.Sleep(200 * time.Millisecond)
	if n, procs := quotaReads(), len(p.Account("a").LiveProcs()); n != 0 || procs != 0 {
		t.Fatalf("without agy: %d quota reads, %d processes", n, procs)
	}

	if _, err := monitor.Refresh(context.Background(), p.Account("a")); err != nil {
		t.Fatal(err)
	}
	for range 3 {
		monitor.SettleSoon("a")
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(200 * time.Millisecond)
	if n := quotaReads(); n != 2 { // Refresh's and one settle
		t.Fatalf("quota reads = %d, want 2", n)
	}

	// A removed account's settle is dropped.
	monitor.SettleSoon("a")
	monitor.Forget("a")
	time.Sleep(200 * time.Millisecond)
	if n := quotaReads(); n != 2 {
		t.Fatalf("after Forget: quota reads = %d, want 2", n)
	}
}

// A refresh that agy answers with "Authentication required" takes the
// account out of rotation, as a request's does, until it signs in again.
func TestRefreshDisablesAccountThatNeedsSignIn(t *testing.T) {
	e := newMonitorEnv(t)
	ctx := context.Background()
	account := e.p.Account("a")
	tokenDir := filepath.Join(account.GeminiDir(), "antigravity-cli")
	if err := os.MkdirAll(tokenDir, 0o700); err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(tokenDir, "antigravity-oauth-token")
	if err := os.WriteFile(tokenFile, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}

	_, err := e.monitor.Refresh(ctx, account)
	if !agy.IsAuthError(err) {
		t.Fatalf("Refresh error = %v, want a sign-in error", err)
	}
	if got := account.Status().Disabled; got == "" {
		t.Fatal("account stays in rotation after its refresh needed a sign-in")
	}
	if err := account.Available("gemini"); err == nil {
		t.Fatal("a disabled account is available")
	}

	signedIn := `{"token": {"refresh_token": "` + agytest.RefreshToken + `"}, "auth_method": "consumer"}`
	if err := os.WriteFile(tokenFile, []byte(signedIn), 0o600); err != nil {
		t.Fatal(err)
	}
	account.SignedIn()
	if _, err := e.monitor.Refresh(ctx, account); err != nil {
		t.Fatalf("Refresh after signing in: %v", err)
	}
	if got := account.Status().Disabled; got != "" {
		t.Fatalf("account still disabled after signing in: %q", got)
	}
}

// When a previously refused sign-in works again (e.g. after a transient
// network error), Refresh probes session/new even if a language server
// already runs, re-enabling the account without killing live processes.
// SampleRunning also re-enables a disabled account on a successful sample.
func TestRefreshAndSampleEnableRecoveredAccount(t *testing.T) {
	e := newMonitorEnv(t)
	ctx := context.Background()
	account := e.p.Account("a")
	tokenDir := filepath.Join(account.GeminiDir(), "antigravity-cli")
	if err := os.MkdirAll(tokenDir, 0o700); err != nil {
		t.Fatal(err)
	}
	tokenFile := filepath.Join(tokenDir, "antigravity-oauth-token")
	valid := `{"token": {"refresh_token": "` + agytest.RefreshToken + `"}, "auth_method": "consumer"}`
	if err := os.WriteFile(tokenFile, []byte(valid), 0o600); err != nil {
		t.Fatal(err)
	}

	// Open a live session so a language server already runs on IdleProfile.
	proc, err := account.Proc(ctx, e.monitor.cfg.Profile)
	if err != nil {
		t.Fatal(err)
	}
	sessID, _, err := proc.NewSession(ctx, agy.SessionSpec{Cwd: account.Workspace()})
	if err != nil {
		t.Fatal(err)
	}

	// While the token is still rejected, Refresh must probe session/new and
	// keep the account disabled despite the already-running language server.
	if err := os.WriteFile(tokenFile, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	account.Disable(agy.ErrAuthRequired)
	if _, err := e.monitor.Refresh(ctx, account); !agy.IsAuthError(err) {
		t.Fatalf("Refresh with invalid token = %v, want auth error", err)
	}
	if account.Status().Disabled == "" {
		t.Fatal("account re-enabled while session/new still fails")
	}

	// Once the sign-in works again, Refresh re-enables without calling SignedIn
	// and without killing the running process or its live session.
	if err := os.WriteFile(tokenFile, []byte(valid), 0o600); err != nil {
		t.Fatal(err)
	}
	q, err := e.monitor.Refresh(ctx, account)
	if err != nil {
		t.Fatalf("Refresh after recovery: %v", err)
	}
	if q.Err != "" || len(q.Groups) == 0 {
		t.Fatalf("quota after Refresh = %+v", q)
	}
	if got := account.Status().Disabled; got != "" {
		t.Fatalf("account still disabled after Refresh succeeded: %q", got)
	}
	if account.Available("gemini") != nil {
		t.Fatalf("account still unavailable: %v", account.Available("gemini"))
	}
	if !proc.Alive() || !proc.HasSession(sessID) {
		t.Fatal("Refresh killed existing live process or session")
	}

	// SampleRunning also re-enables a disabled account when sampling succeeds.
	account.Disable(agy.ErrAuthRequired)
	e.monitor.SampleRunning(ctx, account)
	if got := account.Status().Disabled; got != "" {
		t.Fatalf("account still disabled after SampleRunning succeeded: %q", got)
	}

	// Non-auth refresh failures (e.g. cancellation) leave a disabled account
	// disabled when it does not await verification.
	account.Disable(agy.ErrAuthRequired)
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := e.monitor.Refresh(cancelled, account); err == nil {
		t.Fatal("Refresh with cancelled context succeeded")
	}
	if account.Status().Disabled == "" {
		t.Fatal("account re-enabled after failed Refresh")
	}

	// If Refresh fails before session/new completes (e.g. cancelled), a
	// disabled account stays disabled even when Verify is set. If auth
	// succeeded and sampling failed due to VALIDATION_REQUIRED, the stale
	// sign-in disable clears so verification is shown instead.
	account.SetVerification(true, "https://accounts.google.com/v")
	if err := os.WriteFile(tokenFile, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.monitor.Refresh(ctx, account); !agy.IsAuthError(err) {
		t.Fatalf("Refresh auth failure = %v", err)
	}
	if account.Status().Disabled == "" {
		t.Fatal("auth failure must stay disabled even if Verify was set earlier")
	}
	if _, err := e.monitor.Refresh(cancelled, account); err == nil {
		t.Fatal("Refresh with cancelled context succeeded")
	}
	if account.Status().Disabled == "" {
		t.Fatal("cancelled Refresh cleared disabled when Verify was set")
	}
	e.monitor.finishRefresh(account, true, errors.New("verify your account to continue"))
	if account.Status().Disabled != "" {
		t.Fatalf("disabled = %q, want empty once auth succeeded and Verify is set", account.Status().Disabled)
	}
	account.SetVerification(false, "")
	if err := os.WriteFile(tokenFile, []byte(valid), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.monitor.Refresh(ctx, account); err != nil {
		t.Fatalf("Refresh with valid token: %v", err)
	}
	if account.Status().Disabled != "" {
		t.Fatalf("disabled = %q, want empty", account.Status().Disabled)
	}
}

// A sample passes on when the account's longest running turn began (zero
// when none runs), not counting turns that only wait for tool results.
func TestSampleReportsOldestRun(t *testing.T) {
	e := newMonitorEnv(t)
	ctx := context.Background()
	account := e.p.Account("a")
	var runs []time.Time
	monitor := NewMonitor(MonitorConfig{
		Store: e.st, Pool: e.p, Profile: gateway.IdleProfile(),
		OnSample: func(_ context.Context, _ string, _ time.Time, since time.Time) { runs = append(runs, since) },
		Log:      slog.New(slog.NewTextHandler(io.Discard, nil)),
	})
	sample := func() {
		t.Helper()
		if _, err := monitor.Refresh(ctx, account); err != nil {
			t.Fatal(err)
		}
	}

	early := time.Now().Add(-10 * time.Minute)
	late := early.Add(5 * time.Minute)
	turn, other := new(int), new(int)

	sample() // no turn
	if err := account.TryAcquire("gemini"); err != nil {
		t.Fatal(err)
	}
	account.BeginRun(turn, early)
	sample() // running
	account.EndRun(turn)
	sample() // parked
	account.BeginRun(turn, late)
	account.BeginRun(other, early)
	sample() // two run: the older counts
	account.EndRun(other)
	account.EndRun(turn)
	account.Release()
	sample() // ended

	want := []time.Time{{}, early, {}, early, {}}
	if len(runs) != len(want) {
		t.Fatalf("runs = %v, want %v", runs, want)
	}
	for i := range want {
		if !runs[i].Equal(want[i]) {
			t.Fatalf("runs = %v, want %v", runs, want)
		}
	}
}

// KeepForQuota keeps an idle account's last session through SettleTime,
// then, sampling, while requests wait for their quota, up to maxQuotaHold.
func TestKeepForQuota(t *testing.T) {
	e := newMonitorEnv(t)
	ctx := context.Background()
	account := e.p.Account("a")
	if _, err := e.monitor.Refresh(ctx, account); err != nil {
		t.Fatal(err)
	}
	if err := e.st.AddRequest(ctx, store.Request{At: time.Now(), Account: "a", Status: store.StatusOK, QuotaGroup: "gemini", Input: 100}); err != nil {
		t.Fatal(err)
	}
	reads := e.quotaReads()

	if !e.monitor.KeepForQuota(ctx, account, time.Now()) || e.quotaReads() != reads {
		t.Fatal("within SettleTime: not kept, or sampled")
	}
	settled := time.Now().Add(-SettleTime - time.Minute)
	if !e.monitor.KeepForQuota(ctx, account, settled) || e.quotaReads() != reads+1 {
		t.Fatalf("with a request waiting: not kept, or %d quota reads, want %d", e.quotaReads(), reads+1)
	}
	if e.monitor.KeepForQuota(ctx, account, time.Now().Add(-maxQuotaHold-time.Minute)) {
		t.Fatal("kept past maxQuotaHold")
	}
	if err := e.st.SkipQuota(ctx, "a", "gemini", time.Now().Add(time.Minute), store.SkipReset); err != nil {
		t.Fatal(err)
	}
	if e.monitor.KeepForQuota(ctx, account, settled) {
		t.Fatal("kept with nothing waiting")
	}
}

func TestExpirePendingQuota(t *testing.T) {
	e := newMonitorEnv(t)
	ctx := context.Background()
	now := time.Now().Truncate(time.Millisecond)
	if err := e.st.AddRequest(ctx, store.Request{
		At: now.Add(-pendingMaxAge - time.Minute), Account: "a", Status: store.StatusOK, QuotaGroup: "gemini", Input: 100,
	}); err != nil {
		t.Fatal(err)
	}
	if err := e.st.AddRequest(ctx, store.Request{
		At: now.Add(-5 * time.Minute), Account: "a", Status: store.StatusOK, QuotaGroup: "gemini", Input: 100,
	}); err != nil {
		t.Fatal(err)
	}

	// Run expires stale pending requests right on startup without starting agy.
	runCtx, cancel := context.WithCancel(ctx)
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.monitor.Run(runCtx)
	}()
	deadline := time.Now().Add(2 * time.Second)
	for {
		rows, err := e.st.Requests(ctx, store.RequestFilter{}, 0, 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(rows) == 2 && rows[1].QuotaSkip == store.SkipFailed {
			if rows[0].QuotaSkip != "" {
				t.Fatalf("recent request expired too: %+v", rows[0])
			}
			break
		}
		if time.Now().After(deadline) {
			t.Fatalf("stale request not expired: %+v", rows)
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
}

func TestRefreshProbesCatalogWhenLanguageServerAlreadyRuns(t *testing.T) {
	e := newMonitorEnv(t)
	ctx := context.Background()
	account := e.p.Account("a")
	if _, err := e.monitor.Refresh(ctx, account); err != nil {
		t.Fatal(err)
	}
	if len(account.Models()) == 0 {
		t.Fatal("initial Refresh did not record models")
	}

	// Simulate a language server already running while Models() is still nil
	// (e.g. a persisted session reopened via session/resume before any
	// session/new): Refresh must still probe and populate Models().
	account.SetModels(nil)
	if _, err := e.monitor.Refresh(ctx, account); err != nil {
		t.Fatal(err)
	}
	if len(account.Models()) == 0 {
		t.Fatal("Refresh with running LS left Models() nil")
	}
}

func TestRefreshClearsCooldownAfterQuotaReset(t *testing.T) {
	e := newMonitorEnv(t)
	ctx := context.Background()
	account := e.p.Account("a")

	fiveDays := time.Now().Add(5 * 24 * time.Hour)
	account.Cool(pool.GroupGemini, fiveDays)
	if _, ok := account.Status().Cooldowns[pool.GroupGemini]; !ok {
		t.Fatal("precondition: gemini should be cooling down")
	}

	// A failed Refresh must not clear an existing cooldown.
	cancelled, cancel := context.WithCancel(ctx)
	cancel()
	if _, err := e.monitor.Refresh(cancelled, account); err == nil {
		t.Fatal("Refresh with cancelled context succeeded")
	}
	if _, ok := account.Status().Cooldowns[pool.GroupGemini]; !ok {
		t.Fatal("failed Refresh cleared gemini cooldown")
	}

	// Immediate Refresh right after a 429 with no baseline sample is debounced
	// so lagging quota reads do not prematurely clear the cooldown.
	if _, err := e.monitor.Refresh(ctx, account); err != nil {
		t.Fatal(err)
	}
	if _, ok := account.Status().Cooldowns[pool.GroupGemini]; !ok {
		t.Fatal("immediate Refresh without baseline jump cleared cooldown within debounce window")
	}

	// Once a baseline sample shows the bucket was exhausted (0%) and Refresh
	// sees a jump >= minQuotaResetJump (fake agy returns 100%), it clears at once.
	e.monitor.mu.Lock()
	e.monitor.latest[account.ID()] = quotaSample(time.Now().Add(-time.Minute),
		agy.QuotaBucket{ID: "gemini-weekly", Remaining: 0, ResetAt: fiveDays},
	)
	e.monitor.mu.Unlock()
	if _, err := e.monitor.Refresh(ctx, account); err != nil {
		t.Fatal(err)
	}
	if cooling := account.Status().Cooldowns; len(cooling) != 0 {
		t.Fatalf("cooldowns after Refresh with quota jump = %v, want empty", cooling)
	}
	if err := account.Available(pool.GroupGemini); err != nil {
		t.Fatalf("account still unavailable after quota reset refresh: %v", err)
	}

	// TryRefresh (new token import) aligns cooldowns immediately without
	// waiting for the previous sign-in's debounce window.
	account.Cool(pool.GroupGemini, fiveDays)
	if _, err := e.monitor.TryRefresh(ctx, account); err != nil {
		t.Fatal(err)
	}
	if cooling := account.Status().Cooldowns; len(cooling) != 0 {
		t.Fatalf("cooldowns after TryRefresh = %v, want empty", cooling)
	}

	// Even with no delta (prev already 100%), Refresh trusts remaining > 0
	// once quotaResetDebounce has elapsed since the 429.
	origDebounce := quotaResetDebounce
	quotaResetDebounce = time.Millisecond
	t.Cleanup(func() { quotaResetDebounce = origDebounce })

	account.Cool(pool.GroupGemini, fiveDays)
	time.Sleep(5 * time.Millisecond)
	if _, err := e.monitor.Refresh(ctx, account); err != nil {
		t.Fatal(err)
	}
	if cooling := account.Status().Cooldowns; len(cooling) != 0 {
		t.Fatalf("cooldowns after debounced Refresh = %v, want empty", cooling)
	}
}

func quotaSample(at time.Time, buckets ...agy.QuotaBucket) AccountQuota {
	return AccountQuota{
		At:     at,
		Groups: []agy.QuotaGroup{{Name: "Quota", Buckets: buckets}},
	}
}

func TestApplySampleCooldownsRefresh(t *testing.T) {
	newAccount := func(t *testing.T) *pool.Account {
		t.Helper()
		p, err := pool.New(pool.Config{TurnsPerAccount: 1, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
		if err != nil {
			t.Fatal(err)
		}
		a, err := p.Add(pool.AccountConfig{Name: "a", Home: filepath.Join(t.TempDir(), "a")})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}

	now := time.Now()
	fiveDays := now.Add(5 * 24 * time.Hour)
	sevenDays := now.Add(7 * 24 * time.Hour)
	twoHours := now.Add(2 * time.Hour)
	fiveHours := now.Add(5 * time.Hour)

	t.Run("debounces lagged 429 read within SettleTime", func(t *testing.T) {
		a := newAccount(t)
		a.Cool(pool.GroupGemini, fiveDays)
		setAt := a.Cooldowns()[pool.GroupGemini].SetAt
		prev := quotaSample(now.Add(-2*time.Minute),
			agy.QuotaBucket{ID: "gemini-weekly", Remaining: 0.02, ResetAt: fiveDays},
		)
		cur := quotaSample(now,
			agy.QuotaBucket{ID: "gemini-weekly", Remaining: 0.02, ResetAt: fiveDays},
		)
		applySampleCooldowns(a, prev, cur, setAt.Add(time.Minute), cooldownRefresh)
		if got := a.Status().Cooldowns[pool.GroupGemini]; !got.Equal(fiveDays) {
			t.Fatalf("lagged Refresh cleared cooldown early: got %v, want %v", got, fiveDays)
		}
		if gotSetAt := a.Cooldowns()[pool.GroupGemini].SetAt; !gotSetAt.Equal(setAt) {
			t.Fatalf("debounced Refresh altered SetAt: got %v, want %v", gotSetAt, setAt)
		}
	})

	t.Run("debounces small stale replica jump within SettleTime", func(t *testing.T) {
		a := newAccount(t)
		a.Cool(pool.GroupGemini, fiveDays)
		setAt := a.Cooldowns()[pool.GroupGemini].SetAt
		prev := quotaSample(now.Add(-2*time.Minute),
			agy.QuotaBucket{ID: "gemini-weekly", Remaining: 0, ResetAt: fiveDays},
		)
		cur := quotaSample(now,
			agy.QuotaBucket{ID: "gemini-weekly", Remaining: 0.005, ResetAt: fiveDays},
		)
		applySampleCooldowns(a, prev, cur, setAt.Add(time.Minute), cooldownRefresh)
		if got := a.Status().Cooldowns[pool.GroupGemini]; !got.Equal(fiveDays) {
			t.Fatalf("small jump cleared cooldown early: got %v, want %v", got, fiveDays)
		}
	})

	t.Run("debounces short 429 when quota is unchanged", func(t *testing.T) {
		a := newAccount(t)
		shortWait := now.Add(30 * time.Second)
		a.Cool(pool.GroupGemini, shortWait)
		setAt := a.Cooldowns()[pool.GroupGemini].SetAt
		prev := quotaSample(now.Add(-time.Minute),
			agy.QuotaBucket{ID: "gemini-weekly", Remaining: 0.80, ResetAt: fiveDays},
		)
		cur := quotaSample(now,
			agy.QuotaBucket{ID: "gemini-weekly", Remaining: 0.80, ResetAt: fiveDays},
		)
		applySampleCooldowns(a, prev, cur, setAt.Add(5*time.Second), cooldownRefresh)
		if got := a.Status().Cooldowns[pool.GroupGemini]; !got.Equal(shortWait) {
			t.Fatalf("Refresh cleared short 429: got %v, want %v", got, shortWait)
		}
	})

	t.Run("does not let 5h jump clear 5d weekly cooldown within SettleTime", func(t *testing.T) {
		a := newAccount(t)
		a.Cool(pool.GroupGemini, fiveDays)
		setAt := a.Cooldowns()[pool.GroupGemini].SetAt
		prev := quotaSample(now.Add(-2*time.Minute),
			agy.QuotaBucket{ID: "gemini-weekly", Remaining: 0.02, ResetAt: fiveDays},
			agy.QuotaBucket{ID: "gemini-5h", Remaining: 0.10, ResetAt: now.Add(-time.Minute)},
		)
		cur := quotaSample(now,
			agy.QuotaBucket{ID: "gemini-weekly", Remaining: 0.02, ResetAt: fiveDays},
			agy.QuotaBucket{ID: "gemini-5h", Remaining: 1.0, ResetAt: fiveHours},
		)
		applySampleCooldowns(a, prev, cur, setAt.Add(time.Minute), cooldownRefresh)
		if got := a.Status().Cooldowns[pool.GroupGemini]; !got.Equal(fiveDays) {
			t.Fatalf("5h jump cleared 5d weekly cooldown: got %v, want %v", got, fiveDays)
		}
	})

	t.Run("clears immediately on jump >= 10% even with same reset_at", func(t *testing.T) {
		a := newAccount(t)
		a.Cool(pool.GroupGemini, fiveDays)
		a.Cool(pool.GroupClaudeGPT, fiveDays) // orphaned group absent from sample
		setAt := a.Cooldowns()[pool.GroupGemini].SetAt
		prev := quotaSample(now.Add(-2*time.Minute),
			agy.QuotaBucket{ID: "gemini-weekly", Remaining: 0.02, ResetAt: fiveDays},
		)
		cur := quotaSample(now,
			agy.QuotaBucket{ID: "gemini-weekly", Remaining: 1.0, ResetAt: fiveDays},
			agy.QuotaBucket{ID: "gemini-5h", Remaining: 1.0, ResetAt: fiveHours},
		)
		applySampleCooldowns(a, prev, cur, setAt.Add(time.Minute), cooldownRefresh)
		if cooling := a.Status().Cooldowns; len(cooling) != 0 {
			t.Fatalf("cooldowns after >=10%% reset jump = %v, want empty", cooling)
		}
	})

	t.Run("clears immediately on small unambiguous refill past cooldown", func(t *testing.T) {
		a := newAccount(t)
		a.Cool(pool.GroupGemini, fiveDays)
		setAt := a.Cooldowns()[pool.GroupGemini].SetAt
		prev := quotaSample(now.Add(-2*time.Minute),
			agy.QuotaBucket{ID: "gemini-weekly", Remaining: 0, ResetAt: fiveDays},
		)
		cur := quotaSample(now,
			agy.QuotaBucket{ID: "gemini-weekly", Remaining: 0.05, ResetAt: sevenDays},
		)
		applySampleCooldowns(a, prev, cur, setAt.Add(time.Minute), cooldownRefresh)
		if cooling := a.Status().Cooldowns; len(cooling) != 0 {
			t.Fatalf("cooldowns after unambiguous refill = %v, want empty", cooling)
		}
	})

	t.Run("shortens to 5h immediately when weekly jumps while 5h is exhausted", func(t *testing.T) {
		a := newAccount(t)
		a.Cool(pool.GroupGemini, fiveDays)
		setAt := a.Cooldowns()[pool.GroupGemini].SetAt
		prev := quotaSample(now.Add(-2*time.Minute),
			agy.QuotaBucket{ID: "gemini-weekly", Remaining: 0, ResetAt: fiveDays},
			agy.QuotaBucket{ID: "gemini-5h", Remaining: 0, ResetAt: twoHours},
		)
		cur := quotaSample(now,
			agy.QuotaBucket{ID: "gemini-weekly", Remaining: 1.0, ResetAt: sevenDays},
			agy.QuotaBucket{ID: "gemini-5h", Remaining: 0, ResetAt: twoHours},
		)
		applySampleCooldowns(a, prev, cur, setAt.Add(time.Minute), cooldownRefresh)
		if got := a.Status().Cooldowns[pool.GroupGemini]; !got.Equal(twoHours) {
			t.Fatalf("cooldown = %v, want %v", got, twoHours)
		}
	})

	t.Run("trusts remaining > 0 after quotaResetDebounce even without jump", func(t *testing.T) {
		a := newAccount(t)
		a.Cool(pool.GroupGemini, fiveDays)
		setAt := a.Cooldowns()[pool.GroupGemini].SetAt
		cur := quotaSample(now,
			agy.QuotaBucket{ID: "gemini-weekly", Remaining: 0.05, ResetAt: fiveDays},
		)
		applySampleCooldowns(a, AccountQuota{}, cur, setAt.Add(quotaResetDebounce), cooldownRefresh)
		if cooling := a.Status().Cooldowns; len(cooling) != 0 {
			t.Fatalf("cooldowns after debounce elapsed = %v, want empty", cooling)
		}
	})

	t.Run("keeps cooldown after quotaResetDebounce when bucket is still exhausted", func(t *testing.T) {
		a := newAccount(t)
		a.Cool(pool.GroupGemini, fiveDays)
		setAt := a.Cooldowns()[pool.GroupGemini].SetAt
		cur := quotaSample(now,
			agy.QuotaBucket{ID: "gemini-weekly", Remaining: 0, ResetAt: fiveDays},
		)
		applySampleCooldowns(a, AccountQuota{}, cur, setAt.Add(quotaResetDebounce), cooldownRefresh)
		if got := a.Status().Cooldowns[pool.GroupGemini]; !got.Equal(fiveDays) {
			t.Fatalf("cooldown while still exhausted = %v, want %v", got, fiveDays)
		}
	})
}

func TestApplySampleCooldownsBackgroundSample(t *testing.T) {
	newAccount := func(t *testing.T) *pool.Account {
		t.Helper()
		p, err := pool.New(pool.Config{TurnsPerAccount: 1, Log: slog.New(slog.NewTextHandler(io.Discard, nil))})
		if err != nil {
			t.Fatal(err)
		}
		a, err := p.Add(pool.AccountConfig{Name: "a", Home: filepath.Join(t.TempDir(), "a")})
		if err != nil {
			t.Fatal(err)
		}
		return a
	}

	now := time.Now()
	fiveDays := now.Add(5 * 24 * time.Hour)
	sevenDays := now.Add(7 * 24 * time.Hour)
	twoHours := now.Add(2 * time.Hour)
	fiveHours := now.Add(5 * time.Hour)

	t.Run("clears on unambiguous weekly refill", func(t *testing.T) {
		a := newAccount(t)
		a.Cool(pool.GroupGemini, fiveDays)
		prev := quotaSample(now.Add(-5*time.Minute),
			agy.QuotaBucket{ID: "gemini-weekly", Remaining: 0, ResetAt: fiveDays},
		)
		cur := quotaSample(now,
			agy.QuotaBucket{ID: "gemini-weekly", Remaining: 1.0, ResetAt: sevenDays},
			agy.QuotaBucket{ID: "gemini-5h", Remaining: 1.0, ResetAt: fiveHours},
		)
		applySampleCooldowns(a, prev, cur, time.Now(), cooldownBackground)
		if cooling := a.Status().Cooldowns; len(cooling) != 0 {
			t.Fatalf("cooldowns after refill = %v, want empty", cooling)
		}
	})

	t.Run("shortens to 5h when weekly refills while 5h is exhausted", func(t *testing.T) {
		a := newAccount(t)
		a.Cool(pool.GroupGemini, fiveDays)
		prev := quotaSample(now.Add(-5*time.Minute),
			agy.QuotaBucket{ID: "gemini-weekly", Remaining: 0, ResetAt: fiveDays},
			agy.QuotaBucket{ID: "gemini-5h", Remaining: 0, ResetAt: twoHours},
		)
		cur := quotaSample(now,
			agy.QuotaBucket{ID: "gemini-weekly", Remaining: 1.0, ResetAt: sevenDays},
			agy.QuotaBucket{ID: "gemini-5h", Remaining: 0, ResetAt: twoHours},
		)
		applySampleCooldowns(a, prev, cur, time.Now(), cooldownBackground)
		if got := a.Status().Cooldowns[pool.GroupGemini]; !got.Equal(twoHours) {
			t.Fatalf("cooldown = %v, want %v", got, twoHours)
		}
	})

	t.Run("preserves cooldown on lagged 429 read", func(t *testing.T) {
		a := newAccount(t)
		a.Cool(pool.GroupGemini, fiveDays)
		prev := quotaSample(now.Add(-5*time.Minute),
			agy.QuotaBucket{ID: "gemini-weekly", Remaining: 0.02, ResetAt: fiveDays},
		)
		cur := quotaSample(now,
			agy.QuotaBucket{ID: "gemini-weekly", Remaining: 0.02, ResetAt: fiveDays},
		)
		applySampleCooldowns(a, prev, cur, time.Now(), cooldownBackground)
		if got := a.Status().Cooldowns[pool.GroupGemini]; !got.Equal(fiveDays) {
			t.Fatalf("lagged read cleared cooldown: got %v, want %v", got, fiveDays)
		}
	})

	t.Run("preserves cooldown on two-replica stale bump with same reset_at", func(t *testing.T) {
		a := newAccount(t)
		a.Cool(pool.GroupGemini, fiveDays)
		prev := quotaSample(now.Add(-5*time.Minute),
			agy.QuotaBucket{ID: "gemini-weekly", Remaining: 0, ResetAt: fiveDays},
		)
		cur := quotaSample(now,
			agy.QuotaBucket{ID: "gemini-weekly", Remaining: 0.005, ResetAt: fiveDays},
		)
		applySampleCooldowns(a, prev, cur, time.Now(), cooldownBackground)
		if got := a.Status().Cooldowns[pool.GroupGemini]; !got.Equal(fiveDays) {
			t.Fatalf("stale replica bump cleared cooldown: got %v, want %v", got, fiveDays)
		}
	})

	t.Run("preserves 5d weekly cooldown when only 5h bucket refills", func(t *testing.T) {
		a := newAccount(t)
		a.Cool(pool.GroupGemini, fiveDays)
		prev := quotaSample(now.Add(-5*time.Minute),
			agy.QuotaBucket{ID: "gemini-weekly", Remaining: 0.02, ResetAt: fiveDays},
			agy.QuotaBucket{ID: "gemini-5h", Remaining: 0.2, ResetAt: now.Add(-time.Minute)},
		)
		cur := quotaSample(now,
			agy.QuotaBucket{ID: "gemini-weekly", Remaining: 0.02, ResetAt: fiveDays},
			agy.QuotaBucket{ID: "gemini-5h", Remaining: 1.0, ResetAt: fiveHours},
		)
		applySampleCooldowns(a, prev, cur, time.Now(), cooldownBackground)
		if got := a.Status().Cooldowns[pool.GroupGemini]; !got.Equal(fiveDays) {
			t.Fatalf("5h refill cleared 5d weekly cooldown: got %v, want %v", got, fiveDays)
		}
	})

	t.Run("preserves short 429 cooldown when full bucket reset_at rolls forward", func(t *testing.T) {
		a := newAccount(t)
		shortWait := now.Add(30 * time.Second)
		a.Cool(pool.GroupGemini, shortWait)
		prev := quotaSample(now.Add(-10*time.Minute),
			agy.QuotaBucket{ID: "gemini-weekly", Remaining: 1.0, ResetAt: sevenDays},
		)
		cur := quotaSample(now,
			agy.QuotaBucket{ID: "gemini-weekly", Remaining: 1.0, ResetAt: sevenDays.Add(10 * time.Minute)},
		)
		applySampleCooldowns(a, prev, cur, time.Now(), cooldownBackground)
		if got := a.Status().Cooldowns[pool.GroupGemini]; !got.Equal(shortWait) {
			t.Fatalf("rolling full bucket cleared short 429: got %v, want %v", got, shortWait)
		}
	})
}

func TestSetOnQuotaNotifiesAfterRefresh(t *testing.T) {
	e := newMonitorEnv(t)
	var gotID string
	var gotGroups int
	e.monitor.SetOnQuota(func(accountID string, q AccountQuota) {
		gotID = accountID
		gotGroups = len(q.Groups)
	})
	if _, err := e.monitor.Refresh(context.Background(), e.p.Account("a")); err != nil {
		t.Fatal(err)
	}
	if gotID != "a" || gotGroups == 0 {
		t.Fatalf("OnQuota got (%q, %d groups), want (\"a\", >0)", gotID, gotGroups)
	}
}

func newMonitorEnvWithEnv(t *testing.T, extraEnv ...string) (monitorEnv, func(method string) int) {
	t.Helper()
	dir := t.TempDir()
	logPath := filepath.Join(dir, "acp.jsonl")
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	st, err := store.Open(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })
	env := append([]string{agytest.EnvRun + "=1", "FAKE_AGY_LOG=" + logPath}, extraEnv...)
	p, err := pool.New(pool.Config{Bin: os.Args[0], TurnsPerAccount: 1, Log: log, Accounts: []pool.AccountConfig{{
		Name: "a", Home: filepath.Join(dir, "home"), Env: env,
	}}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	monitor := NewMonitor(MonitorConfig{Store: st, Pool: p, Profile: gateway.IdleProfile(), OnSample: NewAttributor(st, log).Attribute, Log: log})
	t.Cleanup(func() { monitor.Forget("a") })
	countMethod := func(method string) int {
		t.Helper()
		f, err := os.Open(logPath)
		if os.IsNotExist(err) {
			return 0
		}
		if err != nil {
			t.Fatal(err)
		}
		defer f.Close()
		n := 0
		for scanner := bufio.NewScanner(f); scanner.Scan(); {
			var line struct{ Method string }
			if err := json.Unmarshal(scanner.Bytes(), &line); err != nil {
				t.Fatal(err)
			}
			if line.Method == method {
				n++
			}
		}
		return n
	}
	return monitorEnv{st: st, p: p, monitor: monitor, quotaReads: func() int { return countMethod("ls/RetrieveUserQuotaSummary") }}, countMethod
}

func withShortAuthBackoff(t *testing.T, steps []time.Duration) {
	t.Helper()
	orig := authRetryBackoff
	authRetryBackoff = steps
	t.Cleanup(func() { authRetryBackoff = orig })
}

func waitFor(t *testing.T, timeout time.Duration, desc string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(5 * time.Millisecond)
	}
	t.Fatalf("timed out waiting for %s", desc)
}

func TestAuthRecheckRecoversAfterTransientFailures(t *testing.T) {
	withShortAuthBackoff(t, []time.Duration{5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond})
	e, countMethod := newMonitorEnvWithEnv(t, "FAKE_AGY_AUTH_MODE=network,proxy_502,ok")
	account := e.p.Account("a")

	_, err := e.monitor.Refresh(context.Background(), account)
	if !agy.IsUncertainAuthError(err) {
		t.Fatalf("Refresh err = %v, want ErrAuthUncertain", err)
	}
	// Immediately after uncertain error: not disabled, out of rotation.
	if st := account.Status(); st.Disabled != "" || st.AuthRecheck == "" || account.InRotation() {
		t.Fatalf("initial status = %+v, inRotation = %v", st, account.InRotation())
	}

	// Background retries run: attempt 1 hits proxy_502, attempt 2 succeeds.
	waitFor(t, 5*time.Second, "account to recover into rotation", func() bool {
		return account.InRotation() && account.Status().AuthRecheck == "" && account.Status().Disabled == ""
	})
	if got := countMethod("session/new"); got != 3 {
		t.Fatalf("session/new calls = %d, want 3 (1 initial + 2 retries)", got)
	}
	if q, ok := e.monitor.Latest(account.ID()); !ok || len(q.Groups) == 0 || q.Err != "" {
		t.Fatalf("quota after recovery = %+v (ok=%v)", q, ok)
	}
}

func TestAuthRecheckDisablesOnExhaustedRetries(t *testing.T) {
	withShortAuthBackoff(t, []time.Duration{5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond})
	e, countMethod := newMonitorEnvWithEnv(t, "FAKE_AGY_AUTH_MODE=proxy_502")
	account := e.p.Account("a")

	_, err := e.monitor.Refresh(context.Background(), account)
	if !agy.IsUncertainAuthError(err) {
		t.Fatalf("Refresh err = %v, want ErrAuthUncertain", err)
	}

	waitFor(t, 5*time.Second, "account to disable after 5 retries", func() bool {
		st := account.Status()
		return st.Disabled != "" && st.AuthRecheck == ""
	})
	if got := countMethod("session/new"); got != 6 {
		t.Fatalf("session/new calls = %d, want 6 (1 initial + 5 retries)", got)
	}
}

func TestAuthRecheckStopsImmediatelyOnDefiniteFailure(t *testing.T) {
	withShortAuthBackoff(t, []time.Duration{5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond, 5 * time.Millisecond})
	e, countMethod := newMonitorEnvWithEnv(t, "FAKE_AGY_AUTH_MODE=network,invalid_grant")
	account := e.p.Account("a")

	_, err := e.monitor.Refresh(context.Background(), account)
	if !agy.IsUncertainAuthError(err) {
		t.Fatalf("Refresh err = %v, want ErrAuthUncertain", err)
	}

	waitFor(t, 5*time.Second, "account to disable on definite invalid_grant", func() bool {
		st := account.Status()
		return st.Disabled != "" && st.AuthRecheck == ""
	})
	if got := countMethod("session/new"); got != 2 {
		t.Fatalf("session/new calls = %d, want 2 (1 initial + 1 definite retry)", got)
	}
}

func TestAuthRecheckIgnoresSampleRunningAndNeverDowngradesDisabled(t *testing.T) {
	withShortAuthBackoff(t, []time.Duration{time.Hour, time.Hour, time.Hour, time.Hour, time.Hour})
	authFile := filepath.Join(t.TempDir(), "auth-mode")
	if err := os.WriteFile(authFile, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	e, _ := newMonitorEnvWithEnv(t, "FAKE_AGY_AUTH_FILE="+authFile)
	ctx := context.Background()
	account := e.p.Account("a")

	// Start a live language server first so SampleRunning can reach it.
	proc, err := account.Proc(ctx, e.monitor.cfg.Profile)
	if err != nil {
		t.Fatal(err)
	}
	if _, _, err := proc.NewSession(ctx, agy.SessionSpec{Cwd: account.Workspace()}); err != nil {
		t.Fatal(err)
	}

	// Put account into authRecheck (e.g. triggered by gateway hitting network error).
	if err := os.WriteFile(authFile, []byte("network"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.monitor.RecheckAuth(account, agy.ErrAuthUncertain)
	if account.InRotation() || account.Status().AuthRecheck == "" {
		t.Fatalf("expected authRecheck active: %+v", account.Status())
	}

	// SampleRunning against the already-running LS must NOT clear authRecheck.
	e.monitor.SampleRunning(ctx, account)
	if account.InRotation() || account.Status().AuthRecheck == "" {
		t.Fatalf("SampleRunning cleared authRecheck: %+v", account.Status())
	}

	// Manual Refresh while still failing forces ProbeLanguageServer and stays in authRecheck.
	if _, err := e.monitor.Refresh(ctx, account); !agy.IsUncertainAuthError(err) {
		t.Fatalf("Refresh during network failure = %v, want ErrAuthUncertain", err)
	}
	if st := account.Status(); st.AuthRecheck == "" || st.Disabled != "" {
		t.Fatalf("status after failed Refresh = %+v", st)
	}

	// Manual Refresh once auth recovers clears authRecheck and cancels pending timer.
	if err := os.WriteFile(authFile, []byte("ok"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.monitor.Refresh(ctx, account); err != nil {
		t.Fatalf("Refresh after recovery: %v", err)
	}
	if st := account.Status(); !account.InRotation() || st.AuthRecheck != "" || st.Disabled != "" {
		t.Fatalf("status after recovery = %+v", st)
	}

	// A disabled account hitting an uncertain error on Refresh must stay disabled.
	account.Disable(agy.ErrAuthRequired)
	if err := os.WriteFile(authFile, []byte("network"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := e.monitor.Refresh(ctx, account); !agy.IsUncertainAuthError(err) {
		t.Fatalf("Refresh on disabled with network err = %v", err)
	}
	if st := account.Status(); st.Disabled == "" || st.AuthRecheck != "" {
		t.Fatalf("disabled account downgraded to authRecheck: %+v", st)
	}
}

func TestAuthRecheckCancelledByRunExit(t *testing.T) {
	withShortAuthBackoff(t, []time.Duration{time.Hour})
	e, _ := newMonitorEnvWithEnv(t, "FAKE_AGY_AUTH_MODE=network")
	account := e.p.Account("a")

	runCtx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		e.monitor.Run(runCtx)
		close(done)
	}()

	e.monitor.RecheckAuth(account, agy.ErrAuthUncertain)
	e.monitor.mu.Lock()
	activeBefore := len(e.monitor.rechecks)
	e.monitor.mu.Unlock()
	if activeBefore != 1 {
		t.Fatalf("active rechecks before cancel = %d, want 1", activeBefore)
	}

	cancel()
	<-done

	e.monitor.mu.Lock()
	activeAfter := len(e.monitor.rechecks)
	e.monitor.mu.Unlock()
	if activeAfter != 0 {
		t.Fatalf("active rechecks after Run exit = %d, want 0", activeAfter)
	}
}

func TestAcquireRefreshSerializesSameAccountAndCapsConcurrency(t *testing.T) {
	m := NewMonitor(MonitorConfig{})
	bg := context.Background()

	// Same account: second caller waits until the first releases, without
	// consuming a second global semaphore slot.
	relA1, err := m.acquireRefresh(bg, "a")
	if err != nil {
		t.Fatalf("acquire a #1: %v", err)
	}
	if len(m.refreshSem) != 1 {
		t.Fatalf("sem len = %d, want 1", len(m.refreshSem))
	}

	cancelCtx, cancel := context.WithCancel(bg)
	waitErr := make(chan error, 1)
	go func() {
		rel, err := m.acquireRefresh(cancelCtx, "a")
		if rel != nil {
			rel()
		}
		waitErr <- err
	}()
	// Wait briefly to confirm the second caller does not take a second slot.
	time.Sleep(20 * time.Millisecond)
	if len(m.refreshSem) != 1 {
		t.Fatalf("waiting duplicate account took extra sem slot: len = %d", len(m.refreshSem))
	}
	cancel()
	if err := <-waitErr; !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled duplicate wait = %v, want context.Canceled", err)
	}

	// Fill remaining global slots with distinct accounts.
	releases := []func(){relA1}
	for i := 1; i < maxConcurrentRefreshes; i++ {
		id := string(rune('a' + i))
		rel, err := m.acquireRefresh(bg, id)
		if err != nil {
			t.Fatalf("acquire %s: %v", id, err)
		}
		releases = append(releases, rel)
	}

	// One more distinct account must block on refreshSem and honor ctx timeout
	// without leaving a stale refreshing entry behind.
	shortCtx, shortCancel := context.WithTimeout(bg, 30*time.Millisecond)
	defer shortCancel()
	if rel, err := m.acquireRefresh(shortCtx, "overflow"); !errors.Is(err, context.DeadlineExceeded) {
		if rel != nil {
			rel()
		}
		t.Fatalf("overflow acquire = %v, want context.DeadlineExceeded", err)
	}
	m.mu.Lock()
	_, leaked := m.refreshing["overflow"]
	m.mu.Unlock()
	if leaked {
		t.Fatal("overflow account stayed marked refreshing after timeout")
	}

	// Releasing one slot allows the overflow account to proceed immediately.
	releases[0]()
	relOverflow, err := m.acquireRefresh(bg, "overflow")
	if err != nil {
		t.Fatalf("acquire overflow after release: %v", err)
	}
	relOverflow()
	for _, rel := range releases[1:] {
		rel()
	}
}

// TestRefreshAllowsDistinctAccountsConcurrently verifies that a slow account
// opening a session does not block another account's Refresh.
func TestRefreshAllowsDistinctAccountsConcurrently(t *testing.T) {
	dir := t.TempDir()
	log := slog.New(slog.NewTextHandler(io.Discard, nil))
	st, err := store.Open(filepath.Join(dir, "db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { st.Close() })

	p, err := pool.New(pool.Config{Bin: os.Args[0], TurnsPerAccount: 1, Log: log, Accounts: []pool.AccountConfig{
		{Name: "slow", Home: filepath.Join(dir, "slow"), Env: []string{agytest.EnvRun + "=1", "FAKE_AGY_OPEN_DELAY=600ms"}},
		{Name: "fast", Home: filepath.Join(dir, "fast"), Env: []string{agytest.EnvRun + "=1"}},
	}})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)

	m := NewMonitor(MonitorConfig{Store: st, Pool: p, Profile: gateway.IdleProfile(), OnSample: NewAttributor(st, log).Attribute, Log: log})
	slow, fast := p.Account("slow"), p.Account("fast")

	slowDone := make(chan error, 1)
	go func() {
		_, err := m.Refresh(context.Background(), slow)
		slowDone <- err
	}()

	// Wait until slow has claimed its refresh slot.
	deadline := time.Now().Add(2 * time.Second)
	for {
		m.mu.Lock()
		_, slowStarted := m.refreshing[slow.ID()]
		m.mu.Unlock()
		if slowStarted {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("slow refresh did not start in time")
		}
		time.Sleep(5 * time.Millisecond)
	}

	// fast must complete well before slow's 600ms session/new delay finishes.
	fastCtx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
	defer cancel()
	if _, err := m.Refresh(fastCtx, fast); err != nil {
		t.Fatalf("fast refresh blocked by slow account: %v", err)
	}
	if err := <-slowDone; err != nil {
		t.Fatalf("slow refresh failed: %v", err)
	}
}

func TestSampleRunningSkipsExitedLanguageServer(t *testing.T) {
	ctx := context.Background()
	e := newMonitorEnv(t)
	account := e.p.Account("a")
	if _, err := e.monitor.Refresh(ctx, account); err != nil {
		t.Fatalf("initial refresh: %v", err)
	}

	// Case 1: worker/process exits while SampleRunning waits on sampleMu.
	procs := account.LiveProcs()
	if len(procs) != 1 {
		t.Fatalf("live procs = %d, want 1", len(procs))
	}
	proc1 := procs[0]
	e.monitor.sampleMu.Lock()
	done := make(chan struct{})
	go func() {
		defer close(done)
		e.monitor.SampleRunning(ctx, account)
	}()
	time.Sleep(30 * time.Millisecond)
	account.Restart()
	<-proc1.Done()
	e.monitor.sampleMu.Unlock()
	<-done

	if q, ok := e.monitor.Latest(account.ID()); !ok || q.Err != "" {
		t.Fatalf("sample error recorded after process exit during sampleMu wait: ok=%v err=%q", ok, q.Err)
	}

	// Case 2: candidate LS port refuses connection mid-call (ECONNREFUSED).
	if _, err := e.monitor.Refresh(ctx, account); err != nil {
		t.Fatalf("second refresh: %v", err)
	}
	proc2 := account.LiveProcs()[0]
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	_, deadPort, _ := net.SplitHostPort(ln.Addr().String())
	_ = ln.Close()
	deadWorkerLog := filepath.Join(account.GeminiDir(), "antigravity-cli", "log", fmt.Sprintf("acp-worker-99991231_235959-%d.log", proc2.PID()))
	if err := os.WriteFile(deadWorkerLog, []byte("Language server listening on random port at "+deadPort+" for HTTP\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if has, err := proc2.HasLanguageServer(); err != nil || !has {
		t.Fatalf("HasLanguageServer() = (%v, %v), want (true, nil)", has, err)
	}
	e.monitor.SampleRunning(ctx, account)
	if q, ok := e.monitor.Latest(account.ID()); !ok || q.Err != "" {
		t.Fatalf("sample error recorded on ECONNREFUSED: ok=%v err=%q", ok, q.Err)
	}
}

func TestRefreshFallsBackToProbeWhenBorrowedLSExits(t *testing.T) {
	ctx := context.Background()
	e, countMethod := newMonitorEnvWithEnv(t)
	account := e.p.Account("a")
	if _, err := e.monitor.Refresh(ctx, account); err != nil {
		t.Fatalf("initial refresh: %v", err)
	}
	if account.Models() == nil {
		t.Fatal("initial refresh did not populate models")
	}
	proc1 := account.LiveProcs()[0]
	sessionsBefore := countMethod("session/new")

	// Hold sampleMu so Refresh #2 borrows proc1's existing LS (probe == "")
	// via EnsureLanguageServer, then kill proc1 before sampleLocked runs.
	e.monitor.sampleMu.Lock()
	type refreshRes struct {
		q   AccountQuota
		err error
	}
	done := make(chan refreshRes, 1)
	go func() {
		q, err := e.monitor.Refresh(ctx, account)
		done <- refreshRes{q, err}
	}()

	deadline := time.Now().Add(2 * time.Second)
	for {
		e.monitor.mu.Lock()
		_, started := e.monitor.refreshing[account.ID()]
		e.monitor.mu.Unlock()
		if started {
			break
		}
		if time.Now().After(deadline) {
			e.monitor.sampleMu.Unlock()
			t.Fatal("refresh did not start in time")
		}
		time.Sleep(5 * time.Millisecond)
	}
	time.Sleep(40 * time.Millisecond)
	if got := countMethod("session/new"); got != sessionsBefore {
		e.monitor.sampleMu.Unlock()
		t.Fatalf("refresh opened a probe before borrowing failed: session/new = %d, want %d", got, sessionsBefore)
	}

	account.Restart()
	<-proc1.Done()
	e.monitor.sampleMu.Unlock()

	res := <-done
	if res.err != nil {
		t.Fatalf("refresh after borrowed worker exit failed: %v", res.err)
	}
	if res.q.Err != "" {
		t.Fatalf("refresh recorded transient sample error: %q", res.q.Err)
	}
	if got := countMethod("session/new"); got != sessionsBefore+1 {
		t.Fatalf("fallback probe session/new count = %d, want %d", got, sessionsBefore+1)
	}
	if live := account.LiveProcs(); len(live) != 1 || live[0].PID() == proc1.PID() {
		t.Fatalf("expected fresh process after fallback probe; old=%d live=%v", proc1.PID(), live)
	}
}

func TestRefreshPopulatesAccountQuotaHints(t *testing.T) {
	ctx := context.Background()
	e, _ := newMonitorEnvWithEnv(t)
	account := e.p.Account("a")

	if len(account.QuotaHints()) != 0 {
		t.Fatalf("initial QuotaHints = %+v, want empty", account.QuotaHints())
	}
	if _, err := e.monitor.Refresh(ctx, account); err != nil {
		t.Fatalf("Refresh: %v", err)
	}
	hints := account.QuotaHints()
	gemini, ok := hints[pool.GroupGemini]
	if !ok || gemini.WeeklyResetAt.IsZero() || gemini.SampledAt.IsZero() || len(gemini.Buckets) == 0 {
		t.Fatalf("gemini QuotaHint after Refresh = %+v, ok=%v", gemini, ok)
	}
	claude, ok := hints[pool.GroupClaudeGPT]
	if !ok || claude.WeeklyResetAt.IsZero() || len(claude.Buckets) == 0 {
		t.Fatalf("claude-gpt QuotaHint after Refresh = %+v, ok=%v", claude, ok)
	}
}
