// Package tui renders the live top-style view with bubbletea.
//
// Polling happens in a command goroutine rather than in Update, so provider
// I/O never blocks keystroke handling.
package tui

import (
	"context"
	"fmt"
	"strings"
	"time"

	tea "github.com/charmbracelet/bubbletea"
	"github.com/charmbracelet/lipgloss"

	"github.com/seanperkins/sloppy-toppy/internal/agent"
	"github.com/seanperkins/sloppy-toppy/internal/alerts"
	"github.com/seanperkins/sloppy-toppy/internal/monitor"
	"github.com/seanperkins/sloppy-toppy/internal/provider"
)

// Options configures the TUI.
type Options struct {
	Monitor      *monitor.Monitor
	Sort         agent.SortMode
	Refresh      time.Duration
	Version      string
	Theme        string // "auto" | "dark" | "light" | "none"
	CtxWarn      int    // default 70
	CtxCrit      int    // default 90
	QuotaWarn    int    // default 70
	QuotaCrit    int    // default 90
	ShowHeadroom bool
	ShowCacheHit bool
	Alerts       *alerts.Dispatcher
}

// Run starts the interactive UI and blocks until the user quits.
func Run(o Options) error {
	m := newModel(o)
	p := tea.NewProgram(m, tea.WithAltScreen())
	_, err := p.Run()
	return err
}

func newModel(o Options) *model {
	if o.Refresh <= 0 {
		o.Refresh = monitor.DefaultRefresh
	}
	if o.CtxWarn <= 0 {
		o.CtxWarn = 70
	}
	if o.CtxCrit <= 0 {
		o.CtxCrit = 90
	}
	if o.QuotaWarn <= 0 {
		o.QuotaWarn = 70
	}
	if o.QuotaCrit <= 0 {
		o.QuotaCrit = 90
	}
	var showEnded bool
	if o.Monitor != nil {
		showEnded = o.Monitor.Config().ShowEnded
	}
	return &model{
		mon:          o.Monitor,
		sort:         o.Sort,
		refresh:      o.Refresh,
		version:      o.Version,
		showEnded:    showEnded,
		ctxWarn:      o.CtxWarn,
		ctxCrit:      o.CtxCrit,
		quotaWarn:    o.QuotaWarn,
		quotaCrit:    o.QuotaCrit,
		showHeadroom: o.ShowHeadroom,
		showCacheHit: o.ShowCacheHit,
		alerts:       o.Alerts,
		pal:          buildPalette(o.Theme),
	}
}

// ---------------------------------------------------------------------------
// theme palette (AdaptiveColor-safe for dark, light, and NO_COLOR terminals)
// ---------------------------------------------------------------------------

type palette struct {
	header   lipgloss.Style
	summary  lipgloss.Style
	colHead  lipgloss.Style
	selected lipgloss.Style
	detail   lipgloss.Style
	footer   lipgloss.Style
	warn     lipgloss.Style
	amber    lipgloss.Style
	good     lipgloss.Style
	states   map[agent.State]lipgloss.Style
}

