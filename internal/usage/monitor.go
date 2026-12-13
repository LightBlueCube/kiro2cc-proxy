// Package usage watches account quota and records requests: tokens,
// list-price cost, and the quota share each request used.
package usage

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"time"

	"agyrelay/internal/agy"
	"agyrelay/internal/pool"
	"agyrelay/internal/store"
)

// sampleEvery is how often accounts with a running agy are sampled.
// Sampling never starts agy; Refresh does.
const sampleEvery = 5 * time.Minute

const (
	sampleTimeout      = 30 * time.Second
	authRecheckTimeout = time.Minute
	// maxConcurrentRefreshes caps how many distinct accounts Refresh may
	// run at once, isolating healthy accounts from slow nodes while
	// bounding process fan-out during bulk refresh.
	maxConcurrentRefreshes = 3
)

// authRetryBackoff is the wait before each background sign-in recheck probe
// after an uncertain -32000 failure. A variable for tests.
var authRetryBackoff = []time.Duration{
	10 * time.Second,
	30 * time.Second,
	5 * time.Minute,
	10 * time.Minute,
	10 * time.Minute,
}

// AccountQuota is an account's latest sample.
type AccountQuota struct {
	At     time.Time
	User   agy.UserStatus
	Groups []agy.QuotaGroup
	// Err is the last sampling failure, cleared by a success.
	Err   string
	ErrAt time.Time
}

type MonitorConfig struct {
	Store *store.Store
	Pool  *pool.Pool
	// Profile is the agent profile Refresh starts agy with.
	Profile agy.Profile
	// OnSample runs after each stored sample (quota attribution);
	// oldestRun is when the account's longest running turn began, zero
	// when none ran as sampling began. A parked turn is not running: its
	// model calls are recorded already.
	OnSample func(ctx context.Context, account string, at time.Time, oldestRun time.Time)
	Log      *slog.Logger
}

type authRecheckJob struct {
	epoch  uint64
	cancel context.CancelFunc
}

type Monitor struct {
	cfg MonitorConfig

	// refreshSem bounds concurrent refreshes across distinct accounts.
	refreshSem chan struct{}
	// sampleMu orders samples and their attribution: concurrent ones
	// would settle the same drop twice.
	sampleMu sync.Mutex

	mu     sync.Mutex
	latest map[string]AccountQuota
	// refreshing maps each account with an in-flight refresh to a channel
	// closed when that refresh finishes.
	refreshing map[string]chan struct{}
	// settles holds by account the timer of SettleSoon.
	settles map[string]*time.Timer
	// rechecks holds by account the active background auth recheck loop.
	rechecks map[string]authRecheckJob
	stopped  bool
	onQuota  func(accountID string, q AccountQuota)
}

func NewMonitor(cfg MonitorConfig) *Monitor {
	return &Monitor{
		cfg:        cfg,
		refreshSem: make(chan struct{}, maxConcurrentRefreshes),
		latest:     map[string]AccountQuota{},
		refreshing: map[string]chan struct{}{},
		settles:    map[string]*time.Timer{},
		rechecks:   map[string]authRecheckJob{},
	}
}

// SetOnQuota registers a callback invoked outside sampleMu after each
// successful quota sample.
func (m *Monitor) SetOnQuota(fn func(accountID string, q AccountQuota)) {
	m.mu.Lock()
	m.onQuota = fn
	m.mu.Unlock()
}

// Run samples every account with a running agy until ctx ends, and
// retires stale pending requests that never saw a quota drop.
func (m *Monitor) Run(ctx context.Context) {
	defer m.stopAllRechecks()
	m.expirePending(ctx)
	ticker := time.NewTicker(sampleEvery)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		m.expirePending(ctx)
		for _, account := range m.cfg.Pool.Accounts() {
			m.SampleRunning(ctx, account)
		}
	}
}

