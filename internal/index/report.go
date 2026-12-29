package index

import (
	"context"
	"database/sql/driver"
	"fmt"
	"math"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/happytoolin/agentlog/internal/store"
)

// Reports are what Report can show, with what each is grouped by when nothing is asked.
var Reports = map[string][]string{
	"usage":    {"agent", "machine"},
	"cost":     {"model"},
	"turns":    {"agent"},
	"tools":    {"tool"},
	"errors":   {"agent"},
	"context":  {"agent"},
	"limits":   {"day"},
	"runs":     {"agent"},
	"threads":  {"origin"},
	"requests": {"source"},
}

// ReportNames lists the reports in the order in which to explain them.
var ReportNames = []string{"usage", "cost", "turns", "tools", "errors", "context", "limits", "runs", "threads", "requests"}

// Report returns one kind of statistics as a table, grouped by dimensions: times in order,
// everything else with the most first.
func (r *Reader) Report(ctx context.Context, show string, by []string, f store.Filter) (*store.Result, error) {
	show = first(show, "usage")
	def, ok := Reports[show]
	if !ok {
		return nil, fmt.Errorf("show %q: use %s", show, strings.Join(ReportNames, ", "))
	}
	if len(by) == 0 {
		by = def
	}
	if show == "usage" || show == "cost" {
		return r.amounts(ctx, show, by, f)
	}
	c, err := r.scope(ctx, f, by)
	if err != nil {
		return nil, err
	}
	t := &tally{by: by, scope: c, groups: map[string]*numbers{}}
	if slices.Contains(by, "effort") {
		if t.efforts, err = readSettings(ctx, c.db, "effort"); err != nil {
			return nil, err
		}
	}
	if slices.Contains(by, "model") {
		if t.last, err = lastModels(ctx, c); err != nil {
			return nil, err
		}
	}
	var out *store.Result
	switch show {
	case "turns":
		out, err = t.turns(ctx)
	case "tools":
		out, err = t.tools(ctx)
	case "errors":
		out, err = t.errors(ctx)
	case "context":
		out, err = t.context(ctx)
	case "limits":
		out, err = t.limits(ctx)
	case "runs":
		out, err = t.runs(ctx)
	case "threads":
		out, err = t.threads(ctx)
	case "requests":
		out, err = t.requests(ctx)
	}
	return out, err
}

// Stats is Report for the numbers that most questions are about.
func (r *Reader) Stats(ctx context.Context, by []string, f store.Filter) (*store.Result, error) {
	return r.Report(ctx, "usage", by, f)
}

func isTime(dim string) bool {
	return slices.Contains([]string{"day", "week", "month", "weekday", "hour"}, dim)
}

