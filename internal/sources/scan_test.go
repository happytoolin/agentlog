package sources

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/happytoolin/agentlog/internal/state"
	"github.com/klauspost/compress/zstd"
)

func scanAll(t *testing.T, path string, st *state.File) []string {
	t.Helper()
	var out []string
	if err := Scan(path, st, func(l Line) error { out = append(out, string(l.Data)); return nil }); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestScanIncremental(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s.jsonl")
	os.WriteFile(p, []byte("a\n\nb\npartial"), 0o644)
	var st state.File
	if got := scanAll(t, p, &st); strings.Join(got, ",") != "a,b" || st.Lines != 2 {
		t.Fatalf("first read %v lines=%d", got, st.Lines)
	}
	f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString(" line\nc\n")
	f.Close()
	if got := scanAll(t, p, &st); strings.Join(got, ",") != "partial line,c" || st.Lines != 4 {
		t.Fatalf("second read %v lines=%d", got, st.Lines)
	}
	if got := scanAll(t, p, &st); len(got) != 0 {
		t.Fatalf("third read %v", got)
	}
}

// Cursor starts each line with the newline that ends the one before.
func TestScanLastLineWithoutNewline(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s.jsonl")
	os.WriteFile(p, []byte("{\"a\":1}\n{\"a\":2}"), 0o644)
	var st state.File
	for _, step := range []struct{ add, want string }{{"", `{"a":1},{"a":2}`}, {"", ""}, {"\n", ""}, {`{"a":`, ""}, {"3}", `{"a":3}`}, {"\n{\"a\":4}\n", `{"a":4}`}} {
		f, _ := os.OpenFile(p, os.O_APPEND|os.O_WRONLY, 0)
		f.WriteString(step.add)
		f.Close()
		if got := strings.Join(scanAll(t, p, &st), ","); got != step.want {
			t.Fatalf("after adding %q: %s, want %s", step.add, got, step.want)
		}
	}
	if st.Lines != 4 {
		t.Fatal(st.Lines)
	}
}

func TestScanRewrittenFile(t *testing.T) {
	p := filepath.Join(t.TempDir(), "s.jsonl")
	os.WriteFile(p, []byte("aaaa\nbbbb\n"), 0o644)
	var st state.File
	scanAll(t, p, &st)
	// Rewritten with different content and a line boundary that no longer matches.
	os.WriteFile(p, []byte("x\nyyyyyyyyyyy\nz\n"), 0o644)
	if got := scanAll(t, p, &st); strings.Join(got, ",") != "x,yyyyyyyyyyy,z" {
		t.Fatalf("after rewrite %v", got)
	}
	os.WriteFile(p, []byte("q\n"), 0o644) // shrank
	if got := scanAll(t, p, &st); strings.Join(got, ",") != "q" {
		t.Fatalf("after shrink %v", got)
	}
}

func TestScanZstAndArchiveSkip(t *testing.T) {
	dir := t.TempDir()
	live := filepath.Join(dir, "r.jsonl")
	os.WriteFile(live, []byte("1\n2\n"), 0o644)
	var st state.File
	scanAll(t, live, &st)
	var buf bytes.Buffer
	zw, _ := zstd.NewWriter(&buf)
	zw.Write([]byte("1\n2\n3\n4"))
	zw.Close()
	arch := filepath.Join(dir, "r.jsonl.zst")
	os.WriteFile(arch, buf.Bytes(), 0o644)
	if got := scanAll(t, arch, &st); strings.Join(got, ",") != "3,4" || st.Lines != 4 {
		t.Fatalf("archive read %v lines=%d", got, st.Lines)
	}
	if n, err := CountLines(arch); err != nil || n != 4 {
		t.Fatalf("CountLines = %d, %v", n, err)
	}
}
