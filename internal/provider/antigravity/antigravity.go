// Package antigravity reads agent sessions from Antigravity conversation
// transcripts under ~/.gemini/antigravity/brain/<conversation-id>/.system_generated/logs/transcript.jsonl.
//
// Format verified on a live install (2026-12-06). Each PLANNER_RESPONSE record
// carries per-call input_tokens, cache_read_tokens, output_tokens, model, and
// tool_calls, so token sums and exact live context prefix are directly measured.
package antigravity

import (
	"context"
	"encoding/json"
	"fmt"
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

// DefaultBase is Antigravity's default app-data directory.
const DefaultBase = "~/.gemini/antigravity"

// DefaultLookback bounds how recently a conversation transcript must have been touched.
const DefaultLookback = 12 * time.Hour

// DefaultAssumeEndedAfter is how long an interactive conversation may sit quiet
// before being treated as finished.
const DefaultAssumeEndedAfter = time.Hour

// Provider polls Antigravity transcripts incrementally.
type Provider struct {
	Base             string
	Paths            []string
	PathSource       string
	Lookback         time.Duration
	AssumeEndedAfter time.Duration
	Catalog          *pricing.Catalog

	mu     sync.Mutex
	tail   *jsonl.TailCache
	states map[string]*convState
}

// New builds an Antigravity provider rooted at base.
func New(base string) *Provider {
	if base == "" {
		base = DefaultBase
	}
	return &Provider{
		Base:             base,
		Lookback:         DefaultLookback,
		AssumeEndedAfter: DefaultAssumeEndedAfter,
		tail:             jsonl.NewTailCache(),
		states:           map[string]*convState{},
	}
}

// Name implements provider.Provider.
func (p *Provider) Name() string { return "antigravity" }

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
		root := filepath.Join(jsonl.ExpandHome(b), "brain")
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
			Detail:     "brain directory not found",
		}
	}
	agents, _ := p.Poll(ctx, now)
	live := 0
	for _, a := range agents {
		if a.EndedAt.IsZero() {
			live++
		}
	}
	return provider.DetectReport{
		Name:       p.Name(),
		Status:     provider.DetectOK,
		Path:       strings.Join(existing, ", "),
		PathSource: src,
		Detail:     fmt.Sprintf("%d live / %d recent", live, len(agents)),
	}
}

type transcriptStep struct {
	StepIndex       int        `json:"step_index"`
	Source          string     `json:"source"`
	Type            string     `json:"type"`
	Status          string     `json:"status"`
	CreatedAt       string     `json:"created_at"`
	Content         string     `json:"content"`
	Model           string     `json:"model"`
	InputTokens     int64      `json:"input_tokens"`
	CacheReadTokens int64      `json:"cache_read_tokens"`
	OutputTokens    int64      `json:"output_tokens"`
	ToolCalls       []toolCall `json:"tool_calls"`
}

type toolCall struct {
	Name string            `json:"name"`
	Args map[string]string `json:"args"`
}

type convState struct {
	sessionID      string
	instance       string
	origin         string
	title          string
	model          string
	startedAt      time.Time
	lastActivityAt time.Time
	lastTool       string
	lastActionDesc string
	cwd            string
	incomplete     bool
	sawAny         bool

	perModel  map[string]*pricing.Usage
	lastCtx   int64
	hasCtx    bool
	apiCalls  int64
	toolCalls int64
}

func newConvState(convID string) *convState {
	inst := convID
	if len(inst) > 8 {
		inst = inst[:8]
	}
	return &convState{
		sessionID: convID,
		instance:  inst,
		perModel:  map[string]*pricing.Usage{},
	}
}

