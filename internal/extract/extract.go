// Package extract derives the searchable columns from one agent event.
//
// It reads JSON with gjson so object keys keep their document order in the text column.
package extract

import (
	"regexp"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/happytoolin/agentlog/internal/trace"
	"github.com/tidwall/gjson"
)

// Ctx carries values across the lines of one file (and across runs, through the state).
type Ctx map[string]any

func (c Ctx) Str(k string) string {
	if v, ok := c[k].(string); ok {
		return v
	}
	return ""
}

// skipKeys hold ids, metadata or binary blobs, not searchable text.
var skipKeys = set("type", "id", "uuid", "parentUuid", "parentId", "role", "model", "signature", "thinkingSignature", "encrypted_content",
	"call_id", "tool_use_id", "toolCallId", "stop_reason", "stopReason", "status", "media_type",
	"mimeType", "data", "providerOptions", "image_url", "base_instructions", "timestamp", "requestId", "sessionId",
	"cwd", "gitBranch", "version", "userType", "entrypoint", "provider", "api", "responseId",
	// Claude Code message metadata: usage tiers, request diagnostics, prompt transformations.
	"usage", "input_transformations", "diagnostics", "context_management", "stop_details", "container", "stop_sequence",
	"internal_chat_message_metadata_passthrough") // Codex

// contentKey is the part of an event that holds the conversation, per agent.
var contentKey = map[string]string{"claude": "message", "codex": "payload", "pi": "message", "cursor": "message"}

// Codex event types without conversation text. item_completed repeats a stored response_item.
var noTextTypes = set("event_msg/item_completed", "world_state", "event_msg/token_count",
	"token_usage_record", "turn_context", "session_meta")

func set(xs ...string) map[string]bool {
	m := make(map[string]bool, len(xs))
	for _, x := range xs {
		m[x] = true
	}
	return m
}

// HasParser reports whether agent has a dedicated parser; others use Generic.
func HasParser(agent string) bool { _, ok := contentKey[agent]; return ok }

// CollectText appends every non-blank string under v, skipping metadata keys.
func CollectText(v gjson.Result, out *[]string, depth int) {
	if depth > 16 {
		return
	}
	switch {
	case v.Type == gjson.String:
		s := v.String()
		if strings.TrimSpace(s) != "" {
			*out = append(*out, s)
		}
	case v.IsArray():
		v.ForEach(func(_, x gjson.Result) bool { CollectText(x, out, depth+1); return true })
	case v.IsObject():
		v.ForEach(func(k, x gjson.Result) bool {
			if !skipKeys[k.String()] {
				CollectText(x, out, depth+1)
			}
			return true
		})
	}
}

// Int returns an integer JSON number, or nil for anything else (floats, strings, null).
func Int(v gjson.Result) *int64 {
	if v.Type != gjson.Number || strings.ContainsAny(v.Raw, ".eE") {
		return nil
	}
	n := v.Int()
	return &n
}

// TS parses ISO-8601 strings and Unix seconds or milliseconds. The result is UTC,
// truncated to milliseconds.
func TS(v gjson.Result) *time.Time {
	var t time.Time
	switch v.Type {
	case gjson.Number:
		f := v.Float()
		if f > 1e11 {
			t = time.UnixMilli(int64(f))
		} else {
			sec := int64(f)
			t = time.Unix(sec, int64((f-float64(sec))*1e9))
		}
	case gjson.String:
		var ok bool
		if t, ok = ParseTime(v.String()); !ok {
			return nil
		}
	default:
		return nil
	}
	t = t.UTC().Truncate(time.Millisecond)
	return &t
}

var layouts = []string{time.RFC3339Nano, "2006-01-02T15:04:05.999999999Z0700", "2006-01-02 15:04:05.999999999Z07:00"}
var localLayouts = []string{"2006-01-02T15:04:05.999999999", "2006-01-02 15:04:05.999999999", "2006-01-02"}

