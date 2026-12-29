package index

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math"
	"os"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/happytoolin/agentlog/internal/deletions"
	"github.com/happytoolin/agentlog/internal/prices"
	"github.com/happytoolin/agentlog/internal/store"
)

// Reader answers queries from the index. It is safe for concurrent use and reopens the
// index when it was rebuilt.
type Reader struct {
	path  string
	root  string // the store, for its deletion lists
	mu    sync.Mutex
	db    *sql.DB
	fi    os.FileInfo
	del   deletions.Set
	stamp string
	links bool // the index has the links table (built by an older version: no)
	usage bool // it has models and context use

	dir    string // the state folder, for the prices
	prices *prices.History
	priced time.Time // when they were read
}

// NewReader returns a reader for the index in stateDir over the store at root. The index
// must exist. Sessions the user deleted are left out of every result.
func NewReader(stateDir, root string) *Reader {
	return &Reader{path: Path(stateDir), dir: stateDir, root: root, stamp: "-"}
}

// priceList returns the prices, read again after an hour: a server can run for weeks.
func (r *Reader) priceList() (*prices.History, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.prices == nil || time.Since(r.priced) > time.Hour {
		h, err := prices.Load(r.dir)
		if err != nil {
			return nil, err
		}
		r.prices, r.priced = h, time.Now()
	}
	return r.prices, nil
}

// deleted returns the deleted sessions, loaded again when a list changed.
func (r *Reader) deleted() (deletions.Set, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	stamp := deletions.Stamp(r.root)
	if stamp != r.stamp {
		del, err := deletions.Load(r.root)
		if err != nil {
			return nil, err
		}
		r.del, r.stamp = del, stamp
	}
	return r.del, nil
}

// hiddenSQL is a condition on sessions (alias s) that leaves out the deleted ones.
func (r *Reader) hiddenSQL(ctx context.Context, db *sql.DB) (string, error) {
	del, err := r.deleted()
	if err != nil || len(del) == 0 {
		return "1", err
	}
	ids, err := sessionRows(ctx, db, del)
	return "s.id NOT IN (" + ids + ")", err
}

// sessionRows lists the index's row ids of the given sessions, comma-separated.
func sessionRows(ctx context.Context, db *sql.DB, set deletions.Set) (string, error) {
	keys := make([]deletions.Key, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	b, err := json.Marshal(keys)
	if err != nil {
		return "", err
	}
	var ids string
	err = db.QueryRowContext(ctx, `SELECT coalesce(group_concat(s.id), '') FROM json_each(?) j
		JOIN ses s ON s.session = j.value->>'session' AND s.agent = j.value->>'agent'`, string(b)).Scan(&ids)
	return ids, err
}

func (r *Reader) conn() (*sql.DB, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	fi, err := os.Stat(r.path)
	if err != nil {
		return nil, ErrNotReady
	}
	if r.db != nil && os.SameFile(fi, r.fi) {
		return r.db, nil
	}
	if r.db != nil {
		r.db.Close()
	}
	db, err := open(r.path, forReading)
	if err != nil {
		return nil, err
	}
	r.db, r.fi, r.links, r.usage = db, fi, false, false
	db.QueryRow("SELECT count(*) FROM sqlite_master WHERE name = 'links'").Scan(&r.links)
	db.QueryRow("SELECT count(*) FROM sqlite_master WHERE name = 'usage'").Scan(&r.usage)
	return db, nil
}

// Close releases the database handle.
func (r *Reader) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.db != nil {
		return r.db.Close()
	}
	return nil
}

// Options control Search.
type Options struct {
	Tools   bool   // also search tool calls and output
	Any     bool   // match any word instead of all
	Exact   bool   // only events with every word: do not fill the page with events that have some
	Sort    string // hybrid (default), relevance, recent
	Session string // only this session
	Limit   int    // sessions (or events with PerEvent)
	Snippet int    // snippet length in tokens
	// PerSession caps the hits shown per session (0 = no cap, 1 = one row per session).
	PerSession int
	SkipCounts bool // omit exact totals for interactive queries
}

