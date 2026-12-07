// Package codex reads agent sessions from Codex rollout transcripts.
//
// Format verified on a live install (2026-08-04). Codex writes one JSONL
// rollout per session under ~/.codex/sessions/YYYY/MM/DD/rollout-*.jsonl.
package codex

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	"github.com/seanperkins/sloppy-toppy/internal/agent"
	"github.com/seanperkins/sloppy-toppy/internal/jsonl"
	"github.com/seanperkins/sloppy-toppy/internal/pricing"
	"github.com/seanperkins/sloppy-toppy/internal/provider"
)

// DefaultBase is Codex's home directory.
const DefaultBase = "~/.codex"

// DefaultLookback bounds how recently a rollout must have been written.
const DefaultLookback = 12 * time.Hour

// DefaultAssumeEndedAfter is how long an interactive rollout may sit quiet
// before the session is treated as finished.
const DefaultAssumeEndedAfter = time.Hour

// Provider polls Codex rollouts incrementally.
type Provider struct {
	Base             string
	Paths            []string
	PathSource       string
	Lookback         time.Duration
	AssumeEndedAfter time.Duration
	Catalog          *pricing.Catalog

	mu          sync.Mutex
	tail        *jsonl.TailCache
	states      map[string]*rolloutState
	latestQuota *provider.QuotaSnapshot
}

// New builds a Codex provider rooted at base.
func New(base string) *Provider {
	if base == "" {
		base = DefaultBase
	}
	return &Provider{
		Base:             base,
		Lookback:         DefaultLookback,
		AssumeEndedAfter: DefaultAssumeEndedAfter,
		tail:             jsonl.NewTailCache(),
		states:           map[string]*rolloutState{},
	}
}

// Name implements provider.Provider.
func (p *Provider) Name() string { return "codex" }

func (p *Provider) bases() []string {
	if len(p.Paths) > 0 {
		return p.Paths
	}
	if p.Base != "" {
		return []string{p.Base}
	}
	return []string{DefaultBase}
}

func (p *Provider) catalog() *pricing.Catalog {
	if p.Catalog != nil {
		return p.Catalog
	}
	return pricing.Default()
}

// Detect implements provider.Detector for `sloppy-toppy doctor`.
func (p *Provider) Detect(ctx context.Context, now time.Time) provider.DetectReport {
	bases := p.bases()
	src := p.PathSource
	if src == "" {
		src = "default"
	}
	var existing []string
	for _, b := range bases {
		root := filepath.Join(jsonl.ExpandHome(b), "sessions")
		if info, err := os.Stat(root); err == nil && info.IsDir() {
			existing = append(existing, b)
		}
	}
	if len(existing) == 0 {
		return provider.DetectReport{
			Name:       p.Name(),
			Status:     provider.DetectSkipped,
			Path:       strings.Join(bases, ", "),
			PathSource: src,
			Detail:     "sessions directory not found",
		}
	}
	agents, _ := p.Poll(ctx, now)
	live := 0
	for _, a := range agents {
		if a.EndedAt.IsZero() {
			live++
		}
	}
	detail := fmt.Sprintf("%d live / %d recent", live, len(agents))
	if q := p.Quota(ctx, now); q != nil && q.Primary != nil {
		detail += fmt.Sprintf(" · rate_limits: 5h %.0f%%", q.Primary.UsedPercent)
	}
	return provider.DetectReport{
		Name:       p.Name(),
		Status:     provider.DetectOK,
		Path:       strings.Join(existing, ", "),
		PathSource: src,
		Detail:     detail,
	}
}

// Quota implements provider.QuotaProvider returning the freshest non-expired
// Codex rate-limit snapshot seen in rollouts.
func (p *Provider) Quota(_ context.Context, now time.Time) *provider.QuotaSnapshot {
	p.mu.Lock()
	q := p.latestQuota
	p.mu.Unlock()
	return filterExpiredQuotaSnapshot(q, now)
}

func filterExpiredQuotaSnapshot(q *provider.QuotaSnapshot, now time.Time) *provider.QuotaSnapshot {
	if q == nil {
		return nil
	}
	out := &provider.QuotaSnapshot{
		Provider:  q.Provider,
		UpdatedAt: q.UpdatedAt,
	}
	if q.Primary != nil && (q.Primary.ResetsAt.IsZero() || q.Primary.ResetsAt.After(now)) {
		cp := *q.Primary
		out.Primary = &cp
	}
	if q.Secondary != nil && (q.Secondary.ResetsAt.IsZero() || q.Secondary.ResetsAt.After(now)) {
		cp := *q.Secondary
		out.Secondary = &cp
	}
	if out.Primary == nil && out.Secondary == nil {
		return nil
	}
	return out
}

