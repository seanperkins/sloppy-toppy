// Package claudecode reads agent sessions from Claude Code's transcript files.
//
// Format verified on a live install (2026-08-04). Claude Code stores one JSONL
// transcript per session under ~/.claude/projects/<slug>/<uuid>.jsonl and
// optional subagent transcripts under <uuid>/subagents/agent-*.jsonl.
package claudecode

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

// DefaultBase is Claude Code's home directory.
const DefaultBase = "~/.claude"

// DefaultLookback bounds how far back a transcript may have been touched.
const DefaultLookback = 12 * time.Hour

// DefaultAssumeEndedAfter is how long an interactive transcript may sit quiet
// before the session is treated as finished.
const DefaultAssumeEndedAfter = time.Hour

// Provider polls Claude Code transcripts incrementally.
type Provider struct {
	Base             string
	Paths            []string
	PathSource       string
	Lookback         time.Duration
	AssumeEndedAfter time.Duration
	RollUpSubagents  bool
	StatuslineFile   string
	Catalog          *pricing.Catalog

	mu     sync.Mutex
	tail   *jsonl.TailCache
	states map[string]*fileSessionState
}

// New builds a Claude Code provider rooted at base.
func New(base string) *Provider {
	if base == "" {
		base = DefaultBase
	}
	return &Provider{
		Base:             base,
		Lookback:         DefaultLookback,
		AssumeEndedAfter: DefaultAssumeEndedAfter,
		RollUpSubagents:  true,
		tail:             jsonl.NewTailCache(),
		states:           map[string]*fileSessionState{},
	}
}

// Name implements provider.Provider.
func (p *Provider) Name() string { return "claude" }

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
		root := filepath.Join(jsonl.ExpandHome(b), "projects")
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
			Detail:     "projects directory not found",
		}
	}
	agents, _ := p.Poll(ctx, now)
	live := 0
	for _, a := range agents {
		if a.EndedAt.IsZero() {
			live++
		}
	}
	bridge := "not configured (run `sloppy-toppy statusline --install` for 5h/7d quotas)"
	if p.StatuslineFile != "" {
		if snap := ReadStatuslineSnapshot(jsonl.ExpandHome(p.StatuslineFile)); snap != nil {
			bridge = "active"
		}
	}
	return provider.DetectReport{
		Name:       p.Name(),
		Status:     provider.DetectOK,
		Path:       strings.Join(existing, ", "),
		PathSource: src,
		Detail:     fmt.Sprintf("%d live / %d recent · statusline bridge: %s", live, len(agents), bridge),
	}
}

// Quota implements provider.QuotaProvider using the opt-in statusline bridge.
func (p *Provider) Quota(_ context.Context, now time.Time) *provider.QuotaSnapshot {
	if p.StatuslineFile == "" {
		return nil
	}
	snap := ReadStatuslineSnapshot(jsonl.ExpandHome(p.StatuslineFile))
	if snap == nil {
		return nil
	}
	// Ignore stale captures older than 24 hours and drop expired windows.
	if !snap.CapturedAt.IsZero() && now.Sub(snap.CapturedAt) > 24*time.Hour {
		return nil
	}
	return snap.toQuotaSnapshot(now)
}

// presentField reports whether a JSON field was present and non-null without
// retaining megabytes of tool output in memory.
type presentField bool

func (pf *presentField) UnmarshalJSON(b []byte) error {
	*pf = len(b) > 0 && string(b) != "null"
	return nil
}

type record struct {
	Type        string        `json:"type"`
	Timestamp   string        `json:"timestamp"`
	SessionID   string        `json:"sessionId"`
	RequestID   string        `json:"requestId"`
	CWD         string        `json:"cwd"`
	GitBranch   string        `json:"gitBranch"`
	Entrypoint  string        `json:"entrypoint"`
	AITitle     string        `json:"aiTitle"`
	LastPrompt  string        `json:"lastPrompt"`
	IsSidechain bool          `json:"isSidechain"`
	IsMeta      bool          `json:"isMeta"`
	RowSource   string        `json:"rowSource"`
	AgentID     string        `json:"agentId"`
	Origin      *originField  `json:"origin"`
	Message     *messageField `json:"message"`
	ToolUseID   string        `json:"toolUseID"`
	ToolResult  presentField  `json:"toolUseResult"`
}

