package control

import (
	"context"
	"path/filepath"
	"reflect"
	"slices"
	"testing"
	"time"

	"agyrelay/internal/egress"
	"agyrelay/internal/store"
	"agyrelay/internal/sysprompt"
)

func TestLoadSettingsPrices(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "agyrelay.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	// Saved before cache_write existed, with a custom model at the index of
	// the claude-opus-5-5 default, plus one row that saved a 0 explicitly.
	stored := map[string]any{"prices": []map[string]any{
		{"model": "gemini-4-argon", "input": 2, "cached": 0.1, "output": 10},
		{"model": "claude-sonnet-5-5", "input": 2, "cached": 0.1, "output": 10},
		{"model": "test-model", "input": 1, "cached": 0.1, "output": 2},
		{"model": "claude-opus-5-5", "input": 4, "cached": 0.2, "cache_write": 0, "output": 20},
	}}
	if err := st.SetSetting(context.Background(), settingsKey, stored); err != nil {
		t.Fatal(err)
	}

	s, err := LoadSettings(context.Background(), st)
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]float64{}
	for _, p := range s.Prices {
		got[p.Model] = p.CacheWrite
	}
	want := map[string]float64{"gemini-4-argon": 0, "claude-sonnet-5-5": 2.5, "test-model": 0, "claude-opus-5-5": 0}
	if len(s.Prices) != len(want) {
		t.Fatalf("prices = %+v, want only the stored rows", s.Prices)
	}
	for model, w := range want {
		if got[model] != w {
			t.Errorf("%s cache_write = %v, want %v", model, got[model], w)
		}
	}
}

func TestLoadSettingsHarnessSignatures(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "agyrelay.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()

	s, err := LoadSettings(context.Background(), st)
	if err != nil {
		t.Fatal(err)
	}
	if len(s.HarnessSignatures) != len(sysprompt.DefaultSignatures) || !s.RefuseHarnessPrompts {
		t.Fatalf("refuse %v with %d signatures, want it on with the defaults", s.RefuseHarnessPrompts, len(s.HarnessSignatures))
	}

	// Stored false overrides the default.
	if err := st.SetSetting(context.Background(), settingsKey, map[string]any{"refuse_harness_prompts": false}); err != nil {
		t.Fatal(err)
	}
	if s, err = LoadSettings(context.Background(), st); err != nil || s.RefuseHarnessPrompts {
		t.Fatalf("stored refuse_harness_prompts = %v, %v, want false", s.RefuseHarnessPrompts, err)
	}

	// Stored signatures replace the defaults whole, including an empty list.
	for _, stored := range [][]sysprompt.Signature{{{Name: "Mine", Phrases: []string{"you are mine"}}}, {}} {
		if err := st.SetSetting(context.Background(), settingsKey, map[string]any{"harness_signatures": stored}); err != nil {
			t.Fatal(err)
		}
		s, err := LoadSettings(context.Background(), st)
		if err != nil {
			t.Fatal(err)
		}
		if !reflect.DeepEqual(s.HarnessSignatures, stored) {
			t.Fatalf("harness signatures = %+v, want %+v", s.HarnessSignatures, stored)
		}
	}

	// A stored row does not take the phrases of the default at its index.
	if err := st.SetSetting(context.Background(), settingsKey, map[string]any{"harness_signatures": []map[string]any{{"name": "Mine"}}}); err != nil {
		t.Fatal(err)
	}
	if s, err := LoadSettings(context.Background(), st); err == nil {
		t.Fatalf("a stored signature without phrases loaded as %+v", s.HarnessSignatures[0])
	}
}

