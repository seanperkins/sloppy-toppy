// Package config loads sloppy-toppy configuration with a strict, predictable
// precedence chain:
//
//  1. Built-in defaults
//  2. Upstream runtime environment variables (CLAUDE_CONFIG_DIR, CODEX_HOME,
//     HERMES_HOME, GEMINI_DATA_DIR, XDG_*)
//  3. Config file (--config > $SLOPPY_TOPPY_CONFIG > $XDG_CONFIG_HOME/sloppy-toppy/config.toml)
//  4. SLOPPY_TOPPY_* environment variables
//  5. Explicit CLI flags
package config

import (
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/BurntSushi/toml"

	"github.com/seanperkins/sloppy-toppy/internal/pricing"
)

// Duration wraps time.Duration for human-readable TOML strings ("2s", "12h").
type Duration struct {
	time.Duration
}

func (d *Duration) UnmarshalText(text []byte) error {
	v, err := time.ParseDuration(strings.TrimSpace(string(text)))
	if err != nil {
		return err
	}
	d.Duration = v
	return nil
}

func (d Duration) MarshalText() ([]byte, error) {
	return []byte(d.Duration.String()), nil
}

// EnableMode is "auto", "true", or "false", accepting both TOML strings and booleans.
type EnableMode string

const (
	EnableAuto  EnableMode = "auto"
	EnableTrue  EnableMode = "true"
	EnableFalse EnableMode = "false"
)

func (e *EnableMode) UnmarshalTOML(v any) error {
	switch x := v.(type) {
	case bool:
		if x {
			*e = EnableTrue
		} else {
			*e = EnableFalse
		}
		return nil
	case string:
		switch strings.ToLower(strings.TrimSpace(x)) {
		case "", "auto":
			*e = EnableAuto
		case "true", "yes", "on", "1":
			*e = EnableTrue
		case "false", "no", "off", "0":
			*e = EnableFalse
		default:
			return fmt.Errorf("invalid enabled value %q (want auto, true, or false)", x)
		}
		return nil
	default:
		return fmt.Errorf("invalid enabled type %T", v)
	}
}

// Config is the unified runtime configuration for sloppy-toppy.
type Config struct {
	General    GeneralConfig    `toml:"general"`
	Thresholds ThresholdsConfig `toml:"thresholds"`
	Providers  ProvidersConfig  `toml:"providers"`
	Spend      SpendConfig      `toml:"spend"`
	Pricing    PricingConfig    `toml:"pricing"`
	TUI        TUIConfig        `toml:"tui"`
	Alerts     AlertsConfig     `toml:"alerts"`

	// Runtime/CLI toggles (populated from env/flags as well).
	ProviderList []string `toml:"-"`
	NoSpend      bool     `toml:"-"`
	ConfigFile   string   `toml:"-"`
	PricingFile  string   `toml:"-"`
}

type GeneralConfig struct {
	Refresh          Duration `toml:"refresh"`
	Sort             string   `toml:"sort"`
	ShowEnded        bool     `toml:"show_ended"`
	Lookback         Duration `toml:"lookback"`
	AssumeEndedAfter Duration `toml:"assume_ended_after"`
}

type ThresholdsConfig struct {
	ActiveIdle   Duration `toml:"active_idle"`
	StuckIdle    Duration `toml:"stuck_idle"`
	CtxWarn      int      `toml:"ctx_warn"`
	CtxCrit      int      `toml:"ctx_crit"`
	QuotaWarn    int      `toml:"quota_warn"`
	QuotaCrit    int      `toml:"quota_crit"`
	CostRateWarn float64  `toml:"cost_rate_warn"`
}

type ProvidersConfig struct {
	Claude      ClaudeProviderConfig `toml:"claude"`
	Codex       PathProviderConfig   `toml:"codex"`
	Hermes      HermesProviderConfig `toml:"hermes"`
	OpenCode    PathProviderConfig   `toml:"opencode"`
	Gemini      PathProviderConfig   `toml:"gemini"`
	Antigravity PathProviderConfig   `toml:"antigravity"`
}

