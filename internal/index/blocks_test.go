package index

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/happytoolin/agentlog/internal/store"
	"github.com/happytoolin/agentlog/internal/trace"
)

func addRows(t *testing.T, root, run, session string, texts []string) {
	t.Helper()
	w, err := store.NewWriter(root, run)
	if err != nil {
		t.Fatal(err)
	}
	defer w.Close()
	for i, text := range texts {
		ts := time.Date(2026, 1, 1, 0, 0, i, 0, time.UTC)
		r := trace.Row{Agent: "demo", Machine: "m", SessionID: session, Source: session + ".jsonl", LineNo: int64(i), TS: &ts, Role: "user", Type: "user", Text: text, Raw: "{}"}
		if err := w.Add(store.Partition{Agent: "demo", Machine: "m", Month: "2026-01"}, &r); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
}

// Texts of a removed file must leave the index, and the ones that shared a block with them
// must stay as they were.
func TestDroppedTextsLeaveTheirBlocks(t *testing.T) {
	root, dir := t.TempDir(), t.TempDir()
	var keep, gone []string
	for i := range 300 {
		keep = append(keep, fmt.Sprintf("kept%d %s", i, strings.Repeat("alpha ", i)))
		gone = append(gone, fmt.Sprintf("secret%d %s", i, strings.Repeat("omega ", i)))
	}
	addRows(t, root, "a", "keep-session", keep)
	keepFiles, _ := filepath.Glob(filepath.Join(root, "*", "*", "*", "*.parquet"))
	addRows(t, root, "b", "gone-session", append(gone, keep[:50]...))
	if _, err := Update(t.Context(), root, dir, false); err != nil {
		t.Fatal(err)
	}
	// Put texts of both sessions into one block, like a sync that finds new lines of both.
	db, err := open(Path(dir), forUpdate)
	if err != nil {
		t.Fatal(err)
	}
	var blocks int
	if err := db.QueryRow("SELECT count(*) FROM blocks").Scan(&blocks); err != nil || blocks < 2 {
		t.Fatalf("%d blocks, %v", blocks, err)
	}
	mixed := []string{keep[299], gone[299], keep[298]}
	var at []int
	var buf string
	for _, s := range mixed {
		at, buf = append(at, len(buf)), buf+strings.TrimSpace(s)
	}
	if _, err := db.Exec("INSERT INTO blocks(id, data) VALUES(9999, ?)", zip.EncodeAll([]byte(buf), nil)); err != nil {
		t.Fatal(err)
	}
	for i, s := range mixed {
		if res, err := db.Exec("UPDATE bodies SET block = 9999, at = ? WHERE hash = ?", at[i], hashText(strings.TrimSpace(s))); err != nil {
			t.Fatal(err)
		} else if n, _ := res.RowsAffected(); n != 1 {
			t.Fatalf("text %d is not in the index", i)
		}
	}
	db.Close()

	all, _ := filepath.Glob(filepath.Join(root, "*", "*", "*", "*.parquet"))
	for _, f := range all {
		if f != keepFiles[0] {
			os.Remove(f)
		}
	}
	if _, err := Update(t.Context(), root, dir, false); err != nil {
		t.Fatal(err)
	}
	if db, err = open(Path(dir), forReading); err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	rows, err := db.Query("SELECT x.body FROM docs d JOIN texts x ON x.id = d.text_id ORDER BY d.line")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	n := 0
	for ; rows.Next(); n++ {
		var s string
		if err := rows.Scan(&s); err != nil {
			t.Fatal(err)
		}
		if s != strings.TrimSpace(keep[n]) {
			t.Fatalf("text %d is %.40q", n, s)
		}
	}
	if n != len(keep) {
		t.Fatalf("%d texts, want %d", n, len(keep))
	}
	rows.Close()
	blobs, err := db.Query("SELECT data FROM blocks")
	if err != nil {
		t.Fatal(err)
	}
	defer blobs.Close()
	for blobs.Next() {
		var data []byte
		if err := blobs.Scan(&data); err != nil {
			t.Fatal(err)
		}
		if b, err := unzip.DecodeAll(data, nil); err != nil || strings.Contains(string(b), "omega") {
			t.Fatalf("a block still holds a dropped text (%v)", err)
		}
	}
	var hits int
	if err := db.QueryRow("SELECT count(*) FROM fts WHERE fts MATCH 'omega'").Scan(&hits); err != nil || hits != 0 {
		t.Fatalf("%d hits for a dropped text, %v", hits, err)
	}
	r := NewReader(dir, root)
	defer r.Close()
	res, err := r.Search(t.Context(), "kept299", store.Filter{}, Options{Limit: 5, Snippet: 10})
	if err != nil || len(res.Rows) != 1 || !strings.Contains(res.Rows[0][8].(string), "«kept299»") {
		t.Fatalf("search after the drop: %v, %v", res, err)
	}
}
