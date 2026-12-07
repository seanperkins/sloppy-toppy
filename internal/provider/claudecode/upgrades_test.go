package claudecode

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestSyntheticRecordDoesNotZeroCtxUsedOrInflateCalls(t *testing.T) {
	now := time.Date(2026, time.August, 4, 18, 10, 0, 0, time.UTC)
	synth := `{"type":"assistant","timestamp":"2026-08-04T18:09:00.000Z",` +
		`"sessionId":"s1","requestId":"req_S","entrypoint":"cli",` +
		`"message":{"id":"msg_S","model":"<synthetic>","usage":{"input_tokens":0,` +
		`"output_tokens":0,"cache_read_input_tokens":0,"cache_creation_input_tokens":0}}}`
	base := writeTranscript(t, "-x-demo", []string{assistantOne, synth}, now)

	agents, err := New(base).Poll(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	a := agents[0]
	if want := int64(10 + 1000 + 20000 + 300); a.CtxUsed != want {
		t.Fatalf("CtxUsed = %d, want %d (synthetic record zeroed context fill)", a.CtxUsed, want)
	}
	if a.APICallCount != 1 {
		t.Fatalf("APICallCount = %d, want 1 (synthetic record inflated calls)", a.APICallCount)
	}
}

func TestStreamingDedupeKeepsFinalOutputTokens(t *testing.T) {
	now := time.Date(2026, time.August, 4, 18, 10, 0, 0, time.UTC)
	block1 := `{"type":"assistant","timestamp":"2026-08-04T18:00:00.000Z","sessionId":"s1","requestId":"req_1","entrypoint":"cli","cwd":"/x/demo","message":{"id":"msg_1","model":"claude-opus-5","usage":{"input_tokens":10,"cache_creation_input_tokens":100,"cache_read_input_tokens":2000,"output_tokens":1}}}`
	block2 := `{"type":"assistant","timestamp":"2026-08-04T18:00:02.000Z","sessionId":"s1","requestId":"req_1","entrypoint":"cli","cwd":"/x/demo","message":{"id":"msg_1","model":"claude-opus-5","usage":{"input_tokens":10,"cache_creation_input_tokens":100,"cache_read_input_tokens":2000,"output_tokens":450}}}`
	base := writeTranscript(t, "-x-demo", []string{block1, block2}, now)

	agents, _ := New(base).Poll(context.Background(), now)
	if agents[0].OutputTokens != 450 {
		t.Fatalf("OutputTokens = %d, want 450 (final streamed block)", agents[0].OutputTokens)
	}
	if agents[0].APICallCount != 1 {
		t.Fatalf("APICallCount = %d, want 1", agents[0].APICallCount)
	}
}

func TestExtractsLastToolAnd1hCacheWriteTier(t *testing.T) {
	now := time.Date(2026, time.August, 4, 18, 10, 0, 0, time.UTC)
	line := `{"type":"assistant","timestamp":"2026-08-04T18:00:00.000Z","sessionId":"s1","requestId":"req_1","entrypoint":"cli","cwd":"/x/demo","message":{"id":"msg_1","model":"claude-opus-5","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"go test ./..."}}],"usage":{"input_tokens":0,"cache_creation_input_tokens":2000000,"cache_creation":{"ephemeral_5m_input_tokens":1000000,"ephemeral_1h_input_tokens":1000000},"cache_read_input_tokens":0,"output_tokens":0}}}`
	base := writeTranscript(t, "-x-demo", []string{line}, now)

	agents, _ := New(base).Poll(context.Background(), now)
	a := agents[0]
	if a.LastTool != "Bash" {
		t.Fatalf("LastTool = %q, want Bash", a.LastTool)
	}
	if a.ToolCallCount != 1 {
		t.Fatalf("ToolCallCount = %d, want 1", a.ToolCallCount)
	}
	if a.CacheWrite1hTokens != 1_000_000 {
		t.Fatalf("CacheWrite1hTokens = %d, want 1000000", a.CacheWrite1hTokens)
	}
	// Opus-5 input=$5/MTok -> 1M 5m @1.25x ($6.25) + 1M 1h @2.0x ($10.00) = $16.25.
	if diff := a.CostUSD - 16.25; diff > 0.01 || diff < -0.01 {
		t.Fatalf("CostUSD = %v, want 16.25", a.CostUSD)
	}
}

func TestSubagentRollupIntoParentSession(t *testing.T) {
	now := time.Date(2026, time.August, 4, 18, 10, 0, 0, time.UTC)
	base := t.TempDir()
	projDir := filepath.Join(base, "projects", "-x-demo")
	subDir := filepath.Join(projDir, "parent-uuid", "subagents")
	if err := os.MkdirAll(subDir, 0o755); err != nil {
		t.Fatal(err)
	}
	parentLine := `{"type":"assistant","timestamp":"2026-08-04T18:00:00.000Z","sessionId":"parent-uuid","requestId":"req_p","entrypoint":"cli","cwd":"/x/demo","message":{"id":"msg_p","model":"claude-opus-5","usage":{"input_tokens":100,"output_tokens":200}}}`
	subLine := `{"type":"assistant","timestamp":"2026-08-04T18:01:00.000Z","sessionId":"parent-uuid","isSidechain":true,"agentId":"agent-1","requestId":"req_s","entrypoint":"cli","cwd":"/x/demo","message":{"id":"msg_s","model":"claude-haiku-4-5","usage":{"input_tokens":50,"output_tokens":100}}}`

	parentPath := filepath.Join(projDir, "parent-uuid.jsonl")
	subPath := filepath.Join(subDir, "agent-1.jsonl")
	if err := os.WriteFile(parentPath, []byte(parentLine+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(subPath, []byte(subLine+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(parentPath, now, now)
	_ = os.Chtimes(subPath, now, now)

	p := New(base)
	p.RollUpSubagents = true
	agents, err := p.Poll(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	if len(agents) != 1 {
		t.Fatalf("got %d agents with rollup enabled, want 1 parent row", len(agents))
	}
	if agents[0].SubagentCount != 1 {
		t.Fatalf("SubagentCount = %d, want 1", agents[0].SubagentCount)
	}
	if agents[0].OutputTokens != 300 {
		t.Fatalf("rolled-up OutputTokens = %d, want 300 (200+100)", agents[0].OutputTokens)
	}
}

func TestStatuslineBridgeReadsOfficialQuotas(t *testing.T) {
	now := time.Date(2026, time.August, 4, 18, 10, 0, 0, time.UTC)
	statePath := filepath.Join(t.TempDir(), "claude-statusline.json")
	raw := []byte(`{
		"session_id": "3ececa67-b93c-48e8-8a90-21baa47036a7",
		"model": {"id": "claude-opus-5", "display_name": "Opus 5"},
		"context_window": {"used_percentage": 42.5, "context_window_size": 1000000},
		"cost": {"total_cost_usd": 1.23},
		"rate_limits": {
			"five_hour": {"used_percentage": 64.0, "resets_at": 1785870000},
			"seven_day": {"used_percentage": 22.0, "resets_at": 1786400000}
		}
	}`)
	snap, err := WriteStatuslineSnapshot(statePath, raw, now)
	if err != nil {
		t.Fatalf("WriteStatuslineSnapshot: %v", err)
	}
	line := FormatStatusline(snap)
	if line == "" {
		t.Fatal("FormatStatusline returned empty")
	}

	p := New(t.TempDir())
	p.StatuslineFile = statePath
	q := p.Quota(context.Background(), now)
	if q == nil || q.Primary == nil || q.Secondary == nil {
		t.Fatalf("Quota = %+v, want primary and secondary windows", q)
	}
	if q.Primary.UsedPercent != 64.0 || q.Secondary.UsedPercent != 22.0 {
		t.Fatalf("quota pcts = %v / %v, want 64 / 22", q.Primary.UsedPercent, q.Secondary.UsedPercent)
	}
}

func TestSkipsEmptyStubTranscriptWithoutModelOrCalls(t *testing.T) {
	now := time.Date(2026, time.August, 4, 18, 10, 0, 0, time.UTC)
	stub := `{"type":"system","timestamp":"2026-08-04T18:00:00.000Z","sessionId":"empty-1","cwd":"/tmp/T"}`
	base := writeTranscript(t, "-tmp-T", []string{stub}, now)
	agents, err := New(base).Poll(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	if len(agents) != 0 {
		t.Fatalf("got %d agents for empty stub transcript, want 0", len(agents))
	}
}

func TestToolUsePlusToolResultCountedOnceAndBashWaitDoesNotSpoofWaiting(t *testing.T) {
	now := time.Date(2026, time.August, 4, 18, 10, 0, 0, time.UTC)
	useLine := `{"type":"assistant","timestamp":"2026-08-04T18:00:00.000Z","sessionId":"s1","requestId":"req_1","entrypoint":"sdk-cli","cwd":"/x/demo","message":{"id":"msg_1","model":"claude-opus-5","content":[{"type":"tool_use","id":"toolu_1","name":"Bash","input":{"command":"npm test -- --waitForAll --token=SECRET"}}],"usage":{"input_tokens":10,"output_tokens":20}}}`
	resLine := `{"type":"user","timestamp":"2026-08-04T18:00:05.000Z","sessionId":"s1","entrypoint":"sdk-cli","cwd":"/x/demo","toolUseResult":"ok","message":{"content":[{"type":"tool_result","tool_use_id":"toolu_1","content":"ok"}]}}`
	base := writeTranscript(t, "-x-demo", []string{useLine, resLine}, now)

	agents, err := New(base).Poll(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	a := agents[0]
	if a.ToolCallCount != 1 {
		t.Fatalf("ToolCallCount = %d, want 1 (tool_use + matching tool_result must not double-count)", a.ToolCallCount)
	}
	if a.LastActionDesc != "Bash" {
		t.Fatalf("LastActionDesc = %q, want %q (must not leak args or trigger wait)", a.LastActionDesc, "Bash")
	}
}

func TestExpiredStatuslineQuotaIsDropped(t *testing.T) {
	now := time.Date(2026, time.August, 4, 18, 10, 0, 0, time.UTC)
	past := now.Add(-1 * time.Hour).Unix()
	statePath := filepath.Join(t.TempDir(), "claude-statusline.json")
	raw := []byte(`{"rate_limits":{"five_hour":{"used_percentage":98.0,"resets_at":` +
		string(func() []byte {
			var b [20]byte
			n := 0
			v := past
			for v > 0 {
				b[n] = byte('0' + v%10)
				v /= 10
				n++
			}
			for i, j := 0, n-1; i < j; i, j = i+1, j-1 {
				b[i], b[j] = b[j], b[i]
			}
			return b[:n]
		}()) + `}}}`)
	if _, err := WriteStatuslineSnapshot(statePath, raw, now); err != nil {
		t.Fatal(err)
	}
	p := New(t.TempDir())
	p.StatuslineFile = statePath
	if q := p.Quota(context.Background(), now); q != nil {
		t.Fatalf("expired quota returned %+v, want nil", q)
	}
}

func TestSkipsLocalCommandMetaUsageProbeTranscripts(t *testing.T) {
	now := time.Date(2026, time.December, 7, 15, 30, 0, 0, time.UTC)
	lines := []string{
		`{"type":"queue-operation","operation":"enqueue","timestamp":"2026-12-07T15:18:15.941Z","sessionId":"s-usage","content":"/usage"}`,
		`{"type":"user","isMeta":true,"rowSource":"harness","entrypoint":"sdk-cli","cwd":"/private/var/folders/x/T","sessionId":"s-usage","timestamp":"2026-12-07T15:18:16.324Z","message":{"role":"user","content":"<local-command-caveat>The command below was run directly in Claude Code, not sent to you as a request.</local-command-caveat>"}}`,
	}
	base := writeTranscript(t, "-private-var-folders-x-T", lines, now)
	agents, err := New(base).Poll(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	if len(agents) != 0 {
		t.Fatalf("got %d agents for local /usage meta probe, want 0 (got title=%q)", len(agents), agents[0].Title)
	}
}
