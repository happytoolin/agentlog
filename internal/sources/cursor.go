package sources

import (
	"bytes"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"time"

	"github.com/happytoolin/agentlog/internal/extract"
	"github.com/happytoolin/agentlog/internal/trace"
	"github.com/tidwall/gjson"
)

// Cursor's transcripts have no times, models, tokens or tool results. Its own databases do: each
// agent has a store.db with every message as the model saw it, and index.db lists the runs.
var (
	cursorStores  = []string{".cursor/projects/*/sdk-agent-store/*/agents/*/store.db", ".cursor/chats/*/*/store.db"}
	cursorIndexes = []string{".cursor/projects/*/sdk-agent-store/*/index.db"}
	cursorOutputs = []string{".cursor/projects/*/agent-tools/*.txt"}
	cursorHelpers = []string{".cursor/projects/*/agent-transcripts/*/subagents/*.jsonl"}
	// T3 Code asks Cursor what each request cost, and keeps the answers here.
	cursorAccount = []string{".t3/userdata/usage-cursor-account-cache-v2.json"}
)

// Types of the rows that say what Cursor used: for a run, and for a request of the account.
const (
	CursorRunType   = "cursor/run"
	CursorUsageType = "cursor/usage"
)

func cursorFiles(roots []Root, globs []string) ([]File, []error) {
	return discover(roots, []Live{{Name: "cursor", Globs: globs}})
}

// CursorStores lists the databases with messages, CursorIndexes those with runs, CursorAccounts
// the files with the usage of an account, and CursorOutputs the full outputs of tools.
func CursorStores(roots []Root) ([]File, []error)   { return cursorFiles(roots, cursorStores) }
func CursorIndexes(roots []Root) ([]File, []error)  { return cursorFiles(roots, cursorIndexes) }
func CursorAccounts(roots []Root) ([]File, []error) { return cursorFiles(roots, cursorAccount) }
func CursorOutputs(roots []Root) ([]File, []error)  { return cursorFiles(roots, cursorOutputs) }

// CursorHelpers are the ids of the sessions that another one started.
func CursorHelpers(roots []Root) map[string]bool {
	files, _ := cursorFiles(roots, cursorHelpers)
	out := map[string]bool{}
	for _, f := range files {
		out[strings.TrimSuffix(filepath.Base(f.Path), ".jsonl")] = true
	}
	return out
}

func cursorSession(id string) string { return strings.TrimPrefix(id, "agent-") }

// CursorRuns reads the runs that have ended, and the folder of each session.
func CursorRuns(f File) ([]trace.Row, map[string]string, error) {
	db, err := openCursorDB(f.Path)
	if err != nil {
		return nil, nil, err
	}
	defer db.Close()
	if t := tables(db); !t["runs"] || !t["agents"] {
		return nil, nil, nil // no agent ran yet
	}
	cwd := map[string]string{}
	err = rowMaps(db, "SELECT agent_id, workspace_ref FROM agents", nil, func(m map[string]any) error {
		cwd[cursorSession(s(m["agent_id"]))] = s(m["workspace_ref"])
		return nil
	})
	if err != nil {
		return nil, nil, err
	}
	var out []trace.Row
	err = rowMaps(db, `SELECT run_id, agent_id, turn_number, status, model, model_params_json, error_code, usage_json,
		coalesce(started_at, created_at) started, coalesce(finished_at, cancelled_at, expired_at, updated_at) ended FROM runs ORDER BY created_at, run_id`, nil,
		func(m map[string]any) error {
			started, ok := extract.ParseTime(s(m["started"]))
			ended, _ := extract.ParseTime(s(m["ended"]))
			status := strings.ToLower(s(m["status"]))
			if status == "running" || status == "" {
				if time.Since(ended) < 24*time.Hour {
					return nil
				}
				status = "interrupted" // Cursor was closed during the run
			}
			u := gjson.Parse(s(m["usage_json"]))
			rec := map[string]any{"type": CursorRunType, "id": s(m["run_id"]), "turn": m["turn_number"], "status": status, "started": s(m["started"]), "ended": s(m["ended"])}
			for _, p := range gjson.Parse(s(m["model_params_json"])).Array() {
				switch v := p.Get("value").String(); p.Get("id").String() {
				case "effort", "reasoning", "reasoning_effort":
					rec["effort"] = v
				case "fast":
					rec["fast"] = v == "true"
				case "context":
					rec["context"] = v
				}
			}
			if e := s(m["error_code"]); e != "" {
				rec["error"] = e
			}
			if u.IsObject() {
				rec["usage"] = json.RawMessage(u.Raw)
			}
			id := cursorSession(s(m["agent_id"]))
			row := trace.Row{Agent: f.Agent, Machine: f.Machine, SessionID: id, Type: CursorRunType, Model: s(m["model"]), Cwd: cwd[id], Source: f.Rel() + "#runs", Raw: mustJSON(rec),
				InputTokens: extract.Int(u.Get("inputTokens")), OutputTokens: extract.Int(u.Get("outputTokens")), CacheReadTokens: extract.Int(u.Get("cacheReadTokens"))}
			if ok {
				at := started.UTC().Truncate(time.Millisecond)
				row.TS = &at
			}
			out = append(out, row)
			return nil
		})
	return out, cwd, err
}

