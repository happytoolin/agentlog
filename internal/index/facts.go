package index

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/tidwall/gjson"
)

// A fact is something that happened in a session besides its messages: a turn ended, a tool
// failed, a limit was used up. Agents write the same line into several sessions, so the key says
// which facts are one.
type fact struct {
	kind    factKind
	key     int64
	name    string
	ok      int // 1, 0, or -1 when the agent does not say
	a, b, c int64
	note    string
}

type factKind int

// The numbers are in the index: do not change them.
const (
	factTurn    factKind = 1  // name: completed, aborted, failed; a: ms; b: ms to the first token; note: why
	factQuota   factKind = 2  // name: the limit; a: tenths of a percent used; b: its window in minutes; c: when it resets
	factCompact factKind = 3  // name: manual or auto; a, b: tokens before and after; c: ms
	factError   factKind = 4  // name: a code; note: the message
	factPR      factKind = 5  // name: the address; c: when it was linked
	factCall    factKind = 6  // name: the tool that the agent asked for
	factResult  factKind = 7  // ok; a: ms if the agent says so; name: the tool if the line has it
	factStarted factKind = 8  // a tool began to run, after the user allowed it
	factRequest factKind = 9  // name: what an API request was for
	factSetting factKind = 10 // name: effort, model or tier; note: its value from now on
	factRun     factKind = 11 // of T3 Code. name: status; a: ms in the queue; b: ms of work; note: the agent
	factWait    factKind = 12 // T3 Code waited for the user. name: what for; a: ms; note: status
	factThread  factKind = 13 // of T3 Code. name: what created it; a, b: when it was settled and archived; note: the model
)

// billed is what a model call used besides the tokens that every agent records.
type billed struct {
	written, written1, reasoning, searches, fetches, request int64
	recorded                                                 float64 // what the agent says that it cost
	effort                                                   string
	fast                                                     bool
}

// factTypes are the types of lines that have facts but nothing to search.
const factTypes = `'system', 'pr-link', 'api-request', 'call-started', 'turn_context', 'event_msg/thread_settings_applied', 'event_msg/task_complete',
	'event_msg/turn_aborted', 'event_msg/mcp_tool_call_end', 'event_msg/patch_apply_end', 'event_msg/exec_command_end', 'thinking_level_change', 'compaction', 'part/tool', 't3/run', 't3/wait', 'cursor/run'`

// toolItem is true for the lines of Codex that say how a tool call ended. There are a million
// lines of this type, most with large texts, so it looks before it parses.
const toolItem = `(contains(raw, '"type":"CommandExecution"') OR contains(raw, '"type":"McpToolCall"') OR contains(raw, '"type":"FileChange"'))`

// factPaths are the parts of a line that have its facts. The query takes them all at once: DuckDB
// holds the parsed lines of a batch for each expression that reads them, and with a screenshot in
// each line that is a lot of memory.
var factPaths = []string{
	"message.usage", "effort", "requestRef", "id", "querySource", "toolUseId", "name", "payload.usage", "payload.info.last_token_usage",
	"payload.rate_limits", "payload.effort", "payload.model", "payload.thread_settings.reasoning_effort", "payload.thread_settings.model",
	"payload.thread_settings.service_tier", "payload.turn_id", "payload.duration_ms", "payload.time_to_first_token_ms", "payload.error",
	"payload.reason", "payload.item.type", "payload.item.id", "payload.item.status", "payload.item.duration", "payload.item.server",
	"payload.item.tool", "payload.call_id", "payload.duration", "payload.invocation.server", "payload.invocation.tool", "payload.result.Err",
	"payload.result.Ok.isError", "payload.success", "payload.exit_code", "message.thinkingLevel", "message.stopReason", "message.errorMessage",
	"message.toolCallId", "message.toolName", "message.isError", "message.durationMs", "thinkingLevel", "tokensBefore", "tokensAfter", "data.tokens",
	"call", "failed", "started", "ended", "status", "error", "usage", "cost", "fast", "data.cost", "data.error", "data.tool", "data.state.status", "data.state.time",
}

