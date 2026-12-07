package monitor

import (
	"context"
	"errors"
	"sync"
	"testing"
	"time"

	"github.com/seanperkins/sloppy-toppy/internal/agent"
	"github.com/seanperkins/sloppy-toppy/internal/provider"
)

type fakeSpend struct {
	name     string
	interval time.Duration
	snaps    []*provider.Snapshot
	errs     []error
	calls    int
}

func (f *fakeSpend) Name() string            { return f.name }
func (f *fakeSpend) Interval() time.Duration { return f.interval }
func (f *fakeSpend) Fetch(context.Context) (*provider.Snapshot, error) {
	idx := f.calls
	f.calls++
	if idx < len(f.errs) && f.errs[idx] != nil {
		return nil, f.errs[idx]
	}
	if idx < len(f.snaps) {
		if f.snaps[idx] == nil {
			return nil, nil
		}
		cp := *f.snaps[idx]
		return &cp, nil
	}
	return nil, nil
}

type fakeQuotaProvider struct {
	fakeProvider
	quota *provider.QuotaSnapshot
}

func (f *fakeQuotaProvider) Quota(context.Context, time.Time) *provider.QuotaSnapshot {
	if f.quota == nil {
		return nil
	}
	cp := *f.quota
	if f.quota.Primary != nil {
		p := *f.quota.Primary
		cp.Primary = &p
	}
	return &cp
}

func TestSpendSnapshotsIntervalRateAndTransientError(t *testing.T) {
	fs := &fakeSpend{
		name:     "openrouter",
		interval: 60 * time.Second,
		snaps: []*provider.Snapshot{
			{SpentTotal: 10.0, CreditsRemaining: 40.0, HasCredits: true},
			nil, // overridden by err
			{SpentTotal: 12.0, CreditsRemaining: 38.0, HasCredits: true},
		},
		errs: []error{nil, errors.New("429 rate limited"), nil},
	}
	m := New(Config{}, nil, []provider.Spend{fs})
	ctx := context.Background()
	t0 := time.Unix(1000, 0)

	// Poll 1: RateKnown must be false (only 1 sample).
	got := m.SpendSnapshots(ctx, t0)
	if len(got) != 1 || got[0].RateKnown {
		t.Fatalf("first spend poll = %+v, want 1 snap with RateKnown=false", got)
	}

	// Within interval: cached, no second HTTP fetch.
	_ = m.SpendSnapshots(ctx, t0.Add(30*time.Second))
	if fs.calls != 1 {
		t.Fatalf("calls = %d, want 1 (interval not elapsed)", fs.calls)
	}

	// Poll 2 (t0+60s): transient 429 error.
	got = m.SpendSnapshots(ctx, t0.Add(60*time.Second))
	if len(got) != 1 || got[0].Err == nil {
		t.Fatalf("error poll = %+v, want Err != nil", got)
	}

	// Poll 3 (t0+120s): $2 spent across 120s since last SUCCESS (t0) = $60/hr,
	// NOT $120/hr (which would be wrong if measured from the failed attempt at t0+60s).
	got = m.SpendSnapshots(ctx, t0.Add(120*time.Second))
	if len(got) != 1 || !got[0].RateKnown {
		t.Fatalf("recovery poll = %+v, want RateKnown=true", got)
	}
	if !approx(got[0].CostRate, 60.0, 0.01) {
		t.Fatalf("CostRate = %v, want 60.0 ($2 over 2min)", got[0].CostRate)
	}
}

func TestEndedSessionHasZeroBurnRate(t *testing.T) {
	ended := newAgent("cli", func(a *agent.Agent) {
		a.InputTokens = 50000
		a.CostUSD = 1.50
		a.CostSource = agent.CostEstimated
		a.EndedAt = time.Unix(1500, 0)
	})
	m := New(Config{ShowEnded: true}, []provider.Provider{&fakeProvider{name: "test", agents: []*agent.Agent{ended}}}, nil)
	got, _ := m.Snapshot(context.Background(), time.Unix(3000, 0))
	if len(got) != 1 {
		t.Fatalf("got %d agents, want 1", len(got))
	}
	if got[0].TokRate != 0 || got[0].CostRate != 0 {
		t.Fatalf("ended session rates = (%v, %v), want (0, 0)", got[0].TokRate, got[0].CostRate)
	}
}

func TestTransientProviderErrorPreservesRateState(t *testing.T) {
	base := newAgent("cli", func(a *agent.Agent) { a.InputTokens = 100 })
	fp := &fakeProvider{name: "claude", agents: []*agent.Agent{base}}
	m := New(Config{}, []provider.Provider{fp}, nil)
	ctx := context.Background()

	m.Snapshot(ctx, time.Unix(2000, 0))
	base.InputTokens = 160
	m.Snapshot(ctx, time.Unix(2002, 0))

	// Transient failure returns 0 agents and an error.
	fp.agents = nil
	fp.err = errors.New("temporary read error")
	m.Snapshot(ctx, time.Unix(2004, 0))

	m.mu.Lock()
	kept := len(m.rates)
	m.mu.Unlock()
	if kept != 1 {
		t.Fatalf("transient provider error wiped %d rate entries; want 1 preserved", 1-kept)
	}
}

func TestQuotaSnapshotsComputesPaceForecast(t *testing.T) {
	t0 := time.Unix(10000, 0)
	qp := &fakeQuotaProvider{
		fakeProvider: fakeProvider{name: "codex"},
		quota: &provider.QuotaSnapshot{
			Provider: "codex",
			Primary: &provider.QuotaWindowSummary{
				Label:       "5h",
				UsedPercent: 40.0,
				ResetsAt:    t0.Add(3 * time.Hour),
				Source:      "official",
			},
		},
	}
	m := New(Config{}, []provider.Provider{qp}, nil)
	ctx := context.Background()

	// First sighting: pace not known yet.
	snaps := m.QuotaSnapshots(ctx, t0)
	if len(snaps) != 1 || snaps[0].Primary.PaceKnown {
		t.Fatalf("first quota snap = %+v, want PaceKnown=false", snaps)
	}

	// 30 minutes later: used rose from 40% to 60% (+20% per 30m -> 40% remaining = 60m at pace).
	qp.quota.Primary.UsedPercent = 60.0
	snaps = m.QuotaSnapshots(ctx, t0.Add(30*time.Minute))
	if !snaps[0].Primary.PaceKnown {
		t.Fatal("second quota snap did not compute pace")
	}
	if snaps[0].Primary.TimeToLimit < 59*time.Minute || snaps[0].Primary.TimeToLimit > 61*time.Minute {
		t.Fatalf("TimeToLimit = %v, want ~1h", snaps[0].Primary.TimeToLimit)
	}
}

func TestConfigAndSetShowEndedConcurrentSafe(t *testing.T) {
	m := New(Config{}, nil, nil)
	var wg sync.WaitGroup
	for i := 0; i < 20; i++ {
		wg.Add(2)
		go func(v bool) {
			defer wg.Done()
			m.SetShowEnded(v)
		}(i%2 == 0)
		go func() {
			defer wg.Done()
			_ = m.Config()
		}()
	}
	wg.Wait()
}
