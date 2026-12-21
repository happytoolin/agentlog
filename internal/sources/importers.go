package sources

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"

	"github.com/spa5k/agentlog/internal/extract"
	"github.com/spa5k/agentlog/internal/trace"
	"github.com/tidwall/gjson"
	_ "modernc.org/sqlite"
)

// Event is one imported record. Parsed events hold a transcript line that the live
// parsers understand; the others carry their derived columns in Row.
type Event struct {
	Row    trace.Row
	Parsed bool
}

// Importer reads a one-time source of old traces.
type Importer struct {
	Name string
	Desc string
	// Detect returns a short description of what exists on this machine, or "" if nothing.
	Detect func(home string) string
	// Run yields events. have holds session ids and file stems already stored.
	Run func(home string, have map[string]bool, yield func(Event) error) error
}

// Importers are all one-time sources agentlog knows.
var Importers = []Importer{
	{"files", "Transcript files outside the live folders: other Codex homes (~/.codex-*), Factory, VS Code Copilot, and files restored into ~/.local/state/agentlog/restored", detectFiles, importFiles},
	{"cursor-ide", "Cursor editor chats (state.vscdb)", detectCursorIDE, importCursorIDE},
	{"opencode", "OpenCode sessions (opencode.db)", detectOpenCode, importOpenCode},
	{"goose", "goose sessions (sessions.db)", detectGoose, importGoose},
	{"codex-db", "Codex threads that exist only in thread_history (their rollout files are gone)", detectCodexDB, importCodexDB},
	{"tracedecay", "TraceDecay's copy of sessions whose transcript files are gone", detectTraceDecay, importTraceDecay},
}

func ImporterByName(name string) (Importer, bool) {
	for _, i := range Importers {
		if i.Name == name {
			return i, true
		}
	}
	return Importer{}, false
}

// RestoredDir is where `agentlog import files` also looks: a home-like folder for
// transcript files restored from backups.
func RestoredDir(stateDir string) string { return filepath.Join(stateDir, "restored") }

// openDB opens a SQLite database read-only. immutable=1 reads a database that another
// app keeps open with an exclusive lock (Cursor).
func openDB(path string) (*sql.DB, error) {
	if _, err := os.Stat(path); err != nil {
		return nil, err
	}
	for _, q := range []string{"?mode=ro", "?mode=ro&immutable=1"} {
		db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(path)+q)
		if err != nil {
			continue
		}
		var n int
		if err := db.QueryRow("select count(*) from sqlite_master").Scan(&n); err == nil {
			return db, nil
		}
		db.Close()
	}
	return nil, fmt.Errorf("cannot open %s read-only", path)
}

func tables(db *sql.DB) map[string]bool {
	out := map[string]bool{}
	rows, err := db.Query("select name from sqlite_master where type='table'")
	if err != nil {
		return out
	}
	defer rows.Close()
	for rows.Next() {
		var n string
		rows.Scan(&n)
		out[n] = true
	}
	return out
}

// rowMaps runs a query and yields each row as a column->value map.
func rowMaps(db *sql.DB, q string, args []any, fn func(map[string]any) error) error {
	rows, err := db.Query(q, args...)
	if err != nil {
		return err
	}
	defer rows.Close()
	cols, _ := rows.Columns()
	for rows.Next() {
		vals := make([]any, len(cols))
		ptrs := make([]any, len(cols))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return err
		}
		m := make(map[string]any, len(cols))
		for i, c := range cols {
			if b, ok := vals[i].([]byte); ok {
				m[c] = string(b)
			} else {
				m[c] = vals[i]
			}
		}
		if err := fn(m); err != nil {
			return err
		}
	}
	return rows.Err()
}

func s(v any) string {
	switch x := v.(type) {
	case nil:
		return ""
	case string:
		return x
	default:
		return fmt.Sprint(x)
	}
}

