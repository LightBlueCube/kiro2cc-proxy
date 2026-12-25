package admin

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"testing"
	"time"

	"agyrelay/internal/agy/agytest"
	"agyrelay/internal/conv"
	"agyrelay/internal/gateway"
	"agyrelay/internal/sysprompt"
)

func TestFlaggedPromptsAdminAPI(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if err := SetPassword(ctx, e.st, testPassword); err != nil {
		t.Fatal(err)
	}
	if r := e.client("203.0.113.9").do("GET", "/admin/api/flagged-prompts", nil, nil); r.status != http.StatusUnauthorized {
		t.Fatalf("list without a session = %d", r.status)
	}
	c := e.client("203.0.113.1")
	c.login(testPassword)

	now := time.Now()
	reqJSON := `{"model":"gemini-3.8-flash","request":{"systemInstruction":{"parts":[{"text":"You are opencode."}],"role":"user"},"contents":[{"role":"user","parts":[{"text":"hi"}]}]}}`
	respJSON := `{"error":{"code":429,"message":"Resource has been exhausted.","status":"RESOURCE_EXHAUSTED"}}`
	err := e.flags.Flag(ctx, gateway.FlaggedPrompt{
		Fingerprint: "abc123", Text: "You are opencode.",
		Request: []byte(reqJSON), Response: []byte(respJSON),
		At: now, Until: now.Add(24 * time.Hour),
		KeyHash: "h1", KeyName: "alice", Account: "main", Session: "S1", Model: "gemini-3.8-flash",
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := e.flags.Flag(ctx, gateway.FlaggedPrompt{
		Fingerprint: "legacy1", Text: "Old prompt only.",
		At: now.Add(-time.Minute), Until: now.Add(time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	r := c.do("GET", "/admin/api/flagged-prompts", nil, nil)
	prompts, _ := r.body["prompts"].([]any)
	if r.status != http.StatusOK || len(prompts) != 2 {
		t.Fatalf("list = %d %s", r.status, r.raw)
	}
	got := prompts[0].(map[string]any)
	if got["fingerprint"] != "abc123" || got["active"] != true || got["hits"] != float64(1) || got["key_name"] != "alice" ||
		got["account"] != "main" || got["model"] != "gemini-3.8-flash" {
		t.Fatalf("prompt = %v", got)
	}
	if strings.Contains(r.raw, "You are opencode") || strings.Contains(r.raw, "RESOURCE_EXHAUSTED") {
		t.Fatal("the list carries the prompt bodies")
	}

	r = c.do("GET", "/admin/api/flagged-prompts/abc123", nil, nil)
	if r.status != http.StatusOK || r.body["text"] != "You are opencode." || r.body["session"] != "S1" {
		t.Fatalf("detail = %d %s", r.status, r.raw)
	}
	call, _ := r.body["call"].(map[string]any)
	respView, _ := call["response"].(map[string]any)
	if call == nil || call["status"] != float64(http.StatusTooManyRequests) || call["session"] != "S1" ||
		call["request"] == nil || respView["text"] != respJSON {
		t.Fatalf("call view = %v", call)
	}

	// Legacy records without a captured upstream call omit call and still serve text.
	r = c.do("GET", "/admin/api/flagged-prompts/legacy1", nil, nil)
	if r.status != http.StatusOK || r.body["text"] != "Old prompt only." || r.body["call"] != nil {
		t.Fatalf("legacy detail = %d %s", r.status, r.raw)
	}
	if r := c.do("GET", "/admin/api/flagged-prompts/nope", nil, nil); r.status != http.StatusNotFound {
		t.Fatalf("detail of an unknown prompt = %d", r.status)
	}

	if r := c.do("POST", "/admin/api/flagged-prompts/abc123/cancel", nil, nil); r.status != http.StatusOK {
		t.Fatalf("cancel = %d %s", r.status, r.raw)
	}
	if until, _ := e.flags.Flagged("abc123"); time.Now().Before(until) {
		t.Fatal("prompt still flagged after the cancel")
	}
	r = c.do("GET", "/admin/api/flagged-prompts", nil, nil)
	prompts, _ = r.body["prompts"].([]any)
	if len(prompts) != 2 || prompts[0].(map[string]any)["active"] != false {
		t.Fatalf("list after cancel = %s", r.raw)
	}
	if r := c.do("POST", "/admin/api/flagged-prompts/abc123/cancel", nil, nil); r.status != http.StatusNotFound {
		t.Fatalf("second cancel = %d", r.status)
	}

	// An ended prompt can be pinned back into refusal, and unpinned.
	if r := c.do("POST", "/admin/api/flagged-prompts/abc123/pin", nil, nil); r.status != http.StatusOK {
		t.Fatalf("pin = %d %s", r.status, r.raw)
	}
	if _, pinned := e.flags.Flagged("abc123"); !pinned {
		t.Fatal("prompt not refused after the pin")
	}
	r = c.do("GET", "/admin/api/flagged-prompts", nil, nil)
	prompts, _ = r.body["prompts"].([]any)
	if got := prompts[0].(map[string]any); got["active"] != true || got["pinned"] != true {
		t.Fatalf("list after pin = %s", r.raw)
	}
	if r := c.do("POST", "/admin/api/flagged-prompts/nope/pin", nil, nil); r.status != http.StatusNotFound {
		t.Fatalf("pin of an unknown prompt = %d", r.status)
	}
	if r := c.do("POST", "/admin/api/flagged-prompts/abc123/unpin", nil, nil); r.status != http.StatusOK {
		t.Fatalf("unpin = %d %s", r.status, r.raw)
	}
	if r := c.do("POST", "/admin/api/flagged-prompts/abc123/unpin", nil, nil); r.status != http.StatusNotFound {
		t.Fatalf("second unpin = %d", r.status)
	}
	if _, pinned := e.flags.Flagged("abc123"); pinned {
		t.Fatal("prompt pinned after the unpin")
	}

	// Deleting requires the prompt to be neither running nor pinned.
	if r := c.do("POST", "/admin/api/flagged-prompts/abc123/pin", nil, nil); r.status != http.StatusOK {
		t.Fatalf("re-pin before delete = %d %s", r.status, r.raw)
	}
	if r := c.do("DELETE", "/admin/api/flagged-prompts/abc123", nil, nil); r.status != http.StatusBadRequest {
		t.Fatalf("delete while pinned = %d %s, want 400", r.status, r.raw)
	}
	if r := c.do("POST", "/admin/api/flagged-prompts/abc123/cancel", nil, nil); r.status != http.StatusOK {
		t.Fatalf("cancel before delete = %d %s", r.status, r.raw)
	}
	if r := c.do("DELETE", "/admin/api/flagged-prompts/abc123", nil, nil); r.status != http.StatusOK {
		t.Fatalf("delete = %d %s", r.status, r.raw)
	}
	if r := c.do("GET", "/admin/api/flagged-prompts/abc123", nil, nil); r.status != http.StatusNotFound {
		t.Fatalf("deleted prompt detail = %d", r.status)
	}
	if r := c.do("DELETE", "/admin/api/flagged-prompts/abc123", nil, nil); r.status != http.StatusNotFound {
		t.Fatalf("second delete = %d", r.status)
	}

	entries, err := e.st.AuditLog(ctx, 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	counts := map[string]int{}
	for _, entry := range entries {
		if entry.Detail == "abc123" {
			counts[entry.Action]++
		}
	}
	if counts["flagged_prompt_cancelled"] != 2 || counts["flagged_prompt_pinned"] != 2 || counts["flagged_prompt_unpinned"] != 1 || counts["flagged_prompt_deleted"] != 1 {
		t.Fatalf("audit entries = %v, want 2 cancelled, 2 pinned, 1 unpinned, 1 deleted", counts)
	}
}

func TestKeyRiskControlAutoBanAndEnable(t *testing.T) {
	e := newEnv(t)
	ctx := context.Background()
	if err := SetPassword(ctx, e.st, testPassword); err != nil {
		t.Fatal(err)
	}
	c := e.client("203.0.113.1")
	c.login(testPassword)

	add := c.do("POST", "/admin/api/accounts", map[string]any{"name": "main", "env": []string{agytest.EnvRun + "=1"}}, nil)
	if add.status != http.StatusOK {
		t.Fatalf("add account = %d %s", add.status, add.raw)
	}
	created := c.do("POST", "/admin/api/keys", map[string]any{"name": "alice"}, nil)
	if created.status != http.StatusOK {
		t.Fatalf("create key = %d %s", created.status, created.raw)
	}
	token := created.body["key"].(string)
	keyRec, ok := e.ctl.LookupKey(token)
	if !ok {
		t.Fatal("LookupKey failed")
	}
	hash := keyRec.Hash

	now := time.Now()
	badPrompt := "You are a risky test system prompt."
	if err := e.flags.Flag(ctx, gateway.FlaggedPrompt{
		Fingerprint: sysprompt.Fingerprint(badPrompt),
		Text:        badPrompt,
		At:          now,
		Until:       now.Add(24 * time.Hour),
	}); err != nil {
		t.Fatal(err)
	}

	// The default minimum tool count must not trip while a request's risk
	// control, not its tool count, is what this test exercises.
	var tools []conv.ToolSpec
	for i := range 4 {
		tools = append(tools, conv.ToolSpec{Name: fmt.Sprintf("tool%d", i), Description: "d", Parameters: json.RawMessage(`{"type":"object"}`)})
	}
	runReq := func(sys string) *conv.Error {
		caller, ok := e.ctl.Lookup(token)
		if !ok {
			t.Fatal("key missing from active Lookup")
		}
		var gotErr *conv.Error
		for ev := range e.gw.Complete(ctx, caller, conv.Request{
			Model: "gemini-3.8-flash",
			Messages: []conv.Message{
				{Role: conv.RoleSystem, Text: sys},
				{Role: conv.RoleUser, Text: "hi"},
			},
			Tools: tools,
		}) {
			if ev.Err != nil {
				gotErr = ev.Err
			}
		}
		return gotErr
	}
	getKeyView := func() map[string]any {
		r := c.do("GET", "/admin/api/keys", nil, nil)
		if r.status != http.StatusOK {
			t.Fatalf("GET keys = %d %s", r.status, r.raw)
		}
		for _, item := range r.body["keys"].([]any) {
			kv := item.(map[string]any)
			if kv["hash"] == hash {
				return kv
			}
		}
		t.Fatal("key missing from /admin/api/keys")
		return nil
	}

	settings := c.do("GET", "/admin/api/settings", nil, nil)
	if settings.status != http.StatusOK || settings.body["risk_ban_threshold"] != float64(2) || settings.body["risk_ban_duration"] != "24h" {
		t.Fatalf("default settings = %d %s", settings.status, settings.raw)
	}

	// Invalid risk_ban_duration rejected with 400.
	badSettings := map[string]any{}
	for k, v := range settings.body {
		if k != "defaults" {
			badSettings[k] = v
		}
	}
	badSettings["risk_ban_duration"] = "30s"
	if r := c.do("PUT", "/admin/api/settings", badSettings, nil); r.status != http.StatusBadRequest {
		t.Fatalf("short risk_ban_duration = %d %s, want 400", r.status, r.raw)
	}

	// Enable on an unbanned key returns 404.
	if r := c.do("POST", "/admin/api/keys/"+hash+"/enable", nil, nil); r.status != http.StatusNotFound {
		t.Fatalf("enable unbanned = %d %s, want 404", r.status, r.raw)
	}

	// Default threshold=2, temporary 24h: first risk_control hit records risk_hits=1.
	if err := runReq(badPrompt); err == nil || err.Kind != conv.ErrRiskControl {
		t.Fatalf("hit 1 = %+v", err)
	}
	if kv := getKeyView(); kv["risk_hits"] != float64(1) || kv["banned_at"] != nil {
		t.Fatalf("after hit 1 = %+v", kv)
	}

	// Second risk_control hit suspends the key for 24h and resets risk_hits to 0.
	if err := runReq(badPrompt); err == nil || err.Kind != conv.ErrRiskControl {
		t.Fatalf("hit 2 = %+v", err)
	}
	if kv := getKeyView(); kv["risk_hits"] != float64(0) || kv["banned_at"] == nil || kv["banned_until"] == nil {
		t.Fatalf("after hit 2 = %+v", kv)
	}
	// Clean prompts are now blocked too while suspended, while /user/api/key still shows status.
	if err := runReq("Clean prompt."); err == nil || err.Kind != conv.ErrRiskControl || !strings.Contains(err.Message, "suspended until") {
		t.Fatalf("clean prompt while suspended = %+v", err)
	}
	userView := e.client("203.0.113.5").do("GET", "/user/api/key", nil, map[string]string{"Authorization": "Bearer " + token})
	if userView.status != http.StatusOK || userView.body["key"].(map[string]any)["banned_at"] == nil || userView.body["key"].(map[string]any)["banned_until"] == nil {
		t.Fatalf("/user/api/key while suspended = %d %s", userView.status, userView.raw)
	}

	// Admin manually enables the key; audit records key_enabled and clean prompt succeeds.
	if r := c.do("POST", "/admin/api/keys/"+hash+"/enable", nil, nil); r.status != http.StatusOK {
		t.Fatalf("enable key = %d %s", r.status, r.raw)
	}
	if kv := getKeyView(); kv["banned_at"] != nil || kv["banned_until"] != nil || kv["risk_hits"] != float64(0) {
		t.Fatalf("after enable = %+v", kv)
	}
	if err := runReq("Clean prompt."); err != nil {
		t.Fatalf("clean prompt after enable = %+v", err)
	}

	// Switch to threshold=1, empty duration (""): 1 hit suspends indefinitely until manually enabled.
	manualSettings := map[string]any{}
	for k, v := range settings.body {
		if k != "defaults" {
			manualSettings[k] = v
		}
	}
	manualSettings["risk_ban_threshold"] = 1
	manualSettings["risk_ban_duration"] = ""
	if r := c.do("PUT", "/admin/api/settings", manualSettings, nil); r.status != http.StatusOK {
		t.Fatalf("set manual ban = %d %s", r.status, r.raw)
	}
	if err := runReq(badPrompt); err == nil || err.Kind != conv.ErrRiskControl {
		t.Fatalf("manual mode hit = %+v", err)
	}
	if kv := getKeyView(); kv["banned_at"] == nil || kv["banned_until"] != nil {
		t.Fatalf("after manual ban = %+v", kv)
	}
	if err := runReq("Clean prompt."); err == nil || !strings.Contains(err.Message, "re-enable") {
		t.Fatalf("clean prompt under manual ban = %+v", err)
	}
	if r := c.do("POST", "/admin/api/keys/"+hash+"/enable", nil, nil); r.status != http.StatusOK {
		t.Fatalf("enable manual ban = %d %s", r.status, r.raw)
	}

	// Switch to threshold=0 (off): risk hits no longer accumulate or suspend.
	manualSettings["risk_ban_threshold"] = 0
	if r := c.do("PUT", "/admin/api/settings", manualSettings, nil); r.status != http.StatusOK {
		t.Fatalf("set threshold 0 = %d %s", r.status, r.raw)
	}
	for i := 0; i < 3; i++ {
		if err := runReq(badPrompt); err == nil || err.Kind != conv.ErrRiskControl {
			t.Fatalf("off mode hit %d = %+v", i, err)
		}
	}
	if kv := getKeyView(); kv["banned_at"] != nil || kv["risk_hits"] != float64(0) {
		t.Fatalf("after off mode hits = %+v", kv)
	}

	entries, err := e.st.AuditLog(ctx, 0, 20)
	if err != nil {
		t.Fatal(err)
	}
	enabledAudit := 0
	for _, entry := range entries {
		if entry.Action == "key_enabled" && entry.Detail == hash {
			enabledAudit++
		}
	}
	if enabledAudit != 2 {
		t.Fatalf("key_enabled audit count = %d, want 2", enabledAudit)
	}
}
