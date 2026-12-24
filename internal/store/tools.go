package store

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"
)

// Filter narrows the built-in queries. Empty fields are ignored.
type Filter struct {
	ExactProject string `json:"-"`
	Agent        string `json:"agent,omitempty" jsonschema:"agent name such as claude, codex, cursor, pi"`
	Machine      string `json:"machine,omitempty" jsonschema:"machine id, or a prefix followed by * (macbook*)"`
	Project      string `json:"project,omitempty" jsonschema:"substring of the working folder (cwd)"`
	Branch       string `json:"branch,omitempty" jsonschema:"exact git branch"`
	Since        string `json:"since,omitempty" jsonschema:"earliest time: YYYY-MM-DD, RFC3339, or a duration such as 7d or 12h"`
	Until        string `json:"until,omitempty" jsonschema:"latest time: YYYY-MM-DD (that whole day) or RFC3339"`
	Subagents    bool   `json:"include_subagents,omitempty" jsonschema:"include subagents and automatic sessions such as Codex approval reviews"`
}

func (f Filter) where() (string, error) {
	var c []string
	if f.Agent != "" {
		c = append(c, "agent = "+Quote(f.Agent))
	}
	if f.Machine != "" {
		if strings.HasSuffix(f.Machine, "*") {
			c = append(c, "machine LIKE "+Quote(strings.TrimSuffix(f.Machine, "*")+"%"))
		} else {
			c = append(c, "machine = "+Quote(f.Machine))
		}
	}
	if f.ExactProject != "" {
		c = append(c, "cwd = "+Quote(f.ExactProject))
	}
	if f.Project != "" {
		c = append(c, "contains(lower(cwd), lower("+Quote(f.Project)+"))")
	}
	if f.Branch != "" {
		c = append(c, "git_branch = "+Quote(f.Branch))
	}
	if f.Since != "" {
		t, err := ParseTime(f.Since, false)
		if err != nil {
			return "", err
		}
		c = append(c, "ts >= make_timestamptz("+strconv.FormatInt(t.UnixMicro(), 10)+")")
	}
	if f.Until != "" {
		t, err := ParseTime(f.Until, true)
		if err != nil {
			return "", err
		}
		c = append(c, "ts <= make_timestamptz("+strconv.FormatInt(t.UnixMicro(), 10)+")")
	}
	if !f.Subagents {
		c = append(c, "NOT coalesce(is_subagent, false)")
	}
	if len(c) == 0 {
		return "true", nil
	}
	return strings.Join(c, " AND "), nil
}

// ParseTime reads a time of a filter: a duration back from now, or a time in UTC, as all results
// are. A date without a time means the start of that day, or its end for the end of a range.
func ParseTime(s string, end bool) (time.Time, error) {
	s = strings.TrimSpace(s)
	if n := len(s); n > 1 {
		if v, err := strconv.Atoi(s[:n-1]); err == nil {
			unit := map[byte]time.Duration{'d': 24 * time.Hour, 'h': time.Hour, 'm': time.Minute, 'w': 7 * 24 * time.Hour}[s[n-1]]
			if unit > 0 {
				return time.Now().Add(-time.Duration(v) * unit), nil
			}
		}
	}
	if t, err := time.Parse(time.DateOnly, s); err == nil {
		if end {
			t = t.Add(24*time.Hour - time.Millisecond)
		}
		return t, nil
	}
	for _, l := range []string{time.RFC3339Nano, "2006-01-02T15:04:05", "2006-01-02 15:04:05", "2006-01-02 15:04"} {
		if t, err := time.Parse(l, s); err == nil {
			return t, nil
		}
	}
	return time.Time{}, fmt.Errorf("time %q: use YYYY-MM-DD, RFC3339, or a duration such as 7d", s)
}

// ScanOptions describes the options supported without the index.
type ScanOptions struct {
	Session, Sort string
	Tools, Any    bool
	PerSession    int
}

const messages = `(coalesce(tool,'')='' AND (role IN ('user','assistant') OR type IN ('compacted','compaction','message/compaction','response_item/reasoning','thread_item/reasoning')) AND NOT ends_with(coalesce(type,''),'/tool') AND CASE WHEN agent='claude' AND type='user' THEN coalesce(try(json_extract_string(raw,'$.message.content[0].type')),'') <> 'tool_result' ELSE true END)`

func (q *Query) resolve(ctx context.Context, id, project string) (string, error) {
	if id == "" {
		return "", fmt.Errorf("session id is required")
	}
	match := "session_id=" + Quote(id)
	if len(id) >= 6 && len(id) < 32 {
		match = "starts_with(session_id," + Quote(id) + ")"
	}
	if project != "" {
		match += " AND cwd=" + Quote(project)
	}
	r, err := q.Select(ctx, "SELECT DISTINCT session_id FROM t WHERE "+match+" LIMIT 2", 2, 0)
	if err != nil {
		return "", err
	}
	if len(r.Rows) == 0 {
		return "", fmt.Errorf("session %q not found", id)
	}
	if len(r.Rows) > 1 {
		return "", fmt.Errorf("ambiguous session prefix %q", id)
	}
	return r.Rows[0][0].(string), nil
}

