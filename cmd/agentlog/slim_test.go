package main

import (
	"context"
	"encoding/base64"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/happytoolin/agentlog/internal/config"
	"github.com/happytoolin/agentlog/internal/ingest"
	"github.com/happytoolin/agentlog/internal/slim"
	"github.com/happytoolin/agentlog/internal/store"
)

// Switching a setting on in the config changes what is stored with the next sync, once.
func TestSyncMakesTheStoreSmallerOnce(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("AGENTLOG_CONFIG", filepath.Join(home, "config.toml"))
	t.Setenv("AGENTLOG_STATE", t.TempDir())
	t.Cleanup(func() { slim.Configure(slim.Options{}) })
	dir := filepath.Join(home, ".claude", "projects", "demo")
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	line := func(file, text string) {
		t.Helper()
		r := rand.New(rand.NewPCG(uint64(len(file)), uint64(file[0])))
		b := make([]byte, 300)
		for i := range b {
			b[i] = byte(r.IntN(256))
		}
		if err := os.WriteFile(filepath.Join(dir, file+".jsonl"), []byte(`{"sessionId":"`+file+`","type":"assistant","timestamp":"2026-01-02T03:04:05Z","message":{"role":"assistant","content":[{"type":"thinking","thinking":"`+text+`","signature":"`+base64.StdEncoding.EncodeToString(b)+"\"}]}}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	step := func(name string, s config.Slim, want string) string {
		t.Helper()
		c := config.Default()
		c.Machine, c.Store, c.Sources, c.Slim = "test", filepath.Join(home, "store"), []string{"claude"}, s
		if err := c.Save(); err != nil {
			t.Fatal(err)
		}
		c, err := config.Load() // sets the rules for this process
		if err != nil {
			t.Fatal(err)
		}
		if err := syncLocked(func() error { return runSync(context.Background(), c, true) }); err != nil {
			t.Fatal(err)
		}
		q, err := store.Open(c.StoreDir())
		if err != nil {
			t.Fatal(err)
		}
		defer q.Close()
		res, err := q.Select(t.Context(), "SELECT string_agg(text || CASE WHEN contains(raw, '[REMOVED:encrypted 400 ') THEN ' small' ELSE ' full' END, ', ' ORDER BY session_id) FROM t_raw", 10, 0)
		if err != nil {
			t.Fatal(err)
		}
		if got := res.Rows[0][0]; got != want {
			t.Errorf("%s: %v, want %s", name, got, want)
		}
		files, _ := filepath.Glob(filepath.Join(c.StoreDir(), "*", "*", "*", "*.parquet"))
		return strings.Join(files, " ")
	}
	on := config.Slim{DropEncrypted: true}
	line("one", "first")
	step("off", config.Slim{}, "first full")
	done := step("on", on, "first small")
	if again := step("still on", on, "first small"); again != done {
		t.Errorf("rewritten again: %s, was %s", again, done)
	}
	line("two", "second")
	step("a new line", on, "first small, second small")
	// Lines that are written while the setting is off are covered when it is on again.
	line("zero", "third")
	step("off again", config.Slim{}, "first small, second small, third full")
	step("on again", on, "first small, second small, third small")
	c := config.Default()
	c.Machine, c.Store, c.Sources = "test", filepath.Join(home, "store"), []string{"claude"}
	slim.Configure(slim.Options{})
	line("zzz", "fourth")
	if err := locked(func() error { // like agentlog ingest, which does not rewrite
		if err := beginWrite(c); err != nil {
			return err
		}
		_, err := ingest.Run(c, nil)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	step("on after an ingest with it off", on, "first small, second small, third small, fourth small")
}
