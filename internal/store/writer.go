// Package store writes Parquet partitions and runs DuckDB queries over the store.
package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"fmt"
	"math/big"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	duckdb "github.com/duckdb/duckdb-go/v2"
	"github.com/happytoolin/agentlog/internal/deletions"
	"github.com/happytoolin/agentlog/internal/redact"
	"github.com/happytoolin/agentlog/internal/slim"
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
	r.Raw, r.Text = slim.Active().Line(r.Agent, r.Type, r.Raw), slim.Active().Text(r.Agent, r.Type, r.Text)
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
			cols, Quote(p.Agent), Quote(p.Machine), Quote(p.Month), Quote(tmp), ParquetOptions+metadata(false, slim.Active().Mark()))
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

// WorthMerging is false for a folder that has only a few small files next to its large one.
// Merging a finished month uploads all of it again, and every other machine downloads it, so a
// late line must not cause that.
func WorthMerging(dir string) bool {
	files, _ := filepath.Glob(filepath.Join(dir, "*.parquet"))
	var largest int64
	for _, f := range files {
		largest = max(largest, sizeOf([]string{f}))
	}
	return len(files) > 50 || (sizeOf(files)-largest)*10 > largest
}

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
		dups, err := mergeDir(db, d, parts, keepText, false, nil)
		if err != nil {
			return err
		}
		logf("compact: %s %d files -> 1 (%d repeats dropped)", d, len(parts), dups)
	}
	return nil
}

// Rewrite rewrites each listed partition folder that holds a secret, by the current
// redaction rules, lines that the settings make smaller now, or a file with row groups larger
// than agentlog writes now. The rows are redacted, made smaller and merged into one file like
// Compact; other folders are left alone.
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
		reason, how := "large row groups", byRules
		if filters {
			reason, how = "redaction filters", byFilters
		} else if maxGroup.Int64 <= maxRowGroup {
			var secrets int64
			if err := eachSecret(db, list, func([]string) { secrets++ }); err != nil {
				return n, fmt.Errorf("rewrite %s: find secrets: %w", d, err)
			}
			large, err := toSlim(db, parts)
			if err != nil {
				return n, fmt.Errorf("rewrite %s: %w", d, err)
			}
			if secrets == 0 && large == 0 {
				continue
			}
			reason = fmt.Sprintf("%d rows with secrets", secrets)
			if secrets == 0 {
				reason = fmt.Sprintf("%d rows to make smaller", large)
				how = keepText // redaction would go through all of it once more and find nothing
			}
		}
		was := sizeOf(parts)
		dups, err := mergeDir(db, d, parts, how, slim.Active().Enabled(), nil)
		if err != nil {
			return n, err
		}
		n++
		if slim.Active().Enabled() {
			now, _ := filepath.Glob(filepath.Join(d, "*.parquet"))
			reason += fmt.Sprintf(", %.1f MiB -> %.1f MiB", float64(was)/(1<<20), float64(sizeOf(now))/(1<<20))
		}
		logf("rewrite: %s %d files -> 1 (%s, %d repeats dropped)", d, len(parts), reason, dups)
	}
	return n, nil
}

