package index

import (
	"context"
	"database/sql"
	"encoding/csv"
	"errors"
	"fmt"
	"io"
	"regexp"
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/happytoolin/agentlog/internal/store"
)

// Group is one line of a grouping: what was done with the given agent, on the given day...
type Group struct {
	Keys      []string `json:"keys"`
	Sessions  int64    `json:"sessions"`   // without the ones other sessions started
	Prompts   int64    `json:"prompts"`    // messages of the user, not of an agent that started a helper
	ToolCalls int64    `json:"tool_calls"` // helpers count here and below
	Calls     int64    `json:"model_calls"`
	Input     int64    `json:"input_tokens"`        // new input, with what was written to a cache
	Cached    int64    `json:"cached_input_tokens"` // input read from a cache
	Output    int64    `json:"output_tokens"`

	sids map[int64]struct{}
}

// Dimensions are what Metrics can group by.
var Dimensions = []string{"agent", "machine", "model", "project", "branch", "tool", "day", "week", "month", "weekday", "hour", "session"}

type fact struct {
	sid, ts     int64
	model, tool string
	sum         Group
}

type sesDims struct {
	agent, machine, cwd, branch, id string
	own                             bool // the user started it
}

var modelDate = regexp.MustCompile(`-20\d{6}$`)

// modelName drops the provider, the date and capitals, which agents write differently for
// one model.
func modelName(m string) string {
	return strings.ToLower(modelDate.ReplaceAllString(m[strings.LastIndexByte(m, '/')+1:], ""))
}

// key is the value of a dimension, or "" if the fact has none.
func (f *fact) key(dim string, s *sesDims) string {
	if f.ts == 0 && slices.Contains(Dimensions[6:11], dim) {
		return "" // Cursor writes no times
	}
	at := func() time.Time { return time.UnixMilli(f.ts) }
	switch dim {
	case "agent":
		return s.agent
	case "machine":
		return s.machine
	case "project":
		return s.cwd
	case "branch":
		return s.branch
	case "session":
		return s.id
	case "model":
		return f.model
	case "tool":
		return f.tool
	case "day":
		return at().Format("2006-01-02")
	case "week": // its Monday
		t := at()
		return t.AddDate(0, 0, -(int(t.Weekday())+6)%7).Format("2006-01-02")
	case "month":
		return at().Format("2006-01")
	case "weekday": // 1 is Monday
		return fmt.Sprint((int(at().Weekday())+6)%7 + 1)
	}
	return at().Format("15")
}

