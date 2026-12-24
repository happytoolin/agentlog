package main

import (
	"encoding/xml"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/happytoolin/agentlog/internal/config"
	"github.com/happytoolin/agentlog/internal/deletions"
	"github.com/happytoolin/agentlog/internal/store"
	"github.com/happytoolin/agentlog/internal/trace"
)

// The purged file gets lost, and pull brings back the one from before the purge. The rows of the
// deleted session must go again, although they were purged before.
func TestRestoredFilesArePurgedAgain(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("AGENTLOG_STATE", t.TempDir())
	c := config.Default()
	c.Machine, c.Store = "test", filepath.Join(home, "store")
	w, err := store.NewWriter(c.StoreDir(), "r")
	if err != nil {
		t.Fatal(err)
	}
	p := store.Partition{Agent: "claude", Machine: "test", Month: "2026-01"}
	for _, s := range []string{"kept", "deleted"} {
		if err := w.Add(p, &trace.Row{Agent: "claude", Machine: "test", SessionID: s, Source: s, Raw: "{}"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	only := func() string {
		fs, _ := filepath.Glob(filepath.Join(p.Dir(c.StoreDir()), "*.parquet"))
		if len(fs) != 1 {
			t.Fatalf("files: %v", fs)
		}
		return fs[0]
	}
	first := only()
	body, err := os.ReadFile(first)
	if err != nil {
		t.Fatal(err)
	}
	rel, _ := filepath.Rel(c.StoreDir(), first)
	key := filepath.ToSlash(rel)
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if strings.HasSuffix(r.URL.Path, key) {
			w.Write(body)
			return
		}
		type item struct {
			Key  string
			Size int
		}
		xml.NewEncoder(w).Encode(struct {
			XMLName  xml.Name `xml:"ListBucketResult"`
			Contents []item
		}{Contents: []item{{key, len(body)}}})
	}))
	defer srv.Close()
	c.S3 = config.S3{Enabled: true, Pull: true, Endpoint: srv.URL, Region: "auto", Bucket: "bucket", PathStyle: true, AccessKeyID: "id", SecretAccessKey: "secret"}

	at := time.Now().Add(-30 * 24 * time.Hour)
	if err := deletions.Append(c.StoreDir(), "test", []deletions.Entry{{Key: deletions.Key{Agent: "claude", Session: "deleted"}, At: at, Purge: at.Add(deletions.Grace)}}); err != nil {
		t.Fatal(err)
	}
	if err := doPurge(c); err != nil {
		t.Fatal(err)
	}
	if err := os.Remove(only()); err != nil {
		t.Fatal(err)
	}
	check := func(when string) {
		t.Helper()
		if err := doS3(t.Context(), c, false, true, true); err != nil {
			t.Fatal(err)
		}
		q, err := store.OpenAll(c.StoreDir())
		if err != nil {
			t.Fatal(err)
		}
		defer q.Close()
		res, err := q.Select(t.Context(), "SELECT string_agg(session_id, ' ' ORDER BY session_id) FROM t", 10, 0)
		if err != nil {
			t.Fatal(err)
		}
		if got := res.Rows[0][0]; got != "kept" {
			t.Errorf("%s: sessions %v", when, got)
		}
		if _, err := os.Stat(restoreMarker()); !os.IsNotExist(err) {
			t.Errorf("%s: still marked: %v", when, err)
		}
	}
	check("restored")
	// The program stops when the file is back, before it is purged. The next pull restores nothing.
	if err := os.Remove(only()); err != nil {
		t.Fatal(err)
	}
	if err := beforeRestore(); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(first, body, 0o600); err != nil {
		t.Fatal(err)
	}
	check("interrupted")
}