// MatchExpr turns user words into an FTS5 query: each word or "quoted phrase" is a phrase,
// a trailing * makes a prefix match. Punctuation inside a word (foo_bar.go, a-b) becomes a
// phrase of its parts, so identifiers match exactly.
func MatchExpr(q string, any bool) (string, error) {
	terms := matchTerms(q)
	if len(terms) == 0 {
		return "", fmt.Errorf("query is empty")
	}
	op := " AND "
	if any {
		op = " OR "
	}
	return strings.Join(terms, op), nil
}

// stopWords say nothing about the subject, but nearly every long message has them. They are
// left out of a query that has other words, unless they are part of a phrase.
var stopWords = func() map[string]bool {
	m := map[string]bool{}
	for _, w := range strings.Fields(`a an and are as at be been but by can could did do does for from had has have
		how i in into is it its me my of on or our she he should so that the their them then there these they
		this those to was we were what when where which who whose why will with would you your`) {
		m[w] = true
	}
	return m
}()

// matchTerms returns the words and phrases of a query as FTS5 terms.
func matchTerms(q string) []string {
	var terms, stops []string
	for _, t := range splitQuery(q) {
		stop := stopWords[strings.ToLower(strings.TrimRight(t, "?!.,"))]
		prefix := strings.HasSuffix(t, "*") && len(t) > 1
		t = strings.TrimSuffix(t, "*")
		if !strings.ContainsFunc(t, func(r rune) bool { return unicode.IsLetter(r) || unicode.IsNumber(r) }) {
			continue // the index has no punctuation, so this would match nothing
		}
		p := `"` + strings.ReplaceAll(t, `"`, `""`) + `"`
		if prefix {
			p += "*"
		}
		if stop {
			stops = append(stops, p)
			continue
		}
		terms = append(terms, p)
	}
	if len(terms) == 0 {
		return stops
	}
	return terms
}

func splitQuery(q string) []string {
	var out []string
	for {
		q = strings.TrimSpace(q)
		if q == "" {
			return out
		}
		if q[0] == '"' {
			if end := strings.IndexByte(q[1:], '"'); end >= 0 {
				out = append(out, q[1:end+1])
				q = q[end+2:]
				continue
			}
			q = q[1:]
		}
		i := strings.IndexAny(q, " \t\n")
		if i < 0 {
			return append(out, q)
		}
		out = append(out, q[:i])
		q = q[i:]
	}
}

// filterSQL turns a store filter into conditions on sessions (alias s) and, for event
// queries, on docs (alias d) for the time range.
func filterSQL(f store.Filter, sessions bool) (string, []any, error) {
	alias := "s"
	var c []string
	var args []any
	add := func(cond string, a ...any) { c = append(c, cond); args = append(args, a...) }
	if f.Agent != "" {
		add(alias+".agent = ?", f.Agent)
	}
	if f.Machine != "" {
		if strings.HasSuffix(f.Machine, "*") {
			add(alias+".machine LIKE ?", strings.TrimSuffix(f.Machine, "*")+"%")
		} else {
			add(alias+".machine = ?", f.Machine)
		}
	}
	if f.ExactProject != "" {
		add("s.cwd = ?", f.ExactProject)
	}
	if f.Project != "" {
		add("instr(lower(s.cwd),lower(?))>0", f.Project)
	}
	if f.Branch != "" {
		add(alias+".branch = ?", f.Branch)
	}
	tsCol, endCol := "d.ts", "d.ts"
	if sessions {
		tsCol, endCol = "s.ended", "s.started"
	}
	if f.Since != "" {
		since, err := store.ParseTime(f.Since, false)
		if err != nil {
			return "", nil, err
		}
		add(tsCol+" >= ?", since.UnixMilli())
	}
	if f.Until != "" {
		until, err := store.ParseTime(f.Until, true)
		if err != nil {
			return "", nil, err
		}
		add(endCol+" <= ?", until.UnixMilli())
	}
	if !f.Subagents {
		if sessions {
			add("s.sub = 0")
		} else {
			add("d.sub = 0")
		}
	}
	if len(c) == 0 {
		return "1", nil, nil
	}
	return strings.Join(c, " AND "), args, nil
}

