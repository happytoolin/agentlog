package index

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/happytoolin/agentlog/internal/deletions"
	"github.com/happytoolin/agentlog/internal/store"
)

// SessionInfo is one session in the UI's list.
type SessionInfo struct {
	Agent    string `json:"agent"`
	Machine  string `json:"machine"`
	Session  string `json:"session"`
	Title    string `json:"title"`
	Prompt   string `json:"prompt"`
	Cwd      string `json:"cwd"`
	Branch   string `json:"branch"`
	Started  int64  `json:"started"`
	Ended    int64  `json:"ended"`
	Messages int64  `json:"messages"`
	Snippet  string `json:"snippet,omitempty"` // best match of a search, «» around the words
	Ref      string `json:"ref,omitempty"`     // where that match is
	Hits     int    `json:"hits,omitempty"`
	Purge    int64  `json:"purge,omitempty"`   // deleted: when it is removed for good
	Helpers  int    `json:"helpers,omitempty"` // sessions this one started
	Helper   bool   `json:"helper,omitempty"`  // started by another session
	Model    string `json:"model,omitempty"`   // the last one it used

	Kids []SessionInfo `json:"kids,omitempty"` // Browse with helpers: the sessions this one started
}

const infoCols = `s.agent, s.machine, s.session, coalesce(s.title, ''), coalesce(s.first_prompt, ''), coalesce(s.cwd, ''),
	coalesce(s.branch, ''), coalesce(s.started, 0), coalesce(s.ended, 0), coalesce(s.events, 0)`

// ErrNotFound is the error for a session that the index does not have.
var ErrNotFound = errors.New("not found")

// isHelperSQL holds for a session (alias s) that another stored session started.
const isHelperSQL = `EXISTS (SELECT 1 FROM links l JOIN ses p ON p.session = l.parent AND p.agent = l.parent_agent
	WHERE l.sid = s.id AND p.id <> s.id AND p.events > 0)`

func (r *Reader) hasLinks() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.links
}

func (r *Reader) hasUsage() bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.usage
}

// parentSQL is the id of the session that started s, or an empty string.
func (r *Reader) parentSQL() string {
	if !r.hasLinks() {
		return "''"
	}
	return "coalesce((SELECT l.parent FROM links l WHERE l.sid = s.id LIMIT 1), '')"
}

// Related returns the session that started the given one (at most one) and the sessions
// it started itself.
func (r *Reader) Related(ctx context.Context, agent, session string) (parent, helpers []SessionInfo, err error) {
	db, err := r.conn()
	if err != nil || !r.hasLinks() {
		return []SessionInfo{}, []SessionInfo{}, err
	}
	hidden, err := r.hiddenSQL(ctx, db)
	if err != nil {
		return nil, nil, err
	}
	hidden = "s.events > 0 AND " + hidden
	parent, err = r.infos(ctx, hidden+` AND EXISTS (SELECT 1 FROM links l JOIN ses c ON c.id = l.sid
		WHERE l.parent = s.session AND l.parent_agent = s.agent AND c.agent = ? AND c.session = ? AND c.id <> s.id)`, "LIMIT 1", agent, session)
	if err != nil {
		return nil, nil, err
	}
	helpers, err = r.infos(ctx, hidden+` AND s.id IN (SELECT sid FROM links WHERE parent_agent = ? AND parent = ?) AND NOT (s.agent = ? AND s.session = ?)`,
		"ORDER BY s.started, s.id LIMIT 500", agent, session, agent, session)
	return parent, helpers, err
}

// Descendants returns the sessions that the given ones started, and those these started,
// and so on. Deleted sessions are included.
func (r *Reader) Descendants(ctx context.Context, keys []deletions.Key) ([]deletions.Key, error) {
	db, err := r.conn()
	if err != nil {
		return nil, err
	}
	if !r.hasLinks() {
		return nil, fmt.Errorf("the search index is from an older version: run `agentlog sync` first")
	}
	b, err := json.Marshal(keys)
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `WITH RECURSIVE d(agent, session) AS (
		SELECT value->>'agent', value->>'session' FROM json_each(?)
		UNION SELECT s.agent, s.session FROM d JOIN links l ON l.parent = d.session AND l.parent_agent = d.agent JOIN ses s ON s.id = l.sid
	) SELECT agent, session FROM d`, string(b))
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	given := map[deletions.Key]bool{}
	for _, k := range keys {
		given[k] = true
	}
	var out []deletions.Key
	for rows.Next() {
		var k deletions.Key
		if err := rows.Scan(&k.Agent, &k.Session); err != nil {
			return nil, err
		}
		if !given[k] {
			out = append(out, k)
		}
	}
	return out, rows.Err()
}