var factIndex = func() map[string]int {
	m := map[string]int{}
	for i, p := range factPaths {
		m[p] = i
	}
	return m
}()

// factSQL selects these parts as a JSON list, or the whole line for a few types with small ones.
var factSQL = `CASE WHEN type IN ('t3/run', 't3/wait', 't3/thread', 'system', 'pr-link') THEN raw ELSE to_json(json_extract(CASE
	WHEN agent = 'claude' AND type IN ('assistant', 'api-request', 'call-started') THEN raw
	WHEN agent = 'codex' AND type IN ('token_usage_record', 'event_msg/token_count', 'turn_context', 'event_msg/thread_settings_applied', 'event_msg/task_complete',
		'event_msg/turn_aborted', 'event_msg/mcp_tool_call_end', 'event_msg/patch_apply_end', 'event_msg/exec_command_end') THEN raw
	WHEN agent = 'codex' AND type = 'event_msg/item_completed' THEN CASE WHEN ` + toolItem + ` THEN raw END
	WHEN agent = 'pi' AND type IN ('message', 'thinking_level_change', 'compaction') AND coalesce(role, '') <> 'user' THEN raw
	WHEN agent IN ('opencode', 'zcode') AND type IN ('message/assistant', 'part/tool') THEN raw
	WHEN agent = 'cursor' AND type IN ('cursor/run', 'cursor/usage', 'message/tool') THEN raw
	END, ['$.` + strings.Join(factPaths, "', '$.") + `']))::VARCHAR END`

func factKey(agent, id string) int64 { return hashText(agent + "|" + id) }

