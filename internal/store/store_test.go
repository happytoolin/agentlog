package store

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/spa5k/agentlog/internal/trace"
)

// writeStore writes n rows for machine m into a fresh store and returns its root.
func writeStore(t *testing.T, root, m string, n int, run string) {
	t.Helper()
	w, err := NewWriter(root, run)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	ts := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for i := 0; i < n; i++ {
		r := &trace.Row{Agent: "claude", Machine: m, SessionID: "s1", TS: &ts, Type: "user", Role: "user",
			Text: "hello world", Source: "a.jsonl", LineNo: int64(i), Raw: `{"i":` + strings.Repeat("1", i%5+1) + `}`}
		if err := w.Add(Partition{"claude", m, "2026-01"}, r); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
}

func TestSelectIsReadOnly(t *testing.T) {
	root := t.TempDir()
	writeStore(t, root, "m", 10, "r1")
	q, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	ctx := context.Background()
	evil := filepath.ToSlash(filepath.Join(root, "agent=claude", "machine=m", "month=2026-01", "evil.parquet"))
	for _, bad := range []string{
		"COPY (SELECT 'x') TO '" + evil + "' (FORMAT parquet); SELECT 1",
		"CREATE OR REPLACE VIEW t AS SELECT 'fake' AS text; SELECT 1",
		"ATTACH '" + filepath.ToSlash(filepath.Join(root, "x.db")) + "'; SELECT 1",
		"DROP VIEW t",
		"SELECT 1; SELECT 2",
		"SELECT 1) AS q; DROP VIEW t; SELECT (1",
		"SELECT * FROM read_text('/etc/hosts')",
	} {
		if _, err := q.Select(ctx, bad, 10, 100); err == nil {
			t.Errorf("accepted %q", bad)
		}
	}
	if _, err := os.Stat(evil); err == nil {
		t.Fatal("a rejected statement wrote a file")
	}
	if matches, _ := filepath.Glob(filepath.Join(root, "*.db")); len(matches) > 0 {
		t.Fatal("a rejected statement created a database")
	}
	r, err := q.Select(ctx, "SELECT count(*) AS n FROM t -- comment", 10, 100)
	if err != nil || len(r.Rows) != 1 || r.Rows[0][0].(int64) != 10 {
		t.Fatalf("view t changed or count failed: %v %v", r, err)
	}
	if _, err := q.Select(ctx, "WITH x AS (SELECT 1 AS a) SELECT a FROM x;", 10, 100); err != nil {
		t.Errorf("CTE with trailing semicolon: %v", err)
	}
}

func TestSelectLimitsInsideDuckDB(t *testing.T) {
	root := t.TempDir()
	writeStore(t, root, "m", 1, "r1")
	q, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	start := time.Now()
	// 200M rows would take far longer than a second if the whole result were built.
	r, err := q.Select(context.Background(), "SELECT range AS i, repeat('x', 100) AS s FROM range(200000000)", 5, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(r.Rows) != 5 || !r.Truncated {
		t.Fatalf("rows %d truncated %v", len(r.Rows), r.Truncated)
	}
	if d := time.Since(start); d > 5*time.Second {
		t.Fatalf("limit not pushed into DuckDB: %s", d)
	}
}

func TestCompactRecordsSuperseded(t *testing.T) {
	root := t.TempDir()
	writeStore(t, root, "m", 5, "r1")
	writeStore(t, root, "m", 5, "r2") // the same rows again: compaction drops repeats
	dir := Partition{"claude", "m", "2026-01"}.Dir(root)
	before, _ := filepath.Glob(filepath.Join(dir, "*.parquet"))
	if len(before) != 2 {
		t.Fatalf("want 2 part files, have %d", len(before))
	}
	if err := Compact([]string{dir}, func(string, ...any) {}); err != nil {
		t.Fatal(err)
	}
	writeStore(t, root, "m", 6, "r3")
	if err := Compact([]string{dir}, func(string, ...any) {}); err != nil { // same second
		t.Fatal(err)
	}
	after, _ := filepath.Glob(filepath.Join(dir, "*.parquet"))
	if len(after) != 1 || !strings.HasPrefix(filepath.Base(after[0]), "compact-") {
		t.Fatalf("after two compactions: %v", after)
	}
	sup := NewSuperseded(root)
	for _, p := range before {
		rel, _ := filepath.Rel(root, p)
		if !sup.Has(filepath.ToSlash(rel)) {
			t.Errorf("%s not recorded as superseded", rel)
		}
	}
	rel, _ := filepath.Rel(root, after[0])
	if sup.Has(filepath.ToSlash(rel)) {
		t.Error("the live compact file is marked superseded")
	}
	q, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	r, err := q.Select(context.Background(), "SELECT count(*) FROM t", 1, 10)
	if err != nil || r.Rows[0][0].(int64) != 6 {
		t.Fatalf("rows after compaction: %v %v", r, err)
	}
}