// amounts are the reports made of Metrics.
func (r *Reader) amounts(ctx context.Context, show string, by []string, f store.Filter) (*store.Result, error) {
	res, unpriced, err := r.metrics(ctx, f, [][]string{by})
	if err != nil {
		return nil, err
	}
	gs := res[0]
	if !isTime(by[0]) {
		sort.SliceStable(gs, func(a, b int) bool {
			if show == "cost" && gs[a].Cost != gs[b].Cost {
				return gs[a].Cost > gs[b].Cost
			}
			if gs[a].Output != gs[b].Output {
				return gs[a].Output > gs[b].Output
			}
			return gs[a].ToolCalls > gs[b].ToolCalls
		})
	}
	cols := []string{"sessions", "prompts", "tool_calls", "model_calls", "input_tokens", "cached_input_tokens", "output_tokens", "total_tokens", "cost_usd"}
	if show == "cost" {
		cols = []string{"model_calls", "input_tokens", "cache_write_tokens", "cache_write_1h_tokens", "cached_input_tokens", "cache_hit_pct", "output_tokens", "total_tokens", "reasoning_tokens",
			"web_searches", "web_fetches", "cost_usd", "cache_saved_usd", "recorded_usd", "unpriced_tokens"}
	}
	out := &store.Result{Columns: append(slices.Clone(by), cols...), Rows: [][]any{}}
	for _, g := range gs {
		if show == "cost" && g.Calls == 0 {
			continue
		}
		row := make([]any, 0, len(out.Columns))
		for _, k := range g.Keys {
			row = append(row, k)
		}
		var cost, saved any = round(g.Cost, 4), round(g.Saved, 4)
		if g.Unpriced > 0 && g.Unpriced == g.Input+g.Cached+g.Output || g.Calls == 0 {
			cost, saved = nil, nil // not known, which is not the same as free
		}
		if show == "cost" {
			row = append(row, g.Calls, g.Input, g.Written, g.Written1, g.Cached, percent(g.Cached, g.Cached+g.Input), g.Output, g.Input+g.Cached+g.Output, g.Reasoning, g.Searches, g.Fetches,
				cost, saved, round(g.Recorded, 4), g.Unpriced)
		} else {
			row = append(row, g.Sessions, g.Prompts, g.ToolCalls, g.Calls, g.Input, g.Cached, g.Output, g.Input+g.Cached+g.Output, cost)
		}
		out.Rows = append(out.Rows, row)
	}
	if len(unpriced) > 0 {
		var names []string
		var n int64
		for m, t := range unpriced {
			names, n = append(names, m), n+t
		}
		sort.Slice(names, func(a, b int) bool { return unpriced[names[a]] > unpriced[names[b]] })
		more := ""
		if len(names) > 5 {
			names, more = names[:5], ", …"
		}
		out.Note = fmt.Sprintf("cost_usd leaves out %d tokens of models without a known price: %s%s", n, strings.Join(names, ", "), more)
	}
	return out, nil
}

func round(v float64, digits int) float64 {
	p := math.Pow10(digits)
	return math.Round(v*p) / p
}

func percent(n, of int64) any {
	if of == 0 {
		return nil
	}
	return round(100*float64(n)/float64(of), 1)
}

// numbers are what a report collects for one group.
type numbers struct {
	keys  []string
	count map[string]int64
	times map[string][]int64 // in milliseconds
	text  string
	last  int64
}

// spread returns the middle of some times, the time that nine of ten do not pass, and the
// longest, in seconds.
func (n *numbers) spread(name string) []any {
	t := n.times[name]
	if len(t) == 0 {
		return []any{nil, nil, nil}
	}
	slices.Sort(t)
	at := func(p float64) float64 { return round(float64(t[int(p*float64(len(t)-1))])/1000, 2) }
	return []any{at(0.5), at(0.9), at(1)}
}

func (n *numbers) time(name string, ms int64) {
	if ms >= 0 {
		n.times[name] = append(n.times[name], ms)
	}
}

type tally struct {
	*scope
	by      []string
	groups  map[string]*numbers
	efforts map[int64]settings
	last    map[int64]string
}

// group returns the numbers of the group of a sample, or nil. more are keys of the report itself.
func (t *tally) group(x sample, more ...string) *numbers {
	s := t.sessions[x.sid]
	if s == nil {
		return nil
	}
	x.effort, x.model = t.efforts[x.sid].at(x.ts), t.last[x.sid]
	keys, ok := x.keys(t.by, s, nil)
	if !ok {
		return nil
	}
	keys = append(keys, more...)
	id := strings.Join(keys, "\x00")
	n := t.groups[id]
	if n == nil {
		n = &numbers{keys: keys, count: map[string]int64{}, times: map[string][]int64{}}
		t.groups[id] = n
	}
	return n
}

// row is a fact as it is in the index.
type factRow struct {
	fact
	sid, ts int64
}

