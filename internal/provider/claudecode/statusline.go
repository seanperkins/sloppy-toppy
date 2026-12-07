package claudecode

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/seanperkins/sloppy-toppy/internal/agent"
	"github.com/seanperkins/sloppy-toppy/internal/provider"
)

// StatuslinePayload matches the JSON Claude Code pipes into a configured
// statusLine command on stdin. Capturing it locally gives official 5h/7d rate
// limits, context percentage, and session cost with zero network calls and
// zero Keychain access.
type StatuslinePayload struct {
	SessionID string `json:"session_id,omitempty"`
	Model     *struct {
		ID          string `json:"id,omitempty"`
		DisplayName string `json:"display_name,omitempty"`
	} `json:"model,omitempty"`
	ContextWindow *struct {
		UsedPercentage    float64 `json:"used_percentage,omitempty"`
		ContextWindowSize int64   `json:"context_window_size,omitempty"`
	} `json:"context_window,omitempty"`
	Cost *struct {
		TotalCostUSD float64 `json:"total_cost_usd,omitempty"`
	} `json:"cost,omitempty"`
	RateLimits *struct {
		FiveHour *statuslineWindow `json:"five_hour,omitempty"`
		SevenDay *statuslineWindow `json:"seven_day,omitempty"`
	} `json:"rate_limits,omitempty"`

	CapturedAt time.Time `json:"captured_at,omitempty"`
}

type statuslineWindow struct {
	UsedPercentage float64 `json:"used_percentage"`
	ResetsAt       int64   `json:"resets_at,omitempty"`
}

// WriteStatuslineSnapshot parses raw Claude Code statusLine stdin JSON, stamps
// CapturedAt, and atomically saves it to path (0600 permissions).
func WriteStatuslineSnapshot(path string, raw []byte, now time.Time) (*StatuslinePayload, error) {
	var p StatuslinePayload
	if err := json.Unmarshal(raw, &p); err != nil {
		return nil, fmt.Errorf("decoding claude statusline JSON: %w", err)
	}
	if now.IsZero() {
		now = time.Now().UTC()
	}
	p.CapturedAt = now.UTC()

	if path != "" {
		dir := filepath.Dir(path)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return nil, err
		}
		out, err := json.Marshal(&p)
		if err != nil {
			return nil, err
		}
		f, err := os.CreateTemp(dir, ".claude-statusline-*.tmp")
		if err != nil {
			return nil, err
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
			return nil, err
		}
		if _, err := f.Write(out); err != nil {
			_ = f.Close()
			return nil, err
		}
		if err := f.Close(); err != nil {
			return nil, err
		}
		if err := os.Rename(tmp, path); err != nil {
			return nil, err
		}
		cleanup = false
	}
	return &p, nil
}

// ReadStatuslineSnapshot loads a previously captured statusline snapshot.
// Missing or corrupt files return (nil, nil) so monitoring stays silent.
func ReadStatuslineSnapshot(path string) *StatuslinePayload {
	if path == "" {
		return nil
	}
	data, err := os.ReadFile(path)
	if err != nil {
		return nil
	}
	var p StatuslinePayload
	if err := json.Unmarshal(data, &p); err != nil {
		return nil
	}
	return &p
}

// FormatStatusline renders a compact, single-line status string suitable for
// Claude Code's statusLine display.
func FormatStatusline(p *StatuslinePayload) string {
	if p == nil {
		return ""
	}
	var parts []string
	if p.Model != nil {
		name := p.Model.DisplayName
		if name == "" {
			name = p.Model.ID
		}
		if name != "" {
			parts = append(parts, agent.Sanitize(name))
		}
	}
	if p.ContextWindow != nil && p.ContextWindow.UsedPercentage > 0 {
		parts = append(parts, fmt.Sprintf("ctx %.0f%%", p.ContextWindow.UsedPercentage))
	}
	if p.Cost != nil && p.Cost.TotalCostUSD > 0 {
		parts = append(parts, "$"+agent.FmtUSD(p.Cost.TotalCostUSD))
	}
	if p.RateLimits != nil {
		if p.RateLimits.FiveHour != nil {
			parts = append(parts, fmt.Sprintf("5h %.0f%%", p.RateLimits.FiveHour.UsedPercentage))
		}
		if p.RateLimits.SevenDay != nil {
			parts = append(parts, fmt.Sprintf("7d %.0f%%", p.RateLimits.SevenDay.UsedPercentage))
		}
	}
	return strings.Join(parts, " · ")
}

func (p *StatuslinePayload) toQuotaSnapshot(now time.Time) *provider.QuotaSnapshot {
	if p == nil || p.RateLimits == nil {
		return nil
	}
	q := &provider.QuotaSnapshot{
		Provider:  "claude",
		UpdatedAt: p.CapturedAt,
	}
	if w := p.RateLimits.FiveHour; w != nil {
		var reset time.Time
		if w.ResetsAt > 0 {
			reset = time.Unix(w.ResetsAt, 0)
		}
		if reset.IsZero() || reset.After(now) {
			q.Primary = &provider.QuotaWindowSummary{
				Label:       "5h",
				UsedPercent: w.UsedPercentage,
				ResetsAt:    reset,
				Source:      "official",
			}
		}
	}
	if w := p.RateLimits.SevenDay; w != nil {
		var reset time.Time
		if w.ResetsAt > 0 {
			reset = time.Unix(w.ResetsAt, 0)
		}
		if reset.IsZero() || reset.After(now) {
			q.Secondary = &provider.QuotaWindowSummary{
				Label:       "7d",
				UsedPercent: w.UsedPercentage,
				ResetsAt:    reset,
				Source:      "official",
			}
		}
	}
	if q.Primary == nil && q.Secondary == nil {
		return nil
	}
	return q
}

func (p *StatuslinePayload) toAgentQuota(now time.Time) *agent.Quota {
	if p == nil || p.RateLimits == nil {
		return nil
	}
	q := &agent.Quota{}
	if w := p.RateLimits.FiveHour; w != nil {
		var resetPtr *time.Time
		if w.ResetsAt > 0 {
			t := time.Unix(w.ResetsAt, 0)
			if !t.After(now) {
				goto checkSevenDay
			}
			resetPtr = &t
		}
		q.Primary = &agent.QuotaWindow{
			Label:       "5h",
			UsedPercent: w.UsedPercentage,
			ResetsAt:    resetPtr,
			WindowSecs:  5 * 3600,
			Source:      "official",
		}
	}
checkSevenDay:
	if w := p.RateLimits.SevenDay; w != nil {
		var resetPtr *time.Time
		if w.ResetsAt > 0 {
			t := time.Unix(w.ResetsAt, 0)
			if !t.After(now) {
				goto done
			}
			resetPtr = &t
		}
		q.Secondary = &agent.QuotaWindow{
			Label:       "7d",
			UsedPercent: w.UsedPercentage,
			ResetsAt:    resetPtr,
			WindowSecs:  7 * 24 * 3600,
			Source:      "official",
		}
	}
done:
	if q.Primary == nil && q.Secondary == nil {
		return nil
	}
	return q
}