func mustJSON(v any) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// parsedJSON returns a JSON string column as a parsed value, or the string itself.
func parsedJSON(v any) any {
	str, ok := v.(string)
	if !ok {
		return v
	}
	var out any
	if json.Unmarshal([]byte(str), &out) == nil {
		return out
	}
	return str
}

func text(vals ...any) string {
	var out []string
	for _, v := range vals {
		if v == nil {
			continue
		}
		extract.CollectText(gjson.Parse(mustJSON(v)), &out, 0)
	}
	return strings.Join(out, "\n")
}

func i64(v any) *int64 {
	switch x := v.(type) {
	case int64:
		return &x
	case float64:
		if x == float64(int64(x)) {
			n := int64(x)
			return &n
		}
	}
	return nil
}

// ---------------------------------------------------------------- files

type fileGroup struct{ agent, base, glob string }

func fileGroups(home, stateDir string) []fileGroup {
	var g []fileGroup
	// Other Codex homes: ~/.codex-* folders that hold sessions (profiles, old installs).
	homes, _ := filepath.Glob(filepath.Join(home, ".codex?*"))
	profiles, _ := filepath.Glob(filepath.Join(home, ".codex-profiles", "*"))
	for _, h := range append(homes, profiles...) {
		for _, sub := range []string{"sessions/**/rollout-*.jsonl", "sessions/**/rollout-*.zst", "archived_sessions/rollout-*"} {
			g = append(g, fileGroup{"codex", h, sub})
		}
	}
	r := RestoredDir(stateDir)
	for _, src := range LiveSources {
		for _, gl := range src.Globs {
			g = append(g, fileGroup{src.Name, r, gl})
		}
	}
	return g
}

func detectFiles(home string) string {
	n := 0
	for _, g := range fileGroups(home, stateDirFor(home)) {
		n += len(glob(g.base, g.glob))
	}
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("%d files", n)
}

// stateDirFor is overridden by the CLI with the configured state folder.
var stateDirFor = func(home string) string { return filepath.Join(home, ".local", "state", "agentlog") }

// SetStateDir tells importers where the restored folder is.
func SetStateDir(dir string) { stateDirFor = func(string) string { return dir } }

func importFiles(home string, _ map[string]bool, yield func(Event) error) error {
	for _, g := range fileGroups(home, stateDirFor(home)) {
		for _, p := range glob(g.base, g.glob) {
			if !strings.HasSuffix(p, ".jsonl") && !strings.HasSuffix(p, ".zst") {
				continue
			}
			root := home
			if strings.HasPrefix(g.base, RestoredDir(stateDirFor(home))) {
				root = g.base
			}
			rel, _ := filepath.Rel(root, p)
			lines, err := AllLines(p)
			if err != nil {
				return err
			}
			sid := strings.SplitN(filepath.Base(p), ".", 2)[0]
			for _, l := range lines {
				if err := yield(Event{Parsed: true, Row: trace.Row{Agent: g.agent, SessionID: sid, Source: filepath.ToSlash(rel),
					LineNo: l.No, Raw: extract.Line(l.Data), IsSubagent: strings.Contains(filepath.ToSlash(rel), "/subagents/")}}); err != nil {
					return err
				}
			}
		}
	}
	return nil
}

// ---------------------------------------------------------------- Cursor editor

func cursorDB(home string) string {
	for _, p := range []string{
		"Library/Application Support/Cursor/User/globalStorage/state.vscdb",
		".config/Cursor/User/globalStorage/state.vscdb",
		"AppData/Roaming/Cursor/User/globalStorage/state.vscdb",
	} {
		if _, err := os.Stat(filepath.Join(home, p)); err == nil {
			return p
		}
	}
	return ""
}

func detectCursorIDE(home string) string {
	p := cursorDB(home)
	if p == "" {
		return ""
	}
	db, err := openDB(filepath.Join(home, p))
	if err != nil {
		return ""
	}
	defer db.Close()
	var n int
	db.QueryRow("select count(*) from cursorDiskKV where key like 'composerData:%'").Scan(&n)
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("%d chats", n)
}

