package jsonl

import (
	"os"
	"path/filepath"
	"testing"
)

func TestTailCacheReadsIncrementalAppends(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "session.jsonl")
	if err := os.WriteFile(path, []byte("line1\nline2\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	tc := NewTailCache()
	var lines []string
	resets := 0

	// First read sees both lines.
	changed, err := tc.Read(path, MaxLineBytes, func() {
		resets++
		lines = nil
	}, func(line []byte, truncated bool) {
		lines = append(lines, string(line))
	})
	if err != nil {
		t.Fatal(err)
	}
	if !changed || resets != 1 || len(lines) != 2 {
		t.Fatalf("first read: changed=%v resets=%d lines=%v", changed, resets, lines)
	}

	// Unchanged file skips reading completely.
	changed, err = tc.Read(path, MaxLineBytes, func() { resets++ }, func(line []byte, truncated bool) {
		t.Fatalf("unexpected line on unchanged file: %q", line)
	})
	if err != nil {
		t.Fatal(err)
	}
	if changed {
		t.Fatal("unchanged file reported changed=true")
	}

	// Append a complete line plus a partial line without trailing newline.
	f, err := os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("line3\npartial"); err != nil {
		t.Fatal(err)
	}
	f.Close()

	var delta []string
	changed, err = tc.Read(path, MaxLineBytes, func() { resets++ }, func(line []byte, truncated bool) {
		delta = append(delta, string(line))
	})
	if err != nil {
		t.Fatal(err)
	}
	if !changed || resets != 1 {
		t.Fatalf("append read: changed=%v resets=%d, want true/1", changed, resets)
	}
	if len(delta) != 1 || delta[0] != "line3" {
		t.Fatalf("delta = %v, want [line3] (partial line must wait for newline)", delta)
	}

	// Finish the partial line.
	f, err = os.OpenFile(path, os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.WriteString("-done\n"); err != nil {
		t.Fatal(err)
	}
	f.Close()

	delta = nil
	changed, err = tc.Read(path, MaxLineBytes, func() { resets++ }, func(line []byte, truncated bool) {
		delta = append(delta, string(line))
	})
	if err != nil {
		t.Fatal(err)
	}
	if !changed || len(delta) != 1 || delta[0] != "partial-done" {
		t.Fatalf("completed partial delta = %v, want [partial-done]", delta)
	}

	// Truncating the file forces a reset and full re-read.
	if err := os.WriteFile(path, []byte("fresh\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	delta = nil
	changed, err = tc.Read(path, MaxLineBytes, func() { resets++ }, func(line []byte, truncated bool) {
		delta = append(delta, string(line))
	})
	if err != nil {
		t.Fatal(err)
	}
	if !changed || resets != 2 || len(delta) != 1 || delta[0] != "fresh" {
		t.Fatalf("truncate read: changed=%v resets=%d delta=%v", changed, resets, delta)
	}
}