// CursorAccount reads what each request of an account used and cost. The file has one array of
// numbers for each request, and lists some requests twice. The name of the account is left out.
func CursorAccount(f File) ([]trace.Row, error) {
	b, err := os.ReadFile(f.Path)
	if err != nil {
		return nil, err
	}
	j := gjson.ParseBytes(b)
	if !gjson.ValidBytes(b) || j.Get("version").Int() != 2 {
		return nil, fmt.Errorf("%s has a form that this version of agentlog does not know", f.Rel())
	}
	names := j.Get("strings").Array()
	name := func(v gjson.Result) string {
		if i := v.Int(); v.Type == gjson.Number && i >= 0 && i < int64(len(names)) {
			return names[i].String()
		}
		return ""
	}
	var out []trace.Row
	seen := map[string]bool{}
	j.Get("accounts").ForEach(func(_, a gjson.Result) bool {
		for _, r := range a.Get("records").Array() {
			x := r.Array()
			if len(x) < 8 {
				continue
			}
			model, effort, fast := cursorModel(name(x[1]))
			session := cursorSession(name(x[2]))
			input, read, written, output := x[3].Int(), x[4].Int(), x[5].Int(), x[6].Int()
			h := sha256.Sum256(fmt.Append(nil, x[0].Int(), "|", session, "|", name(x[1]), "|", input, "|", read, "|", written, "|", output))
			id := hex.EncodeToString(h[:8])
			if session == "" || seen[id] {
				continue
			}
			seen[id] = true
			at := time.UnixMilli(x[0].Int()).UTC()
			input += read + written // as in the runs
			out = append(out, trace.Row{Agent: f.Agent, Machine: f.Machine, SessionID: session, TS: &at, Type: CursorUsageType, Model: model, Source: f.Rel() + "#usage",
				InputTokens: &input, OutputTokens: &output, CacheReadTokens: &read,
				Raw: mustJSON(map[string]any{"type": CursorUsageType, "id": id, "model": name(x[1]), "effort": effort, "fast": fast, "cost": x[7].Float(),
					"usage": map[string]int64{"inputTokens": input, "outputTokens": output, "cacheReadTokens": read, "cacheWriteTokens": written}})})
		}
		return true
	})
	return out, nil
}

// cursorModel splits a name such as grok-4.7-high-fast.
func cursorModel(name string) (model, effort string, fast bool) {
	model = name
	for {
		i := strings.LastIndexByte(model, '-')
		if i < 0 {
			return model, effort, fast
		}
		switch end := model[i+1:]; {
		case end == "fast" && !fast:
			fast = true
		case end == "thinking":
		case effort == "" && slices.Contains([]string{"none", "minimal", "low", "medium", "high", "xhigh", "max"}, end) && !strings.HasSuffix(model, "codex-max"):
			effort = end
		default:
			return model, effort, fast
		}
		model = model[:i]
	}
}