// readFacts fills in the facts and the billed parts of an event. part is what factSQL returned,
// content the content of a message.
func (e *stored) readFacts(part, content string) {
	if strings.HasPrefix(e.typ, "t3/") {
		e.t3Facts(gjson.Parse(part))
		return
	}
	j := gjson.Parse(part)
	var list []gjson.Result
	if j.IsArray() {
		list = j.Array()
	}
	at := func(path string) gjson.Result {
		i, ok := factIndex[path]
		if !ok {
			panic("not in factPaths: " + path)
		}
		if i < len(list) {
			return list[i]
		}
		return gjson.Result{}
	}
	add := func(f fact, id string) {
		if id == "" {
			id = fmt.Sprint(e.ts, "|", f.kind, "|", f.name)
			if e.ts == 0 {
				id = fmt.Sprint(e.source, "#", e.line, "|", f.name)
			}
		}
		f.key, f.note = factKey(e.agent, id), cutBytes(f.note, 300)
		e.facts = append(e.facts, f)
	}
	set := func(name string, v gjson.Result) {
		if v.Type == gjson.String && v.String() != "" {
			add(fact{kind: factSetting, name: name, ok: -1, note: v.String()}, fmt.Sprint(e.session, "|", e.ts, "|", name))
		}
	}
	switch e.agent + " " + e.typ {
	case "claude assistant":
		u := at("message.usage")
		e.written = u.Get("cache_creation_input_tokens").Int()
		e.written1 = min(e.written, u.Get("cache_creation.ephemeral_1h_input_tokens").Int())
		e.reasoning = u.Get("output_tokens_details.thinking_tokens").Int()
		e.searches, e.fetches = u.Get("server_tool_use.web_search_requests").Int(), u.Get("server_tool_use.web_fetch_requests").Int()
		e.fast, e.effort = u.Get("speed").String() == "fast", at("effort").String()
		if id := at("requestRef").String(); id != "" {
			e.request = factKey(e.agent, id)
		}
		if strings.Contains(content, `"tool_use"`) {
			for _, c := range gjson.Parse(content).Array() {
				if id := c.Get("id").String(); c.Get("type").String() == "tool_use" && id != "" {
					add(fact{kind: factCall, name: c.Get("name").String(), ok: -1}, id)
				}
			}
		}
	case "claude user":
		if strings.Contains(content, `"tool_result"`) {
			for _, c := range gjson.Parse(content).Array() {
				if id := c.Get("tool_use_id").String(); c.Get("type").String() == "tool_result" && id != "" {
					add(fact{kind: factResult, ok: yes(!c.Get("is_error").Bool()), a: -1}, id)
				}
			}
		}
	case "claude api-request":
		if id, name := at("id").String(), at("querySource").String(); id != "" && name != "" {
			add(fact{kind: factRequest, name: name, ok: -1}, id)
		}
	case "claude call-started":
		if id := at("toolUseId").String(); id != "" {
			add(fact{kind: factStarted, name: at("name").String(), ok: -1}, id)
		}
	case "claude pr-link":
		if url := j.Get("prUrl").String(); url != "" {
			add(fact{kind: factPR, name: url, ok: -1, c: e.ts}, e.session+"|"+url)
		}
	case "claude system":
		id := j.Get("uuid").String()
		switch sub := j.Get("subtype").String(); sub {
		case "turn_duration":
			add(fact{kind: factTurn, name: "completed", ok: 1, a: j.Get("durationMs").Int()}, id)
		case "compact_boundary":
			m := j.Get("compactMetadata")
			add(fact{kind: factCompact, name: m.Get("trigger").String(), ok: -1, a: m.Get("preTokens").Int(), b: m.Get("postTokens").Int(), c: m.Get("durationMs").Int()}, id)
		case "api_error":
			x := j.Get("error")
			msg := x.Get("message").String()
			add(fact{kind: factError, name: errorCode(first(x.Get("status").String(), x.Get("connection.code").String()), msg), ok: 0, note: msg}, id)
		case "model_fallback", "model_refusal_fallback":
			add(fact{kind: factError, name: sub, ok: 0, note: j.Get("content").String()}, id)
		}
	case "codex token_usage_record":
		e.codexUsage(at("payload.usage"))
	case "codex event_msg/token_count":
		e.codexUsage(at("payload.info.last_token_usage"))
		for _, w := range []string{"primary", "secondary"} {
			x := at("payload.rate_limits").Get(w)
			if p := x.Get("used_percent"); p.Type == gjson.Number {
				name := first(at("payload.rate_limits").Get("limit_id").String(), "codex")
				min, resets := x.Get("window_minutes").Int(), x.Get("resets_at").Int()
				add(fact{kind: factQuota, name: name, ok: -1, a: int64(math.Round(p.Float() * 10)), b: min, c: resets * 1000}, fmt.Sprint(e.ts, "|quota|", name, "|", min))
			}
		}
	case "codex turn_context":
		set("effort", at("payload.effort"))
		set("model", at("payload.model"))
	case "codex event_msg/thread_settings_applied":
		set("effort", at("payload.thread_settings.reasoning_effort"))
		set("model", at("payload.thread_settings.model"))
		set("tier", at("payload.thread_settings.service_tier"))
	case "codex event_msg/task_complete":
		f := fact{kind: factTurn, name: "completed", ok: 1, a: at("payload.duration_ms").Int(), b: at("payload.time_to_first_token_ms").Int()}
		if x := at("payload.error"); x.IsObject() {
			info := x.Get("codex_error_info")
			code := info.String()
			if info.IsObject() { // {"response_too_many_failed_attempts":{"http_status_code":429}}
				info.ForEach(func(k, v gjson.Result) bool {
					code = first(v.Get("http_status_code").String(), k.String())
					return false
				})
			}
			f.name, f.ok, f.note = "failed", 0, errorCode(code, x.Get("message").String())
			add(fact{kind: factError, name: f.note, ok: 0, note: x.Get("message").String()}, at("payload.turn_id").String()+"|error")
		}
		add(f, at("payload.turn_id").String()+"|turn")
	case "codex event_msg/turn_aborted":
		add(fact{kind: factTurn, name: "aborted", ok: 0, a: at("payload.duration_ms").Int(), note: at("payload.reason").String()}, at("payload.turn_id").String()+"|turn")
	case "codex event_msg/item_completed":
		name, status := "", at("payload.item.status").String()
		switch at("payload.item.type").String() {
		case "CommandExecution":
			name = "command"
		case "FileChange":
			name = "apply_patch"
		case "McpToolCall":
			name = "mcp__" + at("payload.item.server").String() + "__" + at("payload.item.tool").String()
		}
		if name != "" && (status == "completed" || status == "failed") {
			add(fact{kind: factResult, name: name, ok: yes(status == "completed"), a: millis(at("payload.item.duration"))}, at("payload.item.id").String())
		}
	case "codex event_msg/mcp_tool_call_end":
		add(fact{kind: factResult, name: "mcp__" + at("payload.invocation.server").String() + "__" + at("payload.invocation.tool").String(), ok: yes((!at("payload.result.Err").Exists() || at("payload.result.Err").Type == gjson.Null) && !at("payload.result.Ok.isError").Bool()), a: millis(at("payload.duration"))}, at("payload.call_id").String())
	case "codex event_msg/patch_apply_end":
		add(fact{kind: factResult, name: "apply_patch", ok: yes(at("payload.success").Bool()), a: -1}, at("payload.call_id").String())
	case "codex event_msg/exec_command_end":
		add(fact{kind: factResult, name: "command", ok: yes(at("payload.exit_code").Int() == 0), a: millis(at("payload.duration"))}, at("payload.call_id").String())
	case "codex compacted":
		add(fact{kind: factCompact, ok: -1}, "")
	case "pi message":
		if e.role == "toolResult" {
			f := fact{kind: factResult, name: at("message.toolName").String(), ok: yes(!at("message.isError").Bool()), a: -1}
			if at("message.durationMs").Type == gjson.Number {
				f.a = at("message.durationMs").Int()
			}
			add(f, at("message.toolCallId").String())
			return
		}
		u := at("message.usage")
		e.written, e.reasoning, e.recorded, e.effort = u.Get("cacheWrite").Int(), u.Get("reasoning").Int(), u.Get("cost.total").Float(), at("message.thinkingLevel").String()
		switch at("message.stopReason").String() {
		case "error":
			add(fact{kind: factError, name: errorCode("", at("message.errorMessage").String()), ok: 0, note: at("message.errorMessage").String()}, "")
		case "aborted":
			add(fact{kind: factTurn, name: "aborted", ok: 0}, "")
		}
	case "pi thinking_level_change":
		set("effort", at("thinkingLevel"))
	case "pi compaction":
		add(fact{kind: factCompact, ok: -1, a: at("tokensBefore").Int(), b: at("tokensAfter").Int()}, "")
	case "cursor cursor/run", "cursor cursor/usage":
		u := at("usage")
		e.written, e.reasoning, e.recorded = u.Get("cacheWriteTokens").Int(), u.Get("reasoningTokens").Int(), at("cost").Float()
		e.effort, e.fast, e.used = at("effort").String(), at("fast").Bool(), 0 // the tokens of all calls of a run
		if e.typ == "cursor/usage" {
			return
		}
		id, status := at("id").String(), at("status").String()
		f := fact{kind: factTurn, name: "completed", ok: 1, note: at("error").String()}
		from, err1 := time.Parse(time.RFC3339, at("started").String())
		to, err2 := time.Parse(time.RFC3339, at("ended").String())
		if err1 == nil && err2 == nil {
			f.a = max(0, to.Sub(from).Milliseconds())
		}
		switch status {
		case "finished":
		case "error":
			f.name, f.ok, f.note = "failed", 0, errorCode("", f.note)
			add(fact{kind: factError, name: f.note, ok: 0, note: at("error").String()}, id+"|error")
		default:
			f.name, f.ok = "aborted", 0
		}
		add(f, id+"|turn")
	case "cursor message/tool":
		f := fact{kind: factResult, name: at("name").String(), ok: yes(!at("failed").Bool()), a: -1}
		if from, to := at("started").Int(), at("ended").Int(); from > 0 && to >= from {
			f.a = to - from
		}
		add(f, at("call").String())
	case "opencode message/assistant", "zcode message/assistant":
		e.reasoning, e.recorded = at("data.tokens").Get("reasoning").Int(), at("data.cost").Float()
		if x := at("data.error"); x.IsObject() {
			msg := first(x.Get("data.message").String(), x.Get("message").String())
			add(fact{kind: factError, name: errorCode(first(x.Get("data.statusCode").String(), x.Get("name").String()), msg), ok: 0, note: msg}, "")
		}
	case "opencode part/tool", "zcode part/tool":
		if status := at("data.state.status").String(); status == "completed" || status == "error" {
			f := fact{kind: factResult, name: at("data.tool").String(), ok: yes(status == "completed"), a: -1}
			if from, to := at("data.state.time").Get("start").Int(), at("data.state.time").Get("end").Int(); from > 0 && to >= from {
				f.a = to - from
			}
			add(f, at("id").String())
		}
	}
}

