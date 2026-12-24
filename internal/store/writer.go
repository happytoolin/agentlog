// Package store writes Parquet partitions and runs DuckDB queries over the store.
package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"time"

	duckdb "github.com/duckdb/duckdb-go/v2"
	"github.com/happytoolin/agentlog/internal/deletions"
	"github.com/happytoolin/agentlog/internal/redact"
	"github.com/happytoolin/agentlog/internal/trace"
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
	purged deletions.Set
	total  int
	seq    int
	Rows   int64
	Files  []string
	closed bool
}

func NewWriter(root, runID string) (*Writer, error) {
	del, err := deletions.Load(root)
	if err != nil {
		return nil, err
	}
	db, err := sql.Open("duckdb", "")
	if err != nil {
		return nil, err
	}
	// Two runs in the same second must not write the same file name.
	runID += fmt.Sprintf("-%06d", time.Now().Nanosecond()/1000)
	w := &Writer{root: root, runID: runID, db: db, sizes: map[Partition]int{}, purged: del.Due(time.Now())}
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

// Stable session IDs and source references are used by offsets, deletes and links.
// Display metadata follows the same policy as transcript text.
var protected = []string{"text", "raw", "cwd", "git_branch", "model", "tool"}

// Add applies redaction to a new event. Importers can supply already filtered raw JSON.
func (w *Writer) Add(p Partition, r *trace.Row) error            { return w.add(p, r, false) }
func (w *Writer) AddFilteredRaw(p Partition, r *trace.Row) error { return w.add(p, r, true) }
func (w *Writer) add(p Partition, r *trace.Row, filtered bool) error {
	if _, ok := w.purged[deletions.Key{Agent: r.Agent, Session: r.SessionID}]; ok {
		return nil
	}
	for _, field := range []*string{&r.Text, &r.Raw, &r.Cwd, &r.GitBranch, &r.Model, &r.Tool} {
		if filtered && field == &r.Raw {
			continue
		}
		if *field == "" {
			continue
		}
		v, err := redact.Full(*field)
		if err != nil {
			return err
		}
		*field = v
	}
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
		if err := os.MkdirAll(dir, 0o700); err != nil {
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
		if err := publish(tmp, out); err != nil {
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
	db, err := compactDB()
	if err != nil {
		return err
	}
	defer db.Close()
	for _, d := range dirs {
		parts, _ := filepath.Glob(filepath.Join(d, "*.parquet"))
		if len(parts) < 2 {
			continue
		}
		dups, err := mergeDir(db, d, parts, keepText, nil)
		if err != nil {
			return err
		}
		logf("compact: %s %d files -> 1 (%d repeats dropped)", d, len(parts), dups)
	}
	return nil
}

// Rewrite rewrites each listed partition folder that holds a secret, by the current
// redaction rules, or a file with row groups larger than agentlog writes now. The rows
// are redacted and merged into one file like Compact; other folders are left alone.
// It reports how many folders were rewritten.
func Rewrite(dirs []string, filters bool, logf func(string, ...any)) (int, error) {
	db, err := compactDB()
	if err != nil {
		return 0, err
	}
	defer db.Close()
	n := 0
	for _, d := range dirs {
		parts, _ := filepath.Glob(filepath.Join(d, "*.parquet"))
		if len(parts) == 0 {
			continue
		}
		list := quotedList(parts)
		var maxGroup sql.NullInt64
		if err := db.QueryRow("SELECT max(row_group_num_rows) FROM parquet_metadata([" + list + "])").Scan(&maxGroup); err != nil {
			return n, fmt.Errorf("rewrite %s: %w", d, err)
		}
		reason := "large row groups"
		if filters {
			reason = "redaction filters"
		} else if maxGroup.Int64 <= maxRowGroup {
			var secrets int64
			if err := eachSecret(db, list, func([]string) { secrets++ }); err != nil {
				return n, fmt.Errorf("rewrite %s: find secrets: %w", d, err)
			}
			if secrets == 0 {
				continue
			}
			reason = fmt.Sprintf("%d rows with secrets", secrets)
		}
		how := byRules
		if filters {
			how = byFilters
		}
		dups, err := mergeDir(db, d, parts, how, nil)
		if err != nil {
			return n, err
		}
		n++
		logf("rewrite: %s %d files -> 1 (%s, %d repeats dropped)", d, len(parts), reason, dups)
	}
	return n, nil
}

// Repack rewrites each listed partition folder with a file that was not arranged when it was
// written, so that it takes less space. It reports the size of these folders before and after.
func Repack(dirs []string, logf func(string, ...any)) (before, after int64, err error) {
	db, err := compactDB()
	if err != nil {
		return 0, 0, err
	}
	defer db.Close()
	for _, d := range dirs {
		parts, _ := filepath.Glob(filepath.Join(d, "*.parquet"))
		if len(parts) == 0 {
			continue
		}
		var arranged int
		if err := db.QueryRow("SELECT count(DISTINCT file_name) FROM parquet_kv_metadata(["+quotedList(parts)+"]) WHERE decode(key) = ? AND TRY_CAST(decode(value) AS INTEGER) >= ?",
			layoutKey, layoutVersion).Scan(&arranged); err != nil {
			return before, after, fmt.Errorf("repack %s: %w", d, err)
		}
		if arranged == len(parts) {
			continue
		}
		was := sizeOf(parts)
		if _, err := mergeDir(db, d, parts, keepText, nil); err != nil {
			return before, after, err
		}
		parts, _ = filepath.Glob(filepath.Join(d, "*.parquet"))
		is := sizeOf(parts)
		before, after = before+was, after+is
		logf("repack: %s %.1f MiB -> %.1f MiB", d, float64(was)/(1<<20), float64(is)/(1<<20))
	}
	return before, after, nil
}

func sizeOf(files []string) (n int64) {
	for _, f := range files {
		if fi, err := os.Stat(f); err == nil {
			n += fi.Size()
		}
	}
	return n
}

// Purge removes the rows of the due sessions from the listed partition folders. Folders
// without such rows are left alone. It reports how many folders were rewritten.
func Purge(dirs []string, due deletions.Set, logf func(string, ...any)) (int, error) {
	ids := due.ByAgent()
	if len(ids) == 0 {
		return 0, nil
	}
	db, err := compactDB()
	if err != nil {
		return 0, err
	}
	defer db.Close()
	n := 0
	for _, d := range dirs {
		agent := strings.TrimPrefix(filepath.Base(filepath.Dir(filepath.Dir(d))), "agent=")
		parts, _ := filepath.Glob(filepath.Join(d, "*.parquet"))
		if len(parts) == 0 || len(ids[agent]) == 0 {
			continue
		}
		var rows int64
		if err := db.QueryRow(fmt.Sprintf("SELECT count(*) FROM read_parquet([%s], union_by_name=true) WHERE session_id IN (%s)",
			quotedList(parts), quoteAll(ids[agent]))).Scan(&rows); err != nil {
			return n, fmt.Errorf("purge %s: %w", d, err)
		}
		if rows == 0 {
			continue
		}
		if _, err := mergeDir(db, d, parts, keepText, ids[agent]); err != nil {
			return n, err
		}
		n++
		logf("purge: %s %d rows of deleted sessions removed", d, rows)
	}
	return n, nil
}

func quoteAll(ss []string) string {
	q := make([]string, len(ss))
	for i, s := range ss {
		q[i] = Quote(s)
	}
	return strings.Join(q, ", ")
}

// eachSecret counts a rule at most once per event, across all protected fields.
func eachSecret(db *sql.DB, list string, fn func([]string)) error {
	var fields, conditions []string
	for _, c := range protected {
		fields = append(fields, "coalesce("+c+", '')")
		conditions = append(conditions, "("+redact.Candidate(c)+")")
	}
	rows, err := db.Query(fmt.Sprintf("SELECT %s FROM read_parquet([%s], union_by_name=true) WHERE %s", strings.Join(fields, ", "), list, strings.Join(conditions, " OR ")))
	if err != nil {
		return err
	}
	defer rows.Close()
	values := make([]string, len(protected))
	ptr := make([]any, len(values))
	for i := range values {
		ptr[i] = &values[i]
	}
	for rows.Next() {
		if err := rows.Scan(ptr...); err != nil {
			return err
		}
		var kinds []string
		for _, v := range values {
			for _, k := range redact.Kinds(v) {
				if !slices.Contains(kinds, k) {
					kinds = append(kinds, k)
				}
			}
		}
		if len(kinds) > 0 {
			fn(kinds)
		}
	}
	return rows.Err()
}

// textFn makes a Go function of a text a function of DuckDB. With redact.String, stored rows
// are rewritten exactly like new rows are written.
type textFn struct{ fn func(string) (string, error) }

func (textFn) Config() duckdb.ScalarFuncConfig {
	t, err := duckdb.NewTypeInfo(duckdb.TYPE_VARCHAR)
	if err != nil {
		panic(err)
	}
	return duckdb.ScalarFuncConfig{InputTypeInfos: []duckdb.TypeInfo{t}, ResultTypeInfo: t}
}

func (f textFn) Executor() duckdb.ScalarFuncExecutor {
	return duckdb.ScalarFuncExecutor{RowExecutor: func(v []driver.Value) (any, error) { return f.fn(v[0].(string)) }}
}

// compactOptions are ParquetOptions for merged files. Their rows are arranged (see arrange.go),
// which puts large rows together, so a row group also ends at a size.
const compactOptions = ParquetOptions + ", ROW_GROUP_SIZE_BYTES '128MB', KV_METADATA {" + layoutKey + ": '" + layoutVersion + "'}"

// maxRowGroup is the largest row group Rewrite leaves alone. DuckDB treats ROW_GROUP_SIZE
// in ParquetOptions (10000) as a minimum and writes 10240 to about 12000 rows; files from
// before that option have up to 122880.
const maxRowGroup = 30000

func compactDB() (*sql.DB, error) {
	db, err := sql.Open("duckdb", "")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	for _, q := range append(Limits(CompactLimits), "SET preserve_insertion_order=true") {
		if _, err := db.Exec(q); err != nil {
			db.Close()
			return nil, err
		}
	}
	conn, err := db.Conn(context.Background())
	if err == nil {
		err = errors.Join(
			duckdb.RegisterScalarUDF(conn, string(byRules), textFn{func(s string) (string, error) { return redact.String(s), nil }}),
			duckdb.RegisterScalarUDF(conn, string(byFilters), textFn{redact.Full}),
			duckdb.RegisterScalarUDF(conn, "long_strings", textFn{listStrings}))
		conn.Close()
	}
	if err != nil {
		db.Close()
		return nil, err
	}
	return db, nil
}

func quotedList(parts []string) string {
	quoted := make([]string, len(parts))
	for i, p := range parts {
		quoted[i] = Quote(filepath.ToSlash(p))
	}
	return strings.Join(quoted, ", ")
}

// rewriteHow is what mergeDir does with the text of a row: keep it, or one of the functions
// that compactDB adds to DuckDB.
type rewriteHow string

const (
	keepText  rewriteHow = ""
	byRules   rewriteHow = "redact"
	byFilters rewriteHow = "redact_full"
)

// mergeDir writes the rows of parts (all in folder d) to one new compact file without
// repeats, records the old files as superseded and removes them. Unless how is keepText, the
// text and raw columns are redacted on the way, and repeats are found on the redacted raw.
// Rows of the sessions in purge are left out.
//
// A repeat is the same source line stored twice for one session. The other columns do not count:
// they are derived from the line, and another version of agentlog may derive them differently.
// The session does, because one line can stand for several, such as the record of a T3 thread.
func mergeDir(db *sql.DB, d string, parts []string, how rewriteHow, purge []string) (int64, error) {
	sort.Strings(parts)
	src := fmt.Sprintf("read_parquet([%s], hive_partitioning=false, union_by_name=true, filename=true, file_row_number=true)",
		quotedList(parts))
	if err := knownColumns(db, parts); err != nil {
		return 0, fmt.Errorf("compact %s: %w", d, err)
	}
	rawKey := "raw"
	if how != keepText {
		rawKey = "redact(raw)"
	}
	if _, err := db.Exec(`CREATE OR REPLACE TEMP TABLE dup AS
		SELECT fname, rn FROM (
			SELECT filename AS fname, file_row_number AS rn,
				row_number() OVER (PARTITION BY session_id, source, line_no, md5(` + rawKey + `) ORDER BY filename, file_row_number) AS k
			FROM ` + src + ` WHERE raw IS NOT NULL
		) WHERE k > 1`); err != nil {
		return 0, fmt.Errorf("compact %s: find repeats: %w", d, err)
	}
	var dups int64
	if err := db.QueryRow("SELECT count(*) FROM dup").Scan(&dups); err != nil {
		return 0, err
	}
	var cols []string
	for _, c := range strings.Split(columnNames(), ", ") {
		e := "r." + c
		if how != keepText && slices.Contains(protected, c) {
			e = string(how) + "(" + e + ") AS " + c
		}
		cols = append(cols, e)
	}
	body := fmt.Sprintf("SELECT %s FROM %s r", strings.Join(cols, ", "), src)
	if dups > 0 {
		body += " ANTI JOIN dup ON r.filename = dup.fname AND r.file_row_number = dup.rn"
	}
	if len(purge) > 0 {
		body += " WHERE coalesce(r.session_id, '') NOT IN (" + quoteAll(purge) + ")"
	}
	now := time.Now().UTC()
	out := filepath.Join(d, fmt.Sprintf("compact-%s-%06d.parquet", now.Format("20060102T150405"), now.Nanosecond()/1000))
	tmp := out + ".tmp"
	same := "" // the file that already holds exactly the rows of body
	if len(parts) == 1 && dups == 0 && how == keepText && len(purge) == 0 {
		same = parts[0]
	}
	agent := strings.TrimPrefix(filepath.Base(filepath.Dir(filepath.Dir(d))), "agent=")
	if err := writeArranged(db, body, same, tmp, !slices.Contains(inFileOrder, agent)); err != nil {
		os.Remove(tmp)
		return 0, fmt.Errorf("compact %s: %w", d, err)
	}
	if len(purge) == 0 { // writeArranged compares the new file with body, and this body with the old files
		var had, has int64
		const count = "SELECT coalesce(sum(num_rows), 0)::BIGINT FROM parquet_file_metadata(["
		if err := errors.Join(db.QueryRow(count+quotedList(parts)+"])").Scan(&had), db.QueryRow(count+quotedList([]string{tmp})+"])").Scan(&has)); err != nil || has != had-dups {
			os.Remove(tmp)
			return 0, errors.Join(err, fmt.Errorf("compact %s: %d rows left of %d with %d repeats", d, has, had, dups))
		}
	}
	// Record the merged files before removing them: push and local copies delete only
	// files listed here, so a lost or moved store never deletes the remote copy.
	var names []string
	for _, p := range parts {
		names = append(names, filepath.Base(p))
	}
	if err := addSuperseded(d, names, filepath.Base(out)); err != nil {
		os.Remove(tmp)
		return 0, err
	}
	if err := publish(tmp, out); err != nil {
		return 0, err
	}
	for _, p := range parts {
		if p != out {
			os.Remove(p)
		}
	}
	return dups, nil
}

// knownColumns returns an error if a file has columns that this version does not know, because
// merging would drop them.
func knownColumns(db *sql.DB, parts []string) error {
	var names sql.NullString
	if err := db.QueryRow("SELECT string_agg(DISTINCT name, ', ') FROM parquet_schema([" + quotedList(parts) + "]) WHERE coalesce(num_children, 0) = 0 AND name NOT IN (" +
		quoteAll(strings.Split(columnNames(), ", ")) + ")").Scan(&names); err != nil {
		return err
	}
	if names.String != "" {
		return fmt.Errorf("a newer version of agentlog wrote these files (unknown columns: %s); update agentlog", names.String)
	}
	return nil
}

// SupersededFile lists, per partition folder, the files compaction merged away, one name per
// line. After the names of a merge comes the file that has their rows now, behind newFile.
// Lists of older versions have only names, and older versions ignore the other lines.
const (
	SupersededFile = ".superseded"
	newFile        = ">"
)

// Replaced returns the files that a list says are merged away. A merge takes all files of its
// folder, so a new file has the rows of every name before it, and these names count only if a
// new file after them exists: when it was never written, or got lost, the old files are all
// there is.
func Replaced(list []byte, exists func(name string) bool) map[string]bool {
	out := map[string]bool{}
	mark := func(names []string) {
		for _, n := range names {
			out[n] = true
		}
	}
	var names, waiting []string // names of the merge being read, and of merges whose new file is missing
	for l := range strings.Lines(string(list)) {
		l = strings.TrimSpace(l)
		if name, ok := strings.CutPrefix(l, newFile); ok {
			waiting, names = append(waiting, names...), nil
			if exists(name) {
				mark(waiting)
				waiting = nil
			}
		} else if l != "" {
			names = append(names, l)
		}
	}
	if len(names) > 0 { // a merge by an older version, which does not say what the new file is
		mark(waiting)
		mark(names)
	}
	return out
}

func addSuperseded(dir string, names []string, by string) error {
	f, err := os.OpenFile(filepath.Join(dir, SupersededFile), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.WriteString(strings.Join(names, "\n") + "\n" + newFile + by + "\n")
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
		folder := filepath.Join(s.root, filepath.FromSlash(dir))
		if b, err := os.ReadFile(filepath.Join(folder, SupersededFile)); err == nil {
			m = Replaced(b, func(name string) bool {
				_, err := os.Stat(filepath.Join(folder, name))
				return err == nil
			})
		}
		s.cache[dir] = m
	}
	return m[name]
}

func publish(tmp, out string) error {
	if err := os.Chmod(tmp, 0600); err != nil {
		return err
	}
	return os.Rename(tmp, out)
}