// ParseTime parses an ISO-8601 time. A time without a zone is local time.
func ParseTime(s string) (time.Time, bool) {
	s = strings.TrimSpace(s)
	for _, l := range layouts {
		if t, err := time.Parse(l, s); err == nil {
			return t, true
		}
	}
	for _, l := range localLayouts {
		if t, err := time.ParseInLocation(l, s, time.Local); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func firstTool(content gjson.Result) string {
	name := ""
	if content.IsArray() {
		content.ForEach(func(_, c gjson.Result) bool {
			switch c.Get("type").String() {
			case "tool_use", "toolCall", "tool_call":
				if n := c.Get("name"); n.Type == gjson.String && n.String() != "" {
					name = n.String()
					return false
				}
			}
			return true
		})
	}
	return name
}

func obj(v gjson.Result) gjson.Result {
	if v.IsObject() {
		return v
	}
	return gjson.Result{}
}

func str(v gjson.Result) string {
	if v.Type == gjson.Null || !v.Exists() {
		return ""
	}
	return v.String()
}

// Line decodes raw bytes to a string the way Python's errors="replace" does:
// each invalid byte becomes U+FFFD.
func Line(b []byte) string {
	if utf8.Valid(b) {
		return string(b)
	}
	var sb strings.Builder
	sb.Grow(len(b) + 16)
	for len(b) > 0 {
		r, n := utf8.DecodeRune(b)
		if r == utf8.RuneError && n == 1 {
			sb.WriteRune(utf8.RuneError)
		} else {
			sb.Write(b[:n])
		}
		b = b[n:]
	}
	return sb.String()
}

// Event fills the derived columns of row from one parsed line of agent's transcript.
func Event(agent string, j gjson.Result, ctx Ctx, row *trace.Row) {
	if !j.IsObject() && j.Exists() {
		// A JSON value that is not an object: keep only its text.
		var texts []string
		CollectText(j, &texts, 0)
		row.Text = strings.Join(texts, "\n")
		return
	}
	row.TS = TS(j.Get("timestamp"))
	switch agent {
	case "claude":
		msg := obj(j.Get("message"))
		u := msg.Get("usage")
		row.Type, row.Role, row.Model = str(j.Get("type")), str(msg.Get("role")), str(msg.Get("model"))
		row.Tool = firstTool(msg.Get("content"))
		row.Cwd, row.GitBranch = str(j.Get("cwd")), str(j.Get("gitBranch"))
		row.InputTokens, row.OutputTokens = Int(u.Get("input_tokens")), Int(u.Get("output_tokens"))
		row.CacheReadTokens = Int(u.Get("cache_read_input_tokens"))
		if s := str(j.Get("sessionId")); s != "" {
			ctx["session_id"] = s
		}
	case "codex":
		pl := obj(j.Get("payload"))
		t := str(j.Get("type"))
		row.Type = t
		if pt := str(pl.Get("type")); pt != "" {
			row.Type = t + "/" + pt
		}
		switch t {
		case "session_meta":
			if v := str(pl.Get("cwd")); v != "" {
				ctx["cwd"] = v
			}
			if v := str(obj(pl.Get("git")).Get("branch")); v != "" {
				ctx["git_branch"] = v
			}
			// payload.id is this thread; payload.session_id is the parent for subagents
			// (approval reviews, spawned agents), so subagent runs keep their own id.
			if v := str(pl.Get("id")); v != "" {
				ctx["session_id"] = v
			} else if v := str(pl.Get("session_id")); v != "" {
				ctx["session_id"] = v
			}
			src := pl.Get("source")
			ts := pl.Get("thread_source")
			sub := src.IsObject() && src.Get("subagent").Exists()
			if !sub && ts.Exists() && ts.Type != gjson.Null {
				s := ts.String()
				sub = s != "user" && s != "automation"
			}
			ctx["subagent"] = sub
		case "turn_context":
			if v := str(pl.Get("model")); v != "" {
				ctx["model"] = v
			}
		case "token_usage_record":
			u := pl.Get("usage")
			if v := str(pl.Get("model")); v != "" {
				ctx["model"] = v
			}
			row.InputTokens, row.OutputTokens = Int(u.Get("input_tokens")), Int(u.Get("output_tokens"))
			row.CacheReadTokens = Int(u.Get("cached_input_tokens"))
		}
		row.Role = str(pl.Get("role"))
		if strings.Contains(str(pl.Get("type")), "call") {
			row.Tool = str(pl.Get("name"))
		}
	case "pi":
		msg := obj(j.Get("message"))
		u := msg.Get("usage")
		switch str(j.Get("type")) {
		case "session":
			ctx["cwd"] = str(j.Get("cwd"))
			if v := str(j.Get("id")); v != "" {
				ctx["session_id"] = v
			}
		case "model_change":
			ctx["model"] = str(j.Get("provider")) + "/" + str(j.Get("modelId"))
		}
		row.Type, row.Role = str(j.Get("type")), str(msg.Get("role"))
		row.Model = str(msg.Get("model"))
		if row.Model == "" {
			row.Model = ctx.Str("model")
		}
		row.Tool = firstTool(msg.Get("content"))
		if row.Tool == "" {
			row.Tool = str(msg.Get("toolName"))
		}
		row.InputTokens, row.OutputTokens, row.CacheReadTokens = Int(u.Get("input")), Int(u.Get("output")), Int(u.Get("cacheRead"))
	case "cursor":
		msg := obj(j.Get("message"))
		row.Type, row.Role = "message", str(j.Get("role"))
		row.Tool = firstTool(msg.Get("content"))
	}
	if row.Cwd == "" {
		row.Cwd = ctx.Str("cwd")
	}
	if row.GitBranch == "" {
		row.GitBranch = ctx.Str("git_branch")
	}
	if row.Model == "" {
		row.Model = ctx.Str("model")
	}
	var texts []string
	if !noTextTypes[row.Type] {
		body := j.Get(contentKey[agent])
		if body.Exists() && body.Type != gjson.Null {
			CollectText(body, &texts, 0)
		} else {
			CollectText(j, &texts, 0)
		}
		if agent == "claude" && row.Type == "summary" {
			CollectText(j.Get("summary"), &texts, 0)
		}
	}
	row.Text = strings.Join(texts, "\n")
}

// Generic fills columns for formats without a dedicated parser (Factory droid, VS Code
// Copilot chat sessions).
func Generic(j gjson.Result, row *trace.Row) {
	msg := obj(j.Get("message"))
	v := obj(j.Get("v"))
	row.TS = TS(j.Get("timestamp"))
	if row.TS == nil {
		row.TS = TS(v.Get("creationDate"))
	}
	row.Type = str(j.Get("type"))
	if row.Type == "" && j.Get("kind").Exists() {
		row.Type = "kind" + j.Get("kind").Raw
	}
	row.Role, row.Model, row.Tool, row.Cwd = str(msg.Get("role")), str(msg.Get("model")), firstTool(msg.Get("content")), str(j.Get("cwd"))
	var texts []string
	switch {
	case msg.Exists():
		CollectText(msg, &texts, 0)
	case v.Exists():
		CollectText(v, &texts, 0)
	default:
		CollectText(j, &texts, 0)
	}
	row.Text = strings.Join(texts, "\n")
}

var uuidRE = regexp.MustCompile(`[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}`)

// SessionFromName is the last UUID in a file name, or the name without its last extension.
func SessionFromName(name string) string {
	if m := uuidRE.FindAllString(name, -1); len(m) > 0 {
		return m[len(m)-1]
	}
	if i := strings.LastIndexByte(name, '.'); i > 0 {
		return name[:i]
	}
	return name
}