func buildPalette(theme string) palette {
	switch strings.ToLower(strings.TrimSpace(theme)) {
	case "none", "plain":
		plain := lipgloss.NewStyle()
		return palette{
			header:   plain.Bold(true),
			summary:  plain,
			colHead:  plain,
			selected: plain.Reverse(true),
			detail:   plain.BorderTop(true).BorderStyle(lipgloss.NormalBorder()).Padding(0, 1),
			footer:   plain,
			warn:     plain.Bold(true),
			amber:    plain,
			good:     plain,
			states: map[agent.State]lipgloss.Style{
				agent.StateActive:  plain.Bold(true),
				agent.StateWaiting: plain,
				agent.StateStuck:   plain.Bold(true),
				agent.StateIdle:    plain,
				agent.StateDone:    plain,
			},
		}
	case "light":
		return palette{
			header:   lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("234")).Background(lipgloss.Color("253")),
			summary:  lipgloss.NewStyle().Foreground(lipgloss.Color("235")).Background(lipgloss.Color("254")).Padding(0, 1),
			colHead:  lipgloss.NewStyle().Foreground(lipgloss.Color("242")),
			selected: lipgloss.NewStyle().Foreground(lipgloss.Color("232")).Background(lipgloss.Color("153")),
			detail:   lipgloss.NewStyle().BorderTop(true).BorderStyle(lipgloss.NormalBorder()).BorderForeground(lipgloss.Color("246")).Padding(0, 1),
			footer:   lipgloss.NewStyle().Foreground(lipgloss.Color("242")).Padding(0, 1),
			warn:     lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("160")),
			amber:    lipgloss.NewStyle().Foreground(lipgloss.Color("136")),
			good:     lipgloss.NewStyle().Foreground(lipgloss.Color("28")),
			states: map[agent.State]lipgloss.Style{
				agent.StateActive:  lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("28")),
				agent.StateWaiting: lipgloss.NewStyle().Foreground(lipgloss.Color("136")),
				agent.StateStuck:   lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("160")),
				agent.StateIdle:    lipgloss.NewStyle().Foreground(lipgloss.Color("244")),
				agent.StateDone:    lipgloss.NewStyle().Foreground(lipgloss.Color("247")),
			},
		}
	case "dark":
		return palette{
			header:   lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("252")).Background(lipgloss.Color("236")),
			summary:  lipgloss.NewStyle().Foreground(lipgloss.Color("252")).Background(lipgloss.Color("238")).Padding(0, 1),
			colHead:  lipgloss.NewStyle().Faint(true),
			selected: lipgloss.NewStyle().Foreground(lipgloss.Color("255")).Background(lipgloss.Color("237")),
			detail:   lipgloss.NewStyle().BorderTop(true).BorderStyle(lipgloss.NormalBorder()).BorderForeground(lipgloss.Color("240")).Padding(0, 1),
			footer:   lipgloss.NewStyle().Faint(true).Padding(0, 1),
			warn:     lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("203")),
			amber:    lipgloss.NewStyle().Foreground(lipgloss.Color("214")),
			good:     lipgloss.NewStyle().Foreground(lipgloss.Color("42")),
			states: map[agent.State]lipgloss.Style{
				agent.StateActive:  lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("42")),
				agent.StateWaiting: lipgloss.NewStyle().Foreground(lipgloss.Color("220")),
				agent.StateStuck:   lipgloss.NewStyle().Bold(true).Foreground(lipgloss.Color("203")),
				agent.StateIdle:    lipgloss.NewStyle().Faint(true),
				agent.StateDone:    lipgloss.NewStyle().Foreground(lipgloss.Color("240")),
			},
		}
	default: // "auto" using AdaptiveColor so both light and dark terminals stay legible
		return palette{
			header: lipgloss.NewStyle().Bold(true).
				Foreground(lipgloss.AdaptiveColor{Light: "234", Dark: "252"}).
				Background(lipgloss.AdaptiveColor{Light: "253", Dark: "236"}),
			summary: lipgloss.NewStyle().
				Foreground(lipgloss.AdaptiveColor{Light: "235", Dark: "252"}).
				Background(lipgloss.AdaptiveColor{Light: "254", Dark: "238"}).Padding(0, 1),
			colHead: lipgloss.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "242", Dark: "245"}),
			selected: lipgloss.NewStyle().
				Foreground(lipgloss.AdaptiveColor{Light: "232", Dark: "255"}).
				Background(lipgloss.AdaptiveColor{Light: "153", Dark: "237"}),
			detail: lipgloss.NewStyle().BorderTop(true).BorderStyle(lipgloss.NormalBorder()).
				BorderForeground(lipgloss.AdaptiveColor{Light: "246", Dark: "240"}).Padding(0, 1),
			footer: lipgloss.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "242", Dark: "245"}).Padding(0, 1),
			warn:   lipgloss.NewStyle().Bold(true).Foreground(lipgloss.AdaptiveColor{Light: "160", Dark: "203"}),
			amber:  lipgloss.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "136", Dark: "214"}),
			good:   lipgloss.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "28", Dark: "42"}),
			states: map[agent.State]lipgloss.Style{
				agent.StateActive:  lipgloss.NewStyle().Bold(true).Foreground(lipgloss.AdaptiveColor{Light: "28", Dark: "42"}),
				agent.StateWaiting: lipgloss.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "136", Dark: "220"}),
				agent.StateStuck:   lipgloss.NewStyle().Bold(true).Foreground(lipgloss.AdaptiveColor{Light: "160", Dark: "203"}),
				agent.StateIdle:    lipgloss.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "244", Dark: "245"}),
				agent.StateDone:    lipgloss.NewStyle().Foreground(lipgloss.AdaptiveColor{Light: "247", Dark: "240"}),
			},
		}
	}
}

