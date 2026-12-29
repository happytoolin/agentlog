package index

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/happytoolin/agentlog/internal/store"
	"github.com/happytoolin/agentlog/internal/trace"
)

// One model call is on two lines and also in a second session that copied them: it counts
// once, for the first session, with the most tokens of its lines. The same goes for a tool
// call. Events of different quarters of an hour add up in one day.
func TestMetricsCountRepeatsOnce(t *testing.T) {
	root, dir := t.TempDir(), t.TempDir()
	w, err := store.NewWriter(root, "m")
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	at := time.Date(2026, 3, 4, 12, 0, 0, 0, time.Local)
	line := int64(0)
	add := func(session, id string, after time.Duration, input, output int64) {
		ts := at.Add(after)
		line++
		r := trace.Row{Agent: "claude", Machine: "m", SessionID: session, Source: session + ".jsonl", LineNo: line, TS: &ts, Role: "assistant", Type: "assistant", Model: "claude-x-20260101",
			Tool: "Bash", InputTokens: &input, OutputTokens: &output, Text: "ls",
			Raw: fmt.Sprintf(`{"message":{"id":%q,"content":[{"type":"tool_use","name":"Bash","input":{"command":"run %s"}}]}}`, id, id)}
		if err := w.Add(store.Partition{Agent: "claude", Machine: "m", Month: "2026-03"}, &r); err != nil {
			t.Fatal(err)
		}
	}
	add("first", "a", 0, 100, 1)
	add("first", "a", 0, 100, 50)
	add("first", "b", 2*time.Hour, 10, 5)
	add("copy", "a", time.Minute, 100, 20)
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if _, err := Update(t.Context(), root, dir, false); err != nil {
		t.Fatal(err)
	}
	r := NewReader(dir, root)
	defer r.Close()
	res, err := r.Stats(t.Context(), []string{"day", "model"}, store.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	// day, model, sessions, prompts, tool calls, model calls, input, cached, output, total, cost (not known)
	want := "[[2026-03-04 claude-x 2 0 3 2 110 0 55 165 <nil>]]"
	if got := fmt.Sprint(res.Rows); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	res, err = r.Stats(t.Context(), []string{"session"}, store.Filter{})
	if err != nil {
		t.Fatal(err)
	}
	want = "[[first 1 0 2 2 110 0 55 165 <nil>] [copy 1 0 1 0 0 0 0 0 <nil>]]"
	if got := fmt.Sprint(res.Rows); got != want {
		t.Errorf("got  %s\nwant %s", got, want)
	}
	if res, err = r.Stats(t.Context(), []string{"model"}, store.Filter{Agent: "claude", Since: "2026-03-04T23:59:59Z"}); err != nil || len(res.Rows) != 0 {
		t.Errorf("rows after the last event: %v, %v", res, err)
	}
	// A prefix finds the same as the word, with its snippet.
	for _, q := range []string{"run", "ru*"} {
		res, err := r.Search(t.Context(), q, store.Filter{}, Options{Tools: true, Limit: 5, Snippet: 10})
		if err != nil || len(res.Rows) == 0 {
			t.Fatalf("search %s: %v, %v", q, res, err)
		}
		for _, row := range res.Rows {
			if row[8] != "Bash\n«run» a" && row[8] != "Bash\n«run» b" {
				t.Errorf("search %s: snippet %q", q, row[8])
			}
		}
	}
}

// Rows of a merged file are not in the order of time: the folder and the branch of a session
// are the latest that any row names, also when that row comes first.
// Codex was updated during a session and began to write exact records next to its running
// totals: the calls before that count too, and later ones count once. Days are local.
func TestCallsBeforeExactRecords(t *testing.T) {
	local := time.Local
	time.Local = time.FixedZone("", 5*3600)
	defer func() { time.Local = local }()
	root, dir := t.TempDir(), t.TempDir()
	w, err := store.NewWriter(root, "m")
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	add := func(line int64, ts time.Time, typ, raw string, in, out int64) {
		r := trace.Row{Agent: "codex", Machine: "m", SessionID: "s", Source: "s.jsonl", LineNo: line, TS: &ts, Type: typ, Model: "x", Raw: raw}
		if typ == "token_usage_record" {
			r.InputTokens, r.OutputTokens = &in, &out
		}
		if err := w.Add(store.Partition{Agent: "codex", Machine: "m", Month: "2026-03"}, &r); err != nil {
			t.Fatal(err)
		}
	}
	count := func(in, out, total int64) string {
		return fmt.Sprintf(`{"payload":{"type":"token_count","info":{"total_token_usage":{"total_tokens":%d},"last_token_usage":{"input_tokens":%d,"cached_input_tokens":0,"output_tokens":%d,"total_tokens":%d}}}}`, total, in, out, in+out)
	}
	at := time.Date(2026, 3, 4, 0, 30, 0, 0, time.Local) // the day before in UTC
	add(1, at, "event_msg/token_count", count(100, 1, 101), 0, 0)
	// A copy of the same line that a newer Codex wrote, with one more field.
	add(9, at, "event_msg/token_count", strings.Replace(count(100, 1, 101), `"total_tokens":101`, `"cache_write_input_tokens":0,"total_tokens":101`, 1), 0, 0)
	add(2, at.Add(time.Hour), "token_usage_record", `{"payload":{"response_id":"r","usage":{"input_tokens":10,"output_tokens":2}}}`, 10, 2)
	add(3, at.Add(time.Hour+time.Second), "event_msg/token_count", count(10, 2, 113), 0, 0)
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if _, err := Update(t.Context(), root, dir, false); err != nil {
		t.Fatal(err)
	}
	r := NewReader(dir, root)
	defer r.Close()
	gs, err := r.Metrics(t.Context(), store.Filter{Since: "2026-03-04", Until: "2026-03-04"}, [][]string{{"day"}})
	if err != nil || len(gs[0]) != 1 || gs[0][0].Calls != 2 || gs[0][0].Input != 110 || gs[0][0].Output != 3 {
		t.Errorf("want 2 calls with 110 and 3 tokens: %+v, %v", gs[0], err)
	}
}

func TestPlaceByTime(t *testing.T) {
	root, dir := t.TempDir(), t.TempDir()
	w, err := store.NewWriter(root, "p")
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	for i, x := range []struct {
		minute      int
		cwd, branch string
	}{{5, "/new", ""}, {9, "", ""}, {1, "/old", "main"}, {3, "", "feature"}, {2, "", "main"}} {
		ts := time.Date(2026, 3, 4, 12, x.minute, 0, 0, time.UTC)
		r := trace.Row{Agent: "codex", Machine: "m", SessionID: "s", Source: "s.jsonl", LineNo: int64(i), TS: &ts, Role: "user", Type: "response_item/message",
			Cwd: x.cwd, GitBranch: x.branch, Text: fmt.Sprint("text ", i), Raw: "{}"}
		if err := w.Add(store.Partition{Agent: "codex", Machine: "m", Month: "2026-03"}, &r); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if _, err := Update(t.Context(), root, dir, false); err != nil {
		t.Fatal(err)
	}
	db, err := open(Path(dir), forReading)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var cwd, branch string
	if err := db.QueryRow("SELECT cwd, branch FROM ses").Scan(&cwd, &branch); err != nil || cwd != "/new" || branch != "feature" {
		t.Fatalf("folder %q, branch %q, %v", cwd, branch, err)
	}
}
