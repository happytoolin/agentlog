package deletions

import (
	"testing"
	"time"
)

func TestLoadMergesMachines(t *testing.T) {
	root, now := t.TempDir(), time.Now().UTC()
	k := func(s string) Key { return Key{"claude", s} }
	add := func(machine string, e Entry) {
		t.Helper()
		if err := Append(root, machine, []Entry{e}); err != nil {
			t.Fatal(err)
		}
	}
	h := time.Hour
	add("a", Entry{Key: k("kept-deleted"), At: now.Add(-h), Purge: now.Add(h)})
	add("a", Entry{Key: k("restored-on-b"), At: now.Add(-h), Purge: now.Add(h)})
	add("b", Entry{Key: k("restored-on-b"), At: now, Restored: true})
	add("a", Entry{Key: k("too-late"), At: now.Add(-3 * h), Purge: now.Add(-2 * h)})
	add("b", Entry{Key: k("too-late"), At: now.Add(-h), Restored: true})
	add("a", Entry{Key: k("again"), At: now.Add(-3 * h), Purge: now.Add(h)})
	add("b", Entry{Key: k("again"), At: now.Add(-2 * h), Restored: true})
	add("a", Entry{Key: k("again"), At: now.Add(-h), Purge: now.Add(h)})
	if err := AppendRaw(root, "a", []byte(`{"agent":"claude","sess`)); err != nil { // cut off by a crash
		t.Fatal(err)
	}
	add("a", Entry{Key: k("after the cut-off line"), At: now, Purge: now.Add(h)})
	s, err := Load(root)
	if err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]bool{"kept-deleted": true, "restored-on-b": false, "too-late": true, "again": true, "after the cut-off line": true} {
		if _, got := s[k(id)]; got != want {
			t.Errorf("%s deleted = %v, want %v", id, got, want)
		}
	}
	if due := s.Due(now); len(due) != 1 {
		t.Errorf("due = %v, want only too-late", due)
	}
	if err := Append(root, "a", []Entry{{Key: Key{"claude", ""}}}); err == nil {
		t.Error("an empty session id must be refused")
	}
}
