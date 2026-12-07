// Package hermes reads agent sessions from Hermes state databases.
//
// All access is strictly read-only: the DSN is opened with mode=ro and the
// adapter never issues a write.
package hermes

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	_ "modernc.org/sqlite" // pure-Go driver: no cgo, so binaries stay static

	"github.com/seanperkins/sloppy-toppy/internal/agent"
	"github.com/seanperkins/sloppy-toppy/internal/jsonl"
	"github.com/seanperkins/sloppy-toppy/internal/pricing"
	"github.com/seanperkins/sloppy-toppy/internal/provider"
)

// DefaultBase is where Hermes keeps its state unless told otherwise.
const DefaultBase = "~/.hermes"

// DefaultCtxWindow is used when a model is absent from both the context cache
// and the pricing catalog.
const DefaultCtxWindow = 128_000

type cachedDB struct {
	db  *sql.DB
	pid int
}

type cachedCtxFile struct {
	modTime time.Time
	values  map[string]int64
}

// Provider polls every live Hermes install under configured base directories.
type Provider struct {
	Base       string
	Paths      []string
	PathSource string
	DefaultCtx int64
	Catalog    *pricing.Catalog

	mu       sync.Mutex
	dbs      map[string]*cachedDB
	ctxCache map[string]*cachedCtxFile
}

// New builds a Hermes provider rooted at base.
func New(base string) *Provider {
	if base == "" {
		base = DefaultBase
	}
	return &Provider{
		Base:       base,
		DefaultCtx: DefaultCtxWindow,
		dbs:        map[string]*cachedDB{},
		ctxCache:   map[string]*cachedCtxFile{},
	}
}

// Name implements provider.Provider.
func (p *Provider) Name() string { return "hermes" }

// Close releases any cached read-only SQLite handles.
func (p *Provider) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	var firstErr error
	for k, c := range p.dbs {
		if err := c.db.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		delete(p.dbs, k)
	}
	return firstErr
}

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
	installs := p.Discover()
	if len(installs) == 0 {
		return provider.DetectReport{
			Name:       p.Name(),
			Status:     provider.DetectSkipped,
			Path:       strings.Join(bases, ", "),
			PathSource: src,
			Detail:     "no live gateway.pid found",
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
		Path:       strings.Join(bases, ", "),
		PathSource: src,
		Detail:     fmt.Sprintf("%d profile(s) · %d live / %d total sessions", len(installs), live, len(agents)),
	}
}

// Install is one discovered Hermes state directory with a live gateway.
type Install struct {
	Home       string
	StateDB    string
	Profile    string
	GatewayPID int
}

type pidFile struct {
	PID       int    `json:"pid"`
	Kind      string `json:"kind"`
	StartTime int64  `json:"start_time"`
	Home      string `json:"hermes_home"`
}

