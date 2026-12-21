// Package store writes Parquet partitions and runs DuckDB queries over the store.
package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	duckdb "github.com/duckdb/duckdb-go/v2"
	"github.com/spa5k/agentlog/internal/trace"
)

// ParquetOptions are used for every file agentlog writes.
const ParquetOptions = "FORMAT parquet, COMPRESSION zstd, COMPRESSION_LEVEL 9, ROW_GROUP_SIZE 10000"

// Partition is one folder of the store.
type Partition struct{ Agent, Machine, Month string }

func (p Partition) Dir(root string) string {
	return filepath.Join(root, "agent="+p.Agent, "machine="+p.Machine, "month="+p.Month)
}

// Writer buffers rows in an in-memory DuckDB table and writes one Parquet file per
// partition on Flush.
type Writer struct {
	root   string
	runID  string
	db     *sql.DB
	conn   *sql.Conn
	app    *duckdb.Appender
	sizes  map[Partition]int
	total  int
	seq    int
	Rows   int64
	Files  []string
	closed bool
}

func NewWriter(root, runID string) (*Writer, error) {
	db, err := sql.Open("duckdb", "")
	if err != nil {
		return nil, err
	}
	w := &Writer{root: root, runID: runID, db: db, sizes: map[Partition]int{}}
	ctx := context.Background()
	if w.conn, err = db.Conn(ctx); err != nil {
		return nil, err
	}
	for _, q := range append(Limits(WriterLimits), "SET preserve_insertion_order=true", bufTable) {
		if _, err = w.conn.ExecContext(ctx, q); err != nil {
			w.Close()
			return nil, err
		}
	}
	if err := w.openAppender(); err != nil {
		return nil, err
	}
	return w, nil
}

const bufTable = "CREATE TABLE buf (month VARCHAR, " + trace.Columns + ")"

func (w *Writer) openAppender() error {
	return w.conn.Raw(func(c any) error {
		a, err := duckdb.NewAppenderFromConn(c.(driver.Conn), "", "buf")
		w.app = a
		return err
	})
}

// Add buffers one row for partition p.
func (w *Writer) Add(p Partition, r *trace.Row) error {
	vals := append([]driver.Value{p.Month}, toDriver(r.Values())...)
	if err := w.app.AppendRow(vals...); err != nil {
		return err
	}
	n := r.Size()
	w.sizes[p] += n
	w.total += n
	return nil
}

func toDriver(v []any) []driver.Value {
	out := make([]driver.Value, len(v))
	for i, x := range v {
		out[i] = x
	}
	return out
}

// Buffered is the approximate size of buffered rows.
func (w *Writer) Buffered() int { return w.total }

// Flush writes every buffered partition to its own new Parquet file.
func (w *Writer) Flush() error {
	if w.total == 0 {
		return nil
	}
	if err := w.app.Close(); err != nil {
		return err
	}
	ctx := context.Background()
	parts := make([]Partition, 0, len(w.sizes))
	for p := range w.sizes {
		parts = append(parts, p)
	}
	sort.Slice(parts, func(i, j int) bool { return fmt.Sprint(parts[i]) < fmt.Sprint(parts[j]) })
	for _, p := range parts {
		dir := p.Dir(w.root)
		if err := os.MkdirAll(dir, 0o755); err != nil {
			return err
		}
		w.seq++
		out := filepath.Join(dir, fmt.Sprintf("part-%s-%04d.parquet", w.runID, w.seq))
		tmp := out + ".tmp"
		cols := columnNames()
		q := fmt.Sprintf("COPY (SELECT %s FROM buf WHERE agent=%s AND machine=%s AND month=%s) TO %s (%s)",
			cols, Quote(p.Agent), Quote(p.Machine), Quote(p.Month), Quote(tmp), ParquetOptions)
		if _, err := w.conn.ExecContext(ctx, q); err != nil {
			return fmt.Errorf("write %s: %w", out, err)
		}
		if err := os.Rename(tmp, out); err != nil {
			return err
		}
		w.Files = append(w.Files, out)
	}
	var n int64
	if err := w.conn.QueryRowContext(ctx, "SELECT count(*) FROM buf").Scan(&n); err != nil {
		return err
	}
	w.Rows += n
	// Drop and recreate: DELETE keeps the table's memory, so it grew with every flush.
	if _, err := w.conn.ExecContext(ctx, "DROP TABLE buf"); err != nil {
		return err
	}
	if _, err := w.conn.ExecContext(ctx, bufTable); err != nil {
		return err
	}
	w.sizes, w.total = map[Partition]int{}, 0
	return w.openAppender()
}

func (w *Writer) Close() error {
	if w.closed {
		return nil
	}
	w.closed = true
	if w.app != nil {
		w.app.Close()
	}
	w.conn.Close()
	return w.db.Close()
}

func columnNames() string {
	var names []string
	for _, c := range strings.Split(trace.Columns, ",") {
		names = append(names, strings.Fields(c)[0])
	}
	return strings.Join(names, ", ")
}

// Quote returns a SQL string literal.
func Quote(s string) string { return "'" + strings.ReplaceAll(s, "'", "''") + "'" }

// Glob is the DuckDB glob for every Parquet file in the store, or for one machine.
func Glob(root, machine string) string {
	m := "*"
	if machine != "" {
		m = machine
	}
	return filepath.ToSlash(filepath.Join(root, "agent=*", "machine="+m, "month=*", "*.parquet"))
}

