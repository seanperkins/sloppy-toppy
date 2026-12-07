// Package agent defines the provider-neutral view of a running AI agent
// session, shared by every adapter, the monitor, and both UIs.
package agent

import (
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/mattn/go-runewidth"
)

// State is the lifecycle bucket an agent is shown in.
type State string

const (
	StateActive  State = "ACTIVE"
	StateWaiting State = "WAITING"
	StateStuck   State = "STUCK"
	StateIdle    State = "IDLE"
	StateDone    State = "DONE"
)

// stateRank orders states in the default sort: most interesting first.
var stateRank = map[State]int{
	StateActive:  0,
	StateWaiting: 1,
	StateStuck:   2,
	StateIdle:    3,
	StateDone:    4,
}

// Rank returns the sort rank of a state. Unknown states sort last rather
// than panicking, so a future adapter cannot crash the table.
func (s State) Rank() int {
	if r, ok := stateRank[s]; ok {
		return r
	}
	return len(stateRank)
}

// InteractiveOrigins are session origins that legitimately sit idle for a
// long time: a human-facing chat thread stays open indefinitely, so a long
// idle there means an abandoned conversation, not a wedged worker.
var InteractiveOrigins = map[string]bool{
	"slack":       true,
	"telegram":    true,
	"discord":     true,
	"whatsapp":    true,
	"signal":      true,
	"teams":       true,
	"matrix":      true,
	"web":         true,
	"chat":        true,
	"tui":         true,
	"interactive": true,
}

// CostSource records how an agent's cost figure was obtained.
type CostSource string

const (
	// CostUnknown means no cost could be determined — the provider does not
	// report one and we have no pricing for the model. The UI must show this
	// as unknown rather than as zero dollars.
	CostUnknown CostSource = ""
	// CostReported means the provider supplied the figure directly.
	CostReported CostSource = "reported"
	// CostEstimated means we derived it from the local pricing table.
	CostEstimated CostSource = "estimated"
)

// Known reports whether a cost figure is meaningful at all.
func (c CostSource) Known() bool { return c != CostUnknown }

// QuotaWindow describes one rolling subscription rate-limit window (e.g. 5h or 7d).
type QuotaWindow struct {
	Label       string     `json:"label,omitempty"`
	UsedPercent float64    `json:"used_percent"`
	ResetsAt    *time.Time `json:"resets_at,omitempty"`
	WindowSecs  int64      `json:"window_secs,omitempty"`
	Source      string     `json:"source,omitempty"` // "official" | "estimated"
}

// Quota holds rolling subscription caps associated with a session or provider.
type Quota struct {
	Primary   *QuotaWindow `json:"primary,omitempty"`
	Secondary *QuotaWindow `json:"secondary,omitempty"`
}

// Agent is one agent session as seen by sloppy-toppy.
type Agent struct {
	// Identity.
	Provider  string // adapter name: "hermes", "claude", "codex", "opencode", "gemini"
	Instance  string // profile / project / workspace within that provider
	SessionID string

	// Origin is the session's own source as recorded by the provider —
	// "cli", "cron", "telegram", "slack". Drives STUCK classification.
	Origin string

	Title string
	Model string

	// Zero time means "unknown"; EndedAt zero means still running.
	StartedAt      time.Time
	LastActivityAt time.Time
	EndedAt        time.Time
	EndReason      string

	// Cumulative token counters.
	InputTokens      int64
	OutputTokens     int64
	CacheReadTokens  int64
	CacheWriteTokens int64
	// CacheWrite1hTokens is the subset of CacheWriteTokens billed at the 1h
	// extended TTL tier (2x input instead of 1.25x for 5m writes).
	CacheWrite1hTokens int64
	ReasoningTokens    int64

	// Adapter-supplied context fill.
	CtxUsed     int64
	CtxWindow   int64
	CtxAccurate bool

	// Session cost and provenance.
	CostUSD    float64
	CostSource CostSource

	LastTool       string
	LastActionDesc string
	CWD            string
	GitBranch      string
	APICallCount   int64
	ToolCallCount  int64
	OwnerPID       int

	// Subagent linkage (e.g. Claude Code sidechain transcripts).
	SubagentCount   int
	ParentSessionID string
	IsSubagent      bool

	// Optional rolling quota metadata reported alongside this session.
	Quota *Quota

	// Incomplete means part of this session's source could not be read, so
	// the token and cost figures are a floor rather than a total.
	Incomplete bool

	// Computed by the monitor.
	TokRate     float64 // tokens/sec
	CostRate    float64 // $/hour
	State       State
	IdleSeconds float64
}