// familyNote tells an agent which sessions belong to this one.
func (r *Reader) familyNote(ctx context.Context, db *sql.DB, session string) string {
	var agent string
	if db.QueryRowContext(ctx, "SELECT agent FROM ses WHERE session = ? LIMIT 1", session).Scan(&agent) != nil {
		return ""
	}
	parent, helpers, err := r.Related(ctx, agent, session)
	if err != nil {
		return ""
	}
	note := ""
	if len(parent) > 0 {
		note += "; started by session " + parent[0].Session + " (" + parent[0].Agent + ")"
	}
	if len(helpers) > 0 {
		var ids []string
		for _, h := range helpers[:min(len(helpers), 10)] {
			ids = append(ids, h.Session+" ("+h.Agent+")")
		}
		note += fmt.Sprintf("; it started %d sessions: %s", len(helpers), strings.Join(ids, ", "))
		if len(helpers) > len(ids) {
			note += ", …"
		}
	}
	return note
}

func (r *Reader) infos(ctx context.Context, where, tail string, args ...any) ([]SessionInfo, error) {
	db, err := r.conn()
	if err != nil {
		return nil, err
	}
	family := "0, false"
	if r.hasLinks() {
		family = `(SELECT count(DISTINCT c.id) FROM links l JOIN ses c ON c.id = l.sid
			WHERE l.parent = s.session AND l.parent_agent = s.agent AND c.events > 0 AND c.id <> s.id), ` + isHelperSQL
	}
	model := "''"
	if r.hasUsage() {
		model = "coalesce((SELECT name FROM models WHERE id = s.model), '')"
	}
	rows, err := db.QueryContext(ctx, `SELECT `+infoCols+`, `+family+`, `+model+` FROM ses s WHERE `+where+` `+tail, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SessionInfo{}
	for rows.Next() {
		var i SessionInfo
		if err := rows.Scan(&i.Agent, &i.Machine, &i.Session, &i.Title, &i.Prompt, &i.Cwd, &i.Branch, &i.Started, &i.Ended, &i.Messages, &i.Helpers, &i.Helper, &i.Model); err != nil {
			return nil, err
		}
		i.Prompt = oneLine(i.Prompt, 200)
		out = append(out, i)
	}
	return out, rows.Err()
}

// addKids fills in the sessions that the given ones started, newest first, and theirs, to
// the given depth. where and args are the conditions that a session must meet.
func (r *Reader) addKids(ctx context.Context, list []SessionInfo, where string, args []any, depth int) error {
	for i := range list {
		s := &list[i]
		if s.Helpers == 0 || depth == 0 {
			continue
		}
		var err error
		s.Kids, err = r.infos(ctx, where+` AND s.id IN (SELECT sid FROM links WHERE parent = ? AND parent_agent = ?) AND NOT (s.agent = ? AND s.session = ?)`,
			`ORDER BY s.ended DESC, s.id LIMIT 500`, append(append([]any{}, args...), s.Session, s.Agent, s.Agent, s.Session)...)
		if err != nil {
			return err
		}
		if err := r.addKids(ctx, s.Kids, where, args, depth-1); err != nil {
			return err
		}
	}
	return nil
}

// Browse lists sessions, newest first, and how many there are. With a query it lists the
// sessions whose title or id matches, then those with a matching message, best first.
// Without a query, sessions that another session started are left out, or with f.Subagents
// go under that session in Kids. The last result is how many of them there are.
func (r *Reader) Browse(ctx context.Context, query string, f store.Filter, offset, limit int) ([]SessionInfo, int, int, error) {
	db, err := r.conn()
	if err != nil {
		return nil, 0, 0, err
	}
	w, args, err := filterSQL(f, true)
	if err != nil {
		return nil, 0, 0, err
	}
	hidden, err := r.hiddenSQL(ctx, db)
	if err != nil {
		return nil, 0, 0, err
	}
	w += " AND s.events > 0 AND " + hidden
	query = strings.TrimSpace(query)
	if query == "" {
		var total, helpers int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM ses s WHERE `+w, args...).Scan(&total); err != nil {
			return nil, 0, 0, err
		}
		if !f.Subagents && r.hasLinks() {
			all := f
			all.Subagents = true
			aw, aargs, err := filterSQL(all, true)
			if err != nil {
				return nil, 0, 0, err
			}
			if err := db.QueryRowContext(ctx, `SELECT count(*) FROM ses s WHERE s.events > 0 AND `+hidden+` AND `+aw, aargs...).Scan(&helpers); err != nil {
				return nil, 0, 0, err
			}
			w += " AND NOT " + isHelperSQL
			if err := db.QueryRowContext(ctx, `SELECT count(*) FROM ses s WHERE `+w, args...).Scan(&total); err != nil {
				return nil, 0, 0, err
			}
			helpers -= total
		}
		if !f.Subagents || !r.hasLinks() {
			out, err := r.infos(ctx, w, `ORDER BY s.ended DESC, s.id LIMIT ? OFFSET ?`, append(args, limit, offset)...)
			return out, total, helpers, err
		}
		// A helper stands on its own when the filter leaves out the session that started it.
		top := w + ` AND s.id NOT IN (SELECT l.sid FROM ses s JOIN links l ON l.parent = s.session AND l.parent_agent = s.agent
			WHERE l.sid <> s.id AND ` + w + `)`
		targs := append(append([]any{}, args...), args...)
		all := total
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM ses s WHERE `+top, targs...).Scan(&total); err != nil {
			return nil, 0, 0, err
		}
		out, err := r.infos(ctx, top, `ORDER BY s.ended DESC, s.id LIMIT ? OFFSET ?`, append(targs, limit, offset)...)
		if err == nil {
			err = r.addKids(ctx, out, w, args, 3)
		}
		return out, total, all - total, err
	}
	if offset > 0 { // a search is one page: the best matches
		return []SessionInfo{}, 0, 0, nil
	}
	tw, targs := w, append([]any{}, args...)
	var words []string
	for _, t := range splitQuery(query) {
		words = append(words, `s.title LIKE ? ESCAPE '\'`)
		targs = append(targs, "%"+likeEscape(strings.TrimSuffix(t, "*"))+"%")
	}
	match := strings.Join(words, " AND ")
	if match == "" {
		match = "0"
	}
	out, err := r.infos(ctx, tw+` AND ((`+match+`) OR s.session = ? OR (length(?) >= 6 AND s.session LIKE ? ESCAPE '\'))`,
		`ORDER BY s.ended DESC LIMIT ?`, append(targs, query, query, likeEscape(query)+"%", limit)...)
	if err != nil {
		return nil, 0, 0, err
	}
	seen := map[string]int{}
	for i, s := range out {
		seen[s.Agent+"|"+s.Machine+"|"+s.Session] = i
	}
	res, err := r.Search(ctx, query, f, Options{Limit: limit, Snippet: 20, PerSession: 1, SkipCounts: true, Exact: true})
	if err != nil {
		return nil, 0, 0, err
	}
	for _, row := range res.Rows {
		agent, machine, session := row[1].(string), row[2].(string), row[3].(string)
		i, ok := seen[agent+"|"+machine+"|"+session]
		if !ok {
			one, err := r.infos(ctx, "s.agent = ? AND s.machine = ? AND s.session = ?", "", agent, machine, session)
			if err != nil {
				return nil, 0, 0, err
			}
			if len(one) == 0 || len(out) >= limit {
				continue
			}
			i = len(out)
			out = append(out, one[0])
		}
		out[i].Hits, out[i].Ref, out[i].Snippet = row[5].(int), row[7].(string), row[8].(string)
	}
	return out, len(out), 0, nil
}

