package codex

import (
	"context"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestCodexExtractsToolsRateLimitsAndNoCacheWriteDoubleCount(t *testing.T) {
	now := time.Date(2026, time.August, 4, 10, 10, 0, 0, time.UTC)
	toolCall := `{"timestamp":"2026-08-04T10:02:00.000Z","type":"response_item","payload":{"type":"function_call","name":"exec_command","arguments":"{\"cmd\":\"go test\"}"}}`
	tokenWithLimits := `{"timestamp":"2026-08-04T10:05:00.000Z","type":"event_msg","payload":{` +
		`"type":"token_count","info":{` +
		`"total_token_usage":{"input_tokens":466913,"cached_input_tokens":398336,` +
		`"cache_write_input_tokens":100,"output_tokens":5605,"reasoning_output_tokens":3777,` +
		`"total_tokens":472518},` +
		`"last_token_usage":{"input_tokens":73536,"cached_input_tokens":72448,` +
		`"cache_write_input_tokens":100,"output_tokens":1506,"reasoning_output_tokens":931,` +
		`"total_tokens":75042},` +
		`"model_context_window":258400},` +
		`"rate_limits":{` +
		`"primary":{"used_percent":48.5,"resets_at":1785845000,"window_minutes":300},` +
		`"secondary":{"used_percent":19.0,"resets_at":1786300000,"window_minutes":10080}}}}`

	base := writeRollout(t, []string{sessionMetaLine, turnContextLine, toolCall, tokenWithLimits}, now)
	p := New(base)
	agents, err := p.Poll(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	a := agents[0]

	if a.LastTool != "exec_command" {
		t.Fatalf("LastTool = %q, want exec_command", a.LastTool)
	}
	if a.ToolCallCount != 1 {
		t.Fatalf("ToolCallCount = %d, want 1", a.ToolCallCount)
	}
	if a.APICallCount != 1 {
		t.Fatalf("APICallCount = %d, want 1", a.APICallCount)
	}
	// CacheWriteInput (100) must NOT be double-counted in InputTokens or CtxUsed.
	if want := int64(466913 - 398336 - 100); a.InputTokens != want {
		t.Fatalf("InputTokens = %d, want %d (cached + cache_write removed)", a.InputTokens, want)
	}
	if want := int64(73536 + 1506); a.CtxUsed != want {
		t.Fatalf("CtxUsed = %d, want %d (no cache_write double-count)", a.CtxUsed, want)
	}
	if got := a.InputTokens + a.CacheReadTokens + a.CacheWriteTokens + a.OutputTokens + a.ReasoningTokens; got != 472518 {
		t.Fatalf("disjoint sum = %d, want 472518", got)
	}

	// Rate limits surfaced on both agent and provider Quota().
	if a.Quota == nil || a.Quota.Primary == nil || a.Quota.Secondary == nil {
		t.Fatalf("a.Quota = %+v, want primary and secondary windows", a.Quota)
	}
	if a.Quota.Primary.UsedPercent != 48.5 || a.Quota.Secondary.UsedPercent != 19.0 {
		t.Fatalf("quota = %v / %v, want 48.5 / 19.0", a.Quota.Primary.UsedPercent, a.Quota.Secondary.UsedPercent)
	}
	q := p.Quota(context.Background(), now)
	if q == nil || q.Primary == nil || q.Primary.UsedPercent != 48.5 {
		t.Fatalf("Provider.Quota() = %+v, want primary 48.5", q)
	}
}

func TestCodexMultiModelPricedPerModel(t *testing.T) {
	now := time.Date(2026, time.August, 4, 10, 10, 0, 0, time.UTC)
	turn1 := `{"timestamp":"2026-08-04T10:00:01.000Z","type":"turn_context","payload":{"model":"gpt-5.3-codex","cwd":"/Users/x/sites/demo"}}`
	tc1 := `{"timestamp":"2026-08-04T10:01:00.000Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":0,"output_tokens":1000000,"total_tokens":1000000},"model_context_window":400000}}}`
	turn2 := `{"timestamp":"2026-08-04T10:02:00.000Z","type":"turn_context","payload":{"model":"gpt-5-mini","cwd":"/Users/x/sites/demo"}}`
	tc2 := `{"timestamp":"2026-08-04T10:03:00.000Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":0,"output_tokens":2000000,"total_tokens":2000000},"model_context_window":400000}}}`

	base := writeRollout(t, []string{sessionMetaLine, turn1, tc1, turn2, tc2}, now)
	agents, err := New(base).Poll(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	a := agents[0]
	// 1M output on gpt-5.3-codex ($14) + 1M output on gpt-5-mini ($2) = $16.
	if diff := a.CostUSD - 16.0; diff > 0.01 || diff < -0.01 {
		t.Fatalf("multi-model CostUSD = %v, want 16.0 ($14 + $2)", a.CostUSD)
	}
}

func TestCodexIncludesResumedOldDateDirRollout(t *testing.T) {
	now := time.Date(2026, time.December, 6, 12, 0, 0, 0, time.UTC)
	base := t.TempDir()
	// Created months ago in 2026/08/01, but resumed & modified today.
	oldDir := filepath.Join(base, "sessions", "2026", "08", "01")
	if err := os.MkdirAll(oldDir, 0o755); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(oldDir, "rollout-2026-08-01T10-00-00-resumed.jsonl")
	body := sessionMetaLine + "\n" + turnContextLine + "\n" + tokenCountLine + "\n"
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = os.Chtimes(path, now, now)

	agents, err := New(base).Poll(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	if len(agents) != 1 {
		t.Fatalf("resumed rollout in old YYYY/MM/DD dir was dropped: got %d agents, want 1", len(agents))
	}
}

func TestCodexExpiredQuotaDroppedAndPreModelTokensStayUnknown(t *testing.T) {
	now := time.Date(2026, time.August, 4, 10, 10, 0, 0, time.UTC)
	// token_count before any turn_context, plus expired primary rate_limit.
	tcPre := `{"timestamp":"2026-08-04T10:00:00.000Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":0,"output_tokens":500000,"total_tokens":500000}},"rate_limits":{"primary":{"used_percent":96.0,"resets_at":1700000000}}}}`
	turn := `{"timestamp":"2026-08-04T10:01:00.000Z","type":"turn_context","payload":{"model":"gpt-5.3-codex"}}`
	tcPost := `{"timestamp":"2026-08-04T10:02:00.000Z","type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":{"input_tokens":0,"output_tokens":1000000,"total_tokens":1000000}}}}`

	base := writeRollout(t, []string{sessionMetaLine, tcPre, turn, tcPost}, now)
	p := New(base)
	agents, err := p.Poll(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	if agents[0].CostSource.Known() {
		t.Fatalf("session with unattributed pre-model tokens reported known cost %v", agents[0].CostUSD)
	}
	if q := p.Quota(context.Background(), now); q != nil {
		t.Fatalf("expired codex quota returned %+v, want nil", q)
	}
}
