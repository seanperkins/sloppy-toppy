package tui

import (
	"errors"
	"strings"
	"testing"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/seanperkins/sloppy-toppy/internal/agent"
	"github.com/seanperkins/sloppy-toppy/internal/monitor"
	"github.com/seanperkins/sloppy-toppy/internal/provider"
)

func TestDetailSanitizesAndCapsWidth(t *testing.T) {
	m := newTestModel(80, 24)
	a := testAgents(1)[0]
	a.Title = "\x1b[2K\x1b]52;c;cHduZWQ=\x07" + strings.Repeat("A", 200)
	a.LastActionDesc = "\x1b[31mwaiting\x1b[0m"
	a.CWD = "/tmp/\x1b[2Kdir/" + strings.Repeat("x", 120)
	a.GitBranch = "feat/\x1b[32mbranch"

	out := m.detail(a)
	if strings.Contains(out, "[2K") || strings.Contains(out, "cHduZWQ=") {
		t.Fatalf("detail leaked escape sequence:\n%s", out)
	}
	for _, line := range strings.Split(out, "\n") {
		if w := lipgloss.Width(line); w > 80 {
			t.Fatalf("detail line exceeded terminal width (%d > 80): %q", w, line)
		}
	}
}

func TestSpendLineRespectsRateKnown(t *testing.T) {
	m := newTestModel(120, 24)
	m.spends = []*provider.Snapshot{
		{Source: "openrouter", HasCredits: true, CreditsRemaining: 25.0, RateKnown: false},
	}
	got := m.spendLine()
	if !strings.Contains(got, "$?/hr") {
		t.Fatalf("spendLine with RateKnown=false = %q, want $?/hr", got)
	}
	if strings.Contains(got, "$0.00/hr") {
		t.Fatalf("spendLine lied with $0.00/hr when RateKnown=false: %q", got)
	}
}

func TestSummaryHonestWhenAllCostsUnknown(t *testing.T) {
	m := newTestModel(120, 24)
	a := testAgents(1)[0]
	a.CostSource = agent.CostUnknown
	m.agents = []*agent.Agent{a}

	got := m.summary()
	if !strings.Contains(got, "$?/hr") {
		t.Fatalf("summary with all unknown costs = %q, want $?/hr", got)
	}
}

func TestInteractiveKeysFilterPauseHelpAndEscHierarchy(t *testing.T) {
	mon := monitor.New(monitor.Config{}, nil, nil)
	m := newModel(Options{Monitor: mon, Sort: agent.SortState, Refresh: time.Second, Theme: "none"})
	m.width, m.height = 120, 24
	m.agents = testAgents(3)
	m.agents[0].Title = "alpha-task"
	m.agents[1].Title = "beta-task"
	m.agents[2].Title = "gamma-task"

	// Open detail pane, then press Esc -> closes detail, does NOT quit.
	_, cmd := m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'d'}})
	if !m.showDetail || cmd != nil {
		t.Fatalf("d did not open detail")
	}
	_, cmd = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if m.showDetail || cmd != nil {
		t.Fatalf("esc should close detail pane without quitting (showDetail=%v, cmd=%v)", m.showDetail, cmd)
	}

	// Open help with '?', close with Esc.
	_, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'?'}})
	if !m.showHelp {
		t.Fatal("? did not open help overlay")
	}
	_, cmd = m.Update(tea.KeyMsg{Type: tea.KeyEsc})
	if m.showHelp || cmd != nil {
		t.Fatal("esc should close help overlay without quitting")
	}

	// Pause with space.
	_, _ = m.Update(tea.KeyMsg{Type: tea.KeySpace})
	if !m.paused {
		t.Fatal("space did not pause TUI")
	}
	if !strings.Contains(m.summary(), "PAUSED") {
		t.Fatalf("summary missing PAUSED indicator: %q", m.summary())
	}

	// Filter with '/' -> type "beta" -> enter.
	_, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'/'}})
	for _, r := range "beta" {
		_, _ = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{r}})
	}
	_, _ = m.Update(tea.KeyMsg{Type: tea.KeyEnter})
	vis := m.filteredAgents()
	if len(vis) != 1 || vis[0].Title != "beta-task" {
		t.Fatalf("filtered agents = %d, want 1 (beta-task)", len(vis))
	}

	// 'a' while loading must not launch a second overlapping poll.
	m.loading = true
	_, cmd = m.Update(tea.KeyMsg{Type: tea.KeyRunes, Runes: []rune{'a'}})
	if cmd != nil {
		t.Fatal("pressing 'a' while loading launched an overlapping poll")
	}
}

func TestViewSanitizesProviderErrorsAndShowsQuotas(t *testing.T) {
	m := newTestModel(120, 24)
	m.errs = []error{errors.New("bad \x1b[2Kprovider")}
	m.quotas = []*provider.QuotaSnapshot{
		{Provider: "codex", Primary: &provider.QuotaWindowSummary{Label: "5h", UsedPercent: 72}},
	}
	out := m.View()
	if strings.Contains(out, "[2K") {
		t.Fatalf("View leaked escape sequence from provider error")
	}
	if !strings.Contains(out, "codex") || !strings.Contains(out, "5h 72%") {
		t.Fatalf("View missing quota headroom strip:\n%s", out)
	}
}

func TestTUIRespectsShowHeadroomAndShowCacheHitFalse(t *testing.T) {
	m := newModel(Options{
		Monitor:      monitor.New(monitor.Config{}, nil, nil),
		Sort:         agent.SortState,
		Refresh:      time.Second,
		Theme:        "none",
		ShowHeadroom: false,
		ShowCacheHit: false,
	})
	m.width, m.height = 120, 24
	m.quotas = []*provider.QuotaSnapshot{
		{Provider: "codex", Primary: &provider.QuotaWindowSummary{Label: "5h", UsedPercent: 72}},
	}
	if q := m.quotaLine(); q != "" {
		t.Fatalf("quotaLine rendered when ShowHeadroom=false: %q", q)
	}
	a := testAgents(1)[0]
	a.InputTokens = 100
	a.CacheReadTokens = 900
	if d := m.detail(a); strings.Contains(d, "cache-hit") {
		t.Fatalf("detail rendered cache-hit when ShowCacheHit=false:\n%s", d)
	}
}

func newTestModel(w, h int) *model {
	m := newModel(Options{
		Monitor:      monitor.New(monitor.Config{}, nil, nil),
		Sort:         agent.SortState,
		Refresh:      time.Second,
		Theme:        "none",
		ShowHeadroom: true,
		ShowCacheHit: true,
	})
	m.width, m.height = w, h
	m.now = time.Unix(5000, 0)
	return m
}