type ClaudeProviderConfig struct {
	Enabled         EnableMode `toml:"enabled"`
	Paths           []string   `toml:"paths"`
	RollUpSubagents bool       `toml:"roll_up_subagents"`
	StatuslineFile  string     `toml:"statusline_file"`
}

type PathProviderConfig struct {
	Enabled EnableMode `toml:"enabled"`
	Paths   []string   `toml:"paths"`
}

type HermesProviderConfig struct {
	Enabled          EnableMode `toml:"enabled"`
	Paths            []string   `toml:"paths"`
	DefaultCtxWindow int64      `toml:"default_ctx_window"`
}

type SpendConfig struct {
	OpenRouter OpenRouterSpendConfig `toml:"openrouter"`
}

type OpenRouterSpendConfig struct {
	Enabled   EnableMode `toml:"enabled"`
	APIKeyEnv string     `toml:"api_key_env"`
	Interval  Duration   `toml:"interval"`
}

type PricingConfig struct {
	Source          string                           `toml:"source"`
	FallbackSources []string                         `toml:"fallback_sources"`
	AutoSync        bool                             `toml:"auto_sync"`
	CacheTTL        Duration                         `toml:"cache_ttl"`
	Models          map[string]pricing.OverrideRates `toml:"models"`
}

type TUIConfig struct {
	Theme        string `toml:"theme"`
	ShowHeadroom bool   `toml:"show_headroom"`
	ShowCacheHit bool   `toml:"show_cache_hit"`
}

type AlertsConfig struct {
	Bell     bool     `toml:"bell"`
	Desktop  bool     `toml:"desktop"`
	Cooldown Duration `toml:"cooldown"`
	On       []string `toml:"on"`
	Exec     string   `toml:"exec"`
}

// FlagOverrides carries only CLI flags the caller explicitly passed.
type FlagOverrides struct {
	Sort            *string
	ShowEnded       *bool
	Refresh         *time.Duration
	ActiveIdle      *time.Duration
	StuckIdle       *time.Duration
	Lookback        *time.Duration
	AssumeEnded     *time.Duration
	HermesBase      *string
	ClaudeBase      *string
	CodexBase       *string
	OpenCodeDB      *string
	GeminiBase      *string
	AntigravityBase *string
	Providers       *string
	PricingFile     *string
	NoSpend         *bool
	Theme           *string
}

// LoadOptions configures how Config is loaded.
type LoadOptions struct {
	ConfigPath string
	Flags      FlagOverrides
}

// Provenance records where each configuration key received its final value.
type Provenance struct {
	sources map[string]string
}

func newProvenance() *Provenance {
	return &Provenance{sources: map[string]string{}}
}

func (p *Provenance) set(key, src string) {
	p.sources[key] = src
}

// Source returns the provenance string for key (e.g. "default", "env:CODEX_HOME", "file:...", "flag").
func (p *Provenance) Source(key string) string {
	if s, ok := p.sources[key]; ok {
		return s
	}
	return "default"
}