// facts calls fn once for each fact of some kinds.
func (t *tally) facts(ctx context.Context, fn func(factRow), kinds ...factKind) error {
	var in []string
	for _, k := range kinds {
		in = append(in, fmt.Sprint(int(k)))
	}
	type id struct {
		kind factKind
		key  int64
	}
	seen := map[id]struct{}{}
	opt := func(v driver.Value) int64 {
		if v == nil {
			return -1
		}
		return num(v)
	}
	// Of a T3 thread, the last row counts; of everything else, the first.
	return eachRow(ctx, t.db, `SELECT d.sid, d.ts, d.kind, d.key, d.name, d.ok, d.a, d.b, d.c, d.note FROM facts d JOIN ses s ON s.id = d.sid
		WHERE d.kind IN (`+strings.Join(in, ", ")+`) AND `+t.where+` ORDER BY CASE d.kind WHEN 13 THEN -d.id ELSE d.ts END`, t.args, func(v []driver.Value) {
		f := factRow{fact{factKind(num(v[2])), num(v[3]), str(v[4]), int(opt(v[5])), opt(v[6]), opt(v[7]), num(v[8]), str(v[9])}, num(v[0]), num(v[1])}
		if _, ok := seen[id{f.kind, f.key}]; ok {
			return
		}
		seen[id{f.kind, f.key}] = struct{}{}
		fn(f)
	})
}

// result makes the table. row returns the values of a group after its keys, and what to sort by.
func (t *tally) result(more []string, cols []string, row func(*numbers) ([]any, int64)) *store.Result {
	out := &store.Result{Columns: slices.Concat(t.by, more, cols), Rows: [][]any{}}
	type line struct {
		n    *numbers
		vals []any
		rank int64
	}
	var lines []line
	for _, n := range t.groups {
		vals, rank := row(n)
		lines = append(lines, line{n, vals, rank})
	}
	sort.Slice(lines, func(a, b int) bool {
		if x, y := lines[a], lines[b]; !isTime(t.by[0]) && x.rank != y.rank {
			return x.rank > y.rank
		}
		return strings.Join(lines[a].n.keys, "\x00") < strings.Join(lines[b].n.keys, "\x00")
	})
	for _, l := range lines {
		r := make([]any, 0, len(out.Columns))
		for _, k := range l.n.keys {
			r = append(r, k)
		}
		out.Rows = append(out.Rows, append(r, l.vals...))
	}
	return out
}

func lastModels(ctx context.Context, c *scope) (map[int64]string, error) {
	out := map[int64]string{}
	err := eachRow(ctx, c.db, "SELECT id, model FROM ses WHERE model IS NOT NULL", nil, func(v []driver.Value) { out[num(v[0])] = c.models[num(v[1])] })
	return out, err
}

func (t *tally) turns(ctx context.Context) (*store.Result, error) {
	err := t.facts(ctx, func(f factRow) {
		if n := t.group(sample{sid: f.sid, ts: f.ts}); n != nil {
			n.count["all"]++
			n.count[f.name]++
			if f.a > 0 {
				n.time("turn", f.a)
			}
			if f.b > 0 {
				n.time("first", f.b)
			}
		}
	}, factTurn)
	out := t.result(nil, []string{"turns", "completed", "failed", "aborted", "median_s", "p90_s", "longest_s", "first_token_median_s", "first_token_p90_s"}, func(n *numbers) ([]any, int64) {
		row := append([]any{n.count["all"], n.count["completed"], n.count["failed"], n.count["aborted"]}, n.spread("turn")...)
		return append(row, n.spread("first")[:2]...), n.count["all"]
	})
	out.Note = "Codex records every turn. Claude Code records few, and pi only aborted ones: for sessions in T3 Code see the report runs"
	return out, err
}

func (t *tally) tools(ctx context.Context) (*store.Result, error) {
	type start struct {
		ts    int64
		name  string
		exact bool
	}
	starts := map[int64]start{}
	if err := t.facts(ctx, func(f factRow) {
		if s, ok := starts[f.key]; !ok || !s.exact {
			starts[f.key] = start{f.ts, first(f.name, s.name), f.kind == factStarted}
		}
	}, factCall, factStarted); err != nil {
		return nil, err
	}
	err := t.facts(ctx, func(f factRow) {
		s, ok := starts[f.key]
		if ok && f.a < 0 && s.ts > 0 && f.ts >= s.ts {
			f.a = f.ts - s.ts
		}
		n := t.group(sample{sid: f.sid, ts: f.ts, tool: first(f.name, s.name)})
		if n == nil {
			return
		}
		n.count["all"]++
		if f.ok == 0 {
			n.count["failed"]++
		}
		n.time("run", f.a)
	}, factResult)
	out := t.result(nil, []string{"finished", "failed", "failed_pct", "median_s", "p90_s", "longest_s", "total_h"}, func(n *numbers) ([]any, int64) {
		var sum int64
		for _, ms := range n.times["run"] {
			sum += ms
		}
		row := append([]any{n.count["all"], n.count["failed"], percent(n.count["failed"], n.count["all"])}, n.spread("run")...)
		return append(row, round(float64(sum)/3.6e6, 2)), n.count["all"]
	})
	out.Note = "For Claude Code the time counts from the request of the tool, with the wait for your approval, unless its start is recorded. Calls that run at once each count in total_h"
	return out, err
}

