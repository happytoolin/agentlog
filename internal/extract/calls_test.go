package extract

import (
	"testing"

	"github.com/tidwall/gjson"
)

func TestCalls(t *testing.T) {
	for _, c := range []struct{ agent, raw, want string }{
		{"claude", `{"message":{"role":"assistant","content":[{"type":"text","text":"x"},{"type":"tool_use","id":"a","name":"Bash","input":{"command":"ls"}}]}}`, `a Bash {"command":"ls"}`},
		{"claude", `{"message":{"role":"user","content":[{"type":"tool_result","tool_use_id":"a","is_error":true,"content":[{"type":"text","text":"no"},{"type":"image"}]}]}}`, "a   -> no\n[image] !"},
		{"cursor", `{"role":"assistant","message":{"content":[{"type":"tool_use","name":"Read","input":{"path":"a"}}]}}`, ` Read {"path":"a"}`},
		{"codex", `{"payload":{"type":"function_call","name":"exec_command","call_id":"a","arguments":"{\"cmd\":\"ls\"}"}}`, `a exec_command {"cmd":"ls"}`},
		{"codex", `{"payload":{"type":"custom_tool_call","name":"apply_patch","call_id":"a","input":"*** Begin"}}`, `a apply_patch "*** Begin"`},
		{"codex", `{"payload":{"type":"custom_tool_call_output","call_id":"a","output":[{"type":"input_text","text":"ok"}]}}`, `a   -> ok`},
		{"codex", `{"payload":{"type":"function_call_output","call_id":"a","output":"ok"}}`, `a   -> ok`},
		{"codex", `{"item_json":{"type":"commandExecution","id":"a","command":"ls","status":"failed","aggregatedOutput":"no"}}`, `a shell {"command":"ls"} -> no !`},
		{"opencode", `{"data":{"type":"tool","tool":"read","callID":"a","state":{"status":"completed","input":{"filePath":"x"},"output":"text"}}}`, `a read {"filePath":"x"} -> text`},
		{"opencode", `{"data":{"type":"tool","id":"a","name":"read","state":{"input":{"path":"x"},"content":[{"type":"text","text":"text"}]}}}`, `a read {"path":"x"} -> text`},
		{"zcode", `{"data":{"type":"tool","tool":"Bash","callID":"a","state":{"status":"error","input":{},"error":"bad"}}}`, `a Bash {} -> bad !`},
		{"cursor-ide", `{"value":{"toolFormerData":{"toolCallId":"a","name":"grep","params":"{\"q\":1}","result":"{\"n\":2}"}}}`, `a grep {"q":1} -> {"n":2}`},
		{"goose", `{"content_json":"[{\"type\":\"toolRequest\",\"id\":\"a\",\"toolCall\":{\"value\":{\"name\":\"shell\",\"arguments\":{\"command\":\"ls\"}}}}]"}`, `a shell {"command":"ls"}`},
		{"goose", `{"content_json":"[{\"type\":\"toolResponse\",\"id\":\"a\",\"toolResult\":{\"status\":\"success\",\"value\":{\"content\":[{\"type\":\"text\",\"text\":\"ok\"}]}}}]"}`, `a   -> ok`},
		{"claude", `{"message":`, ""},
	} {
		got := ""
		for _, x := range Calls(c.agent, c.raw) {
			got += x.ID + " " + x.Name + " " + string(x.Input)
			if x.Output != nil {
				got += " -> " + *x.Output
			}
			if x.Failed {
				got += " !"
			}
		}
		if got != c.want {
			t.Errorf("%s %s:\n got %q\nwant %q", c.agent, c.raw, got, c.want)
		}
	}
}

func TestSplit(t *testing.T) {
	thinking, message, names, calls := Split(gjson.Parse(`[{"type":"thinking","thinking":"Look first.","thinkingSignature":"reasoning_content"},
		{"type":"text","text":"I'll look."},{"type":"toolCall","id":"1","name":"bash","arguments":{"command":"ls"}}]`))
	if thinking != "Look first." || message != "I'll look." || len(names) != 1 || names[0] != "bash" || len(calls) != 1 {
		t.Fatalf("got %q, %q, %q, %q", thinking, message, names, calls)
	}
}
