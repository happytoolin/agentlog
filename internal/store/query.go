package store

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"path/filepath"
	"strings"
	"time"

	duckdb "github.com/duckdb/duckdb-go/v2"
)

// Query runs read-only SQL over the store. The view `t` holds every event.
type Query struct {
	db   *sql.DB
	root string
}

// Open prepares a read-only query session over the store.
func Open(root string) (*Query, error) {
	g := Glob(root, "")
	if !HasFiles(g) {
		return nil, fmt.Errorf("the store %s has no data yet: run `agentlog sync`", root)
	}
	db, err := sql.Open("duckdb", "")
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	stmts := []string{
		fmt.Sprintf("CREATE VIEW t AS SELECT * FROM read_parquet(%s, hive_partitioning=true, union_by_name=true)", Quote(g)),
		// Queries may only read the store: no other files, no network, no extensions.
		fmt.Sprintf("SET allowed_directories=[%s]", Quote(filepath.ToSlash(root)+"/")),
		"SET enable_external_access=false",
		"SET lock_configuration=true",
	}
	for _, s := range stmts {
		if _, err := db.Exec(s); err != nil {
			db.Close()
			return nil, err
		}
	}
	return &Query{db: db, root: root}, nil
}

func (q *Query) Close() error { return q.db.Close() }

// Result is a query result as column names and rows of JSON-friendly values.
type Result struct {
	Columns   []string `json:"columns"`
	Rows      [][]any  `json:"rows"`
	Truncated bool     `json:"truncated,omitempty"`
	Note      string   `json:"note,omitempty"`
}

// ErrNotReadOnly is returned for statements other than SELECT.
var ErrNotReadOnly = errors.New("only SELECT statements are allowed")

// Select runs one SELECT statement and returns at most maxRows rows. String values are
// cut to maxCell characters.
func (q *Query) Select(ctx context.Context, sqlText string, maxRows, maxCell int) (*Result, error) {
	conn, err := q.db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	var res *Result
	err = conn.Raw(func(dc any) error {
		c := dc.(*duckdb.Conn)
		ds, err := c.PrepareContext(ctx, sqlText)
		if err != nil {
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
		return nil, err
	}
	rows, err := conn.QueryContext(ctx, sqlText)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	res = &Result{Columns: cols, Rows: [][]any{}}
	for rows.Next() {
		if len(res.Rows) >= maxRows {
			res.Truncated = true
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
		res.Rows = append(res.Rows, vals)
	}
	return res, rows.Err()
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
	if r.Truncated {
		b.WriteString(" (truncated: add filters or a smaller limit)")
	}
	b.WriteString("\n")
	if r.Note != "" {
		b.WriteString(r.Note + "\n")
	}
	return b.String()
}