var defaultPalette = buildPalette("auto")

// ---------------------------------------------------------------------------
// model
// ---------------------------------------------------------------------------

type snapshotMsg struct {
	agents []*agent.Agent
	spends []*provider.Snapshot
	quotas []*provider.QuotaSnapshot
	errs   []error
	at     time.Time
}

type tickMsg time.Time

type model struct {
	mon     *monitor.Monitor
	sort    agent.SortMode
	refresh time.Duration
	version string

	agents []*agent.Agent
	spends []*provider.Snapshot
	quotas []*provider.QuotaSnapshot
	errs   []error
	now    time.Time

	cursor     int
	offset     int
	showDetail bool
	showHelp   bool
	showEnded  bool
	paused     bool
	filtering  bool
	filter     string
	width      int
	height     int
	loading    bool

	ctxWarn      int
	ctxCrit      int
	quotaWarn    int
	quotaCrit    int
	showHeadroom bool
	showCacheHit bool
	alerts       *alerts.Dispatcher
	pal          palette
}

func (m *model) palette() palette {
	if len(m.pal.states) == 0 {
		return defaultPalette
	}
	return m.pal
}

func (m *model) Init() tea.Cmd {
	m.loading = true
	return tea.Batch(m.poll(), tick(m.refresh))
}

func (m *model) filteredAgents() []*agent.Agent {
	q := strings.ToLower(strings.TrimSpace(m.filter))
	if q == "" {
		return m.agents
	}
	var out []*agent.Agent
	for _, a := range m.agents {
		if strings.Contains(strings.ToLower(a.Label()), q) ||
			strings.Contains(strings.ToLower(a.Model), q) ||
			strings.Contains(strings.ToLower(a.Title), q) ||
			strings.Contains(strings.ToLower(string(a.State)), q) ||
			strings.Contains(strings.ToLower(a.LastTool), q) ||
			strings.Contains(strings.ToLower(a.SessionID), q) {
			out = append(out, a)
		}
	}
	return out
}

func (m *model) clampScroll() {
	list := m.filteredAgents()
	if m.cursor < 0 {
		m.cursor = 0
	}
	if m.cursor >= len(list) {
		m.cursor = maxInt(0, len(list)-1)
	}
	// Run twice because crossing offset 0 -> >0 reveals the "more above" line,
	// reducing visibleRows() by 1.
	for pass := 0; pass < 2; pass++ {
		rows := m.visibleRows()
		if m.cursor < m.offset {
			m.offset = m.cursor
		}
		if m.cursor >= m.offset+rows {
			m.offset = m.cursor - rows + 1
		}
		if maxOff := len(list) - rows; m.offset > maxOff {
			m.offset = maxInt(0, maxOff)
		}
		if m.offset < 0 {
			m.offset = 0
		}
	}
}

func tick(d time.Duration) tea.Cmd {
	return tea.Tick(d, func(t time.Time) tea.Msg { return tickMsg(t) })
}

func (m *model) poll() tea.Cmd {
	mon := m.mon
	if mon == nil {
		return nil
	}
	return func() tea.Msg {
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		now := time.Now()
		agents, errs := mon.Snapshot(ctx, now)
		spends := mon.SpendSnapshots(ctx, now)
		quotas := mon.QuotaSnapshots(ctx, now)
		return snapshotMsg{agents: agents, spends: spends, quotas: quotas, errs: errs, at: now}
	}
}