type originField struct {
	Kind string `json:"kind"`
}

type messageField struct {
	ID      string          `json:"id"`
	Model   string          `json:"model"`
	Usage   *usageField     `json:"usage"`
	Content json.RawMessage `json:"content"`
}

type contentBlock struct {
	Type      string          `json:"type"`
	ID        string          `json:"id"`
	ToolUseID string          `json:"tool_use_id"`
	Name      string          `json:"name"`
	Input     json.RawMessage `json:"input"`
}

const syntheticModel = "<synthetic>"

type cacheCreationBreakdown struct {
	Ephemeral5m int64 `json:"ephemeral_5m_input_tokens"`
	Ephemeral1h int64 `json:"ephemeral_1h_input_tokens"`
}

type usageField struct {
	InputTokens         int64                   `json:"input_tokens"`
	OutputTokens        int64                   `json:"output_tokens"`
	CacheReadTokens     int64                   `json:"cache_read_input_tokens"`
	CacheCreationTokens int64                   `json:"cache_creation_input_tokens"`
	CacheCreation       *cacheCreationBreakdown `json:"cache_creation"`
}

func (u *usageField) cacheWrite1h() int64 {
	if u.CacheCreation != nil && u.CacheCreation.Ephemeral1h > 0 {
		return u.CacheCreation.Ephemeral1h
	}
	return 0
}

func (u *usageField) cacheWriteTotal() int64 {
	if u.CacheCreationTokens > 0 {
		return u.CacheCreationTokens
	}
	if u.CacheCreation != nil {
		return u.CacheCreation.Ephemeral5m + u.CacheCreation.Ephemeral1h
	}
	return 0
}

func (u *usageField) prefixTokens() int64 {
	return u.InputTokens + u.CacheReadTokens + u.cacheWriteTotal() + u.OutputTokens
}

type usageBucket struct {
	Input        int64
	Output       int64
	CacheRead    int64
	CacheWrite   int64
	CacheWrite1h int64
}

type recordedCall struct {
	model        string
	input        int64
	output       int64
	cacheRead    int64
	cacheWrite   int64
	cacheWrite1h int64
}

type fileSessionState struct {
	sessionID       string
	parentSessionID string
	projectDir      string
	isSubagent      bool
	origin          string
	title           string
	model           string
	startedAt       time.Time
	lastActivityAt  time.Time
	cwd             string
	gitBranch       string
	lastTool        string
	lastActionDesc  string
	incomplete      bool
	sawAny          bool

	perModel  map[string]*usageBucket
	seenCalls map[string]recordedCall
	seenTools map[string]bool
	lastCall  *usageField
	calls     int64
	tools     int64
}

func newFileSessionState(path string) *fileSessionState {
	baseName := strings.TrimSuffix(filepath.Base(path), ".jsonl")
	dir := filepath.Dir(path)
	st := &fileSessionState{
		sessionID:  baseName,
		projectDir: dir,
		perModel:   map[string]*usageBucket{},
		seenCalls:  map[string]recordedCall{},
		seenTools:  map[string]bool{},
	}
	// Determine subagent linkage strictly from the validated filesystem layout
	// (<projectDir>/<parent-uuid>/subagents/agent-*.jsonl) so an untrusted
	// transcript in one project cannot attach to a parent in another.
	if filepath.Base(dir) == "subagents" {
		parentDir := filepath.Dir(dir)
		st.isSubagent = true
		st.parentSessionID = filepath.Base(parentDir)
		st.projectDir = filepath.Dir(parentDir)
	}
	return st
}

