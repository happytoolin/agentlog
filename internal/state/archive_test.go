package state

import (
	"errors"
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestArchiveAndLock(t *testing.T) {
	dir, root := t.TempDir(), t.TempDir()
	l, err := Acquire(dir)
	if err != nil {
		t.Fatal(err)
	}
	old := time.Now().Add(-24 * time.Hour)
	if err := os.Chtimes(filepath.Join(dir, "writer.lock"), old, old); err != nil {
		t.Fatal(err)
	}
	if _, err := Acquire(dir); !errors.Is(err, ErrLocked) {
		t.Fatal("lost active lock", err)
	}
	l.Release()
	l, err = Acquire(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	for range 2 {
		if err := Bind(dir, root, "laptop"); err != nil {
			t.Fatal(err)
		}
	}
	if Bind(dir, t.TempDir(), "laptop") == nil || Bind(dir, root, "desktop") == nil {
		t.Fatal("accepted a different store or machine")
	}
	if err := os.Remove(filepath.Join(root, ".agentlog-id")); err != nil {
		t.Fatal(err)
	}
	if Bind(dir, root, "laptop") == nil {
		t.Fatal("accepted missing identity")
	}
}
