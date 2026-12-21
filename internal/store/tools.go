package store

import (
	"context"
	"fmt"
	"strings"
)

// Filter narrows the built-in queries. Empty fields are ignored.
type Filter struct {
	Agent     string `json:"agent,omitempty" jsonschema:"agent name such as claude, codex, cursor, pi"`
	Machine   string `json:"machine,omitempty" jsonschema:"machine id, or a prefix followed by * (macbook*)"`
	Project   string `json:"project,omitempty" jsonschema:"substring of the working folder (cwd)"`
	Branch    string `json:"branch,omitempty" jsonschema:"exact git branch"`
	Since     string `json:"since,omitempty" jsonschema:"earliest time: YYYY-MM-DD, RFC3339, or a duration such as 7d or 12h"`
	Until     string `json:"until,omitempty" jsonschema:"latest time: YYYY-MM-DD or RFC3339"`
	Subagents bool   `json:"include_subagents,omitempty" jsonschema:"include subagents and automatic sessions such as Codex approval reviews"`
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
	if f.Project != "" {
		c = append(c, "cwd ILIKE "+Quote("%"+f.Project+"%"))
	}
	if f.Branch != "" {
		c = append(c, "git_branch = "+Quote(f.Branch))
	}
	if f.Since != "" {
		t, err := timeExpr(f.Since)
		if err != nil {
			return "", err
		}
		c = append(c, "ts >= "+t)
	}
	if f.Until != "" {
		t, err := timeExpr(f.Until)
		if err != nil {
			return "", err
		}
		c = append(c, "ts <= "+t)
	}
	if !f.Subagents {
		c = append(c, "NOT coalesce(is_subagent, false)")
	}
	if len(c) == 0 {
		return "true", nil
	}
	return strings.Join(c, " AND "), nil
}

func timeExpr(s string) (string, error) {
	s = strings.TrimSpace(s)
	if n := len(s); n > 1 {
		unit := map[byte]string{'d': "day", 'h': "hour", 'm': "minute", 'w': "week"}[s[n-1]]
		var v int
		if _, err := fmt.Sscanf(s[:n-1], "%d", &v); err == nil && unit != "" {
			return fmt.Sprintf("now() - INTERVAL %d %s", v, unit), nil
		}
	}
	if len(s) < 10 || strings.ContainsAny(s, "'\\;") {
		return "", fmt.Errorf("time %q: use YYYY-MM-DD, RFC3339, or a duration such as 7d", s)
	}
	return Quote(s) + "::TIMESTAMPTZ", nil
}

// Search finds events whose text contains every word of query (case-insensitive),
// newest first.
func (q *Query) Search(ctx context.Context, query string, f Filter, limit, snippet int) (*Result, error) {
	w, err := f.where()
	if err != nil {
		return nil, err
	}
	var terms []string
	for _, t := range strings.Fields(query) {
		terms = append(terms, "text ILIKE "+Quote("%"+t+"%"))
	}
	if len(terms) == 0 {
		return nil, fmt.Errorf("query is empty")
	}
	first := Quote(strings.ToLower(strings.Fields(query)[0]))
	sql := fmt.Sprintf(`SELECT ts, agent, machine, session_id, role, type, cwd,
		CASE WHEN length(text) <= %[1]d THEN text
		     ELSE substr(text, greatest(1, instr(lower(text), %[2]s) - %[1]d // 3)::BIGINT, %[1]d) END AS snippet
		FROM t WHERE %[3]s AND %[4]s ORDER BY ts DESC NULLS LAST LIMIT %[5]d`,
		snippet, first, w, strings.Join(terms, " AND "), limit)
	return q.Select(ctx, sql, limit, snippet+40)
}

// Sessions lists sessions with their first user prompt, newest first. query, when set,
// keeps only sessions with an event whose text contains it.
func (q *Query) Sessions(ctx context.Context, query string, f Filter, limit int) (*Result, error) {
	w, err := f.where()
	if err != nil {
		return nil, err
	}
	having := ""
	if query != "" {
		having = "HAVING bool_or(text ILIKE " + Quote("%"+query+"%") + ")"
	}
	sql := fmt.Sprintf(`SELECT agent, machine, session_id, min(ts) AS started, max(ts) AS ended, count(*) AS events,
		any_value(cwd) FILTER (WHERE cwd IS NOT NULL) AS cwd, any_value(git_branch) FILTER (WHERE git_branch IS NOT NULL) AS branch,
		arg_min(left(text, 160), ts) FILTER (WHERE role = 'user' AND text IS NOT NULL AND NOT starts_with(ltrim(text), '<')
			AND coalesce(json_extract_string(raw, '$.message.content[0].type'), '') <> 'tool_result') AS first_prompt
		FROM t_raw WHERE %s GROUP BY agent, machine, session_id %s ORDER BY ended DESC NULLS LAST LIMIT %d`, w, having, limit)
	return q.Select(ctx, sql, limit, 200)
}

// Session returns one session's events in order, a page at a time.
func (q *Query) Session(ctx context.Context, id string, offset, limit, maxText int, all bool) (*Result, error) {
	cond := "text IS NOT NULL"
	if all {
		cond = "true"
	}
	sql := fmt.Sprintf(`SELECT ts, agent, role, type, tool, text FROM t
		WHERE session_id = %s AND %s ORDER BY ts NULLS LAST, source, line_no LIMIT %d OFFSET %d`,
		Quote(id), cond, limit, offset)
	return q.Select(ctx, sql, limit, maxText)
}

// Stats counts events, sessions and tokens grouped by the given columns.
func (q *Query) Stats(ctx context.Context, by []string, f Filter) (*Result, error) {
	allowed := map[string]string{"agent": "agent", "machine": "machine", "model": "model", "month": "month",
		"day": "ts::DATE", "project": "cwd", "branch": "git_branch"}
	var cols, names []string
	for _, b := range by {
		e, ok := allowed[b]
		if !ok {
			return nil, fmt.Errorf("group by %q: use agent, machine, model, month, day, project or branch", b)
		}
		cols = append(cols, e+" AS "+b)
		names = append(names, b)
	}
	if len(cols) == 0 {
		cols, names = []string{"agent", "machine"}, []string{"agent", "machine"}
	}
	w, err := f.where()
	if err != nil {
		return nil, err
	}
	sql := fmt.Sprintf(`SELECT %s, count(*) AS events, count(DISTINCT session_id) AS sessions,
		sum(output_tokens) AS output_tokens, min(ts)::DATE AS first, max(ts)::DATE AS last
		FROM t WHERE %s GROUP BY ALL ORDER BY events DESC LIMIT 500`, strings.Join(cols, ", "), w)
	_ = names
	return q.Select(ctx, sql, 500, 200)
}