// Poll implements provider.Provider.
func (p *Provider) Poll(ctx context.Context, now time.Time) ([]*agent.Agent, error) {
	p.mu.Lock()
	if p.tail == nil {
		p.tail = jsonl.NewTailCache()
	}
	if p.states == nil {
		p.states = map[string]*fileSessionState{}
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
		root := filepath.Join(jsonl.ExpandHome(base), "projects")
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil //nolint:nilerr // partial results beat no results
			}
			if d.IsDir() || !strings.HasSuffix(path, ".jsonl") {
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

	type parsedItem struct {
		path  string
		state *fileSessionState
		agent *agent.Agent
	}
	var items []parsedItem
	for _, cand := range candidates {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
		st := p.updateFile(cand.path)
		if st == nil || !st.sawAny {
			continue
		}
		// Skip empty stub transcripts (e.g. temp-dir init files with no model,
		// no API calls, no tools, and no prompt) while keeping sessions that
		// stalled after receiving a prompt before their first assistant reply.
		if st.model == "" && st.calls == 0 && st.tools == 0 && st.title == "" {
			continue
		}
		a := p.materialize(cand.path, cand.modTime, st, now)
		items = append(items, parsedItem{path: cand.path, state: st, agent: a})
	}

	// Attach statusline quota if available.
	var sl *StatuslinePayload
	if p.StatuslineFile != "" {
		sl = ReadStatuslineSnapshot(jsonl.ExpandHome(p.StatuslineFile))
		if sl != nil && !sl.CapturedAt.IsZero() && now.Sub(sl.CapturedAt) > 24*time.Hour {
			sl = nil
		}
	}

	// Optionally roll up subagent transcripts into their parent session within
	// the same project directory.
	if p.RollUpSubagents {
		type parentKey struct{ projectDir, sessionID string }
		parents := map[parentKey]int{}
		perModelByIdx := map[int]map[string]*usageBucket{}
		var out []*agent.Agent
		var orphanSubs []parsedItem

		for _, it := range items {
			if it.state.isSubagent {
				orphanSubs = append(orphanSubs, it)
				continue
			}
			idx := len(out)
			out = append(out, it.agent)
			parents[parentKey{projectDir: it.state.projectDir, sessionID: it.agent.SessionID}] = idx
			perModelByIdx[idx] = cloneBuckets(it.state.perModel)
		}

		for _, sub := range orphanSubs {
			pk := parentKey{projectDir: sub.state.projectDir, sessionID: sub.state.parentSessionID}
			idx, ok := parents[pk]
			if !ok {
				out = append(out, sub.agent)
				continue
			}
			parent := out[idx]
			parent.SubagentCount++
			parent.InputTokens += sub.agent.InputTokens
			parent.OutputTokens += sub.agent.OutputTokens
			parent.CacheReadTokens += sub.agent.CacheReadTokens
			parent.CacheWriteTokens += sub.agent.CacheWriteTokens
			parent.CacheWrite1hTokens += sub.agent.CacheWrite1hTokens
			parent.APICallCount += sub.agent.APICallCount
			parent.ToolCallCount += sub.agent.ToolCallCount
			if sub.agent.Incomplete {
				parent.Incomplete = true
			}
			if sub.agent.LastActivityAt.After(parent.LastActivityAt) {
				parent.LastActivityAt = sub.agent.LastActivityAt
				if sub.agent.LastTool != "" {
					parent.LastTool = sub.agent.LastTool
				}
			}
			mergeBuckets(perModelByIdx[idx], sub.state.perModel)
		}

		cat := p.catalog()
		for idx, buckets := range perModelByIdx {
			if out[idx].SubagentCount > 0 {
				out[idx].CostUSD, out[idx].CostSource = pricePerModel(cat, buckets, now)
				p.applyInferredEnd(out[idx], now)
			}
		}
		applyStatusline(out, sl, now)
		return out, nil
	}

	out := make([]*agent.Agent, 0, len(items))
	for _, it := range items {
		out = append(out, it.agent)
	}
	applyStatusline(out, sl, now)
	return out, nil
}

func applyStatusline(agents []*agent.Agent, sl *StatuslinePayload, now time.Time) {
	if sl == nil {
		return
	}
	q := sl.toAgentQuota(now)
	for _, a := range agents {
		if q != nil {
			a.Quota = q
		}
		if sl.SessionID != "" && a.SessionID == sl.SessionID {
			if sl.Cost != nil && sl.Cost.TotalCostUSD > 0 {
				a.CostUSD = sl.Cost.TotalCostUSD
				a.CostSource = agent.CostReported
			}
		}
	}
}

func (p *Provider) updateFile(path string) *fileSessionState {
	p.mu.Lock()
	st := p.states[path]
	tail := p.tail
	p.mu.Unlock()

	_, err := tail.Read(path, jsonl.MaxLineBytes, func() {
		st = newFileSessionState(path)
	}, func(line []byte, truncated bool) {
		if st == nil {
			st = newFileSessionState(path)
		}
		if truncated {
			st.incomplete = true
		}
		if len(line) > 0 {
			if r, ok := decodeRecord(line); ok {
				st.sawAny = true
				applyRecord(st, r)
			}
		}
	})
	if err != nil && st != nil {
		st.incomplete = true
	}

	// Also handle a single-line file that had no trailing newline (e.g. partial write)
	// when tail cache did not advance because no '\n' existed yet.
	if st == nil {
		return nil
	}

	p.mu.Lock()
	p.states[path] = st
	p.mu.Unlock()
	return st
}

func (p *Provider) materialize(path string, modTime time.Time, st *fileSessionState, now time.Time) *agent.Agent {
	a := &agent.Agent{
		Provider:        "claude",
		SessionID:       st.sessionID,
		ParentSessionID: st.parentSessionID,
		IsSubagent:      st.isSubagent,
		Origin:          st.origin,
		Title:           st.title,
		Model:           st.model,
		StartedAt:       st.startedAt,
		LastActivityAt:  st.lastActivityAt,
		CWD:             st.cwd,
		GitBranch:       st.gitBranch,
		LastTool:        st.lastTool,
		LastActionDesc:  st.lastActionDesc,
		APICallCount:    st.calls,
		ToolCallCount:   st.tools,
		Incomplete:      st.incomplete,
	}

	if a.LastActivityAt.IsZero() {
		a.LastActivityAt = modTime
	}

	for _, u := range st.perModel {
		a.InputTokens += u.Input
		a.OutputTokens += u.Output
		a.CacheReadTokens += u.CacheRead
		a.CacheWriteTokens += u.CacheWrite
		a.CacheWrite1hTokens += u.CacheWrite1h
	}

	if a.CWD != "" {
		a.Instance = filepath.Base(a.CWD)
	} else {
		a.Instance = projectLabel(filepath.Dir(path))
	}

	if st.lastCall != nil {
		a.CtxUsed = st.lastCall.prefixTokens()
		a.CtxAccurate = true
	}
	cat := p.catalog()
	if w, ok := cat.ContextWindow(a.Model); ok {
		a.CtxWindow = w
	}

	a.CostUSD, a.CostSource = pricePerModel(cat, st.perModel, now)
	p.applyInferredEnd(a, now)

	if a.Title == "" {
		a.Title = a.SessionID
	}
	return a
}

func (p *Provider) applyInferredEnd(a *agent.Agent, now time.Time) {
	assumeEnded := p.AssumeEndedAfter
	if assumeEnded <= 0 {
		assumeEnded = DefaultAssumeEndedAfter
	}
	if a.IsInteractive() && now.Sub(a.LastActivityAt) > assumeEnded {
		a.EndedAt = a.LastActivityAt
		a.EndReason = "inferred: no transcript activity"
	} else {
		a.EndedAt = time.Time{}
		a.EndReason = ""
	}
}

func applyRecord(st *fileSessionState, r record) {
	if ts := jsonl.ParseTime(r.Timestamp); !ts.IsZero() {
		if st.startedAt.IsZero() || ts.Before(st.startedAt) {
			st.startedAt = ts
		}
		if ts.After(st.lastActivityAt) {
			st.lastActivityAt = ts
		}
	}
	if r.CWD != "" {
		st.cwd = r.CWD
	}
	if r.GitBranch != "" && r.GitBranch != "HEAD" {
		st.gitBranch = r.GitBranch
	}
	if r.AITitle != "" {
		st.title = r.AITitle
	} else if st.title == "" && r.LastPrompt != "" {
		st.title = jsonl.FirstLine(r.LastPrompt)
	}
	if r.Entrypoint != "" {
		st.origin = mapOrigin(r.Entrypoint, r.Origin)
	}

	// Count top-level toolUseID if present and clear any waiting hint.
	if r.ToolUseID != "" {
		if !st.seenTools[r.ToolUseID] {
			st.seenTools[r.ToolUseID] = true
			st.tools++
		}
		if strings.Contains(strings.ToLower(st.lastActionDesc), "wait") {
			st.lastActionDesc = ""
		}
	}

	if r.Message == nil {
		// Legacy user record with no message content but a bare toolUseResult.
		if bool(r.ToolResult) && r.ToolUseID == "" {
			st.tools++
			if strings.Contains(strings.ToLower(st.lastActionDesc), "wait") {
				st.lastActionDesc = ""
			}
		}
		return
	}

	// Extract tool_use and tool_result blocks from message.content.
	// Raw tool arguments (commands, URLs, queries) are deliberately NOT copied
	// into LastActionDesc to avoid leaking secrets into telemetry and to ensure
	// user-controlled text containing "wait" cannot suppress STUCK alerts.
	if len(r.Message.Content) > 0 && r.Message.Content[0] == '[' {
		var blocks []contentBlock
		if json.Unmarshal(r.Message.Content, &blocks) == nil {
			sawToolResultBlock := false
			for _, blk := range blocks {
				switch blk.Type {
				case "tool_use":
					if blk.Name == "" {
						continue
					}
					st.lastTool = blk.Name
					st.lastActionDesc = classifyToolAction(blk.Name)
					if blk.ID != "" {
						if !st.seenTools[blk.ID] {
							st.seenTools[blk.ID] = true
							st.tools++
						}
					} else {
						st.tools++
					}
				case "tool_result":
					sawToolResultBlock = true
					if blk.ToolUseID != "" && !st.seenTools[blk.ToolUseID] {
						st.seenTools[blk.ToolUseID] = true
						st.tools++
					}
					if strings.Contains(strings.ToLower(st.lastActionDesc), "wait") {
						st.lastActionDesc = ""
					}
				}
			}
			// If a user turn carried a bare toolUseResult without structured
			// tool_result blocks or top-level toolUseID, clear waiting state
			// without double-counting an already-counted tool_use.
			if !sawToolResultBlock && bool(r.ToolResult) && r.ToolUseID == "" {
				if strings.Contains(strings.ToLower(st.lastActionDesc), "wait") {
					st.lastActionDesc = ""
				}
			}
		}
	} else if st.title == "" && r.Type == "user" && !r.IsMeta && r.RowSource != "harness" && len(r.Message.Content) > 0 && r.Message.Content[0] == '"' {
		var prompt string
		if json.Unmarshal(r.Message.Content, &prompt) == nil && prompt != "" && !isHarnessUserText(prompt) {
			st.title = jsonl.FirstLine(prompt)
		}
	}

	// Ignore Claude Code's internal <synthetic> records completely so they
	// never clobber Model, zero CtxUsed, or inflate APICallCount.
	if r.Message.Model == syntheticModel {
		return
	}
	if r.Message.Model != "" {
		st.model = r.Message.Model
	}

	u := r.Message.Usage
	if u == nil {
		return
	}

	model := r.Message.Model
	if model == "" {
		model = st.model
	}

	cwTotal := u.cacheWriteTotal()
	cw1h := u.cacheWrite1h()

	// Dedupe streamed content blocks sharing (message.id, requestId), keeping
	// the max/latest token counts rather than the first block so streaming
	// output_tokens updates are never undercounted.
	key := r.Message.ID + "\x00" + r.RequestID
	if r.Message.ID != "" || r.RequestID != "" {
		if prev, seen := st.seenCalls[key]; seen {
			next := recordedCall{
				model:        prev.model,
				input:        max64(prev.input, u.InputTokens),
				output:       max64(prev.output, u.OutputTokens),
				cacheRead:    max64(prev.cacheRead, u.CacheReadTokens),
				cacheWrite:   max64(prev.cacheWrite, cwTotal),
				cacheWrite1h: max64(prev.cacheWrite1h, cw1h),
			}
			b := getBucket(st.perModel, prev.model)
			b.Input += next.input - prev.input
			b.Output += next.output - prev.output
			b.CacheRead += next.cacheRead - prev.cacheRead
			b.CacheWrite += next.cacheWrite - prev.cacheWrite
			b.CacheWrite1h += next.cacheWrite1h - prev.cacheWrite1h
			st.seenCalls[key] = next
			copied := &usageField{
				InputTokens:         next.input,
				OutputTokens:        next.output,
				CacheReadTokens:     next.cacheRead,
				CacheCreationTokens: next.cacheWrite,
			}
			st.lastCall = copied
			return
		}
		st.seenCalls[key] = recordedCall{
			model:        model,
			input:        u.InputTokens,
			output:       u.OutputTokens,
			cacheRead:    u.CacheReadTokens,
			cacheWrite:   cwTotal,
			cacheWrite1h: cw1h,
		}
	}

	b := getBucket(st.perModel, model)
	b.Input += u.InputTokens
	b.Output += u.OutputTokens
	b.CacheRead += u.CacheReadTokens
	b.CacheWrite += cwTotal
	b.CacheWrite1h += cw1h

	copied := *u
	copied.CacheCreationTokens = cwTotal
	st.lastCall = &copied
	st.calls++
}

func classifyToolAction(name string) string {
	lower := strings.ToLower(name)
	if strings.Contains(lower, "askuser") || strings.Contains(lower, "ask_user") || strings.Contains(lower, "approval") {
		return "waiting for user input (" + name + ")"
	}
	return name
}

func isHarnessUserText(s string) bool {
	trimmed := strings.TrimSpace(s)
	for _, prefix := range []string{"<local-command-caveat>", "<command-name>", "<local-command-stdout>", "<system-reminder>"} {
		if strings.HasPrefix(trimmed, prefix) {
			return true
		}
	}
	return false
}

func getBucket(m map[string]*usageBucket, model string) *usageBucket {
	b := m[model]
	if b == nil {
		b = &usageBucket{}
		m[model] = b
	}
	return b
}

func cloneBuckets(src map[string]*usageBucket) map[string]*usageBucket {
	out := make(map[string]*usageBucket, len(src))
	for k, v := range src {
		cp := *v
		out[k] = &cp
	}
	return out
}

func mergeBuckets(dst, src map[string]*usageBucket) {
	for k, v := range src {
		b := getBucket(dst, k)
		b.Input += v.Input
		b.Output += v.Output
		b.CacheRead += v.CacheRead
		b.CacheWrite += v.CacheWrite
		b.CacheWrite1h += v.CacheWrite1h
	}
}

func max64(a, b int64) int64 {
	if b > a {
		return b
	}
	return a
}

func pricePerModel(cat *pricing.Catalog, perModel map[string]*usageBucket, now time.Time) (float64, agent.CostSource) {
	var total float64
	priced := false
	for model, u := range perModel {
		usage := pricing.Usage{
			Input:        u.Input,
			Output:       u.Output,
			CacheRead:    u.CacheRead,
			CacheWrite:   u.CacheWrite,
			CacheWrite1h: u.CacheWrite1h,
		}
		if usage == (pricing.Usage{}) {
			continue
		}
		cost, known := cat.Estimate(model, usage, now)
		if !known {
			return 0, agent.CostUnknown
		}
		total += cost
		priced = true
	}
	if !priced {
		return 0, agent.CostUnknown
	}
	return total, agent.CostEstimated
}

func decodeRecord(line []byte) (record, bool) {
	var r record
	if err := json.Unmarshal(line, &r); err != nil {
		return r, false
	}
	return r, true
}

func mapOrigin(entrypoint string, origin *originField) string {
	if origin != nil && origin.Kind == "human" {
		return "interactive"
	}
	switch entrypoint {
	case "cli":
		return "interactive"
	case "sdk-cli", "sdk":
		return "sdk"
	default:
		return entrypoint
	}
}

func projectLabel(dir string) string {
	base := filepath.Base(dir)
	if base == "subagents" {
		base = filepath.Base(filepath.Dir(filepath.Dir(dir)))
	}
	if i := strings.LastIndex(base, "-"); i >= 0 && i+1 < len(base) {
		trimmed := strings.TrimLeft(base, "-")
		parts := strings.Split(trimmed, "-")
		if len(parts) > 0 {
			return parts[len(parts)-1]
		}
	}
	return base
}
