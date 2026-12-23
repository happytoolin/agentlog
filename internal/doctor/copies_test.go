package doctor

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/happytoolin/agentlog/internal/config"
	"github.com/happytoolin/agentlog/internal/localcopy"
)

func TestSameSizeDamage(t *testing.T) {
	c := config.Default()
	c.Store = t.TempDir()
	c.Machine = "me"
	dst := t.TempDir()
	c.Local.CopyTo = []string{dst}
	key := filepath.FromSlash("agent=claude/machine=me/month=2026-01/part-1.parquet")
	if err := os.MkdirAll(filepath.Dir(filepath.Join(c.Store, key)), 0700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(c.Store, key), []byte("good"), 0600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := localcopy.Mirror(c.Store, dst, c.Machine); err != nil {
		t.Fatal(err)
	}
	if err := CheckCopies(t.Context(), c); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dst, key), []byte("oops"), 0600); err != nil {
		t.Fatal(err)
	}
	if CheckCopies(t.Context(), c) == nil {
		t.Fatal("missed damage")
	}
}