func (e *stored) codexUsage(u gjson.Result) {
	e.written, e.reasoning = u.Get("cache_write_input_tokens").Int(), u.Get("reasoning_output_tokens").Int()
}

// t3Facts reads the rows that the T3 Code source writes. See sources.T3Run and sources.Link.
func (e *stored) t3Facts(j gjson.Result) {
	ms := func(from, to string) int64 {
		a, err1 := time.Parse(time.RFC3339, j.Get(from).String())
		b, err2 := time.Parse(time.RFC3339, j.Get(to).String())
		if err1 != nil || err2 != nil {
			return -1
		}
		return max(0, b.Sub(a).Milliseconds())
	}
	when := func(v gjson.Result) int64 {
		if t, err := time.Parse(time.RFC3339, v.String()); err == nil {
			return t.UnixMilli()
		}
		return 0
	}
	status := j.Get("status").String()
	switch e.typ {
	case "t3/run":
		e.facts = append(e.facts, fact{kind: factRun, key: factKey("t3", j.Get("run").String()), name: status, ok: yes(status == "completed"),
			a: ms("requested", "started"), b: ms("started", "completed"), note: j.Get("instance").String()})
	case "t3/wait":
		e.facts = append(e.facts, fact{kind: factWait, key: factKey("t3", j.Get("request").String()), name: j.Get("kind").String(), ok: -1, a: ms("requested", "completed"), note: status})
	case "t3/thread":
		id := j.Get("t3_thread").String()
		e.facts = append(e.facts, fact{kind: factThread, key: factKey("t3", id), name: first(j.Get("source").String(), "not recorded"), ok: -1,
			a: when(j.Get("settled_at")), b: when(j.Get("archived_at")), note: j.Get("model").String()})
		for _, p := range j.Get("prs").Array() {
			url := p.Get("url").String()
			e.facts = append(e.facts, fact{kind: factPR, key: factKey("t3", e.session+"|"+url), name: url, ok: -1, c: when(p.Get("linked_at"))})
		}
	}
}