type hit struct {
	doc, text, ts, line  int64
	kind                 int
	agent, machine, sess string
	role, source, tool   string
	title                string
	score                float64
	hits                 int
}

// Search finds events by full-text match and ranks them by BM25 with a mild recency boost.
func (r *Reader) Search(ctx context.Context, query string, f store.Filter, o Options) (*store.Result, error) {
	db, err := r.conn()
	if err != nil {
		return nil, err
	}
	match, err := MatchExpr(query, o.Any)
	if err != nil {
		return nil, err
	}
	w, args, err := filterSQL(f, false)
	if err != nil {
		return nil, err
	}
	hidden, err := r.hiddenSQL(ctx, db)
	if err != nil {
		return nil, err
	}
	w += " AND " + hidden
	kinds := "d.kind IN (1, 2)"
	if o.Tools {
		kinds = "1"
	}
	if o.Session != "" {
		id, err := r.resolveSession(ctx, db, o.Session)
		if err != nil {
			return nil, err
		}
		w += " AND s.session = ?"
		args = append(args, id)
	}
	// CROSS JOIN makes SQLite start with the matches. It could also start with the events that
	// the filters select and look for the words in each, which can take half a minute.
	from := fmt.Sprintf(`FROM fts CROSS JOIN docs d ON d.text_id = fts.rowid JOIN ses s ON s.id = d.sid
		WHERE fts MATCH ? AND %s AND %s`, kinds, w)
	qargs := append([]any{match}, args...)
	// Rank only the best candidates in Go; a common word can match millions of events.
	limit := o.Limit
	if limit <= 0 {
		limit = 20
	}
	candidates := max(2000, limit*max(1, o.PerSession)*40)
	order := "bm25(fts)"
	if o.Sort == "recent" {
		order = "d.ts DESC"
	}
	// Look up the rest of the candidates only: a common word has many more matches.
	q := `WITH best AS MATERIALIZED (SELECT d.id, bm25(fts) AS score ` + from + ` ORDER BY ` + order + ` LIMIT ` + strconv.Itoa(candidates) + `)
		SELECT d.id, d.text_id, d.kind, s.agent, s.machine, s.session, d.ts, coalesce(d.role, ''), coalesce(d.tool, ''),
		p.path, d.line, coalesce(s.title, ''), best.score FROM best CROSS JOIN docs d ON d.id = best.id JOIN ses s ON s.id = d.sid JOIN srcs p ON p.id = d.src`
	var total, sessionCount int
	counted := make(chan error, 1)
	if o.SkipCounts {
		counted <- nil
	} else {
		go func() { // while the candidates are ranked
			counted <- db.QueryRowContext(ctx, `SELECT count(*), count(DISTINCT d.sid) `+from, qargs...).Scan(&total, &sessionCount)
		}()
	}
	var scanned int
	load := func(q string) ([]hit, error) {
		rows, err := db.QueryContext(ctx, q, qargs...)
		if err != nil {
			return nil, fmt.Errorf("search: %w", err)
		}
		now := time.Now().UnixMilli()
		var all []hit
		for rows.Next() {
			var h hit
			var bm float64
			if err := rows.Scan(&h.doc, &h.text, &h.kind, &h.agent, &h.machine, &h.sess, &h.ts, &h.role, &h.tool, &h.source, &h.line, &h.title, &bm); err != nil {
				rows.Close()
				return nil, err
			}
			h.score = score(-bm, h.kind, h.ts, now, o.Sort)
			all = append(all, h)
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
		scanned = len(all)
		all = dedupeTexts(all)
		sort.SliceStable(all, func(i, j int) bool {
			if o.Sort == "recent" {
				return all[i].ts > all[j].ts
			}
			return all[i].score > all[j].score
		})
		all = capPerSession(all, o.PerSession)
		return all, nil
	}
	all, err := load(q)
	if e := <-counted; e != nil && err == nil {
		err = fmt.Errorf("search: %w", e)
	}
	if err != nil {
		return nil, err
	}
	// Only pay for a second ranking pass when repeated events have crowded
	// entire sessions off the first page. One representative per session
	// fills the gaps, without sorting the whole archive in a window function.
	partial := total > candidates || o.SkipCounts && scanned == candidates
	if partial && len(all) < limit && (o.SkipCounts || sessionCount > len(all)) {
		best := "min(score)"
		if o.Sort == "recent" {
			best = "max(ts)"
		}
		extra, err := load(fmt.Sprintf(`WITH ranked AS MATERIALIZED (
    SELECT d.id,d.sid,d.ts,bm25(fts) score %s
   ), best AS (
    SELECT id,score,%s FROM ranked GROUP BY sid
   )
   SELECT d.id,d.text_id,d.kind,s.agent,s.machine,s.session,d.ts,coalesce(d.role,''),coalesce(d.tool,''),
    p.path,d.line,coalesce(s.title,''),best.score FROM best JOIN docs d ON d.id=best.id
    JOIN ses s ON s.id=d.sid JOIN srcs p ON p.id=d.src ORDER BY %s LIMIT %d`, from, best, strings.Replace(order, "bm25(fts)", "best.score", 1), limit+1))
		if err != nil {
			return nil, err
		}
		seen := map[[3]string]bool{}
		for _, h := range all {
			seen[[3]string{h.agent, h.machine, h.sess}] = true
		}
		for _, h := range extra {
			if !seen[[3]string{h.agent, h.machine, h.sess}] {
				all = append(all, h)
			}
		}
	}
	more := len(all) > limit
	if more {
		all = all[:limit]
	}
	res := &store.Result{Columns: []string{"when", "agent", "machine", "session_id", "title", "session_hits", "role", "ref", "snippet"}, Rows: [][]any{}}
	tok := max(8, min(64, o.Snippet))
	// FTS5 looks up a row at a time, and for a prefix it collects all words that start with it
	// every time. The + makes it go through the matches once.
	rowid := "rowid"
	if strings.Contains(match, `"*`) {
		rowid = "+rowid"
	}
	snippets := map[int64]string{}
	for i := 0; i < len(all); i += 200 {
		batch := all[i:min(i+200, len(all))]
		params := []any{tok, match}
		for _, h := range batch {
			params = append(params, h.text)
		}
		rows, err := db.QueryContext(ctx, "SELECT rowid,snippet(fts,0,'«','»',' … ',?) FROM fts WHERE fts MATCH ? AND "+rowid+" IN ("+strings.Repeat("?,", len(batch)-1)+"?)", params...)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var id int64
			var snip string
			if err := rows.Scan(&id, &snip); err != nil {
				rows.Close()
				return nil, err
			}
			snippets[id] = snip
		}
		rows.Close()
		if err := rows.Err(); err != nil {
			return nil, err
		}
	}
	for _, h := range all {
		snip := snippets[h.text]
		title := h.title
		role := h.role
		if h.kind != KindMessage {
			role = strings.TrimSpace(kindNames[h.kind] + " " + h.tool)
		}
		res.Rows = append(res.Rows, []any{fmtTS(h.ts), h.agent, h.machine, h.sess, title, h.hits, role, ref(h.source, h.line), snip})
	}
	res.Truncated = more || sessionCount > len(all) || (partial && (o.SkipCounts || o.PerSession != 1))
	if res.Truncated {
		res.Reason = "ranked_limit"
	}
	res.Note = fmt.Sprintf("%d matching events in %d sessions", total, sessionCount)
	if o.SkipCounts {
		res.Note = "Exact totals omitted"
	}
	if partial {
		res.Note += " (session hit counts reflect ranked candidates)"
	}
	if !o.Tools {
		res.Note += " (messages and summaries; set include_tools for tool calls and output)"
	}
	if !o.Any && !o.Exact && len(res.Rows) < limit && len(matchTerms(query)) > 1 {
		return res, r.addPartial(ctx, res, query, f, o, limit)
	}
	return res, nil
}