// SlimMarks returns the marks that rows of these files have or had, for a pattern or a list of files.
func SlimMarks(db *sql.DB, files string) ([]string, error) {
	rows, err := db.Query("SELECT DISTINCT unnest(string_split(decode(value), ',')) AS m FROM parquet_kv_metadata("+files+") WHERE decode(key) IN (?, ?) ORDER BY m", slimKey, formsKey)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var m string
		if err := rows.Scan(&m); err != nil {
			return nil, err
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// toSlim counts the rows that the current settings make smaller, in files that were not written
// with them.
func toSlim(db *sql.DB, parts []string) (n int64, err error) {
	if !slim.Active().Enabled() {
		return 0, nil
	}
	if mark, err := slimMark(db, parts); err != nil || mark == slim.Active().Mark() {
		return 0, err
	}
	err = db.QueryRow("SELECT count(*) FROM read_parquet([" + quotedList(parts) + "], union_by_name=true) WHERE " + slim.Active().Candidate()).Scan(&n)
	return n, err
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
		if _, err := mergeDir(db, d, parts, keepText, false, nil); err != nil {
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
		if _, err := mergeDir(db, d, parts, keepText, false, ids[agent]); err != nil {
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

// slimFn makes slim.Line and slim.Text functions of DuckDB, of the agent, the type and the text.
type slimFn struct {
	textFn
	fn func(o slim.Options, agent, typ, s string) string
}

func (f slimFn) Config() duckdb.ScalarFuncConfig {
	c := f.textFn.Config()
	t := c.ResultTypeInfo
	c.InputTypeInfos = []duckdb.TypeInfo{t, t, t}
	return c
}

func (f slimFn) Executor() duckdb.ScalarFuncExecutor {
	return duckdb.ScalarFuncExecutor{RowExecutor: func(v []driver.Value) (any, error) {
		return f.fn(slim.Active(), v[0].(string), v[1].(string), v[2].(string)), nil
	}}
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
const compactOptions = ParquetOptions + ", ROW_GROUP_SIZE_BYTES '128MB'"

// slimKey is the Parquet metadata key that says how the lines of a file were made smaller.
const slimKey = "agentlog_slim"

// formsKey is the key for the marks of all rows if they have more than one. Imports have to know
// in which forms a line can be stored.
const formsKey = "agentlog_slim_forms"

// metadata returns the option that writes what is known about all rows of a file.
func metadata(arranged bool, mark string, forms ...string) string {
	var kv []string
	if len(forms) > 0 && !(len(forms) == 1 && forms[0] == mark) {
		kv = append(kv, formsKey+": '"+strings.Join(forms, ",")+"'")
	}
	if arranged {
		kv = append(kv, layoutKey+": '"+layoutVersion+"'")
	}
	if mark != "" {
		kv = append(kv, slimKey+": '"+mark+"'")
	}
	if len(kv) == 0 {
		return ""
	}
	return ", KV_METADATA {" + strings.Join(kv, ", ") + "}"
}

// slimMark returns the mark that all these files have, or "".
func slimMark(db *sql.DB, parts []string) (string, error) {
	var files int
	var mark sql.NullString
	err := db.QueryRow("SELECT count(DISTINCT file_name), CASE WHEN count(DISTINCT value) = 1 THEN decode(any_value(value)) END FROM parquet_kv_metadata(["+quotedList(parts)+"]) WHERE decode(key) = ?", slimKey).Scan(&files, &mark)
	if err != nil || files != len(parts) {
		return "", err
	}
	return mark.String, nil
}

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
			duckdb.RegisterScalarUDF(conn, "slim_line", slimFn{fn: slim.Options.Line}),
			duckdb.RegisterScalarUDF(conn, "slim_text", slimFn{fn: slim.Options.Text}),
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
// With smaller, the lines and texts are also made smaller by the current settings. Rows of the sessions in purge are left out.
//
// A repeat is the same source line stored twice for one session. The other columns do not count:
// they are derived from the line, and another version of agentlog may derive them differently.
// The session does, because one line can stand for several, such as the record of a T3 thread.
// The last one stays: when such a record changes and changes back, it has the current title.
func mergeDir(db *sql.DB, d string, parts []string, how rewriteHow, smaller bool, purge []string) (int64, error) {
	sort.Strings(parts)
	src := fmt.Sprintf("read_parquet([%s], hive_partitioning=false, union_by_name=true, filename=true, file_row_number=true)",
		quotedList(parts))
	if err := knownColumns(db, parts); err != nil {
		return 0, fmt.Errorf("compact %s: %w", d, err)
	}
	mark, err := slimMark(db, parts)
	if err != nil {
		return 0, fmt.Errorf("compact %s: %w", d, err)
	}
	forms, err := SlimMarks(db, "["+quotedList(parts)+"]")
	if err != nil {
		return 0, fmt.Errorf("compact %s: %w", d, err)
	}
	from := parts
	if smaller {
		// Making images smaller takes long, and the lines are needed twice: to find repeats and to
		// write them. So this comes first, and the rest works on its result.
		files, done, err := slimFiles(db, parts, how)
		if err != nil {
			return 0, fmt.Errorf("make %s smaller: %w", d, err)
		}
		defer done()
		from, how, mark = files, keepText, slim.Active().Mark()
		if !slices.Contains(forms, mark) {
			forms = append(forms, mark)
		}
		src = fmt.Sprintf("read_parquet([%s], hive_partitioning=false, filename=true, file_row_number=true)", quotedList(files))
	}
	rawKey := "raw"
	if how != keepText {
		rawKey = "redact(raw)"
	}
	if _, err := db.Exec(`CREATE OR REPLACE TEMP TABLE dup AS
		SELECT fname, rn FROM (
			SELECT filename AS fname, file_row_number AS rn,
				row_number() OVER (PARTITION BY session_id, source, line_no, md5(` + rawKey + `) ORDER BY filename DESC, file_row_number DESC) AS k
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
	if len(from) == 1 && dups == 0 && how == keepText && len(purge) == 0 {
		same = from[0]
	}
	agent := strings.TrimPrefix(filepath.Base(filepath.Dir(filepath.Dir(d))), "agent=")
	if err := writeArranged(db, body, same, tmp, !slices.Contains(inFileOrder, agent), mark, forms); err != nil {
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
	var names []string
	for _, p := range parts {
		names = append(names, filepath.Base(p))
	}
	// See merges.go for the order of these steps.
	if err := appendLines(filepath.Join(d, mergesFile), strings.Join(append([]string{filepath.Base(out)}, names...), "\t")); err != nil {
		os.Remove(tmp)
		return 0, err
	}
	if err := publish(tmp, out); err != nil {
		os.Remove(tmp)
		return 0, err
	}
	if err := dropMerged(d, names); err != nil {
		return 0, err
	}
	return dups, nil
}

// slimFiles writes the rows of parts, redacted and made smaller, to temporary files in the same
// order. done removes them.
//
// DuckDB runs out of memory when several threads hold lines this large, and one takes too long
// for the images. So DuckDB uses one and goes through the row groups, and before each of them the
// images in it are converted by several goroutines. slim_line then finds the results.
func slimFiles(db *sql.DB, parts []string, how rewriteHow) (files []string, done func(), err error) {
	if TempDir != "" {
		if err := os.MkdirAll(TempDir, 0o700); err != nil {
			return nil, nil, err
		}
		old, _ := os.ReadDir(TempDir) // what an interrupted run left
		for _, d := range old {
			if strings.HasPrefix(d.Name(), "slim-") {
				os.RemoveAll(filepath.Join(TempDir, d.Name()))
			}
		}
	}
	dir, err := os.MkdirTemp(TempDir, "slim-")
	if err != nil {
		return nil, nil, err
	}
	remove := func() { os.RemoveAll(dir) }
	defer func() {
		if err != nil {
			remove()
		}
	}()
	var cols, same []string
	for _, c := range strings.Split(columnNames(), ", ") {
		e := c
		if !slices.Contains(protected, c) {
			same = append(same, c)
		} else if how != keepText {
			e = string(how) + "(" + c + ")"
		}
		switch c {
		case "raw":
			e = "slim_line(coalesce(agent, ''), coalesce(type, ''), " + e + ")"
		case "text":
			e = "nullif(slim_text(coalesce(agent, ''), coalesce(type, ''), " + e + "), '')"
		}
		cols = append(cols, e+" AS "+c)
	}
	for _, p := range parts {
		groups, err := RowGroups(db, p)
		if err != nil {
			return nil, nil, err
		}
		source, err := allColumns(db, p)
		if err != nil {
			return nil, nil, err
		}
		for _, g := range groups {
			from := fmt.Sprintf("%s WHERE file_row_number >= %d AND file_row_number < %d", source, g.From, g.To)
			if err := prepareImages(db, from, how); err != nil {
				return nil, nil, err
			}
			file := filepath.Join(dir, fmt.Sprintf("rows-%06d.parquet", len(files)))
			if _, err := db.Exec(fmt.Sprintf("COPY (SELECT %s FROM %s) TO %s (%s)", strings.Join(cols, ", "), from, Quote(filepath.ToSlash(file)), fast)); err != nil {
				return nil, nil, err
			}
			files = append(files, file)
		}
	}
	if len(files) == 0 {
		return nil, nil, errors.New("no rows")
	}
	// Everything but the texts must be as it was, in every row, and no line may get lost.
	sum := func(files []string) (string, error) {
		var rows, lines int64
		total := new(big.Int)
		for _, f := range files {
			from, err := allColumns(db, f)
			if err != nil {
				return "", err
			}
			var n, l int64
			var h string
			if err := db.QueryRow(fmt.Sprintf("SELECT count(*), count(raw), coalesce(sum(hash(%s)), 0)::VARCHAR FROM %s", strings.Join(same, ", "), from)).Scan(&n, &l, &h); err != nil {
				return "", err
			}
			x, ok := new(big.Int).SetString(h, 10)
			if !ok {
				return "", fmt.Errorf("not a sum: %s", h)
			}
			rows, lines = rows+n, lines+l
			total.Add(total, x)
		}
		return fmt.Sprintf("%d rows, %d lines, sum %s", rows, lines, total), nil
	}
	was, err := sum(parts)
	if err != nil {
		return nil, nil, err
	}
	is, err := sum(files)
	if err != nil {
		return nil, nil, err
	}
	if was != is {
		return nil, nil, fmt.Errorf("the new files differ from their source: %s, not %s", is, was)
	}
	return files, remove, nil
}

// allColumns returns the rows of a file for DuckDB, with NULL in the columns that it does not have
// because an older version wrote it.
func allColumns(db *sql.DB, file string) (string, error) {
	from := "read_parquet(" + Quote(filepath.ToSlash(file)) + ", hive_partitioning=false, file_row_number=true)"
	rows, err := db.Query("SELECT column_name FROM (DESCRIBE SELECT * FROM " + from + ")")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	have := map[string]bool{}
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return "", err
		}
		have[name] = true
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	missing := ""
	for _, c := range strings.Split(trace.Columns, ",") {
		if f := strings.Fields(c); !have[f[0]] {
			missing += ", NULL::" + f[1] + " AS " + f[0]
		}
	}
	if missing == "" {
		return from, nil
	}
	return "(SELECT *" + missing + " FROM " + from + ")", nil
}

// prepareImages converts the images in these rows, several at a time.
func prepareImages(db *sql.DB, from string, how rewriteHow) error {
	if !slim.Active().Images {
		return nil
	}
	rows, err := db.Query("SELECT coalesce(agent, ''), coalesce(type, ''), raw FROM " + from + " AND strlen(raw) > 2000")
	if err != nil {
		return err
	}
	defer rows.Close()
	lines := make(chan [3]string)
	var wg sync.WaitGroup
	for range max(1, min(8, runtime.NumCPU()/2)) {
		wg.Go(func() {
			for l := range lines {
				if how == byRules { // like in the line that follows
					l[2] = redact.String(l[2])
				}
				slim.Active().Prepare(l[0], l[1], l[2])
			}
		})
	}
	defer wg.Wait()
	defer close(lines)
	for rows.Next() {
		var l [3]string
		if err := rows.Scan(&l[0], &l[1], &l[2]); err != nil {
			return err
		}
		lines <- l
	}
	return rows.Err()
}

// knownColumns returns an error if the files have columns that this version does not know, or of
// another type, because merging would drop or change them.
func knownColumns(db *sql.DB, parts []string) error {
	columns := func(query string) (map[string]string, error) {
		rows, err := db.Query("SELECT column_name, column_type FROM (DESCRIBE " + query + ")")
		if err != nil {
			return nil, err
		}
		defer rows.Close()
		out := map[string]string{}
		for rows.Next() {
			var name, typ string
			if err := rows.Scan(&name, &typ); err != nil {
				return nil, err
			}
			out[name] = typ
		}
		return out, rows.Err()
	}
	if _, err := db.Exec("CREATE TEMP TABLE IF NOT EXISTS known (" + trace.Columns + ")"); err != nil {
		return err
	}
	known, err := columns("SELECT * FROM known")
	if err != nil {
		return err
	}
	var other []string
	for _, p := range parts { // one by one: together they get types that fit all files
		have, err := columns("SELECT * FROM read_parquet(" + Quote(filepath.ToSlash(p)) + ", hive_partitioning=false)")
		if err != nil {
			return err
		}
		for name, typ := range have {
			if c := name + " " + typ; known[name] != typ && !slices.Contains(other, c) {
				other = append(other, c)
			}
		}
	}
	if len(other) > 0 {
		slices.Sort(other)
		return fmt.Errorf("a newer version of agentlog wrote these files (unknown columns: %s); update agentlog", strings.Join(other, ", "))
	}
	return nil
}

func publish(tmp, out string) error {
	if err := os.Chmod(tmp, 0600); err != nil {
		return err
	}
	f, err := os.OpenFile(tmp, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	if err := errors.Join(f.Sync(), f.Close()); err != nil { // files that it replaces are removed next
		return err
	}
	return os.Rename(tmp, out)
}
