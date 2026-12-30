package extract

import (
	"encoding/json"
	"strings"

	"github.com/tidwall/gjson"
)

// Call is a tool call, or the output of one, taken from the original line of an agent.
// Agents that write both in one record give one Call with Name and Output.
type Call struct {
	ID     string          `json:"id,omitempty"`   // joins a call and its output
	Name   string          `json:"name,omitempty"` // empty for an output
	Input  json.RawMessage `json:"input,omitempty"`
	Output *string         `json:"output,omitempty"`
	Failed bool            `json:"failed,omitempty"`
}

// Calls returns the tool calls and outputs in a stored line. It returns nothing for lines
// in a form it does not know.
func Calls(agent, raw string) []Call {
	if !gjson.Valid(raw) {
		return nil
	}
	j := gjson.Parse(raw)
	switch agent {
	case "claude", "cursor", "droid", "pi":
		m := j.Get("message")
		if m.Get("role").String() == "toolResult" { // pi
			return []Call{{ID: str(m.Get("toolCallId")), Output: output(m.Get("content")), Failed: m.Get("isError").Bool()}}
		}
		calls := blocks(m.Get("content"))
		if j.Get("failed").Bool() && len(calls) == 1 { // a result of Cursor
			calls[0].Failed = true
		}
		return calls
	case "codex":
		if item := j.Get("item_json"); item.Exists() {
			return codexItem(item)
		}
		return codexCall(j.Get("payload"))
	case "opencode", "zcode":
		d := j.Get("data")
		if str(d.Get("type")) != "tool" {
			return messageTools(d)
		}
		return []Call{part(d)}
	case "cursor-ide":
		t := j.Get("value.toolFormerData")
		if !t.Exists() {
			return nil
		}
		in := t.Get("params")
		if !in.Exists() || in.String() == "" {
			in = t.Get("rawArgs")
		}
		c := Call{ID: str(t.Get("toolCallId")), Name: str(t.Get("name")), Input: input(in), Failed: str(t.Get("status")) == "error"}
		if r := t.Get("result"); r.Exists() {
			c.Output = output(r)
		}
		return []Call{c}
	case "goose":
		return blocks(gjson.Parse(j.Get("content_json").String()))
	}
	return nil
}

// blocks reads the content list of a message.
func blocks(content gjson.Result) []Call {
	var out []Call
	if !content.IsArray() {
		return nil
	}
	content.ForEach(func(_, b gjson.Result) bool {
		switch {
		case isCall(b):
			in := b.Get("input")
			if !in.Exists() {
				in = b.Get("arguments")
			}
			out = append(out, Call{ID: str(b.Get("id")), Name: str(b.Get("name")), Input: input(in)})
		case str(b.Get("type")) == "tool-call": // Cursor's databases
			out = append(out, Call{ID: str(b.Get("toolCallId")), Name: str(b.Get("toolName")), Input: input(b.Get("args"))})
		case str(b.Get("type")) == "tool-result":
			out = append(out, Call{ID: str(b.Get("toolCallId")), Output: output(b.Get("result"))})
		case str(b.Get("type")) == "tool_result":
			out = append(out, Call{ID: str(b.Get("tool_use_id")), Output: output(b.Get("content")), Failed: b.Get("is_error").Bool()})
		case str(b.Get("type")) == "toolRequest": // goose
			v := b.Get("toolCall.value")
			out = append(out, Call{ID: str(b.Get("id")), Name: str(v.Get("name")), Input: input(v.Get("arguments"))})
		case str(b.Get("type")) == "toolResponse":
			r := b.Get("toolResult")
			v := r.Get("value.content")
			if !v.Exists() {
				v = r.Get("error")
			}
			out = append(out, Call{ID: str(b.Get("id")), Output: output(v), Failed: str(r.Get("status")) == "error" || r.Get("value.isError").Bool()})
		}
		return true
	})
	return out
}

func isCall(b gjson.Result) bool {
	switch str(b.Get("type")) {
	case "tool_use", "toolCall", "tool_call":
		return true
	}
	return false
}

func codexCall(p gjson.Result) []Call {
	t, id := str(p.Get("type")), str(p.Get("call_id"))
	switch t {
	case "function_call", "custom_tool_call", "tool_search_call":
		in := p.Get("arguments")
		if t == "custom_tool_call" {
			in = p.Get("input")
		}
		name := str(p.Get("name"))
		if name == "" {
			name = "tool_search"
		}
		return []Call{{ID: id, Name: name, Input: input(in)}}
	case "function_call_output", "custom_tool_call_output", "tool_search_output", "local_shell_call_output":
		o := p.Get("output")
		if !o.Exists() {
			o = p.Get("tools")
		}
		if c := o.Get("content"); o.IsObject() && c.Exists() {
			o = c
		}
		return []Call{{ID: id, Output: output(o)}}
	case "local_shell_call":
		return []Call{{ID: id, Name: "shell", Input: input(p.Get("action"))}}
	case "web_search_call":
		return []Call{{ID: str(p.Get("id")), Name: "web_search", Input: input(p.Get("action"))}}
	}
	return nil
}

