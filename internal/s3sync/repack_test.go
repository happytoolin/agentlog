package s3sync

import (
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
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
// have the rows of the lost one, so the old file must stay everywhere and come back.
func TestAnotherMergeDoesNotReplaceALostFile(t *testing.T) {
	_, c := setup(t)
	a, b, mirror := t.TempDir(), t.TempDir(), t.TempDir()
	dir := parquet(t, a, "r1", "s1")
	push(t, c, a, "a")
	pull(t, c, b, "b")
	localcopy.Mirror(a, mirror, "a")
	if _, _, err := store.Repack([]string{dir}, t.Logf); err != nil {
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
		if got := sessions(t, root); got != "s1 s2 s3" {
			t.Errorf("%s: sessions %s", place, got)
		}
	}
	// From here on it is a file like any other.
	if err := store.Compact([]string{dir}, t.Logf); err != nil {
		t.Fatal(err)
	}
	push(t, c, a, "a")
	pull(t, c, b, "b")
	if got := files(t, b); got != files(t, a) || sessions(t, b) != "s1 s2 s3" {
		t.Errorf("after the next merge: %s with %s", got, sessions(t, b))
	}
}

// Versions up to 0.0.3 wrote the list before the new file, so a list can name all there is.
func TestListWithoutItsFile(t *testing.T) {
	_, c := setup(t)
	a, b := t.TempDir(), t.TempDir()
	write(t, a, dirA+"part-1.parquet", "one")
	write(t, a, dirA+"part-2.parquet", "two")
	push(t, c, a, "a")
	pull(t, c, b, "b")
	have := files(t, b)
	write(t, a, dirA+store.SupersededFile, "part-1.parquet\npart-2.parquet\n")
	push(t, c, a, "a")
	if pull(t, c, b, "b"); files(t, b) != have {
		t.Errorf("the other machine has %q, want %q", files(t, b), have)
	}
}

// Between the two listings of a pull, the owner merges once more.
func TestPullSeesAMergeInBetween(t *testing.T) {
	f, c := setup(t)
	f.objects["p/"+dirA+"part-1.parquet"] = "one"
	f.objects["p/"+dirA+"compact-1.parquet"] = "new"
	f.objects["p/"+dirA+store.SupersededFile] = "part-1.parquet\n"
	read := 0
	f.hook = func(_ http.ResponseWriter, method, key string) bool {
		if f.mu.Lock(); method == "GET" && strings.HasSuffix(key, store.SupersededFile) {
			read++
		} else if method == "GET" && key == "" && read == 1 {
			f.objects["p/"+dirA+"compact-2.parquet"] = "newer"
			f.objects["p/"+dirA+store.SupersededFile] = "part-1.parquet\ncompact-1.parquet\n"
		}
		f.mu.Unlock()
		return false
	}
	b := t.TempDir()
	if pull(t, c, b, "b"); files(t, b) != dirA+"compact-2.parquet" {
		t.Errorf("have %q", files(t, b))
	}
}

// The list names every file, because an older version stopped before its new file had a name. One
// of them was replaced before: a machine that has the newer one must not get the older one back.
func TestUnclearListBringsNothingBack(t *testing.T) {
	f, c := setup(t)
	b := t.TempDir()
	f.objects["p/"+dirA+"part-1.parquet"] = "with a secret"
	f.objects["p/"+dirA+"compact-1.parquet"] = "redacted"
	f.objects["p/"+dirA+store.SupersededFile] = "part-1.parquet\n"
	if pull(t, c, b, "b"); files(t, b) != dirA+"compact-1.parquet" {
		t.Fatalf("have %q", files(t, b))
	}
	f.objects["p/"+dirA+store.SupersededFile] += "compact-1.parquet\n"
	if pull(t, c, b, "b"); files(t, b) != dirA+"compact-1.parquet" {
		t.Errorf("have %q", files(t, b))
	}
	f.objects["p/"+dirA+"compact-2.parquet"] = "merged again"
	if pull(t, c, b, "b"); files(t, b) != dirA+"compact-2.parquet" {
		t.Errorf("after the merge: %q", files(t, b))
	}
}

// The same, when the older file is the only one left in the bucket.
func TestUnclearListWithOneFile(t *testing.T) {
	f, c := setup(t)
	f.objects["p/"+dirA+"part-1.parquet"] = "with a secret"
	f.objects["p/"+dirA+store.SupersededFile] = "part-1.parquet\ncompact-1.parquet\n"
	b, fresh, owner := t.TempDir(), t.TempDir(), t.TempDir()
	write(t, b, dirA+"compact-1.parquet", "redacted")
	if st := pull(t, c, b, "b"); files(t, b) != dirA+"compact-1.parquet" || st.Unclear != 1 {
		t.Errorf("have %q, %+v", files(t, b), st)
	}
	write(t, b, dirA+"part-1.parquet", "with a secret") // both are here, from an earlier mix-up
	if st := pull(t, c, b, "b"); st.Deleted != 0 || st.Unclear != 1 {
		t.Errorf("have %q, %+v", files(t, b), st)
	}
	if st := pull(t, c, fresh, "c"); files(t, fresh) != "" || st.Unclear != 1 {
		t.Errorf("a new machine has %q, %+v", files(t, fresh), st)
	}
	// Its owner lost the store, and this is the last copy.
	if st := pull(t, c, owner, "a"); files(t, owner) != dirA+"part-1.parquet" || st.Restored != 1 {
		t.Errorf("the owner has %q, %+v", files(t, owner), st)
	}
	// With two, one may be the redacted copy of the other. They stay in the bucket.
	f.objects["p/"+dirA+"compact-1.parquet"] = "redacted"
	owner = t.TempDir()
	if st := pull(t, c, owner, "a"); files(t, owner) != "" || st.Restored != 0 || st.Unclear != 1 {
		t.Errorf("the owner has %q, %+v", files(t, owner), st)
	}
	if st := push(t, c, owner, "a"); st.Deleted != 0 {
		t.Errorf("push: %+v", st)
	}
}

// An older version stopped while it replaced the only file of a folder. That file is still the
// newest, so machines that have older ones must get it.
func TestLastFileOfAnUnfinishedMerge(t *testing.T) {
	f, c := setup(t)
	b, fresh := t.TempDir(), t.TempDir()
	write(t, b, dirA+"part-1.parquet", "first")
	f.objects["p/"+dirA+"compact-1.parquet"] = "first and second"
	f.objects["p/"+dirA+store.SupersededFile] = "part-1.parquet\npart-2.parquet\ncompact-1.parquet\n"
	for range 2 {
		for _, root := range []string{b, fresh} {
			if pull(t, c, root, "b"); files(t, root) != dirA+"compact-1.parquet" {
				t.Errorf("have %q", files(t, root))
			}
		}
	}
}

// The new file is gone from the bucket in the second listing of a pull. The first one has shown
// that it replaced the old file, which must not come back.
func TestNewFileVanishesDuringPull(t *testing.T) {
	f, c := setup(t)
	b := t.TempDir()
	f.objects["p/"+dirA+"part-1.parquet"] = "with a secret"
	f.objects["p/"+dirA+"compact-1.parquet"] = "redacted"
	f.objects["p/"+dirA+store.SupersededFile] = "part-1.parquet\n"
	pull(t, c, b, "b")
	f.hook = func(_ http.ResponseWriter, method, key string) bool {
		if method == "GET" && strings.HasSuffix(key, store.SupersededFile) {
			f.mu.Lock()
			delete(f.objects, "p/"+dirA+"compact-1.parquet")
			f.mu.Unlock()
		}
		return false
	}
	if pull(t, c, b, "b"); files(t, b) != dirA+"compact-1.parquet" {
		t.Errorf("have %q", files(t, b))
	}
}
