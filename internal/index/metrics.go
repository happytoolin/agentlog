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
	"slices"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/happytoolin/agentlog/internal/prices"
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

	Written   int64   `json:"cache_write_tokens"`    // the part of Input that was written to a cache
	Written1  int64   `json:"cache_write_1h_tokens"` // the part of Written that stays for an hour
	Reasoning int64   `json:"reasoning_tokens"`      // the part of Output that was reasoning, if the agent says so
	Searches  int64   `json:"web_searches"`
	Fetches   int64   `json:"web_fetches"`
	Cost      float64 `json:"cost_usd"`        // through the API, at the prices of the day
	Saved     float64 `json:"cache_saved_usd"` // how much more it would cost without a cache
	Recorded  float64 `json:"recorded_usd"`    // what the agent itself wrote down
	Unpriced  int64   `json:"unpriced_tokens"` // of models without a known price: not in Cost

	sids map[int64]struct{}
}

// add adds the numbers of x, all but the sessions.
func (g *Group) add(x *Group) {
	g.Prompts += x.Prompts
	g.ToolCalls += x.ToolCalls
	g.Calls += x.Calls
	g.Input += x.Input
	g.Cached += x.Cached
	g.Output += x.Output
	g.Written += x.Written
	g.Written1 += x.Written1
	g.Reasoning += x.Reasoning
	g.Searches += x.Searches
	g.Fetches += x.Fetches
	g.Cost += x.Cost
	g.Saved += x.Saved
	g.Recorded += x.Recorded
	g.Unpriced += x.Unpriced
}

// Dimensions are what Metrics can group by.
var Dimensions = []string{"agent", "machine", "model", "project", "branch", "tool", "day", "week", "month", "weekday", "hour", "session",
	"root", "pr", "effort", "tier", "origin", "source"}

// sample is something to count, and what it can be grouped by.
type sample struct {
	sid, ts                           int64
	model, tool, effort, tier, source string
}

type sesDims struct {
	agent, machine, cwd, branch, id string
	own                             bool   // the user started it
	root                            string // the session of the user that it belongs to, itself or the one that started it
	origin                          string // what created its T3 Code thread
	prs                             []pull // in the order of time
}

// pull is a pull request that a session linked, and when.
type pull struct {
	url string
	ts  int64
}

// pr is the pull request that work at a time belongs to: the next one that the session links,
// or its last.
func (s *sesDims) pr(ts int64) string {
	for _, p := range s.prs {
		if p.ts >= ts {
			return p.url
		}
	}
	if n := len(s.prs); n > 0 {
		return s.prs[n-1].url
	}
	return ""
}