func TestLoadSettingsInitializesMissingKeysInDB(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "agyrelay.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()

	// Fresh DB: LoadSettings initializes the settings row with defaults.
	s, err := LoadSettings(ctx, st)
	if err != nil {
		t.Fatal(err)
	}
	var stored map[string]any
	found, err := st.Setting(ctx, settingsKey, &stored)
	if err != nil || !found {
		t.Fatalf("fresh DB settings persisted = %v, %v", found, err)
	}
	if _, ok := stored["max_workers"]; !ok {
		t.Fatalf("stored settings missing max_workers: %+v", stored)
	}

	// Partial/older stored settings missing keys and having empty required
	// strings get backfilled and written back to SQLite on startup.
	if err := st.SetSetting(ctx, settingsKey, map[string]any{
		"allow_direct":       true,
		"session_idle_close": "",
		"park_ttl":           "",
	}); err != nil {
		t.Fatal(err)
	}
	s, err = LoadSettings(ctx, st)
	if err != nil {
		t.Fatal(err)
	}
	if !s.AllowDirect || s.SessionIdleClose != DefaultSettings().SessionIdleClose || s.ParkTTL != "5m" || s.ParkTTLDuration() != 5*time.Minute || s.TurnsPerAccount != DefaultSettings().TurnsPerAccount {
		t.Fatalf("loaded settings = %+v", s)
	}
	// Risk control is on, keeping prompts for 30 days and suspending keys for 24h after 2 hits, unless stored otherwise.
	if !s.RiskControl || s.FlaggedPromptRetentionDays != 30 || s.RiskBanThreshold != 2 || s.RiskBanDuration != "24h" {
		t.Fatalf("risk control = %+v, want defaults (on, 30d, 2 hits, 24h)", s)
	}
	// Stored 0 threshold and empty duration (suspend until manually enabled) are preserved, not overwritten by defaults.
	if err := st.SetSetting(ctx, settingsKey, map[string]any{"risk_control": false, "flagged_prompt_retention_days": 7, "risk_ban_threshold": 0, "risk_ban_duration": ""}); err != nil {
		t.Fatal(err)
	}
	if s, err = LoadSettings(ctx, st); err != nil || s.RiskControl || s.FlaggedPromptRetentionDays != 7 || s.RiskBanThreshold != 0 || s.RiskBanDuration != "" {
		t.Fatalf("stored risk control = %+v, %v, want off with 7 days, threshold 0, empty duration", s, err)
	}
	bad := DefaultSettings()
	bad.FlaggedPromptRetentionDays = 0
	if err := bad.validate(); err == nil {
		t.Fatal("zero days of flagged prompt retention passed")
	}
	for _, fn := range []func(*Settings){
		func(s *Settings) { s.RiskBanThreshold = -1 },
		func(s *Settings) { s.RiskBanThreshold = 1001 },
		func(s *Settings) { s.RiskBanDuration = "30s" },
		func(s *Settings) { s.RiskBanDuration = "nope" },
		func(s *Settings) { s.RiskBanDuration = " " },
	} {
		bad := DefaultSettings()
		fn(&bad)
		if err := bad.validate(); err == nil {
			t.Fatalf("invalid risk ban settings passed: %+v", bad)
		}
	}
	for _, badPark := range []string{"", "30s", "25h", "nope"} {
		bad := DefaultSettings()
		bad.ParkTTL = badPark
		if err := bad.validate(); err == nil {
			t.Fatalf("invalid park_ttl %q passed", badPark)
		}
	}
	stored = nil
	if _, err := st.Setting(ctx, settingsKey, &stored); err != nil {
		t.Fatal(err)
	}
	for _, key := range []string{"turns_per_account", "max_workers", "snapshot_ttl", "session_idle_close", "park_ttl", "log_level", "retention_days", "prices", "refuse_harness_prompts", "harness_signatures", "fallback_proxy", "allow_direct", "egress_rules", "risk_control", "flagged_prompt_retention_days", "risk_ban_threshold", "risk_ban_duration", "warmup_full_pools", "warmup_models"} {
		if _, ok := stored[key]; !ok {
			t.Errorf("persisted settings still missing key %q: %+v", key, stored)
		}
	}
}

func TestLoadSettingsEgressRules(t *testing.T) {
	st, err := store.Open(filepath.Join(t.TempDir(), "agyrelay.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	ctx := context.Background()

	s, err := LoadSettings(ctx, st)
	if err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(s.EgressRules, egress.DefaultRules) {
		t.Fatalf("default egress rules = %v, want %v", s.EgressRules, egress.DefaultRules)
	}

	// A null egress_rules entry falls back to the defaults, while [] clears them.
	if err := st.SetSetting(ctx, settingsKey, map[string]any{"egress_rules": nil}); err != nil {
		t.Fatal(err)
	}
	if s, err = LoadSettings(ctx, st); err != nil || !slices.Equal(s.EgressRules, egress.DefaultRules) {
		t.Fatalf("null egress rules = %v, %v, want %v", s.EgressRules, err, egress.DefaultRules)
	}

	// Stored rules replace the defaults whole, including an empty list.
	for _, stored := range [][]string{{"DOMAIN,example.com,REJECT"}, {}} {
		if err := st.SetSetting(ctx, settingsKey, map[string]any{"egress_rules": stored}); err != nil {
			t.Fatal(err)
		}
		s, err := LoadSettings(ctx, st)
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(s.EgressRules, stored) {
			t.Fatalf("egress rules = %v, want %v", s.EgressRules, stored)
		}
	}

	bad := DefaultSettings()
	bad.EgressRules = []string{"DOMAIN,example.com,BOGUS"}
	if err := bad.validate(); err == nil {
		t.Fatal("invalid egress rule passed")
	}
}