// Entries returns all tracked keys sorted alphabetically.
func (p *Provenance) Entries() []struct{ Key, Source string } {
	keys := make([]string, 0, len(p.sources))
	for k := range p.sources {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	out := make([]struct{ Key, Source string }, len(keys))
	for i, k := range keys {
		out[i] = struct{ Key, Source string }{Key: k, Source: p.sources[k]}
	}
	return out
}

// DefaultConfig returns the baseline configuration before env/file/flags.
func DefaultConfig() *Config {
	return &Config{
		General: GeneralConfig{
			Refresh:          Duration{2 * time.Second},
			Sort:             "state",
			ShowEnded:        false,
			Lookback:         Duration{12 * time.Hour},
			AssumeEndedAfter: Duration{1 * time.Hour},
		},
		Thresholds: ThresholdsConfig{
			ActiveIdle: Duration{60 * time.Second},
			StuckIdle:  Duration{240 * time.Second},
			CtxWarn:    70,
			CtxCrit:    90,
			QuotaWarn:  70,
			QuotaCrit:  90,
		},
		Providers: ProvidersConfig{
			Claude: ClaudeProviderConfig{
				Enabled:         EnableAuto,
				Paths:           []string{"~/.claude"},
				RollUpSubagents: true,
				StatuslineFile:  "auto",
			},
			Codex: PathProviderConfig{
				Enabled: EnableAuto,
				Paths:   []string{"~/.codex"},
			},
			Hermes: HermesProviderConfig{
				Enabled:          EnableAuto,
				Paths:            []string{"~/.hermes"},
				DefaultCtxWindow: 128_000,
			},
			OpenCode: PathProviderConfig{
				Enabled: EnableAuto,
				Paths:   []string{defaultOpenCodeBase()},
			},
			Gemini: PathProviderConfig{
				Enabled: EnableAuto,
				Paths:   []string{"~/.gemini"},
			},
			Antigravity: PathProviderConfig{
				Enabled: EnableAuto,
				Paths:   []string{"~/.gemini/antigravity"},
			},
		},
		Spend: SpendConfig{
			OpenRouter: OpenRouterSpendConfig{
				Enabled:   EnableAuto,
				APIKeyEnv: "OPENROUTER_API_KEY",
				Interval:  Duration{60 * time.Second},
			},
		},
		Pricing: PricingConfig{
			Source:          "models.dev",
			FallbackSources: []string{"litellm", "openrouter"},
			AutoSync:        false,
			CacheTTL:        Duration{168 * time.Hour},
			Models:          map[string]pricing.OverrideRates{},
		},
		TUI: TUIConfig{
			Theme:        "auto",
			ShowHeadroom: true,
			ShowCacheHit: true,
		},
		Alerts: AlertsConfig{
			Bell:     false,
			Desktop:  false,
			Cooldown: Duration{5 * time.Minute},
			On:       []string{"stuck"},
		},
	}
}

// Load resolves configuration across all 5 precedence layers.
func Load(opts LoadOptions) (*Config, *Provenance, error) {
	cfg := DefaultConfig()
	prov := newProvenance()

	// Seed default provenance.
	for _, k := range []string{
		"general.refresh", "general.sort", "general.show_ended", "general.lookback",
		"general.assume_ended_after", "thresholds.active_idle", "thresholds.stuck_idle",
		"providers.claude.paths", "providers.codex.paths", "providers.hermes.paths",
		"providers.opencode.paths", "providers.gemini.paths", "providers.antigravity.paths", "tui.theme", "spend.openrouter",
	} {
		prov.set(k, "default")
	}

	// Layer 2: Upstream runtime env vars.
	if v := strings.TrimSpace(os.Getenv("CLAUDE_CONFIG_DIR")); v != "" {
		cfg.Providers.Claude.Paths = []string{v}
		prov.set("providers.claude.paths", "env:CLAUDE_CONFIG_DIR")
	}
	if v := strings.TrimSpace(os.Getenv("CODEX_HOME")); v != "" {
		cfg.Providers.Codex.Paths = []string{v}
		prov.set("providers.codex.paths", "env:CODEX_HOME")
	}
	if v := strings.TrimSpace(os.Getenv("HERMES_HOME")); v != "" {
		cfg.Providers.Hermes.Paths = []string{v}
		prov.set("providers.hermes.paths", "env:HERMES_HOME")
	}
	if v := strings.TrimSpace(os.Getenv("GEMINI_DATA_DIR")); v != "" {
		cfg.Providers.Gemini.Paths = []string{v}
		prov.set("providers.gemini.paths", "env:GEMINI_DATA_DIR")
	}
	if v := strings.TrimSpace(os.Getenv("ANTIGRAVITY_HOME")); v != "" {
		cfg.Providers.Antigravity.Paths = []string{v}
		prov.set("providers.antigravity.paths", "env:ANTIGRAVITY_HOME")
	}
	if v := strings.TrimSpace(os.Getenv("XDG_DATA_HOME")); v != "" {
		cfg.Providers.OpenCode.Paths = []string{filepath.Join(v, "opencode")}
		prov.set("providers.opencode.paths", "env:XDG_DATA_HOME")
	}
	if _, noColor := os.LookupEnv("NO_COLOR"); noColor {
		cfg.TUI.Theme = "none"
		prov.set("tui.theme", "env:NO_COLOR")
	}

	// Layer 3: Config file (--config > $SLOPPY_TOPPY_CONFIG > XDG default).
	cfgPath := opts.ConfigPath
	explicitFile := cfgPath != ""
	if cfgPath == "" {
		if envPath := strings.TrimSpace(os.Getenv("SLOPPY_TOPPY_CONFIG")); envPath != "" {
			cfgPath = envPath
			explicitFile = true
		} else {
			cfgPath = DefaultConfigPath()
		}
	}
	if cfgPath != "" {
		data, err := os.ReadFile(cfgPath)
		if err != nil {
			if !os.IsNotExist(err) || explicitFile {
				return nil, nil, fmt.Errorf("reading config %s: %w", cfgPath, err)
			}
		} else {
			meta, err := toml.Decode(string(data), cfg)
			if err != nil {
				return nil, nil, fmt.Errorf("parsing config %s: %w", cfgPath, err)
			}
			cfg.ConfigFile = cfgPath
			src := "file:" + cfgPath
			for _, key := range meta.Keys() {
				prov.set(key.String(), src)
			}
		}
	}

	// Layer 4: SLOPPY_TOPPY_* env vars.
	if err := applyEnvOverrides(cfg, prov); err != nil {
		return nil, nil, err
	}

	// Layer 5: Explicit CLI flags.
	applyFlagOverrides(cfg, prov, opts.Flags)

	return cfg, prov, nil
}

func applyEnvOverrides(cfg *Config, prov *Provenance) error {
	if v := strings.TrimSpace(os.Getenv("SLOPPY_TOPPY_REFRESH")); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return fmt.Errorf("invalid SLOPPY_TOPPY_REFRESH %q: %w", v, err)
		}
		cfg.General.Refresh = Duration{d}
		prov.set("general.refresh", "env:SLOPPY_TOPPY_REFRESH")
	}
	if v := strings.TrimSpace(os.Getenv("SLOPPY_TOPPY_SORT")); v != "" {
		cfg.General.Sort = v
		prov.set("general.sort", "env:SLOPPY_TOPPY_SORT")
	}
	if v := strings.TrimSpace(os.Getenv("SLOPPY_TOPPY_LOOKBACK")); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return fmt.Errorf("invalid SLOPPY_TOPPY_LOOKBACK %q: %w", v, err)
		}
		cfg.General.Lookback = Duration{d}
		prov.set("general.lookback", "env:SLOPPY_TOPPY_LOOKBACK")
	}
	if v := strings.TrimSpace(os.Getenv("SLOPPY_TOPPY_ASSUME_ENDED_AFTER")); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return fmt.Errorf("invalid SLOPPY_TOPPY_ASSUME_ENDED_AFTER %q: %w", v, err)
		}
		cfg.General.AssumeEndedAfter = Duration{d}
		prov.set("general.assume_ended_after", "env:SLOPPY_TOPPY_ASSUME_ENDED_AFTER")
	}
	if v := strings.TrimSpace(os.Getenv("SLOPPY_TOPPY_ACTIVE_IDLE")); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return fmt.Errorf("invalid SLOPPY_TOPPY_ACTIVE_IDLE %q: %w", v, err)
		}
		cfg.Thresholds.ActiveIdle = Duration{d}
		prov.set("thresholds.active_idle", "env:SLOPPY_TOPPY_ACTIVE_IDLE")
	}
	if v := strings.TrimSpace(os.Getenv("SLOPPY_TOPPY_STUCK_IDLE")); v != "" {
		d, err := time.ParseDuration(v)
		if err != nil {
			return fmt.Errorf("invalid SLOPPY_TOPPY_STUCK_IDLE %q: %w", v, err)
		}
		cfg.Thresholds.StuckIdle = Duration{d}
		prov.set("thresholds.stuck_idle", "env:SLOPPY_TOPPY_STUCK_IDLE")
	}
	if v := strings.TrimSpace(os.Getenv("SLOPPY_TOPPY_SHOW_ENDED")); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("invalid SLOPPY_TOPPY_SHOW_ENDED %q: %w", v, err)
		}
		cfg.General.ShowEnded = b
		prov.set("general.show_ended", "env:SLOPPY_TOPPY_SHOW_ENDED")
	}
	if v := strings.TrimSpace(os.Getenv("SLOPPY_TOPPY_NO_SPEND")); v != "" {
		b, err := strconv.ParseBool(v)
		if err != nil {
			return fmt.Errorf("invalid SLOPPY_TOPPY_NO_SPEND %q: %w", v, err)
		}
		cfg.NoSpend = b
		prov.set("spend.openrouter", "env:SLOPPY_TOPPY_NO_SPEND")
	}
	if v := strings.TrimSpace(os.Getenv("SLOPPY_TOPPY_PROVIDERS")); v != "" {
		cfg.ProviderList = splitCSV(v)
		prov.set("providers", "env:SLOPPY_TOPPY_PROVIDERS")
	}
	if v := strings.TrimSpace(os.Getenv("SLOPPY_TOPPY_THEME")); v != "" {
		cfg.TUI.Theme = v
		prov.set("tui.theme", "env:SLOPPY_TOPPY_THEME")
	}
	return nil
}

