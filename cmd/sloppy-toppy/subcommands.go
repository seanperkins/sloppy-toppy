package main

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/seanperkins/sloppy-toppy/internal/agent"
	"github.com/seanperkins/sloppy-toppy/internal/config"
	"github.com/seanperkins/sloppy-toppy/internal/pricing"
	"github.com/seanperkins/sloppy-toppy/internal/provider"
	"github.com/seanperkins/sloppy-toppy/internal/provider/claudecode"
)

// ---------------------------------------------------------------------------
// doctor
// ---------------------------------------------------------------------------

type doctorReport struct {
	ConfigFile string                  `json:"config_file"`
	Pricing    pricing.CatalogStats    `json:"pricing"`
	Providers  []provider.DetectReport `json:"providers"`
	Spend      string                  `json:"spend"`
	Issues     []string                `json:"issues"`
}

func runDoctor(argv []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("sloppy-toppy doctor", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var cfgPath string
	var jsonOut bool
	fs.StringVar(&cfgPath, "config", "", "path to config.toml")
	fs.BoolVar(&jsonOut, "json", false, "output JSON report")
	if err := fs.Parse(argv); err != nil {
		return err
	}

	cfg, prov, err := config.Load(config.LoadOptions{ConfigPath: cfgPath})
	if err != nil {
		return err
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

	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()
	now := time.Now()

	rep := doctorReport{
		ConfigFile: cfg.ConfigFile,
		Pricing:    cat.Stats(),
	}
	if rep.ConfigFile == "" {
		rep.ConfigFile = config.DefaultConfigPath() + " (not found; using defaults)"
	}

	unpriced := map[string]string{}
	for _, p := range providers {
		if det, ok := p.(provider.Detector); ok {
			dr := det.Detect(ctx, now)
			rep.Providers = append(rep.Providers, dr)
		}
		agents, _ := p.Poll(ctx, now)
		for _, a := range agents {
			if a.Model != "" && !a.CostSource.Known() {
				unpriced[a.Model] = a.Provider
			}
		}
	}

	apiEnv := cfg.Spend.OpenRouter.APIKeyEnv
	if apiEnv == "" {
		apiEnv = "OPENROUTER_API_KEY"
	}
	if cfg.NoSpend || cfg.Spend.OpenRouter.Enabled == config.EnableFalse {
		rep.Spend = "disabled"
	} else if os.Getenv(apiEnv) != "" {
		rep.Spend = "active (" + apiEnv + " set)"
	} else {
		rep.Spend = "off (" + apiEnv + " not set)"
	}

	if rep.Pricing.CacheCount > 0 && cfg.Pricing.CacheTTL.Duration > 0 && now.Sub(rep.Pricing.CacheUpdatedAt) > cfg.Pricing.CacheTTL.Duration {
		rep.Issues = append(rep.Issues,
			fmt.Sprintf("pricing cache is %s old — run `sloppy-toppy pricing update`", agent.FmtUptime(now.Sub(rep.Pricing.CacheUpdatedAt))))
	}
	models := make([]string, 0, len(unpriced))
	for m := range unpriced {
		models = append(models, m)
	}
	sort.Strings(models)
	for _, m := range models {
		sm := agent.Sanitize(m)
		rep.Issues = append(rep.Issues,
			fmt.Sprintf("%s model %q has no pricing (shown as ?) — run `sloppy-toppy pricing update` or add [pricing.models.%q] to config.toml",
				agent.Sanitize(unpriced[m]), sm, sm))
	}

	if jsonOut {
		enc := json.NewEncoder(stdout)
		enc.SetIndent("", "  ")
		return enc.Encode(rep)
	}

	fmt.Fprintf(stdout, "config    %s\n", rep.ConfigFile)
	cacheNote := "none (run `sloppy-toppy pricing update`)"
	if rep.Pricing.CacheCount > 0 {
		cacheNote = fmt.Sprintf("%d models from %s (%s ago)",
			rep.Pricing.CacheCount, rep.Pricing.CacheSource, agent.FmtUptime(now.Sub(rep.Pricing.CacheUpdatedAt)))
	}
	fmt.Fprintf(stdout, "pricing   embedded: %d models · cache: %s · overrides: %d\n\n",
		rep.Pricing.EmbeddedCount, cacheNote, rep.Pricing.OverrideCount)

	fmt.Fprintln(stdout, "providers:")
	for _, dr := range rep.Providers {
		fmt.Fprintf(stdout, "  %-12s %-4s %s (%s) · %s\n", dr.Name, dr.Status, dr.Path, dr.PathSource, dr.Detail)
	}
	fmt.Fprintf(stdout, "\nspend:\n  openrouter   %s\n", rep.Spend)

	if len(rep.Issues) > 0 {
		fmt.Fprintf(stdout, "\nissues (%d):\n", len(rep.Issues))
		for _, iss := range rep.Issues {
			fmt.Fprintf(stdout, "  ! %s\n", iss)
		}
	} else {
		fmt.Fprintln(stdout, "\nno issues found.")
	}
	return nil
}

// ---------------------------------------------------------------------------
// init
// ---------------------------------------------------------------------------

func runInit(argv []string, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("sloppy-toppy init", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var cfgPath string
	var printOnly, force, yes bool
	fs.StringVar(&cfgPath, "config", "", "destination config.toml path")
	fs.BoolVar(&printOnly, "print", false, "print starter config to stdout instead of writing")
	fs.BoolVar(&force, "force", false, "overwrite existing config.toml")
	fs.BoolVar(&yes, "yes", false, "non-interactive write")
	if err := fs.Parse(argv); err != nil {
		return err
	}
	_ = yes

	cfg, prov, err := config.Load(config.LoadOptions{})
	if err != nil {
		return err
	}
	cat := pricing.NewCatalog()
	providers, err := buildProviders(cfg, prov, cat)
	if err != nil {
		return err
	}
	defer closeProviders(providers)

	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	now := time.Now()

	var detected []config.DetectedRuntime
	for _, p := range providers {
		if det, ok := p.(provider.Detector); ok {
			dr := det.Detect(ctx, now)
			detected = append(detected, config.DetectedRuntime{
				Name:  dr.Name,
				Path:  dr.Path,
				Found: dr.Status == provider.DetectOK,
			})
		}
	}

	content := config.RenderStarterTOML(detected)
	if printOnly {
		fmt.Fprint(stdout, content)
		return nil
	}

	if cfgPath == "" {
		cfgPath = config.DefaultConfigPath()
	}
	if cfgPath == "" {
		return fmt.Errorf("cannot determine home directory for config.toml")
	}
	dir := filepath.Dir(cfgPath)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	if !force {
		f, err := os.OpenFile(cfgPath, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
		if err != nil {
			if os.IsExist(err) {
				return fmt.Errorf("%s already exists (use --force to overwrite or --print to preview)", cfgPath)
			}
			return err
		}
		if _, err := f.WriteString(content); err != nil {
			_ = f.Close()
			_ = os.Remove(cfgPath)
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
	} else {
		f, err := os.CreateTemp(dir, ".config-*.tmp")
		if err != nil {
			return err
		}
		tmp := f.Name()
		cleanup := true
		defer func() {
			if cleanup {
				_ = os.Remove(tmp)
			}
		}()
		if err := f.Chmod(0o600); err != nil {
			_ = f.Close()
			return err
		}
		if _, err := f.WriteString(content); err != nil {
			_ = f.Close()
			return err
		}
		if err := f.Close(); err != nil {
			return err
		}
		if err := os.Rename(tmp, cfgPath); err != nil {
			return err
		}
		cleanup = false
	}
	fmt.Fprintf(stdout, "wrote starter config to %s\n", cfgPath)
	return nil
}

// ---------------------------------------------------------------------------
// config
// ---------------------------------------------------------------------------

func runConfigCmd(argv []string, stdout, stderr io.Writer) error {
	if len(argv) == 0 || argv[0] == "-h" || argv[0] == "--help" {
		fmt.Fprintln(stderr, "Usage: sloppy-toppy config show [--config <path>]")
		return nil
	}
	if argv[0] != "show" {
		return fmt.Errorf("unknown config subcommand %q (want: show)", argv[0])
	}
	fs := flag.NewFlagSet("sloppy-toppy config show", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var cfgPath string
	fs.StringVar(&cfgPath, "config", "", "path to config.toml")
	if err := fs.Parse(argv[1:]); err != nil {
		return err
	}
	cfg, prov, err := config.Load(config.LoadOptions{ConfigPath: cfgPath})
	if err != nil {
		return err
	}
	fmt.Fprint(stdout, config.FormatEffective(cfg, prov))
	return nil
}

// ---------------------------------------------------------------------------
// pricing
// ---------------------------------------------------------------------------

func runPricingCmd(argv []string, stdout, stderr io.Writer) error {
	if len(argv) == 0 || argv[0] == "-h" || argv[0] == "--help" {
		fmt.Fprintln(stderr, "Usage: sloppy-toppy pricing <update|check|list|show> [args]")
		return nil
	}
	switch argv[0] {
	case "update":
		fs := flag.NewFlagSet("sloppy-toppy pricing update", flag.ContinueOnError)
		fs.SetOutput(stderr)
		var cfgPath, source, cachePath string
		fs.StringVar(&cfgPath, "config", "", "path to config.toml")
		fs.StringVar(&source, "source", "", "pricing source: models.dev|litellm|openrouter")
		fs.StringVar(&cachePath, "cache", "", "destination cache file path")
		if err := fs.Parse(argv[1:]); err != nil {
			return err
		}
		cfg, _, err := config.Load(config.LoadOptions{ConfigPath: cfgPath})
		if err != nil {
			return err
		}
		if source == "" {
			source = cfg.Pricing.Source
		}
		if cachePath == "" {
			cachePath = config.DefaultCachePath()
		}
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		res, err := pricing.UpdateCache(ctx, nil, source, cfg.Pricing.FallbackSources, cachePath)
		if err != nil {
			return err
		}
		fmt.Fprintf(stdout, "updated pricing cache: %d models from %s -> %s\n", res.ModelCount, res.Source, res.CachePath)
		return nil

	case "show":
		fs := flag.NewFlagSet("sloppy-toppy pricing show", flag.ContinueOnError)
		fs.SetOutput(stderr)
		var cfgPath string
		fs.StringVar(&cfgPath, "config", "", "path to config.toml")
		if err := fs.Parse(argv[1:]); err != nil {
			return err
		}
		if fs.NArg() == 0 {
			return fmt.Errorf("usage: sloppy-toppy pricing show <model>")
		}
		model := fs.Arg(0)
		cfg, _, err := config.Load(config.LoadOptions{ConfigPath: cfgPath})
		if err != nil {
			return err
		}
		cat, err := buildCatalog(cfg)
		if err != nil {
			return err
		}
		r, src, ok := cat.LookupWithSource(model, time.Now())
		if !ok {
			return fmt.Errorf("no pricing found for %q (normalized: %q)", model, pricing.Normalize(model))
		}
		win, _ := cat.ContextWindow(model)
		fmt.Fprintf(stdout, "model:         %s (normalized: %s)\n", model, pricing.Normalize(model))
		fmt.Fprintf(stdout, "source:        %s\n", src)
		fmt.Fprintf(stdout, "input/MTok:    $%.4f\n", r.InputPerMTok)
		fmt.Fprintf(stdout, "output/MTok:   $%.4f\n", r.OutputPerMTok)
		fmt.Fprintf(stdout, "cache read:    %.2fx\n", r.CacheReadMult)
		fmt.Fprintf(stdout, "cache write:   %.2fx (5m) / %.2fx (1h)\n", r.CacheWriteMult, r.CacheWrite1hMult)
		if win > 0 {
			fmt.Fprintf(stdout, "context:       %s tokens\n", agent.FmtTokens(win))
		}
		return nil

	case "list":
		fs := flag.NewFlagSet("sloppy-toppy pricing list", flag.ContinueOnError)
		fs.SetOutput(stderr)
		var cfgPath string
		fs.StringVar(&cfgPath, "config", "", "path to config.toml")
		if err := fs.Parse(argv[1:]); err != nil {
			return err
		}
		filter := ""
		if fs.NArg() > 0 {
			filter = fs.Arg(0)
		}
		cfg, _, err := config.Load(config.LoadOptions{ConfigPath: cfgPath})
		if err != nil {
			return err
		}
		cat, err := buildCatalog(cfg)
		if err != nil {
			return err
		}
		entries := cat.List(filter)
		fmt.Fprintf(stdout, "%-32s %9s %9s %9s  %s\n", "MODEL", "IN/MTOK", "OUT/MTOK", "CONTEXT", "SOURCE")
		for _, e := range entries {
			win := "—"
			if e.Rates.ContextWindow > 0 {
				win = agent.FmtTokens(e.Rates.ContextWindow)
			}
			fmt.Fprintf(stdout, "%-32s %9.2f %9.2f %9s  %s\n",
				agent.Truncate(e.Model, 32), e.Rates.InputPerMTok, e.Rates.OutputPerMTok, win, e.Source)
		}
		return nil

	case "check":
		fs := flag.NewFlagSet("sloppy-toppy pricing check", flag.ContinueOnError)
		fs.SetOutput(stderr)
		var cfgPath string
		fs.StringVar(&cfgPath, "config", "", "path to config.toml")
		if err := fs.Parse(argv[1:]); err != nil {
			return err
		}
		cfg, prov, err := config.Load(config.LoadOptions{ConfigPath: cfgPath})
		if err != nil {
			return err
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

		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		now := time.Now()
		missing := map[string]bool{}
		for _, p := range providers {
			agents, _ := p.Poll(ctx, now)
			for _, a := range agents {
				if a.Model != "" && !a.CostSource.Known() {
					missing[a.Model] = true
				}
			}
		}
		if len(missing) == 0 {
			fmt.Fprintln(stdout, "all discovered models have pricing.")
			return nil
		}
		models := make([]string, 0, len(missing))
		for m := range missing {
			models = append(models, m)
		}
		sort.Strings(models)
		for _, m := range models {
			fmt.Fprintf(stdout, "missing pricing: %s\n", agent.Sanitize(m))
		}
		return &exitError{code: 1}

	default:
		return fmt.Errorf("unknown pricing subcommand %q (want: update, check, list, show)", argv[0])
	}
}

// ---------------------------------------------------------------------------
// statusline (Headroom-inspired zero-network Claude Code quota bridge)
// ---------------------------------------------------------------------------

func runStatuslineCmd(argv []string, stdin io.Reader, stdout, stderr io.Writer) error {
	fs := flag.NewFlagSet("sloppy-toppy statusline", flag.ContinueOnError)
	fs.SetOutput(stderr)
	var stateFile string
	var install bool
	fs.StringVar(&stateFile, "state-file", "", "where to cache captured Claude Code statusLine JSON")
	fs.BoolVar(&install, "install", false, "print the ~/.claude/settings.json snippet to enable the bridge")
	if err := fs.Parse(argv); err != nil {
		return err
	}

	if install {
		fmt.Fprintln(stdout, `Add this to ~/.claude/settings.json to capture Claude Code's official 5h/7d quotas locally (zero network, zero Keychain):

  "statusLine": {
    "type": "command",
    "command": "sloppy-toppy statusline"
  }`)
		return nil
	}

	if stateFile == "" {
		stateFile = config.DefaultClaudeStatuslinePath()
	}
	raw, err := io.ReadAll(io.LimitReader(stdin, 1<<20))
	if err != nil {
		return err
	}
	if len(strings.TrimSpace(string(raw))) == 0 {
		return nil
	}
	snap, err := claudecode.WriteStatuslineSnapshot(stateFile, raw, time.Now())
	if err != nil {
		return err
	}
	if line := claudecode.FormatStatusline(snap); line != "" {
		fmt.Fprintln(stdout, line)
	}
	return nil
}
