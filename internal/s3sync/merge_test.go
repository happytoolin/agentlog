package s3sync

import (
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/happytoolin/agentlog/internal/localcopy"
	"github.com/happytoolin/agentlog/internal/store"
	"github.com/happytoolin/agentlog/internal/trace"
)

// parquet stores one row and returns the folder.
func parquet(t *testing.T, root, run, session string) string {
	t.Helper()
	w, err := store.NewWriter(root, run)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	p := store.Partition{Agent: "claude", Machine: "a", Month: "2026-01"}
	if err := w.Add(p, &trace.Row{Agent: "claude", Machine: "a", SessionID: session, Source: session, Raw: "{}"}); err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	return p.Dir(root)
}

func sessions(t *testing.T, root string) string {
	t.Helper()
	q, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	res, err := q.Select(t.Context(), "SELECT string_agg(session_id, ' ' ORDER BY session_id) FROM t", 10, 0)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprint(res.Rows[0][0])
}

// A merged file gets lost before a push, and then other files are merged. The new file does not
// have the rows of the lost one, so the old files must stay everywhere and come back.
func TestAnotherMergeDoesNotReplaceALostFile(t *testing.T) {
	_, c := setup(t)
	a, b, mirror := t.TempDir(), t.TempDir(), t.TempDir()
	dir := parquet(t, a, "r0", "s0")
	parquet(t, a, "r1", "s1")
	push(t, c, a, "a")
	pull(t, c, b, "b")
	localcopy.Mirror(a, mirror, "a")
	if err := store.Compact([]string{dir}, t.Logf); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(a, filepath.FromSlash(files(t, a)))); err != nil {
		t.Fatal(err)
	}
	parquet(t, a, "r2", "s2")
	parquet(t, a, "r3", "s3")
	if err := store.Compact([]string{dir}, t.Logf); err != nil {
		t.Fatal(err)
	}
	for i, place := range []string{"mirror", "other machine", "owner"} {
		root := []string{mirror, b, a}[i]
		switch place {
		case "mirror":
			if _, _, err := localcopy.Mirror(a, mirror, "a"); err != nil {
				t.Fatal(err)
			}
		case "other machine":
			push(t, c, a, "a")
			pull(t, c, b, "b")
		case "owner":
			pull(t, c, a, "a")
		}
		if got := sessions(t, root); got != "s0 s1 s2 s3" {
			t.Errorf("%s: sessions %s", place, got)
		}
	}
	// From here on it is a file like any other.
	if err := store.Compact([]string{dir}, t.Logf); err != nil {
		t.Fatal(err)
	}
	push(t, c, a, "a")
	pull(t, c, b, "b")
	if got := files(t, b); got != files(t, a) || sessions(t, b) != "s0 s1 s2 s3" {
		t.Errorf("after the next merge: %s with %s", got, sessions(t, b))
	}
}