type rolloutRecord struct {
	Type      string          `json:"type"`
	Timestamp string          `json:"timestamp"`
	Payload   json.RawMessage `json:"payload"`
}

type sessionMeta struct {
	ID         string   `json:"id"`
	SessionID  string   `json:"session_id"`
	CWD        string   `json:"cwd"`
	Originator string   `json:"originator"`
	Source     string   `json:"source"`
	CLIVersion string   `json:"cli_version"`
	Timestamp  string   `json:"timestamp"`
	Git        *gitMeta `json:"git"`
}

type gitMeta struct {
	Branch string `json:"branch"`
}

type rateLimitWindow struct {
	UsedPercent   float64 `json:"used_percent"`
	ResetsAt      int64   `json:"resets_at"`
	WindowMinutes int64   `json:"window_minutes"`
}

type tokenCount struct {
	Type string `json:"type"`
	Info *struct {
		TotalTokenUsage *codexUsage `json:"total_token_usage"`
		LastTokenUsage  *codexUsage `json:"last_token_usage"`
		ModelCtxWindow  int64       `json:"model_context_window"`
	} `json:"info"`
	RateLimits *struct {
		Primary   *rateLimitWindow `json:"primary"`
		Secondary *rateLimitWindow `json:"secondary"`
	} `json:"rate_limits"`
}

type codexUsage struct {
	InputTokens     int64 `json:"input_tokens"`
	CachedInput     int64 `json:"cached_input_tokens"`
	CacheWriteInput int64 `json:"cache_write_input_tokens"`
	OutputTokens    int64 `json:"output_tokens"`
	ReasoningOutput int64 `json:"reasoning_output_tokens"`
	TotalTokens     int64 `json:"total_tokens"`
}

func (u *codexUsage) componentsAgree() bool {
	if u.TotalTokens == 0 {
		return true
	}
	return u.InputTokens+u.OutputTokens == u.TotalTokens
}

func clampNonNegative(v int64) int64 {
	if v < 0 {
		return 0
	}
	return v
}

type turnContext struct {
	Model  string `json:"model"`
	CWD    string `json:"cwd"`
	Effort string `json:"effort"`
}

type eventPayload struct {
	Type    string `json:"type"`
	Message string `json:"message"`
}

type responseItemPayload struct {
	Type      string `json:"type"`
	Name      string `json:"name"`
	Arguments string `json:"arguments"`
}

type rolloutState struct {
	sessionID      string
	instance       string
	origin         string
	title          string
	model          string
	cwd            string
	gitBranch      string
	startedAt      time.Time
	lastActivityAt time.Time
	ctxWindow      int64
	lastTool       string
	lastActionDesc string
	apiCalls       int64
	toolCalls      int64
	incomplete     bool
	sawAny         bool

	lastTotals *codexUsage
	lastCall   *codexUsage
	perModel   map[string]*pricing.Usage
	quota      *agent.Quota
	quotaAt    time.Time
}

func newRolloutState() *rolloutState {
	return &rolloutState{
		perModel: map[string]*pricing.Usage{},
	}
}

// Poll implements provider.Provider.
func (p *Provider) Poll(ctx context.Context, now time.Time) ([]*agent.Agent, error) {
	p.mu.Lock()
	if p.tail == nil {
		p.tail = jsonl.NewTailCache()
	}
	if p.states == nil {
		p.states = map[string]*rolloutState{}
	}
	p.mu.Unlock()

	lookback := p.Lookback
	if lookback <= 0 {
		lookback = DefaultLookback
	}
	cutoff := now.Add(-lookback)

	type candidate struct {
		path    string
		modTime time.Time
	}
	var candidates []candidate
	seenPaths := map[string]bool{}

	for _, base := range p.bases() {
		root := filepath.Join(jsonl.ExpandHome(base), "sessions")
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil //nolint:nilerr // skip unreadable dirs, keep walking
			}
			// Do NOT prune by YYYY/MM/DD folder name: `codex resume` keeps
			// appending to a rollout under its original creation-date directory,
			// so only the file's own ModTime is authoritative.
			if d.IsDir() {
				return nil
			}
			if !strings.HasSuffix(path, ".jsonl") || !strings.HasPrefix(filepath.Base(path), "rollout-") {
				return nil
			}
			info, err := d.Info()
			if err != nil || info.ModTime().Before(cutoff) {
				return nil
			}
			if !seenPaths[path] {
				seenPaths[path] = true
				candidates = append(candidates, candidate{path: path, modTime: info.ModTime()})
			}
			return nil
		})
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
	}

	p.mu.Lock()
	p.tail.Prune(seenPaths)
	for path := range p.states {
		if !seenPaths[path] {
			delete(p.states, path)
		}
	}
	p.mu.Unlock()

	var agents []*agent.Agent
	var freshestQuota *provider.QuotaSnapshot
	var freshestAt time.Time

	for _, cand := range candidates {
		select {
		case <-ctx.Done():
			return agents, ctx.Err()
		default:
		}
		st := p.updateFile(cand.path)
		if st == nil || !st.sawAny {
			continue
		}
		a := p.materialize(cand.path, cand.modTime, st, now)
		agents = append(agents, a)

		if st.quota != nil && (freshestQuota == nil || st.quotaAt.After(freshestAt)) {
			freshestAt = st.quotaAt
			freshestQuota = quotaToSnapshot(st.quota, st.quotaAt)
		}
	}

	if freshestQuota != nil {
		p.mu.Lock()
		p.latestQuota = freshestQuota
		p.mu.Unlock()
	}

	return agents, nil
}