// Metrics adds up the sessions, prompts, tool calls and tokens that f selects, once per
// grouping in by. A model call counts once, however often its lines are stored.
func (r *Reader) Metrics(ctx context.Context, f store.Filter, by [][]string) ([][]*Group, error) {
	for _, dims := range by {
		for _, d := range dims {
			if !slices.Contains(Dimensions, d) {
				return nil, fmt.Errorf("group by %q: use %s", d, strings.Join(Dimensions, ", "))
			}
		}
	}
	db, err := r.conn()
	if err != nil {
		return nil, err
	}
	var v string
	db.QueryRowContext(ctx, "SELECT v FROM meta WHERE k = 'version'").Scan(&v)
	if v != version {
		return nil, fmt.Errorf("the search index is from another version of agentlog: run `agentlog sync` or `agentlog index`")
	}
	f.Subagents = true
	w, args, err := filterSQL(f, false)
	if err != nil {
		return nil, err
	}
	hidden, err := r.hiddenSQL(ctx, db)
	if err != nil {
		return nil, err
	}
	w += " AND " + hidden

	sessions := map[int64]*sesDims{}
	rows, err := db.QueryContext(ctx, `SELECT s.id, s.agent, s.machine, coalesce(s.cwd, ''), coalesce(s.branch, ''), s.session, s.sub = 0 AND NOT `+isHelperSQL+` FROM ses s`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		s := &sesDims{}
		if err := rows.Scan(&id, &s.agent, &s.machine, &s.cwd, &s.branch, &s.id, &s.own); err != nil {
			return nil, err
		}
		sessions[id] = s
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	groups := make([]map[string]*Group, len(by))
	for i := range groups {
		groups[i] = map[string]*Group{}
	}
	keys := make([]string, 0, 4)
	add := func(x *fact) {
		s := sessions[x.sid]
		if s == nil {
			return
		}
	next:
		for i, dims := range by {
			keys = keys[:0]
			for _, d := range dims {
				k := x.key(d, s)
				if k == "" && d != "project" && d != "branch" {
					continue next // a prompt has no model, for example
				}
				keys = append(keys, k)
			}
			id := strings.Join(keys, "\x00")
			g := groups[i][id]
			if g == nil {
				g = &Group{Keys: append([]string{}, keys...), sids: map[int64]struct{}{}}
				groups[i][id] = g
			}
			g.Prompts += x.sum.Prompts
			g.ToolCalls += x.sum.ToolCalls
			g.Calls += x.sum.Calls
			g.Input += x.sum.Input
			g.Cached += x.sum.Cached
			g.Output += x.sum.Output
			if s.own {
				g.sids[x.sid] = struct{}{}
			}
		}
	}
	var mu sync.Mutex
	var wg sync.WaitGroup
	queries := []string{
		`SELECT min(d.ts), d.sid, coalesce(m.name, ''), '', 0, 0, 1, max(d.input), max(d.cached), max(d.output)
			FROM usage d JOIN ses s ON s.id = d.sid LEFT JOIN models m ON m.id = d.model
			WHERE d.input + d.cached + d.output > 0 AND NOT (d.running AND s.exact) AND ` + w + ` GROUP BY d.call`,
		`SELECT min(d.ts), d.sid, '', '', s.sub = 0 AND NOT ` + isHelperSQL + `, 0, 0, 0, 0, 0
			FROM docs d JOIN ses s ON s.id = d.sid WHERE d.kind = 1 AND d.role = 'user' AND d.sub = 0 AND ` + w + ` GROUP BY d.ts, d.text_id, CASE d.ts WHEN 0 THEN d.id END`,
		// pi names the tool on its output too.
		`SELECT min(d.ts), d.sid, coalesce(m.name, ''), d.tool, 0, 1, 0, 0, 0, 0
			FROM docs d JOIN ses s ON s.id = d.sid LEFT JOIN models m ON m.id = d.model
			WHERE d.tool <> '' AND d.kind = 3 AND d.role NOT IN ('toolResult', 'tool') AND ` + w + ` GROUP BY d.ts, d.text_id, d.tool, CASE d.ts WHEN 0 THEN d.id END`,
	}
	errs := make([]error, len(queries))
	for i, q := range queries {
		wg.Go(func() {
			errs[i] = facts(ctx, db, q, args, func(x *fact) {
				mu.Lock()
				add(x)
				mu.Unlock()
			})
		})
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	out := make([][]*Group, len(by))
	for i, m := range groups {
		out[i] = make([]*Group, 0, len(m))
		for _, g := range m {
			g.Sessions = int64(len(g.sids))
			out[i] = append(out[i], g)
		}
		sort.Slice(out[i], func(a, b int) bool {
			return strings.Join(out[i][a].Keys, "\x00") < strings.Join(out[i][b].Keys, "\x00")
		})
	}
	return out, nil
}

func facts(ctx context.Context, db *sql.DB, q string, args []any, fn func(*fact)) error {
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	names := map[string]string{}
	for rows.Next() {
		var x fact
		var model string
		if err := rows.Scan(&x.ts, &x.sid, &model, &x.tool, &x.sum.Prompts, &x.sum.ToolCalls, &x.sum.Calls,
			&x.sum.Input, &x.sum.Cached, &x.sum.Output); err != nil {
			return err
		}
		name, ok := names[model]
		if !ok {
			name = modelName(model)
			names[model] = name
		}
		x.model = name
		fn(&x)
	}
	return rows.Err()
}

// Stats is Metrics for one grouping, as a table: times in order, everything else with the
// most output first.
func (r *Reader) Stats(ctx context.Context, by []string, f store.Filter) (*store.Result, error) {
	if len(by) == 0 {
		by = []string{"agent", "machine"}
	}
	res, err := r.Metrics(ctx, f, [][]string{by})
	if err != nil {
		return nil, err
	}
	gs := res[0]
	switch by[0] {
	case "day", "week", "month", "weekday", "hour":
	default:
		sort.SliceStable(gs, func(a, b int) bool {
			if gs[a].Output != gs[b].Output {
				return gs[a].Output > gs[b].Output
			}
			return gs[a].ToolCalls > gs[b].ToolCalls
		})
	}
	out := &store.Result{Columns: append(slices.Clone(by), "sessions", "prompts", "tool_calls", "model_calls", "input_tokens", "cached_input_tokens", "output_tokens"), Rows: [][]any{}}
	for _, g := range gs {
		row := make([]any, 0, len(out.Columns))
		for _, k := range g.Keys {
			row = append(row, k)
		}
		out.Rows = append(out.Rows, append(row, g.Sessions, g.Prompts, g.ToolCalls, g.Calls, g.Input, g.Cached, g.Output))
	}
	return out, nil
}

// WriteCSV writes a result as CSV.
func WriteCSV(w io.Writer, r *store.Result) error {
	c := csv.NewWriter(w)
	c.Write(r.Columns)
	for _, row := range r.Rows {
		rec := make([]string, len(row))
		for i, v := range row {
			if v != nil {
				rec[i] = fmt.Sprint(v)
			}
		}
		c.Write(rec)
	}
	c.Flush()
	return c.Error()
}
