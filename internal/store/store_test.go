package store

import (
	"context"
	"database/sql"
	"errors"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestKeyTotals(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()

	for _, r := range []Request{
		{KeyHash: "h1", Model: "small", Status: StatusOK, Input: 10, Cached: 4, Output: 2},
		{KeyHash: "h1", Model: "small", Status: StatusOK, Input: 20, Output: 3},
		{KeyHash: "h1", Model: "big", Status: StatusOK, Input: 100, Output: 50},
		{KeyHash: "h1", Model: "big", Status: StatusCancelled},
		{KeyHash: "h1", Model: "big", Status: "quota"},
		{KeyHash: "h2", Model: "small", Status: "context_length"},
	} {
		r.At = time.Now()
		if err := st.AddRequest(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	sums, err := st.Summarize(ctx, RequestFilter{KeyHash: "h1"}, ByKey, 0)
	if err != nil || len(sums) != 1 || sums[0].Requests != 5 || sums[0].Errors != 1 {
		t.Fatalf("Summarize(h1) = %+v, %v; want 5 requests, 1 error (cancelled excluded)", sums, err)
	}
	if err := st.Prune(ctx, time.Now().Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	got, err := st.KeyTotals(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	want := []KeyTotal{
		{KeyHash: "h1", Model: "big", Requests: 1, Input: 100, Output: 50},
		{KeyHash: "h1", Model: "small", Requests: 2, Input: 30, Output: 5},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("totals after prune = %+v, want %+v (failures do not count)", got, want)
	}
	gotOne, err := st.KeyTotals(ctx, "h1")
	if err != nil || !reflect.DeepEqual(gotOne, want) {
		t.Fatalf("KeyTotals(h1) = %+v, %v; want %+v", gotOne, err, want)
	}
	if gotOther, err := st.KeyTotals(ctx, "h2"); err != nil || len(gotOther) != 0 {
		t.Fatalf("KeyTotals(h2) = %+v, %v; want empty", gotOther, err)
	}
}

func TestKeyQuotas(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()

	now := time.Now().Truncate(time.Millisecond)
	for _, r := range []Request{
		{At: now, KeyHash: "h1", Account: "a1", QuotaGroup: "gemini", Model: "m", Status: StatusOK, Input: 10, Output: 2},
		{At: now, KeyHash: "h1", Account: "a2", QuotaGroup: "gemini", Model: "m", Status: StatusOK, Input: 10, Output: 2},
		{At: now, KeyHash: "h1", Account: "a2", QuotaGroup: "gemini", Model: "m", Status: StatusOK, Input: 10, Output: 2},
		{At: now, KeyHash: "h1", Account: "a1", QuotaGroup: "claude-gpt", Model: "m", Status: StatusOK, Input: 10, Output: 2},
		{At: now, KeyHash: "h2", Account: "a1", QuotaGroup: "gemini", Model: "m", Status: StatusOK, Input: 10, Output: 2},
	} {
		if err := st.AddRequest(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	rows, err := st.Requests(ctx, RequestFilter{}, 0, 10)
	if err != nil || len(rows) != 5 {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
	// Rows are newest first: [h2/a1/gemini, h1/a1/claude-gpt, h1/a2/gemini, h1/a2/gemini, h1/a1/gemini].
	if err := st.AttributeQuota(ctx, "a1", "gemini-weekly", now.Add(time.Minute), map[int64]float64{
		rows[4].ID: 0.10,
		rows[0].ID: 0.05,
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.AttributeQuota(ctx, "a2", "gemini-weekly", now.Add(time.Minute), map[int64]float64{
		rows[3].ID: 0.25,
		rows[2].ID: 0.00, // zero share must not create a row
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.AttributeQuota(ctx, "a1", "3p-weekly", now.Add(time.Minute), map[int64]float64{
		rows[1].ID: 0.30,
	}); err != nil {
		t.Fatal(err)
	}
	// Already-attributed request cannot be attributed twice.
	if err := st.AttributeQuota(ctx, "a1", "gemini-weekly", now.Add(2*time.Minute), map[int64]float64{
		rows[4].ID: 0.10,
	}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("duplicate attribution = %v, want ErrNotFound", err)
	}

	if err := st.Prune(ctx, now.Add(time.Hour)); err != nil {
		t.Fatal(err)
	}

	got, err := st.KeyQuotas(ctx, "")
	if err != nil {
		t.Fatal(err)
	}
	want := []KeyQuota{
		{KeyHash: "h1", Account: "a1", AccountName: "a1", Group: "claude-gpt", Used: 0.30},
		{KeyHash: "h1", Account: "a2", AccountName: "a2", Group: "gemini", Used: 0.25},
		{KeyHash: "h1", Account: "a1", AccountName: "a1", Group: "gemini", Used: 0.10},
		{KeyHash: "h2", Account: "a1", AccountName: "a1", Group: "gemini", Used: 0.05},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("quotas after prune = %+v, want %+v", got, want)
	}
	gotOne, err := st.KeyQuotas(ctx, "h1")
	if err != nil || !reflect.DeepEqual(gotOne, want[:3]) {
		t.Fatalf("KeyQuotas(h1) = %+v, %v; want %+v", gotOne, err, want[:3])
	}
}

func TestDeleteKey(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()

	maxWorkers := 3
	if err := st.AddKey(ctx, Key{Hash: "h1", Name: "alice", Accounts: []string{"acct-1", "acct-2"}, MaxWorkers: &maxWorkers, EvictWaiting: true, AutoRetry: true, CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	if keys, err := st.Keys(ctx); err != nil || len(keys) != 1 || !reflect.DeepEqual(keys[0].Accounts, []string{"acct-1", "acct-2"}) || keys[0].MaxWorkers == nil || *keys[0].MaxWorkers != 3 || !keys[0].EvictWaiting || !keys[0].AutoRetry {
		t.Fatalf("keys = %+v, %v", keys, err)
	}
	if _, err := st.UpdateKey(ctx, "h1", KeyUpdate{Name: "alice", Note: "n", Accounts: []string{"acct-2"}}); err != nil {
		t.Fatal(err)
	}
	if keys, err := st.Keys(ctx); err != nil || !reflect.DeepEqual(keys[0].Accounts, []string{"acct-2"}) {
		t.Fatalf("after updating accounts: %+v, %v", keys, err)
	}
	if _, err := st.UpdateKey(ctx, "h1", KeyUpdate{Name: "alice", Note: "n"}); err != nil {
		t.Fatal(err)
	}
	if keys, err := st.Keys(ctx); err != nil || keys[0].Accounts == nil || len(keys[0].Accounts) != 0 || keys[0].MaxWorkers != nil || keys[0].EvictWaiting || keys[0].AutoRetry {
		t.Fatalf("after clearing accounts, max_workers, evict_waiting, and auto_retry: %+v, %v", keys, err)
	}
	cost := 0.5
	if err := st.AddRequest(ctx, Request{At: time.Now(), KeyHash: "h1", KeyName: "alice", Account: "main", Model: "m", Status: StatusOK, QuotaGroup: "gemini", Input: 1, CostUSD: &cost}); err != nil {
		t.Fatal(err)
	}
	rows, err := st.Requests(ctx, RequestFilter{KeyHash: "h1"}, 0, 10)
	if err != nil || len(rows) != 1 {
		t.Fatalf("requests = %+v, %v", rows, err)
	}
	if err := st.AttributeQuota(ctx, "main", "gemini-weekly", time.Now(), map[int64]float64{rows[0].ID: 0.2}); err != nil {
		t.Fatal(err)
	}
	if spends, err := st.KeySpends(ctx, "h1"); err != nil || len(spends) != 1 || spends[0].CostUSD != 0.5 || spends[0].Group != "gemini" || rows[0].QuotaGroup != "gemini" {
		t.Fatalf("spend = %+v, %v; request group %q", spends, err, rows[0].QuotaGroup)
	}
	if totals, err := st.KeyTotals(ctx, ""); err != nil || len(totals) != 1 {
		t.Fatalf("totals = %+v, %v", totals, err)
	}
	if quotas, err := st.KeyQuotas(ctx, "h1"); err != nil || len(quotas) != 1 || quotas[0].Used != 0.2 {
		t.Fatalf("quotas = %+v, %v", quotas, err)
	}

	if _, err := st.DeleteKey(ctx, "h1"); !errors.Is(err, ErrKeyActive) {
		t.Fatalf("delete an active key: %v", err)
	}
	if err := st.RevokeKey(ctx, "h1", time.Now()); err != nil {
		t.Fatal(err)
	}
	if name, err := st.DeleteKey(ctx, "h1"); err != nil || name != "alice" {
		t.Fatalf("delete = %q %v", name, err)
	}
	if _, err := st.DeleteKey(ctx, "h1"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("delete again: %v", err)
	}
	if spends, err := st.KeySpends(ctx, "h1"); err != nil || len(spends) != 0 {
		t.Fatalf("spend after delete = %+v, %v", spends, err)
	}
	if totals, err := st.KeyTotals(ctx, ""); err != nil || len(totals) != 0 {
		t.Fatalf("totals after delete = %+v, %v", totals, err)
	}
	if quotas, err := st.KeyQuotas(ctx, "h1"); err != nil || len(quotas) != 0 {
		t.Fatalf("quotas after delete = %+v, %v", quotas, err)
	}
	if rows, err := st.Requests(ctx, RequestFilter{KeyHash: "h1"}, 0, 10); err != nil || len(rows) != 1 {
		t.Fatalf("requests after delete = %+v, %v (they stay)", rows, err)
	}
	if err := st.AddKey(ctx, Key{Hash: "h2", Name: "alice", CreatedAt: time.Now()}); err != nil {
		t.Fatalf("reuse the name: %v", err)
	}
}

func TestAccountRouting(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()

	if err := st.AddAccount(ctx, Account{Name: "main", CreatedAt: time.Now()}); err != nil {
		t.Fatal(err)
	}
	accounts, err := st.Accounts(ctx)
	if err != nil || len(accounts) != 1 || accounts[0].ID == "" || accounts[0].Priority != 0 || accounts[0].Dedicated || len(accounts[0].Models) != 0 {
		t.Fatalf("initial account = %+v, %v", accounts, err)
	}
	id := accounts[0].ID
	if err := st.SetAccountRouting(ctx, id, 3, true, []string{"gemini-3.8-flash"}); err != nil {
		t.Fatal(err)
	}
	accounts, err = st.Accounts(ctx)
	if err != nil || accounts[0].Priority != 3 || !accounts[0].Dedicated || !reflect.DeepEqual(accounts[0].Models, []string{"gemini-3.8-flash"}) {
		t.Fatalf("updated account = %+v, %v", accounts, err)
	}
	if err := st.SetAccountRouting(ctx, id, 3, false, []string{"gemini-3.8-flash"}); err != nil {
		t.Fatal(err)
	}
	accounts, err = st.Accounts(ctx)
	if err != nil || accounts[0].Dedicated {
		t.Fatalf("cleared dedicated account = %+v, %v", accounts, err)
	}
	if err := st.SetAccountRouting(ctx, "nobody", 1, false, nil); !errors.Is(err, ErrNotFound) {
		t.Fatalf("unknown account = %v", err)
	}

	const reason = "FAILED_PRECONDITION (code 400): User location is not supported for the API use."
	if err := st.SetAccountPaused(ctx, id, true, reason); err != nil {
		t.Fatal(err)
	}
	accounts, err = st.Accounts(ctx)
	if err != nil || !accounts[0].Paused || accounts[0].PauseReason != reason {
		t.Fatalf("paused account = %+v, %v", accounts, err)
	}
	if err := st.SetAccountPaused(ctx, id, false, reason); err != nil {
		t.Fatal(err)
	}
	accounts, err = st.Accounts(ctx)
	if err != nil || accounts[0].Paused || accounts[0].PauseReason != "" {
		t.Fatalf("resumed account = %+v, %v", accounts, err)
	}
}

func TestRenameAccount(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()

	now := time.Now().Truncate(time.Millisecond)
	if err := st.AddAccount(ctx, Account{ID: "id-1", Name: "main", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddAccount(ctx, Account{ID: "id-2", Name: "backup", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddRequest(ctx, Request{At: now, KeyHash: "h1", KeyName: "alice", Account: "id-1", AccountName: "main", QuotaGroup: "gemini", Model: "m", Status: StatusOK, Input: 10, Output: 5, CallToken: "tok1"}); err != nil {
		t.Fatal(err)
	}
	reqs, _ := st.Requests(ctx, RequestFilter{}, 0, 10)
	if err := st.AttributeQuota(ctx, "id-1", "gemini-weekly", now.Add(time.Minute), map[int64]float64{reqs[0].ID: 0.2}); err != nil {
		t.Fatal(err)
	}
	if err := st.FlagPrompt(ctx, FlaggedPrompt{Fingerprint: "fp1", Text: "p", LastAt: now, Until: now.Add(time.Hour), KeyHash: "h1", KeyName: "alice", Account: "id-1", AccountName: "main", Model: "m"}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddUpstreamCall(ctx, UpstreamCall{At: now, CallToken: "tok1", Account: "id-1", AccountName: "main", Session: "S1", Seq: 1, Model: "m", Status: 200}); err != nil {
		t.Fatal(err)
	}

	if err := st.RenameAccount(ctx, "id-1", "backup"); !errors.Is(err, ErrExists) {
		t.Fatalf("duplicate name = %v, want ErrExists", err)
	}
	if err := st.RenameAccount(ctx, "missing", "next"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing id = %v, want ErrNotFound", err)
	}
	if err := st.RenameAccount(ctx, "id-1", "Alice Pro (主力)"); err != nil {
		t.Fatal(err)
	}

	if err := st.RemoveAccount(ctx, "missing"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing id = %v, want ErrNotFound", err)
	}

	// Removing the account afterwards must still keep the renamed display name
	// on historical requests, key_quota, flagged prompts, and upstream calls.
	if err := st.RemoveAccount(ctx, "id-1"); err != nil {
		t.Fatal(err)
	}
	reqs, err = st.Requests(ctx, RequestFilter{Account: "id-1"}, 0, 10)
	if err != nil || len(reqs) != 1 || reqs[0].AccountName != "Alice Pro (主力)" {
		t.Fatalf("requests after rename+remove = %+v, %v", reqs, err)
	}
	quotas, err := st.KeyQuotas(ctx, "h1")
	if err != nil || len(quotas) != 1 || quotas[0].Account != "id-1" || quotas[0].AccountName != "Alice Pro (主力)" {
		t.Fatalf("key_quota after rename+remove = %+v, %v", quotas, err)
	}
	flagged, err := st.FlaggedPrompts(ctx)
	if err != nil || len(flagged) != 1 || flagged[0].AccountName != "Alice Pro (主力)" {
		t.Fatalf("flagged after rename+remove = %+v, %v", flagged, err)
	}
	up, err := st.UpstreamCalls(ctx, reqs[0].ID)
	if err != nil || len(up) != 1 || up[0].AccountName != "Alice Pro (主力)" {
		t.Fatalf("upstream after rename+remove = %+v, %v", up, err)
	}
	filterAccounts, err := st.RequestAccounts(ctx, RequestFilter{})
	if err != nil || !reflect.DeepEqual(filterAccounts, []RequestAccount{{ID: "id-1", Name: "Alice Pro (主力)"}}) {
		t.Fatalf("RequestAccounts = %+v, %v", filterAccounts, err)
	}
}

func TestRequestKeepsItsSession(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()

	if err := st.AddRequest(ctx, Request{At: time.Now(), Status: StatusOK, Session: "S1"}); err != nil {
		t.Fatal(err)
	}
	reqs, err := st.Requests(ctx, RequestFilter{}, 0, 10)
	if err != nil || len(reqs) != 1 || reqs[0].Session != "S1" {
		t.Fatalf("requests = %+v, %v, want session S1", reqs, err)
	}
}

func TestAccountGroupUsage(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()

	since := time.Now().Truncate(time.Second)
	p1, p2 := 1.5, 0.25
	rows := []Request{
		// Before the window: excluded.
		{At: since.Add(-time.Minute), Duration: time.Second, Account: "main", QuotaGroup: "claude-gpt", Model: "claude-sonnet-4-6", Status: StatusOK, Input: 1000, Output: 100, CostUSD: &p1},
		// Started just before since, finished after since: included.
		{At: since.Add(-500 * time.Millisecond), Duration: time.Second, Account: "main", QuotaGroup: "claude-gpt", Model: "gpt-oss-120b", Status: StatusOK, Input: 200, Cached: 50, Output: 20, CostUSD: &p2},
		// Higher cost model + an unpriced call.
		{At: since.Add(time.Minute), Duration: time.Second, Account: "main", QuotaGroup: "claude-gpt", Model: "claude-sonnet-4-6", Status: StatusOK, Input: 500, Cached: 100, Output: 50, Reasoning: 10, CostUSD: &p1},
		{At: since.Add(2 * time.Minute), Duration: time.Second, Account: "main", QuotaGroup: "claude-gpt", Model: "claude-sonnet-4-6", Status: StatusOK, Input: 300, Output: 30},
		// Zero-token failure: excluded.
		{At: since.Add(3 * time.Minute), Account: "main", QuotaGroup: "claude-gpt", Model: "claude-sonnet-4-6", Status: "quota"},
		// Other group and other account: excluded.
		{At: since.Add(time.Minute), Account: "main", QuotaGroup: "gemini", Model: "gemini-3.8-flash", Status: StatusOK, Input: 999, Output: 99, CostUSD: &p1},
		{At: since.Add(time.Minute), Account: "other", QuotaGroup: "claude-gpt", Model: "claude-sonnet-4-6", Status: StatusOK, Input: 999, Output: 99, CostUSD: &p1},
	}
	for _, r := range rows {
		if err := st.AddRequest(ctx, r); err != nil {
			t.Fatal(err)
		}
	}

	got, err := st.AccountGroupUsage(ctx, "main", "claude-gpt", since)
	if err != nil {
		t.Fatal(err)
	}
	want := []ModelUsage{
		{Model: "claude-sonnet-4-6", Requests: 2, Input: 800, Cached: 100, Output: 80, Reasoning: 10, CostUSD: 1.5, Unpriced: 1},
		{Model: "gpt-oss-120b", Requests: 1, Input: 200, Cached: 50, Output: 20, CostUSD: 0.25},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("usage = %+v, want %+v", got, want)
	}
}

func TestExpirePendingQuota(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()

	now := time.Now().Truncate(time.Millisecond)
	cutoff := now.Add(-time.Hour)
	for _, r := range []Request{
		// Ended before cutoff, unsettled, has tokens -> should expire.
		{At: cutoff.Add(-time.Minute), Duration: 10 * time.Second, Account: "a", QuotaGroup: "gemini", Model: "m", Status: StatusOK, Input: 100},
		// Started before cutoff, ended after cutoff -> stays pending.
		{At: cutoff.Add(-time.Minute), Duration: 2 * time.Minute, Account: "a", QuotaGroup: "gemini", Model: "m", Status: StatusOK, Input: 100},
		// Ended before cutoff, zero tokens -> stays empty.
		{At: cutoff.Add(-2 * time.Minute), Account: "a", QuotaGroup: "gemini", Model: "m", Status: "quota"},
		// Ended before cutoff, already skipped -> keeps original reason.
		{At: cutoff.Add(-3 * time.Minute), Account: "b", QuotaGroup: "gemini", Model: "m", Status: StatusOK, Input: 100},
	} {
		if err := st.AddRequest(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	if err := st.SkipQuota(ctx, "b", "gemini", now, SkipReset); err != nil {
		t.Fatal(err)
	}

	n, err := st.ExpirePendingQuota(ctx, cutoff, SkipFailed)
	if err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("expired = %d, want 1", n)
	}
	if unsettled, err := st.HasUnsettledQuota(ctx, "a"); err != nil || !unsettled {
		t.Fatalf("a unsettled = %v, %v (recent pending must remain)", unsettled, err)
	}
	if unsettled, err := st.HasUnsettledQuota(ctx, "b"); err != nil || unsettled {
		t.Fatalf("b unsettled = %v, %v", unsettled, err)
	}

	rows, err := st.Requests(ctx, RequestFilter{}, 0, 10)
	if err != nil || len(rows) != 4 {
		t.Fatalf("rows = %+v, %v", rows, err)
	}
	// Ordered newest inserted (id DESC) first.
	wantSkips := []QuotaSkip{SkipReset, "", "", SkipFailed}
	for i, want := range wantSkips {
		if rows[i].QuotaSkip != want {
			t.Fatalf("row %d quota_skip = %q, want %q", i, rows[i].QuotaSkip, want)
		}
	}
}

func TestOpenInitializesMissingColumnsAndTables(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	rawDB, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	// Simulate an older schema already at user_version = 1, missing newer
	// columns (accounts.priority, accounts.models, api_keys.max_workers,
	// api_keys.limit_total, api_keys.limits, requests.effort,
	// requests.quota_skip) and missing tables (key_totals, quota_cursors).
	_, err = rawDB.Exec(`
		PRAGMA user_version = 1;
		CREATE TABLE accounts (
			name       TEXT PRIMARY KEY,
			env        TEXT NOT NULL,
			proxy      TEXT NOT NULL,
			paused     INTEGER NOT NULL,
			created_at INTEGER NOT NULL
		);
		INSERT INTO accounts (name, env, proxy, paused, created_at) VALUES ('main', '', '', 0, 1000);
		CREATE TABLE api_keys (
			hash       TEXT PRIMARY KEY,
			name       TEXT NOT NULL UNIQUE,
			note       TEXT NOT NULL,
			models     TEXT NOT NULL,
			created_at INTEGER NOT NULL,
			revoked_at INTEGER
		);
		INSERT INTO api_keys (hash, name, note, models, created_at) VALUES ('h1', 'alice', '', '', 1000);
		CREATE TABLE requests (
			id            INTEGER PRIMARY KEY,
			at            INTEGER NOT NULL,
			key_hash      TEXT NOT NULL,
			key_name      TEXT NOT NULL,
			account       TEXT NOT NULL,
			model         TEXT NOT NULL,
			slug          TEXT NOT NULL,
			api           TEXT NOT NULL,
			stream        INTEGER NOT NULL,
			mode          TEXT NOT NULL,
			replay_reason TEXT NOT NULL,
			status        TEXT NOT NULL,
			error         TEXT NOT NULL,
			finish        TEXT NOT NULL,
			duration_ms   INTEGER NOT NULL,
			ttft_ms       INTEGER,
			input         INTEGER NOT NULL,
			cached        INTEGER NOT NULL,
			output        INTEGER NOT NULL,
			reasoning     INTEGER NOT NULL,
			cost_usd      REAL,
			quota_group   TEXT NOT NULL,
			quota_used    REAL
		);
		INSERT INTO requests (at, key_hash, key_name, account, model, slug, api, stream, mode, replay_reason, status, error, finish, duration_ms, input, cached, output, reasoning, quota_group, quota_used)
			VALUES
				(1000, 'h1', 'alice', 'main', 'm', 'm', 'chat', 0, 'fresh', '', 'ok', '', 'stop', 100, 10, 0, 5, 0, 'gemini', 0.15),
				(2000, 'h1', 'alice', 'main', 'm', 'm', 'chat', 0, 'fresh', '', 'ok', '', 'stop', 100, 10, 0, 5, 0, 'gemini', 0.10),
				(3000, 'gone', 'old', 'main', 'm', 'm', 'chat', 0, 'fresh', '', 'ok', '', 'stop', 100, 10, 0, 5, 0, 'gemini', 0.50);
	`)
	rawDB.Close()
	if err != nil {
		t.Fatal(err)
	}

	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()

	accounts, err := st.Accounts(ctx)
	if err != nil || len(accounts) != 1 || accounts[0].ID == "" || accounts[0].Name != "main" || accounts[0].Priority != 0 || accounts[0].Dedicated || len(accounts[0].Models) != 0 || len(accounts[0].Env) != 0 {
		t.Fatalf("accounts after upgrade = %+v, %v", accounts, err)
	}
	keys, err := st.Keys(ctx)
	if err != nil || len(keys) != 1 || keys[0].MaxWorkers != nil || keys[0].EvictWaiting || keys[0].AutoRetry || keys[0].LimitTotal != nil || len(keys[0].Limits) != 0 || len(keys[0].Models) != 0 || keys[0].Accounts == nil || len(keys[0].Accounts) != 0 {
		t.Fatalf("keys after upgrade = %+v, %v", keys, err)
	}
	reqs, err := st.Requests(ctx, RequestFilter{}, 0, 10)
	if err != nil || len(reqs) != 3 || reqs[0].Effort != "" || reqs[0].QuotaSkip != "" || reqs[0].Anchor != "" {
		t.Fatalf("requests after upgrade = %+v, %v", reqs, err)
	}
	if totals, err := st.KeyTotals(ctx, ""); err != nil || len(totals) != 0 {
		t.Fatalf("key_totals after upgrade = %+v, %v", totals, err)
	}
	wantQuotas := []KeyQuota{{KeyHash: "h1", Account: accounts[0].ID, AccountName: "main", Group: "gemini", Used: 0.25}}
	if quotas, err := st.KeyQuotas(ctx, ""); err != nil || !reflect.DeepEqual(quotas, wantQuotas) {
		t.Fatalf("key_quota after upgrade = %+v, %v; want %+v", quotas, err, wantQuotas)
	}
	st.Close()

	// Reopening must not re-run the one-time backfill.
	st2, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st2.Close()
	if quotas, err := st2.KeyQuotas(ctx, ""); err != nil || !reflect.DeepEqual(quotas, wantQuotas) {
		t.Fatalf("key_quota after reopen = %+v, %v; want %+v", quotas, err, wantQuotas)
	}
}

func TestLatestQuotaSamples(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()

	t0 := time.Now().Truncate(time.Second)
	reset1 := t0.Add(7 * 24 * time.Hour)
	reset2 := reset1.Add(time.Hour)
	samples := []QuotaSample{
		{Account: "a1", At: t0, Bucket: "gemini-weekly", Group: "Gemini", Window: "weekly", Remaining: 1.0, ResetAt: reset1},
		{Account: "a1", At: t0.Add(time.Minute), Bucket: "gemini-weekly", Group: "Gemini", Window: "weekly", Remaining: 0.95, ResetAt: reset2},
		{Account: "a1", At: t0, Bucket: "3p-weekly", Group: "Claude", Window: "weekly", Remaining: 1.0, ResetAt: reset1},
		{Account: "a2", At: t0.Add(2 * time.Minute), Bucket: "gemini-weekly", Group: "Gemini", Window: "weekly", Remaining: 0.5, ResetAt: reset1},
	}
	if err := st.AddQuotaSamples(ctx, samples); err != nil {
		t.Fatal(err)
	}

	got, err := st.LatestQuotaSamples(ctx, "a1")
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != 2 {
		t.Fatalf("LatestQuotaSamples len = %d, want 2: %+v", len(got), got)
	}
	if got[0].Bucket != "3p-weekly" || got[0].Remaining != 1.0 {
		t.Errorf("got[0] = %+v, want 3p-weekly remaining 1.0", got[0])
	}
	if got[1].Bucket != "gemini-weekly" || got[1].Remaining != 0.95 || !got[1].ResetAt.Equal(reset2) {
		t.Errorf("got[1] = %+v, want gemini-weekly remaining 0.95 reset %v", got[1], reset2)
	}
	if empty, err := st.LatestQuotaSamples(ctx, "missing"); err != nil || len(empty) != 0 {
		t.Fatalf("missing account samples = %+v, %v", empty, err)
	}
}

func TestSystemKeyWarmupExcludedFromKeyTables(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()

	now := time.Now().Truncate(time.Millisecond)
	cost := 0.002
	if err := st.AddRequest(ctx, Request{
		At: now, Duration: 2 * time.Second, KeyHash: SystemKeyWarmup, KeyName: "warmup",
		Account: "a1", AccountName: "acct1", Model: "gemini-3.8-flash", Slug: "gemini-3.8-flash-low", Effort: "low",
		Status: StatusOK, Finish: "stop",
		Input: 100, Output: 5, CostUSD: &cost, QuotaGroup: "gemini",
	}); err != nil {
		t.Fatal(err)
	}
	reqs, err := st.Requests(ctx, RequestFilter{KeyHash: SystemKeyWarmup}, 0, 10)
	if err != nil || len(reqs) != 1 {
		t.Fatalf("warmup requests = %+v, %v", reqs, err)
	}
	if err := st.AttributeQuota(ctx, "a1", "gemini-weekly", now.Add(10*time.Minute), map[int64]float64{reqs[0].ID: 0.001}); err != nil {
		t.Fatal(err)
	}
	if spends, err := st.KeySpends(ctx, ""); err != nil || len(spends) != 0 {
		t.Fatalf("key_usage = %+v, %v; want empty for system key", spends, err)
	}
	if totals, err := st.KeyTotals(ctx, ""); err != nil || len(totals) != 0 {
		t.Fatalf("key_totals = %+v, %v; want empty for system key", totals, err)
	}
	if quotas, err := st.KeyQuotas(ctx, ""); err != nil || len(quotas) != 0 {
		t.Fatalf("key_quota = %+v, %v; want empty for system key", quotas, err)
	}

	// LastAccountGroupRequestEnd sees the warmup request and ignores zero-token/other groups.
	if err := st.AddRequest(ctx, Request{
		At: now.Add(time.Minute), Duration: time.Second, KeyHash: SystemKeyWarmup, KeyName: "warmup",
		Account: "a1", Model: "gemini-3.8-flash", Status: "upstream_error", QuotaGroup: "gemini",
	}); err != nil {
		t.Fatal(err)
	}
	lastEnd, err := st.LastAccountGroupRequestEnd(ctx, "a1", "gemini", now.Add(-time.Minute))
	if err != nil {
		t.Fatal(err)
	}
	wantEnd := now.Add(2 * time.Second)
	if !lastEnd.Equal(wantEnd) {
		t.Fatalf("LastAccountGroupRequestEnd = %v, want %v", lastEnd, wantEnd)
	}
	if none, err := st.LastAccountGroupRequestEnd(ctx, "a1", "claude-gpt", now.Add(-time.Minute)); err != nil || !none.IsZero() {
		t.Fatalf("claude-gpt LastAccountGroupRequestEnd = %v, %v; want zero", none, err)
	}
}

func TestLegacyArgonPoolMigration(t *testing.T) {
	path := filepath.Join(t.TempDir(), "db")
	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	ctx := context.Background()
	now := time.Unix(1_700_000_000, 0)
	if err := st.AddAccount(ctx, Account{ID: "a1", Name: "pro", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	for _, stmt := range []string{
		`ALTER TABLE api_keys ADD COLUMN merge_argon INTEGER NOT NULL DEFAULT 1`,
		`INSERT INTO api_keys (hash, name, limits, merge_argon, created_at) VALUES ('h1', 'both', '{"gemini":5,"argon":3}', 0, 1)`,
		`INSERT INTO api_keys (hash, name, limits, merge_argon, created_at) VALUES ('h2', 'argon_only', '{"argon":2}', 0, 2)`,
		`INSERT INTO key_usage (key_hash, grp, cost_usd) VALUES ('h1', 'gemini', 1.5), ('h1', 'argon', 2.25), ('h2', 'argon', 0.75)`,
		`INSERT INTO quota_samples (account, at, bucket, grp, win, remaining, reset_at) VALUES ('a1', 1000, 'gemini-argon-wtu-weekly', 'Gemini 4 Argon', 'weekly', 0.8, 2000), ('a1', 1000, 'gemini-weekly', 'Gemini', 'weekly', 0.9, 2000)`,
		`INSERT INTO quota_cursors (account, bucket, at) VALUES ('a1', 'gemini-argon-wtu-weekly', 1000), ('a1', 'gemini-weekly', 1000)`,
		`INSERT INTO key_quota (key_hash, account, account_name, grp, used) VALUES ('h1', 'a1', 'pro', 'argon', 0.2), ('h1', 'a1', 'pro', 'gemini', 0.1)`,
		`INSERT INTO requests (at, key_hash, key_name, account, account_name, model, status, input, output, quota_group, quota_used) VALUES (1000, 'h1', 'both', 'a1', 'pro', 'gemini-4-argon', 'ok', 10, 5, 'argon', 0.2)`,
		`INSERT INTO settings (name, value) VALUES ('settings', '{"warmup_models":{"gemini":"gemini-3.8-flash","argon":"gemini-4-argon"}}')`,
	} {
		if _, err := st.db.Exec(stmt); err != nil {
			t.Fatalf("%s: %v", stmt, err)
		}
	}
	if err := st.Close(); err != nil {
		t.Fatal(err)
	}

	st, err = Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	keys, err := st.Keys(ctx)
	if err != nil || len(keys) != 2 || len(keys[0].Limits) != 1 || keys[0].Limits["gemini"] != 5 || len(keys[1].Limits) != 0 {
		t.Fatalf("migrated keys = %+v, %v", keys, err)
	}
	spends, err := st.KeySpends(ctx, "")
	if err != nil || len(spends) != 2 {
		t.Fatalf("migrated spends = %+v, %v", spends, err)
	}
	gotSpend := map[string]float64{}
	for _, s := range spends {
		if s.Group != "gemini" {
			t.Fatalf("unexpected spend group: %+v", s)
		}
		gotSpend[s.KeyHash] = s.CostUSD
	}
	if gotSpend["h1"] != 3.75 || gotSpend["h2"] != 0.75 {
		t.Fatalf("folded spend = %+v", gotSpend)
	}
	samples, err := st.LatestQuotaSamples(ctx, "a1")
	if err != nil || len(samples) != 1 || samples[0].Bucket != "gemini-weekly" {
		t.Fatalf("migrated quota samples = %+v, %v", samples, err)
	}
	if _, err := st.QuotaCursor(ctx, "a1", "gemini-argon-wtu-weekly"); !errors.Is(err, ErrNotFound) {
		t.Fatalf("argon cursor still present: %v", err)
	}
	quotas, err := st.KeyQuotas(ctx, "h1")
	if err != nil || len(quotas) != 1 || quotas[0].Group != "gemini" || quotas[0].Used != 0.1 {
		t.Fatalf("migrated key_quota = %+v, %v", quotas, err)
	}
	reqs, err := st.Requests(ctx, RequestFilter{}, 0, 10)
	if err != nil || len(reqs) != 1 || reqs[0].QuotaGroup != "gemini" || reqs[0].QuotaUsed != nil || reqs[0].QuotaSkip != SkipNoBucket {
		t.Fatalf("migrated requests = %+v, %v", reqs, err)
	}
	var saved struct {
		WarmupModels map[string]string `json:"warmup_models"`
	}
	if found, err := st.Setting(ctx, "settings", &saved); err != nil || !found || len(saved.WarmupModels) != 1 || saved.WarmupModels["gemini"] != "gemini-3.8-flash" {
		t.Fatalf("migrated settings = %+v (found=%v), %v", saved, found, err)
	}
}

func TestResetKeyUsage(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	now := time.Now().Truncate(time.Second)

	if err := st.AddAccount(ctx, Account{ID: "a1", Name: "main", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddKey(ctx, Key{Hash: "h1", Name: "alice", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddKey(ctx, Key{Hash: "h2", Name: "bob", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}

	if err := st.ResetKeyUsage(ctx, "missing", KeyUsageReset{}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("ResetKeyUsage(missing) = %v, want ErrNotFound", err)
	}

	costG, costC, costBob := 1.25, 2.50, 0.75
	for _, r := range []Request{
		{At: now, KeyHash: "h1", KeyName: "alice", Account: "a1", AccountName: "main", QuotaGroup: "gemini", Model: "gemini-3.8-flash", Status: StatusOK, Input: 100, Output: 20, CostUSD: &costG},
		{At: now.Add(time.Second), KeyHash: "h1", KeyName: "alice", Account: "a1", AccountName: "main", QuotaGroup: "claude-gpt", Model: "claude-sonnet-4-6", Status: StatusOK, Input: 200, Output: 40, CostUSD: &costC},
		{At: now.Add(2 * time.Second), KeyHash: "h2", KeyName: "bob", Account: "a1", AccountName: "main", QuotaGroup: "gemini", Model: "gemini-3.8-flash", Status: StatusOK, Input: 50, Output: 10, CostUSD: &costBob},
	} {
		if err := st.AddRequest(ctx, r); err != nil {
			t.Fatal(err)
		}
	}
	reqs, err := st.Requests(ctx, RequestFilter{}, 0, 10)
	if err != nil || len(reqs) != 3 {
		t.Fatalf("requests = %d, %v", len(reqs), err)
	}
	// reqs are newest-first: [2]=h1 gemini, [1]=h1 claude-gpt, [0]=h2 gemini
	if err := st.AttributeQuota(ctx, "a1", "gemini-weekly", now.Add(time.Minute), map[int64]float64{reqs[2].ID: 0.12, reqs[0].ID: 0.05}); err != nil {
		t.Fatal(err)
	}
	if err := st.AttributeQuota(ctx, "a1", "3p-weekly", now.Add(time.Minute), map[int64]float64{reqs[1].ID: 0.25}); err != nil {
		t.Fatal(err)
	}

	// 1. Per-group spend-only reset clears only h1's gemini spend.
	if err := st.ResetKeyUsage(ctx, "h1", KeyUsageReset{Group: "gemini"}); err != nil {
		t.Fatal(err)
	}
	if spends, err := st.KeySpends(ctx, "h1"); err != nil || !reflect.DeepEqual(spends, []KeySpend{{KeyHash: "h1", Group: "claude-gpt", CostUSD: 2.50}}) {
		t.Fatalf("h1 spends after gemini reset = %+v, %v", spends, err)
	}
	if spends, err := st.KeySpends(ctx, "h2"); err != nil || len(spends) != 1 || spends[0].CostUSD != 0.75 {
		t.Fatalf("h2 spends touched = %+v, %v", spends, err)
	}
	if quotas, err := st.KeyQuotas(ctx, "h1"); err != nil || len(quotas) != 2 {
		t.Fatalf("h1 quotas should stay intact: %+v, %v", quotas, err)
	}
	if totals, err := st.KeyTotals(ctx, "h1"); err != nil || len(totals) != 2 {
		t.Fatalf("h1 totals should stay intact: %+v, %v", totals, err)
	}

	// 2. Add unsettled pre-reset requests in both groups, then reset gemini
	// with IncludeStats: pre-reset gemini must not re-enter key_quota when
	// attributed later, while pre-reset claude-gpt and post-reset gemini do.
	costPending := 0.50
	if err := st.AddRequest(ctx, Request{At: now.Add(2 * time.Minute), KeyHash: "h1", KeyName: "alice", Account: "a1", AccountName: "main", QuotaGroup: "gemini", Model: "gemini-3.8-flash", Status: StatusOK, Input: 10, Output: 5, CostUSD: &costPending}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddRequest(ctx, Request{At: now.Add(2*time.Minute + time.Second), KeyHash: "h1", KeyName: "alice", Account: "a1", AccountName: "main", QuotaGroup: "claude-gpt", Model: "claude-sonnet-4-6", Status: StatusOK, Input: 10, Output: 5, CostUSD: &costPending}); err != nil {
		t.Fatal(err)
	}
	beforeReqs, err := st.Requests(ctx, RequestFilter{KeyHash: "h1"}, 0, 10)
	if err != nil || len(beforeReqs) != 4 {
		t.Fatalf("beforeReqs = %d, %v", len(beforeReqs), err)
	}
	preResetClaudeID, preResetGeminiID := beforeReqs[0].ID, beforeReqs[1].ID

	isGemini := func(model string) bool {
		return !strings.HasPrefix(model, "claude-") && !strings.HasPrefix(model, "gpt-oss-")
	}
	if err := st.ResetKeyUsage(ctx, "h1", KeyUsageReset{Group: "gemini", IncludeStats: true, MatchModel: isGemini}); err != nil {
		t.Fatal(err)
	}
	if totals, err := st.KeyTotals(ctx, "h1"); err != nil || len(totals) != 1 || totals[0].Model != "claude-sonnet-4-6" {
		t.Fatalf("h1 totals after gemini+stats reset = %+v, %v", totals, err)
	}
	if quotas, err := st.KeyQuotas(ctx, "h1"); err != nil || len(quotas) != 1 || quotas[0].Group != "claude-gpt" {
		t.Fatalf("h1 quotas after gemini+stats reset = %+v, %v", quotas, err)
	}

	// Post-reset gemini request, then attribute all three unsettled requests.
	if err := st.AddRequest(ctx, Request{At: now.Add(3 * time.Minute), KeyHash: "h1", KeyName: "alice", Account: "a1", AccountName: "main", QuotaGroup: "gemini", Model: "gemini-3.8-flash", Status: StatusOK, Input: 10, Output: 5, CostUSD: &costPending}); err != nil {
		t.Fatal(err)
	}
	afterReqs, err := st.Requests(ctx, RequestFilter{KeyHash: "h1"}, 0, 1)
	if err != nil || len(afterReqs) != 1 {
		t.Fatalf("afterReqs = %d, %v", len(afterReqs), err)
	}
	postResetGeminiID := afterReqs[0].ID

	if err := st.AttributeQuota(ctx, "a1", "gemini-weekly", now.Add(10*time.Minute), map[int64]float64{preResetGeminiID: 0.30, postResetGeminiID: 0.04}); err != nil {
		t.Fatal(err)
	}
	if err := st.AttributeQuota(ctx, "a1", "3p-weekly", now.Add(10*time.Minute), map[int64]float64{preResetClaudeID: 0.10}); err != nil {
		t.Fatal(err)
	}
	// Pre-reset gemini request still keeps its quota_used on requests table,
	// while key_quota only counts the post-reset gemini share (0.04) and both
	// claude-gpt shares (0.25 + 0.10 = 0.35).
	allH1Reqs, err := st.Requests(ctx, RequestFilter{KeyHash: "h1"}, 0, 10)
	if err != nil || len(allH1Reqs) != 5 {
		t.Fatalf("h1 request history lost: %d, %v", len(allH1Reqs), err)
	}
	for _, r := range allH1Reqs {
		if r.ID == preResetGeminiID && (r.QuotaUsed == nil || *r.QuotaUsed != 0.30) {
			t.Fatalf("pre-reset request quota_used = %v, want 0.30", r.QuotaUsed)
		}
	}
	wantQuotas := []KeyQuota{
		{KeyHash: "h1", Account: "a1", AccountName: "main", Group: "claude-gpt", Used: 0.35},
		{KeyHash: "h1", Account: "a1", AccountName: "main", Group: "gemini", Used: 0.04},
	}
	if quotas, err := st.KeyQuotas(ctx, "h1"); err != nil || !reflect.DeepEqual(quotas, wantQuotas) {
		t.Fatalf("h1 quotas after attribution = %+v, %v; want %+v", quotas, err, wantQuotas)
	}

	// 3. Full reset without stats clears all spend but keeps quota & totals.
	if err := st.ResetKeyUsage(ctx, "h1", KeyUsageReset{}); err != nil {
		t.Fatal(err)
	}
	if spends, err := st.KeySpends(ctx, "h1"); err != nil || len(spends) != 0 {
		t.Fatalf("h1 spends after full reset = %+v, %v", spends, err)
	}
	if quotas, err := st.KeyQuotas(ctx, "h1"); err != nil || len(quotas) != 2 {
		t.Fatalf("h1 quotas after spend-only full reset = %+v, %v", quotas, err)
	}
	if totals, err := st.KeyTotals(ctx, "h1"); err != nil || len(totals) != 2 {
		t.Fatalf("h1 totals after spend-only full reset = %+v, %v", totals, err)
	}

	// 4. Full reset with stats clears quota & totals too, leaving h2 and history.
	if err := st.AddRequest(ctx, Request{At: now.Add(11 * time.Minute), KeyHash: "h1", KeyName: "alice", Account: "a1", AccountName: "main", QuotaGroup: "claude-gpt", Model: "claude-sonnet-4-6", Status: StatusOK, Input: 10, Output: 5, CostUSD: &costPending}); err != nil {
		t.Fatal(err)
	}
	pendingAll, err := st.Requests(ctx, RequestFilter{KeyHash: "h1"}, 0, 1)
	if err != nil || len(pendingAll) != 1 {
		t.Fatalf("pendingAll = %d, %v", len(pendingAll), err)
	}
	if err := st.ResetKeyUsage(ctx, "h1", KeyUsageReset{IncludeStats: true}); err != nil {
		t.Fatal(err)
	}
	if err := st.AttributeQuota(ctx, "a1", "3p-weekly", now.Add(20*time.Minute), map[int64]float64{pendingAll[0].ID: 0.20}); err != nil {
		t.Fatal(err)
	}
	if spends, err := st.KeySpends(ctx, "h1"); err != nil || len(spends) != 0 {
		t.Fatalf("h1 spends after full+stats reset = %+v, %v", spends, err)
	}
	if quotas, err := st.KeyQuotas(ctx, "h1"); err != nil || len(quotas) != 0 {
		t.Fatalf("h1 quotas after full+stats reset = %+v, %v", quotas, err)
	}
	if totals, err := st.KeyTotals(ctx, "h1"); err != nil || len(totals) != 0 {
		t.Fatalf("h1 totals after full+stats reset = %+v, %v", totals, err)
	}
	if quotas, err := st.KeyQuotas(ctx, "h2"); err != nil || len(quotas) != 1 || quotas[0].Used != 0.05 {
		t.Fatalf("h2 quotas touched = %+v, %v", quotas, err)
	}
}

func TestRenameKey(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()

	now := time.Now().UTC().Truncate(time.Millisecond)
	if err := st.AddKey(ctx, Key{Hash: "h1", Name: "alice", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddKey(ctx, Key{Hash: "h2", Name: "bob", CreatedAt: now}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddRequest(ctx, Request{At: now, KeyHash: "h1", KeyName: "alice", Account: "a1", AccountName: "main", QuotaGroup: "gemini", Model: "m", Status: StatusOK, Input: 10, Output: 5}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddRequest(ctx, Request{At: now.Add(time.Second), KeyHash: SystemKeyWarmup, KeyName: "warmup", Account: "a1", AccountName: "main", QuotaGroup: "gemini", Model: "m", Status: StatusOK, Input: 5, Output: 2}); err != nil {
		t.Fatal(err)
	}
	reqs, err := st.Requests(ctx, RequestFilter{KeyHash: "h1"}, 0, 10)
	if err != nil || len(reqs) != 1 {
		t.Fatalf("requests = %+v, %v", reqs, err)
	}
	if err := st.AttributeQuota(ctx, "a1", "gemini-weekly", now.Add(time.Minute), map[int64]float64{reqs[0].ID: 0.2}); err != nil {
		t.Fatal(err)
	}
	if err := st.FlagPrompt(ctx, FlaggedPrompt{Fingerprint: "fp1", Text: "p", LastAt: now, Until: now.Add(time.Hour), KeyHash: "h1", KeyName: "alice", Account: "a1", AccountName: "main", Model: "m"}); err != nil {
		t.Fatal(err)
	}

	if _, err := st.UpdateKey(ctx, "h1", KeyUpdate{Name: "bob"}); !errors.Is(err, ErrExists) {
		t.Fatalf("duplicate name = %v, want ErrExists", err)
	}
	if _, err := st.UpdateKey(ctx, "missing", KeyUpdate{Name: "next"}); !errors.Is(err, ErrNotFound) {
		t.Fatalf("missing hash = %v, want ErrNotFound", err)
	}

	oldName, err := st.UpdateKey(ctx, "h1", KeyUpdate{Name: "Alice Dev", Note: "renamed"})
	if err != nil || oldName != "alice" {
		t.Fatalf("rename = %q, %v; want alice, nil", oldName, err)
	}

	// An in-flight request or risk flag finishing after the rename with the old
	// name must store the live name from api_keys.
	if err := st.AddRequest(ctx, Request{At: now.Add(2 * time.Second), KeyHash: "h1", KeyName: "alice", Account: "a1", AccountName: "main", QuotaGroup: "gemini", Model: "m", Status: StatusOK, Input: 20, Output: 10}); err != nil {
		t.Fatal(err)
	}
	if err := st.FlagPrompt(ctx, FlaggedPrompt{Fingerprint: "fp2", Text: "p2", LastAt: now.Add(2 * time.Second), Until: now.Add(time.Hour), KeyHash: "h1", KeyName: "alice", Account: "a1", AccountName: "main", Model: "m"}); err != nil {
		t.Fatal(err)
	}

	// Revoking and deleting the key afterwards must keep the renamed display
	// name on every historical table and aggregation, leaving system keys alone.
	if err := st.RevokeKey(ctx, "h1", now.Add(3*time.Second)); err != nil {
		t.Fatal(err)
	}
	deletedName, err := st.DeleteKey(ctx, "h1")
	if err != nil || deletedName != "Alice Dev" {
		t.Fatalf("DeleteKey = %q, %v; want Alice Dev, nil", deletedName, err)
	}

	reqs, err = st.Requests(ctx, RequestFilter{KeyHash: "h1"}, 0, 10)
	if err != nil || len(reqs) != 2 || reqs[0].KeyName != "Alice Dev" || reqs[1].KeyName != "Alice Dev" {
		t.Fatalf("requests after rename+delete = %+v, %v", reqs, err)
	}
	byKey, err := st.Summarize(ctx, RequestFilter{}, ByKey, 0)
	if err != nil || len(byKey) != 2 {
		t.Fatalf("Summarize ByKey = %+v, %v", byKey, err)
	}
	namesByKey := map[string]string{}
	for _, s := range byKey {
		namesByKey[s.Group] = s.KeyName
	}
	if namesByKey["h1"] != "Alice Dev" || namesByKey[SystemKeyWarmup] != "warmup" {
		t.Fatalf("Summarize ByKey names = %+v", namesByKey)
	}
	byDayKey, err := st.Summarize(ctx, RequestFilter{KeyHash: "h1"}, ByDayKey, 0)
	if err != nil || len(byDayKey) != 1 || byDayKey[0].KeyName != "Alice Dev" {
		t.Fatalf("Summarize ByDayKey = %+v, %v", byDayKey, err)
	}
	filterKeys, err := st.RequestKeys(ctx, now.Add(-time.Minute))
	if err != nil || !reflect.DeepEqual(filterKeys, []RequestKey{{Hash: "h1", Name: "Alice Dev"}, {Hash: SystemKeyWarmup, Name: "warmup"}}) {
		t.Fatalf("RequestKeys = %+v, %v", filterKeys, err)
	}
	quotaUses, err := st.QuotaUses(ctx, RequestFilter{KeyHash: "h1"})
	if err != nil || len(quotaUses) != 1 || quotaUses[0].KeyName != "Alice Dev" {
		t.Fatalf("QuotaUses = %+v, %v", quotaUses, err)
	}
	flagged, err := st.FlaggedPrompts(ctx)
	if err != nil || len(flagged) != 2 || flagged[0].KeyName != "Alice Dev" || flagged[1].KeyName != "Alice Dev" {
		t.Fatalf("FlaggedPrompts after rename+delete = %+v, %v", flagged, err)
	}
	gotFP, err := st.FlaggedPrompt(ctx, "fp1")
	if err != nil || gotFP.KeyName != "Alice Dev" {
		t.Fatalf("FlaggedPrompt = %+v, %v", gotFP, err)
	}
}

func TestSummarizeByHour(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()

	cost1, cost2, cost3 := 1.0, 2.5, 0.75
	base := time.Date(2026, 11, 25, 22, 15, 0, 0, time.UTC)
	for _, r := range []Request{
		{At: base, KeyHash: "h1", KeyName: "alice", Status: StatusOK, Input: 100, Output: 20, CostUSD: &cost1},
		{At: base.Add(30 * time.Minute), KeyHash: "h1", KeyName: "alice", Status: StatusOK, Input: 50, Output: 10, CostUSD: &cost2},
		{At: base.Add(40 * time.Minute), KeyHash: "h2", KeyName: "bob", Status: StatusOK, Input: 10, Output: 5, CostUSD: &cost3},
		{At: base.Add(2 * time.Hour), KeyHash: "h1", KeyName: "alice", Status: StatusOK, Input: 30, Output: 6, CostUSD: &cost1},
	} {
		if err := st.AddRequest(ctx, r); err != nil {
			t.Fatal(err)
		}
	}

	// UTC: 22:15, 22:45, 22:55 land in 2026-11-25 22:00; 00:15 next day lands in 2026-11-26 00:00.
	byHourUTC, err := st.Summarize(ctx, RequestFilter{}, ByHour, 0)
	if err != nil {
		t.Fatal(err)
	}
	wantHourUTC := []Summary{
		{Group: "2026-11-25 22:00", Requests: 3, Input: 160, Output: 35, CostUSD: 4.25},
		{Group: "2026-11-26 00:00", Requests: 1, Input: 30, Output: 6, CostUSD: 1.0},
	}
	if !reflect.DeepEqual(byHourUTC, wantHourUTC) {
		t.Fatalf("Summarize(ByHour, UTC) = %+v, want %+v", byHourUTC, wantHourUTC)
	}

	// Negative offset (-5h): 22:15 UTC = 17:15, 00:15 UTC = 19:15 (same local day).
	byHourKeyEST, err := st.Summarize(ctx, RequestFilter{}, ByHourKey, -5*time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	wantHourKeyEST := []Summary{
		{Group: "2026-11-25 17:00\x1fh1", KeyName: "alice", Requests: 2, Input: 150, Output: 30, CostUSD: 3.5},
		{Group: "2026-11-25 17:00\x1fh2", KeyName: "bob", Requests: 1, Input: 10, Output: 5, CostUSD: 0.75},
		{Group: "2026-11-25 19:00\x1fh1", KeyName: "alice", Requests: 1, Input: 30, Output: 6, CostUSD: 1.0},
	}
	if !reflect.DeepEqual(byHourKeyEST, wantHourKeyEST) {
		t.Fatalf("Summarize(ByHourKey, -5h) = %+v, want %+v", byHourKeyEST, wantHourKeyEST)
	}

	// Fractional-hour offset (+5h30m): 22:15 UTC -> 03:45 next day (03:00 bucket),
	// while 22:45 UTC -> 04:15 next day (04:00 bucket).
	byHourIST, err := st.Summarize(ctx, RequestFilter{}, ByHour, 5*time.Hour+30*time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	wantHourIST := []Summary{
		{Group: "2026-11-26 03:00", Requests: 1, Input: 100, Output: 20, CostUSD: 1.0},
		{Group: "2026-11-26 04:00", Requests: 2, Input: 60, Output: 15, CostUSD: 3.25},
		{Group: "2026-11-26 05:00", Requests: 1, Input: 30, Output: 6, CostUSD: 1.0},
	}
	if !reflect.DeepEqual(byHourIST, wantHourIST) {
		t.Fatalf("Summarize(ByHour, +5h30m) = %+v, want %+v", byHourIST, wantHourIST)
	}

	earliestAll, err := st.EarliestRequest(ctx, RequestFilter{})
	if err != nil || !earliestAll.Equal(base) {
		t.Fatalf("EarliestRequest(all) = %v, %v; want %v", earliestAll, err, base)
	}
	earliestBob, err := st.EarliestRequest(ctx, RequestFilter{KeyHash: "h2"})
	if err != nil || !earliestBob.Equal(base.Add(40*time.Minute)) {
		t.Fatalf("EarliestRequest(h2) = %v, %v; want %v", earliestBob, err, base.Add(40*time.Minute))
	}
	earliestNone, err := st.EarliestRequest(ctx, RequestFilter{KeyHash: "missing"})
	if err != nil || !earliestNone.IsZero() {
		t.Fatalf("EarliestRequest(missing) = %v, %v; want zero", earliestNone, err)
	}
}

func TestKeyRiskHitsAndBan(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	t0 := time.Date(2026, 12, 4, 12, 0, 0, 0, time.UTC)
	if err := st.AddKey(ctx, Key{Hash: "h1", Name: "alice", CreatedAt: t0}); err != nil {
		t.Fatal(err)
	}

	// Threshold 0, unknown keys, and unbanned EnableKey are no-ops / ErrNotFound.
	if banned, _, err := st.RecordKeyRiskHit(ctx, "h1", 0, t0, time.Hour); err != nil || banned {
		t.Fatalf("threshold 0 = %v, %v", banned, err)
	}
	if banned, _, err := st.RecordKeyRiskHit(ctx, "system:test", 1, t0, time.Hour); err != nil || banned {
		t.Fatalf("unknown key = %v, %v", banned, err)
	}
	if err := st.EnableKey(ctx, "h1", t0); !errors.Is(err, ErrNotFound) {
		t.Fatalf("EnableKey on unbanned key = %v, want ErrNotFound", err)
	}

	// Hit 1 of 2 records RiskHits=1 without banning.
	if banned, _, err := st.RecordKeyRiskHit(ctx, "h1", 2, t0, 24*time.Hour); err != nil || banned {
		t.Fatalf("hit 1 = %v, %v", banned, err)
	}
	keys, err := st.Keys(ctx)
	if err != nil || keys[0].RiskHits != 1 || keys[0].Banned(t0) {
		t.Fatalf("after hit 1 = %+v, %v", keys, err)
	}

	// Hit 2 of 2 triggers a 24h temporary ban and resets RiskHits to 0.
	banned, until, err := st.RecordKeyRiskHit(ctx, "h1", 2, t0.Add(time.Minute), 24*time.Hour)
	if err != nil || !banned || !until.Equal(t0.Add(time.Minute+24*time.Hour)) {
		t.Fatalf("hit 2 = %v, %v, %v", banned, until, err)
	}
	keys, _ = st.Keys(ctx)
	if keys[0].RiskHits != 0 || !keys[0].Banned(t0.Add(time.Hour)) || keys[0].Banned(until) {
		t.Fatalf("during/after temporary ban = %+v", keys[0])
	}

	// Once the temporary ban expires, hits start fresh from 0; EnableKey on an expired ban is ErrNotFound.
	if err := st.EnableKey(ctx, "h1", until); !errors.Is(err, ErrNotFound) {
		t.Fatalf("EnableKey after expiry = %v, want ErrNotFound", err)
	}
	if banned, _, err := st.RecordKeyRiskHit(ctx, "h1", 2, until.Add(time.Second), 0); err != nil || banned {
		t.Fatalf("first hit after expiry = %v, %v", banned, err)
	}
	keys, _ = st.Keys(ctx)
	if keys[0].RiskHits != 1 || !keys[0].BannedAt.IsZero() || !keys[0].BannedUntil.IsZero() {
		t.Fatalf("after first post-expiry hit = %+v", keys[0])
	}

	// Manual ban (duration <= 0) stays active indefinitely until EnableKey.
	banned, until, err = st.RecordKeyRiskHit(ctx, "h1", 2, until.Add(2*time.Second), 0)
	if err != nil || !banned || !until.IsZero() {
		t.Fatalf("manual ban = %v, %v, %v", banned, until, err)
	}
	keys, _ = st.Keys(ctx)
	if !keys[0].Banned(t0.Add(365 * 24 * time.Hour)) {
		t.Fatalf("manual ban should not expire: %+v", keys[0])
	}
	if err := st.EnableKey(ctx, "h1", t0.Add(2*time.Hour)); err != nil {
		t.Fatalf("EnableKey = %v", err)
	}
	keys, _ = st.Keys(ctx)
	if keys[0].Banned(t0.Add(2*time.Hour)) || keys[0].RiskHits != 0 || !keys[0].BannedAt.IsZero() {
		t.Fatalf("after EnableKey = %+v", keys[0])
	}

	// RevokeKey clears any active ban so restoring returns a clean key.
	if banned, _, err := st.RecordKeyRiskHit(ctx, "h1", 1, t0.Add(3*time.Hour), 0); err != nil || !banned {
		t.Fatalf("re-ban = %v, %v", banned, err)
	}
	if err := st.RevokeKey(ctx, "h1", t0.Add(4*time.Hour)); err != nil {
		t.Fatal(err)
	}
	if err := st.RestoreKey(ctx, "h1"); err != nil {
		t.Fatal(err)
	}
	keys, _ = st.Keys(ctx)
	if keys[0].Banned(t0.Add(4*time.Hour)) || keys[0].RiskHits != 0 {
		t.Fatalf("after revoke+restore = %+v", keys[0])
	}
}

func TestSerialToolCallsFoldAndCountOnce(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()
	t0 := time.Date(2026, 12, 20, 10, 0, 0, 0, time.UTC)
	cost1, cost2 := 0.12, 0.08

	// Normal order: R1 (origin) -> interleaved bob request -> R2, R3 (0-token serial) -> R4 (final stop).
	for _, r := range []Request{
		{At: t0, KeyHash: "h-alice", KeyName: "alice", Account: "a1", Model: "m1", Mode: "fresh", Status: StatusOK, Finish: "tool_calls", Input: 100, Output: 20, CostUSD: &cost1, QuotaGroup: "gemini", CallToken: "tok-origin", Session: "s1"},
		{At: t0.Add(time.Second), KeyHash: "h-bob", KeyName: "bob", Account: "a1", Model: "m1", Mode: "fresh", Status: StatusOK, Finish: "stop", Input: 50, Output: 10, QuotaGroup: "gemini", CallToken: "tok-bob", Session: "s2"},
		{At: t0.Add(2 * time.Second), KeyHash: "h-alice", KeyName: "alice", Account: "a1", Model: "m1", Mode: "continue", Anchor: "ok", Status: StatusOK, Finish: "tool_calls", QuotaGroup: "gemini", CallToken: "tok-s1", ParentToken: "tok-origin", Session: "s1"},
		{At: t0.Add(3 * time.Second), KeyHash: "h-alice", KeyName: "alice", Account: "a1", Model: "m1", Mode: "continue", Anchor: "stale", Status: StatusOK, Finish: "tool_calls", QuotaGroup: "gemini", CallToken: "tok-s2", ParentToken: "tok-origin", Session: "s1"},
		{At: t0.Add(4 * time.Second), KeyHash: "h-alice", KeyName: "alice", Account: "a1", Model: "m1", Mode: "continue", Anchor: "ok", Status: StatusOK, Finish: "stop", Input: 140, Output: 30, CostUSD: &cost2, QuotaGroup: "gemini", CallToken: "tok-done", Session: "s1"},
	} {
		if err := st.AddRequest(ctx, r); err != nil {
			t.Fatal(err)
		}
	}

	// Out-of-order commit race: child inserted slightly before parent.
	if err := st.AddRequest(ctx, Request{
		At: t0.Add(6 * time.Second), KeyHash: "h-alice", KeyName: "alice", Account: "a1", Model: "m1",
		Mode: "continue", Status: StatusOK, Finish: "tool_calls", QuotaGroup: "gemini",
		CallToken: "tok-race-child", ParentToken: "tok-race-parent", Session: "s3",
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddRequest(ctx, Request{
		At: t0.Add(5 * time.Second), KeyHash: "h-alice", KeyName: "alice", Account: "a1", Model: "m1",
		Mode: "fresh", Status: StatusOK, Finish: "tool_calls", Input: 80, Output: 15, QuotaGroup: "gemini",
		CallToken: "tok-race-parent", Session: "s3",
	}); err != nil {
		t.Fatal(err)
	}

	// Top-level pagination returns only the 3 alice origin/final calls, newest first.
	page1, err := st.Requests(ctx, RequestFilter{KeyHash: "h-alice"}, 0, 2)
	if err != nil || len(page1) != 2 {
		t.Fatalf("page1 = %+v, %v; want 2 top-level rows", page1, err)
	}
	if page1[0].CallToken != "tok-race-parent" || len(page1[0].Serial) != 1 || page1[0].Serial[0].CallToken != "tok-race-child" {
		t.Fatalf("race parent row = %+v", page1[0])
	}
	if page1[1].CallToken != "tok-done" || len(page1[1].Serial) != 0 {
		t.Fatalf("done row = %+v", page1[1])
	}

	page2, err := st.Requests(ctx, RequestFilter{KeyHash: "h-alice"}, page1[len(page1)-1].ID, 2)
	if err != nil || len(page2) != 1 {
		t.Fatalf("page2 = %+v, %v; want 1 top-level row", page2, err)
	}
	origin := page2[0]
	if origin.CallToken != "tok-origin" || len(origin.Serial) != 2 {
		t.Fatalf("origin row = %+v; want 2 serial children", origin)
	}
	if origin.Serial[0].CallToken != "tok-s1" || origin.Serial[0].Anchor != "ok" ||
		origin.Serial[1].CallToken != "tok-s2" || origin.Serial[1].Anchor != "stale" {
		t.Fatalf("serial children order = %+v; want chronological [tok-s1, tok-s2]", origin.Serial)
	}

	// Summarize and KeyTotals count each serial batch once (3 top-level calls for alice, not 6).
	sums, err := st.Summarize(ctx, RequestFilter{KeyHash: "h-alice"}, ByKey, 0)
	if err != nil || len(sums) != 1 || sums[0].Requests != 3 || sums[0].Input != 320 || sums[0].Output != 65 {
		t.Fatalf("Summarize(alice) = %+v, %v; want 3 requests, 320 in, 65 out", sums, err)
	}
	totals, err := st.KeyTotals(ctx, "h-alice")
	wantTotals := []KeyTotal{{KeyHash: "h-alice", Model: "m1", Requests: 3, Input: 320, Output: 65}}
	if err != nil || !reflect.DeepEqual(totals, wantTotals) {
		t.Fatalf("KeyTotals(alice) = %+v, %v; want %+v", totals, err, wantTotals)
	}

	// Pruning past t0+1.5s deletes R1 (t0) and cleans up its children R2 (t0+2s) and R3 (t0+3s).
	if err := st.Prune(ctx, t0.Add(1500*time.Millisecond)); err != nil {
		t.Fatal(err)
	}
	var rawLeft int
	if err := st.db.QueryRow(`SELECT COUNT(*) FROM requests WHERE key_hash = 'h-alice'`).Scan(&rawLeft); err != nil || rawLeft != 3 {
		t.Fatalf("raw alice rows after prune = %d, %v; want 3 (tok-done + tok-race-parent + tok-race-child)", rawLeft, err)
	}
}

func TestBackfillSerialParentsOnUpgrade(t *testing.T) {
	path := filepath.Join(t.TempDir(), "legacy.db")
	rawDB, err := sql.Open("sqlite", path)
	if err != nil {
		t.Fatal(err)
	}
	_, err = rawDB.Exec(`
		PRAGMA user_version = 1;
		CREATE TABLE requests (
			id            INTEGER PRIMARY KEY,
			at            INTEGER NOT NULL DEFAULT 0,
			key_hash      TEXT NOT NULL DEFAULT '',
			key_name      TEXT NOT NULL DEFAULT '',
			account       TEXT NOT NULL DEFAULT '',
			account_name  TEXT NOT NULL DEFAULT '',
			model         TEXT NOT NULL DEFAULT '',
			slug          TEXT NOT NULL DEFAULT '',
			effort        TEXT NOT NULL DEFAULT '',
			api           TEXT NOT NULL DEFAULT '',
			stream        INTEGER NOT NULL DEFAULT 0,
			anchor        TEXT NOT NULL DEFAULT '',
			mode          TEXT NOT NULL DEFAULT '',
			replay_reason TEXT NOT NULL DEFAULT '',
			status        TEXT NOT NULL DEFAULT '',
			error         TEXT NOT NULL DEFAULT '',
			finish        TEXT NOT NULL DEFAULT '',
			duration_ms   INTEGER NOT NULL DEFAULT 0,
			ttft_ms       INTEGER,
			input         INTEGER NOT NULL DEFAULT 0,
			cached        INTEGER NOT NULL DEFAULT 0,
			output        INTEGER NOT NULL DEFAULT 0,
			reasoning     INTEGER NOT NULL DEFAULT 0,
			cost_usd      REAL,
			quota_group   TEXT NOT NULL DEFAULT '',
			quota_used    REAL,
			quota_skip    TEXT NOT NULL DEFAULT '',
			call_token    TEXT NOT NULL DEFAULT '',
			session       TEXT NOT NULL DEFAULT ''
		);
		INSERT INTO requests (id, at, key_hash, account, model, mode, status, finish, input, output, session) VALUES
			(1, 1000, 'h1', 'a1', 'm1', 'fresh',    'ok',        'tool_calls', 100, 20, 'sess-1'),
			(2, 1100, 'h2', 'a1', 'm1', 'fresh',    'ok',        'stop',        50, 10, 'sess-2'),
			(3, 1200, 'h1', 'a1', 'm1', 'continue', 'ok',        'tool_calls',   0,  0, 'sess-1'),
			(4, 1300, 'h1', 'a1', 'm1', 'continue', 'ok',        'tool_calls',   0,  0, 'sess-1'),
			(5, 1400, 'h1', 'a1', 'm1', 'continue', 'cancelled', 'tool_calls',   0,  0, 'sess-1'),
			(6, 1500, 'h1', 'a1', 'm1', 'continue', 'ok',        'tool_calls',   0,  0, 'sess-1'),
			(7, 1600, 'h1', 'a1', 'm1', 'rewind',   'ok',        'tool_calls', 110, 25, 'sess-1'),
			(8, 1700, 'h1', 'a1', 'm1', 'continue', 'ok',        'tool_calls',   0,  0, 'sess-1'),
			(9, 1800, 'h1', 'a1', 'm1', 'continue', 'ok',        'stop',       150, 30, 'sess-1');
	`)
	rawDB.Close()
	if err != nil {
		t.Fatal(err)
	}

	st, err := Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()

	// For h1: row 1 folds [3, 4]; row 5 (cancelled) breaks the batch so row 6 stays top-level;
	// row 7 starts a new batch folding [8]; row 9 finishes with stop.
	rows, err := st.Requests(ctx, RequestFilter{KeyHash: "h1"}, 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	var topIDs []int64
	childrenByParent := map[int64][]int64{}
	for _, r := range rows {
		topIDs = append(topIDs, r.ID)
		for _, c := range r.Serial {
			childrenByParent[r.ID] = append(childrenByParent[r.ID], c.ID)
		}
	}
	wantTop := []int64{9, 7, 6, 5, 1}
	if !reflect.DeepEqual(topIDs, wantTop) {
		t.Fatalf("topIDs = %v, want %v", topIDs, wantTop)
	}
	if !reflect.DeepEqual(childrenByParent[1], []int64{3, 4}) || !reflect.DeepEqual(childrenByParent[7], []int64{8}) {
		t.Fatalf("childrenByParent = %v; want 1:[3 4], 7:[8]", childrenByParent)
	}
	sums, err := st.Summarize(ctx, RequestFilter{KeyHash: "h1"}, ByKey, 0)
	if err != nil || len(sums) != 1 || sums[0].Requests != 5 {
		t.Fatalf("Summarize(h1) after upgrade = %+v, %v; want 5 top-level requests", sums, err)
	}
}

func TestCriticalQueriesUseIndexesAndReadPoolDoesNotBlockOnWriteTx(t *testing.T) {
	st, err := Open(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()

	cases := []struct {
		name      string
		query     string
		args      []any
		wantIndex string
	}{
		{
			name:      "AddRequest parent lookup",
			query:     `SELECT id FROM requests WHERE call_token != '' AND call_token = ? ORDER BY id DESC LIMIT 1`,
			args:      []any{"tok"},
			wantIndex: "requests_call_token",
		},
		{
			name:      "AddRequest pending parent update",
			query:     `UPDATE requests SET parent_id = ? WHERE parent_token != '' AND parent_token = ? AND parent_id = 0`,
			args:      []any{1, "tok"},
			wantIndex: "requests_pending_parent",
		},
		{
			name:      "Requests serial children",
			query:     `SELECT id FROM requests WHERE parent_id != 0 AND parent_id IN (?, ?) ORDER BY id ASC`,
			args:      []any{1, 2},
			wantIndex: "requests_parent",
		},
		{
			name:      "AccountGroupUsage time-bounded",
			query:     `SELECT model, COUNT(*) FROM requests WHERE account = ? AND quota_group = ? AND at >= ? AND at + duration_ms >= ? AND input + output > 0 GROUP BY model`,
			args:      []any{"a", "g", int64(100), int64(200)},
			wantIndex: "requests_account_at (account=? AND quota_group=? AND at>?)",
		},
		{
			name:      "ExpirePendingQuota partial index",
			query:     `UPDATE requests SET quota_skip = ? WHERE quota_used IS NULL AND quota_skip = '' AND input + output > 0 AND at + duration_ms <= ?`,
			args:      []any{"failed", int64(100)},
			wantIndex: "requests_unsettled",
		},
		{
			name:      "HasUnsettledQuota partial index",
			query:     `SELECT EXISTS (SELECT 1 FROM requests WHERE account = ? AND quota_used IS NULL AND quota_skip = '' AND input + output > 0)`,
			args:      []any{"a"},
			wantIndex: "requests_unsettled",
		},
		{
			name:      "Prune quota_samples index",
			query:     `DELETE FROM quota_samples WHERE at < ?`,
			args:      []any{int64(100)},
			wantIndex: "quota_samples_at",
		},
		{
			name:      "Batch upstream counts covering index",
			query:     `SELECT call_token, COUNT(*) FROM upstream_calls WHERE call_token != '' AND call_token IN (?, ?) AND at >= ? GROUP BY call_token`,
			args:      []any{"t1", "t2", int64(100)},
			wantIndex: "COVERING INDEX upstream_calls_token_at",
		},
		{
			name:      "FilterValues time-bounded",
			query:     `SELECT key_hash, key_name, model, account, account_name FROM requests WHERE parent_id = 0 AND parent_token = '' AND at >= ?`,
			args:      []any{int64(100)},
			wantIndex: "requests_at (at>?)",
		},
	}
	for _, tc := range cases {
		rows, err := st.db.Query(`EXPLAIN QUERY PLAN `+tc.query, tc.args...)
		if err != nil {
			t.Fatalf("%s: %v", tc.name, err)
		}
		var plan strings.Builder
		for rows.Next() {
			var id, parent, notused int
			var detail string
			if err := rows.Scan(&id, &parent, &notused, &detail); err != nil {
				rows.Close()
				t.Fatal(err)
			}
			plan.WriteString(detail + "\n")
		}
		rows.Close()
		if !strings.Contains(plan.String(), tc.wantIndex) {
			t.Errorf("%s plan = %q, want %q", tc.name, plan.String(), tc.wantIndex)
		}
	}

	now := time.Now().Truncate(time.Second)
	tokenHash := []byte("0123456789abcdef0123456789abcdef")
	if err := st.AddAdminSession(ctx, AdminSession{
		TokenHash: tokenHash, PublicID: "p1", CSRF: "c1",
		CreatedAt: now, SeenAt: now, ExpiresAt: now.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}
	if err := st.AddRequest(ctx, Request{
		At: now, KeyHash: "h1", KeyName: "alice", Account: "a1", AccountName: "Main", Model: "m1", Status: StatusOK,
	}); err != nil {
		t.Fatal(err)
	}

	// Hold an active write lock on st.db and verify st.ro serves reads without waiting.
	tx, err := st.db.BeginTx(ctx, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `INSERT INTO audit (at, ip, action, detail) VALUES (1, '127.0.0.1', 'test', '')`); err != nil {
		t.Fatal(err)
	}

	readCtx, cancel := context.WithTimeout(ctx, 250*time.Millisecond)
	defer cancel()
	if _, err := st.AdminSession(readCtx, tokenHash); err != nil {
		t.Fatalf("AdminSession blocked or failed during active write tx: %v", err)
	}
	keys, models, accounts, err := st.FilterValues(readCtx, RequestFilter{Since: now.Add(-time.Minute)})
	if err != nil || len(keys) != 1 || len(models) != 1 || len(accounts) != 1 {
		t.Fatalf("FilterValues during write tx = (%v, %v, %v, %v)", keys, models, accounts, err)
	}
}