func (m *model) Update(msg tea.Msg) (tea.Model, tea.Cmd) {
	switch msg := msg.(type) {
	case tea.WindowSizeMsg:
		m.width, m.height = msg.Width, msg.Height
		m.clampScroll()
		return m, nil

	case tickMsg:
		if m.loading || m.paused {
			return m, tick(m.refresh)
		}
		m.loading = true
		return m, tea.Batch(m.poll(), tick(m.refresh))

	case snapshotMsg:
		m.loading = false
		m.now = msg.at
		m.spends = msg.spends
		m.quotas = msg.quotas
		m.errs = msg.errs
		agent.Sort(msg.agents, m.sort)
		m.preserveCursor(msg.agents)
		m.agents = msg.agents
		m.clampScroll()
		if m.alerts != nil && m.alerts.Enabled() {
			agentsCopy := append([]*agent.Agent(nil), msg.agents...)
			quotasCopy := append([]*provider.QuotaSnapshot(nil), msg.quotas...)
			go m.alerts.Check(context.Background(), agentsCopy, quotasCopy, msg.at)
		}
		return m, nil

	case tea.KeyMsg:
		mod, cmd := m.handleKey(msg)
		m.clampScroll()
		return mod, cmd
	}
	return m, nil
}

func (m *model) preserveCursor(next []*agent.Agent) {
	list := m.filteredAgents()
	if m.cursor < 0 || m.cursor >= len(list) {
		m.cursor = 0
		return
	}
	key := list[m.cursor].Key()
	// Check position in next filtered view.
	m.agents = next
	nextList := m.filteredAgents()
	for i, a := range nextList {
		if a.Key() == key {
			m.cursor = i
			return
		}
	}
	if m.cursor >= len(nextList) {
		m.cursor = maxInt(0, len(nextList)-1)
	}
}

func (m *model) handleKey(msg tea.KeyMsg) (tea.Model, tea.Cmd) {
	// Filter input mode captures typing until Enter or Esc.
	if m.filtering {
		switch msg.Type {
		case tea.KeyCtrlC:
			return m, tea.Quit
		case tea.KeyEsc:
			m.filtering = false
			m.filter = ""
			m.cursor = 0
		case tea.KeyEnter:
			m.filtering = false
		case tea.KeyBackspace:
			if len(m.filter) > 0 {
				r := []rune(m.filter)
				m.filter = string(r[:len(r)-1])
			}
		case tea.KeyRunes:
			m.filter += string(msg.Runes)
			m.cursor = 0
		case tea.KeySpace:
			m.filter += " "
			m.cursor = 0
		}
		return m, nil
	}

	list := m.filteredAgents()
	switch msg.String() {
	case "q", "ctrl+c":
		return m, tea.Quit
	case "esc":
		switch {
		case m.showHelp:
			m.showHelp = false
		case m.showDetail:
			m.showDetail = false
		case m.filter != "":
			m.filter = ""
			m.cursor = 0
		default:
			return m, tea.Quit
		}
	case "j", "down":
		if m.cursor < len(list)-1 {
			m.cursor++
		}
	case "k", "up":
		if m.cursor > 0 {
			m.cursor--
		}
	case "pgdown", "ctrl+d":
		step := maxInt(1, m.visibleRows()/2)
		m.cursor = minInt(maxInt(0, len(list)-1), m.cursor+step)
	case "pgup", "ctrl+u":
		step := maxInt(1, m.visibleRows()/2)
		m.cursor = maxInt(0, m.cursor-step)
	case "g", "home":
		m.cursor = 0
	case "G", "end":
		m.cursor = maxInt(0, len(list)-1)
	case "s":
		m.cycleSort()
		agent.Sort(m.agents, m.sort)
	case "a":
		m.showEnded = !m.showEnded
		if m.mon != nil {
			m.mon.SetShowEnded(m.showEnded)
		}
		if !m.loading {
			m.loading = true
			return m, m.poll()
		}
	case "d", "enter":
		m.showDetail = !m.showDetail
	case "?":
		m.showHelp = !m.showHelp
	case " ":
		m.paused = !m.paused
	case "/":
		m.filtering = true
	case "r":
		if !m.loading {
			m.loading = true
			return m, m.poll()
		}
	}
	return m, nil
}

