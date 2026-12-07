// Command sloppy-toppy is top for your AI agents: a live monitor of token
// burn, context fill, cost, quota headroom, and stuck-agent detection across
// local agent runtimes.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/seanperkins/sloppy-toppy/internal/agent"
	"github.com/seanperkins/sloppy-toppy/internal/alerts"
	"github.com/seanperkins/sloppy-toppy/internal/cli"
	"github.com/seanperkins/sloppy-toppy/internal/config"
	"github.com/seanperkins/sloppy-toppy/internal/jsonl"
	"github.com/seanperkins/sloppy-toppy/internal/monitor"
	"github.com/seanperkins/sloppy-toppy/internal/pricing"
	"github.com/seanperkins/sloppy-toppy/internal/provider"
	"github.com/seanperkins/sloppy-toppy/internal/provider/antigravity"
	"github.com/seanperkins/sloppy-toppy/internal/provider/claudecode"
	"github.com/seanperkins/sloppy-toppy/internal/provider/codex"
	"github.com/seanperkins/sloppy-toppy/internal/provider/geminicli"
	"github.com/seanperkins/sloppy-toppy/internal/provider/hermes"
	"github.com/seanperkins/sloppy-toppy/internal/provider/opencode"
	"github.com/seanperkins/sloppy-toppy/internal/provider/openrouter"
	"github.com/seanperkins/sloppy-toppy/internal/tui"
)

// version is stamped at build time by goreleaser via -ldflags.
var version = "dev"

type exitError struct {
	code int
	err  error
}

func (e *exitError) Error() string {
	if e.err == nil {
		return ""
	}
	return e.err.Error()
}

func main() {
	os.Exit(runCLI(os.Args[1:], os.Stdin, os.Stdout, os.Stderr))
}

func runCLI(argv []string, stdin io.Reader, stdout, stderr io.Writer) int {
	if len(argv) > 0 && !strings.HasPrefix(argv[0], "-") {
		var err error
		switch argv[0] {
		case "doctor":
			err = runDoctor(argv[1:], stdout, stderr)
		case "init":
			err = runInit(argv[1:], stdout, stderr)
		case "config":
			err = runConfigCmd(argv[1:], stdout, stderr)
		case "pricing":
			err = runPricingCmd(argv[1:], stdout, stderr)
		case "statusline":
			err = runStatuslineCmd(argv[1:], stdin, stdout, stderr)
		case "help":
			return runCLI([]string{"--help"}, stdin, stdout, stderr)
		default:
			err = fmt.Errorf("unknown subcommand %q (try: doctor, init, config, pricing, statusline)", argv[0])
		}
		return handleExit(err, stderr)
	}
	return handleExit(runRoot(argv, stdout, stderr), stderr)
}

func handleExit(err error, stderr io.Writer) int {
	if err == nil || errors.Is(err, flag.ErrHelp) {
		return 0
	}
	var ee *exitError
	if errors.As(err, &ee) {
		if ee.err != nil {
			fmt.Fprintln(stderr, "sloppy-toppy:", ee.err)
		}
		return ee.code
	}
	fmt.Fprintln(stderr, "sloppy-toppy:", err)
	return 1
}

type rootOptions struct {
	once        bool
	jsonOut     bool
	watch       bool
	format      string
	failOn      string
	configPath  string
	sort        string
	showEnded   bool
	refresh     time.Duration
	activeIdle  time.Duration
	stuckIdle   time.Duration
	lookback    time.Duration
	assumeEnded time.Duration
	hermesBase  string
	claudeBase  string
	codexBase   string
	opencodeDB  string
	geminiBase  string
	agyBase     string
	providers   string
	pricingFile string
	noSpend     bool
	theme       string
	showVersion bool
}

