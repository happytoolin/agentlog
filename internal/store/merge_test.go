package store

import (
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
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
	p, root := Partition{"claude", "m", "2026-01"}, t.TempDir()
	dir := addAll(t, root, "r1", p, link("s1"), link("s2"))
	addAll(t, root, "r2", p, link("s2"), link("s3")) // s2 is stored twice
	if err := Compact([]string{dir}, t.Logf); err != nil {
		t.Fatal(err)
	}
	if got := column(t, root, "SELECT session_id FROM t ORDER BY 1"); !slices.Equal(got, []string{"s1", "s2", "s3"}) {
		t.Errorf("sessions %v", got)
	}
}

// Merging a month again for one late line would upload all of it again.
func TestWorthMerging(t *testing.T) {
	for files, want := range map[string]bool{"1000": false, "1000 10 20": false, "1000 60 60": true, "10 10": true} {
		dir := t.TempDir()
		for i, size := range strings.Fields(files) {
			n, _ := strconv.Atoi(size)
			os.WriteFile(filepath.Join(dir, fmt.Sprint(i, ".parquet")), make([]byte, n), 0o600)
		}
		if WorthMerging(dir) != want {
			t.Errorf("%s: want %v", files, want)
		}
	}
}
