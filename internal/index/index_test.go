package index

import (
	"strings"
	"testing"
)

func TestClassify(t *testing.T) {
	cases := []struct {
		name string
		r    row
		want int
	}{
		{"claude prompt", row{agent: "claude", typ: "user", role: "user", text: "fix the bug"}, KindMessage},
		{"claude tool result", row{agent: "claude", typ: "user", role: "user", toolResult: true}, KindTool},
		{"claude compact summary", row{agent: "claude", typ: "user", compactSummary: true}, KindSummary},
		{"claude tool call", row{agent: "claude", typ: "assistant", tool: "Bash"}, KindTool},
		{"claude api log", row{agent: "claude", typ: "api-request-blob", role: "user"}, 0},
		{"codex user", row{agent: "codex", typ: "response_item/message", role: "user"}, KindMessage},
		{"codex developer", row{agent: "codex", typ: "response_item/message", role: "developer"}, 0},
		{"codex output", row{agent: "codex", typ: "response_item/custom_tool_call_output"}, KindTool},
		{"codex compacted", row{agent: "codex", typ: "compacted"}, KindSummary},
		{"codex event echo", row{agent: "codex", typ: "event_msg/agent_message"}, 0},
		{"pi tool result", row{agent: "pi", typ: "message", role: "toolResult"}, KindTool},
		{"opencode tool", row{agent: "opencode", typ: "part/tool", role: "assistant"}, KindTool},
	}
	for _, c := range cases {
		if got := classify(c.r); got != c.want {
			t.Errorf("%s: classify = %d, want %d", c.name, got, c.want)
		}
	}
}

func TestBody(t *testing.T) {
	in := "<system-reminder>\nbe nice\n</system-reminder>\nplease fix <b>this</b>\n<task-notification>x</task-notification>"
	if got := body(KindMessage, in); got != "please fix <b>this</b>" {
		t.Errorf("body = %q", got)
	}
	if got := body(KindMessage, "<system-reminder>only</system-reminder>"); got != "" {
		t.Errorf("reminder-only message should be skipped, got %q", got)
	}
	if got := body(KindMessage, "# AGENTS.md instructions for /x\n..."); got != "" {
		t.Errorf("AGENTS.md prompt should be skipped, got %q", got)
	}
	long := strings.Repeat("é", toolChars)
	got := body(KindTool, long)
	if len(got) > toolChars || !strings.HasPrefix(long, got) || strings.ContainsRune(got, '\uFFFD') {
		t.Errorf("tool body not cut on a rune boundary: %d bytes", len(got))
	}
	if body(KindTool, "<system-reminder>kept</system-reminder>") == "" {
		t.Error("tool output keeps its text")
	}
}

func TestMatchExpr(t *testing.T) {
	cases := map[string]string{
		`rate limit`:         `"rate" AND "limit"`,
		`"rate limit" error`: `"rate limit" AND "error"`,
		`llmtraces.py`:       `"llmtraces.py"`,
		`deploy*`:            `"deploy"*`,
		`how did we fix it?`: `"fix"`,
		`who was it`:         `"who" AND "was" AND "it"`,
		`say "hi`:            `"say" AND "hi"`,
		`a"b`:                `"a""b"`,
		`OR NOT NEAR`:        `"NOT" AND "NEAR"`,
		`foo_bar NEAR(x y)`:  `"foo_bar" AND "NEAR(x" AND "y)"`,
		`alpha -> bravo & 1`: `"alpha" AND "bravo" AND "1"`,
	}
	for in, want := range cases {
		got, err := MatchExpr(in, false)
		if err != nil || got != want {
			t.Errorf("MatchExpr(%q) = %q, %v; want %q", in, got, err, want)
		}
	}
	if got, _ := MatchExpr("x y", true); got != `"x" OR "y"` {
		t.Errorf("any: %q", got)
	}
	if _, err := MatchExpr("  * ", false); err == nil {
		t.Error("empty query should fail")
	}
}

func TestMessagesWithoutATimeAreNotNew(t *testing.T) {
	const day = 86400000
	if now := int64(1000 * day); score(1, KindMessage, 0, now, "") >= score(1, KindMessage, now-30*day, now, "") {
		t.Error("a message without a time ranks above one of last month")
	}
}