func (t *tally) errors(ctx context.Context) (*store.Result, error) {
	err := t.facts(ctx, func(f factRow) {
		if n := t.group(sample{sid: f.sid, ts: f.ts}, f.name); n != nil {
			n.count["all"]++
			if f.ts >= n.last {
				n.last, n.text = f.ts, f.note
			}
		}
	}, factError)
	return t.result([]string{"error"}, []string{"times", "last", "last_message"}, func(n *numbers) ([]any, int64) {
		return []any{n.count["all"], fmtTS(n.last), oneLine(n.text, 160)}, n.count["all"]
	}), err
}

func (t *tally) context(ctx context.Context) (*store.Result, error) {
	err := eachRow(ctx, t.db, `SELECT d.sid, d.ts, d.used, d.size FROM usage d JOIN ses s ON s.id = d.sid WHERE d.used > 0 AND `+t.where, t.args, func(v []driver.Value) {
		used, size := num(v[2]), num(v[3])
		if n := t.group(sample{sid: num(v[0]), ts: num(v[1])}); n != nil {
			n.count["most"] = max(n.count["most"], used)
			if size > 0 {
				n.count["full"] = max(n.count["full"], min(1000, 1000*used/size)) // the last answer can go over it
			}
		}
	})
	if err != nil {
		return nil, err
	}
	var all []factRow
	if err := t.facts(ctx, func(f factRow) { all = append(all, f) }, factCompact); err != nil {
		return nil, err
	}
	for _, f := range all {
		n := t.group(sample{sid: f.sid, ts: f.ts})
		if n == nil {
			continue
		}
		// Codex does not say how large the context was: take the model calls around it.
		if f.a <= 0 {
			t.db.QueryRowContext(ctx, "SELECT used FROM usage WHERE sid = ? AND ts <= ? AND used > 0 ORDER BY ts DESC LIMIT 1", f.sid, f.ts).Scan(&f.a)
		}
		if f.b <= 0 {
			t.db.QueryRowContext(ctx, "SELECT used FROM usage WHERE sid = ? AND ts > ? AND used > 0 ORDER BY ts LIMIT 1", f.sid, f.ts).Scan(&f.b)
		}
		n.count["compactions"]++
		if f.name == "manual" {
			n.count["manual"]++
		}
		if f.a > 0 && f.b > 0 {
			n.count["pairs"]++
			n.count["before"] += f.a
			n.count["after"] += f.b
		}
		if f.c > 0 {
			n.time("compact", f.c)
		}
	}
	return t.result(nil, []string{"most_tokens", "fullest_pct", "compactions", "manual", "avg_tokens_before", "avg_tokens_after", "median_s"}, func(n *numbers) ([]any, int64) {
		var full, before, after any
		if x := n.count["full"]; x > 0 {
			full = float64(x) / 10
		}
		if p := n.count["pairs"]; p > 0 {
			before, after = n.count["before"]/p, n.count["after"]/p
		}
		return []any{n.count["most"], full, n.count["compactions"], n.count["manual"], before, after, n.spread("compact")[0]}, n.count["compactions"]
	}), nil
}

