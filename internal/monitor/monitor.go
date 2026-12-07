// Package monitor polls every configured provider, derives rates by
// diffing cumulative counters across a sliding window, classifies agent state,
// and tracks spend and rolling quota headroom with pace forecasting.
package monitor

import (
	"context"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/seanperkins/sloppy-toppy/internal/agent"
	"github.com/seanperkins/sloppy-toppy/internal/provider"
)

// Defaults are the single source of truth for tuning knobs.
const (
	DefaultActiveIdle = 60 * time.Second
	DefaultStuckIdle  = 240 * time.Second
	DefaultRefresh    = 2 * time.Second

	// rateWindow bounds the sliding sample window used to smooth 2s polls
	// against 5–30s LLM API turn cadences without wild flicker.
	rateWindow = 30 * time.Second
)

// Config tunes a Monitor.
type Config struct {
	ActiveIdle time.Duration
	StuckIdle  time.Duration
	ShowEnded  bool
}

func (c Config) withDefaults() Config {
	if c.ActiveIdle <= 0 {
		c.ActiveIdle = DefaultActiveIdle
	}
	if c.StuckIdle <= 0 {
		c.StuckIdle = DefaultStuckIdle
	}
	return c
}

type rateSample struct {
	at     time.Time
	tokens float64
	cost   float64
}

type rateState struct {
	provider  string
	samples   []rateSample
	lastTok   float64
	lastCost  float64
	lastTokR  float64
	lastCostR float64
}

type quotaSample struct {
	at      time.Time
	usedPct float64
}

// Monitor polls providers and derives rates, state, spend, and quota pace.
type Monitor struct {
	cfg       Config
	providers []provider.Provider
	spends    []provider.Spend

	mu           sync.Mutex
	rates        map[string]*rateState
	lastPoll     time.Time
	spendCache   map[string]*provider.Snapshot
	spendPolled  map[string]time.Time
	spendPrev    map[string]float64
	spendPrevAt  map[string]time.Time
	quotaHistory map[string][]quotaSample
}

// New builds a Monitor over the given providers and spend sources.
func New(cfg Config, providers []provider.Provider, spends []provider.Spend) *Monitor {
	return &Monitor{
		cfg:          cfg.withDefaults(),
		providers:    providers,
		spends:       spends,
		rates:        map[string]*rateState{},
		spendCache:   map[string]*provider.Snapshot{},
		spendPolled:  map[string]time.Time{},
		spendPrev:    map[string]float64{},
		spendPrevAt:  map[string]time.Time{},
		quotaHistory: map[string][]quotaSample{},
	}
}

// Config returns the effective configuration safely across goroutines.
func (m *Monitor) Config() Config {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.cfg
}

// ProviderCount is how many providers are configured.
func (m *Monitor) ProviderCount() int { return len(m.providers) }

// Providers returns the configured provider slice.
func (m *Monitor) Providers() []provider.Provider { return m.providers }

// SetShowEnded toggles inclusion of finished sessions.
func (m *Monitor) SetShowEnded(v bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.cfg.ShowEnded = v
}

// Snapshot polls every provider concurrently and returns current agents with
// rates and state filled in.
func (m *Monitor) Snapshot(ctx context.Context, now time.Time) ([]*agent.Agent, []error) {
	type result struct {
		provider string
		agents   []*agent.Agent
		err      error
	}
	results := make([]result, len(m.providers))

	var wg sync.WaitGroup
	for i, p := range m.providers {
		wg.Add(1)
		go func(i int, p provider.Provider) {
			defer wg.Done()
			a, err := p.Poll(ctx, now)
			results[i] = result{provider: p.Name(), agents: a, err: err}
		}(i, p)
	}
	wg.Wait()

	var agents []*agent.Agent
	var errs []error
	agentOwner := map[string]string{}
	failedProviders := map[string]bool{}
	for _, r := range results {
		if r.err != nil {
			errs = append(errs, r.err)
			failedProviders[r.provider] = true
		}
		for _, a := range r.agents {
			agentOwner[a.Key()] = r.provider
		}
		agents = append(agents, r.agents...)
	}

	m.mu.Lock()
	showEnded := m.cfg.ShowEnded
	m.mu.Unlock()

	if !showEnded {
		live := agents[:0]
		for _, a := range agents {
			if a.EndedAt.IsZero() {
				live = append(live, a)
			}
		}
		agents = live
	}

	m.deriveRates(agents, agentOwner, failedProviders, now)
	for _, a := range agents {
		m.Classify(a, now)
	}
	return agents, errs
}

