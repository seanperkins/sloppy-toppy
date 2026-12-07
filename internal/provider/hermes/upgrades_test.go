package hermes

import (
	"context"
	"database/sql"
	"testing"
	"time"
)

func TestHermesNameDetectZeroActualCostAndCatalogWindow(t *testing.T) {
	base := writeFixture(t, "default", func(db *sql.DB) {
		if _, err := db.Exec(`
			UPDATE sessions
			SET model = 'claude-opus-5', actual_cost_usd = 0.0, estimated_cost_usd = 9.99
			WHERE id = 'sess-cli'`); err != nil {
			t.Fatal(err)
		}
	})
	p := New(base)
	defer p.Close()

	if p.Name() != "hermes" {
		t.Fatalf("Name() = %q, want hermes", p.Name())
	}
	rep := p.Detect(context.Background(), time.Unix(1000, 0))
	if rep.Status != "OK" {
		t.Fatalf("Detect = %+v, want OK", rep)
	}

	agents, err := p.Poll(context.Background(), time.Unix(1000, 0))
	if err != nil {
		t.Fatal(err)
	}
	var cliFound bool
	for _, a := range agents {
		if a.SessionID == "sess-cli" {
			cliFound = true
			// Unsettled actual_cost_usd == 0.0 falls back to estimated_cost_usd (9.99)
			// so a live session never lies as $0.00.
			if a.CostUSD != 9.99 {
				t.Fatalf("CostUSD = %v, want 9.99 (fallback to estimated_cost_usd when actual=0)", a.CostUSD)
			}
			// Model absent from context_length_cache.yaml should consult pricing catalog (1M for opus-5).
			if a.CtxWindow != 1_000_000 {
				t.Fatalf("CtxWindow = %d, want 1000000 from pricing catalog", a.CtxWindow)
			}
		}
	}
	if !cliFound {
		t.Fatal("sess-cli not found")
	}
}
