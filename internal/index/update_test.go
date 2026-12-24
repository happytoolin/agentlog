package index

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/happytoolin/agentlog/internal/store"
	"github.com/happytoolin/agentlog/internal/trace"
)

func value(t *testing.T, dir, query string) (s string) {
	t.Helper()
	db, err := open(Path(dir), forReading)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	if err := db.QueryRow(query).Scan(&s); err != nil {
		t.Fatalf("%s: %v", query, err)
	}
	return s
}

func addRow(t *testing.T, root, run, month string, rows ...trace.Row) string {
	t.Helper()
	w, err := store.NewWriter(root, run)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	p := store.Partition{Agent: "claude", Machine: "m", Month: month}
	for i := range rows {
		rows[i].Agent, rows[i].Machine = "claude", "m"
		if err := w.Add(p, &rows[i]); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	return p.Dir(root)
}

// An update removes files, then fails on a new one. The next update must finish the cleanup.
func TestFailedUpdateLeavesNoTexts(t *testing.T) {
	root, dir := t.TempDir(), t.TempDir()
	addRows(t, root, "a", "s", []string{"kept words"})
	addRows(t, root, "b", "s", []string{"privateword"})
	if _, err := Update(t.Context(), root, dir, false); err != nil {
		t.Fatal(err)
	}
	files, _ := filepath.Glob(filepath.Join(root, "*", "*", "*", "part-b-*.parquet"))
	if len(files) != 1 {
		t.Fatalf("files: %v", files)
	}
	bad := filepath.Join(filepath.Dir(files[0]), "part-bad.parquet")
	if err := os.Rename(files[0], filepath.Join(t.TempDir(), "gone")); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(bad, []byte("not parquet"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Update(t.Context(), root, dir, false); err == nil {
		t.Fatal("an unreadable file was indexed")
	}
	os.Remove(bad)
	if _, err := Update(t.Context(), root, dir, false); err != nil {
		t.Fatal(err)
	}
	if got := value(t, dir, "SELECT group_concat(body, '|') FROM texts"); got != "kept words" {
		t.Errorf("texts: %q", got)
	}
	if got := value(t, dir, "SELECT count(*) FROM fts WHERE fts MATCH 'privateword'"); got != "0" {
		t.Errorf("%s matches of a removed text", got)
	}
	if got := value(t, dir, "SELECT coalesce(first_prompt, '') FROM ses"); strings.Contains(got, "private") {
		t.Errorf("first prompt: %q", got)
	}
}

// Repacking an old month must not move a session back to where it was then.
func TestOlderFilesDoNotMoveASession(t *testing.T) {
	root, dir := t.TempDir(), t.TempDir()
	var first string
	for i, month := range []string{"2026-01", "2026-02"} {
		ts := time.Date(2026, time.Month(i+1), 1, 0, 0, 0, 0, time.UTC)
		d := addRow(t, root, "r"+month, month, trace.Row{SessionID: "s", Source: "a", TS: &ts, Type: "user", Role: "user", Text: month, Raw: "{}", Cwd: "/" + month, GitBranch: "b" + month})
		if i == 0 {
			first = d
		}
	}
	for _, step := range []string{"built", "after a repack", "built again"} {
		if step == "after a repack" {
			if _, _, err := store.Repack([]string{first}, t.Logf); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := Update(t.Context(), root, dir, step == "built again"); err != nil {
			t.Fatal(err)
		}
		if got := value(t, dir, "SELECT cwd || ' ' || branch FROM ses"); got != "/2026-02 b2026-02" {
			t.Errorf("%s: the session is in %s", step, got)
		}
	}
}

// Of titles with the same time the last one counts, also when a merge moved rows.
func TestRepackKeepsTheTitle(t *testing.T) {
	root, dir := t.TempDir(), t.TempDir()
	ts := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	var rows []trace.Row
	for i, title := range []string{"first", "middle", "last"} {
		info := strings.Repeat([]string{"a", "b", "a"}[i], 1100)
		rows = append(rows, trace.Row{SessionID: "s", Source: "a", LineNo: int64(i), TS: &ts, Type: "custom-title", Raw: `{"customTitle":"` + title + `","info":"` + info + `"}`})
	}
	month := addRow(t, root, "r", "2026-01", rows...)
	if _, _, err := store.Repack([]string{month}, t.Logf); err != nil {
		t.Fatal(err)
	}
	if _, err := Update(t.Context(), root, dir, false); err != nil {
		t.Fatal(err)
	}
	if got := value(t, dir, "SELECT title FROM ses"); got != "last" {
		t.Errorf("title: %q", got)
	}
}