func (m *Monitor) deriveRates(agents []*agent.Agent, agentOwner map[string]string, failedProviders map[string]bool, now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()

	seen := make(map[string]bool, len(agents))
	for _, a := range agents {
		key := a.Key()
		seen[key] = true

		// Finished sessions are no longer burning tokens or dollars.
		if !a.EndedAt.IsZero() {
			a.TokRate = 0
			a.CostRate = 0
			continue
		}

		tokens := float64(a.BurnTokens())
		cost := a.CostUSD

		owner := agentOwner[key]
		if owner == "" {
			owner = a.Provider
		}
		st, existing := m.rates[key]
		if !existing {
			st = &rateState{
				provider: owner,
				samples:  []rateSample{{at: now, tokens: tokens, cost: cost}},
				lastTok:  tokens,
				lastCost: cost,
			}
			// First sighting: seed from lifetime average (never stored as a
			// sliding sample diff so the first real diff replaces it cleanly).
			if elapsed := now.Sub(a.StartedAt).Seconds(); !a.StartedAt.IsZero() && elapsed > 0 {
				a.TokRate = tokens / elapsed
				a.CostRate = cost / elapsed * 3600
				st.lastTokR = a.TokRate
				st.lastCostR = a.CostRate
			}
			m.rates[key] = st
			continue
		}

		// Same-instant refresh (dt <= 0): hold previous rate steady.
		lastSample := st.samples[len(st.samples)-1]
		if !now.After(lastSample.at) {
			a.TokRate, a.CostRate = st.lastTokR, st.lastCostR
			continue
		}

		// Counter reset beneath us: clamp to zero and reset sample window.
		if tokens < st.lastTok || cost < st.lastCost {
			st.samples = []rateSample{{at: now, tokens: tokens, cost: cost}}
			st.lastTok, st.lastCost = tokens, cost
			st.lastTokR, st.lastCostR = 0, 0
			a.TokRate, a.CostRate = 0, 0
			continue
		}

		st.samples = append(st.samples, rateSample{at: now, tokens: tokens, cost: cost})
		// Drop samples older than rateWindow while keeping at least the oldest
		// anchor right outside/inside the window so we always have >= 2 points.
		cutoff := now.Add(-rateWindow)
		for len(st.samples) > 2 && st.samples[1].at.Before(cutoff) {
			st.samples = st.samples[1:]
		}

		anchor := st.samples[0]
		dt := now.Sub(anchor.at).Seconds()
		if dt > 0 {
			tokR := max0((tokens - anchor.tokens) / dt)
			costR := max0((cost-anchor.cost)/dt) * 3600
			st.lastTokR, st.lastCostR = tokR, costR
		}
		st.lastTok, st.lastCost = tokens, cost
		a.TokRate, a.CostRate = st.lastTokR, st.lastCostR
	}

	// Prune vanished sessions, EXCEPT for providers that returned an error on
	// this tick (so transient failures never wipe active EMA/window baselines).
	for key, st := range m.rates {
		if !seen[key] && !failedProviders[st.provider] {
			delete(m.rates, key)
		}
	}
	m.lastPoll = now
}

func max0(v float64) float64 {
	if v < 0 {
		return 0
	}
	return v
}

// Classify assigns a lifecycle state to an agent.
func (m *Monitor) Classify(a *agent.Agent, now time.Time) {
	if !a.EndedAt.IsZero() {
		a.State = agent.StateDone
		if idle := now.Sub(a.EndedAt); idle > 0 {
			a.IdleSeconds = idle.Seconds()
		}
		return
	}
	if a.LastActivityAt.IsZero() {
		a.State = agent.StateIdle
		return
	}

	idle := now.Sub(a.LastActivityAt)
	if idle < 0 {
		idle = 0
	}
	a.IdleSeconds = idle.Seconds()

	cfg := m.Config()
	switch {
	case idle <= cfg.ActiveIdle:
		a.State = agent.StateActive
	case containsWait(a.LastActionDesc):
		a.State = agent.StateWaiting
	case idle > cfg.StuckIdle && !a.IsInteractive():
		a.State = agent.StateStuck
	default:
		a.State = agent.StateIdle
	}
}

func containsWait(desc string) bool {
	return strings.Contains(strings.ToLower(desc), "wait")
}