// cursorOutput is the path of a full output, as Cursor writes it into the shortened one.
var cursorOutput = regexp.MustCompile(`agent-tools/([0-9a-f-]{36})\.txt`)

// CursorMessage is a stored message, and the names of the full outputs that it mentions.
type CursorMessage struct {
	Row     trace.Row
	Outputs []string
}

// ReadCursor yields the messages of a store.db after a row, from which the time is at least from
// (in ms). It returns the last row and time that it read. Messages have no time of their own: a
// tool result has that of its call, and others the latest time that Cursor wrote since the
// message before.
func ReadCursor(f File, after, from int64, yield func(CursorMessage) error) (int64, int64, error) {
	fi, err := os.Stat(f.Path)
	if err != nil {
		return after, from, err
	}
	changed := fi.ModTime()
	if w, err := os.Stat(f.Path + "-wal"); err == nil && w.Size() > 0 && w.ModTime().After(changed) {
		changed = w.ModTime()
	}
	db, err := openCursorDB(f.Path)
	if err != nil {
		return after, from, err
	}
	defer db.Close()
	if t := tables(db); !t["blobs"] || !t["meta"] {
		return after, from, nil
	}
	var value string
	if err := db.QueryRow("SELECT value FROM meta LIMIT 1").Scan(&value); err != nil {
		return after, from, fmt.Errorf("read %s: %w", f.Path, err)
	}
	if b, err := hex.DecodeString(value); err == nil {
		value = string(b)
	}
	session := cursorSession(gjson.Get(value, "agentId").String())
	if session == "" {
		return after, from, fmt.Errorf("%s has a layout that this version of agentlog does not know", f.Rel())
	}
	cwd := ""
	if b, err := os.ReadFile(filepath.Join(filepath.Dir(f.Path), "meta.json")); err == nil {
		cwd = gjson.GetBytes(b, "cwd").String()
	}
	from = max(from, gjson.Get(value, "createdAt").Int())

	type span struct{ start, end int64 }
	calls := map[string]span{}
	rows, err := db.Query("SELECT data FROM blobs WHERE rowid > ? AND substr(CAST(data AS BLOB), 1, 1) = x'12'", after)
	if err != nil {
		return after, from, err
	}
	defer rows.Close()
	for rows.Next() {
		var b []byte
		if err := rows.Scan(&b); err != nil {
			return after, from, err
		}
		var id string
		var t span
		fields(b, func(n uint64, _ uint64, step []byte) {
			if n != 2 {
				return
			}
			fields(step, func(n, v uint64, b []byte) {
				switch n {
				case 57:
					id = string(b)
				case 59:
					t.start = int64(v)
				case 60:
					t.end = int64(v)
				}
			})
		})
		if id != "" && isTime(t.start) {
			calls[id] = t
		}
	}
	if err := rows.Err(); err != nil {
		return after, from, err
	}
	rows.Close()

	rows, err = db.Query("SELECT rowid, id, data FROM blobs WHERE rowid > ? ORDER BY rowid", after)
	if err != nil {
		return after, from, err
	}
	defer rows.Close()
	last, now := after, from // now is the latest time that was seen
	for rows.Next() {
		var n int64
		var blob string
		var b []byte
		if err := rows.Scan(&n, &blob, &b); err != nil {
			return last, from, err
		}
		if len(b) == 0 || b[0] != '{' {
			now = max(now, latest(b))
			continue
		}
		role := gjson.GetBytes(b, "role").String()
		content := gjson.GetBytes(b, "content")
		// Files that a tool read are blobs too.
		if !slices.Contains([]string{"system", "user", "assistant", "tool"}, role) || !content.Exists() || !gjson.ValidBytes(b) {
			continue
		}
		row := trace.Row{Agent: f.Agent, Machine: f.Machine, SessionID: session, Type: "message/" + role, Role: role, Source: f.Rel(), LineNo: n, Cwd: cwd}
		rec := map[string]any{"id": blob, "message": json.RawMessage(bytes.TrimSpace(b))}
		at := now
		options := gjson.GetBytes(b, "providerOptions.cursor")
		switch role {
		case "user":
			row.Text = collect(content)
			if options.Get("isSummary").Bool() {
				row.Type, row.Role = "message/compaction", "assistant"
			} else if !options.Get("requestId").Exists() {
				row.Type, row.Role = "message/context", "system" // what Cursor adds itself
			}
		case "assistant":
			var texts []string
			for _, p := range content.Array() {
				if row.Model == "" {
					row.Model = p.Get("providerOptions.cursor.modelName").String()
				}
				if p.Get("type").String() == "tool-call" {
					if row.Tool == "" {
						row.Tool = p.Get("toolName").String()
					}
					texts = append(texts, collect(p.Get("args")))
				} else if t := p.Get("text").String(); t != "" {
					texts = append(texts, t)
				}
			}
			if content.Type == gjson.String {
				texts = append(texts, content.String())
			}
			row.Text = strings.Join(texts, "\n")
		case "tool":
			p := content.Get("0")
			id := p.Get("toolCallId").String()
			t, ok := calls[id]
			if !ok && time.Since(changed) < Quiet {
				return last, from, nil // the times come a moment later, except for a rejected call
			}
			row.Tool, row.Text = p.Get("toolName").String(), collect(p.Get("result"))
			rec["call"], rec["name"], rec["failed"] = id, row.Tool, options.Get("highLevelToolCallResult.isError").Bool()
			if ok {
				rec["started"] = t.start
				if isTime(t.end) {
					rec["ended"] = t.end
				}
				at = max(t.start, t.end)
			}
		}
		from = max(from, at)
		ts := time.UnixMilli(from).UTC()
		row.TS, row.Raw = &ts, extract.Line([]byte(mustJSON(rec)))
		m := CursorMessage{Row: row}
		if role == "tool" {
			for _, x := range cursorOutput.FindAllSubmatch(b, -1) {
				m.Outputs = append(m.Outputs, string(x[1]))
			}
		}
		if err := yield(m); err != nil {
			return last, from, err
		}
		last = n
	}
	return last, from, rows.Err()
}