func importCursorIDE(home string, _ map[string]bool, yield func(Event) error) error {
	rel := cursorDB(home)
	if rel == "" {
		return nil
	}
	db, err := openDB(filepath.Join(home, rel))
	if err != nil {
		return err
	}
	defer db.Close()
	meta := map[string]gjson.Result{}
	err = rowMaps(db, "select key, value from cursorDiskKV where key like 'composerData:%'", nil, func(m map[string]any) error {
		meta[strings.SplitN(s(m["key"]), ":", 2)[1]] = gjson.Parse(s(m["value"]))
		return nil
	})
	if err != nil {
		return err
	}
	var n int64
	return rowMaps(db, "select key, value from cursorDiskKV where key like 'bubbleId:%'", nil, func(m map[string]any) error {
		key, raw := s(m["key"]), extract.Line([]byte(s(m["value"])))
		v := gjson.Parse(raw)
		if !v.IsObject() {
			return nil
		}
		parts := strings.SplitN(key, ":", 3)
		c := meta[parts[1]]
		ts := extract.TS(v.Get("createdAt"))
		if ts == nil {
			ts = extract.TS(c.Get("createdAt"))
		}
		mode := c.Get("unifiedMode").String()
		if mode == "" {
			mode = "chat"
		}
		role := map[int64]string{1: "user", 2: "assistant"}[v.Get("type").Int()]
		tf := v.Get("toolFormerData")
		var texts []string
		for _, part := range []gjson.Result{v.Get("text"), v.Get("thinking.text"), tf.Get("params"), tf.Get("result")} {
			if part.Exists() && part.Type != gjson.Null {
				extract.CollectText(part, &texts, 0)
			}
		}
		row := trace.Row{Agent: "cursor-ide", SessionID: parts[1], Source: filepath.ToSlash(rel) + "#" + key, LineNo: n,
			Raw: `{"key":` + mustJSON(key) + `,"value":` + raw + `}`, TS: ts, Type: "bubble/" + mode, Role: role,
			Model: v.Get("modelInfo.modelName").String(), Tool: tf.Get("name").String(), Text: strings.Join(texts, "\n")}
		n++
		return yield(Event{Row: row})
	})
}

// ---------------------------------------------------------------- OpenCode

const opencodeRel = ".local/share/opencode/opencode.db"

func detectOpenCode(home string) string {
	db, err := openDB(filepath.Join(home, opencodeRel))
	if err != nil {
		return ""
	}
	defer db.Close()
	if !tables(db)["message"] {
		return ""
	}
	var n int
	db.QueryRow("select count(*) from session").Scan(&n)
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("%d sessions", n)
}

