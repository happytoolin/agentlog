package index

import (
	"context"
	"database/sql"
	"fmt"
	"slices"
	"sort"
	"strconv"
	"strings"

	"github.com/happytoolin/agentlog/internal/store"
)

// spot is where a doc stands in its session. A message comes before the calls it holds.
type spot struct{ ts, src, line, id int64 }

func (p spot) args() []any { return []any{p.ts, p.src, p.line, p.id} }

const (
	placeCols = "d.ts, d.src, d.line, d.id"
	inOrder   = " ORDER BY " + placeCols
)

// find is the doc of a ref (path#line) in a session.
func find(ctx context.Context, db *sql.DB, sid int64, ref string) (spot, error) {
	var p spot
	i := strings.LastIndexByte(ref, '#')
	if i < 0 {
		return p, fmt.Errorf("ref %q: use path#line", ref)
	}
	line, err := strconv.ParseInt(ref[i+1:], 10, 64)
	if err != nil {
		return p, fmt.Errorf("ref %q: %v", ref, err)
	}
	// A line can hold thinking, an answer and calls: take its last message.
	err = db.QueryRowContext(ctx, `SELECT `+placeCols+` FROM docs d JOIN srcs p ON p.id = d.src
		WHERE d.sid = ? AND p.path = ? AND d.line = ? ORDER BY d.kind = 3, d.id DESC LIMIT 1`, sid, ref[:i], line).Scan(&p.ts, &p.src, &p.line, &p.id)
	if err == sql.ErrNoRows {
		return p, fmt.Errorf("event %s not found in this session", ref)
	}
	return p, err
}

// addTools counts the tool calls between the messages of a page.
func addTools(ctx context.Context, db *sql.DB, p *Page, sid, sub int64) error {
	from, to := spot{ts: -1}, spot{ts: 1 << 62}
	if len(p.Messages) == 0 && p.Offset > 0 {
		return nil
	}
	nth := func(n int, s *spot) error {
		err := db.QueryRowContext(ctx, `SELECT `+placeCols+` FROM docs d WHERE d.sid = ? AND d.sub <= ? AND d.kind IN (1, 2)`+inOrder+` LIMIT 1 OFFSET ?`,
			sid, sub, n).Scan(&s.ts, &s.src, &s.line, &s.id)
		if err == sql.ErrNoRows {
			return nil
		}
		return err
	}
	if p.Offset > 0 {
		if err := nth(p.Offset, &from); err != nil {
			return err
		}
	}
	if err := nth(p.Offset+len(p.Messages), &to); err != nil {
		return err
	}
	rows, err := db.QueryContext(ctx, `SELECT d.kind, coalesce(d.role, ''), coalesce(d.tool, '') FROM docs d
		WHERE d.sid = ? AND d.sub <= ? AND (`+placeCols+`) >= (?, ?, ?, ?) AND (`+placeCols+`) < (?, ?, ?, ?)`+inOrder,
		append(append([]any{sid, sub}, from.args()...), to.args()...)...)
	if err != nil {
		return err
	}
	defer rows.Close()
	at := -1 // the message that the calls follow
	for rows.Next() {
		var kind int
		var role, tool string
		if err := rows.Scan(&kind, &role, &tool); err != nil {
			return err
		}
		if kind != KindTool {
			at++
			continue
		}
		gap := &p.Lead
		if at >= len(p.Messages) {
			break
		}
		if at >= 0 {
			gap = &p.Messages[at].Tools
		}
		if *gap == nil {
			*gap = &Tools{Calls: []Facet{}}
		}
		(*gap).Events++
		if tool == "" || role == "toolResult" || role == "tool" {
			continue
		}
		cs := &(*gap).Calls
		if i := slices.IndexFunc(*cs, func(f Facet) bool { return f.Name == tool }); i >= 0 {
			(*cs)[i].Count++
		} else {
			*cs = append(*cs, Facet{tool, 1})
		}
	}
	for i := range p.Messages {
		sortFacets(p.Messages[i].Tools)
	}
	sortFacets(p.Lead)
	return rows.Err()
}

func sortFacets(t *Tools) {
	if t != nil {
		sort.SliceStable(t.Calls, func(a, b int) bool { return t.Calls[a].Count > t.Calls[b].Count })
	}
}

