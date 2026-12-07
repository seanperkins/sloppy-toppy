package pricing

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

const (
	modelsDevURL  = "https://models.dev/api.json"
	litellmURL    = "https://raw.githubusercontent.com/BerriAI/litellm/main/model_prices_and_context_window.json"
	openrouterURL = "https://openrouter.ai/api/v1/models"
)

// CacheFile is the on-disk format written by `sloppy-toppy pricing update`.
type CacheFile struct {
	Source    string           `json:"source"`
	UpdatedAt time.Time        `json:"updated_at"`
	Models    map[string]Rates `json:"models"`
}

// SyncResult reports what `UpdateCache` fetched and wrote.
type SyncResult struct {
	Source     string
	ModelCount int
	CachePath  string
	UpdatedAt  time.Time
}

// UpdateCache downloads pricing metadata from source (trying fallbacks on
// failure) and atomically writes the normalized cache to cachePath.
func UpdateCache(ctx context.Context, client *http.Client, source string, fallbacks []string, cachePath string) (*SyncResult, error) {
	if client == nil {
		client = &http.Client{Timeout: 20 * time.Second}
	}
	order := buildSourceOrder(source, fallbacks)

	var lastErr error
	for _, src := range order {
		models, err := fetchSource(ctx, client, src)
		if err != nil {
			lastErr = fmt.Errorf("%s: %w", src, err)
			continue
		}
		if len(models) == 0 {
			lastErr = fmt.Errorf("%s: returned 0 priced models", src)
			continue
		}
		now := time.Now().UTC()
		cf := CacheFile{
			Source:    src,
			UpdatedAt: now,
			Models:    models,
		}
		if err := writeCacheAtomic(cachePath, cf); err != nil {
			return nil, err
		}
		return &SyncResult{
			Source:     src,
			ModelCount: len(models),
			CachePath:  cachePath,
			UpdatedAt:  now,
		}, nil
	}
	if lastErr == nil {
		return nil, fmt.Errorf("no pricing sources configured")
	}
	return nil, lastErr
}

func buildSourceOrder(primary string, fallbacks []string) []string {
	seen := map[string]bool{}
	var out []string
	add := func(s string) {
		s = strings.ToLower(strings.TrimSpace(s))
		if s != "" && !seen[s] {
			seen[s] = true
			out = append(out, s)
		}
	}
	if primary == "" {
		add("models.dev")
	} else {
		add(primary)
	}
	for _, fb := range fallbacks {
		add(fb)
	}
	return out
}