// addPartial fills the page with events that have only some of the words, best first. A query
// is what someone remembers: one word that the text does not have would hide everything.
func (r *Reader) addPartial(ctx context.Context, res *store.Result, query string, f store.Filter, o Options, limit int) error {
	full := len(res.Rows)
	o.Any, o.SkipCounts, o.Limit = true, true, limit+full
	if o.Sort == "recent" {
		o.Sort = "" // the newest event with any of the words is mostly noise
	}
	some, err := r.Search(ctx, query, f, o)
	if err != nil {
		return err
	}
	session := func(row []any) string { return fmt.Sprint(row[1], "|", row[2], "|", row[3]) }
	shown, seen := map[string]int{}, map[any]bool{}
	for _, row := range res.Rows {
		shown[session(row)]++
		seen[row[7]] = true
	}
	for _, row := range some.Rows {
		s := session(row)
		if len(res.Rows) == limit || seen[row[7]] || o.PerSession > 0 && shown[s] >= o.PerSession {
			continue
		}
		shown[s]++
		res.Rows = append(res.Rows, row)
	}
	if n := len(res.Rows) - full; n > 0 {
		res.Note += fmt.Sprintf("; the last %d rows have only some of the words", n)
	}
	return nil
}

func score(rel float64, kind int, ts, now int64, mode string) float64 {
	switch kind {
	case KindSummary:
		rel *= 1.2
	case KindTool:
		rel *= 0.7
	}
	if mode == "relevance" {
		return rel
	}
	days := 365.0 // Cursor writes no times: such a message must not count as new
	if ts > 0 {
		days = math.Max(0, float64(now-ts)/86400000)
	}
	return rel / (1 + math.Log1p(days)/4)
}

