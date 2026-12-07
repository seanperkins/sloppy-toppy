package alerts

import (
	"bytes"
	"context"
	"testing"
	"time"

	"github.com/seanperkins/sloppy-toppy/internal/agent"
	"github.com/seanperkins/sloppy-toppy/internal/provider"
)

func TestEvaluateFailOnExitCodes(t *testing.T) {
	agents := []*agent.Agent{
		{Provider: "claude", Instance: "app", SessionID: "s1", State: agent.StateActive, CtxUsed: 850, CtxWindow: 1000},
		{Provider: "codex", Instance: "job", SessionID: "s2", State: agent.StateStuck, CtxUsed: 100, CtxWindow: 1000},
	}
	quotas := []*provider.QuotaSnapshot{
		{Provider: "codex", Primary: &provider.QuotaWindowSummary{Label: "5h", UsedPercent: 91}},
	}

	code, reasons := EvaluateFailOn([]string{"ctx>=80"}, agents, quotas)
	if code != ExitWarn || len(reasons) != 1 {
		t.Fatalf("ctx>=80 gave (%d, %v), want (%d, 1 reason)", code, reasons, ExitWarn)
	}

	code, reasons = EvaluateFailOn([]string{"stuck", "quota>=90"}, agents, quotas)
	if code != ExitCrit || len(reasons) != 2 {
		t.Fatalf("stuck+quota gave (%d, %v), want (%d, 2 reasons)", code, reasons, ExitCrit)
	}

	code, reasons = EvaluateFailOn([]string{"ctx>=99"}, agents, quotas)
	if code != ExitOK || len(reasons) != 0 {
		t.Fatalf("unmatched rule gave (%d, %v), want (0, empty)", code, reasons)
	}
}

func TestDispatcherRespectsCooldown(t *testing.T) {
	var bell bytes.Buffer
	var notified []string
	var hooked []Event

	d := NewDispatcher(Options{
		Bell:     true,
		Desktop:  true,
		Exec:     "/bin/echo",
		Cooldown: 5 * time.Minute,
		Rules:    []string{"stuck", "ctx>=90"},
		BellOut:  &bell,
		NotifyFn: func(title, body string) error { notified = append(notified, title+": "+body); return nil },
		ExecFn:   func(_ context.Context, _ string, ev Event) error { hooked = append(hooked, ev); return nil },
	})

	a := &agent.Agent{Provider: "claude", Instance: "etl", SessionID: "s1", State: agent.StateStuck, CtxUsed: 500, CtxWindow: 1000}
	t0 := time.Unix(10000, 0)

	d.Check(context.Background(), []*agent.Agent{a}, nil, t0)
	if bell.Len() == 0 || len(notified) != 1 || len(hooked) != 1 {
		t.Fatalf("first alert did not fire: bell=%d notified=%d hooked=%d", bell.Len(), len(notified), len(hooked))
	}

	// Within cooldown: suppressed.
	d.Check(context.Background(), []*agent.Agent{a}, nil, t0.Add(2*time.Minute))
	if len(notified) != 1 || len(hooked) != 1 {
		t.Fatalf("alert fired during cooldown: notified=%d hooked=%d", len(notified), len(hooked))
	}

	// Past cooldown: fires again.
	d.Check(context.Background(), []*agent.Agent{a}, nil, t0.Add(6*time.Minute))
	if len(notified) != 2 || len(hooked) != 2 {
		t.Fatalf("alert did not re-fire after cooldown: notified=%d hooked=%d", len(notified), len(hooked))
	}
}

func TestValidateRulesRejectsTypos(t *testing.T) {
	if err := ValidateRules([]string{"stuck", "ctx>=90", "quota>=80", "cost>=25"}); err != nil {
		t.Fatalf("valid rules rejected: %v", err)
	}
	for _, bad := range []string{"stuk", "ctx=>90", "ctx", "quota>=abc"} {
		if err := ValidateRules([]string{bad}); err == nil {
			t.Fatalf("invalid rule %q was silently accepted", bad)
		}
	}
}