func processAlive(pid int) bool {
	if pid <= 0 {
		return false
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	err = proc.Signal(syscall.Signal(0))
	if err == nil {
		return true
	}
	return errors.Is(err, syscall.EPERM)
}

func readPIDFile(path string) (pidFile, error) {
	var pf pidFile
	data, err := os.ReadFile(path)
	if err != nil {
		return pf, err
	}
	if err := json.Unmarshal(data, &pf); err != nil {
		return pf, err
	}
	return pf, nil
}

// Discover returns every Hermes install that has a state DB and a live gateway.
func (p *Provider) Discover() []Install {
	var installs []Install
	seen := map[string]bool{}

	for _, rawBase := range p.bases() {
		base := jsonl.ExpandHome(rawBase)
		if inst, ok := loadInstall(base, "default"); ok && !seen[inst.StateDB] {
			seen[inst.StateDB] = true
			installs = append(installs, inst)
		}
		entries, err := os.ReadDir(filepath.Join(base, "profiles"))
		if err != nil {
			continue
		}
		for _, e := range entries {
			if !e.IsDir() {
				continue
			}
			dir := filepath.Join(base, "profiles", e.Name())
			if inst, ok := loadInstall(dir, e.Name()); ok && !seen[inst.StateDB] {
				seen[inst.StateDB] = true
				installs = append(installs, inst)
			}
		}
	}
	return installs
}

func loadInstall(dir, profile string) (Install, bool) {
	db := filepath.Join(dir, "state.db")
	if _, err := os.Stat(db); err != nil {
		return Install{}, false
	}
	pf, err := readPIDFile(filepath.Join(dir, "gateway.pid"))
	if err != nil || !processAlive(pf.PID) {
		return Install{}, false
	}
	return Install{
		Home:       dir,
		StateDB:    db,
		Profile:    profile,
		GatewayPID: pf.PID,
	}, true
}

const sessionCols = `
	id, source, model, started_at, ended_at, end_reason,
	input_tokens, output_tokens, cache_read_tokens, cache_write_tokens,
	reasoning_tokens, estimated_cost_usd, actual_cost_usd,
	last_activity_at, last_activity_description, title, cwd, git_branch,
	api_call_count, tool_call_count`

func readOnlyDSN(path string) string {
	abs, err := filepath.Abs(path)
	if err != nil {
		abs = path
	}
	u := url.URL{Scheme: "file", Path: abs}
	q := url.Values{}
	q.Set("mode", "ro")
	q.Set("_pragma", "busy_timeout(2000)")
	return u.String() + "?" + q.Encode()
}

func (p *Provider) openDB(inst Install) (*sql.DB, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.dbs == nil {
		p.dbs = map[string]*cachedDB{}
	}
	if c, ok := p.dbs[inst.StateDB]; ok && c.pid == inst.GatewayPID {
		return c.db, nil
	} else if ok {
		_ = c.db.Close()
		delete(p.dbs, inst.StateDB)
	}
	db, err := sql.Open("sqlite", readOnlyDSN(inst.StateDB))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	p.dbs[inst.StateDB] = &cachedDB{db: db, pid: inst.GatewayPID}
	return db, nil
}

// Poll implements provider.Provider, reading every live install.
func (p *Provider) Poll(ctx context.Context, now time.Time) ([]*agent.Agent, error) {
	installs := p.Discover()
	activeDBs := make(map[string]bool, len(installs))
	for _, inst := range installs {
		activeDBs[inst.StateDB] = true
	}
	// Close handles for gateways that exited.
	p.mu.Lock()
	for path, c := range p.dbs {
		if !activeDBs[path] {
			_ = c.db.Close()
			delete(p.dbs, path)
		}
	}
	p.mu.Unlock()

	var out []*agent.Agent
	var firstErr error
	for _, inst := range installs {
		agents, err := p.readInstall(ctx, inst, now)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("hermes %s: %w", inst.Profile, err)
			}
			continue
		}
		out = append(out, agents...)
	}
	return out, firstErr
}