// key is the value of a dimension, or "" if the sample has none.
func (f *sample) key(dim string, s *sesDims) string {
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
	case "root":
		return s.root
	case "pr":
		return s.pr(f.ts)
	case "origin":
		return s.origin
	case "effort":
		return f.effort
	case "tier":
		return f.tier
	case "source":
		return f.source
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

// canBeEmpty are the dimensions for which a group without a value is worth showing.
var canBeEmpty = []string{"project", "branch", "origin", "source", "effort", "pr"}

func checkDims(dims []string) error {
	for _, d := range dims {
		if !slices.Contains(Dimensions, d) {
			return fmt.Errorf("group by %q: use %s", d, strings.Join(Dimensions, ", "))
		}
	}
	return nil
}

// keys returns the group of a sample, or false if it does not belong in any.
func (f *sample) keys(dims []string, s *sesDims, out []string) ([]string, bool) {
	for _, d := range dims {
		k := f.key(d, s)
		if k == "" && !slices.Contains(canBeEmpty, d) {
			return nil, false // a prompt has no model, for example
		}
		out = append(out, k)
	}
	return out, true
}

// scope is what every kind of statistics starts with: the condition for the rows (alias d) and
// sessions (alias s) that a filter selects, and the sessions themselves.
type scope struct {
	db       *sql.DB
	where    string
	args     []any
	sessions map[int64]*sesDims
	models   map[int64]string
}

func (r *Reader) scope(ctx context.Context, f store.Filter, dims []string) (*scope, error) {
	if err := checkDims(dims); err != nil {
		return nil, err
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
	f.Since, f.Until = localDay(f.Since, false), localDay(f.Until, true)
	w, args, err := filterSQL(f, false)
	if err != nil {
		return nil, err
	}
	hidden, err := r.hiddenSQL(ctx, db)
	if err != nil {
		return nil, err
	}
	c := &scope{db: db, where: w + " AND " + hidden, args: args}
	if c.sessions, err = readSessions(ctx, db, dims); err != nil {
		return nil, err
	}
	c.models, err = modelNames(ctx, db)
	return c, err
}

// localDay makes a date the start or the end of that day here, because the days of the
// statistics are local too. It leaves all other times as they are.
func localDay(s string, end bool) string {
	t, err := time.ParseInLocation(time.DateOnly, strings.TrimSpace(s), time.Local)
	if err != nil {
		return s
	}
	if end {
		t = t.AddDate(0, 0, 1).Add(-time.Millisecond)
	}
	return t.Format(time.RFC3339Nano)
}

// readSessions reads the sessions, with what the dimensions need to know about them.
func readSessions(ctx context.Context, db *sql.DB, dims []string) (map[int64]*sesDims, error) {
	out := map[int64]*sesDims{}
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
		s.root = s.id
		out[id] = s
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}
	if slices.Contains(dims, "origin") {
		err = eachRow(ctx, db, "SELECT d.sid, d.name FROM facts d WHERE d.kind = ? ORDER BY d.id", []any{int(factThread)}, func(v []driver.Value) {
			if s := out[num(v[0])]; s != nil {
				s.origin = str(v[1])
			}
		})
	}
	pr := slices.Contains(dims, "pr")
	if err != nil || !pr && !slices.Contains(dims, "root") {
		return out, err
	}
	if pr {
		err = eachRow(ctx, db, "SELECT d.sid, d.name, d.c FROM facts d WHERE d.kind = ? ORDER BY d.c", []any{int(factPR)}, func(v []driver.Value) {
			if s := out[num(v[0])]; s != nil {
				s.prs = append(s.prs, pull{str(v[1]), num(v[2])})
			}
		})
		if err != nil {
			return nil, err
		}
	}
	parent := map[int64]int64{}
	err = eachRow(ctx, db, `SELECT l.sid, p.id FROM links l JOIN ses p ON p.session = l.parent AND p.agent = l.parent_agent
		WHERE p.id <> l.sid AND p.events > 0 ORDER BY l.sid, p.id DESC`, nil, func(v []driver.Value) { parent[num(v[0])] = num(v[1]) })
	for id, s := range out {
		up := id
		for range 32 { // links can go in a circle
			p, ok := parent[up]
			if !ok || out[p] == nil {
				break
			}
			up = p
			if len(s.prs) == 0 {
				s.prs = out[p].prs // a helper works on what the session that started it works on
			}
		}
		s.root = out[up].id
	}
	return out, err
}

// Metrics adds up the sessions, prompts, tool calls, tokens and costs that f selects, once per
// grouping in by. A model call counts once, however often its lines are stored.
func (r *Reader) Metrics(ctx context.Context, f store.Filter, by [][]string) ([][]*Group, error) {
	out, _, err := r.metrics(ctx, f, by)
	return out, err
}

// metrics is Metrics. It also returns the tokens of each model without a known price.
func (r *Reader) metrics(ctx context.Context, f store.Filter, by [][]string) ([][]*Group, map[string]int64, error) {
	c, err := r.scope(ctx, f, slices.Concat(by...))
	if err != nil {
		return nil, nil, err
	}
	known, err := r.priceList()
	if err != nil {
		return nil, nil, err
	}
	groups := make([]map[string]*Group, len(by))
	for i := range groups {
		groups[i] = map[string]*Group{}
	}
	buf := make([]string, 0, 4)
	add := func(x *sample, sum *Group) {
		s := c.sessions[x.sid]
		if s == nil {
			return
		}
		for i, dims := range by {
			keys, ok := x.keys(dims, s, buf[:0])
			if !ok {
				continue
			}
			id := strings.Join(keys, "\x00")
			g := groups[i][id]
			if g == nil {
				g = &Group{Keys: append([]string{}, keys...), sids: map[int64]struct{}{}}
				groups[i][id] = g
			}
			g.add(sum)
			if s.own {
				g.sids[x.sid] = struct{}{}
			}
		}
	}
	// Each query reads its table once and sums drops the repeats: letting SQLite group a
	// million rows means sorting them, which takes several times as long. Together they use
	// all connections of the reader but one.
	var wg sync.WaitGroup
	found := make([]map[bucket]*Group, 3)
	errs := make([]error, len(found))
	for i, read := range []func() (map[bucket]*Group, error){
		func() (map[bucket]*Group, error) { return c.modelCalls(ctx, known) },
		func() (map[bucket]*Group, error) { return prompts(ctx, c.db, c.where, c.args) },
		func() (map[bucket]*Group, error) { return toolCalls(ctx, c.db, c.where, c.args) },
	} {
		wg.Go(func() { found[i], errs[i] = read() })
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return nil, nil, err
	}
	unpriced := map[string]int64{}
	for _, m := range found {
		for b, g := range m {
			x := sample{sid: b.sid, ts: b.quarter * quarter, model: c.models[b.model], tool: b.tool, effort: b.effort, tier: b.tier, source: b.source}
			add(&x, g)
			if g.Unpriced > 0 {
				unpriced[first(x.model, "not recorded")] += g.Unpriced
			}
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
	return out, unpriced, nil
}

// quarter is 15 minutes in milliseconds. Every time zone is a whole number of quarters from
// UTC, so a quarter is always within one hour and one day.
const quarter = 900_000

// bucket is what facts are added up by before they are grouped.
type bucket struct {
	sid, quarter, model        int64
	tool, effort, tier, source string
}

func in(m map[bucket]*Group, sid, ts, model int64, tool string) *Group {
	return inBucket(m, bucket{sid: sid, model: model, tool: tool}, ts)
}

// inBucket returns the group of b at a time.
func inBucket(m map[bucket]*Group, b bucket, ts int64) *Group {
	b.quarter = ts / quarter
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

// webSearch is what a web search by the provider costs, at Anthropic and at OpenAI. Reading a
// page costs only its tokens.
const webSearch = 0.01

// settings are the values of one setting in a session, by the time from which each held.
type settings []struct {
	ts    int64
	value string
}

func (s settings) at(ts int64) string {
	i := sort.Search(len(s), func(i int) bool { return s[i].ts > ts })
	if i == 0 {
		return ""
	}
	return s[i-1].value
}

// readSettings returns the values of a setting for each session that recorded it.
func readSettings(ctx context.Context, db *sql.DB, name string) (map[int64]settings, error) {
	out := map[int64]settings{}
	err := eachRow(ctx, db, "SELECT d.sid, d.ts, d.note FROM facts d WHERE d.kind = ? AND d.name = ? ORDER BY d.ts", []any{int(factSetting), name}, func(v []driver.Value) {
		sid, value := num(v[0]), str(v[2])
		if s := out[sid]; len(s) == 0 || s[len(s)-1].value != value {
			out[sid] = append(s, struct {
				ts    int64
				value string
			}{num(v[1]), value})
		}
	})
	return out, err
}

// modelCalls adds up the tokens. Agents write one call on several lines and copy lines into
// other sessions: a call belongs to its first line, with the most tokens of any line.
func (c *scope) modelCalls(ctx context.Context, known *prices.History) (map[bucket]*Group, error) {
	type call struct {
		ts, sid, model, input, cached, output, written, written1, reasoning, searches, fetches, request int64
		recorded                                                                                        float64
		effort                                                                                          string
		fast                                                                                            bool
	}
	efforts, err := readSettings(ctx, c.db, "effort")
	if err != nil {
		return nil, err
	}
	tiers, err := readSettings(ctx, c.db, "tier")
	if err != nil {
		return nil, err
	}
	sources, names := map[int64]string{}, map[string]string{} // names has one copy of each string
	same := func(v driver.Value) string {
		s := str(v)
		if n, ok := names[s]; ok {
			return n
		}
		names[s] = s
		return s
	}
	if err := eachRow(ctx, c.db, "SELECT d.key, d.name FROM facts d WHERE d.kind = ?", []any{int(factRequest)}, func(v []driver.Value) { sources[num(v[0])] = same(v[1]) }); err != nil {
		return nil, err
	}
	var calls []call
	seen := map[int64]int32{} // position in calls
	err = eachRow(ctx, c.db, `SELECT d.call, d.ts, d.sid, d.model, d.input, d.cached, d.output, d.written, d.written1, d.reasoning, d.searches, d.fetches, d.request, d.recorded, d.effort, d.fast
		FROM usage d JOIN ses s ON s.id = d.sid
		WHERE d.input + d.cached + d.output > 0 AND NOT (d.running AND s.exact > 0 AND CASE s.agent WHEN 'cursor' THEN d.ts <= s.exact ELSE d.ts >= s.exact END) AND `+c.where, c.args, func(v []driver.Value) {
		paid, _ := v[13].(float64)
		x := call{num(v[1]), num(v[2]), num(v[3]), num(v[4]), num(v[5]), num(v[6]), num(v[7]), num(v[8]), num(v[9]), num(v[10]), num(v[11]), num(v[12]), paid, same(v[14]), num(v[15]) > 0}
		i, ok := seen[num(v[0])]
		if !ok {
			seen[num(v[0])] = int32(len(calls))
			calls = append(calls, x)
			return
		}
		c := &calls[i]
		if x.ts < c.ts {
			c.ts, c.sid, c.model = x.ts, x.sid, x.model
		}
		c.input, c.cached, c.output = max(c.input, x.input), max(c.cached, x.cached), max(c.output, x.output)
		c.written, c.written1, c.reasoning = max(c.written, x.written), max(c.written1, x.written1), max(c.reasoning, x.reasoning)
		c.searches, c.fetches, c.recorded = max(c.searches, x.searches), max(c.fetches, x.fetches), max(c.recorded, x.recorded)
		c.request, c.effort, c.fast = max(c.request, x.request), first(c.effort, x.effort), c.fast || x.fast
	})
	type dated struct{ model, day int64 }
	price := map[dated]*prices.Price{}
	out := map[bucket]*Group{}
	for i := range calls {
		x := &calls[i]
		b := bucket{sid: x.sid, model: x.model, effort: x.effort, tier: "standard", source: sources[x.request]}
		if b.effort == "" {
			b.effort = efforts[x.sid].at(x.ts)
		}
		tier := tiers[x.sid].at(x.ts)
		priority := tier == "priority" || tier == "fast"
		if priority {
			b.tier = "priority"
		} else if x.fast {
			b.tier = "fast"
		}
		g := inBucket(out, b, x.ts)
		g.add(&Group{Calls: 1, Input: x.input, Cached: x.cached, Output: x.output, Written: x.written, Written1: x.written1, Reasoning: x.reasoning,
			Searches: x.searches, Fetches: x.fetches, Recorded: x.recorded})
		many := c.sessions[x.sid] != nil && c.sessions[x.sid].agent == "cursor" // it counts requests, not calls
		at := dated{x.model, x.ts / 86_400_000}
		p, ok := price[at]
		if !ok {
			p = known.At(c.models[x.model], time.UnixMilli(x.ts).UTC().Format("2006-01-02"))
			price[at] = p
		}
		if p == nil && many && x.recorded > 0 {
			g.Cost += x.recorded
			continue
		}
		if p == nil {
			g.Unpriced += x.input + x.cached + x.output
			continue
		}
		cost, saved := p.Cost(prices.Call{Input: x.input, Cached: x.cached, Written: x.written, Written1: x.written1, Output: x.output, Priority: priority, Fast: x.fast, Many: many})
		if many && x.recorded > 0 {
			cost = x.recorded
		}
		g.Cost += cost + float64(x.searches)*webSearch
		g.Saved += saved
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

func str(v driver.Value) string {
	s, _ := v.(string)
	return s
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
		out[id] = prices.Name(name)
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