func applyFlagOverrides(cfg *Config, prov *Provenance, f FlagOverrides) {
	if f.Refresh != nil {
		cfg.General.Refresh = Duration{*f.Refresh}
		prov.set("general.refresh", "flag")
	}
	if f.Sort != nil {
		cfg.General.Sort = *f.Sort
		prov.set("general.sort", "flag")
	}
	if f.ShowEnded != nil {
		cfg.General.ShowEnded = *f.ShowEnded
		prov.set("general.show_ended", "flag")
	}
	if f.ActiveIdle != nil {
		cfg.Thresholds.ActiveIdle = Duration{*f.ActiveIdle}
		prov.set("thresholds.active_idle", "flag")
	}
	if f.StuckIdle != nil {
		cfg.Thresholds.StuckIdle = Duration{*f.StuckIdle}
		prov.set("thresholds.stuck_idle", "flag")
	}
	if f.Lookback != nil {
		cfg.General.Lookback = Duration{*f.Lookback}
		prov.set("general.lookback", "flag")
	}
	if f.AssumeEnded != nil {
		cfg.General.AssumeEndedAfter = Duration{*f.AssumeEnded}
		prov.set("general.assume_ended_after", "flag")
	}
	if f.ClaudeBase != nil {
		cfg.Providers.Claude.Paths = []string{*f.ClaudeBase}
		prov.set("providers.claude.paths", "flag")
	}
	if f.CodexBase != nil {
		cfg.Providers.Codex.Paths = []string{*f.CodexBase}
		prov.set("providers.codex.paths", "flag")
	}
	if f.HermesBase != nil {
		cfg.Providers.Hermes.Paths = []string{*f.HermesBase}
		prov.set("providers.hermes.paths", "flag")
	}
	if f.OpenCodeDB != nil {
		cfg.Providers.OpenCode.Paths = []string{*f.OpenCodeDB}
		prov.set("providers.opencode.paths", "flag")
	}
	if f.GeminiBase != nil {
		cfg.Providers.Gemini.Paths = []string{*f.GeminiBase}
		prov.set("providers.gemini.paths", "flag")
	}
	if f.AntigravityBase != nil {
		cfg.Providers.Antigravity.Paths = []string{*f.AntigravityBase}
		prov.set("providers.antigravity.paths", "flag")
	}
	if f.Providers != nil {
		cfg.ProviderList = splitCSV(*f.Providers)
		prov.set("providers", "flag")
	}
	if f.PricingFile != nil {
		cfg.PricingFile = *f.PricingFile
		prov.set("pricing.file", "flag")
	}
	if f.NoSpend != nil {
		cfg.NoSpend = *f.NoSpend
		prov.set("spend.openrouter", "flag")
	}
	if f.Theme != nil {
		cfg.TUI.Theme = *f.Theme
		prov.set("tui.theme", "flag")
	}
}

