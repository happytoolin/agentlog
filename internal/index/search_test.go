package index

import (
	"fmt"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/happytoolin/agentlog/internal/store"
	"github.com/happytoolin/agentlog/internal/trace"
)

// A skewed query matches thousands of consecutive events from one session
// before the next session appears. A useful page must still reach other sessions.
func searchFixture(t testing.TB, sessions, events int) *Reader {
	t.Helper()
	root, dir := t.TempDir(), t.TempDir()
	w, err := store.NewWriter(root, "ranking")
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	for s := range sessions {
		id := fmt.Sprintf("thread-%04d", s)
		for i := range events {
			ts := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC).Add(time.Duration(i) * time.Second)
			msg := fmt.Sprintf("common keyword %s line %06d", id, i)
			if i == 0 && s == 0 {
				msg += " rareitem"
			}
			r := trace.Row{Agent: "claude", Machine: "demo", SessionID: id, Source: id + ".jsonl", LineNo: int64(i), TS: &ts, Role: "user", Type: "user", Text: msg, Raw: "{}"}
			if err := w.Add(store.Partition{Agent: r.Agent, Machine: r.Machine, Month: "2026-01"}, &r); err != nil {
				t.Fatal(err)
			}
			if w.Buffered() >= 32<<20 {
				if err := w.Flush(); err != nil {
					t.Fatal(err)
				}
			}
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	if _, err := Update(t.Context(), root, dir, true); err != nil {
		t.Fatal(err)
	}
	reader := NewReader(dir, root)
	t.Cleanup(func() { reader.Close() })
	return reader
}

// One word that no message has must not hide the messages with the others, and messages with
// every word stay first.
func TestPartialMatchesFillThePage(t *testing.T) {
	r := searchFixture(t, 3, 2)
	for query, want := range map[string]string{
		"keyword rareitem":              "thread-0000",
		"keyword rareitem neverwritten": "thread-0000",
	} {
		res, err := r.Search(t.Context(), query, store.Filter{}, Options{Limit: 10, PerSession: 1})
		if err != nil {
			t.Fatal(err)
		}
		if len(res.Rows) != 3 || res.Rows[0][3] != want || !strings.Contains(res.Note, "only some of the words") {
			t.Fatalf("%s: %v %s", query, res.Rows, res.Note)
		}
		if res, err = r.Search(t.Context(), query+" neverwritten", store.Filter{}, Options{Limit: 10, Exact: true}); err != nil || len(res.Rows) != 0 {
			t.Fatal(res, err)
		}
	}
}

func TestDiversifyAndRefresh(t *testing.T) {
	r := searchFixture(t, 24, 500)
	res, err := r.Sessions(t.Context(), "common", store.Filter{}, 20, false)
	if err != nil {
		t.Fatal(err)
	}
	seen := map[any]bool{}
	for _, row := range res.Rows {
		seen[row[3]] = true
		if !strings.Contains(row[8].(string), "«common»") {
			t.Fatal("missing snippet", row)
		}
	}
	if !res.Truncated || len(seen) != 20 {
		t.Fatalf("got %d sessions, truncated=%v", len(seen), res.Truncated)
	}
	if _, err := r.Session(t.Context(), "thread-0000", 0, -1, 200, false); err == nil {
		t.Fatal("accepted negative page size")
	}
}

func BenchmarkArchiveSearch(b *testing.B) {
	sessions := 100
	if os.Getenv("AGENTLOG_BENCH_LARGE") == "1" {
		sessions = 2000
	}
	r := searchFixture(b, sessions, 500)
	for _, q := range []string{"rareitem", "common", "common-skip-counts"} {
		b.Run(q, func(b *testing.B) {
			skip := q == "common-skip-counts"
			if skip {
				q = "common"
			}
			b.ReportAllocs()
			for b.Loop() {
				if _, err := r.Search(b.Context(), q, store.Filter{}, Options{SkipCounts: skip, Limit: 15, PerSession: 3, Snippet: 24}); err != nil {
					b.Fatal(err)
				}
			}
		})
	}
}