func (m *model) cycleSort() {
	for i, s := range agent.SortModes {
		if s == m.sort {
			m.sort = agent.SortModes[(i+1)%len(agent.SortModes)]
			return
		}
	}
	m.sort = agent.SortState
}

// ---------------------------------------------------------------------------
// view
// ---------------------------------------------------------------------------

func (m *model) View() string {
	pal := m.palette()
	var b strings.Builder

	headText := " sloppy-toppy " + m.version
	if !m.now.IsZero() {
		headText += " · " + m.now.Format("15:04:05")
	}
	b.WriteString(pal.header.Render(m.pad(m.capLine(headText))))
	b.WriteString("\n")
	b.WriteString(pal.summary.Render(m.pad(m.capLine(m.summary()))))
	b.WriteString("\n")

	if qLine := m.quotaLine(); qLine != "" {
		b.WriteString(qLine)
		b.WriteString("\n")
	}
	if spend := m.spendLine(); spend != "" {
		b.WriteString(pal.footer.Render(m.capLine(spend)))
		b.WriteString("\n")
	}
	if m.filtering || m.filter != "" {
		prompt := "  filter: " + agent.Sanitize(m.filter)
		if m.filtering {
			prompt += "▌"
		}
		b.WriteString(pal.amber.Render(m.capLine(prompt)))
		b.WriteString("\n")
	}

	b.WriteString(pal.colHead.Render(m.pad(m.columnHeader())))
	b.WriteString("\n")

	list := m.filteredAgents()
	rows := m.visibleRows()
	if m.offset > 0 {
		b.WriteString(pal.footer.Render(fmt.Sprintf("  … %d more above", m.offset)))
		b.WriteString("\n")
	}
	if len(list) == 0 {
		msg := "  no live agent sessions found"
		if m.filter != "" {
			msg = "  no sessions matching filter"
		}
		b.WriteString(pal.footer.Render(msg))
		b.WriteString("\n")
	}
	for i := m.offset; i < m.offset+rows && i < len(list); i++ {
		line := m.row(list[i])
		if i == m.cursor {
			line = pal.selected.Render(m.pad(line))
		}
		b.WriteString(line)
		b.WriteString("\n")
	}
	if hidden := len(list) - (m.offset + rows); hidden > 0 {
		b.WriteString(pal.footer.Render(fmt.Sprintf("  … %d more below", hidden)))
		b.WriteString("\n")
	}

	if m.showHelp {
		b.WriteString(pal.detail.Render(m.helpText()))
		b.WriteString("\n")
	} else if m.showDetail {
		if a := m.selected(); a != nil {
			b.WriteString(pal.detail.Render(m.detail(a)))
			b.WriteString("\n")
		}
	}

	for _, err := range m.errs {
		b.WriteString(pal.warn.Render(m.capLine("  ! " + agent.Sanitize(err.Error()))))
		b.WriteString("\n")
	}

	b.WriteString(pal.footer.Render(m.capLine(
		"q quit · s sort · / filter · space pause · a ended · d detail · r refresh · ? help")))
	return b.String()
}

func (m *model) visibleRows() int {
	list := m.filteredAgents()
	if m.height <= 0 {
		return len(list)
	}
	chrome := 6 // header, summary, column header, footer, scroll hint, slack
	if m.showDetail || m.showHelp {
		chrome += 9
	}
	if m.quotaLine() != "" {
		chrome++
	}
	if len(m.spends) > 0 {
		chrome++
	}
	if m.filtering || m.filter != "" {
		chrome++
	}
	if m.offset > 0 {
		chrome++
	}
	if len(m.errs) > 0 {
		chrome += len(m.errs)
	}
	return maxInt(1, m.height-chrome)
}