func (t *tally) limits(ctx context.Context) (*store.Result, error) {
	err := t.facts(ctx, func(f factRow) {
		window := fmt.Sprintf("%gh", round(float64(f.b)/60, 1))
		if f.b >= 1440 {
			window = fmt.Sprintf("%gd", round(float64(f.b)/1440, 1))
		}
		if n := t.group(sample{sid: f.sid, ts: f.ts}, f.name, window); n != nil {
			n.count["most"] = max(n.count["most"], f.a)
			if f.ts >= n.last {
				n.last, n.count["now"], n.count["resets"] = f.ts, f.a, f.c
			}
		}
	}, factQuota)
	out := t.result([]string{"limit", "window"}, []string{"highest_used_pct", "last_used_pct", "resets"}, func(n *numbers) ([]any, int64) {
		var resets any
		if x := n.count["resets"]; x > 0 {
			resets = fmtTS(x)
		}
		return []any{float64(n.count["most"]) / 10, float64(n.count["now"]) / 10, resets}, n.count["most"]
	})
	out.Note = "Only Codex records how much of a limit is used"
	return out, err
}

func (t *tally) runs(ctx context.Context) (*store.Result, error) {
	err := t.facts(ctx, func(f factRow) {
		n := t.group(sample{sid: f.sid, ts: f.ts})
		switch {
		case n == nil:
		case f.kind == factWait:
			n.time("wait", f.a)
		default:
			n.count["all"]++
			n.count[f.name]++
			n.time("queue", f.a)
			n.time("work", f.b)
		}
	}, factRun, factWait)
	out := t.result(nil, []string{"runs", "completed", "failed", "cancelled", "interrupted", "median_s", "p90_s", "longest_s", "queued_median_s", "queued_p90_s", "waits_for_you", "waited_median_s", "waited_total_h"},
		func(n *numbers) ([]any, int64) {
			var sum int64
			for _, ms := range n.times["wait"] {
				sum += ms
			}
			row := append([]any{n.count["all"], n.count["completed"], n.count["failed"], n.count["cancelled"], n.count["interrupted"]}, n.spread("work")...)
			row = append(row, n.spread("queue")[:2]...)
			return append(row, len(n.times["wait"]), n.spread("wait")[0], round(float64(sum)/3.6e6, 2)), n.count["all"]
		})
	out.Note = "Only of sessions in T3 Code (source t3). A run is one turn; its time includes the waits for your answer"
	return out, err
}

func (t *tally) threads(ctx context.Context) (*store.Result, error) {
	err := t.facts(ctx, func(f factRow) {
		if n := t.group(sample{sid: f.sid, ts: f.ts}); n != nil {
			n.count["all"]++
			if f.a > 0 {
				n.count["settled"]++
			}
			if f.b > 0 {
				n.count["archived"]++
			}
			if f.note != "" {
				n.count["model "+f.note]++
			}
		}
	}, factThread)
	out := t.result(nil, []string{"threads", "settled", "archived", "models"}, func(n *numbers) ([]any, int64) {
		var models []string
		for k := range n.count {
			if m, ok := strings.CutPrefix(k, "model "); ok {
				models = append(models, m)
			}
		}
		sort.Slice(models, func(a, b int) bool {
			x, y := n.count["model "+models[a]], n.count["model "+models[b]]
			return x > y || x == y && models[a] < models[b]
		})
		return []any{n.count["all"], n.count["settled"], n.count["archived"], strings.Join(models[:min(3, len(models))], ", ")}, n.count["all"]
	})
	out.Note = "Only of sessions in T3 Code (source t3). Its threads have no time here, so --since leaves them out"
	return out, err
}

func (t *tally) requests(ctx context.Context) (*store.Result, error) {
	var from, to int64
	err := t.facts(ctx, func(f factRow) {
		if from == 0 {
			from = f.ts
		}
		to = f.ts
		if n := t.group(sample{sid: f.sid, ts: f.ts, source: f.name}); n != nil {
			n.count["all"]++
		}
	}, factRequest)
	out := t.result(nil, []string{"requests"}, func(n *numbers) ([]any, int64) { return []any{n.count["all"]}, n.count["all"] })
	if from > 0 {
		out.Note = fmt.Sprintf("What Claude Code sent its API requests for, recorded from %s to %s", time.UnixMilli(from).Format("2006-01-02"), time.UnixMilli(to).Format("2006-01-02"))
	}
	return out, err
}
