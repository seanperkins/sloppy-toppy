package geminicli

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/seanperkins/sloppy-toppy/internal/agent"
)

func writeGeminiFixture(t *testing.T, modTime time.Time) string {
	t.Helper()
	base := t.TempDir()
	chatsDir := filepath.Join(base, "tmp", "abcd1234", "chats")
	if err := os.MkdirAll(chatsDir, 0o755); err != nil {
		t.Fatal(err)
	}
	body := `{
		"sessionId": "gem-sess-1",
		"projectHash": "abcd1234",
		"startTime": "2026-08-04T18:00:00Z",
		"lastUpdated": "2026-08-04T18:08:00Z",
		"messages": [
			{"type": "user", "timestamp": "2026-08-04T18:00:00Z", "content": "Debug the parser regression"},
			{
				"type": "gemini",
				"timestamp": "2026-08-04T18:08:00Z",
				"model": "gemini-2.5-pro",
				"tokens": {"input": 50000, "cached": 40000, "output": 1200, "thoughts": 800, "total": 52000},
				"toolCalls": [{"name": "run_shell_command"}]
			}
		]
	}`
	path := filepath.Join(chatsDir, "session-2026-08-04T18-00-gem-sess-1.json")
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(path, modTime, modTime)
	return base
}

func TestGeminiCLIPollAndDetect(t *testing.T) {
	now := time.Date(2026, time.August, 4, 18, 10, 0, 0, time.UTC)
	base := writeGeminiFixture(t, now)

	p := New(base)
	if p.Name() != "gemini" {
		t.Fatalf("Name() = %q, want gemini", p.Name())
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
	if a.Provider != "gemini" || a.Model != "gemini-2.5-pro" {
		t.Fatalf("provider/model = %q / %q", a.Provider, a.Model)
	}
	if a.Title != "Debug the parser regression" {
		t.Fatalf("title = %q", a.Title)
	}
	if a.LastTool != "run_shell_command" || a.ToolCallCount != 1 {
		t.Fatalf("tool = %q (%d), want run_shell_command (1)", a.LastTool, a.ToolCallCount)
	}
	if a.InputTokens != 10000 || a.CacheReadTokens != 40000 || a.OutputTokens != 1200 || a.ReasoningTokens != 800 {
		t.Fatalf("tokens = in:%d cache:%d out:%d reas:%d", a.InputTokens, a.CacheReadTokens, a.OutputTokens, a.ReasoningTokens)
	}
	if a.CostSource != agent.CostEstimated || a.CostUSD <= 0 {
		t.Fatalf("cost = %v (%q), want positive estimated cost", a.CostUSD, a.CostSource)
	}
	if a.CtxWindow != 1048576 || !a.CtxAccurate {
		t.Fatalf("ctx window = %d (accurate=%v), want 1048576", a.CtxWindow, a.CtxAccurate)
	}
}
