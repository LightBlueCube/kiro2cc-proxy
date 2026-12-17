package gateway

import (
	"encoding/json"
	"strings"
	"testing"

	"agyrelay/internal/agy"
	"agyrelay/internal/conv"
)

func TestAppendedPromptWrapsSystemInNeutralTag(t *testing.T) {
	got := appendedPrompt("Be brief.")
	want := instructionsOpen + "\nBe brief.\n" + instructionsClose
	if got != want {
		t.Fatalf("appendedPrompt(%q) = %q; want %q", "Be brief.", got, want)
	}
	if strings.Contains(strings.ToLower(got), "client") || strings.Contains(got, "Additional System Prompt") {
		t.Errorf("appended prompt exposes relay/client wording: %q", got)
	}
}

func TestAppendedPromptEmptyWhenNoSystem(t *testing.T) {
	if got := appendedPrompt(""); got != "" {
		t.Errorf("appendedPrompt(%q) = %q; want empty string", "", got)
	}
}

func TestUpstreamPromptsAreDesensitized(t *testing.T) {
	if agy.BridgeServer != "local" {
		t.Fatalf("agy.BridgeServer = %q; want %q", agy.BridgeServer, "local")
	}
	if got := agy.ModelToolName("read"); got != "mcp_local_read" {
		t.Fatalf("ModelToolName(read) = %q; want mcp_local_read", got)
	}

	splitBody := func(content string) (frontmatter, body string) {
		t.Helper()
		parts := strings.SplitN(content, "---\n", 3)
		if len(parts) != 3 {
			t.Fatalf("unexpected profile markdown format:\n%s", content)
		}
		return parts[1], parts[2]
	}

	withTools := profileFor([]conv.ToolSpec{{Name: "alpha_tool"}, {Name: "beta_tool"}})
	fm, body := splitBody(withTools.Content)
	if !strings.Contains(fm, "  - name: local\n") {
		t.Errorf("profile frontmatter missing local server:\n%s", fm)
	}
	for _, want := range []string{"<history>", "manage_task", "list_resources", "read_resource", "<ADDITIONAL_METADATA>", "parallel"} {
		if !strings.Contains(body, want) {
			t.Errorf("tool profile body missing %q:\n%s", want, body)
		}
	}
	for _, forbidden := range []string{"client", "mcp", "alpha_tool", "beta_tool", "agy", "antigravity", "relay"} {
		if strings.Contains(strings.ToLower(body), forbidden) {
			t.Errorf("tool profile body leaks %q:\n%s", forbidden, body)
		}
	}

	_, idleBody := splitBody(IdleProfile().Content)
	if !strings.Contains(idleBody, "answer directly in text") {
		t.Errorf("idle profile body missing text-only guidance:\n%s", idleBody)
	}
	for _, forbidden := range []string{"client", "mcp", "parallel", "agy", "antigravity", "relay"} {
		if strings.Contains(strings.ToLower(idleBody), forbidden) {
			t.Errorf("idle profile body leaks %q:\n%s", forbidden, idleBody)
		}
	}

	steered := toolResultText(conv.Message{Text: "ok"}, []conv.Message{{Role: conv.RoleSystem, Text: "note"}})
	if !strings.Contains(steered, steeringOpen) || !strings.Contains(steered, steeringClose) {
		t.Errorf("steered tool result missing neutral wrapper:\n%s", steered)
	}

	texts := map[string]string{
		"parallelToolDescription": parallelToolDescription,
		"deltaPrompt":             deltaPrompt,
		"steeredToolResult":       steered,
		"errTurnEnded":            errTurnEnded.Error(),
	}
	for name, text := range texts {
		lower := strings.ToLower(text)
		for _, forbidden := range []string{"client", "other models", "agy", "antigravity", "relay"} {
			if strings.Contains(lower, forbidden) {
				t.Errorf("%s leaks %q: %q", name, forbidden, text)
			}
		}
	}
}

func TestToolsKeyIgnoresSchemaDriftAndTracksToolSet(t *testing.T) {
	a := []conv.ToolSpec{{Name: "read", Description: "v1", Parameters: json.RawMessage(`{"type":"object"}`)}}
	b := []conv.ToolSpec{{Name: "read", Description: "v2", Parameters: json.RawMessage(`{"type":"object","properties":{"p":{"type":"string"}}}`)}}
	c := []conv.ToolSpec{{Name: "write"}}

	if toolsKey(a) != toolsKey(b) {
		t.Fatalf("toolsKey changed on schema/description drift: %q vs %q", toolsKey(a), toolsKey(b))
	}
	if toolsKey(a) == toolsKey(c) {
		t.Fatalf("toolsKey matched distinct tool sets: %q", toolsKey(a))
	}
	if toolsKey(nil) == toolsKey(a) {
		t.Fatalf("toolsKey matched empty and non-empty tool sets: %q", toolsKey(a))
	}
}