func yes(b bool) int {
	if b {
		return 1
	}
	return 0
}

func first(ss ...string) string {
	for _, s := range ss {
		if s != "" {
			return s
		}
	}
	return ""
}

// millis reads a duration of Codex, {"secs":1,"nanos":5}, or returns -1.
func millis(v gjson.Result) int64 {
	if !v.IsObject() {
		return -1
	}
	return v.Get("secs").Int()*1000 + v.Get("nanos").Int()/1e6
}

// errorCode is a short name to group errors by.
func errorCode(code, msg string) string {
	if code != "" && code != "other" {
		return code
	}
	low := strings.ToLower(msg)
	if len(msg) > 3 && msg[0] >= '4' && msg[0] <= '5' && strings.Trim(msg[:3], "0123456789") == "" { // "429 {…}"
		return msg[:3]
	}
	for _, x := range [][2]string{{"timed out", "timeout"}, {"timeout", "timeout"}, {"rate limit", "429"}, {"usage limit", "usage_limit_exceeded"}, {"overloaded", "overloaded"},
		{"not supported", "model_not_supported"}, {"connection", "connection"}, {"terminated", "connection"}, {"fetch failed", "connection"}, {"abort", "aborted"}} {
		if strings.Contains(low, x[0]) {
			return x[1]
		}
	}
	return "other"
}
