package pricing

import (
	"context"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

type stubRT func(*http.Request) (*http.Response, error)

func (f stubRT) RoundTrip(r *http.Request) (*http.Response, error) { return f(r) }

func TestMultiVendorEmbeddedCatalog(t *testing.T) {
	cat := NewCatalog()
	now := time.Date(2026, time.October, 1, 0, 0, 0, 0, time.UTC)

	known := []string{
		"claude-opus-5",
		"us.anthropic.claude-sonnet-4-6-20260201:0",
		"claude-haiku-4-5@20251001",
		"gpt-5.3-codex",
		"gpt-4.1",
		"o3",
		"gemini-2.5-pro",
		"deepseek/deepseek-reasoner",
	}
	for _, m := range known {
		r, src, ok := cat.LookupWithSource(m, now)
		if !ok {
			t.Fatalf("model %q not found in embedded catalog", m)
		}
		if src != SourceEmbedded {
			t.Fatalf("model %q source = %q, want %q", m, src, SourceEmbedded)
		}
		if r.InputPerMTok <= 0 || r.OutputPerMTok <= 0 {
			t.Fatalf("model %q has non-positive rates: %+v", m, r)
		}
		if w, ok := cat.ContextWindow(m); !ok || w <= 0 {
			t.Fatalf("model %q missing context window", m)
		}
	}

	// Synthetic unlisted model stays unknown.
	if _, _, ok := cat.LookupWithSource("gpt-5.6-sol", now); ok {
		t.Fatal("gpt-5.6-sol should remain unlisted")
	}
}

func TestOverridePreservesZeroAndContextWindow(t *testing.T) {
	cat := NewCatalog()
	zero := 0.0
	cat.ApplyOverrides(map[string]OverrideRates{
		"ollama/qwen3-coder": {
			InputPerMTok:   &zero,
			OutputPerMTok:  &zero,
			CacheReadMult:  &zero,
			CacheWriteMult: &zero,
			ContextWindow:  131072,
		},
	})

	r, src, ok := cat.LookupWithSource("ollama/qwen3-coder", time.Now())
	if !ok || src != SourceOverride {
		t.Fatalf("lookup = (%+v, %q, %v), want override", r, src, ok)
	}
	if r.InputPerMTok != 0 || r.CacheReadMult != 0 || r.CacheWriteMult != 0 {
		t.Fatalf("explicit zero multipliers were overwritten: %+v", r)
	}
	if w, ok := cat.ContextWindow("ollama/qwen3-coder"); !ok || w != 131072 {
		t.Fatalf("override context window = (%d, %v), want (131072, true)", w, ok)
	}
}

func TestContextWindowHintInModelName(t *testing.T) {
	cat := NewCatalog()
	if w, ok := cat.ContextWindow("custom-unlisted-model[1m]"); !ok || w != 1_000_000 {
		t.Fatalf("window hint [1m] = (%d, %v), want (1000000, true)", w, ok)
	}
	if w, ok := cat.ContextWindow("custom-unlisted-model[200k]"); !ok || w != 200_000 {
		t.Fatalf("window hint [200k] = (%d, %v), want (200000, true)", w, ok)
	}
}

func TestCostHandles1hCacheWriteTier(t *testing.T) {
	r := std(10, 50) // 5m write = 1.25x ($12.50), 1h write = 2.0x ($20.00)
	got := Cost(Usage{
		CacheWrite:   2_000_000, // 1M 5m + 1M 1h
		CacheWrite1h: 1_000_000,
	}, r)
	want := 12.50 + 20.00
	if diff := got - want; diff > 1e-9 || diff < -1e-9 {
		t.Fatalf("cost = %v, want %v", got, want)
	}
}

func TestUpdateCacheModelsDevAndFallback(t *testing.T) {
	cachePath := filepath.Join(t.TempDir(), "pricing-cache.json")

	// Primary fails (500), fallback (openrouter) succeeds.
	client := &http.Client{
		Transport: stubRT(func(req *http.Request) (*http.Response, error) {
			if strings.Contains(req.URL.Host, "models.dev") {
				return &http.Response{
					StatusCode: 500,
					Status:     "500 Internal Server Error",
					Body:       io.NopCloser(strings.NewReader("boom")),
					Header:     make(http.Header),
				}, nil
			}
			body := `{"data":[{"id":"acme/super-coder","context_length":256000,"pricing":{"prompt":"0.000002","completion":"0.000008","input_cache_read":"0.0000002"}}]}`
			return &http.Response{
				StatusCode: 200,
				Status:     "200 OK",
				Body:       io.NopCloser(strings.NewReader(body)),
				Header:     make(http.Header),
			}, nil
		}),
	}

	res, err := UpdateCache(context.Background(), client, "models.dev", []string{"openrouter"}, cachePath)
	if err != nil {
		t.Fatalf("UpdateCache: %v", err)
	}
	if res.Source != "openrouter" || res.ModelCount != 1 {
		t.Fatalf("unexpected sync result: %+v", res)
	}
	if _, err := os.Stat(cachePath); err != nil {
		t.Fatalf("cache file not written: %v", err)
	}

	cat := NewCatalog()
	if err := cat.LoadCache(cachePath); err != nil {
		t.Fatalf("LoadCache: %v", err)
	}
	r, src, ok := cat.LookupWithSource("acme/super-coder", time.Now())
	if !ok || src != SourceCache {
		t.Fatalf("cached lookup = (%+v, %q, %v), want cache", r, src, ok)
	}
	if r.InputPerMTok != 2.0 || r.OutputPerMTok != 8.0 {
		t.Fatalf("cached rates = %v/%v, want 2/8", r.InputPerMTok, r.OutputPerMTok)
	}
	if w, ok := cat.ContextWindow("acme/super-coder"); !ok || w != 256000 {
		t.Fatalf("cached window = (%d, %v), want 256000", w, ok)
	}
}

func TestNormalizePreservesNonBedrockVersionAndLocalNamespace(t *testing.T) {
	if got := Normalize("deepseek-v3"); got != "deepseek-v3" {
		t.Fatalf("Normalize(deepseek-v3) = %q, want deepseek-v3", got)
	}
	if got := Normalize("us.anthropic.claude-sonnet-4-6-v1:0"); got != "claude-sonnet-4-6" {
		t.Fatalf("Normalize(bedrock) = %q, want claude-sonnet-4-6", got)
	}

	cat := NewCatalog()
	zero := 0.0
	cat.ApplyOverrides(map[string]OverrideRates{
		"ollama/qwen3-coder": {
			InputPerMTok:   &zero,
			OutputPerMTok:  &zero,
			CacheReadMult:  &zero,
			CacheWriteMult: &zero,
			ContextWindow:  131072,
		},
	})
	now := time.Now()
	if r, _, ok := cat.LookupWithSource("ollama/qwen3-coder", now); !ok || r.InputPerMTok != 0 {
		t.Fatalf("ollama/qwen3-coder = (%+v, %v), want free override", r, ok)
	}
	// Hosted qwen3-coder MUST retain its non-zero embedded rates.
	if r, src, ok := cat.LookupWithSource("qwen3-coder", now); !ok || src != SourceEmbedded || r.InputPerMTok <= 0 {
		t.Fatalf("hosted qwen3-coder = (%+v, %q, %v), want embedded non-zero rates", r, src, ok)
	}
}