// SampleRunning samples the account if its agy runs a language server;
// it never starts agy.
func (m *Monitor) SampleRunning(ctx context.Context, account *pool.Account) {
	proc, err := withLanguageServer(account.LiveProcs())
	if err != nil {
		m.fail(account, err)
		return
	}
	if proc == nil {
		return // no agy, or its idle sessions were all closed
	}
	_, err = m.sample(ctx, account, nil, cooldownBackground)
	if err == nil {
		account.Enable()
		return
	}
	if errors.Is(err, agy.ErrNoLanguageServer) {
		m.cfg.Log.Debug("skipping quota sample: language server exited", "account", account.Name(), "err", err)
		return
	}
	m.fail(account, err)
}

// maxQuotaHold bounds how long KeepForQuota keeps an idle account's agy
// running: a drop may never show (a bucket at 0, a use too small to move
// the fraction).
const maxQuotaHold = 15 * time.Minute

// pendingMaxAge is how long an unsettled request waits for a quota drop
// before being marked failed so stale rows do not stay pending forever.
const pendingMaxAge = time.Hour

func (m *Monitor) expirePending(ctx context.Context) {
	m.sampleMu.Lock()
	defer m.sampleMu.Unlock()
	m.expirePendingLocked(ctx)
}

func (m *Monitor) expirePendingLocked(ctx context.Context) {
	n, err := m.cfg.Store.ExpirePendingQuota(ctx, time.Now().Add(-pendingMaxAge), store.SkipFailed)
	if err != nil {
		if ctx.Err() == nil {
			m.cfg.Log.Warn("expiring stale pending quota failed", "err", err)
		}
		return
	}
	if n > 0 {
		m.cfg.Log.Info("marked stale pending quota as failed", "count", n)
	}
}

// KeepForQuota reports whether the account's last open session, idle
// since lastUsed, should stay open so a running agy can sample the quota:
// until SettleTime passed, and then while the account has unsettled
// requests, up to maxQuotaHold. Past SettleTime it samples the account.
func (m *Monitor) KeepForQuota(ctx context.Context, account *pool.Account, lastUsed time.Time) bool {
	idle := time.Since(lastUsed)
	if idle < SettleTime {
		return true
	}
	m.SampleRunning(ctx, account)
	if idle > maxQuotaHold {
		return false
	}
	unsettled, err := m.cfg.Store.HasUnsettledQuota(ctx, account.ID())
	if err != nil {
		m.cfg.Log.Error("checking for unsettled quota failed", "account", account.Name(), "err", err)
		return false
	}
	return unsettled
}

// settleDelay leaves the attributor's SettleTime after a request plus a
// margin for the record to be stored. A variable for tests.
var settleDelay = SettleTime + 10*time.Second

// SettleSoon samples the account settleDelay after its latest call, so
// the quota use of a burst of requests is settled once it shows.
func (m *Monitor) SettleSoon(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if timer := m.settles[id]; timer != nil {
		timer.Reset(settleDelay)
		return
	}
	m.settles[id] = time.AfterFunc(settleDelay, func() {
		if account := m.cfg.Pool.Account(id); account != nil {
			m.SampleRunning(context.Background(), account)
		}
	})
}

// withLanguageServer is the first process whose language server runs, or
// nil.
func withLanguageServer(procs []*agy.Proc) (*agy.Proc, error) {
	for _, proc := range procs {
		has, err := proc.HasLanguageServer()
		if err != nil {
			return nil, err
		}
		if has {
			return proc, nil
		}
	}
	return nil, nil
}

// Refresh samples the account now, starting agy and its language server
// when needed. A confirmed sign-in failure disables the account; an uncertain
// -32000 failure moves it out of rotation for background rechecks.
func (m *Monitor) Refresh(ctx context.Context, account *pool.Account) (AccountQuota, error) {
	q, authOK, err := m.tryRefresh(ctx, account, cooldownRefresh, false)
	m.finishRefresh(account, authOK, err)
	return q, err
}

func (m *Monitor) finishRefresh(account *pool.Account, authOK bool, err error) {
	switch {
	case agy.IsAuthError(err):
		m.CancelAuthRecheck(account.ID())
		account.Disable(err)
	case agy.IsUncertainAuthError(err):
		m.RecheckAuth(account, err)
	case err == nil || (authOK && account.Status().Verify):
		m.CancelAuthRecheck(account.ID())
		account.ClearAuthRecheck(0)
		account.Enable()
	case authOK && account.Status().AuthRecheck != "":
		// ProbeLanguageServer succeeded, so sign-in itself is verified even if
		// the quota RPC hit a separate error.
		m.CancelAuthRecheck(account.ID())
		account.ClearAuthRecheck(0)
	}
}

