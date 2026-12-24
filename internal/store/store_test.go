package store

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/happytoolin/agentlog/internal/redact"
	"github.com/happytoolin/agentlog/internal/trace"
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
	sup := NewSuperseded(root, nil)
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

func TestRewriteRedacts(t *testing.T) {
	root := t.TempDir()
	key := "ghp_" + strings.Repeat("aB3", 12)
	ts := time.Date(2026, 2, 2, 3, 4, 5, 0, time.UTC)
	// Write as an older version would have: without redaction.
	redact.Configure(redact.Options{Off: true})
	w, err := NewWriter(root, "old")
	if err != nil {
		t.Fatal(err)
	}
	for i, txt := range []string{"token " + key, "plain text"} {
		r := &trace.Row{Agent: "claude", Machine: "m", SessionID: "s1", TS: &ts, Type: "user", Role: "user",
			Text: txt, Source: "a.jsonl", LineNo: int64(i), Raw: `{"text":"` + txt + `\nmore"}`}
		if err := w.Add(Partition{"claude", "m", "2026-02"}, r); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	redact.Configure(redact.Options{})
	writeStore(t, root, "m", 3, "clean") // 2026-01, nothing to redact

	dirs := OwnDirs(root, "m")
	before, _ := filepath.Glob(filepath.Join(Partition{"claude", "m", "2026-02"}.Dir(root), "*.parquet"))
	cleanBefore, _ := filepath.Glob(filepath.Join(Partition{"claude", "m", "2026-01"}.Dir(root), "*.parquet"))
	n, err := Rewrite(dirs, false, func(string, ...any) {})
	if err != nil || n != 1 {
		t.Fatalf("rewrite: %d folders, %v", n, err)
	}
	cleanAfter, _ := filepath.Glob(filepath.Join(Partition{"claude", "m", "2026-01"}.Dir(root), "*.parquet"))
	if len(cleanAfter) != 1 || cleanAfter[0] != cleanBefore[0] {
		t.Errorf("clean folder was rewritten: %v -> %v", cleanBefore, cleanAfter)
	}
	rel, _ := filepath.Rel(root, before[0])
	if !NewSuperseded(root, nil).Has(filepath.ToSlash(rel)) {
		t.Error("the unredacted file is not recorded as superseded")
	}
	q, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	r, err := q.Select(context.Background(), "SELECT count(*), count(*) FILTER (WHERE contains(text, 'REDACTED:github')) FROM t WHERE month = '2026-02'", 5, 100)
	if err != nil || r.Rows[0][0].(int64) != 2 || r.Rows[0][1].(int64) != 1 {
		t.Fatalf("rows after rewrite: %v %v", r, err)
	}
	r, err = q.Select(context.Background(), "SELECT count(*) FROM t_raw WHERE contains(raw, 'ghp_') OR contains(text, 'ghp_')", 5, 100)
	if err != nil || r.Rows[0][0].(int64) != 0 {
		t.Fatalf("secret still stored: %v %v", r, err)
	}
	if n, err := Rewrite(OwnDirs(root, "m"), false, func(string, ...any) {}); err != nil || n != 0 {
		t.Errorf("second rewrite: %d folders, %v (want 0)", n, err)
	}
}

// A file agentlog wrote itself must not count as one with large row groups, although
// DuckDB makes its row groups a little larger than asked. Older, really large ones count.
func TestRewriteLargeRowGroups(t *testing.T) {
	root := t.TempDir()
	writeStore(t, root, "m", 40000, "big")
	dirs := OwnDirs(root, "m")
	quiet := func(string, ...any) {}
	if n, err := Rewrite(dirs, false, quiet); err != nil || n != 0 {
		t.Errorf("rewrite of a new file: %d folders, %v (want 0)", n, err)
	}
	files, _ := filepath.Glob(filepath.Join(dirs[0], "*.parquet"))
	if len(files) != 1 {
		t.Fatalf("files: %v", files)
	}
	db, err := compactDB()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	old := filepath.Join(dirs[0], "old.parquet")
	if _, err := db.Exec("COPY (SELECT * FROM read_parquet(" + Quote(files[0]) + ", hive_partitioning=false)) TO " + Quote(old) + " (FORMAT parquet, ROW_GROUP_SIZE 122880)"); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(files[0]); err != nil {
		t.Fatal(err)
	}
	for i, want := range []int{1, 0} {
		if n, err := Rewrite(dirs, false, quiet); err != nil || n != want {
			t.Errorf("rewrite %d of an old file: %d folders, %v (want %d)", i+1, n, err, want)
		}
	}
}

func TestRawOnlyInTRaw(t *testing.T) {
	root := t.TempDir()
	writeStore(t, root, "m", 3, "r1")
	q, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	ctx := context.Background()
	if r, err := q.Select(ctx, "SELECT * FROM t", 5, 100); err != nil || contains(r.Columns, "raw") {
		t.Fatalf("t: %v %v", r, err)
	}
	if _, err := q.Select(ctx, "SELECT raw FROM t", 5, 100); err == nil || !strings.Contains(err.Error(), "t_raw") {
		t.Fatalf("want a hint to t_raw, got %v", err)
	}
	if r, err := q.Select(ctx, "SELECT raw FROM t_raw LIMIT 1", 5, 100); err != nil || len(r.Rows) != 1 {
		t.Fatalf("t_raw: %v %v", r, err)
	}
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

func TestWriterRedacts(t *testing.T) {
	root := t.TempDir()
	key := "ghp_" + strings.Repeat("Zx9", 12)
	w, err := NewWriter(root, "r")
	if err != nil {
		t.Fatal(err)
	}
	ts := time.Date(2026, 3, 1, 0, 0, 0, 0, time.UTC)
	r := &trace.Row{Agent: "claude", Machine: "m", SessionID: "s", TS: &ts, Text: "use " + key,
		Source: "a.jsonl", Raw: `{"text":"use ` + key + `"}`}
	if err := w.Add(Partition{"claude", "m", "2026-03"}, r); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	q, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	res, err := q.Select(context.Background(), "SELECT text, raw FROM t_raw", 5, 1000)
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range res.Rows[0] {
		if s := v.(string); strings.Contains(s, key) || !strings.Contains(s, "[REDACTED:github]") {
			t.Errorf("stored %q", s)
		}
	}
}

func TestMetadataMigrationAndScanScope(t *testing.T) {
	root := t.TempDir()
	defer redact.Configure(redact.Options{})
	for i := range 2 {
		if i == 1 {
			if err := redact.Configure(redact.Options{Patterns: []string{"REVIEWMARKER"}}); err != nil {
				t.Fatal(err)
			}
			r, err := SecretCounts(root)
			if err != nil || len(r.Rows) != 1 {
				t.Fatal(r, err)
			}
			if n, err := Rewrite(OwnDirs(root, "me"), false, t.Logf); err != nil || n != 1 {
				t.Fatal(n, err)
			}
		}
		w, err := NewWriter(root, "test")
		if err != nil {
			t.Fatal(err)
		}
		for j, id := range []string{"session-a", "session-b"} {
			text := "unrelated"
			if j == 0 {
				text = "uniqueitem"
			}
			r := &trace.Row{Agent: "claude", Machine: "me", SessionID: id, Cwd: "/REVIEWMARKER", GitBranch: "REVIEWMARKER", Model: "REVIEWMARKER", Type: "user", Role: "user", Text: text, Raw: "{}", Source: id, LineNo: int64(i)}
			if err := w.Add(Partition{"claude", "me", "2026-01"}, r); err != nil {
				t.Fatal(err)
			}
		}
		if err := w.Flush(); err != nil {
			t.Fatal(err)
		}
		w.Close()
	}
	r, err := SecretCounts(root)
	if err != nil || len(r.Rows) != 0 {
		t.Fatal(r, err)
	}
	q, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	ctx := context.Background()
	r, err = q.Scan(ctx, "uniqueitem", Filter{}, 10, ScanOptions{Session: "session-b"})
	if err != nil || len(r.Rows) != 0 {
		t.Fatal(r, err)
	}
	r, err = q.Scan(ctx, "uniqueitem", Filter{}, 10, ScanOptions{Session: "session-a", PerSession: 1})
	if err != nil || len(r.Rows) != 1 || strings.Contains(r.Markdown(), "REVIEWMARKER") {
		t.Fatal(r, err)
	}
	if _, err = q.Scan(ctx, "uniqueitem", Filter{}, 10, ScanOptions{Session: "session"}); err == nil {
		t.Fatal("ambiguous id")
	}
	r, err = q.Session(ctx, "session-a", 0, 1, 500, true, false)
	if err != nil || r.NextOffset == nil || *r.NextOffset != 1 {
		t.Fatal(r, err)
	}
}
