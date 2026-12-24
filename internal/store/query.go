package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"time"

	duckdb "github.com/duckdb/duckdb-go/v2"
	"github.com/happytoolin/agentlog/internal/deletions"
)

// Query runs read-only SQL over the store. The view `t` holds every event without the
// raw source line; `t_raw` adds it. Reading raw scans most of the store's bytes. Neither
// shows sessions the user deleted.
type Query struct {
	db    *sql.DB
	root  string
	stamp string // of the deletion lists the views were made with

	glob, hidden string // what the views are made of
	mu           sync.Mutex
	opened       *sql.DB // with more threads, for queries that cannot read raw; nil until needed
}

// Stale reports whether sessions were deleted or restored since Open.
func (q *Query) Stale() bool { return q.stamp != deletions.Stamp(q.root) }

// Open prepares a read-only query session over the store, without deleted sessions.
func Open(root string) (*Query, error) { return open(root, false) }

// OpenAll is Open with the sessions that were deleted but not removed yet.
func OpenAll(root string) (*Query, error) { return open(root, true) }

func open(root string, all bool) (*Query, error) {
	g := Glob(root, "")
	if !HasFiles(g) {
		return nil, fmt.Errorf("the store %s has no data yet: run `agentlog sync`", root)
	}
	stamp := deletions.Stamp(root)
	del, err := deletions.Load(root)
	if err != nil {
		return nil, err
	}
	if all {
		del = nil
	}
	hidden := ""
	for agent, ids := range del.ByAgent() {
		hidden += fmt.Sprintf(" AND NOT coalesce(agent = %s AND session_id IN (%s), false)", Quote(agent), quoteAll(ids))
	}
	db, err := openViews(root, g, hidden, QueryLimits)
	if err != nil {
		return nil, err
	}
	return &Query{db: db, root: root, glob: g, hidden: hidden, stamp: stamp}, nil
}

// openViews opens a DuckDB database that can only read the store.
func openViews(root, g, hidden string, limits DuckLimits) (*sql.DB, error) {
	db, err := sql.Open("duckdb", "")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	stmts := append(Limits(limits),
		fmt.Sprintf("CREATE VIEW t_raw AS SELECT * FROM read_parquet(%s, hive_partitioning=true, union_by_name=true) WHERE true%s", Quote(g), hidden),
		"CREATE VIEW t AS SELECT * EXCLUDE (raw) FROM t_raw",
		// Queries may only read the store: no other files, no network, no extensions.
		fmt.Sprintf("SET allowed_directories=[%s]", Quote(filepath.ToSlash(root)+"/")),
		"SET enable_external_access=false",
		"SET lock_configuration=true",
	)
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			db.Close()
			return nil, err
		}
	}
	return db, nil
}

func (q *Query) Close() error {
	q.mu.Lock()
	defer q.mu.Unlock()
	err := q.db.Close()
	if q.opened != nil {
		err = errors.Join(err, q.opened.Close())
	}
	return err
}

// readsRaw matches every query that can read the raw column: by its name or the one of its
// view, from the files themselves, or by functions that take the name of a table or a file.
var readsRaw = regexp.MustCompile(`(?i)raw|parquet|agent=|query|read_`)

// pick returns the database to run a query on.
func (q *Query) pick(query string) (*sql.DB, error) {
	if readsRaw.MatchString(query) {
		return q.db, nil
	}
	q.mu.Lock()
	defer q.mu.Unlock()
	if q.opened == nil {
		db, err := openViews(q.root, q.glob, q.hidden, WideLimits)
		if err != nil {
			return nil, err
		}
		q.opened = db
	}
	return q.opened, nil
}

// Result is a query result as column names and rows of JSON-friendly values.
type Result struct {
	Reason     string   `json:"truncation_reason,omitempty"`
	KeepWindow bool     `json:"-"`
	Backend    string   `json:"backend,omitempty"`
	Indexed    string   `json:"indexed_at,omitempty"`
	NextOffset *int     `json:"next_offset,omitempty"`
	Offset     *int     `json:"-"`
	Columns    []string `json:"columns"`
	Rows       [][]any  `json:"rows"`
	Truncated  bool     `json:"truncated,omitempty"`
	Note       string   `json:"note,omitempty"`
}

// ErrNotReadOnly is returned for statements other than SELECT.
var ErrNotReadOnly = errors.New("only one SELECT statement is allowed")

// Select runs one SELECT statement and returns at most maxRows rows. String values are
// cut to maxCell characters. The row limit is applied inside DuckDB, so a query without
// LIMIT does not load its whole result.
func (q *Query) Select(ctx context.Context, sqlText string, maxRows, maxCell int) (*Result, error) {
	return q.SelectBounded(ctx, sqlText, 0, maxRows, maxCell)
}