// codexItem reads an item of Codex's thread database.
func codexItem(i gjson.Result) []Call {
	c := Call{ID: str(i.Get("id")), Failed: str(i.Get("status")) == "failed"}
	switch str(i.Get("type")) {
	case "commandExecution":
		c.Name, c.Input = "shell", object("command", i.Get("command"), "cwd", i.Get("cwd"))
		c.Output = output(i.Get("aggregatedOutput"))
	case "mcpToolCall":
		c.Name, c.Input = str(i.Get("server"))+" · "+str(i.Get("tool")), input(i.Get("arguments"))
		r := i.Get("result.content")
		if e := i.Get("error"); e.IsObject() {
			r = e
		}
		c.Output = output(r)
	case "fileChange":
		c.Name, c.Input = "edit", object("changes", i.Get("changes"))
	case "webSearch":
		c.Name, c.Input = "web_search", object("query", i.Get("query"))
		c.Output = output(i.Get("results"))
	case "imageView":
		c.Name, c.Input = "view_image", object("path", i.Get("path"))
	case "collabAgentToolCall":
		c.Name, c.Input = str(i.Get("tool")), object("prompt", i.Get("prompt"), "model", i.Get("model"))
	default:
		return nil
	}
	return []Call{c}
}

// part reads a tool part of OpenCode (1 and 2) and Z Code.
func part(d gjson.Result) Call {
	s := d.Get("state")
	c := Call{ID: str(d.Get("callID")), Name: str(d.Get("tool")), Input: input(s.Get("input")), Failed: str(s.Get("status")) == "error"}
	if c.ID == "" {
		c.ID = str(d.Get("id"))
	}
	if c.Name == "" {
		c.Name = str(d.Get("name"))
	}
	o := s.Get("output")
	if !o.Exists() {
		o = s.Get("content")
	}
	if e := s.Get("error"); e.Exists() && e.Type != gjson.Null {
		o = e
	}
	if o.Exists() {
		c.Output = output(o)
	}
	return c
}

// messageTools reads the tools inside a message of OpenCode 2.
func messageTools(d gjson.Result) []Call {
	var out []Call
	d.Get("content").ForEach(func(_, b gjson.Result) bool {
		if str(b.Get("type")) == "tool" {
			out = append(out, part(b))
		}
		return true
	})
	return out
}

// input returns the arguments as JSON. Some agents write them as JSON inside a string.
func input(v gjson.Result) json.RawMessage {
	switch {
	case !v.Exists() || v.Type == gjson.Null:
		return nil
	case v.Type == gjson.String:
		if s := strings.TrimSpace(v.String()); strings.HasPrefix(s, "{") && gjson.Valid(s) {
			return json.RawMessage(s)
		}
	}
	return json.RawMessage(v.Raw)
}

func object(kv ...any) json.RawMessage {
	m := map[string]json.RawMessage{}
	for i := 0; i < len(kv); i += 2 {
		if v := kv[i+1].(gjson.Result); v.Exists() && v.Type != gjson.Null {
			m[kv[i].(string)] = json.RawMessage(v.Raw)
		}
	}
	b, _ := json.Marshal(m)
	return b
}

// output returns a result as text: a string, the texts of a content list, or JSON.
func output(v gjson.Result) *string {
	s := ""
	switch {
	case v.Type == gjson.String:
		s = v.String()
	case v.IsArray():
		var parts []string
		v.ForEach(func(_, b gjson.Result) bool {
			switch t := b.Get("text"); {
			case b.Type == gjson.String:
				parts = append(parts, b.String())
			case t.Type == gjson.String:
				parts = append(parts, t.String())
			case strings.Contains(str(b.Get("type")), "image"):
				parts = append(parts, "[image]")
			default:
				parts = append(parts, b.Raw)
			}
			return true
		})
		s = strings.Join(parts, "\n")
	case v.Exists() && v.Type != gjson.Null:
		s = v.Raw
	}
	return &s
}

// Split separates what an agent wrote in one message: its thinking, its answer, and its
// tool calls, each as a text that starts with the name of the tool.
func Split(content gjson.Result) (thinking, message string, names, calls []string) {
	var thoughts, texts []string
	content.ForEach(func(_, b gjson.Result) bool {
		if str(b.Get("type")) == "tool-call" { // Cursor's databases
			call := []string{str(b.Get("toolName"))}
			CollectText(b.Get("args"), &call, 0)
			names, calls = append(names, call[0]), append(calls, strings.Join(call, "\n"))
			return true
		}
		if !isCall(b) {
			to := &texts
			if t := str(b.Get("type")); strings.HasSuffix(t, "thinking") || t == "reasoning" {
				to = &thoughts
			}
			CollectText(b, to, 0)
			return true
		}
		name := str(b.Get("name"))
		call := []string{name}
		CollectText(b.Get("input"), &call, 0)
		CollectText(b.Get("arguments"), &call, 0)
		names, calls = append(names, name), append(calls, strings.Join(call, "\n"))
		return true
	})
	return strings.Join(thoughts, "\n"), strings.Join(texts, "\n"), names, calls
}