// capPerSession keeps the first n hits of each session (hits must be sorted) and sets
// hits to the number of matching events in the session.
func capPerSession(hs []hit, n int) []hit {
	count := map[string]int{}
	for _, h := range hs {
		count[h.agent+"|"+h.machine+"|"+h.sess] += h.hits
	}
	shown := map[string]int{}
	var out []hit
	for _, h := range hs {
		k := h.agent + "|" + h.machine + "|" + h.sess
		if n > 0 && shown[k] >= n {
			continue
		}
		shown[k]++
		h.hits = count[k]
		out = append(out, h)
	}
	return out
}

// dedupeTexts keeps one hit per text within a session (repeated or replayed lines).
func dedupeTexts(hs []hit) []hit {
	seen := map[string]int{}
	var out []hit
	for _, h := range hs {
		k := h.agent + "|" + h.machine + "|" + h.sess + "|" + strconv.FormatInt(h.text, 10)
		if i, ok := seen[k]; ok {
			out[i].hits++
			if h.ts > out[i].ts {
				out[i].ts, out[i].source, out[i].line, out[i].doc = h.ts, h.source, h.line, h.doc
			}
			continue
		}
		h.hits = 1
		seen[k] = len(out)
		out = append(out, h)
	}
	return out
}

func ref(source string, line int64) string { return source + "#" + strconv.FormatInt(line, 10) }

func fmtTS(ms int64) string {
	if ms <= 0 {
		return ""
	}
	return time.UnixMilli(ms).UTC().Format(time.RFC3339Nano)
}

// resolveSession expands a session id prefix (at least 6 characters) to the full id.
func (r *Reader) resolveSession(ctx context.Context, db *sql.DB, id string) (string, error) {
	full, err := expandSession(ctx, db, id)
	if err != nil {
		return "", err
	}
	del, err := r.deleted()
	if err != nil {
		return "", err
	}
	for k := range del {
		if k.Session == full {
			return "", fmt.Errorf("session %s was deleted", full)
		}
	}
	return full, nil
}

