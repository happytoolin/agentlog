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

// An update removes files, then fails on a new one: the index stays as it was. The next update
// leaves nothing of the removed files.
func TestFailedUpdateLeavesNoTexts(t *testing.T) {
	root, dir := t.TempDir(), t.TempDir()
	addRows(t, root, "a", "s", []string{"kept words"})
	addRows(t, root, "b", "gone", []string{"privateword"})
	if _, err := Update(t.Context(), root, dir, false); err != nil {
		t.Fatal(err)
	}
	holds := func(word string) bool {
		b, err := os.ReadFile(Path(dir))
		if err != nil {
			t.Fatal(err)
		}
		return strings.Contains(string(b), word)
	}
	if !holds("privateword") {
		t.Fatal("the full text has no plain words")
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
	if got := value(t, dir, "SELECT count(*) FROM ses"); got != "2" {
		t.Errorf("%s sessions after a failed update", got)
	}
	os.Remove(bad)
	if _, err := Update(t.Context(), root, dir, false); err != nil {
		t.Fatal(err)
	}
	if got := value(t, dir, "SELECT group_concat(body, '|') FROM texts"); got != "kept words" {
		t.Errorf("texts: %q", got)
	}
	if holds("privateword") {
		t.Error("the file still has the words of a removed text")
	}
	if got := value(t, dir, "SELECT group_concat(first_prompt, '|') FROM ses"); got != "kept words" {
		t.Errorf("first prompts: %q", got)
	}
}

// What an incremental update makes of removed and rewritten files must be what a build from
// scratch makes of them.
func TestUpdateIsLikeABuild(t *testing.T) {
	root, dir := t.TempDir(), t.TempDir()
	var months []string
	for i, m := range []string{"2026-01", "2026-02", "2026-03"} {
		ts := time.Date(2026, time.Month(i+1), 1, 0, 0, 0, 0, time.UTC)
		months = append(months, addRow(t, root, "r"+m, m,
			trace.Row{SessionID: "timed", Source: "a", TS: &ts, Type: "user", Role: "user", Text: m, Raw: "{}", Cwd: "/" + m, GitBranch: "b" + m},
			trace.Row{SessionID: "timed", Source: "a", LineNo: 1, Type: "custom-title", Raw: `{"customTitle":"title ` + m + `"}`},
			trace.Row{SessionID: "untimed", Source: "b", Type: "user", Role: "user", Text: m, Raw: "{}", Cwd: "/" + m, GitBranch: "b" + m}))
	}
	const query = "SELECT group_concat(session || ' ' || cwd || ' ' || branch || ' ' || coalesce(title, '-'), ', ') FROM (SELECT * FROM ses ORDER BY session)"
	for _, step := range []struct {
		name, last string
		do         func() error
	}{
		{"first", "2026-03", func() error { return nil }},
		{"an old month merged again", "2026-03", func() error {
			addRow(t, root, "late", "2026-01", trace.Row{SessionID: "untimed", Source: "b", Type: "user", Role: "user", Text: "late", Raw: "{}"})
			return store.Compact(months[:1], t.Logf)
		}},
		{"the last month removed", "2026-02", func() error { return os.RemoveAll(months[2]) }},
	} {
		if err := step.do(); err != nil {
			t.Fatal(err)
		}
		want := "timed /M bM title M, untimed /M bM -"
		want = strings.ReplaceAll(want, "M", step.last)
		for _, rebuild := range []bool{false, true} {
			at := dir
			if rebuild {
				at = t.TempDir()
			}
			if _, err := Update(t.Context(), root, at, rebuild); err != nil {
				t.Fatal(err)
			}
			if got := value(t, at, query); got != want {
				t.Errorf("%s (rebuild %v): %q, want %q", step.name, rebuild, got, want)
			}
		}
	}
}

// T3 Code stores a record of its thread each time its title changes, all without time or line.
func TestMergeKeepsTheCurrentTitle(t *testing.T) {
	root, dir := t.TempDir(), t.TempDir()
	var month string
	for i, title := range []string{"one", "two", "one"} {
		month = addRow(t, root, "t3-"+string(rune('a'+i)), "2026-01", trace.Row{SessionID: "s", Source: "#threads", Type: "t3/thread", Raw: `{"title":"` + title + `"}`})
	}
	for _, step := range []string{"before", "after"} {
		if step == "after" {
			if err := store.Compact([]string{month}, t.Logf); err != nil {
				t.Fatal(err)
			}
		}
		if _, err := Update(t.Context(), root, dir, false); err != nil {
			t.Fatal(err)
		}
		if got := value(t, dir, "SELECT title FROM ses"); got != "one" {
			t.Errorf("%s the merge: %q", step, got)
		}
	}
}

// The first line of a Codex session has its folder and no text. The session gets its messages in
// a later update, and until then its folder must not go to another one.
func TestFolderBeforeTheFirstMessage(t *testing.T) {
	root, dir := t.TempDir(), t.TempDir()
	step := func(run string, r trace.Row, want string) {
		t.Helper()
		r.Source, r.Raw = r.SessionID, "{}"
		addRow(t, root, run, "2026-01", r)
		for _, rebuild := range []bool{false, true} {
			at := dir
			if rebuild {
				at = t.TempDir()
			}
			if _, err := Update(t.Context(), root, at, rebuild); err != nil {
				t.Fatal(err)
			}
			if got := value(t, at, "SELECT coalesce(group_concat(session || ' in ' || coalesce(cwd, 'none'), ', '), '') FROM (SELECT * FROM ses WHERE events > 0 ORDER BY session)"); got != want {
				t.Errorf("%s (rebuild %v): %q, want %q", run, rebuild, got, want)
			}
		}
	}
	step("a", trace.Row{SessionID: "first", Type: "session_meta", Cwd: "/first"}, "")
	step("b", trace.Row{SessionID: "other", Type: "user", Role: "user", Text: "words"}, "other in none")
	step("c", trace.Row{SessionID: "first", Type: "user", Role: "user", Text: "more words"}, "first in /first, other in none")
}
