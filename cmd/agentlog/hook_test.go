package main

import (
	"testing"

	"github.com/happytoolin/agentlog/internal/config"
	"github.com/happytoolin/agentlog/internal/state"
)

func TestSyncGoesAgainForALateRun(t *testing.T) {
	t.Setenv("AGENTLOG_STATE", t.TempDir())
	runs := 0
	err := syncLocked(func() error {
		if runs++; runs == 1 { // a hook starts a sync while this one runs
			return syncLocked(func() error { t.Error("two syncs at once"); return nil })
		}
		return nil
	})
	if err != nil || runs != 2 {
		t.Fatal(runs, err)
	}
	if err := syncLocked(func() error { runs++; return nil }); err != nil || runs != 3 {
		t.Fatal("the note was not removed", runs, err)
	}
	if l, err := state.Acquire(config.StateDir()); err != nil {
		t.Fatal(err)
	} else {
		l.Release()
	}
}
