package index

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"encoding/csv"
	"errors"
	"fmt"
	"hash/maphash"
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
	models, err := modelNames(ctx, db)
	if err != nil {
		return nil, err
	}
	// Each query reads its table once and sums drops the repeats: letting SQLite group a
	// million rows means sorting them, which takes several times as long. Together they use
	// all connections of the reader but one.
	var wg sync.WaitGroup
	found := make([]map[bucket]*Group, 3)
	errs := make([]error, len(found))
	for i, read := range []func() (map[bucket]*Group, error){
		func() (map[bucket]*Group, error) { return modelCalls(ctx, db, w, args) },
		func() (map[bucket]*Group, error) { return prompts(ctx, db, w, args) },
		func() (map[bucket]*Group, error) { return toolCalls(ctx, db, w, args) },
	} {
		wg.Go(func() { found[i], errs[i] = read() })
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, err
	}
	for _, m := range found {
		for b, g := range m {
			add(&fact{sid: b.sid, ts: b.quarter * quarter, model: models[b.model], tool: b.tool, sum: *g})
		}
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

// quarter is 15 minutes in milliseconds. Every time zone is a whole number of quarters from
// UTC, so a quarter is always within one hour and one day.
const quarter = 900_000

// bucket is what facts are added up by before they are grouped.
type bucket struct {
	sid, quarter, model int64
	tool                string
}

func in(m map[bucket]*Group, sid, ts, model int64, tool string) *Group {
	b := bucket{sid, ts / quarter, model, tool}
	if ts > 0 && b.quarter == 0 {
		b.quarter = 1 // 0 is for events without a time
	}
	g := m[b]
	if g == nil {
		g = &Group{}
		m[b] = g
	}
	return g
}

// modelCalls adds up the tokens. Agents write one call on several lines and copy lines into
// other sessions: a call belongs to its first line, with the most tokens of any line.
func modelCalls(ctx context.Context, db *sql.DB, where string, args []any) (map[bucket]*Group, error) {
	type call struct{ ts, sid, model, input, cached, output int64 }
	var calls []call
	known := map[int64]int32{} // position in calls
	err := eachRow(ctx, db, `SELECT d.call, d.ts, d.sid, d.model, d.input, d.cached, d.output FROM usage d JOIN ses s ON s.id = d.sid
		WHERE d.input + d.cached + d.output > 0 AND NOT (d.running AND s.exact) AND `+where, args, func(v []driver.Value) {
		x := call{num(v[1]), num(v[2]), num(v[3]), num(v[4]), num(v[5]), num(v[6])}
		i, ok := known[num(v[0])]
		if !ok {
			known[num(v[0])] = int32(len(calls))
			calls = append(calls, x)
			return
		}
		c := &calls[i]
		if x.ts < c.ts {
			c.ts, c.sid, c.model = x.ts, x.sid, x.model
		}
		c.input, c.cached, c.output = max(c.input, x.input), max(c.cached, x.cached), max(c.output, x.output)
	})
	out := map[bucket]*Group{}
	for _, c := range calls {
		g := in(out, c.sid, c.ts, c.model, "")
		g.Calls++
		g.Input += c.input
		g.Cached += c.cached
		g.Output += c.output
	}
	return out, err
}

// said identifies a message or a tool call, which can be stored more than once. doc is only
// set for events without a time, which all count.
type said struct {
	ts, text, doc int64
	tool          string
}

// once reports whether it sees something for the first time. It keeps 64-bit hashes, which
// take a fraction of the memory: there are millions.
type once struct {
	seed maphash.Seed
	seen map[uint64]struct{}
}

func newOnce() *once { return &once{maphash.MakeSeed(), map[uint64]struct{}{}} }

func (o *once) first(x said) bool {
	h, n := maphash.Comparable(o.seed, x), len(o.seen)
	o.seen[h] = struct{}{}
	return len(o.seen) > n
}

func prompts(ctx context.Context, db *sql.DB, where string, args []any) (map[bucket]*Group, error) {
	seen, out := newOnce(), map[bucket]*Group{}
	err := eachRow(ctx, db, `SELECT d.ts, d.text_id, CASE d.ts WHEN 0 THEN d.id ELSE 0 END, d.sid, s.sub = 0 AND NOT `+isHelperSQL+`
		FROM docs d JOIN ses s ON s.id = d.sid WHERE d.kind = 1 AND d.role = 'user' AND d.sub = 0 AND `+where, args, func(v []driver.Value) {
		k := said{ts: num(v[0]), text: num(v[1]), doc: num(v[2])}
		if seen.first(k) {
			in(out, num(v[3]), k.ts, 0, "").Prompts += num(v[4])
		}
	})
	return out, err
}

func toolCalls(ctx context.Context, db *sql.DB, where string, args []any) (map[bucket]*Group, error) {
	seen, out := newOnce(), map[bucket]*Group{}
	names := map[string]string{} // one copy of each name
	// pi names the tool on its output too.
	err := eachRow(ctx, db, `SELECT d.ts, d.text_id, CASE d.ts WHEN 0 THEN d.id ELSE 0 END, d.sid, d.model, d.tool
		FROM docs d JOIN ses s ON s.id = d.sid
		WHERE d.tool <> '' AND d.kind = 3 AND d.role NOT IN ('toolResult', 'tool') AND `+where, args, func(v []driver.Value) {
		tool, _ := v[5].(string)
		if n, ok := names[tool]; ok {
			tool = n
		} else {
			names[tool] = tool
		}
		k := said{num(v[0]), num(v[1]), num(v[2]), tool}
		if seen.first(k) {
			in(out, num(v[3]), k.ts, num(v[4]), tool).ToolCalls++
		}
	})
	return out, err
}

func num(v driver.Value) int64 {
	n, _ := v.(int64) // NULL is 0
	return n
}

// modelNames returns the name to show for each model id.
func modelNames(ctx context.Context, db *sql.DB) (map[int64]string, error) {
	rows, err := db.QueryContext(ctx, "SELECT id, name FROM models")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]string{}
	for rows.Next() {
		var id int64
		var name string
		if err := rows.Scan(&id, &name); err != nil {
			return nil, err
		}
		out[id] = modelName(name)
	}
	return out, rows.Err()
}

// eachRow calls fn with every row of a query. It reads from the driver itself, because Scan
// of database/sql turns every number into text and back. The values are only valid in fn.
func eachRow(ctx context.Context, db *sql.DB, q string, args []any, fn func([]driver.Value)) error {
	conn, err := db.Conn(ctx)
	if err != nil {
		return err
	}
	defer conn.Close()
	return conn.Raw(func(dc any) error {
		named := make([]driver.NamedValue, len(args))
		for i, a := range args {
			v, err := driver.DefaultParameterConverter.ConvertValue(a)
			if err != nil {
				return err
			}
			named[i] = driver.NamedValue{Ordinal: i + 1, Value: v}
		}
		rows, err := dc.(driver.QueryerContext).QueryContext(ctx, q, named)
		if err != nil {
			return err
		}
		defer rows.Close()
		vals := make([]driver.Value, len(rows.Columns()))
		for {
			if err := rows.Next(vals); err == io.EOF {
				return ctx.Err()
			} else if err != nil {
				return err
			}
			fn(vals)
		}
	})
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