// RecheckAuth moves an active account out of rotation after an uncertain
// -32000 sign-in failure and probes its sign-in in the background with
// incremental backoff. Already-disabled or already-rechecking accounts are
// left unchanged.
func (m *Monitor) RecheckAuth(account *pool.Account, reason error) {
	epoch, started := account.BeginAuthRecheck(reason)
	if !started {
		return
	}
	id := account.ID()
	m.mu.Lock()
	if m.stopped {
		m.mu.Unlock()
		return
	}
	if old, ok := m.rechecks[id]; ok {
		old.cancel()
	}
	recheckCtx, cancel := context.WithCancel(context.Background())
	m.rechecks[id] = authRecheckJob{epoch: epoch, cancel: cancel}
	backoff := slices.Clone(authRetryBackoff)
	m.mu.Unlock()

	go m.runAuthRecheck(recheckCtx, account, epoch, reason, backoff, cancel)
}

// CancelAuthRecheck stops any pending background sign-in recheck for id.
func (m *Monitor) CancelAuthRecheck(id string) {
	m.mu.Lock()
	if job, ok := m.rechecks[id]; ok {
		job.cancel()
		delete(m.rechecks, id)
	}
	m.mu.Unlock()
}

func (m *Monitor) stopAllRechecks() {
	m.mu.Lock()
	m.stopped = true
	for id, job := range m.rechecks {
		job.cancel()
		delete(m.rechecks, id)
	}
	m.mu.Unlock()
}

func (m *Monitor) runAuthRecheck(ctx context.Context, account *pool.Account, epoch uint64, lastErr error, backoff []time.Duration, cancel context.CancelFunc) {
	id := account.ID()
	defer func() {
		cancel()
		m.mu.Lock()
		if cur, ok := m.rechecks[id]; ok && cur.epoch == epoch {
			delete(m.rechecks, id)
		}
		m.mu.Unlock()
	}()

	for attempt, wait := range backoff {
		timer := time.NewTimer(wait)
		select {
		case <-ctx.Done():
			timer.Stop()
			return
		case <-timer.C:
		}

		if !account.AuthRecheckActive(epoch) {
			return
		}

		probeCtx, probeCancel := context.WithTimeout(ctx, authRecheckTimeout)
		_, authOK, err := m.tryRefresh(probeCtx, account, cooldownRefresh, true)
		probeCancel()

		if ctx.Err() != nil {
			return
		}
		if !account.AuthRecheckActive(epoch) {
			return
		}

		switch {
		case authOK:
			// ProbeLanguageServer opened a fresh session, proving the stored
			// sign-in works even if the follow-up quota call failed separately.
			account.ClearAuthRecheck(epoch)
			return
		case agy.IsAuthError(err):
			account.DisableIfAuthRecheck(epoch, err)
			return
		default:
			lastErr = err
			if !account.UpdateAuthRecheck(epoch, err) {
				return
			}
			m.cfg.Log.Warn("background sign-in recheck failed",
				"account", account.Name(),
				"attempt", attempt+1,
				"max_attempts", len(backoff),
				"err", err)
		}
	}

	account.DisableIfAuthRecheck(epoch, lastErr)
}

// TryRefresh is Refresh that leaves a refused sign-in to the caller, for
// trying a sign-in the account may not keep.
func (m *Monitor) TryRefresh(ctx context.Context, account *pool.Account) (AccountQuota, error) {
	q, _, err := m.tryRefresh(ctx, account, cooldownReplace, false)
	return q, err
}