// Key uniquely identifies a session across polls and providers.
func (a *Agent) Key() string {
	return a.Provider + ":" + a.Instance + ":" + a.SessionID
}

// Label is the short display name, e.g. "hermes:slack".
func (a *Agent) Label() string {
	if a.Instance == "" {
		return a.Provider
	}
	return a.Provider + ":" + a.Instance
}

// BurnTokens are the tokens that cost full rate or a write premium: input,
// output, reasoning, and cache writes. Cache reads are billed at a steep
// discount and are surfaced separately via CacheHitPct.
func (a *Agent) BurnTokens() int64 {
	return a.InputTokens + a.OutputTokens + a.ReasoningTokens + a.CacheWriteTokens
}

// CacheHitPct returns the prefix-cache hit percentage:
// cache_read / (input + cache_read + cache_write), and whether a denominator exists.
func (a *Agent) CacheHitPct() (float64, bool) {
	denom := a.InputTokens + a.CacheReadTokens + a.CacheWriteTokens
	if denom <= 0 {
		return 0, false
	}
	pct := 100 * float64(a.CacheReadTokens) / float64(denom)
	if pct < 0 {
		pct = 0
	}
	if pct > 100 {
		pct = 100
	}
	return pct, true
}

// CtxPct is how full the context window is, clamped to [0, 100].
func (a *Agent) CtxPct() float64 {
	if a.CtxWindow <= 0 {
		return 0
	}
	pct := 100 * float64(a.CtxUsed) / float64(a.CtxWindow)
	if pct < 0 {
		return 0
	}
	if pct > 100 {
		return 100
	}
	return pct
}

// Uptime is wall-clock session age, frozen at EndedAt for finished sessions.
func (a *Agent) Uptime(now time.Time) time.Duration {
	if a.StartedAt.IsZero() {
		return 0
	}
	end := now
	if !a.EndedAt.IsZero() {
		end = a.EndedAt
	}
	if d := end.Sub(a.StartedAt); d > 0 {
		return d
	}
	return 0
}

// IsInteractive reports whether this session's origin is a human-facing
// chat thread, which is exempt from STUCK detection.
func (a *Agent) IsInteractive() bool {
	return InteractiveOrigins[strings.ToLower(a.Origin)]
}

// ShortModel trims a vendor prefix for display: "deepseek/v4-flash" -> "v4-flash".
func (a *Agent) ShortModel() string {
	if a.Model == "" {
		return "—"
	}
	if i := strings.LastIndex(a.Model, "/"); i >= 0 && i+1 < len(a.Model) {
		return a.Model[i+1:]
	}
	return a.Model
}

// ---------------------------------------------------------------------------
// sorting
// ---------------------------------------------------------------------------

// SortMode selects how rows are ordered.
type SortMode string

const (
	SortState     SortMode = "state"
	SortCost      SortMode = "cost"
	SortTotalCost SortMode = "total_cost"
	SortTokens    SortMode = "tokens"
	SortCtx       SortMode = "ctx"
	SortUptime    SortMode = "uptime"
)

// SortModes is the cycle order used by the TUI's sort key.
var SortModes = []SortMode{SortState, SortCost, SortTotalCost, SortTokens, SortCtx, SortUptime}

// ValidSortMode reports whether s names a known sort mode.
func ValidSortMode(s string) bool {
	for _, m := range SortModes {
		if SortMode(s) == m {
			return true
		}
	}
	return false
}