func splitCSV(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if t := strings.TrimSpace(strings.ToLower(p)); t != "" {
			out = append(out, t)
		}
	}
	return out
}

// ---------------------------------------------------------------------------
// XDG directory helpers
// ---------------------------------------------------------------------------

func configDir() string {
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "sloppy-toppy")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "sloppy-toppy")
}

func cacheDir() string {
	if xdg := os.Getenv("XDG_CACHE_HOME"); xdg != "" {
		return filepath.Join(xdg, "sloppy-toppy")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".cache", "sloppy-toppy")
}

func stateDir() string {
	if xdg := os.Getenv("XDG_STATE_HOME"); xdg != "" {
		return filepath.Join(xdg, "sloppy-toppy")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".local", "state", "sloppy-toppy")
}

func defaultOpenCodeBase() string {
	if xdg := os.Getenv("XDG_DATA_HOME"); xdg != "" {
		return filepath.Join(xdg, "opencode")
	}
	return "~/.local/share/opencode"
}

// DefaultConfigPath returns $XDG_CONFIG_HOME/sloppy-toppy/config.toml.
func DefaultConfigPath() string {
	d := configDir()
	if d == "" {
		return ""
	}
	return filepath.Join(d, "config.toml")
}

// DefaultLegacyPricingPath returns $XDG_CONFIG_HOME/sloppy-toppy/pricing.json.
func DefaultLegacyPricingPath() string {
	d := configDir()
	if d == "" {
		return ""
	}
	return filepath.Join(d, "pricing.json")
}

