package sources

import (
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/happytoolin/agentlog/internal/extract"
	"github.com/happytoolin/agentlog/internal/trace"
	"github.com/tidwall/gjson"
)

const (
	opencodeRel = ".local/share/opencode/opencode.db"
	zcodeRel    = ".zcode/cli/db/db.sqlite" // Z Code uses OpenCode's first layout
)

// SessionType is the type of the row that holds a database session's title and parent.
const SessionType = "db/session"

// Quiet is how long a session must be unchanged before it is read from a database. The
// agents rewrite rows while they stream, and every version would be stored.
var Quiet = 10 * time.Minute

func detectOpenCode(rel string) func(string) string {
	return func(home string) string {
		db, err := openDB(filepath.Join(home, rel))
		if err != nil {
			return ""
		}
		defer db.Close()
		t, total := tables(db), 0
		for _, name := range []string{"session", "session_v2"} {
			var n int
			if t[name] {
				db.QueryRow("select count(*) from " + name).Scan(&n)
			}
			total += n
		}
		if total == 0 {
			return ""
		}
		return fmt.Sprintf("%d sessions", total)
	}
}

type ocSession struct {
	dir, parent string
	lines       map[string]int64 // next line number per table
}

// ocReader turns the rows of one database into events.
type ocReader struct {
	db         *sql.DB
	agent, rel string
	ses        map[string]*ocSession
	have       map[string]bool
	yield      func(Event) error
}

func importOpenCode(agent, rel string) func(string, map[string]bool, func(Event) error) error {
	return func(home string, have map[string]bool, yield func(Event) error) error {
		db, err := openDB(filepath.Join(home, rel))
		if os.IsNotExist(err) {
			return nil
		}
		if err != nil {
			return err
		}
		defer db.Close()
		t := tables(db)
		r := &ocReader{db: db, agent: agent, rel: rel, have: have, yield: yield}
		one, two := t["session"] && t["message"] && t["part"], t["session_v2"] && t["session_message"]
		if len(t) > 0 && !one && !two {
			return fmt.Errorf("%s has a layout that this version of agentlog does not know, so its sessions are not backed up", rel)
		}
		if one {
			if err := r.first(); err != nil {
				return err
			}
		}
		if two {
			return r.second(t["session_part"], have)
		}
		return nil
	}
}

// MessageKey marks a stored message id in the have map of an importer.
func MessageKey(id string) string { return "message:" + id }

// RowKey marks a stored version of a database row in the have map of an importer. The
// first imports formatted the JSON differently, so their raw text cannot be compared.
func RowKey(table, id, updated string) string { return "row:" + table + "|" + id + "|" + updated }

func (r *ocReader) sessions(table string) error {
	r.ses = map[string]*ocSession{}
	return rowMaps(r.db, "select id, parent_id, directory, title, version, time_created, time_updated from "+table+" where time_updated < ? order by id",
		[]any{time.Now().Add(-Quiet).UnixMilli()}, func(m map[string]any) error {
			id, updated := s(m["id"]), m["time_updated"]
			ses := &ocSession{dir: s(m["directory"]), parent: s(m["parent_id"]), lines: map[string]int64{}}
			r.ses[id] = ses
			delete(m, "time_updated") // store the row again only when it says something new
			return r.emit(table, id, m, trace.Row{Type: SessionType, TS: extract.TS(gjson.Parse(s(updated)))})
		})
}

// emit stores one database row. Rows of sessions that were not listed are skipped.
func (r *ocReader) emit(table, session string, m map[string]any, row trace.Row) error {
	ses := r.ses[session]
	if ses == nil {
		return nil
	}
	rec := map[string]any{"table": table}
	for k, v := range m {
		rec[k] = v
	}
	if d, ok := m["data"]; ok {
		rec["data"] = parsedJSON(d)
	}
	row.Agent, row.SessionID, row.Cwd, row.IsSubagent = r.agent, session, ses.dir, ses.parent != ""
	row.Source, row.LineNo, row.Raw = r.rel+"#"+table+"/"+session, ses.lines[table], mustJSON(rec)
	if row.TS == nil {
		row.TS = extract.TS(gjson.Parse(s(m["time_created"])))
	}
	ses.lines[table]++
	if r.have[RowKey(table, s(m["id"]), s(m["time_updated"]))] {
		return nil
	}
	return r.yield(Event{Row: row})
}

func collect(vs ...gjson.Result) string {
	var out []string
	for _, v := range vs {
		if v.Exists() && v.Type != gjson.Null {
			extract.CollectText(v, &out, 0)
		}
	}
	return strings.Join(out, "\n")
}

