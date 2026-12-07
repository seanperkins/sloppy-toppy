// Package opencode reads agent sessions from OpenCode's SQLite database
// (~/.local/share/opencode/opencode.db) in strictly read-only mode.
package opencode

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"time"

	_ "modernc.org/sqlite"

	"github.com/seanperkins/sloppy-toppy/internal/agent"
	"github.com/seanperkins/sloppy-toppy/internal/jsonl"
	"github.com/seanperkins/sloppy-toppy/internal/pricing"
	"github.com/seanperkins/sloppy-toppy/internal/provider"
)

// DefaultBase is OpenCode's default data directory.
const DefaultBase = "~/.local/share/opencode"

// DefaultLookback bounds how recently an OpenCode session must have been updated.
const DefaultLookback = 12 * time.Hour

// DefaultAssumeEndedAfter is how long an interactive session sits quiet before
// being marked inferred-ended.
const DefaultAssumeEndedAfter = time.Hour

// Provider polls OpenCode's read-only SQLite database.
type Provider struct {
	Base             string
	Paths            []string
	PathSource       string
	Lookback         time.Duration
	AssumeEndedAfter time.Duration
	Catalog          *pricing.Catalog

	mu  sync.Mutex
	dbs map[string]*sql.DB
}

// New builds an OpenCode provider rooted at base (directory containing opencode.db
// or direct path to a .db file).
func New(base string) *Provider {
	if base == "" {
		base = DefaultBase
	}
	return &Provider{
		Base:             base,
		Lookback:         DefaultLookback,
		AssumeEndedAfter: DefaultAssumeEndedAfter,
		dbs:              map[string]*sql.DB{},
	}
}

// Name implements provider.Provider.
func (p *Provider) Name() string { return "opencode" }

// Close releases cached read-only SQLite handles.
func (p *Provider) Close() error {
	p.mu.Lock()
	defer p.mu.Unlock()
	var firstErr error
	for k, db := range p.dbs {
		if err := db.Close(); err != nil && firstErr == nil {
			firstErr = err
		}
		delete(p.dbs, k)
	}
	return firstErr
}

func (p *Provider) dbPaths() []string {
	raw := p.Paths
	if len(raw) == 0 {
		if p.Base != "" {
			raw = []string{p.Base}
		} else {
			raw = []string{DefaultBase}
		}
	}
	out := make([]string, 0, len(raw))
	for _, b := range raw {
		exp := jsonl.ExpandHome(b)
		if strings.HasSuffix(exp, ".db") || strings.HasSuffix(exp, ".sqlite") {
			out = append(out, exp)
		} else {
			out = append(out, filepath.Join(exp, "opencode.db"))
		}
	}
	return out
}

func (p *Provider) catalog() *pricing.Catalog {
	if p.Catalog != nil {
		return p.Catalog
	}
	return pricing.Default()
}

