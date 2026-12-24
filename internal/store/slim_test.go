package store

import (
	"bytes"
	"encoding/base64"
	"image"
	"image/color"
	"image/png"
	"math/rand/v2"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/happytoolin/agentlog/internal/slim"
	"github.com/happytoolin/agentlog/internal/trace"
)

func picture(t *testing.T, seed uint64) string {
	t.Helper()
	r := rand.New(rand.NewPCG(seed, 1))
	m := image.NewNRGBA(image.Rect(0, 0, 200, 150))
	for y := range 150 {
		for x := range 200 {
			m.SetNRGBA(x, y, color.NRGBA{uint8(60 + x/2 + r.IntN(8)), uint8(90 + y/2 + r.IntN(8)), uint8(seed*40%200) + uint8(r.IntN(8)), 255})
		}
	}
	var b bytes.Buffer
	if err := png.Encode(&b, m); err != nil {
		t.Fatal(err)
	}
	return base64.StdEncoding.EncodeToString(b.Bytes())
}

// signature returns something like the signature of a thinking block.
func signature(seed uint64) string {
	r := rand.New(rand.NewPCG(seed, 2))
	b := make([]byte, 600)
	for i := range b {
		b[i] = byte(r.IntN(256))
	}
	return base64.StdEncoding.EncodeToString(b)
}

func everything(t *testing.T) {
	t.Helper()
	slim.Configure(slim.Options{Encrypted: true, RequestLogs: true, Images: true})
	t.Cleanup(func() { slim.Configure(slim.Options{}) })
}

// transcript returns lines of every kind that is made smaller, and some that are not.
func transcript(t *testing.T) []trace.Row {
	ts := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	n := int64(7)
	image := `{"type":"user","message":{"content":[{"type":"image","source":{"type":"base64","media_type":"image/png","data":"` + picture(t, 1) + `"}}]}}`
	rows := []trace.Row{
		{Type: "user", Role: "user", Text: "look at this", Raw: image},
		{Type: "assistant", Role: "assistant", Text: "why", InputTokens: &n, Raw: `{"type":"assistant","message":{"content":[{"type":"thinking","thinking":"why","signature":"` + signature(1) + `"}]}}`},
		{Type: "api-request-blob", Role: "user", Text: "look at this again", Raw: image},
		{Raw: `{"no":"type"}`, Text: "plain"},
		{Type: "user", Raw: `not JSON`},
		{Type: "attachment", Raw: image},
	}
	for i := range rows {
		rows[i].SessionID, rows[i].Source, rows[i].LineNo, rows[i].TS = "s", "a.jsonl", int64(i+1), &ts
	}
	return rows
}

func stored(t *testing.T, root string) []string {
	return column(t, root, "SELECT line_no, type, role, input_tokens, ts, coalesce(text, '-'), md5(raw), strlen(raw) FROM t_raw ORDER BY line_no")
}

// Lines that are stored already get the same form as new ones.
func TestRewriteMakesLinesSmaller(t *testing.T) {
	p := Partition{"claude", "m", "2026-01"}
	old, fresh := t.TempDir(), t.TempDir()
	dir := addAll(t, old, "r1", p, transcript(t)...)
	before := stored(t, old)
	everything(t)
	addAll(t, fresh, "r1", p, transcript(t)...)

	if n, err := Rewrite([]string{dir}, false, t.Logf); err != nil || n != 1 {
		t.Fatalf("%d folders, %v", n, err)
	}
	got, want := stored(t, old), stored(t, fresh)
	if !slices.Equal(got, want) {
		t.Errorf("rewritten\n%s\nnew\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
	}
	for i, changed := range []bool{true, true, true, false, false, true} {
		if (got[i] != before[i]) != changed {
			t.Errorf("line %d: %s, was %s", i+1, got[i], before[i])
		}
	}
	if s := column(t, old, "SELECT coalesce(text, '-') || raw FROM t_raw WHERE line_no = 3"); !strings.HasPrefix(s[0], `-{"removed":"request log","type":"api-request-blob"`) {
		t.Errorf("request log: %.200s", s[0])
	}
	if s := column(t, old, "SELECT raw FROM t_raw WHERE line_no = 1"); !strings.Contains(s[0], `"media_type":"image/webp","data":"UklGR`) {
		t.Errorf("image: %.200s", s[0])
	}
	// Done is done, for both.
	for _, root := range []string{old, fresh} {
		if n, err := Rewrite([]string{p.Dir(root)}, false, t.Logf); err != nil || n != 0 {
			t.Errorf("again: %d folders, %v", n, err)
		}
	}
	// A line that is read once more is still a repeat, and the merged file is still marked.
	addAll(t, old, "r2", p, transcript(t)...)
	if err := Compact([]string{dir}, t.Logf); err != nil {
		t.Fatal(err)
	}
	if again := stored(t, old); !slices.Equal(again, want) {
		t.Errorf("after a second import: %d rows, want %d", len(again), len(want))
	}
	db, err := compactDB()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	files, _ := filepath.Glob(filepath.Join(dir, "*.parquet"))
	if mark, err := slimMark(db, files); err != nil || mark != slim.Active().Mark() {
		t.Errorf("mark %q, %v", mark, err)
	}
}
