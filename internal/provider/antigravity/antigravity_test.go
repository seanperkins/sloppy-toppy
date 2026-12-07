package antigravity

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/seanperkins/sloppy-toppy/internal/agent"
)

func writeAntigravityFixture(t *testing.T, convID string, lines []string, modTime time.Time) string {
	t.Helper()
	base := t.TempDir()
	logsDir := filepath.Join(base, "brain", convID, ".system_generated", "logs")
	if err := os.MkdirAll(logsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	var body string
	for _, l := range lines {
		body += l + "\n"
	}
	path := filepath.Join(logsDir, "transcript.jsonl")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(path, modTime, modTime)
	return base
}

func TestAntigravityPollAndDetect(t *testing.T) {
	now := time.Date(2026, time.December, 7, 1, 35, 0, 0, time.UTC)
	lines := []string{
		`{"step_index":0,"source":"USER_EXPLICIT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-07T01:27:14Z","content":"<USER_REQUEST>\nAudit the router middleware\n</USER_REQUEST>\n<ADDITIONAL_METADATA>\n</ADDITIONAL_METADATA>"}`,
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-07T01:27:15Z","model":"gemini-3-pro","input_tokens":25950,"cache_read_tokens":0,"output_tokens":401,"tool_calls":[{"name":"run_command","args":{"CommandLine":"\"go test ./...\""}}]}`,
		`{"step_index":5,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-07T01:34:30Z","model":"gemini-3-pro","input_tokens":3399,"cache_read_tokens":23901,"output_tokens":390,"tool_calls":[{"name":"edit_file","args":{"Path":"\"/Users/x/sites/demo/main.go\""}}]}`,
	}
	base := writeAntigravityFixture(t, "97bec4c5-8989-42b2-b6df-70d1fd4dc9f2", lines, now)

	p := New(base)
	if p.Name() != "antigravity" {
		t.Fatalf("Name() = %q, want antigravity", p.Name())
	}
	if rep := p.Detect(context.Background(), now); rep.Status != "OK" {
		t.Fatalf("Detect = %+v, want OK", rep)
	}

	agents, err := p.Poll(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	if len(agents) != 1 {
		t.Fatalf("got %d agents, want 1", len(agents))
	}
	a := agents[0]
	if a.Provider != "antigravity" || a.SessionID != "97bec4c5-8989-42b2-b6df-70d1fd4dc9f2" {
		t.Fatalf("identity = %s / %s", a.Provider, a.SessionID)
	}
	if a.Title != "Audit the router middleware" {
		t.Fatalf("Title = %q, want parsed <USER_REQUEST> title", a.Title)
	}
	if a.Origin != "interactive" || !a.IsInteractive() {
		t.Fatalf("Origin = %q, want interactive (USER_EXPLICIT)", a.Origin)
	}
	if a.Model != "gemini-3-pro" {
		t.Fatalf("Model = %q, want gemini-3-pro", a.Model)
	}
	if a.InputTokens != 25950+3399 || a.CacheReadTokens != 23901 || a.OutputTokens != 791 {
		t.Fatalf("tokens = in:%d cache:%d out:%d", a.InputTokens, a.CacheReadTokens, a.OutputTokens)
	}
	if want := int64(3399 + 23901 + 390); a.CtxUsed != want || !a.CtxAccurate {
		t.Fatalf("CtxUsed = %d (accurate=%v), want %d", a.CtxUsed, a.CtxAccurate, want)
	}
	if a.LastTool != "edit_file" || a.ToolCallCount != 2 || a.APICallCount != 2 {
		t.Fatalf("tools/calls = %q / %d / %d", a.LastTool, a.ToolCallCount, a.APICallCount)
	}
	if a.CostSource != agent.CostEstimated || a.CostUSD <= 0 {
		t.Fatalf("cost = %v (%q), want positive estimated cost", a.CostUSD, a.CostSource)
	}
}

func TestAntigravityAutonomousOriginForSubagentOrSwarm(t *testing.T) {
	now := time.Date(2026, time.December, 7, 1, 35, 0, 0, time.UTC)
	lines := []string{
		`{"step_index":0,"source":"AGENT","type":"USER_INPUT","status":"DONE","created_at":"2026-12-07T01:27:14Z","content":"Run background audit"}`,
		`{"step_index":1,"source":"MODEL","type":"PLANNER_RESPONSE","status":"DONE","created_at":"2026-12-07T01:27:15Z","model":"gemini-3-pro","input_tokens":1000,"output_tokens":100,"tool_calls":[{"name":"ask_question"}]}`,
	}
	base := writeAntigravityFixture(t, "subagent-conv-1", lines, now)
	agents, err := New(base).Poll(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	a := agents[0]
	if a.IsInteractive() {
		t.Fatalf("non-USER_EXPLICIT origin %q should be eligible for STUCK", a.Origin)
	}
	if a.LastActionDesc != "waiting for user input (ask_question)" {
		t.Fatalf("LastActionDesc = %q, want waiting hint for ask_question", a.LastActionDesc)
	}
}
