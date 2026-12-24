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
	addRows(t, root, "b", "gone", []string{"privateword"})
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
	if got := value(t, dir, "SELECT group_concat(first_prompt, '|') FROM ses"); got != "kept words" {
		t.Errorf("first prompts: %q", got)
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

// An update can also stop while it refreshes the sessions, after it removed the texts.
func TestFailedRefreshIsDoneAgain(t *testing.T) {
	root, dir := t.TempDir(), t.TempDir()
	addRows(t, root, "a", "s", []string{"privateword"})
	addRows(t, root, "b", "s", []string{"kept words", "more words"})
	if _, err := Update(t.Context(), root, dir, false); err != nil {
		t.Fatal(err)
	}
	exec := func(q string) {
		t.Helper()
		db, err := open(Path(dir), forUpdate)
		if err != nil {
			t.Fatal(err)
		}
		defer db.Close()
		if _, err := db.Exec(q); err != nil {
			t.Fatal(err)
		}
	}
	files, _ := filepath.Glob(filepath.Join(root, "*", "*", "*", "part-a-*.parquet"))
	os.Remove(files[0])
	exec("CREATE TRIGGER stop BEFORE UPDATE ON ses BEGIN SELECT RAISE(ABORT, 'stop'); END")
	if _, err := Update(t.Context(), root, dir, false); err == nil {
		t.Fatal("the update did not stop")
	}
	exec("DROP TRIGGER stop")
	if _, err := Update(t.Context(), root, dir, false); err != nil {
		t.Fatal(err)
	}
	if got := value(t, dir, "SELECT first_prompt FROM ses"); got != "kept words" {
		t.Errorf("first prompt: %q", got)
	}
}

// Files are added one by one. When a later one fails, the sessions of the first are not lost.
func TestSessionsOfAHalfDoneUpdate(t *testing.T) {
	root, dir := t.TempDir(), t.TempDir()
	addRows(t, root, "0", "old", []string{"old words"})
	if _, err := Update(t.Context(), root, dir, false); err != nil {
		t.Fatal(err)
	}
	month := addRow(t, root, "a", "2026-01", trace.Row{SessionID: "new", Source: "a", Type: "user", Role: "user", Text: "new words", Raw: "{}", Cwd: "/new"})
	bad := filepath.Join(month, "part-z.parquet")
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
	if got := value(t, dir, "SELECT coalesce(first_prompt, '') || ' in ' || coalesce(cwd, '') FROM ses WHERE session = 'new'"); got != "new words in /new" {
		t.Errorf("session: %q", got)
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
		{"an old month repacked", "2026-03", func() error { _, _, err := store.Repack(months[:1], t.Logf); return err }},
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