func fetchSource(ctx context.Context, client *http.Client, src string) (map[string]Rates, error) {
	var url string
	switch src {
	case "models.dev":
		url = modelsDevURL
	case "litellm":
		url = litellmURL
	case "openrouter":
		url = openrouterURL
	default:
		return nil, fmt.Errorf("unknown pricing source %q (want models.dev, litellm, or openrouter)", src)
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set("Accept", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("HTTP %s", resp.Status)
	}

	switch src {
	case "models.dev":
		return decodeModelsDev(resp)
	case "litellm":
		return decodeLiteLLM(resp)
	case "openrouter":
		return decodeOpenRouter(resp)
	default:
		return nil, fmt.Errorf("unsupported source %q", src)
	}
}

func decodeModelsDev(resp *http.Response) (map[string]Rates, error) {
	// models.dev/api.json is a map[providerID]struct{ Models map[modelID]modelInfo }.
	var providers map[string]struct {
		Models map[string]struct {
			Cost *struct {
				Input      float64 `json:"input"`
				Output     float64 `json:"output"`
				CacheRead  float64 `json:"cache_read"`
				CacheWrite float64 `json:"cache_write"`
				Reasoning  float64 `json:"reasoning"`
			} `json:"cost"`
			Limit *struct {
				Context int64 `json:"context"`
			} `json:"limit"`
		} `json:"models"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&providers); err != nil {
		return nil, err
	}

	out := map[string]Rates{}
	for _, prov := range providers {
		for id, m := range prov.Models {
			if m.Cost == nil || (m.Cost.Input <= 0 && m.Cost.Output <= 0) {
				continue
			}
			r := Rates{
				InputPerMTok:     m.Cost.Input,
				OutputPerMTok:    m.Cost.Output,
				ReasoningPerMTok: m.Cost.Reasoning,
				CacheReadMult:    cacheReadMult,
				CacheWriteMult:   1.0,
			}
			if m.Cost.Input > 0 {
				if m.Cost.CacheRead > 0 {
					r.CacheReadMult = m.Cost.CacheRead / m.Cost.Input
				}
				if m.Cost.CacheWrite > 0 {
					r.CacheWriteMult = m.Cost.CacheWrite / m.Cost.Input
				}
			}
			if m.Limit != nil && m.Limit.Context > 0 {
				r.ContextWindow = m.Limit.Context
			}
			key := Normalize(id)
			if key != "" {
				out[key] = r
			}
		}
	}
	return out, nil
}

func decodeLiteLLM(resp *http.Response) (map[string]Rates, error) {
	var raw map[string]struct {
		InputCostPerToken      float64 `json:"input_cost_per_token"`
		OutputCostPerToken     float64 `json:"output_cost_per_token"`
		CacheReadCostPerToken  float64 `json:"cache_read_input_token_cost"`
		CacheWriteCostPerToken float64 `json:"cache_creation_input_token_cost"`
		MaxInputTokens         int64   `json:"max_input_tokens"`
		MaxTokens              int64   `json:"max_tokens"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&raw); err != nil {
		return nil, err
	}
	out := map[string]Rates{}
	for id, m := range raw {
		if id == "sample_spec" || (m.InputCostPerToken <= 0 && m.OutputCostPerToken <= 0) {
			continue
		}
		inMTok := m.InputCostPerToken * 1_000_000
		outMTok := m.OutputCostPerToken * 1_000_000
		r := Rates{
			InputPerMTok:   inMTok,
			OutputPerMTok:  outMTok,
			CacheReadMult:  cacheReadMult,
			CacheWriteMult: 1.0,
		}
		if m.InputCostPerToken > 0 {
			if m.CacheReadCostPerToken > 0 {
				r.CacheReadMult = m.CacheReadCostPerToken / m.InputCostPerToken
			}
			if m.CacheWriteCostPerToken > 0 {
				r.CacheWriteMult = m.CacheWriteCostPerToken / m.InputCostPerToken
			}
		}
		if m.MaxInputTokens > 0 {
			r.ContextWindow = m.MaxInputTokens
		} else if m.MaxTokens > 0 {
			r.ContextWindow = m.MaxTokens
		}
		key := Normalize(id)
		if key != "" {
			out[key] = r
		}
	}
	return out, nil
}

func decodeOpenRouter(resp *http.Response) (map[string]Rates, error) {
	var body struct {
		Data []struct {
			ID            string `json:"id"`
			ContextLength int64  `json:"context_length"`
			Pricing       struct {
				Prompt          string `json:"prompt"`
				Completion      string `json:"completion"`
				InputCacheRead  string `json:"input_cache_read"`
				InputCacheWrite string `json:"input_cache_write"`
			} `json:"pricing"`
		} `json:"data"`
	}
	if err := json.NewDecoder(resp.Body).Decode(&body); err != nil {
		return nil, err
	}
	out := map[string]Rates{}
	for _, m := range body.Data {
		inPerTok, _ := strconv.ParseFloat(m.Pricing.Prompt, 64)
		outPerTok, _ := strconv.ParseFloat(m.Pricing.Completion, 64)
		if inPerTok <= 0 && outPerTok <= 0 {
			continue
		}
		r := Rates{
			InputPerMTok:   inPerTok * 1_000_000,
			OutputPerMTok:  outPerTok * 1_000_000,
			CacheReadMult:  cacheReadMult,
			CacheWriteMult: 1.0,
			ContextWindow:  m.ContextLength,
		}
		if inPerTok > 0 {
			if cr, err := strconv.ParseFloat(m.Pricing.InputCacheRead, 64); err == nil && cr > 0 {
				r.CacheReadMult = cr / inPerTok
			}
			if cw, err := strconv.ParseFloat(m.Pricing.InputCacheWrite, 64); err == nil && cw > 0 {
				r.CacheWriteMult = cw / inPerTok
			}
		}
		key := Normalize(m.ID)
		if key != "" {
			out[key] = r
		}
	}
	return out, nil
}

func writeCacheAtomic(path string, cf CacheFile) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(cf, "", "  ")
	if err != nil {
		return err
	}
	tmp := path + ".tmp"
	if err := os.WriteFile(tmp, data, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}
