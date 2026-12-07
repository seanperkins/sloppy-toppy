// Package alerts evaluates threshold rules for both CLI automation exit codes
// (--fail-on) and live TUI notifications (bell, desktop, exec hooks) with cooldowns.
package alerts

import (
	"context"
	"fmt"
	"io"
	"os"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/seanperkins/sloppy-toppy/internal/agent"
	"github.com/seanperkins/sloppy-toppy/internal/provider"
)

// Semantic exit codes for `--fail-on` automation in cron/CI scripts.
const (
	ExitOK   = 0
	ExitWarn = 10
	ExitCrit = 11
)

// Event describes one triggered alert.
type Event struct {
	Kind      string  // "stuck" | "ctx" | "quota" | "cost"
	Key       string  // unique dedupe/cooldown key
	Agent     string  // agent label or provider name
	State     string  // agent state if applicable
	CtxPct    float64 // context fill %
	CostPerHr float64 // $/hr
	QuotaPct  float64 // quota used %
	Message   string
	Severity  int // ExitWarn or ExitCrit
}

type parsedRule struct {
	kind      string // "stuck" | "ctx" | "quota" | "cost"
	threshold float64
}

func parseRule(raw string) (parsedRule, bool) {
	s := strings.ToLower(strings.TrimSpace(raw))
	if s == "" {
		return parsedRule{}, false
	}
	if s == "stuck" {
		return parsedRule{kind: "stuck"}, true
	}
	for _, prefix := range []string{"ctx>=", "ctx>", "quota>=", "quota>", "cost>=", "cost>"} {
		if strings.HasPrefix(s, prefix) {
			numStr := strings.TrimSpace(strings.TrimPrefix(s, prefix))
			numStr = strings.TrimSuffix(numStr, "%")
			v, err := strconv.ParseFloat(numStr, 64)
			if err != nil {
				return parsedRule{}, false
			}
			kind := strings.Split(prefix, ">")[0]
			return parsedRule{kind: kind, threshold: v}, true
		}
	}
	return parsedRule{}, false
}

// Evaluate inspects agents and quotas against rules and returns all triggered events.
func Evaluate(rules []string, agents []*agent.Agent, quotas []*provider.QuotaSnapshot) []Event {
	var parsed []parsedRule
	for _, r := range rules {
		if pr, ok := parseRule(r); ok {
			parsed = append(parsed, pr)
		}
	}
	if len(parsed) == 0 {
		return nil
	}

	var events []Event
	for _, r := range parsed {
		switch r.kind {
		case "stuck":
			for _, a := range agents {
				if a.State == agent.StateStuck {
					events = append(events, Event{
						Kind:      "stuck",
						Key:       "stuck:" + a.Key(),
						Agent:     a.Label(),
						State:     string(a.State),
						CtxPct:    a.CtxPct(),
						CostPerHr: a.CostRate,
						Message:   fmt.Sprintf("%s is STUCK (idle %.0fs)", a.Label(), a.IdleSeconds),
						Severity:  ExitCrit,
					})
				}
			}
		case "ctx":
			for _, a := range agents {
				if a.State == agent.StateDone || a.CtxWindow <= 0 {
					continue
				}
				if pct := a.CtxPct(); pct >= r.threshold {
					sev := ExitWarn
					if pct >= 95 {
						sev = ExitCrit
					}
					events = append(events, Event{
						Kind:      "ctx",
						Key:       "ctx:" + a.Key(),
						Agent:     a.Label(),
						State:     string(a.State),
						CtxPct:    pct,
						CostPerHr: a.CostRate,
						Message:   fmt.Sprintf("%s context at %.1f%% (>= %.0f%%)", a.Label(), pct, r.threshold),
						Severity:  sev,
					})
				}
			}
		case "cost":
			for _, a := range agents {
				if a.State == agent.StateDone || !a.CostSource.Known() {
					continue
				}
				if a.CostRate >= r.threshold {
					events = append(events, Event{
						Kind:      "cost",
						Key:       "cost:" + a.Key(),
						Agent:     a.Label(),
						State:     string(a.State),
						CtxPct:    a.CtxPct(),
						CostPerHr: a.CostRate,
						Message:   fmt.Sprintf("%s burning $%.2f/hr (>= $%.2f/hr)", a.Label(), a.CostRate, r.threshold),
						Severity:  ExitWarn,
					})
				}
			}
		case "quota":
			for _, q := range quotas {
				if q == nil {
					continue
				}
				for _, w := range []*provider.QuotaWindowSummary{q.Primary, q.Secondary} {
					if w != nil && w.UsedPercent >= r.threshold {
						sev := ExitWarn
						if w.UsedPercent >= 95 {
							sev = ExitCrit
						}
						events = append(events, Event{
							Kind:     "quota",
							Key:      fmt.Sprintf("quota:%s:%s", q.Provider, w.Label),
							Agent:    q.Provider,
							QuotaPct: w.UsedPercent,
							Message:  fmt.Sprintf("%s %s quota at %.0f%% (>= %.0f%%)", q.Provider, w.Label, w.UsedPercent, r.threshold),
							Severity: sev,
						})
					}
				}
			}
		}
	}
	return events
}