func (m *model) summary() string {
	var live, stuck, knownCost, unknownCost int
	var tokPerMin, costPerHr, ctxSum float64
	var ctxCount int
	for _, a := range m.agents {
		if a.State == agent.StateDone {
			continue
		}
		live++
		tokPerMin += a.TokRate * 60
		if a.CostSource.Known() {
			costPerHr += a.CostRate
			knownCost++
		} else {
			unknownCost++
		}
		if a.CtxWindow > 0 {
			ctxSum += a.CtxPct()
			ctxCount++
		}
		if a.State == agent.StateStuck {
			stuck++
		}
	}

	costStr := "$" + agent.FmtCostRate(costPerHr) + "/hr"
	if live > 0 {
		switch {
		case knownCost == 0 && unknownCost > 0:
			costStr = "$?/hr"
		case unknownCost > 0:
			costStr = "$" + agent.FmtCostRate(costPerHr) + "+/hr"
		}
	}

	parts := []string{
		fmt.Sprintf("%d agent%s", live, plural(live)),
		agent.FmtTokens(int64(tokPerMin)) + "/min",
		costStr,
	}
	if ctxCount > 0 {
		parts = append(parts, fmt.Sprintf("ctx %.0f%% avg", ctxSum/float64(ctxCount)))
	}
	if stuck > 0 {
		parts = append(parts, fmt.Sprintf("%d STUCK", stuck))
	}
	parts = append(parts, "["+strings.ToUpper(string(m.sort))+"]")
	if m.showEnded {
		parts = append(parts, "+ended")
	}
	if m.paused {
		parts = append(parts, "[PAUSED]")
	}
	return strings.Join(parts, " · ")
}

func (m *model) quotaLine() string {
	if !m.showHeadroom || len(m.quotas) == 0 {
		return ""
	}
	pal := m.palette()
	warnPct := float64(m.quotaWarn)
	critPct := float64(m.quotaCrit)
	if warnPct <= 0 {
		warnPct = 70
	}
	if critPct <= 0 {
		critPct = 90
	}

	var parts []string
	for _, q := range m.quotas {
		if q == nil || (q.Primary == nil && q.Secondary == nil) {
			continue
		}
		var wParts []string
		for _, w := range []*provider.QuotaWindowSummary{q.Primary, q.Secondary} {
			if w == nil {
				continue
			}
			label := w.Label
			if label == "" {
				label = "5h"
			}
			txt := fmt.Sprintf("%s %.0f%%", label, w.UsedPercent)
			var meta []string
			if w.PaceKnown && w.TimeToLimit > 0 {
				meta = append(meta, "~"+agent.FmtUptime(w.TimeToLimit)+" at pace")
			}
			if !w.ResetsAt.IsZero() && !m.now.IsZero() && w.ResetsAt.After(m.now) {
				meta = append(meta, "resets "+agent.FmtUptime(w.ResetsAt.Sub(m.now)))
			}
			if len(meta) > 0 {
				txt += " (" + strings.Join(meta, " · ") + ")"
			}
			switch {
			case w.UsedPercent >= critPct:
				txt = pal.warn.Render(txt)
			case w.UsedPercent >= warnPct:
				txt = pal.amber.Render(txt)
			}
			wParts = append(wParts, txt)
		}
		parts = append(parts, agent.Sanitize(q.Provider)+": "+strings.Join(wParts, " · "))
	}
	if len(parts) == 0 {
		return ""
	}
	return "  " + strings.Join(parts, "   ")
}

func (m *model) spendLine() string {
	var parts []string
	for _, s := range m.spends {
		if s == nil {
			continue
		}
		if s.Err != nil {
			parts = append(parts, fmt.Sprintf("%s: unavailable (%s)", agent.Sanitize(s.Source), agent.Sanitize(s.Err.Error())))
			continue
		}
		p := agent.Sanitize(s.Source) + ": "
		if s.HasCredits {
			p += "$" + agent.FmtUSD(s.CreditsRemaining) + " left · "
		}
		if s.RateKnown {
			p += "$" + agent.FmtCostRate(s.CostRate) + "/hr"
		} else {
			p += "$?/hr"
		}
		parts = append(parts, p)
	}
	return strings.Join(parts, "   ")
}

// Column widths.
const (
	colAgent  = 16
	colModel  = 24
	colTok    = 7
	colCtx    = 8
	colCost   = 8
	colState  = 7
	colTool   = 12
	colUptime = 8

	colSeparators = 1 + 2

	fixedWidth = colAgent + colModel + colTok + colCtx + colCost +
		colState + 1 + colTool + colUptime + colSeparators

	minTitleWidth = 10
)

