// Package cli renders snapshots for non-interactive use: a plain table for
// humans, JSON lines for scripts, and compact statusline/tmux strings for bars.
//
// Nothing here imports the TUI, so the --once and --json paths never
// initialise a terminal UI and stay fast enough for cron.
package cli

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/seanperkins/sloppy-toppy/internal/agent"
	"github.com/seanperkins/sloppy-toppy/internal/provider"
)

func costCell(a *agent.Agent) string { return agent.CostCell(a) }
func ctxCell(a *agent.Agent) string  { return agent.CtxCell(a) }

// RenderTable formats agents as an aligned plain-text table using display cell widths.
func RenderTable(agents []*agent.Agent, now time.Time) string {
	var b strings.Builder
	fmt.Fprintf(&b, "%-18s%-26s%6s%8s%8s %-7s %-14s%8s  %s\n",
		"AGENT", "MODEL", "TOK/s", "CTX%", "$/HR", "STATE", "TOOL", "UPTIME", "TITLE")
	for _, a := range agents {
		title := a.Title
		if title == "" {
			title = a.SessionID
		}
		if a.SubagentCount > 0 {
			title = fmt.Sprintf("[+%d sub] %s", a.SubagentCount, title)
		}
		tool := a.LastTool
		if tool == "" {
			tool = "—"
		}
		fmt.Fprintf(&b, "%s%s%6s%8s%8s %-7s %s%8s  %s\n",
			agent.PadRight(a.Label(), 18),
			agent.PadRight(a.ShortModel(), 26),
			agent.FmtRate(a.TokRate),
			ctxCell(a),
			costCell(a),
			string(a.State),
			agent.PadRight(tool, 14),
			agent.FmtUptime(a.Uptime(now)),
			agent.Truncate(title, 48),
		)
	}
	return strings.TrimRight(b.String(), "\n")
}

// RenderQuotas formats rolling subscription quota headroom lines.
func RenderQuotas(snaps []*provider.QuotaSnapshot, now time.Time) string {
	var lines []string
	for _, q := range snaps {
		if q == nil || (q.Primary == nil && q.Secondary == nil) {
			continue
		}
		var parts []string
		if q.Primary != nil {
			parts = append(parts, formatQuotaWindow(q.Primary, now))
		}
		if q.Secondary != nil {
			parts = append(parts, formatQuotaWindow(q.Secondary, now))
		}
		lines = append(lines, fmt.Sprintf("%s: %s", agent.Sanitize(q.Provider), strings.Join(parts, " · ")))
	}
	return strings.Join(lines, "\n")
}

func formatQuotaWindow(w *provider.QuotaWindowSummary, now time.Time) string {
	label := w.Label
	if label == "" {
		label = "5h"
	}
	s := fmt.Sprintf("%s %.0f%%", label, w.UsedPercent)
	var meta []string
	if w.PaceKnown && w.TimeToLimit > 0 {
		meta = append(meta, "~"+agent.FmtUptime(w.TimeToLimit)+" at pace")
	}
	if !w.ResetsAt.IsZero() && w.ResetsAt.After(now) {
		meta = append(meta, "resets "+agent.FmtUptime(w.ResetsAt.Sub(now)))
	}
	if len(meta) > 0 {
		s += " (" + strings.Join(meta, " · ") + ")"
	}
	return s
}

// RenderSpend formats remote spend snapshots as trailing summary lines.
func RenderSpend(snaps []*provider.Snapshot) string {
	var lines []string
	for _, s := range snaps {
		if s == nil {
			continue
		}
		if s.Err != nil {
			lines = append(lines, fmt.Sprintf("%s: unavailable (%s)", agent.Sanitize(s.Source), agent.Sanitize(s.Err.Error())))
			continue
		}
		parts := []string{agent.Sanitize(s.Source) + ":"}
		if s.HasCredits {
			parts = append(parts, "$"+agent.FmtUSD(s.CreditsRemaining)+" left")
		}
		if s.RateKnown {
			parts = append(parts, "$"+agent.FmtCostRate(s.CostRate)+"/hr")
		} else {
			parts = append(parts, "$?/hr (needs a second poll)")
		}
		lines = append(lines, strings.Join(parts, " "))
	}
	return strings.Join(lines, "\n")
}