func expandSession(ctx context.Context, db *sql.DB, id string) (string, error) {
	id = strings.TrimSpace(id)
	if len(id) >= 32 {
		return id, nil
	}
	if len(id) < 6 {
		return "", fmt.Errorf("session id %q: give at least 6 characters", id)
	}
	rows, err := db.QueryContext(ctx, `SELECT DISTINCT session FROM ses WHERE session >= ? AND session < ? LIMIT 3`, id, id+"\U0010FFFF")
	if err != nil {
		return "", err
	}
	defer rows.Close()
	var ids []string
	for rows.Next() {
		var s string
		rows.Scan(&s)
		if s == id {
			return id, nil
		}
		ids = append(ids, s)
	}
	switch len(ids) {
	case 0:
		return id, nil
	case 1:
		return ids[0], nil
	}
	return "", fmt.Errorf("session id prefix %q matches several sessions: %s", id, strings.Join(ids, ", "))
}

// ResolveSession is resolveSession for callers outside the package.
func (r *Reader) ResolveSession(ctx context.Context, id string) (string, error) {
	db, err := r.conn()
	if err != nil {
		return "", err
	}
	return r.resolveSession(ctx, db, id)
}

// Messages counts the indexed messages of a session that is not deleted.
func (r *Reader) Messages(ctx context.Context, session string) (n int64, err error) {
	db, err := r.conn()
	if err != nil {
		return 0, err
	}
	hidden, err := r.hiddenSQL(ctx, db)
	if err != nil {
		return 0, err
	}
	err = db.QueryRowContext(ctx, `SELECT coalesce(max(s.events), 0) FROM ses s WHERE s.session = ? AND `+hidden, session).Scan(&n)
	return n, err
}