const (
	compactAgent = 14
	compactModel = 14

	compactFixed = compactAgent + compactModel + colTok + colCtx + colCost +
		colState + colSeparators
)

type layout struct {
	agent, model int
	showTool     bool
	showUptime   bool
	fixed        int
	title        int
}

func (m *model) layoutFor() layout {
	if m.width <= 0 {
		return layout{agent: colAgent, model: colModel, showTool: true,
			showUptime: true, fixed: fixedWidth, title: 48}
	}
	if m.width >= fixedWidth+minTitleWidth {
		return layout{agent: colAgent, model: colModel, showTool: true,
			showUptime: true, fixed: fixedWidth, title: m.width - fixedWidth}
	}
	return layout{
		agent: compactAgent, model: compactModel,
		fixed: compactFixed,
		title: maxInt(minTitleWidth, m.width-compactFixed),
	}
}

func (m *model) columnHeader() string {
	l := m.layoutFor()
	head := fmt.Sprintf("%-*s%-*s%*s%*s%*s %-*s",
		l.agent, "AGENT", l.model, "MODEL", colTok, "TOK/s",
		colCtx, "CTX%", colCost, "$/HR", colState, "STATE")
	if l.showTool {
		head += fmt.Sprintf(" %-*s", colTool, "TOOL")
	}
	if l.showUptime {
		head += fmt.Sprintf("%*s", colUptime, "UPTIME")
	}
	return head + "  " + "TITLE"
}

func (m *model) row(a *agent.Agent) string {
	pal := m.palette()
	tool := a.LastTool
	if tool == "" {
		tool = "—"
	}
	title := agent.Sanitize(a.Title)
	if title == "" {
		title = agent.Sanitize(a.SessionID)
	}
	if a.SubagentCount > 0 {
		title = fmt.Sprintf("[+%d sub] %s", a.SubagentCount, title)
	}
	l := m.layoutFor()

	ctxRaw := fmt.Sprintf("%*s", colCtx, ctxCell(a))
	ctxStyled := ctxRaw
	if a.CtxWindow > 0 {
		warnPct := float64(m.ctxWarn)
		critPct := float64(m.ctxCrit)
		if warnPct <= 0 {
			warnPct = 70
		}
		if critPct <= 0 {
			critPct = 90
		}
		switch {
		case a.CtxPct() >= critPct:
			ctxStyled = pal.warn.Render(ctxRaw)
		case a.CtxPct() >= warnPct:
			ctxStyled = pal.amber.Render(ctxRaw)
		}
	}

	state := pal.states[a.State].Render(fmt.Sprintf("%-*s", colState, string(a.State)))

	left := agent.PadRight(a.Label(), l.agent) +
		agent.PadRight(a.ShortModel(), l.model) +
		fmt.Sprintf("%*s", colTok, agent.FmtRate(a.TokRate)) +
		ctxStyled +
		fmt.Sprintf("%*s ", colCost, costCell(a))

	var right strings.Builder
	if l.showTool {
		right.WriteByte(' ')
		right.WriteString(agent.PadRight(tool, colTool))
	}
	if l.showUptime {
		fmt.Fprintf(&right, "%*s", colUptime, agent.FmtUptime(a.Uptime(m.now)))
	}
	fmt.Fprintf(&right, "  %s", agent.Truncate(title, l.title))

	return left + state + right.String()
}

func ctxCell(a *agent.Agent) string  { return agent.CtxCell(a) }
func costCell(a *agent.Agent) string { return agent.CostCell(a) }

func (m *model) selected() *agent.Agent {
	list := m.filteredAgents()
	if m.cursor < 0 || m.cursor >= len(list) {
		return nil
	}
	return list[m.cursor]
}

func (m *model) capLine(s string) string {
	s = agent.Sanitize(s)
	if m.width <= 0 {
		return s
	}
	return agent.Truncate(s, m.width)
}

