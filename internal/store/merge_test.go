package store

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/happytoolin/agentlog/internal/trace"
)

func addAll(t *testing.T, root, run string, p Partition, rows ...trace.Row) string {
	t.Helper()
	w, err := NewWriter(root, run)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	for i := range rows {
		rows[i].Agent, rows[i].Machine = p.Agent, p.Machine
		if err := w.Add(p, &rows[i]); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	return p.Dir(root)
}

func column(t *testing.T, root, query string) []string {
	t.Helper()
	q, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	res, err := q.Select(t.Context(), query, 1000, 0)
	if err != nil {
		t.Fatal(err)
	}
	var out []string
	for _, r := range res.Rows {
		out = append(out, fmt.Sprint(r...))
	}
	return out
}

// T3 Code links have one source and line number for all sessions, and those of two subagents of
// the same thread can be the same text. Each belongs to its own session.
func TestMergeKeepsTheSameLineOfTwoSessions(t *testing.T) {
	link := func(session string) trace.Row {
		return trace.Row{SessionID: session, Source: ".t3/userdata/statev2.sqlite#threads", Type: "t3/thread", Raw: `{"title":"Review"}`}
	}
	p := Partition{"claude", "m", "2026-01"}
	for name, merge := range map[string]func(dir string) error{
		"compact": func(dir string) error { return Compact([]string{dir}, t.Logf) },
		"repack":  func(dir string) error { _, _, err := Repack([]string{dir}, t.Logf); return err },
	} {
		root := t.TempDir()
		dir := addAll(t, root, "r1", p, link("s1"), link("s2"))
		if name == "compact" {
			addAll(t, root, "r2", p, link("s2"), link("s3")) // s2 is stored twice
		}
		if err := merge(dir); err != nil {
			t.Fatal(err)
		}
		want := []string{"s1", "s2", "s3"}
		if name == "repack" {
			want = want[:2]
		}
		if got := column(t, root, "SELECT session_id FROM t ORDER BY 1"); !slices.Equal(got, want) {
			t.Errorf("%s: sessions %v, want %v", name, got, want)
		}
	}
}

// Files of a version that knows more columns, or a later layout, are not for this one to rewrite.
func TestMergeLeavesNewerFilesAlone(t *testing.T) {
	db, err := compactDB()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for name, c := range map[string]struct {
		cols, options string
		fails         bool
	}{
		"column": {cols: ", 'value' AS future", fails: true},
		"struct": {cols: ", {'text': 'value'} AS future", fails: true},
		"type":   {cols: " REPLACE ({'text': text} AS text)", fails: true},
		"layout": {options: ", KV_METADATA {" + layoutKey + ": '10'}"},
	} {
		dir := addAll(t, t.TempDir(), "r1", Partition{"claude", "m", "2026-01"}, trace.Row{SessionID: "s", Source: "a", Raw: "{}"})
		files, _ := filepath.Glob(filepath.Join(dir, "*.parquet"))
		newer := filepath.Join(dir, "compact-newer.parquet")
		if _, err := db.Exec(fmt.Sprintf("COPY (SELECT *%s FROM read_parquet(%s, hive_partitioning=false)) TO %s (FORMAT parquet%s)", c.cols, Quote(filepath.ToSlash(files[0])), Quote(filepath.ToSlash(newer)), c.options)); err != nil {
			t.Fatal(err)
		}
		os.Remove(files[0])
		before, _, err := Repack([]string{dir}, t.Logf)
		if (err != nil) != c.fails || before != 0 {
			t.Errorf("%s: repacked %d bytes, %v", name, before, err)
		}
		if _, err := os.Stat(newer); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// DuckDB reads files whose columns have different types as one table with types that fit all.
func TestMergeChecksEachFile(t *testing.T) {
	p := Partition{"claude", "m", "2026-01"}
	root := t.TempDir()
	dir := addAll(t, root, "r1", p, trace.Row{SessionID: "s1", Source: "a", Raw: "{}", Text: "1"})
	first, _ := filepath.Glob(filepath.Join(dir, "*.parquet"))
	db, err := compactDB()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if _, err := db.Exec(fmt.Sprintf("COPY (SELECT * REPLACE ('s2' AS session_id, 2 AS text) FROM read_parquet(%s, hive_partitioning=false)) TO %s (FORMAT parquet)",
		Quote(filepath.ToSlash(first[0])), Quote(filepath.ToSlash(filepath.Join(dir, "part-r2.parquet"))))); err != nil {
		t.Fatal(err)
	}
	if err := Compact([]string{dir}, t.Logf); err == nil {
		t.Error("files with another type were merged")
	}
	if left, _ := filepath.Glob(filepath.Join(dir, "*.parquet")); len(left) != 2 {
		t.Errorf("files: %v", left)
	}
}

// The folder for temporary files can have a name that is also a pattern.
func TestArrangeTouchesOnlyItsOwnFolder(t *testing.T) {
	base := t.TempDir()
	old := TempDir
	defer func() { TempDir = old }()
	TempDir = filepath.Join(base, "profile[1]", "tmp")
	other, own := filepath.Join(base, "profile1", "tmp", "arrange-x"), filepath.Join(TempDir, "arrange-x")
	for _, d := range []string{other, own} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
	}
	db, err := compactDB()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	writeArranged(db, "SELECT 1", "", filepath.Join(base, "out"), false, "", nil) // fails after the cleanup
	if _, err := os.Stat(other); err != nil {
		t.Errorf("the folder of another profile: %v", err)
	}
	if _, err := os.Stat(own); !os.IsNotExist(err) {
		t.Errorf("a leftover of an interrupted run is still there: %v", err)
	}
}

func TestQueriesThatMayReadRaw(t *testing.T) {
	for _, q := range []string{"SELECT raw FROM t_raw", "SELECT * FROM query_table('t_' || 'ra' || 'w')", "SELECT * FROM query('FROM t_' || 'ra' || 'w')",
		"SELECT * FROM read_blob('x/**')"} {
		if !readsRaw.MatchString(q) {
			t.Errorf("%s runs with many threads", q)
		}
	}
	if readsRaw.MatchString("SELECT count(*) FROM t WHERE text ILIKE '%error%'") {
		t.Error("a query without raw runs with few threads")
	}
}