// Sessions lists sessions newest first. With a query, only sessions with a matching event
// are listed, best match first.
func (r *Reader) Sessions(ctx context.Context, query string, f store.Filter, limit int, tools bool) (*store.Result, error) {
	db, err := r.conn()
	if err != nil {
		return nil, err
	}
	if query != "" {
		return r.Search(ctx, query, f, Options{Tools: tools, Limit: limit, Snippet: 24, PerSession: 1})
	}
	w, args, err := filterSQL(f, true)
	if err != nil {
		return nil, err
	}
	hidden, err := r.hiddenSQL(ctx, db)
	if err != nil {
		return nil, err
	}
	w += " AND " + hidden
	rows, err := db.QueryContext(ctx, fmt.Sprintf(`SELECT agent, machine, session, coalesce(started, 0), coalesce(ended, 0), coalesce(events, 0),
		coalesce(cwd,''), coalesce(branch,''), coalesce(title,''), coalesce(first_prompt,''), %s FROM ses s WHERE events > 0 AND %s
		ORDER BY ended DESC LIMIT ?`, r.parentSQL(), w), append(args, limit+1)...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	res := &store.Result{Columns: []string{"agent", "machine", "session_id", "started", "ended", "messages", "cwd", "branch", "title", "first_prompt", "started_by"}, Rows: [][]any{}}
	for rows.Next() {
		var agent, machine, sess, cwd, branch, title, first, parent string
		var started, ended, events int64
		if err := rows.Scan(&agent, &machine, &sess, &started, &ended, &events, &cwd, &branch, &title, &first, &parent); err != nil {
			return nil, err
		}
		if len(res.Rows) == limit {
			res.Truncated = true
			break
		}
		res.Rows = append(res.Rows, []any{agent, machine, sess, fmtTS(started), fmtTS(ended), events, cwd, branch, title, oneLine(first, 160), parent})
	}
	return res, rows.Err()
}

func oneLine(s string, n int) string {
	s = strings.Join(strings.Fields(s), " ")
	if len(s) > n {
		s = cutBytes(s, n) + "…"
	}
	return s
}

type event struct {
	ts, line, text int64
	kind           int
	role, tool     string
	source, body   string
}

func (r *Reader) events(ctx context.Context, db *sql.DB, q string, args ...any) ([]event, error) {
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []event
	for rows.Next() {
		var e event
		if err := rows.Scan(&e.ts, &e.kind, &e.role, &e.tool, &e.source, &e.line, &e.text, &e.body); err != nil {
			return nil, err
		}
		out = append(out, e)
	}
	return out, rows.Err()
}

const eventCols = `d.ts, d.kind, coalesce(d.role, ''), coalesce(d.tool, ''), p.path, d.line, d.text_id, x.body
	FROM docs d JOIN texts x ON x.id = d.text_id JOIN srcs p ON p.id = d.src`

// noSubagents leaves out what subagents wrote under the id of the session that started them.
const noSubagents = "d.sub <= (SELECT sub FROM ses WHERE id = d.sid)"

// Context returns the messages around one event (ref is source#line from search): before
// and after count real messages, skipping tool calls and repeated lines.
func (r *Reader) Context(ctx context.Context, session, refStr string, before, after, maxChars int, tools bool) (*store.Result, error) {
	if before < 0 || after < 0 || maxChars < 1 {
		return nil, fmt.Errorf("invalid context window")
	}
	db, err := r.conn()
	if err != nil {
		return nil, err
	}
	session, err = r.resolveSession(ctx, db, session)
	if err != nil {
		return nil, err
	}
	i := strings.LastIndexByte(refStr, '#')
	if i < 0 {
		return nil, fmt.Errorf("ref %q: use the ref column from search (path#line)", refStr)
	}
	line, err := strconv.ParseInt(refStr[i+1:], 10, 64)
	if err != nil {
		return nil, fmt.Errorf("ref %q: %v", refStr, err)
	}
	source := refStr[:i]
	var ts, src int64
	var main bool
	if err := db.QueryRowContext(ctx, `SELECT d.ts, d.src, d.sub <= s.sub FROM docs d JOIN srcs p ON p.id = d.src JOIN ses s ON s.id = d.sid
		WHERE s.session = ? AND p.path = ? AND d.line = ?`, session, source, line).Scan(&ts, &src, &main); err != nil {
		return nil, fmt.Errorf("event %s not found in session %s", refStr, session)
	}
	kinds := "d.kind IN (1, 2)"
	if tools {
		kinds = "1"
	}
	if main {
		kinds += " AND " + noSubagents
	} else { // the conversation of the subagent
		kinds += fmt.Sprintf(" AND d.src = %d", src)
	}
	const inSession = `d.sid IN (SELECT id FROM ses WHERE session = ?)`
	prev, err := r.events(ctx, db, `SELECT `+eventCols+` WHERE `+inSession+` AND `+kinds+` AND (d.ts, d.src, d.line) < (?, ?, ?)
		ORDER BY d.ts DESC, d.src DESC, d.line DESC LIMIT ?`, session, ts, src, line, before*3+3)
	if err != nil {
		return nil, err
	}
	self, err := r.events(ctx, db, `SELECT `+eventCols+` WHERE `+inSession+` AND d.src = ? AND d.line = ?`, session, src, line)
	if err != nil {
		return nil, err
	}
	next, err := r.events(ctx, db, `SELECT `+eventCols+` WHERE `+inSession+` AND `+kinds+` AND (d.ts, d.src, d.line) > (?, ?, ?)
		ORDER BY d.ts, d.src, d.line LIMIT ?`, session, ts, src, line, after*3+3)
	if err != nil {
		return nil, err
	}
	prev = collapse(prev, before)
	for l, rr := 0, len(prev)-1; l < rr; l, rr = l+1, rr-1 {
		prev[l], prev[rr] = prev[rr], prev[l]
	}
	next = collapse(next, after)
	res := eventResult(append(append(prev, self...), next...), maxChars, source, line)
	return res, nil
}

// collapse drops consecutive repeats of the same text and keeps n events.
func collapse(es []event, n int) []event {
	if n <= 0 {
		return nil
	}
	var out []event
	for _, e := range es {
		if len(out) > 0 && out[len(out)-1].text == e.text {
			continue
		}
		out = append(out, e)
		if len(out) == n {
			break
		}
	}
	return out
}

func eventResult(es []event, maxChars int, hitSource string, hitLine int64) *store.Result {
	res := &store.Result{Columns: []string{"when", "role", "ref", "text"}, Rows: [][]any{}}
	for _, e := range es {
		role := e.role
		if e.kind != KindMessage {
			role = strings.TrimSpace(kindNames[e.kind] + " " + e.tool)
		}
		mark := ""
		if e.source == hitSource && e.line == hitLine {
			mark = "▶ "
		}
		body := e.body
		if maxChars > 0 && len(body) > maxChars {
			body = cutBytes(body, maxChars) + fmt.Sprintf("… [%d more bytes; read it with session or sql]", len(e.body)-maxChars)
		}
		res.Rows = append(res.Rows, []any{fmtTS(e.ts), mark + role, ref(e.source, e.line), body})
	}
	return res
}

// Session pages through one session's messages (and tool events with tools).
func (r *Reader) Session(ctx context.Context, session string, offset, limit, maxChars int, tools bool) (*store.Result, error) {
	if offset < 0 || limit < 1 || maxChars < 1 {
		return nil, fmt.Errorf("invalid session page")
	}
	db, err := r.conn()
	if err != nil {
		return nil, err
	}
	session, err = r.resolveSession(ctx, db, session)
	if err != nil {
		return nil, err
	}
	kinds := "d.kind IN (1, 2)"
	if tools {
		kinds = "1"
	}
	es, err := r.events(ctx, db, `SELECT `+eventCols+` WHERE d.sid IN (SELECT id FROM ses WHERE session = ?) AND `+kinds+` AND `+noSubagents+`
		GROUP BY d.ts, d.src, d.line, d.text_id ORDER BY d.ts, d.src, d.line LIMIT ? OFFSET ?`, session, limit+1, offset)
	if err != nil {
		return nil, err
	}
	more := len(es) > limit
	if more {
		es = es[:limit]
	}
	var title string
	db.QueryRowContext(ctx, `SELECT coalesce(title,'') FROM ses WHERE session = ? ORDER BY title IS NULL LIMIT 1`, session).Scan(&title)
	res := eventResult(es, maxChars, "", -1)
	res.Truncated = more
	res.Page(offset)
	if len(es) == 0 && offset == 0 {
		return nil, fmt.Errorf("session %s has no indexed messages", session)
	}
	res.Note = "session " + session
	if title != "" {
		res.Note += ": " + title
	}
	res.Note += r.familyNote(ctx, db, session)

	return res, nil
}

// Info describes the index for status and doctor.
type Info struct {
	Files, Docs, Texts, Sessions int64
	Bytes                        int64
	Updated                      string
}

// Stat reads index counts.
func (r *Reader) Stat(ctx context.Context) (*Info, error) {
	db, err := r.conn()
	if err != nil {
		return nil, err
	}
	in := &Info{}
	if err := db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM files), (SELECT count(*) FROM docs), (SELECT count(*) FROM texts),
		(SELECT count(*) FROM ses), coalesce((SELECT v FROM meta WHERE k='updated'), '')`).Scan(&in.Files, &in.Docs, &in.Texts, &in.Sessions, &in.Updated); err != nil {
		return nil, err
	}
	if fi, err := os.Stat(r.path); err == nil {
		in.Bytes = fi.Size()
	}
	return in, nil
}

// Updated is when the index last changed.
func (r *Reader) Updated(ctx context.Context) (string, error) {
	db, err := r.conn()
	if err != nil {
		return "", err
	}
	var v string
	err = db.QueryRowContext(ctx, `SELECT coalesce((SELECT v FROM meta WHERE k='updated'), '')`).Scan(&v)
	return v, err
}
