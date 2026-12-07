// Package provider defines the adapter contract that every agent runtime
// plugs into, plus contracts for remote spend sources, quota headroom, and
// auto-discovery diagnostics.
package provider

import (
	"context"
	"time"

	"github.com/seanperkins/sloppy-toppy/internal/agent"
)

// Provider is a source of live agent sessions backed by local state that
// can be polled cheaply and repeatedly.
//
// Implementations must be safe to call concurrently with other providers
// and must never write to the runtime's own state. Poll should return
// whatever it could read rather than failing wholesale.
type Provider interface {
	// Name returns the canonical adapter identifier, e.g. "claude", "codex", "hermes".
	Name() string

	// Poll returns every session this provider can currently see,
	// including ended ones — filtering is the monitor's job.
	Poll(ctx context.Context, now time.Time) ([]*agent.Agent, error)
}

// DetectStatus classifies whether a provider is usable on this machine.
type DetectStatus string

const (
	DetectOK      DetectStatus = "OK"
	DetectSkipped DetectStatus = "SKIP"
	DetectError   DetectStatus = "ERR"
)

// DetectReport summarizes a provider's local environment for `sloppy-toppy doctor`
// and auto-discovery.
type DetectReport struct {
	Name       string       `json:"name"`
	Status     DetectStatus `json:"status"`
	Path       string       `json:"path,omitempty"`
	PathSource string       `json:"path_source,omitempty"` // "default" | "env" | "config" | "flag"
	Detail     string       `json:"detail,omitempty"`
	Issues     []string     `json:"issues,omitempty"`
}

// Detector is an optional interface implemented by providers that can inspect
// their installation and explain why they are active or skipped.
type Detector interface {
	Detect(ctx context.Context, now time.Time) DetectReport
}

// QuotaWindowSummary describes one rolling quota window with pace forecasting.
type QuotaWindowSummary struct {
	Label       string        `json:"label"`
	UsedPercent float64       `json:"used_percent"`
	ResetsAt    time.Time     `json:"resets_at,omitempty"`
	TimeToLimit time.Duration `json:"time_to_limit,omitempty"`
	PaceKnown   bool          `json:"pace_known,omitempty"`
	Source      string        `json:"source,omitempty"`
}

// QuotaSnapshot captures a provider's rolling subscription quota headroom.
type QuotaSnapshot struct {
	Provider  string              `json:"provider"`
	Primary   *QuotaWindowSummary `json:"primary,omitempty"`
	Secondary *QuotaWindowSummary `json:"secondary,omitempty"`
	UpdatedAt time.Time           `json:"updated_at,omitempty"`
}

// QuotaProvider is an optional interface for providers that expose account-level
// rolling quota windows independent of whether a session is currently active.
type QuotaProvider interface {
	Quota(ctx context.Context, now time.Time) *QuotaSnapshot
}

// Spend is a remote billing or usage source, such as OpenRouter.
type Spend interface {
	// Name identifies the spend source, e.g. "openrouter".
	Name() string

	// Interval is how often this source may be polled.
	Interval() time.Duration

	// Fetch retrieves current balance and burn. Returning (nil, nil) signals
	// "not configured" so the UI stays silent.
	Fetch(ctx context.Context) (*Snapshot, error)
}

// Snapshot is a point-in-time reading from a remote spend source.
type Snapshot struct {
	Source string `json:"source"`

	CreditsRemaining float64 `json:"credits_remaining,omitempty"`
	HasCredits       bool    `json:"has_credits,omitempty"`

	SpentTotal float64 `json:"spent_total,omitempty"`

	CostRate  float64 `json:"cost_rate,omitempty"`
	RateKnown bool    `json:"rate_known,omitempty"`

	FetchedAt time.Time `json:"fetched_at,omitempty"`

	Err error `json:"-"`
}