func (p *Provider) updateFile(path string) *rolloutState {
	p.mu.Lock()
	st := p.states[path]
	tail := p.tail
	p.mu.Unlock()

	_, err := tail.Read(path, jsonl.MaxLineBytes, func() {
		st = newRolloutState()
	}, func(line []byte, truncated bool) {
		if st == nil {
			st = newRolloutState()
		}
		if truncated {
			st.incomplete = true
		}
		if len(line) > 0 {
			applyRolloutLine(st, line)
		}
	})
	if err != nil && st != nil {
		st.incomplete = true
	}
	if st == nil {
		return nil
	}

	p.mu.Lock()
	p.states[path] = st
	p.mu.Unlock()
	return st
}

func applyRolloutLine(st *rolloutState, line []byte) {
	var r rolloutRecord
	if err := json.Unmarshal(line, &r); err != nil {
		return
	}
	st.sawAny = true

	ts := jsonl.ParseTime(r.Timestamp)
	if !ts.IsZero() {
		if st.startedAt.IsZero() || ts.Before(st.startedAt) {
			st.startedAt = ts
		}
		if ts.After(st.lastActivityAt) {
			st.lastActivityAt = ts
		}
	}

	switch r.Type {
	case "session_meta":
		var m sessionMeta
		if json.Unmarshal(r.Payload, &m) != nil {
			return
		}
		if m.SessionID != "" {
			st.sessionID = m.SessionID
		} else if m.ID != "" {
			st.sessionID = m.ID
		}
		if m.CWD != "" {
			st.cwd = m.CWD
			if st.instance == "" {
				st.instance = filepath.Base(m.CWD)
			}
		}
		if m.Git != nil && m.Git.Branch != "" {
			st.gitBranch = m.Git.Branch
		}
		if m.Source != "" {
			st.origin = mapOrigin(m.Source)
		} else if m.Originator != "" {
			st.origin = mapOrigin(m.Originator)
		}

	case "turn_context":
		var tc turnContext
		if json.Unmarshal(r.Payload, &tc) == nil {
			if tc.Model != "" {
				st.model = tc.Model
			}
			if tc.CWD != "" && st.cwd == "" {
				st.cwd = tc.CWD
			}
		}

	case "response_item":
		var ri responseItemPayload
		if json.Unmarshal(r.Payload, &ri) != nil {
			return
		}
		switch ri.Type {
		case "function_call", "custom_tool_call", "local_shell_call":
			name := ri.Name
			if name == "" {
				name = ri.Type
			}
			st.lastTool = name
			st.lastActionDesc = name
			st.toolCalls++
		}

	case "event_msg":
		var probe struct {
			Type string `json:"type"`
		}
		if json.Unmarshal(r.Payload, &probe) != nil {
			return
		}
		switch probe.Type {
		case "token_count":
			var tc tokenCount
			if json.Unmarshal(r.Payload, &tc) != nil {
				return
			}
			if tc.Info != nil {
				if tc.Info.TotalTokenUsage != nil {
					addModelDelta(st, tc.Info.TotalTokenUsage)
					cp := *tc.Info.TotalTokenUsage
					st.lastTotals = &cp
					st.apiCalls++
				}
				if tc.Info.LastTokenUsage != nil {
					cp := *tc.Info.LastTokenUsage
					st.lastCall = &cp
				}
				if tc.Info.ModelCtxWindow > 0 {
					st.ctxWindow = tc.Info.ModelCtxWindow
				}
			}
			if tc.RateLimits != nil && (tc.RateLimits.Primary != nil || tc.RateLimits.Secondary != nil) {
				st.quota = parseQuota(tc.RateLimits.Primary, tc.RateLimits.Secondary)
				if !ts.IsZero() {
					st.quotaAt = ts
				}
			}
		case "user_message":
			var ev eventPayload
			if json.Unmarshal(r.Payload, &ev) == nil && st.title == "" && ev.Message != "" {
				st.title = jsonl.FirstLine(ev.Message)
			}
		case "exec_approval_request", "apply_patch_approval_request":
			st.lastActionDesc = "waiting for user approval"
		}
	}
}

