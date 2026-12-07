package cli

import (
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/seanperkins/sloppy-toppy/internal/agent"
	"github.com/seanperkins/sloppy-toppy/internal/provider"
)

func TestRenderSpendCoversRateKnownAndErrors(t *testing.T) {
	out := RenderSpend([]*provider.Snapshot{
		{Source: "openrouter", HasCredits: true, CreditsRemaining: 42.5, RateKnown: false},
		{Source: "backup", HasCredits: true, CreditsRemaining: 10.0, CostRate: 1.25, RateKnown: true},
		{Source: "broken", Err: errors.New("429 Too Many Requests")},
	})
	if !strings.Contains(out, "$?/hr (needs a second poll)") {
		t.Fatalf("missing unknown rate marker in:\n%s", out)
	}
	if !strings.Contains(out, "$1.25/hr") {
		t.Fatalf("missing measured rate in:\n%s", out)
	}
	if !strings.Contains(out, "broken: unavailable") {
		t.Fatalf("missing error line in:\n%s", out)
	}
}

func TestToJSONSanitizesAllStringsAndEnrichesFields(t *testing.T) {
	a := &agent.Agent{
		Provider:         "claude",
		Instance:         "\x1b[2Kdemo",
		SessionID:        "s1\x1b]52;c;abc\x07",
		Origin:           "cli",
		Title:            "\x1b[31mTitle\x1b[0m",
		Model:            "claude-opus-5",
		StartedAt:        time.Unix(9000, 0).UTC(),
		LastActivityAt:   time.Unix(9990, 0).UTC(),
		InputTokens:      100,
		OutputTokens:     50,
		CacheReadTokens:  800,
		CacheWriteTokens: 100,
		CtxUsed:          1000,
		CtxWindow:        1_000_000,
		CtxAccurate:      true,
		APICallCount:     3,
		ToolCallCount:    2,
		SubagentCount:    1,
		CostUSD:          0.05,
		CostSource:       agent.CostEstimated,
		State:            agent.StateActive,
	}
	j := ToJSON(a, now)
	if strings.ContainsRune(j.Instance, 0x1b) || strings.ContainsRune(j.SessionID, 0x1b) {
		t.Fatalf("escape survived ToJSON: instance=%q session=%q", j.Instance, j.SessionID)
	}
	if j.CtxUsed != 1000 || j.InputTokens != 100 || j.CacheReadTokens != 800 || j.SubagentCount != 1 {
		t.Fatalf("enriched JSON fields missing: %+v", j)
	}
	if j.CacheHitPct == nil || *j.CacheHitPct != 80.0 {
		t.Fatalf("cache_hit_pct = %v, want 80.0", j.CacheHitPct)
	}
	if j.StartedAt == "" || j.LastActivityAt == "" {
		t.Fatalf("timestamps missing: start=%q last=%q", j.StartedAt, j.LastActivityAt)
	}
}

func TestRoundHandlesNegativeNumbers(t *testing.T) {
	if got := round(-1.26, 1); got != -1.3 {
		t.Fatalf("round(-1.26, 1) = %v, want -1.3", got)
	}
}

func TestRenderQuotasAndStatuslineFormats(t *testing.T) {
	quotas := []*provider.QuotaSnapshot{
		{
			Provider: "codex",
			Primary: &provider.QuotaWindowSummary{
				Label:       "5h",
				UsedPercent: 64,
				ResetsAt:    now.Add(2 * time.Hour),
				TimeToLimit: 90 * time.Minute,
				PaceKnown:   true,
			},
			Secondary: &provider.QuotaWindowSummary{
				Label:       "7d",
				UsedPercent: 22,
			},
		},
	}
	qLine := RenderQuotas(quotas, now)
	if !strings.Contains(qLine, "codex:") || !strings.Contains(qLine, "5h 64%") || !strings.Contains(qLine, "at pace") || !strings.Contains(qLine, "7d 22%") {
		t.Fatalf("RenderQuotas = %q", qLine)
	}

	sl := RenderStatusline(sample(), quotas, now)
	if !strings.Contains(sl, "2 agents") || !strings.Contains(sl, "1 STUCK") || !strings.Contains(sl, "codex 5h 64%") {
		t.Fatalf("RenderStatusline = %q", sl)
	}

	tm := RenderTmux(sample(), quotas, now)
	if !strings.Contains(tm, "#[") || !strings.Contains(tm, "STUCK") {
		t.Fatalf("RenderTmux = %q", tm)
	}
}
