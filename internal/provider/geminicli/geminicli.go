// Package geminicli reads agent sessions from Gemini CLI chat files
// (~/.gemini/tmp/<project-hash>/chats/session-*.json).
package geminicli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"github.com/seanperkins/sloppy-toppy/internal/agent"
	"github.com/seanperkins/sloppy-toppy/internal/jsonl"
	"github.com/seanperkins/sloppy-toppy/internal/pricing"
	"github.com/seanperkins/sloppy-toppy/internal/provider"
)

// DefaultBase is Gemini CLI's home directory.
const DefaultBase = "~/.gemini"

// DefaultLookback bounds how recently a chat file must have been modified.
const DefaultLookback = 12 * time.Hour

// DefaultAssumeEndedAfter is how long an interactive session sits quiet before
// being marked inferred-ended.
const DefaultAssumeEndedAfter = time.Hour

// Provider polls Gemini CLI session files.
type Provider struct {
	Base             string
	Paths            []string
	PathSource       string
	Lookback         time.Duration
	AssumeEndedAfter time.Duration
	Catalog          *pricing.Catalog
}

// New builds a Gemini CLI provider rooted at base.
func New(base string) *Provider {
	if base == "" {
		base = DefaultBase
	}
	return &Provider{
		Base:             base,
		Lookback:         DefaultLookback,
		AssumeEndedAfter: DefaultAssumeEndedAfter,
	}
}

// Name implements provider.Provider.
func (p *Provider) Name() string { return "gemini" }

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