// RenderStatusline formats a compact, single-line summary for shell prompts,
// SketchyBar, or Waybar.
func RenderStatusline(agents []*agent.Agent, quotas []*provider.QuotaSnapshot, _ time.Time) string {
	live, stuck, maxCtx, costPerHr, knownCost, unknownCost := summarizeAgents(agents)
	parts := []string{fmt.Sprintf("%d agent%s", live, plural(live))}
	if live > 0 {
		switch {
		case knownCost == 0 && unknownCost > 0:
			parts = append(parts, "$?/hr")
		case unknownCost > 0:
			parts = append(parts, "$"+agent.FmtCostRate(costPerHr)+"+/hr")
		default:
			parts = append(parts, "$"+agent.FmtCostRate(costPerHr)+"/hr")
		}
		if maxCtx > 0 {
			parts = append(parts, fmt.Sprintf("max ctx %.0f%%", maxCtx))
		}
	}
	if stuck > 0 {
		parts = append(parts, fmt.Sprintf("%d STUCK", stuck))
	}
	for _, q := range quotas {
		if q != nil && q.Primary != nil {
			label := q.Primary.Label
			if label == "" {
				label = "5h"
			}
			parts = append(parts, fmt.Sprintf("%s %s %.0f%%", agent.Sanitize(q.Provider), label, q.Primary.UsedPercent))
		}
	}
	return strings.Join(parts, " · ")
}

// RenderTmux formats a compact tmux status-right string with tmux color tags.
func RenderTmux(agents []*agent.Agent, quotas []*provider.QuotaSnapshot, now time.Time) string {
	live, stuck, maxCtx, costPerHr, knownCost, unknownCost := summarizeAgents(agents)
	var parts []string
	parts = append(parts, fmt.Sprintf("#[fg=colour42]%d#[default]ag", live))
	if live > 0 {
		switch {
		case knownCost == 0 && unknownCost > 0:
			parts = append(parts, "$?/hr")
		case unknownCost > 0:
			parts = append(parts, "$"+agent.FmtCostRate(costPerHr)+"+/hr")
		default:
			parts = append(parts, "$"+agent.FmtCostRate(costPerHr)+"/hr")
		}
		if maxCtx >= 90 {
			parts = append(parts, fmt.Sprintf("#[fg=colour203,bold]ctx %.0f%%#[default]", maxCtx))
		} else if maxCtx >= 70 {
			parts = append(parts, fmt.Sprintf("#[fg=colour214]ctx %.0f%%#[default]", maxCtx))
		} else if maxCtx > 0 {
			parts = append(parts, fmt.Sprintf("ctx %.0f%%", maxCtx))
		}
	}
	if stuck > 0 {
		parts = append(parts, fmt.Sprintf("#[fg=colour203,bold]%d STUCK#[default]", stuck))
	}
	for _, q := range quotas {
		if q != nil && q.Primary != nil {
			color := "default"
			if q.Primary.UsedPercent >= 90 {
				color = "colour203,bold"
			} else if q.Primary.UsedPercent >= 70 {
				color = "colour214"
			}
			label := q.Primary.Label
			if label == "" {
				label = "5h"
			}
			parts = append(parts, fmt.Sprintf("#[fg=%s]%s %s %.0f%%#[default]", color, agent.Sanitize(q.Provider), label, q.Primary.UsedPercent))
		}
	}
	_ = now
	return strings.Join(parts, " ")
}