func addModelDelta(st *rolloutState, cur *codexUsage) {
	// Even when st.model is not yet known (token_count before turn_context),
	// record the delta under key "" so priceRollout reports CostUnknown rather
	// than silently pricing only later tokens as a complete total.
	model := st.model
	curIn := clampNonNegative(cur.InputTokens - cur.CachedInput - cur.CacheWriteInput)
	curOut := clampNonNegative(cur.OutputTokens - cur.ReasoningOutput)

	var prevIn, prevCached, prevCW, prevOut, prevReas int64
	if st.lastTotals != nil {
		prevIn = clampNonNegative(st.lastTotals.InputTokens - st.lastTotals.CachedInput - st.lastTotals.CacheWriteInput)
		prevCached = st.lastTotals.CachedInput
		prevCW = st.lastTotals.CacheWriteInput
		prevOut = clampNonNegative(st.lastTotals.OutputTokens - st.lastTotals.ReasoningOutput)
		prevReas = st.lastTotals.ReasoningOutput
	}

	b := st.perModel[model]
	if b == nil {
		b = &pricing.Usage{}
		st.perModel[model] = b
	}
	b.Input += clampNonNegative(curIn - prevIn)
	b.CacheRead += clampNonNegative(cur.CachedInput - prevCached)
	b.CacheWrite += clampNonNegative(cur.CacheWriteInput - prevCW)
	b.Output += clampNonNegative(curOut - prevOut)
	b.Reasoning += clampNonNegative(cur.ReasoningOutput - prevReas)
}

func parseQuota(primary, secondary *rateLimitWindow) *agent.Quota {
	q := &agent.Quota{}
	if primary != nil {
		var resetPtr *time.Time
		if primary.ResetsAt > 0 {
			t := time.Unix(primary.ResetsAt, 0)
			resetPtr = &t
		}
		winSecs := primary.WindowMinutes * 60
		if winSecs <= 0 {
			winSecs = 5 * 3600
		}
		q.Primary = &agent.QuotaWindow{
			Label:       formatWindowLabel(winSecs, "5h"),
			UsedPercent: primary.UsedPercent,
			ResetsAt:    resetPtr,
			WindowSecs:  winSecs,
			Source:      "official",
		}
	}
	if secondary != nil {
		var resetPtr *time.Time
		if secondary.ResetsAt > 0 {
			t := time.Unix(secondary.ResetsAt, 0)
			resetPtr = &t
		}
		winSecs := secondary.WindowMinutes * 60
		if winSecs <= 0 {
			winSecs = 7 * 24 * 3600
		}
		q.Secondary = &agent.QuotaWindow{
			Label:       formatWindowLabel(winSecs, "7d"),
			UsedPercent: secondary.UsedPercent,
			ResetsAt:    resetPtr,
			WindowSecs:  winSecs,
			Source:      "official",
		}
	}
	return q
}

func formatWindowLabel(secs int64, fallback string) string {
	if secs <= 0 {
		return fallback
	}
	if secs%86400 == 0 {
		return fmt.Sprintf("%dd", secs/86400)
	}
	if secs%3600 == 0 {
		return fmt.Sprintf("%dh", secs/3600)
	}
	return fallback
}

func quotaToSnapshot(q *agent.Quota, updatedAt time.Time) *provider.QuotaSnapshot {
	if q == nil {
		return nil
	}
	snap := &provider.QuotaSnapshot{
		Provider:  "codex",
		UpdatedAt: updatedAt,
	}
	if q.Primary != nil {
		var reset time.Time
		if q.Primary.ResetsAt != nil {
			reset = *q.Primary.ResetsAt
		}
		snap.Primary = &provider.QuotaWindowSummary{
			Label:       q.Primary.Label,
			UsedPercent: q.Primary.UsedPercent,
			ResetsAt:    reset,
			Source:      q.Primary.Source,
		}
	}
	if q.Secondary != nil {
		var reset time.Time
		if q.Secondary.ResetsAt != nil {
			reset = *q.Secondary.ResetsAt
		}
		snap.Secondary = &provider.QuotaWindowSummary{
			Label:       q.Secondary.Label,
			UsedPercent: q.Secondary.UsedPercent,
			ResetsAt:    reset,
			Source:      q.Secondary.Source,
		}
	}
	return snap
}

