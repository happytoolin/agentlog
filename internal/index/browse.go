package index

import (
	"context"
	"fmt"
	"strings"
	"time"

	"github.com/spa5k/agentlog/internal/deletions"
	"github.com/spa5k/agentlog/internal/store"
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
	Purge    int64  `json:"purge,omitempty"` // deleted: when it is removed for good
}

const infoCols = `s.agent, s.machine, s.session, coalesce(s.title, ''), coalesce(s.first_prompt, ''), coalesce(s.cwd, ''),
	coalesce(s.branch, ''), coalesce(s.started, 0), coalesce(s.ended, 0), coalesce(s.events, 0)`

func (r *Reader) infos(ctx context.Context, where, tail string, args ...any) ([]SessionInfo, error) {
	db, err := r.conn()
	if err != nil {
		return nil, err
	}
	rows, err := db.QueryContext(ctx, `SELECT `+infoCols+` FROM ses s WHERE `+where+` `+tail, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []SessionInfo{}
	for rows.Next() {
		var i SessionInfo
		if err := rows.Scan(&i.Agent, &i.Machine, &i.Session, &i.Title, &i.Prompt, &i.Cwd, &i.Branch, &i.Started, &i.Ended, &i.Messages); err != nil {
			return nil, err
		}
		i.Prompt = oneLine(i.Prompt, 200)
		out = append(out, i)
	}
	return out, rows.Err()
}

// Browse lists sessions, newest first, and how many there are. With a query it lists the
// sessions whose title or id matches, then those with a matching message, best first.
func (r *Reader) Browse(ctx context.Context, query string, f store.Filter, offset, limit int) ([]SessionInfo, int, error) {
	db, err := r.conn()
	if err != nil {
		return nil, 0, err
	}
	w, args, err := filterSQL(f, true)
	if err != nil {
		return nil, 0, err
	}
	hidden, err := r.hiddenSQL(ctx, db)
	if err != nil {
		return nil, 0, err
	}
	w += " AND s.events > 0 AND " + hidden
	query = strings.TrimSpace(query)
	if query == "" {
		var total int
		if err := db.QueryRowContext(ctx, `SELECT count(*) FROM ses s WHERE `+w, args...).Scan(&total); err != nil {
			return nil, 0, err
		}
		out, err := r.infos(ctx, w, `ORDER BY s.ended DESC, s.id LIMIT ? OFFSET ?`, append(args, limit, offset)...)
		return out, total, err
	}
	if offset > 0 { // a search is one page: the best matches
		return []SessionInfo{}, 0, nil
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
		return nil, 0, err
	}
	seen := map[string]int{}
	for i, s := range out {
		seen[s.Agent+"|"+s.Machine+"|"+s.Session] = i
	}
	res, err := r.Search(ctx, query, f, Options{Limit: limit, Snippet: 20, PerSession: 1})
	if err != nil {
		return nil, 0, err
	}
	for _, row := range res.Rows {
		agent, machine, session := row[1].(string), row[2].(string), row[3].(string)
		i, ok := seen[agent+"|"+machine+"|"+session]
		if !ok {
			one, err := r.infos(ctx, "s.agent = ? AND s.machine = ? AND s.session = ?", "", agent, machine, session)
			if err != nil {
				return nil, 0, err
			}
			if len(one) == 0 || len(out) >= limit {
				continue
			}
			i = len(out)
			out = append(out, one[0])
		}
		out[i].Hits, out[i].Ref, out[i].Snippet = row[5].(int), row[7].(string), row[8].(string)
	}
	return out, len(out), nil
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
	out, err := r.infos(ctx, "s.events > 0 AND s.id IN ("+ids+")", "ORDER BY s.ended DESC")
	for i, s := range out {
		out[i].Purge = keep[deletions.Key{Agent: s.Agent, Session: s.Session}].Purge.UnixMilli()
	}
	return out, err
}

// Message is one event of a conversation in the UI.
type Message struct {
	TS   int64  `json:"ts"`
	Kind string `json:"kind"` // message, summary, tool
	Role string `json:"role"`
	Tool string `json:"tool,omitempty"`
	Ref  string `json:"ref"`
	Text string `json:"text"`
	Cut  bool   `json:"cut,omitempty"` // the index holds only the first part
}

// Page is a part of a conversation.
type Page struct {
	Info     SessionInfo `json:"info"`
	Offset   int         `json:"offset"`
	Total    int         `json:"total"`
	Messages []Message   `json:"messages"`
}

// Read returns a page of a session, deleted or not. With at (a ref), the page holds that event
// and offset is ignored. Subagent events inside a main session are left out.
func (r *Reader) Read(ctx context.Context, agent, machine, session, at string, offset, limit int, tools bool) (*Page, error) {
	db, err := r.conn()
	if err != nil {
		return nil, err
	}
	info, err := r.infos(ctx, "s.agent = ? AND s.machine = ? AND s.session = ?", "", agent, machine, session)
	if err != nil {
		return nil, err
	}
	if len(info) == 0 {
		return nil, fmt.Errorf("session %s not found", session)
	}
	p := &Page{Info: info[0], Messages: []Message{}}
	var sid, sub int64
	if err := db.QueryRowContext(ctx, `SELECT id, sub FROM ses WHERE agent = ? AND machine = ? AND session = ?`,
		agent, machine, session).Scan(&sid, &sub); err != nil {
		return nil, err
	}
	w := "d.sid = ? AND d.sub <= ?"
	if !tools {
		w += " AND d.kind IN (1, 2)"
	}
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
	es, err := r.events(ctx, db, `SELECT `+eventCols+` WHERE `+w+` ORDER BY d.ts, d.src, d.line LIMIT ? OFFSET ?`, sid, sub, limit, offset)
	if err != nil {
		return nil, err
	}
	for _, e := range es {
		full := messageChars
		if e.kind == KindTool {
			full = toolChars
		}
		p.Messages = append(p.Messages, Message{TS: e.ts, Kind: kindNames[e.kind], Role: e.role, Tool: e.tool,
			Ref: ref(e.source, e.line), Text: e.body, Cut: len(e.body) >= full-4})
	}
	return p, nil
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
			hidden+` GROUP BY 1 ORDER BY n DESC LIMIT 300`)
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