// Sort orders agents in place with a deterministic tiebreak on Key so rows do
// not jitter between refreshes.
//
// Under SortState (default), lifecycle state rank is primary. Under metric
// modes (SortCost, SortTotalCost, SortTokens, SortCtx, SortUptime), that metric
// is primary so an expensive or full-context IDLE/STUCK session surfaces immediately.
func Sort(agents []*Agent, mode SortMode) {
	sort.SliceStable(agents, func(i, j int) bool {
		a, b := agents[i], agents[j]
		switch mode {
		case SortCost:
			if a.CostRate != b.CostRate {
				return a.CostRate > b.CostRate
			}
			if ak, bk := a.CostSource.Known(), b.CostSource.Known(); ak != bk {
				return ak
			}
			if ra, rb := a.State.Rank(), b.State.Rank(); ra != rb {
				return ra < rb
			}
		case SortTotalCost:
			if a.CostUSD != b.CostUSD {
				return a.CostUSD > b.CostUSD
			}
			if ak, bk := a.CostSource.Known(), b.CostSource.Known(); ak != bk {
				return ak
			}
			if ra, rb := a.State.Rank(), b.State.Rank(); ra != rb {
				return ra < rb
			}
		case SortTokens:
			if a.TokRate != b.TokRate {
				return a.TokRate > b.TokRate
			}
			if ra, rb := a.State.Rank(), b.State.Rank(); ra != rb {
				return ra < rb
			}
		case SortCtx:
			if ca, cb := a.CtxPct(), b.CtxPct(); ca != cb {
				return ca > cb
			}
			if ra, rb := a.State.Rank(), b.State.Rank(); ra != rb {
				return ra < rb
			}
		case SortUptime:
			az, bz := a.StartedAt.IsZero(), b.StartedAt.IsZero()
			if az != bz {
				return !az
			}
			if !a.StartedAt.Equal(b.StartedAt) {
				return a.StartedAt.Before(b.StartedAt)
			}
			if ra, rb := a.State.Rank(), b.State.Rank(); ra != rb {
				return ra < rb
			}
		default: // SortState: state rank first, then cost rate, then tok rate
			if ra, rb := a.State.Rank(), b.State.Rank(); ra != rb {
				return ra < rb
			}
			if a.CostRate != b.CostRate {
				return a.CostRate > b.CostRate
			}
			if a.TokRate != b.TokRate {
				return a.TokRate > b.TokRate
			}
		}
		if a.CostRate != b.CostRate {
			return a.CostRate > b.CostRate
		}
		return a.Key() < b.Key()
	})
}

// ---------------------------------------------------------------------------
// formatting helpers, shared by the batch renderer and the TUI
// ---------------------------------------------------------------------------

// CtxCell renders context fill, marking a lower-bound estimate with a
// leading ~ so an approximation is never mistaken for a measurement.
func CtxCell(a *Agent) string {
	if a.CtxWindow <= 0 {
		return "—"
	}
	s := fmt.Sprintf("%.1f%%", a.CtxPct())
	if !a.CtxAccurate {
		s = "~" + s
	}
	return s
}

// CostCell renders a cost rate, distinguishing "no cost known" from "$0.00".
func CostCell(a *Agent) string {
	if !a.CostSource.Known() {
		return "?"
	}
	return FmtCostRate(a.CostRate)
}

// FmtUptime renders a duration in top's compact style: 45s, 12m30, 3h05, 2d04h.
func FmtUptime(d time.Duration) string {
	s := int64(d.Seconds())
	if s <= 0 {
		return "—"
	}
	switch {
	case s < 60:
		return fmt.Sprintf("%ds", s)
	case s < 3600:
		return fmt.Sprintf("%dm%02d", s/60, s%60)
	case s < 86400:
		return fmt.Sprintf("%dh%02d", s/3600, (s%3600)/60)
	default:
		return fmt.Sprintf("%dd%02dh", s/86400, (s%86400)/3600)
	}
}

// FmtTokens renders a token count as 512, 1.4k or 2.3M.
func FmtTokens(n int64) string {
	switch {
	case n >= 1_000_000:
		return fmt.Sprintf("%.1fM", float64(n)/1_000_000)
	case n >= 1_000:
		return fmt.Sprintf("%.1fk", float64(n)/1_000)
	default:
		return fmt.Sprintf("%d", n)
	}
}