// HasFiles reports whether a glob matches any file.
func HasFiles(pattern string) bool {
	m, _ := filepath.Glob(filepath.FromSlash(pattern))
	return len(m) > 0
}

// OwnDirs are this machine's partition folders: machine=<id> and machine=<id>.<sandbox>.
func OwnDirs(root, machine string) []string {
	all, _ := filepath.Glob(filepath.Join(root, "agent=*", "machine=*", "month=*"))
	var out []string
	for _, d := range all {
		m := strings.TrimPrefix(filepath.Base(filepath.Dir(d)), "machine=")
		if IsOwn(m, machine) {
			out = append(out, d)
		}
	}
	sort.Strings(out)
	return out
}

// IsOwn reports whether partition machine m is written by this machine.
func IsOwn(m, machine string) bool { return m == machine || strings.HasPrefix(m, machine+".") }

// Compact merges each listed partition folder that holds more than one file into one file,
// dropping exact repeats (the same source line stored twice). It streams: duplicates are
// found from small columns (source, line, a hash of raw), and the rows are copied in file
// order, so memory does not grow with the size of a month.
func Compact(dirs []string, logf func(string, ...any)) error {
	db, err := sql.Open("duckdb", "")
	if err != nil {
		return err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	for _, q := range append(Limits(CompactLimits), "SET preserve_insertion_order=true") {
		if _, err := db.Exec(q); err != nil {
			return err
		}
	}
	for _, d := range dirs {
		parts, _ := filepath.Glob(filepath.Join(d, "*.parquet"))
		if len(parts) < 2 {
			continue
		}
		sort.Strings(parts)
		quoted := make([]string, len(parts))
		for i, p := range parts {
			quoted[i] = Quote(filepath.ToSlash(p))
		}
		src := fmt.Sprintf("read_parquet([%s], hive_partitioning=false, union_by_name=true, filename=true, file_row_number=true)",
			strings.Join(quoted, ", "))
		if _, err := db.Exec(`CREATE OR REPLACE TEMP TABLE dup AS
			SELECT fname, rn FROM (
				SELECT filename AS fname, file_row_number AS rn,
					row_number() OVER (PARTITION BY source, line_no, md5(raw) ORDER BY filename, file_row_number) AS k
				FROM ` + src + `
			) WHERE k > 1`); err != nil {
			return fmt.Errorf("compact %s: find repeats: %w", d, err)
		}
		var dups int64
		if err := db.QueryRow("SELECT count(*) FROM dup").Scan(&dups); err != nil {
			return err
		}
		now := time.Now().UTC()
		out := filepath.Join(d, fmt.Sprintf("compact-%s-%06d.parquet", now.Format("20060102T150405"), now.Nanosecond()/1000))
		tmp := out + ".tmp"
		body := fmt.Sprintf("SELECT %s FROM %s", columnNames(), src)
		if dups > 0 {
			body = fmt.Sprintf("SELECT %s FROM %s r ANTI JOIN dup ON r.filename = dup.fname AND r.file_row_number = dup.rn",
				prefixed("r.", columnNames()), src)
		}
		if _, err := db.Exec(fmt.Sprintf("COPY (%s) TO %s (%s)", body, Quote(tmp), ParquetOptions)); err != nil {
			os.Remove(tmp)
			return fmt.Errorf("compact %s: %w", d, err)
		}
		// Record the merged files before removing them: push and local copies delete only
		// files listed here, so a lost or moved store never deletes the remote copy.
		var names []string
		for _, p := range parts {
			names = append(names, filepath.Base(p))
		}
		if err := addSuperseded(d, names); err != nil {
			os.Remove(tmp)
			return err
		}
		if err := os.Rename(tmp, out); err != nil {
			return err
		}
		for _, p := range parts {
			if p != out {
				os.Remove(p)
			}
		}
		logf("compact: %s %d files -> 1 (%d repeats dropped)", d, len(parts), dups)
	}
	return nil
}

func prefixed(prefix, cols string) string {
	var out []string
	for _, c := range strings.Split(cols, ", ") {
		out = append(out, prefix+c)
	}
	return strings.Join(out, ", ")
}

// SupersededFile lists, per partition folder, the files compaction merged away.
const SupersededFile = ".superseded"

func addSuperseded(dir string, names []string) error {
	f, err := os.OpenFile(filepath.Join(dir, SupersededFile), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		return err
	}
	_, err = f.WriteString(strings.Join(names, "\n") + "\n")
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// Superseded reports whether compaction merged away the store file at rel
// (agent=…/machine=…/month=…/name.parquet, forward slashes) in the store at root.
type Superseded struct {
	root  string
	cache map[string]map[string]bool
}

func NewSuperseded(root string) *Superseded {
	return &Superseded{root: root, cache: map[string]map[string]bool{}}
}

func (s *Superseded) Has(rel string) bool {
	i := strings.LastIndexByte(rel, '/')
	if i < 0 {
		return false
	}
	dir, name := rel[:i], rel[i+1:]
	m, ok := s.cache[dir]
	if !ok {
		m = map[string]bool{}
		if b, err := os.ReadFile(filepath.Join(s.root, filepath.FromSlash(dir), SupersededFile)); err == nil {
			for _, l := range strings.Split(string(b), "\n") {
				if l = strings.TrimSpace(l); l != "" {
					m[l] = true
				}
			}
		}
		s.cache[dir] = m
	}
	return m[name]
}