// first reads the layout with session, message and part (OpenCode 1, Z Code).
func (r *ocReader) first() error {
	if err := r.sessions("session"); err != nil {
		return err
	}
	type msg struct{ role, model string }
	msgs := map[string]msg{}
	err := rowMaps(r.db, "select * from message order by session_id, time_created, id", nil, func(m map[string]any) error {
		d := gjson.Parse(s(m["data"]))
		x := msg{role: d.Get("role").String()}
		for _, k := range []string{"model.modelID", "modelID", "modelId", "modelSelection.modelId"} {
			if x.model == "" {
				x.model = d.Get(k).String()
			}
		}
		msgs[s(m["id"])] = x
		return r.emit("message", s(m["session_id"]), m, trace.Row{Type: "message", Role: x.role, Model: x.model,
			InputTokens: extract.Int(d.Get("tokens.input")), OutputTokens: extract.Int(d.Get("tokens.output")),
			CacheReadTokens: extract.Int(d.Get("tokens.cache.read"))})
	})
	if err != nil {
		return err
	}
	return rowMaps(r.db, "select * from part order by session_id, time_created, id", nil, func(m map[string]any) error {
		d, x := gjson.Parse(s(m["data"])), msgs[s(m["message_id"])]
		return r.emit("part", s(m["session_id"]), m, trace.Row{Type: "part/" + d.Get("type").String(), Role: x.role, Model: x.model,
			Tool: d.Get("tool").String(), Text: collect(d.Get("text"), d.Get("state.input"), d.Get("state.output"), d.Get("state.error"))})
	})
}

// second reads OpenCode 2: session_v2, session_message (one row per event of the session)
// and session_part (the content of an assistant message). Messages that were stored from
// the first layout, before OpenCode was updated, are skipped.
func (r *ocReader) second(parts bool, have map[string]bool) error {
	if err := r.sessions("session_v2"); err != nil {
		return err
	}
	part := func(d gjson.Result, model string) trace.Row {
		return trace.Row{Type: "part/" + d.Get("type").String(), Role: "assistant", Model: model, Tool: d.Get("name").String(),
			Text: collect(d.Get("text"), d.Get("state.input"), d.Get("state.content"), d.Get("state.error.message"))}
	}
	models, skip := map[string]string{}, map[string]bool{}
	err := rowMaps(r.db, "select * from session_message order by session_id, seq", nil, func(m map[string]any) error {
		id, session, typ, d := s(m["id"]), s(m["session_id"]), s(m["type"]), gjson.Parse(s(m["data"]))
		if have[MessageKey(id)] {
			skip[id] = true
			return nil
		}
		model := d.Get("model.id").String()
		models[id] = model
		row := trace.Row{Type: "message/" + typ, Model: model, InputTokens: extract.Int(d.Get("tokens.input")),
			OutputTokens: extract.Int(d.Get("tokens.output")), CacheReadTokens: extract.Int(d.Get("tokens.cache.read"))}
		switch typ {
		case "user":
			row.Role, row.Text = "user", d.Get("text").String()
		case "assistant":
			row.Role, row.Text = "assistant", d.Get("error.message").String()
		case "shell":
			row.Role, row.Tool, row.Text = "tool", "shell", collect(d.Get("command"), d.Get("output"))
		case "compaction":
			row.Role, row.Text = "assistant", d.Get("summary").String()
		default: // text that OpenCode adds: system, synthetic, skill
			row.Role, row.Text = "system", d.Get("text").String()
		}
		if err := r.emit("session_message", session, m, row); err != nil {
			return err
		}
		// Older rows hold the content inline instead of in session_part.
		for i, c := range d.Get("content").Array() {
			if err := r.emit("session_message.content", session, map[string]any{"message_id": id, "ordinal": i,
				"time_created": m["time_created"], "data": c.Raw}, part(c, model)); err != nil {
				return err
			}
		}
		return nil
	})
	if err != nil || !parts {
		return err
	}
	return rowMaps(r.db, `select p.* from session_part p join session_message m on m.id = p.message_id order by p.session_id, m.seq, p.ordinal`, nil,
		func(m map[string]any) error {
			id := s(m["message_id"])
			if skip[id] {
				return nil
			}
			d := gjson.Parse(s(m["data"]))
			row := part(d, models[id])
			row.Type = "part/" + s(m["type"])
			return r.emit("session_part", s(m["session_id"]), m, row)
		})
}