func runRoot(argv []string, stdout, stderr io.Writer) error {
	var o rootOptions
	fs := flag.NewFlagSet("sloppy-toppy", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.BoolVar(&o.once, "once", false, "print one snapshot and exit")
	fs.BoolVar(&o.jsonOut, "json", false, "JSON lines output (implies --once)")
	fs.BoolVar(&o.watch, "watch", false, "stream NDJSON snapshots continuously")
	fs.StringVar(&o.format, "format", "", "batch output format: table|json|statusline|tmux")
	fs.StringVar(&o.failOn, "fail-on", "", "comma-separated alert conditions for non-zero exit (e.g. stuck,ctx>=90,quota>=90)")
	fs.StringVar(&o.configPath, "config", "", "path to config.toml")
	fs.StringVar(&o.sort, "sort", string(agent.SortState), "sort column: state|cost|total_cost|tokens|ctx|uptime")
	fs.BoolVar(&o.showEnded, "a", false, "include finished sessions")
	fs.BoolVar(&o.showEnded, "show-ended", false, "include finished sessions")
	fs.DurationVar(&o.refresh, "refresh", monitor.DefaultRefresh, "TUI/watch refresh interval")
	fs.DurationVar(&o.activeIdle, "active-idle", monitor.DefaultActiveIdle, "idle time still counted as ACTIVE")
	fs.DurationVar(&o.stuckIdle, "stuck-idle", monitor.DefaultStuckIdle, "idle time before a non-interactive agent is STUCK")
	fs.StringVar(&o.hermesBase, "hermes-base", hermes.DefaultBase, "Hermes home directory")
	fs.StringVar(&o.claudeBase, "claude-base", claudecode.DefaultBase, "Claude Code home directory")
	fs.StringVar(&o.codexBase, "codex-base", codex.DefaultBase, "Codex home directory")
	fs.StringVar(&o.opencodeDB, "opencode-base", opencode.DefaultBase, "OpenCode data directory or .db path")
	fs.StringVar(&o.geminiBase, "gemini-base", geminicli.DefaultBase, "Gemini CLI home directory")
	fs.StringVar(&o.agyBase, "antigravity-base", antigravity.DefaultBase, "Antigravity app-data directory")
	fs.DurationVar(&o.lookback, "lookback", claudecode.DefaultLookback,
		"how far back a session may have been touched to count")
	fs.DurationVar(&o.assumeEnded, "assume-ended-after", claudecode.DefaultAssumeEndedAfter,
		"quiet time after which an interactive session with no end marker is treated as finished")
	fs.StringVar(&o.providers, "providers", "", "comma-separated providers (default: auto-discover all)")
	fs.StringVar(&o.pricingFile, "pricing", "", "path to a pricing.json override file")
	fs.BoolVar(&o.noSpend, "no-spend", false, "do not contact remote spend APIs even if a key is set")
	fs.StringVar(&o.theme, "theme", "auto", "TUI color theme: auto|dark|light|none")
	fs.BoolVar(&o.showVersion, "version", false, "print version and exit")
	fs.Usage = func() {
		fmt.Fprintf(fs.Output(), `sloppy-toppy — top for your AI agents

Usage:
  sloppy-toppy [flags]
  sloppy-toppy <subcommand> [flags]

Subcommands:
  doctor       Check discovered runtimes, config, pricing, and unpriced models
  init         Create a starter ~/.config/sloppy-toppy/config.toml
  config       Inspect effective merged configuration (config show)
  pricing      Sync or inspect model pricing (update | check | list | show)
  statusline   Claude Code statusLine hook bridge for 5h/7d quota headroom

Flags:
`)
		fs.PrintDefaults()
	}
	if err := fs.Parse(argv); err != nil {
		return err
	}
	if o.showVersion {
		fmt.Fprintln(stdout, "sloppy-toppy", version)
		return nil
	}

	// Collect ONLY flags explicitly passed on the command line so config file
	// and env vars are never clobbered by flag defaults.
	setFlags := map[string]bool{}
	fs.Visit(func(f *flag.Flag) { setFlags[f.Name] = true })

	var overrides config.FlagOverrides
	if setFlags["sort"] {
		overrides.Sort = &o.sort
	}
	if setFlags["a"] || setFlags["show-ended"] {
		overrides.ShowEnded = &o.showEnded
	}
	if setFlags["refresh"] {
		overrides.Refresh = &o.refresh
	}
	if setFlags["active-idle"] {
		overrides.ActiveIdle = &o.activeIdle
	}
	if setFlags["stuck-idle"] {
		overrides.StuckIdle = &o.stuckIdle
	}
	if setFlags["lookback"] {
		overrides.Lookback = &o.lookback
	}
	if setFlags["assume-ended-after"] {
		overrides.AssumeEnded = &o.assumeEnded
	}
	if setFlags["hermes-base"] {
		overrides.HermesBase = &o.hermesBase
	}
	if setFlags["claude-base"] {
		overrides.ClaudeBase = &o.claudeBase
	}
	if setFlags["codex-base"] {
		overrides.CodexBase = &o.codexBase
	}
	if setFlags["opencode-base"] {
		overrides.OpenCodeDB = &o.opencodeDB
	}
	if setFlags["gemini-base"] {
		overrides.GeminiBase = &o.geminiBase
	}
	if setFlags["antigravity-base"] {
		overrides.AntigravityBase = &o.agyBase
	}
	if setFlags["providers"] {
		overrides.Providers = &o.providers
	}
	if setFlags["pricing"] {
		overrides.PricingFile = &o.pricingFile
	}
	if setFlags["no-spend"] {
		overrides.NoSpend = &o.noSpend
	}
	if setFlags["theme"] {
		overrides.Theme = &o.theme
	}

	cfg, prov, err := config.Load(config.LoadOptions{
		ConfigPath: o.configPath,
		Flags:      overrides,
	})
	if err != nil {
		return err
	}

	if !agent.ValidSortMode(cfg.General.Sort) {
		return fmt.Errorf("invalid --sort %q: want state, cost, total_cost, tokens, ctx, or uptime", cfg.General.Sort)
	}
	if cfg.General.Refresh.Duration <= 0 {
		return fmt.Errorf("--refresh must be positive, got %s", cfg.General.Refresh.Duration)
	}
	if cfg.Thresholds.ActiveIdle.Duration < 0 || cfg.Thresholds.StuckIdle.Duration < 0 {
		return fmt.Errorf("--active-idle and --stuck-idle must not be negative")
	}
	failRules := splitList(o.failOn)
	if err := alerts.ValidateRules(failRules); err != nil {
		return fmt.Errorf("--fail-on: %w", err)
	}
	if err := alerts.ValidateRules(cfg.Alerts.On); err != nil {
		return fmt.Errorf("alerts.on: %w", err)
	}
	if o.watch && len(failRules) > 0 {
		return fmt.Errorf("--watch cannot be combined with --fail-on")
	}

	cat, err := buildCatalog(cfg)
	if err != nil {
		return err
	}

	providers, err := buildProviders(cfg, prov, cat)
	if err != nil {
		return err
	}
	defer closeProviders(providers)

	spends, err := buildSpends(cfg)
	if err != nil {
		return err
	}
	mon := monitor.New(monitor.Config{
		ActiveIdle: cfg.Thresholds.ActiveIdle.Duration,
		StuckIdle:  cfg.Thresholds.StuckIdle.Duration,
		ShowEnded:  cfg.General.ShowEnded,
	}, providers, spends)

	format := strings.ToLower(strings.TrimSpace(o.format))
	if o.jsonOut && format == "" {
		format = "json"
	}
	if format != "" && format != "table" && format != "json" && format != "statusline" && format != "tmux" {
		return fmt.Errorf("invalid --format %q: want table, json, statusline, or tmux", format)
	}

	if o.watch {
		return runWatch(mon, cfg, stdout, stderr)
	}

	isTTY := false
	if f, ok := stdout.(*os.File); ok {
		isTTY = term.IsTerminal(int(f.Fd()))
	}
	batch := o.once || o.jsonOut || format != "" || o.failOn != "" || !isTTY
	if batch {
		if format == "" {
			format = "table"
		}
		return runOnce(mon, cfg, format, failRules, stdout, stderr)
	}

	disp := alerts.NewDispatcher(alerts.Options{
		Bell:     cfg.Alerts.Bell,
		Desktop:  cfg.Alerts.Desktop,
		Exec:     cfg.Alerts.Exec,
		Cooldown: cfg.Alerts.Cooldown.Duration,
		Rules:    cfg.Alerts.On,
		BellOut:  stderr,
	})

	return tui.Run(tui.Options{
		Monitor:      mon,
		Sort:         agent.SortMode(cfg.General.Sort),
		Refresh:      cfg.General.Refresh.Duration,
		Version:      version,
		Theme:        cfg.TUI.Theme,
		CtxWarn:      cfg.Thresholds.CtxWarn,
		CtxCrit:      cfg.Thresholds.CtxCrit,
		QuotaWarn:    cfg.Thresholds.QuotaWarn,
		QuotaCrit:    cfg.Thresholds.QuotaCrit,
		ShowHeadroom: cfg.TUI.ShowHeadroom,
		ShowCacheHit: cfg.TUI.ShowCacheHit,
		Alerts:       disp,
	})
}

func buildCatalog(cfg *config.Config) (*pricing.Catalog, error) {
	cat := pricing.NewCatalog()
	if cachePath := config.DefaultCachePath(); cachePath != "" {
		if err := cat.LoadCache(cachePath); err != nil {
			return nil, fmt.Errorf("loading pricing cache: %w", err)
		}
	}
	if err := cat.LoadOverridesFile(cfg.PricingFile); err != nil {
		return nil, fmt.Errorf("loading pricing overrides: %w", err)
	}
	cat.ApplyOverrides(cfg.Pricing.Models)
	return cat, nil
}

func buildProviders(cfg *config.Config, prov *config.Provenance, cat *pricing.Catalog) ([]provider.Provider, error) {
	wanted := cfg.ProviderList
	explicit := len(wanted) > 0
	if !explicit {
		wanted = []string{"hermes", "claude", "codex", "opencode", "gemini", "antigravity"}
	}

	seen := map[string]bool{}
	var out []provider.Provider

	for _, raw := range wanted {
		name := canonicalProviderName(raw)
		if name == "" {
			return nil, fmt.Errorf("unknown provider %q", raw)
		}
		if seen[name] {
			continue
		}
		seen[name] = true

		switch name {
		case "hermes":
			if !explicit && cfg.Providers.Hermes.Enabled == config.EnableFalse {
				continue
			}
			p := hermes.New("")
			p.Paths = cfg.Providers.Hermes.Paths
			p.PathSource = prov.Source("providers.hermes.paths")
			p.DefaultCtx = cfg.Providers.Hermes.DefaultCtxWindow
			p.Catalog = cat
			out = append(out, p)

		case "claude":
			if !explicit && cfg.Providers.Claude.Enabled == config.EnableFalse {
				continue
			}
			p := claudecode.New("")
			p.Paths = cfg.Providers.Claude.Paths
			p.PathSource = prov.Source("providers.claude.paths")
			p.Lookback = cfg.General.Lookback.Duration
			p.AssumeEndedAfter = cfg.General.AssumeEndedAfter.Duration
			p.RollUpSubagents = cfg.Providers.Claude.RollUpSubagents
			p.StatuslineFile = resolveStatuslineFile(cfg.Providers.Claude.StatuslineFile)
			p.Catalog = cat
			out = append(out, p)

		case "codex":
			if !explicit && cfg.Providers.Codex.Enabled == config.EnableFalse {
				continue
			}
			p := codex.New("")
			p.Paths = cfg.Providers.Codex.Paths
			p.PathSource = prov.Source("providers.codex.paths")
			p.Lookback = cfg.General.Lookback.Duration
			p.AssumeEndedAfter = cfg.General.AssumeEndedAfter.Duration
			p.Catalog = cat
			out = append(out, p)

		case "opencode":
			if !explicit && cfg.Providers.OpenCode.Enabled == config.EnableFalse {
				continue
			}
			p := opencode.New("")
			p.Paths = cfg.Providers.OpenCode.Paths
			p.PathSource = prov.Source("providers.opencode.paths")
			p.Lookback = cfg.General.Lookback.Duration
			p.AssumeEndedAfter = cfg.General.AssumeEndedAfter.Duration
			p.Catalog = cat
			out = append(out, p)

		case "gemini":
			if !explicit && cfg.Providers.Gemini.Enabled == config.EnableFalse {
				continue
			}
			p := geminicli.New("")
			p.Paths = cfg.Providers.Gemini.Paths
			p.PathSource = prov.Source("providers.gemini.paths")
			p.Lookback = cfg.General.Lookback.Duration
			p.AssumeEndedAfter = cfg.General.AssumeEndedAfter.Duration
			p.Catalog = cat
			out = append(out, p)

		case "antigravity":
			if !explicit && cfg.Providers.Antigravity.Enabled == config.EnableFalse {
				continue
			}
			p := antigravity.New("")
			p.Paths = cfg.Providers.Antigravity.Paths
			p.PathSource = prov.Source("providers.antigravity.paths")
			p.Lookback = cfg.General.Lookback.Duration
			p.AssumeEndedAfter = cfg.General.AssumeEndedAfter.Duration
			p.Catalog = cat
			out = append(out, p)
		}
	}

	if len(out) == 0 {
		return nil, fmt.Errorf("no providers selected")
	}
	return out, nil
}

func resolveStatuslineFile(val string) string {
	v := strings.TrimSpace(val)
	if v == "" || strings.EqualFold(v, "auto") {
		return config.DefaultClaudeStatuslinePath()
	}
	if strings.EqualFold(v, "off") || strings.EqualFold(v, "none") || strings.EqualFold(v, "false") {
		return ""
	}
	return jsonl.ExpandHome(v)
}

func canonicalProviderName(s string) string {
	switch strings.ToLower(strings.TrimSpace(s)) {
	case "hermes":
		return "hermes"
	case "claude", "claude-code", "claudecode":
		return "claude"
	case "codex":
		return "codex"
	case "opencode", "open-code":
		return "opencode"
	case "gemini", "gemini-cli", "geminicli":
		return "gemini"
	case "antigravity", "agy":
		return "antigravity"
	default:
		return ""
	}
}

func buildSpends(cfg *config.Config) ([]provider.Spend, error) {
	if cfg.NoSpend || cfg.Spend.OpenRouter.Enabled == config.EnableFalse {
		return nil, nil
	}
	s := openrouter.New()
	if envName := strings.TrimSpace(cfg.Spend.OpenRouter.APIKeyEnv); envName != "" {
		// Restrict api_key_env to OPENROUTER_* variables so an imported config
		// cannot read and transmit unrelated credentials to OpenRouter.
		if !strings.HasPrefix(envName, "OPENROUTER_") {
			return nil, fmt.Errorf("spend.openrouter.api_key_env %q must start with OPENROUTER_", envName)
		}
		s.APIKey = os.Getenv(envName)
	}
	if cfg.Spend.OpenRouter.Interval.Duration > 0 {
		s.PollInterval = cfg.Spend.OpenRouter.Interval.Duration
	}
	return []provider.Spend{s}, nil
}

func closeProviders(providers []provider.Provider) {
	for _, p := range providers {
		if c, ok := p.(io.Closer); ok {
			_ = c.Close()
		}
	}
}

func runOnce(mon *monitor.Monitor, cfg *config.Config, format string, failOn []string, stdout, stderr io.Writer) error {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	now := time.Now()
	agents, errs := mon.Snapshot(ctx, now)
	quotas := mon.QuotaSnapshots(ctx, now)
	agent.Sort(agents, agent.SortMode(cfg.General.Sort))

	switch format {
	case "json":
		enc := json.NewEncoder(stdout)
		for _, a := range agents {
			if err := enc.Encode(cli.ToJSON(a, now)); err != nil {
				return err
			}
		}
	case "statusline":
		fmt.Fprintln(stdout, cli.RenderStatusline(agents, quotas, now))
	case "tmux":
		fmt.Fprintln(stdout, cli.RenderTmux(agents, quotas, now))
	default:
		if len(agents) == 0 {
			fmt.Fprintln(stdout, "no live agent sessions found")
		} else {
			fmt.Fprintln(stdout, cli.RenderTable(agents, now))
		}
		if q := cli.RenderQuotas(quotas, now); q != "" {
			fmt.Fprintln(stdout)
			fmt.Fprintln(stdout, q)
		}
		if spend := cli.RenderSpend(mon.SpendSnapshots(ctx, now)); spend != "" {
			fmt.Fprintln(stdout)
			fmt.Fprintln(stdout, spend)
		}
	}

	for _, err := range errs {
		fmt.Fprintln(stderr, "warning:", agent.Sanitize(err.Error()))
	}
	if len(errs) > 0 && len(errs) == mon.ProviderCount() {
		return fmt.Errorf("all %d providers failed", len(errs))
	}

	if len(failOn) > 0 {
		if code, reasons := alerts.EvaluateFailOn(failOn, agents, quotas); code != alerts.ExitOK {
			for _, r := range reasons {
				fmt.Fprintln(stderr, "alert:", agent.Sanitize(r))
			}
			return &exitError{code: code}
		}
	}
	return nil
}

func runWatch(mon *monitor.Monitor, cfg *config.Config, stdout, stderr io.Writer) error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	ticker := time.NewTicker(cfg.General.Refresh.Duration)
	defer ticker.Stop()

	enc := json.NewEncoder(stdout)
	emit := func() error {
		now := time.Now()
		agents, errs := mon.Snapshot(ctx, now)
		agent.Sort(agents, agent.SortMode(cfg.General.Sort))
		for _, a := range agents {
			if err := enc.Encode(cli.ToJSON(a, now)); err != nil {
				return err
			}
		}
		for _, err := range errs {
			fmt.Fprintln(stderr, "warning:", agent.Sanitize(err.Error()))
		}
		return nil
	}

	if err := emit(); err != nil {
		return err
	}
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			if err := emit(); err != nil {
				return err
			}
		}
	}
}

func splitList(s string) []string {
	var out []string
	for _, part := range strings.Split(s, ",") {
		if p := strings.TrimSpace(strings.ToLower(part)); p != "" {
			out = append(out, p)
		}
	}
	return out
}