// QuotaSnapshots collects rolling subscription quota meters from all providers
// that implement provider.QuotaProvider, attaching pace forecasts when usage is rising.
func (m *Monitor) QuotaSnapshots(ctx context.Context, now time.Time) []*provider.QuotaSnapshot {
	var out []*provider.QuotaSnapshot
	for _, p := range m.providers {
		qp, ok := p.(provider.QuotaProvider)
		if !ok {
			continue
		}
		snap := qp.Quota(ctx, now)
		if snap == nil {
			continue
		}
		// Drop any window whose reset timestamp is already in the past.
		if snap.Primary != nil && !snap.Primary.ResetsAt.IsZero() && !snap.Primary.ResetsAt.After(now) {
			snap.Primary = nil
		}
		if snap.Secondary != nil && !snap.Secondary.ResetsAt.IsZero() && !snap.Secondary.ResetsAt.After(now) {
			snap.Secondary = nil
		}
		if snap.Primary == nil && snap.Secondary == nil {
			continue
		}
		m.enrichQuotaPace(snap, now)
		out = append(out, snap)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Provider < out[j].Provider })
	return out
}

func (m *Monitor) enrichQuotaPace(snap *provider.QuotaSnapshot, now time.Time) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if snap.Primary != nil {
		m.computeWindowPace(snap.Provider+":primary", snap.Primary, now)
	}
	if snap.Secondary != nil {
		m.computeWindowPace(snap.Provider+":secondary", snap.Secondary, now)
	}
}

func (m *Monitor) computeWindowPace(key string, w *provider.QuotaWindowSummary, now time.Time) {
	hist := m.quotaHistory[key]
	// Reset history if usage dropped (a quota window reset).
	if len(hist) > 0 && w.UsedPercent < hist[len(hist)-1].usedPct {
		hist = nil
	}
	if len(hist) == 0 || now.After(hist[len(hist)-1].at) {
		hist = append(hist, quotaSample{at: now, usedPct: w.UsedPercent})
	}
	// Keep up to 1 hour of pace history.
	cutoff := now.Add(-time.Hour)
	for len(hist) > 2 && hist[1].at.Before(cutoff) {
		hist = hist[1:]
	}
	m.quotaHistory[key] = hist

	if len(hist) < 2 || w.UsedPercent >= 100 {
		return
	}
	first := hist[0]
	dt := now.Sub(first.at)
	dPct := w.UsedPercent - first.usedPct
	if dt <= 0 || dPct <= 0.01 {
		return
	}
	remainingPct := 100.0 - w.UsedPercent
	secsToLimit := (remainingPct / dPct) * dt.Seconds()
	if secsToLimit > 0 {
		w.TimeToLimit = time.Duration(secsToLimit * float64(time.Second))
		w.PaceKnown = true
	}
}

// SpendSnapshots fetches remote spend sources, honouring each source's interval.
func (m *Monitor) SpendSnapshots(ctx context.Context, now time.Time) []*provider.Snapshot {
	var due []provider.Spend
	m.mu.Lock()
	for _, s := range m.spends {
		last, ok := m.spendPolled[s.Name()]
		if !ok || now.Sub(last) >= s.Interval() {
			due = append(due, s)
		}
	}
	m.mu.Unlock()

	if len(due) > 0 {
		fetched := make([]*provider.Snapshot, len(due))
		var wg sync.WaitGroup
		for i, s := range due {
			wg.Add(1)
			go func(i int, s provider.Spend) {
				defer wg.Done()
				snap, err := s.Fetch(ctx)
				if err != nil {
					fetched[i] = &provider.Snapshot{Source: s.Name(), Err: err, FetchedAt: now}
					return
				}
				if snap != nil {
					snap.Source = s.Name()
					snap.FetchedAt = now
				}
				fetched[i] = snap
			}(i, s)
		}
		wg.Wait()

		m.mu.Lock()
		for i, s := range due {
			m.spendPolled[s.Name()] = now
			snap := fetched[i]
			if snap == nil {
				delete(m.spendCache, s.Name())
				continue
			}
			if prev, ok := m.spendPrev[s.Name()]; ok && snap.Err == nil {
				if since, ok := m.spendPrevAt[s.Name()]; ok {
					if elapsed := now.Sub(since).Hours(); elapsed > 0 {
						snap.CostRate = max0(snap.SpentTotal-prev) / elapsed
						snap.RateKnown = true
					}
				}
			}
			if snap.Err == nil {
				m.spendPrev[s.Name()] = snap.SpentTotal
				m.spendPrevAt[s.Name()] = now
			}
			m.spendCache[s.Name()] = snap
		}
		m.mu.Unlock()
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	out := make([]*provider.Snapshot, 0, len(m.spendCache))
	for _, s := range m.spends {
		if snap, ok := m.spendCache[s.Name()]; ok {
			out = append(out, snap)
		}
	}
	return out
}