func likeEscape(s string) string {
	return strings.NewReplacer(`\`, `\\`, `%`, `\%`, `_`, `\_`).Replace(s)
}

// Deleted lists the deleted sessions that can still be restored, last deleted first.
func (r *Reader) Deleted(ctx context.Context) ([]SessionInfo, error) {
	db, err := r.conn()
	if err != nil {
		return nil, err
	}
	del, err := r.deleted()
	if err != nil {
		return nil, err
	}
	now := time.Now()
	keep := deletions.Set{}
	for k, e := range del {
		if e.Purge.After(now) {
			keep[k] = e
		}
	}
	ids, err := sessionRows(ctx, db, keep)
	if err != nil {
		return nil, err
	}
	where := "s.events > 0 AND s.id IN (" + ids + ")"
	if r.hasLinks() { // helpers go with the session that started them
		where += ` AND NOT EXISTS (SELECT 1 FROM links l JOIN ses p ON p.session = l.parent AND p.agent = l.parent_agent
			WHERE l.sid = s.id AND p.id <> s.id AND p.events > 0 AND p.id IN (` + ids + `))`
	}
	out, err := r.infos(ctx, where, "ORDER BY s.ended DESC")
	for i, s := range out {
		out[i].Purge = keep[deletions.Key{Agent: s.Agent, Session: s.Session}].Purge.UnixMilli()
	}
	return out, err
}

// Message is one event of a conversation in the UI.
type Message struct {
	TS   int64  `json:"ts"`
	Kind string `json:"kind"` // message or summary
	Role string `json:"role"` // user, assistant or thinking
	Ref  string `json:"ref"`
	Text string `json:"text"`
	Cut  bool   `json:"cut,omitempty"` // the index holds only the first part
	// Of an agent's message: the model that wrote it.
	Model string `json:"model,omitempty"`
	// Of a summary: the tokens in the context before and after the compaction.
	Before int64 `json:"before,omitempty"`
	After  int64 `json:"after,omitempty"`
	// The tool calls between this message and the next one.
	Tools *Tools `json:"tools,omitempty"`
}

// Tools counts the tool calls between two messages. Calls is empty when only outputs are
// stored there.
type Tools struct {
	Events int     `json:"events"` // calls and outputs
	Calls  []Facet `json:"calls"`  // most used first
}

// Page is a part of a conversation.
type Page struct {
	Info     SessionInfo `json:"info"`
	Offset   int         `json:"offset"`
	Total    int         `json:"total"`
	Messages []Message   `json:"messages"`
	Models   []string    `json:"models,omitempty"` // every model of the session, last used first
	Used     int64       `json:"used,omitempty"`   // tokens in the context after the last model call
	Size     int64       `json:"size,omitempty"`   // the size of the context, if the agent recorded it
	Lead     *Tools      `json:"lead,omitempty"`   // tool calls before the first message
}

// Read returns a page of a session, deleted or not. With at (a ref), the page holds that event
// and offset is ignored. Tool calls are only counted: ToolCalls returns them. Subagent events
// inside a main session are left out.
func (r *Reader) Read(ctx context.Context, agent, machine, session, at string, offset, limit int) (*Page, error) {
	db, err := r.conn()
	if err != nil {
		return nil, err
	}
	info, err := r.infos(ctx, "s.agent = ? AND s.machine = ? AND s.session = ?", "", agent, machine, session)
	if err != nil {
		return nil, err
	}
	if len(info) == 0 {
		return nil, fmt.Errorf("session %s %w", session, ErrNotFound)
	}
	p := &Page{Info: info[0], Messages: []Message{}}
	var sid, sub int64
	if err := db.QueryRowContext(ctx, `SELECT id, sub FROM ses WHERE agent = ? AND machine = ? AND session = ?`,
		agent, machine, session).Scan(&sid, &sub); err != nil {
		return nil, err
	}
	const w = "d.sid = ? AND d.sub <= ? AND d.kind IN (1, 2)"
	if err := db.QueryRowContext(ctx, `SELECT count(*) FROM docs d WHERE `+w, sid, sub).Scan(&p.Total); err != nil {
		return nil, err
	}
	if i := strings.LastIndexByte(at, '#'); i >= 0 {
		var ts, src, line int64
		if db.QueryRowContext(ctx, `SELECT d.ts, d.src, d.line FROM docs d JOIN srcs p ON p.id = d.src
			WHERE d.sid = ? AND p.path = ? AND d.line = ?`, sid, at[:i], at[i+1:]).Scan(&ts, &src, &line) == nil {
			var before int
			if err := db.QueryRowContext(ctx, `SELECT count(*) FROM docs d WHERE `+w+` AND (d.ts, d.src, d.line) < (?, ?, ?)`,
				sid, sub, ts, src, line).Scan(&before); err != nil {
				return nil, err
			}
			offset = max(0, before-limit/4)
		}
	}
	p.Offset = offset
	es, err := r.events(ctx, db, `SELECT `+eventCols+` WHERE `+w+` ORDER BY d.ts, d.src, d.line, d.id LIMIT ? OFFSET ?`, sid, sub, limit, offset)
	if err != nil {
		return nil, err
	}
	for _, e := range es {
		p.Messages = append(p.Messages, Message{TS: e.ts, Kind: kindNames[e.kind], Role: e.role,
			Ref: ref(e.source, e.line), Text: e.body, Cut: len(e.body) >= messageChars-4})
	}
	if err := addTools(ctx, db, p, sid, sub); err != nil {
		return nil, err
	}
	if r.hasUsage() {
		err = addUsage(ctx, db, p, w, sid, sub, limit)
	}
	return p, err
}

// addUsage adds the models and the context use to a page. w selects the page's docs.
func addUsage(ctx context.Context, db *sql.DB, p *Page, w string, sid, sub int64, limit int) error {
	rows, err := db.QueryContext(ctx, `SELECT m.name FROM docs d JOIN models m ON m.id = d.model
		WHERE d.sid = ? AND d.sub <= ? GROUP BY m.id ORDER BY max(d.ts) DESC`, sid, sub)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil {
			return err
		}
		p.Models = append(p.Models, name)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	rows, err = db.QueryContext(ctx, `SELECT coalesce(m.name, ''), d.ts, d.src, d.line FROM docs d LEFT JOIN models m ON m.id = d.model
		WHERE `+w+` ORDER BY d.ts, d.src, d.line, d.id LIMIT ? OFFSET ?`, sid, sub, limit, p.Offset)
	if err != nil {
		return err
	}
	defer rows.Close()
	const near = `SELECT used FROM usage WHERE used > 0 AND sid = ? AND sub <= ? AND (ts, src, line) `
	for i := 0; i < len(p.Messages) && rows.Next(); i++ {
		m := &p.Messages[i]
		var name string
		var ts, src, line int64
		if err := rows.Scan(&name, &ts, &src, &line); err != nil {
			return err
		}
		if m.Role != "user" {
			m.Model = name
		}
		if m.Kind != kindNames[KindSummary] {
			continue
		}
		if err := db.QueryRowContext(ctx, near+`< (?, ?, ?) ORDER BY ts DESC, src DESC, line DESC LIMIT 1`, sid, sub, ts, src, line).Scan(&m.Before); err != nil && err != sql.ErrNoRows {
			return err
		}
		if err := db.QueryRowContext(ctx, near+`> (?, ?, ?) ORDER BY ts, src, line LIMIT 1`, sid, sub, ts, src, line).Scan(&m.After); err != nil && err != sql.ErrNoRows {
			return err
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	err = db.QueryRowContext(ctx, `SELECT used, coalesce(size, 0) FROM usage WHERE used > 0 AND sid = ? AND sub <= ? ORDER BY ts DESC, src DESC, line DESC LIMIT 1`,
		sid, sub).Scan(&p.Used, &p.Size)
	if err == sql.ErrNoRows {
		return nil
	}
	return err
}

// Facet is a filter value and how many sessions have it.
type Facet struct {
	Name  string `json:"name"`
	Count int    `json:"count"`
}

// Facets counts the listed sessions per agent, machine and folder.
func (r *Reader) Facets(ctx context.Context) (map[string][]Facet, error) {
	db, err := r.conn()
	if err != nil {
		return nil, err
	}
	hidden, err := r.hiddenSQL(ctx, db)
	if err != nil {
		return nil, err
	}
	out := map[string][]Facet{}
	for _, c := range []string{"agent", "machine", "cwd"} {
		rows, err := db.QueryContext(ctx, `SELECT s.`+c+`, count(*) n FROM ses s WHERE s.events > 0 AND s.sub = 0 AND s.`+c+` <> '' AND `+
			hidden+` GROUP BY 1 ORDER BY n DESC LIMIT 5000`)
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var f Facet
			if err := rows.Scan(&f.Name, &f.Count); err != nil {
				rows.Close()
				return nil, err
			}
			out[c] = append(out[c], f)
		}
		rows.Close()
	}
	return out, nil
}