// DefaultCachePath returns $XDG_CACHE_HOME/sloppy-toppy/pricing-cache.json.
func DefaultCachePath() string {
	d := cacheDir()
	if d == "" {
		return ""
	}
	return filepath.Join(d, "pricing-cache.json")
}

// DefaultClaudeStatuslinePath returns $XDG_STATE_HOME/sloppy-toppy/claude-statusline.json.
func DefaultClaudeStatuslinePath() string {
	d := stateDir()
	if d == "" {
		return ""
	}
	return filepath.Join(d, "claude-statusline.json")
}

// ---------------------------------------------------------------------------
// Starter config rendering (`sloppy-toppy init`)
// ---------------------------------------------------------------------------

// DetectedRuntime describes a runtime discovered on the current machine for `init`.
type DetectedRuntime struct {
	Name  string
	Path  string
	Found bool
}

// RenderStarterTOML produces a clean, commented config.toml that leaves
// defaults commented out so future default improvements aren't frozen in place.
func RenderStarterTOML(detected []DetectedRuntime) string {
	var b strings.Builder
	b.WriteString("# sloppy-toppy configuration\n")
	b.WriteString("# Every key is optional. Uncomment only what you want to override.\n")
	b.WriteString("# Precedence: defaults < upstream env < this file < SLOPPY_TOPPY_* env < CLI flags\n\n")

	if len(detected) > 0 {
		b.WriteString("# Detected runtimes on this machine:\n")
		for _, r := range detected {
			state := "not found"
			if r.Found {
				state = "found"
			}
			fmt.Fprintf(&b, "#   %-10s %-10s (%s)\n", r.Name, state, r.Path)
		}
		b.WriteString("\n")
	}

	b.WriteString(`[general]
# refresh = "2s"
# sort = "state"                 # state | cost | total_cost | tokens | ctx | uptime
# show_ended = false
# lookback = "12h"
# assume_ended_after = "1h"

[thresholds]
# active_idle = "60s"
# stuck_idle = "240s"
# ctx_warn = 70
# ctx_crit = 90
# quota_warn = 70
# quota_crit = 90

[providers.claude]
# enabled = "auto"               # "auto" | true | false
# paths = ["~/.claude"]          # or set CLAUDE_CONFIG_DIR
# roll_up_subagents = true
# statusline_file = "auto"       # populated by ` + "`sloppy-toppy statusline`" + `

[providers.codex]
# enabled = "auto"
# paths = ["~/.codex"]           # or set CODEX_HOME

[providers.hermes]
# enabled = "auto"
# paths = ["~/.hermes"]          # or set HERMES_HOME

[providers.opencode]
# enabled = "auto"
# paths = ["~/.local/share/opencode"]

[providers.gemini]
# enabled = "auto"
# paths = ["~/.gemini"]          # or set GEMINI_DATA_DIR

[providers.antigravity]
# enabled = "auto"
# paths = ["~/.gemini/antigravity"]  # or set ANTIGRAVITY_HOME

[spend.openrouter]
# enabled = "auto"
# api_key_env = "OPENROUTER_API_KEY"
# interval = "60s"

[pricing]
# Run ` + "`sloppy-toppy pricing update`" + ` to refresh local pricing cache.
# source = "models.dev"          # models.dev | litellm | openrouter
# fallback_sources = ["litellm", "openrouter"]
# cache_ttl = "168h"

# Example custom/local model override (explicit 0.0 is preserved):
# [pricing.models."ollama/qwen3-coder"]
# input_per_mtok = 0.0
# output_per_mtok = 0.0
# cache_read_mult = 0.0
# cache_write_mult = 0.0
# context_window = 131072

[tui]
# theme = "auto"                 # auto | dark | light | none
# show_headroom = true
# show_cache_hit = true

[alerts]
# bell = false
# desktop = false
# cooldown = "5m"
# on = ["stuck", "ctx>=90", "quota>=90"]
# exec = "/path/to/hook.sh"
`)
	return b.String()
}

