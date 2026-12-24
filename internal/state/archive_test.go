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
	// While a sync runs, its health is what it saved. After it was killed, that is not true any more.
	if err := (Health{Outcome: "running"}).Save(dir); err != nil {
		t.Fatal(err)
	}
	if h := ReadHealth(dir); h.Outcome != "running" {
		t.Error(h)
	}
	if _, err := Acquire(dir); !errors.Is(err, ErrLocked) {
		t.Fatal("lost active lock", err)
	}
	l.Release()
	if h := ReadHealth(dir); h.Outcome != "interrupted" {
		t.Error(h)
	}
	l, err = Acquire(dir)
	if err != nil {
		t.Fatal(err)
	}
	defer l.Release()
	(Health{Outcome: "ok", Attempt: time.Now().Add(-48 * time.Hour).Format(time.RFC3339)}).Save(dir)
	if h := ReadHealth(dir); h.Outcome != "stale" {
		t.Error(h)
	}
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