func nextMessage(ctx context.Context, db *sql.DB, sid, sub int64, after spot) (spot, error) {
	p := spot{ts: 1 << 62}
	err := db.QueryRowContext(ctx, `SELECT `+placeCols+` FROM docs d WHERE d.sid = ? AND d.sub <= ? AND d.kind IN (1, 2)
		AND (`+placeCols+`) > (?, ?, ?, ?)`+inOrder+` LIMIT 1`, append([]any{sid, sub}, after.args()...)...).Scan(&p.ts, &p.src, &p.line, &p.id)
	if err == sql.ErrNoRows {
		err = nil
	}
	return p, err
}

func (r *Reader) sessionID(ctx context.Context, db *sql.DB, agent, machine, session string) (sid, sub int64, err error) {
	err = db.QueryRowContext(ctx, `SELECT id, sub FROM ses WHERE agent = ? AND machine = ? AND session = ?`, agent, machine, session).Scan(&sid, &sub)
	if err == sql.ErrNoRows {
		err = fmt.Errorf("session %s %w", session, ErrNotFound)
	}
	return sid, sub, err
}

// ToolEvent is a stored line with tool calls or outputs. Text is what the index holds of
// it, for lines whose structure is not known.
type ToolEvent struct {
	Source string
	Line   int64
	TS     int64
	Tool   string
	Text   string
}

// ToolEvents returns the lines with tool calls after a message (a ref, or "" for the start
// of the session) and before the next one, and whether there are more.
func (r *Reader) ToolEvents(ctx context.Context, agent, machine, session, after string, offset, limit int) ([]ToolEvent, bool, error) {
	db, err := r.conn()
	if err != nil {
		return nil, false, err
	}
	sid, sub, err := r.sessionID(ctx, db, agent, machine, session)
	if err != nil {
		return nil, false, err
	}
	from := spot{ts: -1}
	if after != "" {
		if from, err = find(ctx, db, sid, after); err != nil {
			return nil, false, err
		}
	}
	to, err := nextMessage(ctx, db, sid, sub, from)
	if err != nil {
		return nil, false, err
	}
	rows, err := db.QueryContext(ctx, `SELECT p.path, d.line, d.ts, coalesce(max(d.tool), ''), group_concat(x.body, char(10))
		FROM docs d JOIN texts x ON x.id = d.text_id JOIN srcs p ON p.id = d.src
		WHERE d.sid = ? AND d.sub <= ? AND d.kind = 3 AND (`+placeCols+`) > (?, ?, ?, ?) AND (`+placeCols+`) < (?, ?, ?, ?)
		GROUP BY d.ts, d.src, d.line ORDER BY d.ts, d.src, d.line LIMIT ? OFFSET ?`,
		append(append(append([]any{sid, sub}, from.args()...), to.args()...), limit+1, offset)...)
	if err != nil {
		return nil, false, err
	}
	defer rows.Close()
	var out []ToolEvent
	for rows.Next() {
		var e ToolEvent
		if err := rows.Scan(&e.Source, &e.Line, &e.TS, &e.Tool, &e.Text); err != nil {
			return nil, false, err
		}
		out = append(out, e)
	}
	more := len(out) > limit
	if more {
		out = out[:limit]
	}
	return out, more, rows.Err()
}

// Mark is a place in a session: a prompt or a compaction for the outline, or a match.
type Mark struct {
	Ref   string `json:"ref"`
	TS    int64  `json:"ts"`
	Kind  string `json:"kind"` // message, summary or tool
	Text  string `json:"text"`
	After string `json:"after,omitempty"` // of a tool: the message before it, "" at the start
}

// Outline lists the prompts and the compactions of a session.
func (r *Reader) Outline(ctx context.Context, agent, machine, session string) ([]Mark, error) {
	db, err := r.conn()
	if err != nil {
		return nil, err
	}
	sid, sub, err := r.sessionID(ctx, db, agent, machine, session)
	if err != nil {
		return nil, err
	}
	// Agents also write notes of their own as messages of the user, such as a loaded skill.
	return marks(ctx, db, `SELECT p.path, d.line, d.ts, d.kind, CASE d.kind WHEN 1 THEN substr(x.body, 1, 400) ELSE '' END, ''
		FROM docs d JOIN texts x ON x.id = d.text_id JOIN srcs p ON p.id = d.src
		WHERE d.sid = ? AND d.sub <= ? AND (d.kind = 2 OR d.kind = 1 AND d.role = 'user' AND x.body NOT LIKE 'Base directory for this skill:%'
			AND x.body NOT LIKE 'Another Claude session sent a message:%' AND x.body NOT LIKE '[Request interrupted by user%' AND x.body NOT LIKE '[Image: %')`+inOrder+` LIMIT 3000`, "", sid, sub)
}