func (p *Provider) materialize(path string, modTime time.Time, st *rolloutState, now time.Time) *agent.Agent {
	a := &agent.Agent{
		Provider:       "codex",
		SessionID:      st.sessionID,
		Instance:       st.instance,
		Origin:         st.origin,
		Title:          st.title,
		Model:          st.model,
		CWD:            st.cwd,
		GitBranch:      st.gitBranch,
		StartedAt:      st.startedAt,
		LastActivityAt: st.lastActivityAt,
		CtxWindow:      st.ctxWindow,
		LastTool:       st.lastTool,
		LastActionDesc: st.lastActionDesc,
		APICallCount:   st.apiCalls,
		ToolCallCount:  st.toolCalls,
		Quota:          st.quota,
		Incomplete:     st.incomplete,
	}

	if a.SessionID == "" {
		a.SessionID = strings.TrimSuffix(filepath.Base(path), ".jsonl")
	}
	if a.Instance == "" && a.CWD != "" {
		a.Instance = filepath.Base(a.CWD)
	}
	if a.LastActivityAt.IsZero() {
		a.LastActivityAt = modTime
	}

	if st.lastTotals != nil {
		// Both cached_input_tokens and cache_write_input_tokens are breakdowns
		// within input_tokens (total_tokens == input_tokens + output_tokens).
		a.InputTokens = clampNonNegative(st.lastTotals.InputTokens - st.lastTotals.CachedInput - st.lastTotals.CacheWriteInput)
		a.CacheReadTokens = st.lastTotals.CachedInput
		a.CacheWriteTokens = st.lastTotals.CacheWriteInput
		a.OutputTokens = clampNonNegative(st.lastTotals.OutputTokens - st.lastTotals.ReasoningOutput)
		a.ReasoningTokens = st.lastTotals.ReasoningOutput

		if !st.lastTotals.componentsAgree() {
			a.Incomplete = true
		}
	}

	if st.lastCall != nil {
		// CacheWriteInput is already inside lastCall.InputTokens; do not add it again.
		a.CtxUsed = st.lastCall.InputTokens + st.lastCall.OutputTokens
		a.CtxAccurate = true
	}

	cat := p.catalog()
	if a.CtxWindow == 0 && a.Model != "" {
		if w, ok := cat.ContextWindow(a.Model); ok {
			a.CtxWindow = w
		}
	}

	a.CostUSD, a.CostSource = priceRollout(cat, st, a, now)

	assumeEnded := p.AssumeEndedAfter
	if assumeEnded <= 0 {
		assumeEnded = DefaultAssumeEndedAfter
	}
	if a.IsInteractive() && now.Sub(a.LastActivityAt) > assumeEnded {
		a.EndedAt = a.LastActivityAt
		a.EndReason = "inferred: no rollout activity"
	}

	if a.Title == "" {
		a.Title = a.SessionID
	}
	return a
}

func priceRollout(cat *pricing.Catalog, st *rolloutState, a *agent.Agent, now time.Time) (float64, agent.CostSource) {
	if len(st.perModel) > 0 {
		var total float64
		priced := false
		for model, u := range st.perModel {
			if *u == (pricing.Usage{}) {
				continue
			}
			cost, known := cat.Estimate(model, *u, now)
			if !known {
				return 0, agent.CostUnknown
			}
			total += cost
			priced = true
		}
		if priced {
			return total, agent.CostEstimated
		}
	}
	cost, known := cat.Estimate(a.Model, pricing.Usage{
		Input:      a.InputTokens,
		Output:     a.OutputTokens,
		CacheRead:  a.CacheReadTokens,
		CacheWrite: a.CacheWriteTokens,
		Reasoning:  a.ReasoningTokens,
	}, now)
	if known {
		return cost, agent.CostEstimated
	}
	return 0, agent.CostUnknown
}

func mapOrigin(src string) string {
	switch strings.ToLower(src) {
	case "vscode", "cli", "tui", "terminal", "codex_cli_rs", "codex-cli":
		return "interactive"
	default:
		return src
	}
}
