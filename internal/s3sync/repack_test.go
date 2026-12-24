package s3sync

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/happytoolin/agentlog/internal/localcopy"
	"github.com/happytoolin/agentlog/internal/store"
	"github.com/happytoolin/agentlog/internal/trace"
)

// A repacked file goes to the bucket, to another machine and to a local copy, and takes the place
// of the old one there. When it gets lost before that, the old one is the last copy and stays.
func TestRepackThenPush(t *testing.T) {
	for _, lost := range []bool{false, true} {
		f, c := setup(t)
		a, b, mirror := t.TempDir(), t.TempDir(), t.TempDir()
		w, err := store.NewWriter(a, "r")
		if err != nil {
			t.Fatal(err)
		}
		p := store.Partition{Agent: "claude", Machine: "a", Month: "2026-01"}
		if err := w.Add(p, &trace.Row{Agent: "claude", Machine: "a", SessionID: "s", Raw: "{}"}); err != nil {
			t.Fatal(err)
		}
		if err := w.Flush(); err != nil {
			t.Fatal(err)
		}
		w.Close()
		sync := func() {
			t.Helper()
			push(t, c, a, "a")
			pull(t, c, b, "b")
			if _, _, err := localcopy.Mirror(a, mirror, "a"); err != nil {
				t.Fatal(err)
			}
		}
		sync()
		old := files(t, a)
		if _, _, err := store.Repack([]string{p.Dir(a)}, t.Logf); err != nil {
			t.Fatal(err)
		}
		want := files(t, a)
		if want == old || want == "" {
			t.Fatalf("repack: %q to %q", old, want)
		}
		if lost {
			if err := os.Remove(filepath.Join(a, filepath.FromSlash(want))); err != nil {
				t.Fatal(err)
			}
			want = old
		}
		sync()
		if files(t, b) != want || files(t, mirror) != want || f.objects["p/"+want] == "" {
			t.Errorf("lost %v: want %q; the other machine has %q, the copy %q, the bucket %d objects", lost, want, files(t, b), files(t, mirror), len(f.objects))
		}
		if lost {
			if pull(t, c, a, "a"); files(t, a) != old {
				t.Errorf("not restored: %q", files(t, a))
			}
		}
	}
}

// The program stops after it wrote the list, but before the new file has its name.
func TestListWithoutItsFile(t *testing.T) {
	_, c := setup(t)
	a, b := t.TempDir(), t.TempDir()
	write(t, a, dirA+"part-1.parquet", "one")
	write(t, a, dirA+"part-2.parquet", "two")
	push(t, c, a, "a")
	pull(t, c, b, "b")
	have := files(t, b)
	write(t, a, dirA+store.SupersededFile, "part-1.parquet\npart-2.parquet\n>compact-1.parquet\n")
	push(t, c, a, "a")
	if pull(t, c, b, "b"); files(t, b) != have {
		t.Errorf("the other machine has %q, want %q", files(t, b), have)
	}
}
