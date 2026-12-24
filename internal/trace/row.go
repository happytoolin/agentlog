// Package trace defines the stored event row and the Parquet layout.
package trace

import "time"

// Row is one stored event. Raw is the exact source line (or source record as JSON for
// database sources); every other field is derived from it.
type Row struct {
	Agent           string
	Machine         string
	SessionID       string
	IsSubagent      bool
	TS              *time.Time
	Type            string
	Role            string
	Model           string
	Tool            string
	Cwd             string
	GitBranch       string
	InputTokens     *int64
	OutputTokens    *int64
	CacheReadTokens *int64
	Text            string
	Source          string
	LineNo          int64
	Raw             string
}

// Month is the partition the row belongs to.
func (r *Row) Month(fallback string) string {
	if r.TS != nil {
		return r.TS.UTC().Format("2006-01")
	}
	return fallback
}

// Columns are the Parquet columns, in file order. Agent and machine are also partition
// folder names (agent=<a>/machine=<m>/month=<YYYY-MM>).
const Columns = `agent VARCHAR, machine VARCHAR, session_id VARCHAR, is_subagent BOOLEAN, ts TIMESTAMPTZ,
type VARCHAR, role VARCHAR, model VARCHAR, tool VARCHAR, cwd VARCHAR, git_branch VARCHAR,
input_tokens BIGINT, output_tokens BIGINT, cache_read_tokens BIGINT, text VARCHAR,
source VARCHAR, line_no BIGINT, raw VARCHAR`

func nz(s string) any {
	if s == "" {
		return nil
	}
	return s
}

func ni(p *int64) any {
	if p == nil {
		return nil
	}
	return *p
}

// Values returns the row in column order for the DuckDB appender (nil = NULL).
func (r *Row) Values() []any {
	var ts any
	if r.TS != nil {
		ts = r.TS.UTC()
	}
	return []any{nz(r.Agent), nz(r.Machine), nz(r.SessionID), r.IsSubagent, ts,
		nz(r.Type), nz(r.Role), nz(r.Model), nz(r.Tool), nz(r.Cwd), nz(r.GitBranch),
		ni(r.InputTokens), ni(r.OutputTokens), ni(r.CacheReadTokens), nz(r.Text),
		nz(r.Source), r.LineNo, r.Raw}
}

// Size is the approximate memory the row holds, for flush decisions.
func (r *Row) Size() int { return len(r.Raw) + len(r.Text) + 256 }

// TitleTypes are metadata lines that name a session. Higher priority wins.
var TitleTypes = map[string]int{
	"custom-title":                  3, // set by the user (Claude Code)
	"ai-title":                      2,
	"session_info":                  2, // pi
	"event_msg/thread_name_updated": 2, // Codex
	"db/session":                    2, // OpenCode, Z Code
	"agent-name":                    1,
	"t3/thread":                     1, // T3 Code
	"orca/worker":                   1, // Orca
}
