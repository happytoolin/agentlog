package ingest

import (
	"bytes"
	"context"
	"crypto/sha256"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/happytoolin/agentlog/internal/sources"
	"github.com/happytoolin/agentlog/internal/state"
	"github.com/happytoolin/agentlog/internal/store"
	"github.com/klauspost/compress/zstd"
)

func TestFileFlushesMidFileWithMatchingState(t *testing.T) {
	dir := t.TempDir()
	home, root := filepath.Join(dir, "home"), filepath.Join(dir, "store")
	p := filepath.Join(home, ".claude", "projects", "x", "s1.jsonl")
	os.MkdirAll(filepath.Dir(p), 0o755)
	var b strings.Builder
	for i := 0; i < 50; i++ {
		fmt.Fprintf(&b, `{"type":"user","sessionId":"s1","timestamp":"2026-01-02T03:04:%02dZ","message":{"role":"user","content":"line %d %s"}}`+"\n", i, i, strings.Repeat("x", 200))
	}
	os.WriteFile(p, []byte(b.String()), 0o644)

	old := FlushBytes
	FlushBytes = 2000 // a few lines per flush
	defer func() { FlushBytes = old }()

	st, _ := state.Load(filepath.Join(dir, "state"))
	w, err := store.NewWriter(root, "t")
	if err != nil {
		t.Fatal(err)
	}
	f := sources.File{Agent: "claude", Machine: "m", Root: home, Path: p}
	flushes := 0
	flush := func() error {
		flushes++
		if err := w.Flush(); err != nil {
			return err
		}
		// The saved state must never be ahead of the rows written so far.
		if got := st.Files[f.Key()].Lines; got != w.Rows {
			return fmt.Errorf("state says %d lines, store has %d rows", got, w.Rows)
		}
		return st.Save()
	}
	n, err := File(w, st, f, flush)
	if err != nil {
		t.Fatal(err)
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	if n != 50 || flushes < 5 || st.Files[f.Key()].Lines != 50 || st.Files[f.Key()].Sig == nil {
		t.Fatalf("n=%d flushes=%d state=%+v", n, flushes, st.Files[f.Key()])
	}
	q, err := store.Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	r, err := q.Select(context.Background(), "SELECT count(*), count(DISTINCT line_no) FROM t", 1, 10)
	if err != nil || r.Rows[0][0].(int64) != 50 || r.Rows[0][1].(int64) != 50 {
		t.Fatalf("stored %v %v", r, err)
	}
}

func TestFileLeavesStateOnError(t *testing.T) {
	dir := t.TempDir()
	p := filepath.Join(dir, "s.jsonl")
	os.WriteFile(p, []byte("{\"a\":1}\n{\"a\":2}\n"), 0o644)
	st, _ := state.Load(filepath.Join(dir, "state"))
	w, err := store.NewWriter(filepath.Join(dir, "store"), "t")
	if err != nil {
		t.Fatal(err)
	}
	w.Close() // every Add now fails
	f := sources.File{Agent: "pi", Machine: "m", Root: dir, Path: p}
	if _, err := File(w, st, f, nil); err == nil {
		t.Fatal("expected an error from a closed writer")
	}
	if fs := st.Files[f.Key()]; fs != nil && (fs.Lines != 0 || fs.Offset != 0) {
		t.Fatalf("state advanced after a failed add: %+v", fs)
	}
}

func TestDamagedFileIsStoredOnce(t *testing.T) {
	home, c := setup(t, "codex")
	var b bytes.Buffer
	zw, _ := zstd.NewWriter(&b)
	for i := range 20000 {
		fmt.Fprintf(zw, "{\"n\":%d,\"x\":\"%x\"}\n", i, sha256.Sum256([]byte{byte(i), byte(i >> 8)}))
	}
	zw.Close()
	p := filepath.Join(home, ".codex", "archived_sessions", "rollout-a.jsonl.zst")
	os.MkdirAll(filepath.Dir(p), 0o755)
	os.WriteFile(p, b.Bytes()[:b.Len()*2/3], 0o644)
	first, err := Run(c)
	if err != nil || first.Rows == 0 || len(first.Skipped) != 1 {
		t.Fatal(first, err)
	}
	if again, err := Run(c); err != nil || again.Rows != 0 || len(again.Skipped) != 1 {
		t.Fatal(again, err)
	}
	os.WriteFile(p, b.Bytes(), 0o644) // it was only not complete yet
	if rest, err := Run(c); err != nil || first.Rows+rest.Rows != 20000 || len(rest.Skipped) != 0 {
		t.Fatal(first.Rows, rest, err)
	}
}