// FormatEffective returns a human-readable table of merged config values and their provenance.
func FormatEffective(cfg *Config, prov *Provenance) string {
	var b strings.Builder
	cfgLabel := DefaultConfigPath() + " (not found; using defaults)"
	if cfg.ConfigFile != "" {
		cfgLabel = cfg.ConfigFile
	}
	fmt.Fprintf(&b, "config file: %s\n\n", cfgLabel)

	rows := [][3]string{
		{"general.refresh", cfg.General.Refresh.Duration.String(), prov.Source("general.refresh")},
		{"general.sort", cfg.General.Sort, prov.Source("general.sort")},
		{"general.show_ended", strconv.FormatBool(cfg.General.ShowEnded), prov.Source("general.show_ended")},
		{"general.lookback", cfg.General.Lookback.Duration.String(), prov.Source("general.lookback")},
		{"general.assume_ended_after", cfg.General.AssumeEndedAfter.Duration.String(), prov.Source("general.assume_ended_after")},
		{"thresholds.active_idle", cfg.Thresholds.ActiveIdle.Duration.String(), prov.Source("thresholds.active_idle")},
		{"thresholds.stuck_idle", cfg.Thresholds.StuckIdle.Duration.String(), prov.Source("thresholds.stuck_idle")},
		{"thresholds.ctx_warn/crit", fmt.Sprintf("%d%% / %d%%", cfg.Thresholds.CtxWarn, cfg.Thresholds.CtxCrit), prov.Source("thresholds.ctx_warn")},
		{"thresholds.quota_warn/crit", fmt.Sprintf("%d%% / %d%%", cfg.Thresholds.QuotaWarn, cfg.Thresholds.QuotaCrit), prov.Source("thresholds.quota_warn")},
		{"providers.claude.paths", strings.Join(cfg.Providers.Claude.Paths, ", "), prov.Source("providers.claude.paths")},
		{"providers.codex.paths", strings.Join(cfg.Providers.Codex.Paths, ", "), prov.Source("providers.codex.paths")},
		{"providers.hermes.paths", strings.Join(cfg.Providers.Hermes.Paths, ", "), prov.Source("providers.hermes.paths")},
		{"providers.opencode.paths", strings.Join(cfg.Providers.OpenCode.Paths, ", "), prov.Source("providers.opencode.paths")},
		{"providers.gemini.paths", strings.Join(cfg.Providers.Gemini.Paths, ", "), prov.Source("providers.gemini.paths")},
		{"providers.antigravity.paths", strings.Join(cfg.Providers.Antigravity.Paths, ", "), prov.Source("providers.antigravity.paths")},
		{"pricing.source", cfg.Pricing.Source, prov.Source("pricing.source")},
		{"tui.theme", cfg.TUI.Theme, prov.Source("tui.theme")},
		{"spend.openrouter.no_spend", strconv.FormatBool(cfg.NoSpend), prov.Source("spend.openrouter")},
	}
	for _, r := range rows {
		fmt.Fprintf(&b, "%-28s %-36s (%s)\n", r[0], r[1], r[2])
	}
	return b.String()
}