// FmtUSD renders a dollar amount, keeping sub-cent costs legible.
// Negatives are rendered, not clamped.
func FmtUSD(x float64) string {
	if x < 0 {
		return "-" + FmtUSD(-x)
	}
	switch {
	case x == 0:
		return "0.00"
	case x < 0.01:
		return fmt.Sprintf("%.5f", x)
	case x < 100:
		return fmt.Sprintf("%.2f", x)
	default:
		return fmt.Sprintf("%.0f", x)
	}
}

// FmtRate renders a tokens/sec rate, flooring noise to a flat zero.
func FmtRate(tokPerSec float64) string {
	if tokPerSec < 0.05 {
		return "0.0"
	}
	return fmt.Sprintf("%.1f", tokPerSec)
}

// FmtCostRate renders a $/hour rate.
func FmtCostRate(usdPerHour float64) string {
	return fmt.Sprintf("%.2f", usdPerHour)
}

// Sanitize strips terminal control sequences (7-bit ESC and 8-bit C1) from a
// provider-supplied string so untrusted prompts/metadata cannot manipulate the
// terminal or clipboard (OSC 52).
func Sanitize(s string) string {
	if s == "" {
		return s
	}
	if strings.IndexFunc(s, isControl) < 0 {
		return s
	}

	var b strings.Builder
	b.Grow(len(s))
	runes := []rune(s)
	for i := 0; i < len(runes); i++ {
		r := runes[i]
		if r == 0x1b {
			i = skipEscapeSequence(runes, i)
			continue
		}
		if r == 0x9b { // 8-bit C1 CSI
			i = skipCSIParams(runes, i+1)
			continue
		}
		if r == 0x9d || r == 0x90 || r == 0x98 || r == 0x9e || r == 0x9f { // 8-bit C1 OSC/DCS/SOS/PM/APC
			i = skipStringTerminated(runes, i+1)
			continue
		}
		if isControl(r) {
			if r == '\t' || r == '\n' || r == '\r' {
				b.WriteByte(' ')
			}
			continue
		}
		b.WriteRune(r)
	}
	return strings.TrimSpace(b.String())
}

// isControl reports whether r is a C0 or C1 control character, or DEL.
func isControl(r rune) bool {
	return r < 0x20 || r == 0x7f || (r >= 0x80 && r <= 0x9f)
}

func skipCSIParams(r []rune, j int) int {
	for j < len(r) && r[j] >= 0x20 && r[j] <= 0x3f {
		j++
	}
	for j < len(r) && r[j] >= 0x20 && r[j] <= 0x2f {
		j++
	}
	if j < len(r) {
		j++ // final byte
	}
	return j - 1
}

func skipStringTerminated(r []rune, j int) int {
	for j < len(r) {
		if r[j] == 0x07 || r[j] == 0x9c { // BEL or 8-bit ST
			return j
		}
		if r[j] == 0x1b && j+1 < len(r) && r[j+1] == '\\' { // 7-bit ST
			return j + 1
		}
		j++
	}
	return len(r) - 1
}

// skipEscapeSequence returns the index of the last rune of the escape
// sequence starting at i, so the caller's loop increment lands past it.
func skipEscapeSequence(r []rune, i int) int {
	if i+1 >= len(r) {
		return i
	}
	switch r[i+1] {
	case '[':
		return skipCSIParams(r, i+2)
	case ']', 'P', 'X', '^', '_':
		return skipStringTerminated(r, i+2)
	default:
		return i + 1
	}
}

// Truncate shortens s to at most n terminal display cells, appending an ellipsis
// when cut. It sanitizes first and measures cell widths via go-runewidth so
// CJK/emoji characters never overflow columns or break multi-byte UTF-8.
func Truncate(s string, n int) string {
	if n <= 0 {
		return ""
	}
	s = Sanitize(s)
	if runewidth.StringWidth(s) <= n {
		return s
	}
	if n == 1 {
		return "…"
	}
	return runewidth.Truncate(s, n, "…")
}

// PadRight pads s with trailing spaces to exactly n display cells (or truncates
// if wider than n). Safe for CJK/emoji widths.
func PadRight(s string, n int) string {
	s = Truncate(s, n)
	w := runewidth.StringWidth(s)
	if w >= n {
		return s
	}
	return s + strings.Repeat(" ", n-w)
}