func (p *Provider) readInstall(ctx context.Context, inst Install, now time.Time) ([]*agent.Agent, error) {
	db, err := p.openDB(inst)
	if err != nil {
		return nil, err
	}

	rows, err := db.QueryContext(ctx, "SELECT "+sessionCols+
		" FROM sessions WHERE model IS NOT NULL AND started_at IS NOT NULL")
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	ctxCache := p.getContextCache(inst.Home)
	cat := p.catalog()

	var agents []*agent.Agent
	var liveIDs []string
	for rows.Next() {
		var (
			id, source, model                    sql.NullString
			startedAt, endedAt, lastActivityAt   sql.NullFloat64
			endReason, lastDesc, title           sql.NullString
			cwd, gitBranch                       sql.NullString
			inTok, outTok, cacheRead, cacheWrite sql.NullInt64
			reasoning, apiCalls, toolCalls       sql.NullInt64
			estCost, actualCost                  sql.NullFloat64
		)
		if err := rows.Scan(
			&id, &source, &model, &startedAt, &endedAt, &endReason,
			&inTok, &outTok, &cacheRead, &cacheWrite,
			&reasoning, &estCost, &actualCost,
			&lastActivityAt, &lastDesc, &title, &cwd, &gitBranch,
			&apiCalls, &toolCalls,
		); err != nil {
			return nil, err
		}

		win := modelCtxWindow(model.String, ctxCache, 0)
		if win == 0 {
			if cw, ok := cat.ContextWindow(model.String); ok {
				win = cw
			} else {
				win = p.DefaultCtx
			}
		}

		a := &agent.Agent{
			Provider:         "hermes",
			Instance:         inst.Profile,
			SessionID:        id.String,
			Origin:           source.String,
			Title:            title.String,
			Model:            model.String,
			StartedAt:        epoch(startedAt),
			LastActivityAt:   epoch(lastActivityAt),
			EndedAt:          epoch(endedAt),
			EndReason:        endReason.String,
			InputTokens:      inTok.Int64,
			OutputTokens:     outTok.Int64,
			CacheReadTokens:  cacheRead.Int64,
			CacheWriteTokens: cacheWrite.Int64,
			ReasoningTokens:  reasoning.Int64,
			LastActionDesc:   lastDesc.String,
			CWD:              cwd.String,
			GitBranch:        gitBranch.String,
			APICallCount:     apiCalls.Int64,
			ToolCallCount:    toolCalls.Int64,
			OwnerPID:         inst.GatewayPID,
			CtxWindow:        win,
		}

		a.CtxUsed = a.InputTokens + a.OutputTokens + a.ReasoningTokens
		a.CtxAccurate = false

		// Prefer settled actual_cost_usd (> 0) over estimated_cost_usd so an
		// unsettled row defaulting to 0.0 never masks the live estimate.
		switch {
		case actualCost.Valid && actualCost.Float64 > 0:
			a.CostUSD, a.CostSource = actualCost.Float64, agent.CostReported
		case estCost.Valid:
			a.CostUSD, a.CostSource = estCost.Float64, agent.CostReported
		default:
			a.CostSource = agent.CostUnknown
		}

		if a.EndedAt.IsZero() && a.SessionID != "" {
			liveIDs = append(liveIDs, a.SessionID)
		}
		agents = append(agents, a)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	if len(liveIDs) > 0 {
		lastTools := readLastToolsForSessions(ctx, db, liveIDs)
		for _, a := range agents {
			if t, ok := lastTools[a.SessionID]; ok {
				a.LastTool = t
			}
		}
	}
	return agents, nil
}

// readLastToolsForSessions scopes the messages lookup to active session IDs so
// a large historical messages table is never full-scanned every 2s.
func readLastToolsForSessions(ctx context.Context, db *sql.DB, ids []string) map[string]string {
	out := map[string]string{}
	const batchSize = 200
	for start := 0; start < len(ids); start += batchSize {
		end := start + batchSize
		if end > len(ids) {
			end = len(ids)
		}
		batch := ids[start:end]
		placeholders := make([]string, len(batch))
		args := make([]any, len(batch))
		for i, id := range batch {
			placeholders[i] = "?"
			args[i] = id
		}
		inClause := strings.Join(placeholders, ",")
		query := fmt.Sprintf(`
			SELECT m.session_id, m.tool_name
			FROM messages m
			JOIN (
				SELECT session_id, MAX(id) AS max_id
				FROM messages
				WHERE session_id IN (%s) AND tool_name IS NOT NULL AND tool_name != ''
				GROUP BY session_id
			) latest ON m.id = latest.max_id`, inClause)

		rows, err := db.QueryContext(ctx, query, args...)
		if err != nil {
			return out
		}
		for rows.Next() {
			var sid, tool sql.NullString
			if err := rows.Scan(&sid, &tool); err != nil {
				break
			}
			out[sid.String] = tool.String
		}
		_ = rows.Close()
	}
	return out
}

func epoch(v sql.NullFloat64) time.Time {
	if !v.Valid || v.Float64 <= 0 {
		return time.Time{}
	}
	sec, frac := int64(v.Float64), v.Float64-float64(int64(v.Float64))
	return time.Unix(sec, int64(frac*1e9))
}

func (p *Provider) getContextCache(home string) map[string]int64 {
	path := filepath.Join(home, "context_length_cache.yaml")
	info, err := os.Stat(path)
	if err != nil {
		return nil
	}
	p.mu.Lock()
	if p.ctxCache == nil {
		p.ctxCache = map[string]*cachedCtxFile{}
	}
	if c, ok := p.ctxCache[path]; ok && c.modTime.Equal(info.ModTime()) {
		vals := c.values
		p.mu.Unlock()
		return vals
	}
	p.mu.Unlock()

	vals := loadContextCache(home)
	p.mu.Lock()
	p.ctxCache[path] = &cachedCtxFile{modTime: info.ModTime(), values: vals}
	p.mu.Unlock()
	return vals
}

func loadContextCache(home string) map[string]int64 {
	cache := map[string]int64{}
	data, err := os.ReadFile(filepath.Join(home, "context_length_cache.yaml"))
	if err != nil {
		return cache
	}
	for _, line := range strings.Split(string(data), "\n") {
		trimmed := strings.TrimSpace(line)
		if trimmed == "" || strings.HasPrefix(trimmed, "#") {
			continue
		}
		i := strings.LastIndex(trimmed, ":")
		if i < 0 {
			continue
		}
		key := strings.TrimSpace(trimmed[:i])
		val := strings.TrimSpace(trimmed[i+1:])
		if key == "" || val == "" {
			continue
		}
		n, err := strconv.ParseInt(val, 10, 64)
		if err != nil || n <= 0 {
			continue
		}
		cache[key] = n
	}
	return cache
}

func modelCtxWindow(model string, cache map[string]int64, fallback int64) int64 {
	if model == "" {
		return fallback
	}
	if n, ok := cache[model]; ok {
		return n
	}
	prefix := model + "@"
	for k, v := range cache {
		if strings.HasPrefix(k, prefix) {
			return v
		}
	}
	return fallback
}