// SelectBounded also caps the encoded rows collected for MCP before rendering.
func (q *Query) SelectBounded(ctx context.Context, sqlText string, budget, maxRows, maxCell int) (*Result, error) {
	sqlText = strings.TrimRight(strings.TrimSpace(sqlText), "; \t\n")
	db, err := q.pick(sqlText)
	if err != nil {
		return nil, err
	}
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	wrapped := fmt.Sprintf("SELECT * FROM (\n%s\n) AS q LIMIT %d", sqlText, maxRows+1)
	// Both the query and the wrapped query must be exactly one SELECT. Conn.Prepare (unlike
	// PrepareContext, which runs every statement but the last) refuses more than one.
	for _, text := range []string{sqlText, wrapped} {
		err = conn.Raw(func(dc any) error {
			ds, err := dc.(*duckdb.Conn).Prepare(text)
			if err != nil {
				if strings.Contains(err.Error(), "PrepareContext") {
					return ErrNotReadOnly
				}
				return err
			}
			st := ds.(*duckdb.Stmt)
			defer st.Close()
			typ, err := st.StatementType()
			if err != nil {
				return err
			}
			if typ != duckdb.STATEMENT_TYPE_SELECT {
				return ErrNotReadOnly
			}
			return nil
		})
		if err != nil {
			return nil, rawHint(err)
		}
	}
	rows, err := conn.QueryContext(ctx, wrapped)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	res := &Result{Backend: "parquet", Columns: cols, Rows: [][]any{}}
	for rows.Next() {
		if len(res.Rows) >= maxRows {
			res.Truncated = true
			res.Reason = "row_limit"
			break
		}
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, err
		}
		for i, v := range vals {
			vals[i] = jsonValue(v, maxCell)
		}
		if budget > 0 {
			b, err := json.Marshal(vals)
			if err != nil {
				return nil, err
			}
			if len(b) >= budget {
				if len(res.Rows) == 0 {
					return nil, errors.New("SQL row exceeds the response budget. Select fewer columns or reduce max_cell")
				}
				res.Truncated = true
				res.Reason = "byte_budget"
				break
			}
			budget -= len(b)
		}
		res.Rows = append(res.Rows, vals)
	}
	return res, rows.Err()
}

// rawHint points a query that reads raw from t to t_raw.
func rawHint(err error) error {
	if m := err.Error(); strings.Contains(m, `"raw" not found`) || strings.Contains(m, `column "raw"`) {
		return fmt.Errorf("%w (view t has no raw column: read it from t_raw, and filter before you read it, it is most of the store's bytes)", err)
	}
	return err
}

func jsonValue(v any, maxCell int) any {
	switch x := v.(type) {
	case nil:
		return nil
	case string:
		return cut(x, maxCell)
	case []byte:
		return cut(string(x), maxCell)
	case time.Time:
		return x.UTC().Format(time.RFC3339Nano)
	case float64:
		if math.IsNaN(x) || math.IsInf(x, 0) {
			return nil
		}
		return x
	case duckdb.UUID:
		return x.String()
	case map[string]any, []any:
		b, _ := json.Marshal(x)
		return cut(string(b), maxCell)
	default:
		s := fmt.Sprint(x)
		if _, err := json.Marshal(x); err != nil {
			return cut(s, maxCell)
		}
		return x
	}
}

func cut(s string, n int) string {
	if n <= 0 || len(s) <= n {
		return s
	}
	r := []rune(s)
	if len(r) <= n {
		return s
	}
	return string(r[:n]) + fmt.Sprintf("… [%d more characters]", len(r)-n)
}

func (r *Result) Page(offset int) {
	r.Offset = &offset
	if r.Truncated {
		next := offset + len(r.Rows)
		r.NextOffset = &next
	}
}

// Markdown renders a result as a compact table for agents and terminals.
func (r *Result) Markdown() string {
	var b strings.Builder
	b.WriteString("| " + strings.Join(r.Columns, " | ") + " |\n|")
	for range r.Columns {
		b.WriteString("---|")
	}
	b.WriteString("\n")
	for _, row := range r.Rows {
		cells := make([]string, len(row))
		for i, v := range row {
			s := ""
			if v != nil {
				s = fmt.Sprint(v)
			}
			s = strings.ReplaceAll(strings.ReplaceAll(s, "\n", " ⏎ "), "|", "\\|")
			cells[i] = s
		}
		b.WriteString("| " + strings.Join(cells, " | ") + " |\n")
	}
	fmt.Fprintf(&b, "\n%d rows", len(r.Rows))
	if r.NextOffset != nil {
		fmt.Fprintf(&b, " (next page: offset %d)", *r.NextOffset)
	} else if r.Truncated {
		b.WriteString(" (truncated: narrow your query)")
	}
	b.WriteString("\n")
	if r.Note != "" {
		b.WriteString(r.Note + "\n")
	}
	return b.String()
}