func summarizeAgents(agents []*agent.Agent) (live, stuck int, maxCtx, costPerHr float64, knownCost, unknownCost int) {
	for _, a := range agents {
		if a.State == agent.StateDone {
			continue
		}
		live++
		if a.State == agent.StateStuck {
			stuck++
		}
		if a.CtxWindow > 0 {
			if p := a.CtxPct(); p > maxCtx {
				maxCtx = p
			}
		}
		if a.CostSource.Known() {
			costPerHr += a.CostRate
			knownCost++
		} else {
			unknownCost++
		}
	}
	return
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

// AgentJSON is the stable JSON-lines shape emitted by --json.
type AgentJSON struct {
	Agent            string       `json:"agent"`
	Provider         string       `json:"provider"`
	Instance         string       `json:"instance"`
	SessionID        string       `json:"session_id"`
	Origin           string       `json:"origin"`
	Title            string       `json:"title"`
	Model            string       `json:"model"`
	State            string       `json:"state"`
	IdleSecs         float64      `json:"idle_seconds"`
	TokPerSec        float64      `json:"tokens_per_sec"`
	CostPerHr        float64      `json:"cost_per_hour"`
	CtxPct           float64      `json:"ctx_pct"`
	CtxUsed          int64        `json:"ctx_used"`
	CtxWindow        int64        `json:"ctx_window"`
	CtxExact         bool         `json:"ctx_exact"`
	Tokens           int64        `json:"total_tokens"`
	InputTokens      int64        `json:"input_tokens"`
	OutputTokens     int64        `json:"output_tokens"`
	CacheReadTokens  int64        `json:"cache_read_tokens"`
	CacheWriteTokens int64        `json:"cache_write_tokens"`
	ReasoningTokens  int64        `json:"reasoning_tokens"`
	CacheHitPct      *float64     `json:"cache_hit_pct,omitempty"`
	APICallCount     int64        `json:"api_call_count"`
	ToolCallCount    int64        `json:"tool_call_count"`
	SubagentCount    int          `json:"subagent_count,omitempty"`
	CostUSD          float64      `json:"cost_usd"`
	CostSource       string       `json:"cost_source"`
	UptimeSecs       float64      `json:"uptime_seconds"`
	StartedAt        string       `json:"started_at,omitempty"`
	LastActivityAt   string       `json:"last_activity_at,omitempty"`
	EndedAt          string       `json:"ended_at,omitempty"`
	EndReason        string       `json:"end_reason,omitempty"`
	Incomplete       bool         `json:"incomplete,omitempty"`
	LastTool         string       `json:"last_tool"`
	LastAction       string       `json:"last_action"`
	CWD              string       `json:"cwd,omitempty"`
	GitBranch        string       `json:"git_branch,omitempty"`
	OwnerPID         int          `json:"owner_pid,omitempty"`
	Quota            *agent.Quota `json:"quota,omitempty"`
}

// ToJSON converts an agent to its serialisable form, sanitizing all
// provider-supplied strings so piping to `jq -r` can never emit terminal escapes.
func ToJSON(a *agent.Agent, now time.Time) AgentJSON {
	var cacheHit *float64
	if pct, ok := a.CacheHitPct(); ok {
		v := round(pct, 1)
		cacheHit = &v
	}
	var started, lastAct, ended string
	if !a.StartedAt.IsZero() {
		started = a.StartedAt.UTC().Format(time.RFC3339)
	}
	if !a.LastActivityAt.IsZero() {
		lastAct = a.LastActivityAt.UTC().Format(time.RFC3339)
	}
	if !a.EndedAt.IsZero() {
		ended = a.EndedAt.UTC().Format(time.RFC3339)
	}
	return AgentJSON{
		Agent:            agent.Sanitize(a.Label()),
		Provider:         agent.Sanitize(a.Provider),
		Instance:         agent.Sanitize(a.Instance),
		SessionID:        agent.Sanitize(a.SessionID),
		Origin:           agent.Sanitize(a.Origin),
		Title:            agent.Sanitize(a.Title),
		Model:            agent.Sanitize(a.Model),
		State:            string(a.State),
		IdleSecs:         round(a.IdleSeconds, 1),
		TokPerSec:        round(a.TokRate, 2),
		CostPerHr:        round(a.CostRate, 4),
		CtxPct:           round(a.CtxPct(), 2),
		CtxUsed:          a.CtxUsed,
		CtxWindow:        a.CtxWindow,
		CtxExact:         a.CtxAccurate,
		Tokens:           a.BurnTokens(),
		InputTokens:      a.InputTokens,
		OutputTokens:     a.OutputTokens,
		CacheReadTokens:  a.CacheReadTokens,
		CacheWriteTokens: a.CacheWriteTokens,
		ReasoningTokens:  a.ReasoningTokens,
		CacheHitPct:      cacheHit,
		APICallCount:     a.APICallCount,
		ToolCallCount:    a.ToolCallCount,
		SubagentCount:    a.SubagentCount,
		CostUSD:          round(a.CostUSD, 6),
		CostSource:       string(a.CostSource),
		UptimeSecs:       round(a.Uptime(now).Seconds(), 1),
		StartedAt:        started,
		LastActivityAt:   lastAct,
		EndedAt:          ended,
		EndReason:        agent.Sanitize(a.EndReason),
		Incomplete:       a.Incomplete,
		LastTool:         agent.Sanitize(a.LastTool),
		LastAction:       agent.Sanitize(a.LastActionDesc),
		CWD:              agent.Sanitize(a.CWD),
		GitBranch:        agent.Sanitize(a.GitBranch),
		OwnerPID:         a.OwnerPID,
		Quota:            a.Quota,
	}
}

func round(v float64, places int) float64 {
	p := math.Pow10(places)
	return math.Round(v*p) / p
}
