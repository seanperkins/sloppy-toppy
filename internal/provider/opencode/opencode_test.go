package opencode

import (
	"context"
	"database/sql"
	"path/filepath"
	"testing"
	"time"

	_ "modernc.org/sqlite"

	"github.com/seanperkins/sloppy-toppy/internal/agent"
)

func writeOpenCodeFixture(t *testing.T, updated time.Time) string {
	t.Helper()
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "opencode.db")
	db, err := sql.Open("sqlite", dbPath)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()

	_, err = db.Exec(`
		CREATE TABLE session (
			id TEXT PRIMARY KEY,
			title TEXT,
			directory TEXT,
			time_created INTEGER,
			time_updated INTEGER
		);
		CREATE TABLE message (
			id TEXT PRIMARY KEY,
			session_id TEXT,
			time_created INTEGER,
			data TEXT
		);
		CREATE TABLE part (
			id TEXT PRIMARY KEY,
			message_id TEXT,
			session_id TEXT,
			time_created INTEGER,
			data TEXT
		);`)
	if err != nil {
		t.Fatal(err)
	}

	createdMs := updated.Add(-10 * time.Minute).UnixMilli()
	updatedMs := updated.UnixMilli()

	_, err = db.Exec(`INSERT INTO session VALUES ('ses_1', 'Refactor API router', '/Users/x/sites/demo', ?, ?)`, createdMs, updatedMs)
	if err != nil {
		t.Fatal(err)
	}
	msg1 := `{"role":"assistant","modelID":"claude-opus-5","providerID":"anthropic","cost":0.125,"tokens":{"input":1000,"output":400,"reasoning":100,"cache":{"read":15000,"write":2000}}}`
	_, err = db.Exec(`INSERT INTO message VALUES ('msg_1', 'ses_1', ?, ?)`, updatedMs, msg1)
	if err != nil {
		t.Fatal(err)
	}
	part1 := `{"type":"tool","tool":"bash"}`
	_, err = db.Exec(`INSERT INTO part VALUES ('prt_1', 'msg_1', 'ses_1', ?, ?)`, updatedMs, part1)
	if err != nil {
		t.Fatal(err)
	}
	return dir
}

func TestOpenCodePollAndDetect(t *testing.T) {
	now := time.Date(2026, time.August, 4, 18, 10, 0, 0, time.UTC)
	base := writeOpenCodeFixture(t, now.Add(-1*time.Minute))

	p := New(base)
	defer p.Close()
	if p.Name() != "opencode" {
		t.Fatalf("Name() = %q, want opencode", p.Name())
	}
	rep := p.Detect(context.Background(), now)
	if rep.Status != "OK" {
		t.Fatalf("Detect = %+v, want OK", rep)
	}

	agents, err := p.Poll(context.Background(), now)
	if err != nil {
		t.Fatal(err)
	}
	if len(agents) != 1 {
		t.Fatalf("got %d agents, want 1", len(agents))
	}
	a := agents[0]
	if a.Provider != "opencode" || a.Instance != "demo" {
		t.Fatalf("identity = %s:%s, want opencode:demo", a.Provider, a.Instance)
	}
	if a.Model != "claude-opus-5" || a.Title != "Refactor API router" {
		t.Fatalf("model/title = %q / %q", a.Model, a.Title)
	}
	if a.LastTool != "bash" || a.ToolCallCount != 1 {
		t.Fatalf("tool = %q (%d), want bash (1)", a.LastTool, a.ToolCallCount)
	}
	if a.CostUSD != 0.125 || a.CostSource != agent.CostReported {
		t.Fatalf("cost = %v (%q), want 0.125 reported", a.CostUSD, a.CostSource)
	}
	if want := int64(1000 + 15000 + 2000 + 400); a.CtxUsed != want || !a.CtxAccurate {
		t.Fatalf("ctx = %d (accurate=%v), want %d", a.CtxUsed, a.CtxAccurate, want)
	}
}

func TestOpenCodeMissingDBIsNotAnError(t *testing.T) {
	p := New(filepath.Join(t.TempDir(), "absent"))
	defer p.Close()
	agents, err := p.Poll(context.Background(), time.Now())
	if err != nil || len(agents) != 0 {
		t.Fatalf("missing db gave (%d, %v), want (0, nil)", len(agents), err)
	}
}
