package main

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/happytoolin/agentlog/internal/config"
	"github.com/happytoolin/agentlog/internal/state"
)

func TestPartialRecovery(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("AGENTLOG_CONFIG", filepath.Join(home, "config.toml"))
	t.Setenv("AGENTLOG_STATE", t.TempDir())
	c := config.Default()
	c.Machine = "test"
	c.Sources = []string{"claude"}
	c.RootDirs = []string{filepath.Join(home, "missing")}
	if err := c.Save(); err != nil {
		t.Fatal(err)
	}
	dir := filepath.Join(home, ".claude", "projects", "demo")
	if err := os.MkdirAll(dir, 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "test.jsonl"), []byte("{\"sessionId\":\"session1\",\"type\":\"user\",\"message\":{\"role\":\"user\",\"content\":\"hello\"}}\n"), 0600); err != nil {
		t.Fatal(err)
	}
	sync := func() error { return syncLocked(func() error { return runSync(context.Background(), c, true) }) }
	if err := sync(); !errors.Is(err, errPartial) {
		t.Fatal(err)
	}
	if h := state.ReadHealth(config.StateDir()); h.Skipped != 1 || h.Outcome != "partial" || h.Indexed == "" {
		t.Fatal(h)
	}
	if err := os.Mkdir(c.RootDirs[0], 0700); err != nil {
		t.Fatal(err)
	}
	if err := sync(); err != nil {
		t.Fatal(err)
	}
	if h := state.ReadHealth(config.StateDir()); h.Skipped != 0 || h.Outcome != "ok" {
		t.Fatal(h)
	}
	// A sync that was killed right after its start: what was indexed stays searchable.
	if err := beginWrite(c); err != nil {
		t.Fatal(err)
	}
	if r := reader(); r == nil {
		t.Fatal("no search during a sync")
	} else {
		r.Close()
	}
	if err := cmdInit(context.Background(), []string{"--store", t.TempDir()}); err == nil {
		t.Fatal("changed store")
	}
	off := false
	c.Search.Index = &off
	if err := c.Save(); err != nil {
		t.Fatal(err)
	}
	if err := sync(); err != nil {
		t.Fatal(err)
	}
	if reader() != nil {
		t.Fatal("disabled index still readable")
	}
}