// Poll implements provider.Provider.
func (p *Provider) Poll(ctx context.Context, now time.Time) ([]*agent.Agent, error) {
	p.mu.Lock()
	if p.tail == nil {
		p.tail = jsonl.NewTailCache()
	}
	if p.states == nil {
		p.states = map[string]*convState{}
	}
	p.mu.Unlock()

	lookback := p.Lookback
	if lookback <= 0 {
		lookback = DefaultLookback
	}
	cutoff := now.Add(-lookback)

	type candidate struct {
		convID  string
		path    string
		modTime time.Time
	}
	var candidates []candidate
	seenPaths := map[string]bool{}

	for _, base := range p.bases() {
		brainDir := filepath.Join(jsonl.ExpandHome(base), "brain")
		entries, err := os.ReadDir(brainDir)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, err
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			convID := e.Name()
			txPath := filepath.Join(brainDir, convID, ".system_generated", "logs", "transcript.jsonl")
			info, err := os.Stat(txPath)
			if err != nil || info.IsDir() || info.ModTime().Before(cutoff) {
				continue
			}
			if !seenPaths[txPath] {
				seenPaths[txPath] = true
				candidates = append(candidates, candidate{convID: convID, path: txPath, modTime: info.ModTime()})
			}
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

	var out []*agent.Agent
	for _, cand := range candidates {
		select {
		case <-ctx.Done():
			return out, ctx.Err()
		default:
		}
		st := p.updateFile(cand.convID, cand.path)
		if st == nil || !st.sawAny {
			continue
		}
		out = append(out, p.materialize(cand.modTime, st, now))
	}
	return out, nil
}

func (p *Provider) updateFile(convID, path string) *convState {
	p.mu.Lock()
	st := p.states[path]
	tail := p.tail
	p.mu.Unlock()

	_, err := tail.Read(path, jsonl.MaxLineBytes, func() {
		st = newConvState(convID)
	}, func(line []byte, truncated bool) {
		if st == nil {
			st = newConvState(convID)
		}
		if truncated {
			st.incomplete = true
		}
		if len(line) > 0 {
			applyStep(st, line)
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

func applyStep(st *convState, line []byte) {
	var step transcriptStep
	if json.Unmarshal(line, &step) != nil {
		return
	}
	st.sawAny = true

	if ts := jsonl.ParseTime(step.CreatedAt); !ts.IsZero() {
		if st.startedAt.IsZero() || ts.Before(st.startedAt) {
			st.startedAt = ts
		}
		if ts.After(st.lastActivityAt) {
			st.lastActivityAt = ts
		}
	}

	switch step.Type {
	case "USER_INPUT":
		if st.origin == "" {
			if strings.EqualFold(step.Source, "USER_EXPLICIT") {
				st.origin = "interactive"
			} else if step.Source != "" {
				st.origin = strings.ToLower(step.Source)
			} else {
				st.origin = "agent"
			}
		}
		if st.title == "" && step.Content != "" {
			st.title = extractUserRequest(step.Content)
		}

	case "PLANNER_RESPONSE":
		if step.Model != "" {
			st.model = step.Model
		}
		st.apiCalls++
		if step.InputTokens > 0 || step.CacheReadTokens > 0 || step.OutputTokens > 0 {
			model := step.Model
			if model == "" {
				model = st.model
			}
			b := st.perModel[model]
			if b == nil {
				b = &pricing.Usage{}
				st.perModel[model] = b
			}
			b.Input += step.InputTokens
			b.CacheRead += step.CacheReadTokens
			b.Output += step.OutputTokens
			st.lastCtx = step.InputTokens + step.CacheReadTokens + step.OutputTokens
			st.hasCtx = true
		}
		for _, tc := range step.ToolCalls {
			if tc.Name == "" {
				continue
			}
			st.lastTool = tc.Name
			st.toolCalls++
			if tc.Name == "ask_question" {
				st.lastActionDesc = "waiting for user input (ask_question)"
			} else {
				st.lastActionDesc = tc.Name
			}
			if st.cwd == "" {
				if p := strings.Trim(tc.Args["Path"], `"`); strings.HasPrefix(p, "/") {
					st.cwd = filepath.Dir(p)
				}
			}
		}
	}
}

func extractUserRequest(content string) string {
	const openTag = "<USER_REQUEST>"
	const closeTag = "</USER_REQUEST>"
	if start := strings.Index(content, openTag); start >= 0 {
		rest := content[start+len(openTag):]
		if end := strings.Index(rest, closeTag); end >= 0 {
			return jsonl.FirstLine(strings.TrimSpace(rest[:end]))
		}
		return jsonl.FirstLine(strings.TrimSpace(rest))
	}
	return jsonl.FirstLine(content)
}

func (p *Provider) materialize(modTime time.Time, st *convState, now time.Time) *agent.Agent {
	a := &agent.Agent{
		Provider:       "antigravity",
		Instance:       st.instance,
		SessionID:      st.sessionID,
		Origin:         st.origin,
		Title:          st.title,
		Model:          st.model,
		StartedAt:      st.startedAt,
		LastActivityAt: st.lastActivityAt,
		LastTool:       st.lastTool,
		LastActionDesc: st.lastActionDesc,
		CWD:            st.cwd,
		APICallCount:   st.apiCalls,
		ToolCallCount:  st.toolCalls,
		Incomplete:     st.incomplete,
	}
	if a.LastActivityAt.IsZero() {
		a.LastActivityAt = modTime
	}

	for _, u := range st.perModel {
		a.InputTokens += u.Input
		a.OutputTokens += u.Output
		a.CacheReadTokens += u.CacheRead
	}
	if st.hasCtx {
		a.CtxUsed = st.lastCtx
		a.CtxAccurate = true
	}

	cat := p.catalog()
	if w, ok := cat.ContextWindow(a.Model); ok {
		a.CtxWindow = w
	}

	var total float64
	priced := false
	allKnown := true
	for model, u := range st.perModel {
		if *u == (pricing.Usage{}) {
			continue
		}
		cost, ok := cat.Estimate(model, *u, now)
		if !ok {
			allKnown = false
			break
		}
		total += cost
		priced = true
	}
	if allKnown && priced {
		a.CostUSD = total
		a.CostSource = agent.CostEstimated
	}

	assumeEnded := p.AssumeEndedAfter
	if assumeEnded <= 0 {
		assumeEnded = DefaultAssumeEndedAfter
	}
	if a.IsInteractive() && now.Sub(a.LastActivityAt) > assumeEnded {
		a.EndedAt = a.LastActivityAt
		a.EndReason = "inferred: no transcript activity"
	}
	if a.Title == "" {
		a.Title = a.SessionID
	}
	return a
}