func importOpenCode(home string, _ map[string]bool, yield func(Event) error) error {
	db, err := openDB(filepath.Join(home, opencodeRel))
	if err != nil {
		return nil
	}
	defer db.Close()
	t := tables(db)
	if !t["session"] || !t["message"] || !t["part"] {
		return nil
	}
	dirs := map[string]string{}
	rowMaps(db, "select id, directory from session", nil, func(m map[string]any) error {
		dirs[s(m["id"])] = s(m["directory"])
		return nil
	})
	msgs := map[string]gjson.Result{}
	var n int64
	err = rowMaps(db, "select * from message order by session_id, time_created, id", nil, func(m map[string]any) error {
		d := gjson.Parse(s(m["data"]))
		msgs[s(m["id"])] = d
		rec := map[string]any{"table": "message"}
		for k, v := range m {
			rec[k] = v
		}
		rec["data"] = parsedJSON(m["data"])
		model := d.Get("model.modelID").String()
		if model == "" {
			model = d.Get("modelID").String()
		}
		row := trace.Row{Agent: "opencode", SessionID: s(m["session_id"]), Source: opencodeRel + "#message", LineNo: n,
			Raw: mustJSON(rec), TS: extract.TS(gjson.Parse(s(m["time_created"]))), Type: "message", Role: d.Get("role").String(),
			Model: model, Cwd: dirs[s(m["session_id"])], InputTokens: extract.Int(d.Get("tokens.input")),
			OutputTokens: extract.Int(d.Get("tokens.output")), CacheReadTokens: extract.Int(d.Get("tokens.cache.read"))}
		n++
		return yield(Event{Row: row})
	})
	if err != nil {
		return err
	}
	return rowMaps(db, "select * from part order by session_id, time_created, id", nil, func(m map[string]any) error {
		d := gjson.Parse(s(m["data"]))
		msg := msgs[s(m["message_id"])]
		rec := map[string]any{"table": "part"}
		for k, v := range m {
			rec[k] = v
		}
		rec["data"] = parsedJSON(m["data"])
		var texts []string
		for _, part := range []gjson.Result{d.Get("text"), d.Get("state.input"), d.Get("state.output")} {
			if part.Exists() && part.Type != gjson.Null {
				extract.CollectText(part, &texts, 0)
			}
		}
		row := trace.Row{Agent: "opencode", SessionID: s(m["session_id"]), Source: opencodeRel + "#part", LineNo: n,
			Raw: mustJSON(rec), TS: extract.TS(gjson.Parse(s(m["time_created"]))), Type: "part/" + d.Get("type").String(),
			Role: msg.Get("role").String(), Model: msg.Get("model.modelID").String(), Tool: d.Get("tool").String(),
			Cwd: dirs[s(m["session_id"])], Text: strings.Join(texts, "\n")}
		n++
		return yield(Event{Row: row})
	})
}

// ---------------------------------------------------------------- goose

const gooseRel = ".local/share/goose/sessions/sessions.db"

func detectGoose(home string) string {
	db, err := openDB(filepath.Join(home, gooseRel))
	if err != nil {
		return ""
	}
	defer db.Close()
	var n int
	db.QueryRow("select count(distinct session_id) from messages").Scan(&n)
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("%d sessions", n)
}

func importGoose(home string, _ map[string]bool, yield func(Event) error) error {
	db, err := openDB(filepath.Join(home, gooseRel))
	if err != nil {
		return nil
	}
	defer db.Close()
	if !tables(db)["messages"] {
		return nil
	}
	dirs := map[string]string{}
	if tables(db)["sessions"] {
		rowMaps(db, "select id, working_dir from sessions", nil, func(m map[string]any) error {
			dirs[s(m["id"])] = s(m["working_dir"])
			return nil
		})
	}
	var n int64
	return rowMaps(db, "select * from messages order by session_id, created_timestamp", nil, func(m map[string]any) error {
		rec := map[string]any{"table": "messages"}
		for k, v := range m {
			rec[k] = v
		}
		content := parsedJSON(m["content_json"])
		ts := extract.TS(gjson.Parse(s(m["created_timestamp"])))
		row := trace.Row{Agent: "goose", SessionID: s(m["session_id"]), Source: gooseRel + "#messages", LineNo: n,
			Raw: mustJSON(rec), TS: ts, Type: "message", Role: s(m["role"]), Cwd: dirs[s(m["session_id"])], Text: text(content)}
		n++
		return yield(Event{Row: row})
	})
}

// ---------------------------------------------------------------- Codex thread history

const codexDBRel = ".codex/thread_history_1.sqlite"

func detectCodexDB(home string) string {
	db, err := openDB(filepath.Join(home, codexDBRel))
	if err != nil {
		return ""
	}
	defer db.Close()
	var n int
	db.QueryRow("select count(distinct thread_id) from thread_items").Scan(&n)
	if n == 0 {
		return ""
	}
	return fmt.Sprintf("%d threads (only those without rollout files are imported)", n)
}