func (q *Query) Scan(ctx context.Context, query string, f Filter, limit int, o ScanOptions) (*Result, error) {
	w, err := f.where()
	if err != nil {
		return nil, err
	}
	if o.Sort != "" && o.Sort != "recent" {
		return nil, fmt.Errorf("scan supports recent order only. Enable indexing for relevance")
	}
	if limit < 1 || o.PerSession < 0 {
		return nil, fmt.Errorf("invalid search limit")
	}
	if o.Session != "" {
		id, err := q.resolve(ctx, o.Session, f.ExactProject)
		if err != nil {
			return nil, err
		}
		w += " AND session_id=" + Quote(id)
	}
	if !o.Tools {
		w += " AND " + messages
	}
	var terms []string
	for _, t := range strings.Fields(query) {
		if strings.Contains(t, "\"") || strings.HasSuffix(t, "*") {
			return nil, fmt.Errorf("quoted phrases and prefixes require the search index")
		}
		terms = append(terms, "contains(lower(text),lower("+Quote(t)+"))")
	}
	if len(terms) == 0 {
		return nil, fmt.Errorf("query is empty")
	}
	join := " AND "
	if o.Any {
		join = " OR "
	}
	qualify := ""
	if o.PerSession > 0 {
		qualify = fmt.Sprintf(" QUALIFY row_number() OVER (PARTITION BY agent,machine,session_id ORDER BY ts DESC NULLS LAST, source,line_no) <= %d", o.PerSession)
	}
	stmt := `SELECT ts,agent,machine,session_id,role,type,cwd,source||'#'||line_no AS ref,
 substr(text,greatest(1,instr(lower(text),lower(` + Quote(strings.Fields(query)[0]) + `))-100),300) AS snippet FROM t_raw WHERE ` + w + " AND (" + strings.Join(terms, join) + ")" + qualify + " ORDER BY ts DESC NULLS LAST,source,line_no"
	r, err := q.Select(ctx, stmt, limit, 0)
	if err == nil {
		r.Note = "Parquet scan, newest first. Context windows require the index."
		if !o.Any && len(terms) > 1 {
			r.Note += " Only rows with every word are shown."
		}
	}
	return r, err
}

// Sessions lists sessions with their first user prompt, newest first. query, when set,
// keeps only sessions with an event whose text contains it.
func (q *Query) Sessions(ctx context.Context, query string, f Filter, limit int) (*Result, error) {
	w, err := f.where()
	if err != nil {
		return nil, err
	}
	if query != "" {
		return q.Scan(ctx, query, f, limit, ScanOptions{PerSession: 1})
	}
	sql := fmt.Sprintf(`SELECT agent, machine, session_id, min(ts) AS started, max(ts) AS ended, count(*) AS events,
		any_value(cwd) FILTER (WHERE cwd IS NOT NULL) AS cwd, any_value(git_branch) FILTER (WHERE git_branch IS NOT NULL) AS branch,
		arg_min(left(text, 160), ts) FILTER (WHERE role = 'user' AND text IS NOT NULL AND NOT starts_with(ltrim(text), '<')
			AND coalesce(try(json_extract_string(raw, '$.message.content[0].type')), '') <> 'tool_result') AS first_prompt
		FROM t_raw WHERE %s GROUP BY agent, machine, session_id ORDER BY ended DESC NULLS LAST LIMIT %d`, w, limit+1)
	return q.Select(ctx, sql, limit, 200)
}

func (q *Query) Session(ctx context.Context, id string, offset, limit, maxText int, all, tools bool) (*Result, error) {
	if offset < 0 || limit < 1 {
		return nil, fmt.Errorf("invalid session page")
	}
	id, err := q.resolve(ctx, id, "")
	if err != nil {
		return nil, err
	}
	cond := "true"
	if !all {
		cond = "text IS NOT NULL"
		if !tools {
			cond += " AND " + messages
		}
	}
	stmt := fmt.Sprintf("SELECT ts,agent,role,type,tool,text,source||'#'||line_no AS ref FROM t_raw WHERE session_id=%s AND %s ORDER BY ts NULLS LAST,source,line_no LIMIT %d OFFSET %d", Quote(id), cond, limit+1, offset)
	r, err := q.Select(ctx, stmt, limit, maxText)
	if err == nil {
		r.Page(offset)
	}
	return r, err
}