func (m *model) detail(a *agent.Agent) string {
	maxW := m.width - 2 // account for detailStyle horizontal padding (0, 1)
	capDetail := func(s string) string {
		s = agent.Sanitize(s)
		if maxW > 0 {
			return agent.Truncate(s, maxW)
		}
		return s
	}

	var lines []string
	head := fmt.Sprintf("%s · %s", agent.Sanitize(a.Label()), agent.Sanitize(a.SessionID))
	if a.SubagentCount > 0 {
		head += fmt.Sprintf(" · +%d subagent%s", a.SubagentCount, plural(a.SubagentCount))
	}
	lines = append(lines, capDetail(head))
	lines = append(lines, capDetail(a.Title))

	ctxNote := "measured"
	if !a.CtxAccurate {
		ctxNote = "lower bound"
	}
	ctxLine := fmt.Sprintf("model %s · window %s · ctx %.1f%% (%s)",
		agent.Sanitize(a.Model), agent.FmtTokens(a.CtxWindow), a.CtxPct(), ctxNote)
	if m.showCacheHit {
		if hit, ok := a.CacheHitPct(); ok {
			ctxLine += fmt.Sprintf(" · cache-hit %.0f%%", hit)
		}
	}
	lines = append(lines, capDetail(ctxLine))

	lines = append(lines, capDetail(fmt.Sprintf(
		"tokens in %s · out %s · reasoning %s · cache-read %s · cache-write %s",
		agent.FmtTokens(a.InputTokens), agent.FmtTokens(a.OutputTokens),
		agent.FmtTokens(a.ReasoningTokens), agent.FmtTokens(a.CacheReadTokens),
		agent.FmtTokens(a.CacheWriteTokens))))

	var costLine string
	switch a.CostSource {
	case agent.CostReported:
		costLine = fmt.Sprintf("cost $%s (reported)", agent.FmtUSD(a.CostUSD))
	case agent.CostEstimated:
		costLine = fmt.Sprintf("cost $%s (estimated from local pricing)", agent.FmtUSD(a.CostUSD))
	default:
		costLine = fmt.Sprintf("cost unknown (no pricing for %s)", agent.Sanitize(a.Model))
	}
	costLine += fmt.Sprintf(" · %d api calls · %d tool calls · %s tok/s",
		a.APICallCount, a.ToolCallCount, agent.FmtRate(a.TokRate))
	lines = append(lines, capDetail(costLine))

	stateLine := "state " + string(a.State)
	if a.Origin != "" {
		stateLine += " · origin " + agent.Sanitize(a.Origin)
	}
	if a.IdleSeconds > 0 {
		stateLine += fmt.Sprintf(" · idle %.0fs", a.IdleSeconds)
	}
	if a.LastActionDesc != "" {
		stateLine += " · " + agent.Sanitize(a.LastActionDesc)
	}
	lines = append(lines, capDetail(stateLine))

	metaLine := "uptime " + agent.FmtUptime(a.Uptime(m.now))
	if a.OwnerPID > 0 {
		metaLine += fmt.Sprintf(" · pid %d", a.OwnerPID)
	}
	if a.CWD != "" {
		metaLine += " · " + agent.Sanitize(a.CWD)
	}
	if a.GitBranch != "" {
		metaLine += " · " + agent.Sanitize(a.GitBranch)
	}
	lines = append(lines, capDetail(metaLine))

	return strings.Join(lines, "\n")
}

func (m *model) helpText() string {
	return strings.Join([]string{
		"Keybindings:",
		"  j / k / ↑ / ↓     move selection       g / G / Home / End   top / bottom",
		"  PgUp / PgDn       half-page scroll     d / Enter            toggle detail pane",
		"  s                 cycle sort mode      /                    live filter",
		"  a                 toggle ended rows    space                pause / resume",
		"  r                 refresh now          ?                    toggle this help",
		"  Esc               close overlay/clear  q / Ctrl+C           quit",
	}, "\n")
}

func (m *model) pad(s string) string {
	if m.width <= 0 || lipgloss.Width(s) >= m.width {
		return s
	}
	return s + strings.Repeat(" ", m.width-lipgloss.Width(s))
}

func plural(n int) string {
	if n == 1 {
		return ""
	}
	return "s"
}

func maxInt(a, b int) int {
	if a > b {
		return a
	}
	return b
}

func minInt(a, b int) int {
	if a < b {
		return a
	}
	return b
}