// Detect implements provider.Detector.
func (p *Provider) Detect(ctx context.Context, now time.Time) provider.DetectReport {
	bases := p.bases()
	src := p.PathSource
	if src == "" {
		src = "default"
	}
	var existing []string
	for _, b := range bases {
		root := filepath.Join(jsonl.ExpandHome(b), "tmp")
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
			Detail:     "tmp chats directory not found",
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

type sessionFile struct {
	SessionID   string        `json:"sessionId"`
	ProjectHash string        `json:"projectHash"`
	StartTime   string        `json:"startTime"`
	LastUpdated string        `json:"lastUpdated"`
	Messages    []chatMessage `json:"messages"`
}

type chatMessage struct {
	Type      string          `json:"type"`
	Timestamp string          `json:"timestamp"`
	Model     string          `json:"model"`
	Content   json.RawMessage `json:"content"`
	Tokens    *tokenStats     `json:"tokens"`
	ToolCalls []struct {
		Name string `json:"name"`
	} `json:"toolCalls"`
}

type tokenStats struct {
	Input    int64 `json:"input"`
	Output   int64 `json:"output"`
	Cached   int64 `json:"cached"`
	Thoughts int64 `json:"thoughts"`
	Tool     int64 `json:"tool"`
	Total    int64 `json:"total"`
}

// Poll implements provider.Provider.
func (p *Provider) Poll(ctx context.Context, now time.Time) ([]*agent.Agent, error) {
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
	for _, base := range p.bases() {
		root := filepath.Join(jsonl.ExpandHome(base), "tmp")
		err := filepath.WalkDir(root, func(path string, d fs.DirEntry, err error) error {
			if err != nil {
				return nil //nolint:nilerr
			}
			if d.IsDir() {
				return nil
			}
			if filepath.Base(filepath.Dir(path)) != "chats" {
				return nil
			}
			if !strings.HasSuffix(path, ".json") {
				return nil
			}
			info, err := d.Info()
			if err != nil || info.ModTime().Before(cutoff) {
				return nil
			}
			candidates = append(candidates, candidate{path: path, modTime: info.ModTime()})
			return nil
		})
		if err != nil && !os.IsNotExist(err) {
			return nil, err
		}
	}

	var out []*agent.Agent
	for _, cand := range candidates {
		select {
		case <-ctx.Done():
			return out, ctx.Err()
		default:
		}
		if a := p.parseFile(cand.path, cand.modTime, now); a != nil {
			out = append(out, a)
		}
	}
	return out, nil
}

const maxChatFileBytes = 32 << 20 // 32 MiB cap

func (p *Provider) parseFile(path string, modTime time.Time, now time.Time) *agent.Agent {
	f, err := os.OpenFile(path, os.O_RDONLY|syscall.O_NONBLOCK, 0)
	if err != nil {
		return nil
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil || !fi.Mode().IsRegular() {
		return nil
	}
	data, err := io.ReadAll(io.LimitReader(f, maxChatFileBytes))
	if err != nil || len(data) == 0 {
		return nil
	}
	var sf sessionFile
	if err := json.Unmarshal(data, &sf); err != nil {
		return nil
	}
	if len(sf.Messages) == 0 && sf.SessionID == "" {
		return nil
	}

	a := &agent.Agent{
		Provider:       "gemini",
		SessionID:      sf.SessionID,
		Instance:       shortHash(sf.ProjectHash, path),
		Origin:         "interactive",
		StartedAt:      jsonl.ParseTime(sf.StartTime),
		LastActivityAt: jsonl.ParseTime(sf.LastUpdated),
	}
	if a.SessionID == "" {
		a.SessionID = strings.TrimSuffix(filepath.Base(path), ".json")
	}

	perModel := map[string]*pricing.Usage{}
	var lastTokens *tokenStats

	for _, msg := range sf.Messages {
		if ts := jsonl.ParseTime(msg.Timestamp); !ts.IsZero() {
			if a.StartedAt.IsZero() || ts.Before(a.StartedAt) {
				a.StartedAt = ts
			}
			if ts.After(a.LastActivityAt) {
				a.LastActivityAt = ts
			}
		}
		if msg.Type == "user" && a.Title == "" {
			var txt string
			if json.Unmarshal(msg.Content, &txt) == nil && txt != "" {
				a.Title = jsonl.FirstLine(txt)
			}
		}
		if msg.Model != "" {
			a.Model = msg.Model
		}
		for _, tc := range msg.ToolCalls {
			if tc.Name != "" {
				a.LastTool = tc.Name
				a.ToolCallCount++
			}
		}
		if msg.Tokens != nil {
			a.APICallCount++
			in := msg.Tokens.Input - msg.Tokens.Cached
			if in < 0 {
				in = 0
			}
			a.InputTokens += in
			a.CacheReadTokens += msg.Tokens.Cached
			a.OutputTokens += msg.Tokens.Output
			a.ReasoningTokens += msg.Tokens.Thoughts

			m := msg.Model
			if m == "" {
				m = a.Model
			}
			b := perModel[m]
			if b == nil {
				b = &pricing.Usage{}
				perModel[m] = b
			}
			b.Input += in
			b.CacheRead += msg.Tokens.Cached
			b.Output += msg.Tokens.Output
			b.Reasoning += msg.Tokens.Thoughts

			cp := *msg.Tokens
			lastTokens = &cp
		}
	}

	if a.LastActivityAt.IsZero() {
		a.LastActivityAt = modTime
	}
	if lastTokens != nil {
		a.CtxUsed = lastTokens.Input + lastTokens.Output + lastTokens.Thoughts
		a.CtxAccurate = true
	}

	cat := p.catalog()
	if w, ok := cat.ContextWindow(a.Model); ok {
		a.CtxWindow = w
	}

	var totalCost float64
	priced := false
	allKnown := true
	for model, u := range perModel {
		if *u == (pricing.Usage{}) {
			continue
		}
		cost, ok := cat.Estimate(model, *u, now)
		if !ok {
			allKnown = false
			break
		}
		totalCost += cost
		priced = true
	}
	if allKnown && priced {
		a.CostUSD = totalCost
		a.CostSource = agent.CostEstimated
	}

	assumeEnded := p.AssumeEndedAfter
	if assumeEnded <= 0 {
		assumeEnded = DefaultAssumeEndedAfter
	}
	if a.IsInteractive() && now.Sub(a.LastActivityAt) > assumeEnded {
		a.EndedAt = a.LastActivityAt
		a.EndReason = "inferred: no chat activity"
	}
	if a.Title == "" {
		a.Title = a.SessionID
	}
	return a
}

func shortHash(h, path string) string {
	if h == "" {
		h = filepath.Base(filepath.Dir(filepath.Dir(path)))
	}
	if len(h) > 8 {
		return h[:8]
	}
	return h
}