// Find lists where a text occurs in a session, tool calls included.
func (r *Reader) Find(ctx context.Context, agent, machine, session, text string) ([]Mark, error) {
	db, err := r.conn()
	if err != nil {
		return nil, err
	}
	if strings.TrimSpace(text) == "" {
		return []Mark{}, nil
	}
	sid, sub, err := r.sessionID(ctx, db, agent, machine, session)
	if err != nil {
		return nil, err
	}
	const before = `SELECT b.src || '#' || b.line FROM docs b WHERE b.sid = d.sid AND b.sub <= ?2 AND b.kind IN (1, 2)
		AND (b.ts, b.src, b.line, b.id) < (` + placeCols + `) ORDER BY b.ts DESC, b.src DESC, b.line DESC, b.id DESC LIMIT 1`
	out, err := marks(ctx, db, `SELECT p.path, d.line, d.ts, d.kind, x.body, CASE d.kind WHEN 3 THEN coalesce((`+before+`), '') ELSE '' END
		FROM docs d JOIN texts x ON x.id = d.text_id JOIN srcs p ON p.id = d.src
		WHERE d.sid = ?1 AND d.sub <= ?2 AND x.body LIKE ?3 ESCAPE '\'`+inOrder+` LIMIT 1000`, text, sid, sub, "%"+likeEscape(text)+"%")
	if err != nil {
		return nil, err
	}
	paths := map[string]string{}
	for i := range out {
		src, line, ok := strings.Cut(out[i].After, "#")
		if !ok {
			continue
		}
		if paths[src] == "" {
			var p string
			if err := db.QueryRowContext(ctx, "SELECT path FROM srcs WHERE id = ?", src).Scan(&p); err != nil {
				return nil, err
			}
			paths[src] = p
		}
		out[i].After = paths[src] + "#" + line
	}
	return out, nil
}

func marks(ctx context.Context, db *sql.DB, q, around string, args ...any) ([]Mark, error) {
	rows, err := db.QueryContext(ctx, q, args...)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := []Mark{}
	for rows.Next() {
		var m Mark
		var source, text string
		var line int64
		var kind int
		if err := rows.Scan(&source, &line, &m.TS, &kind, &text, &m.After); err != nil {
			return nil, err
		}
		if around != "" {
			if i := strings.Index(strings.ToLower(text), strings.ToLower(around)); i > 60 && i <= len(text) {
				text = "…" + strings.ToValidUTF8(text[i-50:], "")
			}
		}
		m.Ref, m.Kind, m.Text = ref(source, line), kindNames[kind], oneLine(text, 160)
		if len(out) > 0 && out[len(out)-1].Ref == m.Ref {
			continue // several calls on one line
		}
		out = append(out, m)
	}
	return out, rows.Err()
}

// Top returns the sessions with the most of a measure, with their numbers. groups is what
// Metrics returns for "session".
func (r *Reader) Top(ctx context.Context, groups []*Group, measure func(*Group) int64, n int) ([]SessionInfo, []*Group, error) {
	gs := slices.Clone(groups)
	sort.SliceStable(gs, func(a, b int) bool { return measure(gs[a]) > measure(gs[b]) })
	infos, out := []SessionInfo{}, []*Group{}
	for _, g := range gs {
		if len(out) == n || measure(g) == 0 {
			break
		}
		one, err := r.infos(ctx, "s.session = ? AND s.events > 0", "ORDER BY s.sub, s.events DESC LIMIT 1", g.Keys[0])
		if err != nil {
			return nil, nil, err
		}
		if len(one) > 0 {
			infos, out = append(infos, one[0]), append(out, g)
		}
	}
	return infos, out, nil
}

// Lines builds the condition that selects the stored lines of tool events.
func Lines(es []ToolEvent) string {
	by := map[string][]string{}
	for _, e := range es {
		by[e.Source] = append(by[e.Source], strconv.FormatInt(e.Line, 10))
	}
	var or []string
	for src, lines := range by {
		or = append(or, fmt.Sprintf("(source = %s AND line_no IN (%s))", store.Quote(src), strings.Join(lines, ",")))
	}
	sort.Strings(or)
	return "(" + strings.Join(or, " OR ") + ")"
}
