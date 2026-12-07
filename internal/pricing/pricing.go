// Package pricing derives session cost and context windows from token
// counters for providers that record usage but not dollars.
//
// Lookup layers in strict precedence:
//  1. User overrides (config.toml [pricing.models] + legacy pricing.json)
//  2. Local disk cache (~/.cache/sloppy-toppy/pricing-cache.json from `pricing update`)
//  3. Embedded multi-vendor snapshot (Anthropic, OpenAI, Gemini, DeepSeek, xAI, Qwen)
//
// Models absent from all layers return ok=false so the UI shows "?" instead of "$0.00".
package pricing

import (
	_ "embed"
	"encoding/json"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

//go:embed embedded_catalog.json
var embeddedCatalogJSON []byte

// Source identifies which catalog layer supplied a model's rates.
const (
	SourceOverride = "override"
	SourceCache    = "cache"
	SourceEmbedded = "embedded"
)

// Rates are per-million-token prices in USD, cache multipliers, and optional context window.
type Rates struct {
	InputPerMTok  float64 `json:"input_per_mtok"`
	OutputPerMTok float64 `json:"output_per_mtok"`

	CacheReadMult    float64 `json:"cache_read_mult"`
	CacheWriteMult   float64 `json:"cache_write_mult"`
	CacheWrite1hMult float64 `json:"cache_write_1h_mult,omitempty"`

	ReasoningPerMTok float64 `json:"reasoning_per_mtok,omitempty"`
	ContextWindow    int64   `json:"context_window,omitempty"`
}

// OverrideRates uses pointer floats so an explicit 0 (free/local model or
// no-surcharge OpenAI cache write) is preserved instead of overwritten by defaults.
type OverrideRates struct {
	InputPerMTok     *float64 `json:"input_per_mtok,omitempty" toml:"input_per_mtok"`
	OutputPerMTok    *float64 `json:"output_per_mtok,omitempty" toml:"output_per_mtok"`
	CacheReadMult    *float64 `json:"cache_read_mult,omitempty" toml:"cache_read_mult"`
	CacheWriteMult   *float64 `json:"cache_write_mult,omitempty" toml:"cache_write_mult"`
	CacheWrite5mMult *float64 `json:"cache_write_5m_mult,omitempty" toml:"cache_write_5m_mult"`
	CacheWrite1hMult *float64 `json:"cache_write_1h_mult,omitempty" toml:"cache_write_1h_mult"`
	ReasoningPerMTok *float64 `json:"reasoning_per_mtok,omitempty" toml:"reasoning_per_mtok"`
	ContextWindow    int64    `json:"context_window,omitempty" toml:"context_window"`
}

const (
	cacheReadMult    = 0.10
	cacheWriteMult   = 1.25
	cacheWrite1hMult = 2.00
)

func std(in, out float64) Rates {
	return Rates{
		InputPerMTok:     in,
		OutputPerMTok:    out,
		CacheReadMult:    cacheReadMult,
		CacheWriteMult:   cacheWriteMult,
		CacheWrite1hMult: cacheWrite1hMult,
	}
}

type introOffer struct {
	rates Rates
	until time.Time
}

func date(y int, m time.Month, d int) time.Time {
	return time.Date(y, m, d, 23, 59, 59, 0, time.UTC)
}

var intro = map[string]introOffer{
	"claude-sonnet-5": {rates: std(2, 10), until: date(2026, time.August, 31)},
}

var fastMode = map[string]Rates{
	"claude-opus-5":   std(10, 50),
	"claude-opus-4-8": std(10, 50),
}

// Entry represents one model row for `sloppy-toppy pricing list`.
type Entry struct {
	Model  string
	Rates  Rates
	Source string
}

// CatalogStats summarizes the loaded pricing layers for `sloppy-toppy doctor`.
type CatalogStats struct {
	EmbeddedCount  int
	CacheCount     int
	CacheSource    string
	CacheUpdatedAt time.Time
	OverrideCount  int
}

// Catalog holds layered model pricing and context-window metadata safely across goroutines.
type Catalog struct {
	mu             sync.RWMutex
	embedded       map[string]Rates
	cache          map[string]Rates
	cacheSource    string
	cacheUpdatedAt time.Time
	overrides      map[string]Rates
}

// NewCatalog builds a Catalog seeded with the embedded multi-vendor snapshot.
func NewCatalog() *Catalog {
	emb := map[string]Rates{}
	if err := json.Unmarshal(embeddedCatalogJSON, &emb); err != nil {
		panic("sloppy-toppy: invalid embedded_catalog.json: " + err.Error())
	}
	normalized := make(map[string]Rates, len(emb))
	for k, r := range emb {
		if r.CacheWrite1hMult == 0 && r.CacheWriteMult == cacheWriteMult {
			r.CacheWrite1hMult = cacheWrite1hMult
		}
		normalized[Normalize(k)] = r
	}
	return &Catalog{
		embedded:  normalized,
		cache:     map[string]Rates{},
		overrides: map[string]Rates{},
	}
}

var defaultCatalog = NewCatalog()

// Default returns the process-wide default Catalog.
func Default() *Catalog { return defaultCatalog }

// ResetOverrides clears user overrides on the default catalog (primarily for tests).
func ResetOverrides() {
	defaultCatalog.mu.Lock()
	defer defaultCatalog.mu.Unlock()
	defaultCatalog.overrides = map[string]Rates{}
}

// Stats returns counts and cache freshness for diagnostics.
func (c *Catalog) Stats() CatalogStats {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return CatalogStats{
		EmbeddedCount:  len(c.embedded),
		CacheCount:     len(c.cache),
		CacheSource:    c.cacheSource,
		CacheUpdatedAt: c.cacheUpdatedAt,
		OverrideCount:  len(c.overrides),
	}
}

// ApplyOverrides merges user-defined OverrideRates into the catalog.
// Vendor-qualified overrides (e.g. "ollama/qwen3-coder") are stored under
// their qualified key so a local zero-cost override never clobbers a hosted
// model of the same bare name ("qwen3-coder").
func (c *Catalog) ApplyOverrides(in map[string]OverrideRates) {
	if len(in) == 0 {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	for name, ov := range in {
		key := normalizeKey(name)
		bare := Normalize(name)
		// Seed from existing override/cache/embedded only when the keys share
		// the same namespace (never seed an ollama/ model from hosted rates).
		base := Rates{}
		if key == bare {
			if r, ok := c.embedded[bare]; ok {
				base = r
			}
			if r, ok := c.cache[bare]; ok {
				base = r
			}
		}
		if r, ok := c.overrides[key]; ok {
			base = r
		}
		r := resolveOverride(base, ov)
		c.overrides[key] = r
	}
}

func resolveOverride(base Rates, ov OverrideRates) Rates {
	r := base
	if ov.InputPerMTok != nil {
		r.InputPerMTok = *ov.InputPerMTok
	}
	if ov.OutputPerMTok != nil {
		r.OutputPerMTok = *ov.OutputPerMTok
	}
	if ov.CacheReadMult != nil {
		r.CacheReadMult = *ov.CacheReadMult
	} else if r.CacheReadMult == 0 && base == (Rates{}) {
		r.CacheReadMult = cacheReadMult
	}
	switch {
	case ov.CacheWrite5mMult != nil:
		r.CacheWriteMult = *ov.CacheWrite5mMult
	case ov.CacheWriteMult != nil:
		r.CacheWriteMult = *ov.CacheWriteMult
	case r.CacheWriteMult == 0 && base == (Rates{}):
		r.CacheWriteMult = cacheWriteMult
	}
	if ov.CacheWrite1hMult != nil {
		r.CacheWrite1hMult = *ov.CacheWrite1hMult
	} else if r.CacheWrite1hMult == 0 && r.CacheWriteMult == cacheWriteMult {
		r.CacheWrite1hMult = cacheWrite1hMult
	}
	if ov.ReasoningPerMTok != nil {
		r.ReasoningPerMTok = *ov.ReasoningPerMTok
	}
	if ov.ContextWindow > 0 {
		r.ContextWindow = ov.ContextWindow
	}
	return r
}

// LoadOverridesFile reads a legacy pricing.json file into the catalog.
// A missing file is not an error.
func (c *Catalog) LoadOverridesFile(path string) error {
	if path == "" {
		path = defaultLegacyPricingPath()
		if path == "" {
			return nil
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var parsed map[string]OverrideRates
	if err := json.Unmarshal(data, &parsed); err != nil {
		return err
	}
	c.ApplyOverrides(parsed)
	return nil
}

// LoadCache reads a synced pricing cache file (from `pricing update`).
// A missing file is not an error.
func (c *Catalog) LoadCache(path string) error {
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		if os.IsNotExist(err) {
			return nil
		}
		return err
	}
	var cf CacheFile
	if err := json.Unmarshal(data, &cf); err != nil {
		return err
	}
	loaded := make(map[string]Rates, len(cf.Models))
	for name, r := range cf.Models {
		if r.CacheWrite1hMult == 0 && r.CacheWriteMult == cacheWriteMult {
			r.CacheWrite1hMult = cacheWrite1hMult
		}
		loaded[normalizeKey(name)] = r
	}
	c.mu.Lock()
	c.cache = loaded
	c.cacheSource = cf.Source
	c.cacheUpdatedAt = cf.UpdatedAt
	c.mu.Unlock()
	return nil
}

func defaultLegacyPricingPath() string {
	if xdg := os.Getenv("XDG_CONFIG_HOME"); xdg != "" {
		return filepath.Join(xdg, "sloppy-toppy", "pricing.json")
	}
	home, err := os.UserHomeDir()
	if err != nil {
		return ""
	}
	return filepath.Join(home, ".config", "sloppy-toppy", "pricing.json")
}

// LoadOverrides loads legacy pricing.json into the default catalog.
func LoadOverrides(path string) error {
	return defaultCatalog.LoadOverridesFile(path)
}

// LoadCache loads a synced pricing cache into the default catalog.
func LoadCache(path string) error {
	return defaultCatalog.LoadCache(path)
}

// ContextWindow returns a model's context window from the default catalog.
func ContextWindow(model string) (int64, bool) {
	return defaultCatalog.ContextWindow(model)
}

// Lookup returns rates for model from the default catalog.
func Lookup(model string, now time.Time) (Rates, bool) {
	return defaultCatalog.Lookup(model, now)
}

// Estimate prices usage for model using the default catalog.
func Estimate(model string, u Usage, now time.Time) (float64, bool) {
	return defaultCatalog.Estimate(model, u, now)
}

var (
	dateSuffix     = regexp.MustCompile(`-(\d{8}|\d{4}-\d{2}-\d{2})$`)
	vertexDate     = regexp.MustCompile(`@\d{8}$`)
	bedrockVersion = regexp.MustCompile(`-v\d+(?::\d+)?$`)
	colonVersion   = regexp.MustCompile(`:\d+$`)
	windowHintRe   = regexp.MustCompile(`\[(\d+)([km])\]`)
	geoPrefixRe    = regexp.MustCompile(`^(us|eu|apac|global)\.(anthropic|openai|google|meta|deepseek)\.`)
)

// extractWindowHint reads context hints such as "[1m]" or "[200k]" before
// Normalize strips bracketed suffixes.
func extractWindowHint(model string) (int64, bool) {
	m := windowHintRe.FindStringSubmatch(strings.ToLower(model))
	if len(m) != 3 {
		return 0, false
	}
	n, err := strconv.ParseInt(m[1], 10, 64)
	if err != nil || n <= 0 {
		return 0, false
	}
	switch m[2] {
	case "m":
		return n * 1_000_000, true
	case "k":
		return n * 1_000, true
	default:
		return 0, false
	}
}

// Normalize maps a provider-decorated model ID onto a canonical bare lookup key.
// Bedrock `-vN(:N)` version suffixes are only stripped when a Bedrock vendor
// prefix (e.g. `anthropic.` or `us.anthropic.`) was present, so real model
// version names like `deepseek-v3` are never collapsed into `deepseek`.
func Normalize(model string) string {
	m := strings.ToLower(strings.TrimSpace(model))
	if i := strings.LastIndex(m, "/"); i >= 0 {
		m = m[i+1:]
	}
	bedrock := geoPrefixRe.MatchString(m)
	m = geoPrefixRe.ReplaceAllString(m, "")
	for _, pfx := range []string{"anthropic.", "openai.", "google.", "deepseek.", "xai."} {
		if strings.HasPrefix(m, pfx) {
			bedrock = true
			m = strings.TrimPrefix(m, pfx)
		}
	}
	if i := strings.Index(m, "["); i >= 0 {
		m = m[:i]
	}
	m = colonVersion.ReplaceAllString(m, "")
	if bedrock {
		m = bedrockVersion.ReplaceAllString(m, "")
	}
	m = vertexDate.ReplaceAllString(m, "")
	m = dateSuffix.ReplaceAllString(m, "")
	return m
}

// normalizeKey preserves explicit non-standard vendor prefixes (such as
// "ollama/qwen3-coder" or "vllm/llama") so local/custom model overrides do not
// collide with hosted models sharing the same bare name. Standard hosted vendor
// prefixes ("anthropic/", "openai/", "google/", "deepseek/", "xai/") normalize
// to their canonical bare model key.
func normalizeKey(model string) string {
	raw := strings.ToLower(strings.TrimSpace(model))
	if i := strings.Index(raw, "/"); i > 0 {
		vendor := raw[:i]
		switch vendor {
		case "anthropic", "openai", "google", "deepseek", "xai", "x-ai", "moonshotai", "qwen":
			return Normalize(raw)
		default:
			return vendor + "/" + Normalize(raw[i+1:])
		}
	}
	return Normalize(raw)
}

// ContextWindow returns a model's context window from overrides, bracketed
// model suffix hints (e.g. [1m]), cache, or embedded table.
func (c *Catalog) ContextWindow(model string) (int64, bool) {
	if strings.TrimSpace(model) == "" {
		return 0, false
	}
	qk := normalizeKey(model)
	m := Normalize(model)
	c.mu.RLock()
	defer c.mu.RUnlock()

	if r, ok := c.overrides[qk]; ok && r.ContextWindow > 0 {
		return r.ContextWindow, true
	}
	if qk != m {
		// Explicit custom vendor (e.g. ollama/...): do not silently inherit hosted context window
		// unless specified via bracket hint.
		if hint, ok := extractWindowHint(model); ok {
			return hint, true
		}
		if r, ok := c.cache[qk]; ok && r.ContextWindow > 0 {
			return r.ContextWindow, true
		}
		return 0, false
	}
	if hint, ok := extractWindowHint(model); ok {
		return hint, true
	}
	if r, ok := c.cache[m]; ok && r.ContextWindow > 0 {
		return r.ContextWindow, true
	}
	if r, ok := c.embedded[m]; ok && r.ContextWindow > 0 {
		return r.ContextWindow, true
	}
	if fast := strings.TrimSuffix(m, "-fast"); fast != m {
		if r, ok := c.embedded[fast]; ok && r.ContextWindow > 0 {
			return r.ContextWindow, true
		}
	}
	return 0, false
}

// Lookup returns rates for model and whether any were found.
func (c *Catalog) Lookup(model string, now time.Time) (Rates, bool) {
	r, _, ok := c.LookupWithSource(model, now)
	return r, ok
}

// LookupWithSource returns rates, provenance ("override"|"cache"|"embedded"), and found.
func (c *Catalog) LookupWithSource(model string, now time.Time) (Rates, string, bool) {
	if strings.TrimSpace(model) == "" {
		return Rates{}, "", false
	}
	qk := normalizeKey(model)
	m := Normalize(model)
	c.mu.RLock()
	defer c.mu.RUnlock()

	// 1. User overrides win outright (exact qualified key first).
	if r, ok := c.overrides[qk]; ok {
		return r, SourceOverride, true
	}
	// If the caller explicitly named a custom/local vendor (e.g. "ollama/qwen3-coder"),
	// check qualified cache only — never silently fall back to hosted rates.
	if qk != m {
		if r, ok := c.cache[qk]; ok {
			return r, SourceCache, true
		}
		return Rates{}, "", false
	}

	// Fast mode premium tier.
	if fast := strings.TrimSuffix(m, "-fast"); fast != m {
		if r, ok := fastMode[fast]; ok {
			return r, SourceEmbedded, true
		}
		m = fast
	}

	// 2. Synced local cache.
	if r, ok := c.cache[m]; ok {
		return r, SourceCache, true
	}

	// 3. Embedded promotional / standard table.
	if offer, ok := intro[m]; ok && now.Before(offer.until) {
		r := offer.rates
		if emb, ok := c.embedded[m]; ok {
			r.ContextWindow = emb.ContextWindow
		}
		return r, SourceEmbedded, true
	}
	if r, ok := c.embedded[m]; ok {
		return r, SourceEmbedded, true
	}
	return Rates{}, "", false
}

// List returns all merged models matching filter (case-insensitive substring), sorted by model name.
func (c *Catalog) List(filter string) []Entry {
	c.mu.RLock()
	defer c.mu.RUnlock()

	merged := make(map[string]Entry, len(c.embedded)+len(c.cache)+len(c.overrides))
	for k, r := range c.embedded {
		merged[k] = Entry{Model: k, Rates: r, Source: SourceEmbedded}
	}
	for k, r := range c.cache {
		merged[k] = Entry{Model: k, Rates: r, Source: SourceCache}
	}
	for k, r := range c.overrides {
		merged[k] = Entry{Model: k, Rates: r, Source: SourceOverride}
	}

	flt := strings.ToLower(strings.TrimSpace(filter))
	out := make([]Entry, 0, len(merged))
	for _, e := range merged {
		if flt == "" || strings.Contains(e.Model, flt) {
			out = append(out, e)
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Model < out[j].Model })
	return out
}

// Usage is the token breakdown a cost is computed from.
type Usage struct {
	Input        int64
	Output       int64
	CacheRead    int64
	CacheWrite   int64
	CacheWrite1h int64 // subset of CacheWrite billed at CacheWrite1hMult
	Reasoning    int64
}

// Cost prices a usage breakdown in USD.
func Cost(u Usage, r Rates) float64 {
	const perMTok = 1_000_000.0
	reasoningRate := r.ReasoningPerMTok
	if reasoningRate == 0 {
		reasoningRate = r.OutputPerMTok
	}

	cw1h := u.CacheWrite1h
	if cw1h < 0 {
		cw1h = 0
	}
	if cw1h > u.CacheWrite {
		cw1h = u.CacheWrite
	}
	cw5m := u.CacheWrite - cw1h

	mult1h := r.CacheWrite1hMult
	if mult1h == 0 {
		if r.CacheWriteMult == cacheWriteMult {
			mult1h = cacheWrite1hMult
		} else {
			mult1h = r.CacheWriteMult
		}
	}

	return (float64(u.Input)*r.InputPerMTok +
		float64(u.Output)*r.OutputPerMTok +
		float64(u.Reasoning)*reasoningRate +
		float64(u.CacheRead)*r.InputPerMTok*r.CacheReadMult +
		float64(cw5m)*r.InputPerMTok*r.CacheWriteMult +
		float64(cw1h)*r.InputPerMTok*mult1h) / perMTok
}

// Estimate prices a usage breakdown for a named model using this catalog.
func (c *Catalog) Estimate(model string, u Usage, now time.Time) (float64, bool) {
	r, ok := c.Lookup(model, now)
	if !ok {
		return 0, false
	}
	return Cost(u, r), true
}