func importCodexDB(home string, have map[string]bool, yield func(Event) error) error {
	db, err := openDB(filepath.Join(home, codexDBRel))
	if err != nil {
		return nil
	}
	defer db.Close()
	if !tables(db)["thread_items"] {
		return nil
	}
	var threads []string
	rowMaps(db, "select distinct thread_id from thread_items", nil, func(m map[string]any) error {
		if t := s(m["thread_id"]); !have[t] {
			threads = append(threads, t)
		}
		return nil
	})
	for _, t := range threads {
		var n int64
		err := rowMaps(db, "select * from thread_items where thread_id=? order by rollout_ordinal", []any{t}, func(m map[string]any) error {
			rec := map[string]any{}
			for k, v := range m {
				rec[k] = v
			}
			item := parsedJSON(m["item_json"])
			rec["item_json"] = item
			role := ""
			if s(m["item_type"]) == "userMessage" {
				role = "user"
			}
			row := trace.Row{Agent: "codex", SessionID: t, Source: codexDBRel + "#thread_items", LineNo: n, Raw: mustJSON(rec),
				TS: extract.TS(gjson.Parse(s(m["created_at_ms"]))), Type: "thread_item/" + s(m["item_type"]), Role: role, Text: text(item)}
			n++
			return yield(Event{Row: row})
		})
		if err != nil {
			return err
		}
	}
	return nil
}

// ---------------------------------------------------------------- TraceDecay LCM

func traceDecayDBs(home string) []string {
	dbs, _ := filepath.Glob(filepath.Join(home, ".tracedecay", "projects", "*", "sessions.db"))
	if _, err := os.Stat(filepath.Join(home, ".tracedecay", "user-sessions.db")); err == nil {
		dbs = append(dbs, filepath.Join(home, ".tracedecay", "user-sessions.db"))
	}
	return dbs
}

func detectTraceDecay(home string) string {
	if n := len(traceDecayDBs(home)); n > 0 {
		return fmt.Sprintf("%d session stores", n)
	}
	return ""
}

func importTraceDecay(home string, have map[string]bool, yield func(Event) error) error {
	seen := map[string]bool{}
	for _, p := range traceDecayDBs(home) {
		db, err := openDB(p)
		if err != nil {
			continue
		}
		t := tables(db)
		if !t["sessions"] || !t["lcm_raw_messages"] {
			db.Close()
			continue
		}
		type sess struct {
			provider, id, path, project string
			sub                         bool
		}
		var todo []sess
		rowMaps(db, "select provider, session_id, transcript_path, project_path, is_subagent from sessions", nil, func(m map[string]any) error {
			x := sess{s(m["provider"]), s(m["session_id"]), s(m["transcript_path"]), s(m["project_path"]), s(m["is_subagent"]) == "1"}
			k := x.provider + "|" + x.id
			if have[x.id] || seen[k] {
				return nil
			}
			if x.path != "" {
				if _, err := os.Stat(x.path); err == nil {
					return nil // the live ingest reads the transcript itself
				}
			}
			seen[k] = true
			todo = append(todo, x)
			return nil
		})
		rel, _ := filepath.Rel(home, p)
		for _, x := range todo {
			var n int64
			err := rowMaps(db, `select provider, message_id, session_id, role, ordinal, timestamp, content, storage_kind,
				payload_ref, placeholder_text from lcm_raw_messages where provider=? and session_id=? order by ordinal`,
				[]any{x.provider, x.id}, func(m map[string]any) error {
					rec := map[string]any{}
					for k, v := range m {
						rec[k] = v
					}
					rec["transcript_path"] = x.path
					txt := s(m["content"])
					if txt == "" {
						txt = s(m["placeholder_text"])
					}
					row := trace.Row{Agent: x.provider, SessionID: x.id, Source: "tracedecay:" + filepath.ToSlash(rel) + "#lcm_raw_messages",
						LineNo: n, Raw: mustJSON(rec), TS: extract.TS(gjson.Parse(s(m["timestamp"]))), Type: "tracedecay/lcm",
						Role: s(m["role"]), Cwd: x.project, IsSubagent: x.sub, Text: txt}
					n++
					return yield(Event{Row: row})
				})
			if err != nil {
				db.Close()
				return err
			}
		}
		db.Close()
	}
	return nil
}

var _ = i64