// acquireRefresh serializes refreshes for the same account while allowing up to
// maxConcurrentRefreshes distinct accounts to run concurrently. Waiting honors
// ctx cancellation so queued callers do not outlive their deadline.
func (m *Monitor) acquireRefresh(ctx context.Context, accountID string) (func(), error) {
	var done chan struct{}
	for {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		m.mu.Lock()
		busy := m.refreshing[accountID]
		if busy == nil {
			done = make(chan struct{})
			m.refreshing[accountID] = done
			m.mu.Unlock()
			break
		}
		m.mu.Unlock()
		select {
		case <-busy:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}

	releaseAccount := func() {
		m.mu.Lock()
		delete(m.refreshing, accountID)
		m.mu.Unlock()
		close(done)
	}

	if err := ctx.Err(); err != nil {
		releaseAccount()
		return nil, err
	}
	select {
	case m.refreshSem <- struct{}{}:
	case <-ctx.Done():
		releaseAccount()
		return nil, ctx.Err()
	}

	return func() {
		<-m.refreshSem
		releaseAccount()
	}, nil
}

func (m *Monitor) tryRefresh(ctx context.Context, account *pool.Account, mode cooldownSyncMode, forceProbe bool) (AccountQuota, bool, error) {
	release, err := m.acquireRefresh(ctx, account.ID())
	if err != nil {
		m.fail(account, err)
		q, _ := m.Latest(account.ID())
		return q, false, err
	}
	defer release()

	proc, err := account.Proc(ctx, m.cfg.Profile)
	spec := agy.SessionSpec{Cwd: account.Workspace()}
	probe := ""
	var models []agy.ModelInfo
	if err == nil {
		st := account.Status()
		if forceProbe || st.Disabled != "" || st.AuthRecheck != "" || account.Models() == nil {
			probe, models, err = proc.ProbeLanguageServer(ctx, spec)
		} else {
			probe, models, err = proc.EnsureLanguageServer(ctx, spec)
		}
	}
	if probe != "" {
		account.SetModels(models)
		defer m.closeProbe(account.Name(), proc, probe)
	}
	if err != nil {
		m.fail(account, err)
		q, _ := m.Latest(account.ID())
		return q, false, err
	}

	q, err := m.sample(ctx, account, proc, mode)
	if probe == "" && errors.Is(err, agy.ErrNoLanguageServer) {
		// The borrowed worker exited before sampling finished; fall back once
		// to a dedicated probe session.
		proc, err = account.Proc(ctx, m.cfg.Profile)
		if err == nil {
			probe, models, err = proc.ProbeLanguageServer(ctx, spec)
		}
		if probe != "" {
			account.SetModels(models)
			defer m.closeProbe(account.Name(), proc, probe)
		}
		if err != nil {
			m.fail(account, err)
			q, _ := m.Latest(account.ID())
			return q, false, err
		}
		q, err = m.sample(ctx, account, proc, mode)
	}
	if err != nil {
		m.fail(account, err)
		q, _ := m.Latest(account.ID())
		return q, true, err
	}
	return q, true, nil
}

// closeProbe closes the empty session Refresh opened to start a language
// server.
func (m *Monitor) closeProbe(account string, proc *agy.Proc, sessionID string) {
	ctx, cancel := context.WithTimeout(context.Background(), sampleTimeout)
	defer cancel()
	if err := proc.CloseSession(ctx, sessionID); err != nil {
		m.cfg.Log.Warn("closing the quota probe session failed", "account", account, "session", sessionID, "err", err)
	}
}

func (m *Monitor) sample(ctx context.Context, account *pool.Account, proc *agy.Proc, mode cooldownSyncMode) (AccountQuota, error) {
	q, err := m.sampleLocked(ctx, account, proc, mode)
	if err == nil {
		m.mu.Lock()
		cb := m.onQuota
		m.mu.Unlock()
		if cb != nil {
			cb(account.ID(), q)
		}
	}
	return q, err
}

func (m *Monitor) sampleLocked(ctx context.Context, account *pool.Account, proc *agy.Proc, mode cooldownSyncMode) (AccountQuota, error) {
	m.sampleMu.Lock()
	defer m.sampleMu.Unlock()
	id, name := account.ID(), account.Name()
	if proc == nil {
		var err error
		proc, err = withLanguageServer(account.LiveProcs())
		if err != nil {
			q, _ := m.Latest(id)
			return q, err
		}
		if proc == nil {
			q, _ := m.Latest(id)
			return q, agy.ErrNoLanguageServer
		}
	}
	ctx, cancel := context.WithTimeout(ctx, sampleTimeout)
	defer cancel()
	oldestRun, _ := account.OldestRun()
	user, err := proc.UserStatus(ctx)
	fetchedAt := time.Now()
	var groups []agy.QuotaGroup
	if err == nil {
		groups, err = proc.Quota(ctx)
	}
	if err != nil {
		q, _ := m.Latest(id)
		return q, err
	}
	q := AccountQuota{At: time.Now(), User: user, Groups: groups}
	m.mu.Lock()
	prev := m.latest[id]
	m.latest[id] = q
	m.mu.Unlock()

	var samples []store.QuotaSample
	for _, g := range groups {
		for _, b := range g.Buckets {
			samples = append(samples, store.QuotaSample{Account: id, At: q.At, Bucket: b.ID, Group: g.Name, Window: b.Window, Remaining: b.Remaining, ResetAt: b.ResetAt})
		}
	}
	account.SetQuotaHints(QuotaHintsFromSamples(samples))
	applySampleCooldowns(account, prev, q, fetchedAt, mode)
	if err := m.cfg.Store.AddQuotaSamples(ctx, samples); err != nil {
		m.cfg.Log.Error("quota samples not stored", "account", name, "err", err)
		return q, nil
	}
	m.expirePendingLocked(ctx)
	if m.cfg.OnSample != nil {
		m.cfg.OnSample(ctx, id, q.At, oldestRun)
	}
	return q, nil
}

// minQuotaResetJump is the minimum upward jump in a relevant bucket's
// remaining fraction that an explicit Refresh immediately trusts as a quota
// reset (well above Cloud Code's ~0.5% two-replica skew).
const minQuotaResetJump = 0.10

// resetMatchSkew tolerates minor clock/rounding differences between a 429
// RetryInfo deadline and RetrieveUserQuotaSummary's resetTime.
const resetMatchSkew = time.Minute

// quotaResetDebounce is how long after a cooldown was recorded an explicit
// Refresh waits before trusting remaining > 0 without an unambiguous refill or
// a jump >= minQuotaResetJump, covering Cloud Code's quota lag after a 429.
// A variable for tests.
var quotaResetDebounce = SettleTime

type cooldownSyncMode int

const (
	// cooldownBackground clears or shortens cooldowns only on an unambiguous refill.
	cooldownBackground cooldownSyncMode = iota
	// cooldownRefresh clears or shortens cooldowns on an unambiguous refill, a
	// remaining jump >= minQuotaResetJump, or once quotaResetDebounce has elapsed.
	cooldownRefresh
	// cooldownReplace unconditionally aligns cooldowns with the sample (e.g. a
	// newly imported sign-in replacing the previous Google account).
	cooldownReplace
)

func isWeeklySample(s store.QuotaSample) bool {
	if s.Window != "" {
		return s.Window == "weekly"
	}
	_, ok := weeklyBuckets[s.Bucket]
	return ok || strings.HasSuffix(s.Bucket, "-weekly")
}

// QuotaHintsFromSamples builds per-group routing quota hints from one account's
// latest bucket samples.
func QuotaHintsFromSamples(samples []store.QuotaSample) map[string]pool.QuotaHint {
	if len(samples) == 0 {
		return nil
	}
	hints := map[string]pool.QuotaHint{}
	for _, s := range samples {
		group := BucketGroup(s.Bucket)
		if group == "" {
			continue
		}
		h := hints[group]
		h.Buckets = append(h.Buckets, pool.QuotaBucketHint{
			Remaining: s.Remaining,
			ResetAt:   s.ResetAt,
		})
		if isWeeklySample(s) {
			h.SampledAt = s.At
			h.WeeklyResetAt = s.ResetAt
			h.WeeklyRemaining = s.Remaining
		}
		hints[group] = h
	}
	return hints
}

// applySampleCooldowns updates account's quota cooldowns from a fresh sample.
func applySampleCooldowns(account *pool.Account, prev, cur AccountQuota, fetchedAt time.Time, mode cooldownSyncMode) {
	exhaustedUntil := map[string]time.Time{}
	seenGroups := map[string]bool{}
	for _, g := range cur.Groups {
		for _, b := range g.Buckets {
			group := BucketGroup(b.ID)
			if group == "" {
				continue
			}
			seenGroups[group] = true
			if b.Remaining <= 0 && b.ResetAt.After(cur.At) && b.ResetAt.After(exhaustedUntil[group]) {
				exhaustedUntil[group] = b.ResetAt
			}
		}
	}

	if mode == cooldownReplace {
		account.SyncCooldowns(exhaustedUntil, fetchedAt)
		return
	}

	cooldowns := account.Cooldowns()
	if mode == cooldownRefresh {
		// Clear cooldowns for groups absent from this account's quota plan.
		for group := range cooldowns {
			if !seenGroups[group] {
				account.SetCooldown(group, time.Time{}, fetchedAt)
			}
		}
	}

	resetGroups := detectResetGroups(prev, cur, cooldowns, fetchedAt, mode)
	for group := range seenGroups {
		until := exhaustedUntil[group]
		if resetGroups[group] {
			account.SetCooldown(group, until, fetchedAt)
		} else if !until.IsZero() {
			account.Cool(group, until)
		}
	}
}

func detectResetGroups(prev, cur AccountQuota, cooldowns map[string]pool.Cooldown, fetchedAt time.Time, mode cooldownSyncMode) map[string]bool {
	if len(cooldowns) == 0 {
		return nil
	}

	prevBuckets := map[string]agy.QuotaBucket{}
	for _, g := range prev.Groups {
		for _, b := range g.Buckets {
			prevBuckets[b.ID] = b
		}
	}

	reset := map[string]bool{}
	if mode == cooldownRefresh {
		for group, cd := range cooldowns {
			if !fetchedAt.Before(cd.SetAt.Add(quotaResetDebounce)) {
				reset[group] = true
			}
		}
	}

	for _, g := range cur.Groups {
		for _, b := range g.Buckets {
			group := BucketGroup(b.ID)
			if group == "" || reset[group] {
				continue
			}
			cd, ok := cooldowns[group]
			if !ok {
				continue
			}
			pb, ok := prevBuckets[b.ID]
			if !ok {
				continue
			}

			// Require a later reset time (past both the previous sample and
			// the current cooldown) AND more remaining quota, matching
			// attribute.go's refill rule while ignoring 5h resets during a
			// weekly cooldown and rolling reset_at on untouched 100% buckets.
			unambiguousRefill := b.ResetAt.After(pb.ResetAt) && b.Remaining > pb.Remaining && b.ResetAt.After(cd.Until)
			if unambiguousRefill {
				reset[group] = true
				continue
			}

			if mode != cooldownRefresh {
				continue
			}

			// Ignore shorter-window buckets (e.g. 5h) whose reset times both
			// before and after the sample are far earlier than the cooldown.
			cooldownFloor := cd.Until.Add(-resetMatchSkew)
			relevantToCooldown := (!b.ResetAt.IsZero() && !b.ResetAt.Before(cooldownFloor)) ||
				(!pb.ResetAt.IsZero() && !pb.ResetAt.Before(cooldownFloor)) ||
				(b.ResetAt.IsZero() && pb.ResetAt.IsZero())
			significantJump := b.Remaining-pb.Remaining >= minQuotaResetJump
			if relevantToCooldown && significantJump {
				reset[group] = true
			}
		}
	}
	return reset
}

func (m *Monitor) fail(account *pool.Account, err error) {
	m.cfg.Log.Warn("quota sample failed", "account", account.Name(), "err", err)
	id := account.ID()
	m.mu.Lock()
	defer m.mu.Unlock()
	q := m.latest[id]
	q.Err, q.ErrAt = err.Error(), time.Now()
	m.latest[id] = q
}

// Latest is the account's newest sample, if any.
func (m *Monitor) Latest(id string) (AccountQuota, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	q, ok := m.latest[id]
	return q, ok
}

// Forget drops a removed account's sample, pending settle, and any active
// background auth recheck.
func (m *Monitor) Forget(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.latest, id)
	if timer := m.settles[id]; timer != nil {
		timer.Stop()
		delete(m.settles, id)
	}
	if job, ok := m.rechecks[id]; ok {
		job.cancel()
		delete(m.rechecks, id)
	}
}