// EvaluateFailOn returns the highest semantic exit code (0, 10, or 11) and
// human-readable reasons for `--fail-on` CLI checks.
func EvaluateFailOn(rules []string, agents []*agent.Agent, quotas []*provider.QuotaSnapshot) (int, []string) {
	events := Evaluate(rules, agents, quotas)
	if len(events) == 0 {
		return ExitOK, nil
	}
	code := ExitWarn
	reasons := make([]string, 0, len(events))
	for _, ev := range events {
		if ev.Severity > code {
			code = ev.Severity
		}
		reasons = append(reasons, ev.Message)
	}
	return code, reasons
}

// Options configures a live alert Dispatcher.
type Options struct {
	Bell     bool
	Desktop  bool
	Exec     string
	Cooldown time.Duration
	Rules    []string

	// Injectable sinks for hermetic tests.
	BellOut  io.Writer
	NotifyFn func(title, body string) error
	ExecFn   func(ctx context.Context, cmdPath string, ev Event) error
}

// Dispatcher tracks cooldowns and dispatches alerts to configured sinks.
type Dispatcher struct {
	opts     Options
	mu       sync.Mutex
	lastSent map[string]time.Time
}

// NewDispatcher constructs an alert Dispatcher.
func NewDispatcher(opts Options) *Dispatcher {
	if opts.Cooldown <= 0 {
		opts.Cooldown = 5 * time.Minute
	}
	if opts.BellOut == nil {
		opts.BellOut = os.Stderr
	}
	if opts.NotifyFn == nil {
		opts.NotifyFn = defaultDesktopNotify
	}
	if opts.ExecFn == nil {
		opts.ExecFn = defaultExecHook
	}
	return &Dispatcher{
		opts:     opts,
		lastSent: map[string]time.Time{},
	}
}

// Enabled reports whether any alert sink and at least one rule are active.
func (d *Dispatcher) Enabled() bool {
	if d == nil || len(d.opts.Rules) == 0 {
		return false
	}
	return d.opts.Bell || d.opts.Desktop || d.opts.Exec != ""
}

// Check evaluates rules and fires sinks for events outside their cooldown.
func (d *Dispatcher) Check(ctx context.Context, agents []*agent.Agent, quotas []*provider.QuotaSnapshot, now time.Time) {
	if !d.Enabled() {
		return
	}
	events := Evaluate(d.opts.Rules, agents, quotas)
	if len(events) == 0 {
		return
	}

	d.mu.Lock()
	var due []Event
	for _, ev := range events {
		if last, ok := d.lastSent[ev.Key]; ok && now.Sub(last) < d.opts.Cooldown {
			continue
		}
		d.lastSent[ev.Key] = now
		due = append(due, ev)
	}
	d.mu.Unlock()

	if len(due) == 0 {
		return
	}
	if d.opts.Bell {
		_, _ = io.WriteString(d.opts.BellOut, "\a")
	}
	for _, ev := range due {
		if d.opts.Desktop {
			_ = d.opts.NotifyFn("sloppy-toppy", ev.Message)
		}
		if d.opts.Exec != "" {
			_ = d.opts.ExecFn(ctx, d.opts.Exec, ev)
		}
	}
}

func defaultDesktopNotify(title, body string) error {
	switch runtime.GOOS {
	case "darwin":
		script := fmt.Sprintf("display notification %q with title %q", body, title)
		return exec.Command("osascript", "-e", script).Run()
	case "linux":
		return exec.Command("notify-send", title, body).Run()
	default:
		return nil
	}
}

func defaultExecHook(ctx context.Context, cmdPath string, ev Event) error {
	cmd := exec.CommandContext(ctx, cmdPath)
	cmd.Env = append(os.Environ(),
		"SLOPPY_TOPPY_EVENT="+ev.Kind,
		"SLOPPY_TOPPY_AGENT="+ev.Agent,
		"SLOPPY_TOPPY_STATE="+ev.State,
		fmt.Sprintf("SLOPPY_TOPPY_CTX_PCT=%.1f", ev.CtxPct),
		fmt.Sprintf("SLOPPY_TOPPY_COST_HR=%.2f", ev.CostPerHr),
		fmt.Sprintf("SLOPPY_TOPPY_QUOTA_PCT=%.1f", ev.QuotaPct),
		"SLOPPY_TOPPY_MESSAGE="+ev.Message,
	)
	return cmd.Run()
}
