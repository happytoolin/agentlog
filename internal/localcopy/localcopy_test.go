package localcopy

import (
	"os"
	"path/filepath"
	"testing"
)

func put(t *testing.T, root, rel, body string) {
	t.Helper()
	p := filepath.Join(root, filepath.FromSlash(rel))
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(p, []byte(body), 0o644); err != nil {
		t.Fatal(err)
	}
}

func exists(root, rel string) bool {
	_, err := os.Stat(filepath.Join(root, filepath.FromSlash(rel)))
	return err == nil
}

const (
	ownOld   = "agent=claude/machine=me/month=2026-01/part-a.parquet"
	ownNew   = "agent=claude/machine=me/month=2026-01/compact-b.parquet"
	ownLost  = "agent=claude/machine=me/month=2026-02/part-c.parquet"
	otherOld = "agent=claude/machine=other/month=2026-01/part-d.parquet"
	otherNew = "agent=claude/machine=other/month=2026-01/compact-e.parquet"
	gone     = "agent=claude/machine=gone/month=2026-01/part-f.parquet"
)

func TestMirrorDeletesOnlyObsoleteFiles(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	for _, rel := range []string{ownOld, ownLost, otherOld, gone} {
		put(t, dst, rel, "old")
	}
	put(t, src, ownNew, "new")
	put(t, src, "agent=claude/machine=me/month=2026-01/.superseded", "part-a.parquet\n")
	put(t, src, otherNew, "new")
	copied, removed, err := Mirror(src, dst, "me")
	if err != nil {
		t.Fatal(err)
	}
	if copied != 2 || removed != 2 {
		t.Errorf("copied %d removed %d, want 2 and 2", copied, removed)
	}
	for rel, want := range map[string]bool{
		ownOld: false, ownNew: true, // merged by compaction
		ownLost:  true, // missing from src but never merged: keep
		otherOld: false, otherNew: true,
		gone: true, // a machine src knows nothing about: keep
	} {
		if exists(dst, rel) != want {
			t.Errorf("%s exists=%v, want %v", rel, !want, want)
		}
	}
}

func TestMirrorEmptySourceKeepsBackup(t *testing.T) {
	src, dst := t.TempDir(), t.TempDir()
	put(t, dst, ownOld, "x")
	put(t, dst, otherOld, "x")
	if _, removed, err := Mirror(filepath.Join(src, "missing"), dst, "me"); err != nil || removed != 0 {
		t.Fatalf("removed %d, err %v", removed, err)
	}
}