// isTime is true for milliseconds from 2020 until tomorrow.
func isTime(v int64) bool {
	return v > 1_577_836_800_000 && v < time.Now().Add(24*time.Hour).UnixMilli()
}

// latest is the last time in one of Cursor's records, which are protocol buffers, or 0. The start
// and end of a step are in 1.2 and 1.3, those of thinking in 3.3 and 3.4, and that of a turn in 25
// or 26. Other blobs, such as files, can look like the start of a record.
func latest(b []byte) int64 {
	var t int64
	see := func(v uint64) {
		if isTime(int64(v)) {
			t = max(t, int64(v))
		}
	}
	whole := fields(b, func(n, v uint64, part []byte) {
		switch n {
		case 25, 26:
			see(v)
		case 1, 3:
			var in int64
			if fields(part, func(k, v uint64, _ []byte) {
				if (n == 1 && (k == 2 || k == 3) || n == 3 && (k == 3 || k == 4)) && isTime(int64(v)) {
					in = max(in, int64(v))
				}
			}) {
				t = max(t, in)
			}
		}
	})
	if !whole {
		return 0
	}
	return t
}

// fields calls fn for each field of a protocol buffer: its number and its value, or its bytes. It
// returns false if b is something else.
func fields(b []byte, fn func(n, v uint64, part []byte)) bool {
	for len(b) > 0 {
		tag, k := binary.Uvarint(b)
		if k <= 0 || tag>>3 == 0 {
			return false
		}
		b = b[k:]
		switch tag & 7 {
		case 0:
			v, k := binary.Uvarint(b)
			if k <= 0 {
				return false
			}
			fn(tag>>3, v, nil)
			b = b[k:]
		case 2:
			size, k := binary.Uvarint(b)
			if k <= 0 || size > uint64(len(b)-k) {
				return false
			}
			fn(tag>>3, 0, b[k:k+int(size)])
			b = b[k+int(size):]
		case 1, 5:
			size := 8
			if tag&7 == 5 {
				size = 4
			}
			if len(b) < size {
				return false
			}
			b = b[size:]
		default:
			return false
		}
	}
	return true
}
