package store

import (
	"fmt"
	"math/rand/v2"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/happytoolin/agentlog/internal/trace"
)

// noise is text that zstd cannot make much smaller, like a base64 image.
func noise(r *rand.Rand, n int) string {
	const chars = "ABCDEFGHIJKLMNOPQRSTUVWXYZ" + "abcdefghijklmnopqrstuvwxyz" + "0123456789+/"
	b := make([]byte, n)
	for i := range b {
		b[i] = chars[r.IntN(len(chars))]
	}
	return string(b)
}

func TestRepackPutsRepeatsTogether(t *testing.T) {
	root := t.TempDir()
	r := rand.New(rand.NewPCG(1, 2))
	images := make([]string, 40)
	for i := range images {
		images[i] = noise(r, 300<<10)
	}
	w, err := NewWriter(root, "r1")
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	line, at := int64(0), time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	add := func(raw string, timed bool) {
		row := &trace.Row{Agent: "claude", Machine: "m", SessionID: "s", Type: "user", Source: "a.jsonl", LineNo: line, Raw: raw}
		if ts := at.Add(time.Duration(line) * time.Second); timed {
			row.TS = &ts
		}
		line++
		if err := w.Add(Partition{"claude", "m", "2026-01"}, row); err != nil {
			t.Fatal(err)
		}
	}
	// Four sessions with the same 12 MB of images: too far apart for zstd.
	for s := range 4 {
		for i, img := range images {
			add(fmt.Sprintf(`{"session":%d,"image":"%s"}`, s, img), true)
			add(fmt.Sprintf(`{"session":%d,"title":"title %d"}`, s, i), false)
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	dir := Partition{"claude", "m", "2026-01"}.Dir(root)
	rows := func() []string {
		q, err := Open(root)
		if err != nil {
			t.Fatal(err)
		}
		defer q.Close()
		res, err := q.Select(t.Context(), "SELECT line_no, ts, raw FROM t_raw ORDER BY line_no", 1000, 0)
		if err != nil {
			t.Fatal(err)
		}
		var out []string
		for _, r := range res.Rows {
			out = append(out, fmt.Sprint(r...))
		}
		return out
	}
	want := rows()
	before, after, err := Repack([]string{dir}, t.Logf)
	if err != nil {
		t.Fatal(err)
	}
	if after > before*2/5 {
		t.Errorf("%d bytes, from %d: the repeats still take space", after, before)
	}
	if got := rows(); !slices.Equal(got, want) {
		t.Error("the rows changed")
	}
	// Titles have no time, so the last one in the file counts. They must keep their order.
	db, err := compactDB()
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	files, _ := filepath.Glob(filepath.Join(dir, "*.parquet"))
	if len(files) != 1 {
		t.Fatalf("want one file, have %v", files)
	}
	var sorted bool
	if err := db.QueryRow(`SELECT bool_and(line_no > before) FROM (SELECT line_no, lag(line_no, 1, -1) OVER (ORDER BY file_row_number) AS before
		FROM read_parquet(` + Quote(filepath.ToSlash(files[0])) + `, file_row_number=true) WHERE ts IS NULL)`).Scan(&sorted); err != nil {
		t.Fatal(err)
	}
	if !sorted {
		t.Error("rows without a time changed their order")
	}
	if b, _, err := Repack([]string{dir}, t.Logf); err != nil || b != 0 {
		t.Errorf("repacked a second time: %d bytes, %v", b, err)
	}
	sup, err := os.ReadFile(filepath.Join(dir, SupersededFile))
	if err != nil || strings.Count(string(sup), "\n") != 2 {
		t.Errorf("superseded files: %q, %v", sup, err)
	}
}

func TestRepackKeepsTheOrderOfCursor(t *testing.T) {
	root := t.TempDir()
	r := rand.New(rand.NewPCG(3, 4))
	images := []string{noise(r, 40<<10), noise(r, 40<<10)}
	w, err := NewWriter(root, "r1")
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	for i := range 20 {
		if err := w.Add(Partition{"cursor", "m", "2026-01"}, &trace.Row{Agent: "cursor", Machine: "m", SessionID: "s", Source: "a", LineNo: int64(i),
			Raw: `{"image":"` + images[i%2] + `"}`}); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	dir := Partition{"cursor", "m", "2026-01"}.Dir(root)
	if _, _, err := Repack([]string{dir}, t.Logf); err != nil {
		t.Fatal(err)
	}
	q, err := Open(root)
	if err != nil {
		t.Fatal(err)
	}
	defer q.Close()
	files, _ := filepath.Glob(filepath.Join(dir, "*.parquet"))
	res, err := q.Select(t.Context(), "SELECT list(line_no ORDER BY file_row_number)::VARCHAR = list(line_no ORDER BY line_no)::VARCHAR FROM read_parquet("+
		Quote(filepath.ToSlash(files[0]))+", file_row_number=true)", 1, 0)
	if err != nil || res.Rows[0][0] != true {
		t.Fatalf("the order changed: %v, %v", res, err)
	}
}

func TestOrder(t *testing.T) {
	id := func(names string) (s string) {
		for _, n := range names {
			s += fmt.Sprintf("%016x%08x", n, 2000)
		}
		return s
	}
	for _, c := range []struct {
		rows []string
		want []int32
	}{
		{[]string{"", "", ""}, []int32{0, 1, 2}},
		{[]string{"a", "b", "a", "b"}, []int32{0, 2, 1, 3}},
		{[]string{"a", "", "a", "", "a"}, []int32{0, 2, 4, 1, 3}},
		{[]string{"a", "b", "ab", "xy", "abc", "c"}, []int32{0, 1, 2, 4, 5, 3}}, // a tie goes after the later row
		{[]string{"aa"}, []int32{0}},
	} {
		var o order
		for _, r := range c.rows {
			o.add(id(r), 5000, true)
		}
		if got := o.rows(); !slices.Equal(got, c.want) {
			t.Errorf("%q: got %v, want %v", c.rows, got, c.want)
		}
	}
}

func TestLongStrings(t *testing.T) {
	long := strings.Repeat("x", minRepeat)
	for _, c := range []struct {
		in   string
		want []string
	}{
		{`{"a":"` + long + `","b":"short"}`, []string{long}},
		{`{"a":"\"` + long + `\\","` + long + `":1}`, []string{`\"` + long + `\\`, long}},
		{`{"a":"` + long, nil}, // a line that was cut off
		{``, nil},
	} {
		var got []string
		longStrings(c.in, func(s string) { got = append(got, s) })
		if !slices.Equal(got, c.want) {
			t.Errorf("%.40q: got %d strings, want %d", c.in, len(got), len(c.want))
		}
	}
}