// Detect implements provider.Detector.
func (p *Provider) Detect(ctx context.Context, now time.Time) provider.DetectReport {
	paths := p.dbPaths()
	src := p.PathSource
	if src == "" {
		src = "default"
	}
	var existing []string
	for _, path := range paths {
		if info, err := os.Stat(path); err == nil && !info.IsDir() {
			existing = append(existing, path)
		}
	}
	if len(existing) == 0 {
		return provider.DetectReport{
			Name:       p.Name(),
			Status:     provider.DetectSkipped,
			Path:       strings.Join(paths, ", "),
			PathSource: src,
			Detail:     "opencode.db not found",
		}
	}
	agents, err := p.Poll(ctx, now)
	if err != nil {
		return provider.DetectReport{
			Name:       p.Name(),
			Status:     provider.DetectError,
			Path:       strings.Join(existing, ", "),
			PathSource: src,
			Detail:     err.Error(),
		}
	}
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

func (p *Provider) openDB(path string) (*sql.DB, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.dbs == nil {
		p.dbs = map[string]*sql.DB{}
	}
	if db, ok := p.dbs[path]; ok {
		return db, nil
	}
	db, err := sql.Open("sqlite", readOnlyDSN(path))
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	p.dbs[path] = db
	return db, nil
}

type messageData struct {
	Role       string  `json:"role"`
	ModelID    string  `json:"modelID"`
	ProviderID string  `json:"providerID"`
	Cost       float64 `json:"cost"`
	Model      *struct {
		ModelID    string `json:"modelID"`
		ProviderID string `json:"providerID"`
	} `json:"model"`
	Tokens *struct {
		Input     int64 `json:"input"`
		Output    int64 `json:"output"`
		Reasoning int64 `json:"reasoning"`
		Cache     *struct {
			Read  int64 `json:"read"`
			Write int64 `json:"write"`
		} `json:"cache"`
	} `json:"tokens"`
}

type partData struct {
	Type string `json:"type"`
	Tool string `json:"tool"`
}

// Poll implements provider.Provider.
func (p *Provider) Poll(ctx context.Context, now time.Time) ([]*agent.Agent, error) {
	lookback := p.Lookback
	if lookback <= 0 {
		lookback = DefaultLookback
	}
	cutoffMs := now.Add(-lookback).UnixMilli()
	assumeEnded := p.AssumeEndedAfter
	if assumeEnded <= 0 {
		assumeEnded = DefaultAssumeEndedAfter
	}

	var out []*agent.Agent
	var firstErr error
	for _, dbPath := range p.dbPaths() {
		if _, err := os.Stat(dbPath); err != nil {
			continue
		}
		agents, err := p.readDB(ctx, dbPath, cutoffMs, assumeEnded, now)
		if err != nil {
			if firstErr == nil {
				firstErr = fmt.Errorf("opencode: %w", err)
			}
			continue
		}
		out = append(out, agents...)
	}
	return out, firstErr
}

func (p *Provider) readDB(ctx context.Context, dbPath string, cutoffMs int64, assumeEnded time.Duration, now time.Time) ([]*agent.Agent, error) {
	db, err := p.openDB(dbPath)
	if err != nil {
		return nil, err
	}

	rows, err := db.QueryContext(ctx,
		`SELECT id, title, directory, time_created, time_updated FROM session WHERE time_updated >= ?`,
		cutoffMs)
	if err != nil {
		return nil, err
	}
	defer rows.Close()

	var sessions []*agent.Agent
	var ids []string
	byID := map[string]*agent.Agent{}
	for rows.Next() {
		var id, title, dir sql.NullString
		var createdMs, updatedMs sql.NullInt64
		if err := rows.Scan(&id, &title, &dir, &createdMs, &updatedMs); err != nil {
			return nil, err
		}
		a := &agent.Agent{
			Provider:       "opencode",
			SessionID:      id.String,
			Origin:         "interactive",
			Title:          title.String,
			CWD:            dir.String,
			StartedAt:      msTime(createdMs),
			LastActivityAt: msTime(updatedMs),
		}
		if a.CWD != "" {
			a.Instance = filepath.Base(a.CWD)
		} else {
			a.Instance = "default"
		}
		sessions = append(sessions, a)
		ids = append(ids, a.SessionID)
		byID[a.SessionID] = a
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if len(ids) == 0 {
		return nil, nil
	}

	// Read messages for the selected sessions.
	reportedCost := map[string]bool{}
	placeholders := make([]string, len(ids))
	args := make([]any, len(ids))
	for i, id := range ids {
		placeholders[i] = "?"
		args[i] = id
	}
	inClause := strings.Join(placeholders, ",")

	msgRows, err := db.QueryContext(ctx,
		fmt.Sprintf(`SELECT session_id, data FROM message WHERE session_id IN (%s) ORDER BY time_created ASC`, inClause),
		args...)
	if err != nil {
		return nil, fmt.Errorf("querying opencode messages: %w", err)
	}
	defer msgRows.Close()
	for msgRows.Next() {
		var sid, raw sql.NullString
		if err := msgRows.Scan(&sid, &raw); err != nil {
			for _, s := range sessions {
				s.Incomplete = true
			}
			return sessions, fmt.Errorf("scanning opencode message: %w", err)
		}
		a, ok := byID[sid.String]
		if !ok || raw.String == "" {
			continue
		}
		var md messageData
		if json.Unmarshal([]byte(raw.String), &md) != nil {
			a.Incomplete = true
			continue
		}
		model := md.ModelID
		if model == "" && md.Model != nil {
			model = md.Model.ModelID
		}
		if model != "" {
			a.Model = model
		}
		if md.Role == "assistant" {
			a.APICallCount++
		}
		if md.Cost > 0 {
			a.CostUSD += md.Cost
			reportedCost[sid.String] = true
		}
		if md.Tokens != nil {
			var cRead, cWrite int64
			if md.Tokens.Cache != nil {
				cRead = md.Tokens.Cache.Read
				cWrite = md.Tokens.Cache.Write
			}
			a.InputTokens += md.Tokens.Input
			a.OutputTokens += md.Tokens.Output
			a.ReasoningTokens += md.Tokens.Reasoning
			a.CacheReadTokens += cRead
			a.CacheWriteTokens += cWrite
			a.CtxUsed = md.Tokens.Input + cRead + cWrite + md.Tokens.Output
			a.CtxAccurate = true
		}
	}
	if err := msgRows.Err(); err != nil {
		for _, s := range sessions {
			s.Incomplete = true
		}
		return sessions, fmt.Errorf("reading opencode messages: %w", err)
	}

	// Read tool parts if the part table exists; mark incomplete on scan/iteration errors.
	partRows, err := db.QueryContext(ctx,
		fmt.Sprintf(`SELECT session_id, data FROM part WHERE session_id IN (%s) ORDER BY time_created ASC`, inClause),
		args...)
	if err == nil {
		defer partRows.Close()
		for partRows.Next() {
			var sid, raw sql.NullString
			if err := partRows.Scan(&sid, &raw); err != nil {
				for _, s := range sessions {
					s.Incomplete = true
				}
				break
			}
			a, ok := byID[sid.String]
			if !ok || raw.String == "" {
				continue
			}
			var pd partData
			if json.Unmarshal([]byte(raw.String), &pd) != nil {
				continue
			}
			if pd.Type == "tool" && pd.Tool != "" {
				a.LastTool = pd.Tool
				a.ToolCallCount++
			}
		}
		if err := partRows.Err(); err != nil {
			for _, s := range sessions {
				s.Incomplete = true
			}
		}
	}

	cat := p.catalog()
	for _, a := range sessions {
		if w, ok := cat.ContextWindow(a.Model); ok {
			a.CtxWindow = w
		}
		if reportedCost[a.SessionID] {
			a.CostSource = agent.CostReported
		} else if a.Model != "" && (a.InputTokens > 0 || a.OutputTokens > 0 || a.CacheReadTokens > 0) {
			if cost, ok := cat.Estimate(a.Model, pricing.Usage{
				Input:      a.InputTokens,
				Output:     a.OutputTokens,
				CacheRead:  a.CacheReadTokens,
				CacheWrite: a.CacheWriteTokens,
				Reasoning:  a.ReasoningTokens,
			}, now); ok {
				a.CostUSD = cost
				a.CostSource = agent.CostEstimated
			}
		}
		if a.IsInteractive() && !a.LastActivityAt.IsZero() && now.Sub(a.LastActivityAt) > assumeEnded {
			a.EndedAt = a.LastActivityAt
			a.EndReason = "inferred: no db activity"
		}
		if a.Title == "" {
			a.Title = a.SessionID
		}
	}

	return sessions, nil
}

func msTime(v sql.NullInt64) time.Time {
	if !v.Valid || v.Int64 <= 0 {
		return time.Time{}
	}
	return time.UnixMilli(v.Int64)
}
