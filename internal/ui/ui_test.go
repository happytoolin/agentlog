package ui

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/happytoolin/agentlog/internal/deletions"
	"github.com/happytoolin/agentlog/internal/index"
	"github.com/happytoolin/agentlog/internal/ingest"
	"github.com/happytoolin/agentlog/internal/sources"
	"github.com/happytoolin/agentlog/internal/state"
	"github.com/happytoolin/agentlog/internal/store"
)

type env struct {
	t                 *testing.T
	home, root, state string
	st                *state.State
	runs              int
	srv               *httptest.Server
}

func newEnv(t *testing.T) *env {
	d := t.TempDir()
	e := &env{t: t, home: filepath.Join(d, "home"), root: filepath.Join(d, "store"), state: filepath.Join(d, "state")}
	e.st, _ = state.Load(e.state)
	return e
}

func (e *env) write(rel, body string) {
	p := filepath.Join(e.home, filepath.FromSlash(rel))
	os.MkdirAll(filepath.Dir(p), 0o755)
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o644)
	if err != nil {
		e.t.Fatal(err)
	}
	f.WriteString(body)
	f.Close()
}

func (e *env) claude(id string, n int) {
	for i := range n {
		role := []string{"user", "assistant"}[i%2]
		e.write(".claude/projects/x/"+id+".jsonl", fmt.Sprintf(`{"type":%q,"sessionId":%q,"cwd":"/w/app","timestamp":"2026-01-02T03:04:%02dZ","message":{"role":%q,"content":"%s says pineapple %d"}}`+"\n", role, id, i, role, id, i))
	}
}

func (e *env) codex(id, parent string) {
	meta := fmt.Sprintf(`{"id":%q,"cwd":"/w/app","source":"cli"}`, id)
	if parent != "" {
		meta = fmt.Sprintf(`{"id":%q,"parent_thread_id":%q,"cwd":"/w/app","source":{"subagent":{"other":"x"}}}`, id, parent)
	}
	e.write(".codex/sessions/2026/01/02/rollout-2026-01-02T03-04-05-"+id+".jsonl",
		`{"timestamp":"2026-01-02T03:04:05Z","type":"session_meta","payload":`+meta+"}\n"+
			`{"timestamp":"2026-01-02T03:04:06Z","type":"response_item","payload":{"type":"message","role":"user","phase":"commentary","content":[{"type":"input_text","text":"codex question"}],"internal_chat_message_metadata_passthrough":{"kind":"user.text"}}}`+"\n")
}

func (e *env) sync() {
	e.t.Helper()
	e.runs++
	w, err := store.NewWriter(e.root, fmt.Sprint("r", e.runs))
	if err != nil {
		e.t.Fatal(err)
	}
	files, _ := sources.Discover([]sources.Root{{Machine: "m", Dir: e.home}}, []string{"claude", "codex", "pi", "cursor"})
	for _, f := range files {
		if _, err := ingest.File(w, e.st, f, nil); err != nil {
			e.t.Fatal(err)
		}
	}
	if err := w.Flush(); err != nil {
		e.t.Fatal(err)
	}
	w.Close()
	if _, err := index.Update(context.Background(), e.root, e.state, false); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) serve() {
	s := newServer(Options{Root: e.root, StateDir: e.state, Machine: "m"})
	e.srv = httptest.NewServer(s.handler())
	e.t.Cleanup(func() { e.srv.Close(); s.idx.Close() })
}

func (e *env) get(path string, out any) {
	e.t.Helper()
	res, err := http.Get(e.srv.URL + path)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode != 200 {
		e.t.Fatalf("GET %s: %d %s", path, res.StatusCode, b)
	}
	if err := json.Unmarshal(b, out); err != nil {
		e.t.Fatal(err)
	}
}

func (e *env) post(path, body string) string {
	e.t.Helper()
	req, _ := http.NewRequest("POST", e.srv.URL+path, strings.NewReader(body))
	req.Header.Set("X-Agentlog", "1")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	b, _ := io.ReadAll(res.Body)
	if res.StatusCode != 200 {
		e.t.Fatalf("POST %s: %d %s", path, res.StatusCode, b)
	}
	return string(b)
}

func (e *env) list(query string) string {
	e.t.Helper()
	var r struct{ Sessions []index.SessionInfo }
	e.get("/api/sessions?"+query, &r)
	var ids []string
	for _, s := range r.Sessions {
		ids = append(ids, s.Session)
	}
	return strings.Join(ids, ",")
}

func (e *env) count(all bool, where string) int64 {
	e.t.Helper()
	open := store.Open
	if all {
		open = store.OpenAll
	}
	q, err := open(e.root)
	if err != nil {
		e.t.Fatal(err)
	}
	defer q.Close()
	r, err := q.Select(context.Background(), "SELECT count(*) FROM t WHERE "+where, 1, 10)
	if err != nil {
		e.t.Fatal(err)
	}
	return r.Rows[0][0].(int64)
}

const (
	keep = "11111111-1111-4111-8111-111111111111"
	gone = "22222222-2222-4222-8222-222222222222"
	cp   = "33333333-3333-4333-8333-333333333333"
	cc   = "44444444-4444-4444-8444-444444444444"
	cg   = "55555555-5555-4555-8555-555555555555"
)

func TestDeleteRestorePurge(t *testing.T) {
	e := newEnv(t)
	e.claude(keep, 6)
	e.claude(gone, 4)
	e.sync()
	e.serve()
	body := `{"sessions":[{"agent":"claude","session":"` + gone + `"}]}`
	both := func(want string) {
		t.Helper()
		for _, q := range []string{"", "q=pineapple"} {
			if got := e.list(q); strings.Contains(got, gone) != (want == "both") || !strings.Contains(got, keep) {
				t.Fatalf("list %q = %s, want %s", q, got, want)
			}
		}
	}
	both("both")
	e.post("/api/delete", body)
	both("kept only")
	if got := e.list("deleted=1"); got != gone {
		t.Fatalf("recently deleted = %q", got)
	}
	if n, all := e.count(false, "session_id='"+gone+"'"), e.count(true, "session_id='"+gone+"'"); n != 0 || all != 4 {
		t.Fatalf("visible %d, stored %d; want 0 and 4", n, all)
	}
	r := index.NewReader(e.state, e.root)
	defer r.Close()
	if _, err := r.Session(context.Background(), gone, 0, 10, 100, false); err == nil || !strings.Contains(err.Error(), "deleted") {
		t.Fatalf("session of a deleted session: %v", err)
	}
	e.post("/api/restore", body)
	both("both")

	// Delete for good: the rows, and only those, leave the store and the index, and new
	// lines or a second read of the file do not bring them back.
	e.post("/api/delete", strings.Replace(body, "]}", `],"now":true}`, 1))
	if got := e.list("deleted=1"); got != "" {
		t.Fatalf("recently deleted = %q, want none", got)
	}
	del, _ := deletions.Load(e.root)
	n, err := store.Purge(store.OwnDirs(e.root, "m"), del.Due(time.Now()), t.Logf)
	if err != nil || n != 1 {
		t.Fatalf("purge: %d, %v", n, err)
	}
	e.claude(gone, 2)
	e.claude(keep, 1)
	e.st.Files = map[string]*state.File{}
	e.sync()
	if left, kept := e.count(true, "session_id='"+gone+"'"), e.count(true, "session_id='"+keep+"'"); left != 0 || kept < 7 {
		t.Fatalf("after purge: %d rows of the deleted session, %d of the other", left, kept)
	}
	both("kept only")
	f := sources.File{Agent: "claude", Machine: "m", Root: e.home, Path: filepath.Join(e.home, ".claude/projects/x", gone+".jsonl")}
	if n, err := ingest.CountDeleted(f, del); err != nil || n != 6 {
		t.Fatalf("CountDeleted = %d, %v; want 6", n, err)
	}
}

func TestDeleteTakesCodexSubagents(t *testing.T) {
	e := newEnv(t)
	e.claude(keep, 2)
	e.codex(cp, "")
	e.codex(cc, cp)
	e.codex(cg, cc)
	e.sync()
	e.serve()
	if got := e.list(""); strings.Contains(got, cc) || !strings.Contains(got, cp) {
		t.Fatalf("list = %s, want the parent without its helpers", got)
	}
	var tree struct {
		Sessions       []index.SessionInfo
		Total, Helpers int
	}
	e.get("/api/sessions?helpers=1&agent=codex", &tree)
	if s := tree.Sessions; tree.Total != 1 || tree.Helpers != 2 || len(s) != 1 || len(s[0].Kids) != 1 || len(s[0].Kids[0].Kids) != 1 || s[0].Kids[0].Kids[0].Session != cg {
		t.Fatalf("tree = %+v", tree)
	}
	var p index.Page
	e.get("/api/session?agent=codex&machine=m&session="+cp, &p)
	if len(p.Messages) != 1 || p.Messages[0].Text != "codex question" {
		t.Fatalf("codex message = %+v", p.Messages)
	}
	var rel struct{ Parent, Helpers []index.SessionInfo }
	e.get("/api/related?agent=codex&session="+cc, &rel)
	if len(rel.Parent) != 1 || rel.Parent[0].Session != cp || len(rel.Helpers) != 1 || rel.Helpers[0].Session != cg {
		t.Fatalf("related = %+v", rel)
	}
	if got := e.post("/api/delete", `{"sessions":[{"agent":"codex","session":"`+cp+`"}]}`); !strings.Contains(got, `"helpers":2`) {
		t.Fatalf("delete = %s", got)
	}
	if got := e.list("deleted=1"); got != cp {
		t.Fatalf("recently deleted = %s, want only the parent", got)
	}
	if n := e.count(false, "agent='codex'"); n != 0 {
		t.Fatalf("%d codex rows still visible", n)
	}
	e.post("/api/restore", `{"sessions":[{"agent":"codex","session":"`+cp+`"}]}`)
	if n := e.count(false, "agent='codex'"); n != 6 {
		t.Fatalf("%d codex rows after restore, want 6", n)
	}
}

func TestReadPagesAndFindsHit(t *testing.T) {
	e := newEnv(t)
	e.claude(keep, 40)
	e.sync()
	e.serve()
	base := "/api/session?agent=claude&machine=m&session=" + keep
	var p index.Page
	e.get(base+"&limit=10&offset=35", &p)
	if p.Total != 40 || len(p.Messages) != 5 {
		t.Fatalf("total %d, page %d", p.Total, len(p.Messages))
	}
	ref := p.Messages[0].Ref
	e.get(base+"&limit=8&at="+url.QueryEscape(ref), &p)
	if p.Offset != 33 || p.Messages[2].Ref != ref {
		t.Fatalf("offset %d for %s", p.Offset, ref)
	}
	var full struct{ Text string }
	e.get("/api/event?agent=claude&machine=m&session="+keep+"&ref="+url.QueryEscape(ref), &full)
	if !strings.Contains(full.Text, "pineapple 35") {
		t.Fatalf("event = %q", full.Text)
	}
}

func TestGuard(t *testing.T) {
	e := newEnv(t)
	e.claude(keep, 2)
	e.sync()
	e.serve()
	req, _ := http.NewRequest("GET", e.srv.URL+"/api/sessions", nil)
	req.Host = "evil.example"
	if res, _ := http.DefaultClient.Do(req); res.StatusCode != 403 {
		t.Errorf("foreign host: %d", res.StatusCode)
	}
	body := `{"sessions":[{"agent":"claude","session":"` + keep + `"}]}`
	if res, _ := http.Post(e.srv.URL+"/api/delete", "text/plain", strings.NewReader(body)); res.StatusCode != 403 {
		t.Errorf("delete without the header: %d", res.StatusCode)
	}
	if e.list("") != keep {
		t.Error("the forged delete had an effect")
	}
}

func TestModelsAndContext(t *testing.T) {
	e := newEnv(t)
	line := func(sec int, kind, extra, model, text, usage string) string {
		return fmt.Sprintf(`{"type":%q,"sessionId":%q,"timestamp":"2026-01-02T03:04:%02dZ"%s,"message":{"role":%q,"model":%q,"content":%q%s}}`+"\n",
			kind, keep, sec, extra, kind, model, text, usage)
	}
	use := func(n int) string {
		return fmt.Sprintf(`,"usage":{"input_tokens":2,"cache_creation_input_tokens":8,"cache_read_input_tokens":%d,"output_tokens":10}`, n)
	}
	e.write(".claude/projects/x/"+keep+".jsonl", line(1, "user", "", "", "question", "")+
		line(2, "assistant", "", "model-a", "answer", use(980))+
		line(4, "user", `,"isCompactSummary":true`, "", "the summary", "")+
		line(5, "assistant", "", "model-b", "next answer", use(280)))
	e.write(".claude/projects/x/"+keep+"/subagents/agent-1.jsonl", line(3, "assistant", `,"isSidechain":true`, "model-sub", "helper", use(5)))
	event := func(sec int, typ, payload string) string {
		return fmt.Sprintf(`{"timestamp":"2026-01-02T03:05:%02dZ","type":%q,"payload":%s}`+"\n", sec, typ, payload)
	}
	e.codex(cp, "")
	e.write(".codex/sessions/2026/01/02/rollout-2026-01-02T03-04-05-"+cp+".jsonl",
		event(1, "turn_context", `{"model":"gpt-x"}`)+
			event(2, "response_item", `{"type":"message","role":"assistant","content":[{"type":"output_text","text":"hi"}]}`)+
			event(3, "event_msg", `{"type":"token_count","info":{"last_token_usage":{"total_tokens":4000},"model_context_window":16000}}`)+
			event(4, "event_msg", `{"type":"token_count","info":null}`))
	e.sync()
	e.serve()
	check := func(agent, session, want string) {
		t.Helper()
		var p index.Page
		e.get("/api/session?agent="+agent+"&machine=m&session="+session, &p)
		got := fmt.Sprint(p.Info.Model, " ", p.Models, " ", p.Used, "/", p.Size)
		for _, m := range p.Messages {
			got += fmt.Sprintf(" [%s %s %d %d]", m.Role, m.Model, m.Before, m.After)
		}
		if got != want {
			t.Errorf("%s:\n got %s\nwant %s", agent, got, want)
		}
	}
	check("claude", keep, "model-b [model-b model-a] 300/0 [user  0 0] [assistant model-a 0 0] [user  1000 300] [assistant model-b 0 0]")
	check("codex", cp, "gpt-x [gpt-x] 4000/16000 [user  0 0] [assistant gpt-x 0 0]")
}

func TestMetrics(t *testing.T) {
	e := newEnv(t)
	const day = `"timestamp":"2026-01-02T12:04:0%dZ"`
	claude := func(file, ses string, sec int, body string) {
		e.write(".claude/projects/x/"+file+".jsonl", fmt.Sprintf(`{"sessionId":%q,"cwd":"/w/app",`+day+`,%s}`+"\n", ses, sec, body))
	}
	reply := func(out int, content string) string {
		return fmt.Sprintf(`"type":"assistant","message":{"id":"msg_1","role":"assistant","model":"claude-opus-5-20260101","usage":{"input_tokens":2,"cache_creation_input_tokens":10,"cache_read_input_tokens":100,"output_tokens":%d},"content":[%s]}`, out, content)
	}
	// One call on two lines, and copied into a second session that goes on from the first.
	for _, id := range []string{"a", "b"} {
		claude(id, id, 1, `"type":"user","message":{"role":"user","content":"please fix the tests"}`)
		claude(id, id, 2, reply(5, `{"type":"text","text":"Looking."}`))
		claude(id, id, 3, reply(7, `{"type":"tool_use","name":"Bash","input":{"command":"go test"}}`))
	}
	usage := func(in, cached, out int) string {
		return fmt.Sprintf(`{"input_tokens":%d,"cached_input_tokens":%d,"output_tokens":%d,"total_tokens":%d}`, in, cached, out, in+out)
	}
	codex := func(id string, lines ...string) {
		body := `{"timestamp":"2026-01-02T12:04:05Z","type":"session_meta","payload":{"id":"` + id + `","cwd":"/w/api"}}` + "\n" +
			`{"timestamp":"2026-01-02T12:04:05Z","type":"turn_context","payload":{"model":"gpt-6"}}` + "\n"
		for _, l := range lines {
			body += `{"timestamp":"2026-01-02T12:04:06Z",` + l + "}\n"
		}
		e.write(".codex/sessions/2026/01/02/rollout-"+id+".jsonl", body)
	}
	total := `"type":"event_msg","payload":{"type":"token_count","info":{"total_token_usage":` + usage(50, 20, 3) + `,"last_token_usage":` + usage(50, 20, 3) + `}}`
	codex("old", total, total) // an old version: only running totals, written twice
	codex("new", total, `"type":"token_usage_record","payload":{"type":"","model":"gpt-6","response_id":"r1","usage":`+usage(60, 40, 4)+`}`)
	e.sync()
	e.serve()
	var r struct{ Groups [][]index.Group }
	e.get("/api/metrics?by=agent&by=model&by=tool&by=day,agent&by=", &r)
	line := func(i int) string {
		var out []string
		for _, g := range r.Groups[i] {
			out = append(out, fmt.Sprintf("%s:%d/%d/%d/%d/%d/%d/%d", strings.Join(g.Keys, "+"), g.Sessions, g.Prompts, g.ToolCalls, g.Calls, g.Input, g.Cached, g.Output))
		}
		return strings.Join(out, " ")
	}
	for i, want := range []string{
		"claude:1/1/1/1/12/100/7 codex:2/0/0/2/50/60/7",
		"claude-opus-5:1/0/1/1/12/100/7 gpt-6:2/0/0/2/50/60/7",
		"Bash:1/0/1/0/0/0/0",
		"2026-01-02+claude:1/1/1/1/12/100/7 2026-01-02+codex:2/0/0/2/50/60/7",
		":3/1/1/3/62/160/14",
	} {
		if got := line(i); got != want {
			t.Errorf("grouping %d:\n got %s\nwant %s", i, got, want)
		}
	}
}

func TestToolCalls(t *testing.T) {
	e := newEnv(t)
	pi := func(sec int, msg string) {
		e.write(".pi/agent/sessions/x/"+keep+".jsonl", fmt.Sprintf(`{"type":"message","id":"e%d","timestamp":"2026-01-02T03:04:%02dZ","message":%s}`+"\n", sec, sec, msg))
	}
	e.write(".pi/agent/sessions/x/"+keep+".jsonl", `{"type":"session","id":"`+keep+`","timestamp":"2026-01-02T03:04:00Z","cwd":"/w/app"}`+"\n")
	pi(1, `{"role":"user","content":[{"type":"text","text":"why is it red"}]}`)
	pi(2, `{"role":"assistant","content":[{"type":"text","text":"I will look."},{"type":"toolCall","id":"c1","name":"bash","arguments":{"command":"make papaya"}},{"type":"toolCall","id":"c2","name":"read","arguments":{"path":"a.go"}}]}`)
	pi(3, `{"role":"toolResult","toolCallId":"c1","toolName":"bash","content":[{"type":"text","text":"exit 2"}],"isError":true}`)
	pi(4, `{"role":"toolResult","toolCallId":"c2","toolName":"read","content":[{"type":"text","text":"package a"}]}`)
	pi(5, `{"role":"assistant","content":[{"type":"toolCall","id":"c3","name":"bash","arguments":{"command":"ls"}}]}`)
	pi(6, `{"role":"assistant","content":[{"type":"text","text":"Fixed."}]}`)
	pi(7, `{"role":"user","content":[{"type":"text","text":"thanks"}]}`)
	e.sync()
	e.serve()
	at := "agent=pi&machine=m&session=" + keep
	var p index.Page
	e.get("/api/session?"+at, &p)
	got := ""
	for _, m := range p.Messages {
		got += "[" + m.Role + " " + m.Text
		if m.Tools != nil {
			got += fmt.Sprint(" ", m.Tools.Events, m.Tools.Calls)
		}
		got += "]"
	}
	if want := "[user why is it red][assistant I will look. 5 [{bash 2} {read 1}]][assistant Fixed.][user thanks]"; got != want || p.Info.Messages != 4 || p.Lead != nil {
		t.Errorf("messages:\n got %s (%d)\nwant %s", got, p.Info.Messages, want)
	}
	var paged index.Page
	e.get("/api/session?limit=1&offset=1&"+at, &paged)
	if len(paged.Messages) != 1 || paged.Messages[0].Tools == nil || paged.Messages[0].Tools.Events != 5 {
		t.Errorf("a page that starts later: %+v", paged)
	}
	type event struct {
		Calls []struct {
			ID, Name string
			Input    map[string]string
			Output   *string
			Failed   bool
		}
	}
	var tools struct {
		Events []event
		More   bool
	}
	e.get("/api/tools?"+at+"&after="+url.QueryEscape(p.Messages[1].Ref), &tools)
	got = ""
	for _, ev := range tools.Events {
		for _, c := range ev.Calls {
			got += "[" + c.ID + " " + c.Name + c.Input["command"] + c.Input["path"]
			if c.Output != nil {
				got += " -> " + *c.Output
			}
			got += fmt.Sprint(" ", c.Failed, "]")
		}
	}
	if want := "[c1 bashmake papaya false][c2 reada.go false][c1  -> exit 2 true][c2  -> package a false][c3 bashls false]"; got != want || tools.More {
		t.Errorf("tools:\n got %s\nwant %s", got, want)
	}
	var marks struct{ Marks []index.Mark }
	e.get("/api/outline?"+at, &marks)
	if len(marks.Marks) != 2 || marks.Marks[0].Text != "why is it red" || marks.Marks[1].Text != "thanks" {
		t.Errorf("outline = %+v", marks.Marks)
	}
	e.get("/api/find?text=PAPAYA&"+at, &marks)
	if len(marks.Marks) != 1 || marks.Marks[0].Kind != "tool" || marks.Marks[0].After != p.Messages[1].Ref {
		t.Errorf("find = %+v", marks.Marks)
	}
	var m struct {
		Groups [][]index.Group
		Top    map[string]struct{ Sessions []index.SessionInfo }
	}
	e.get("/api/metrics?by=tool&by=session", &m)
	if len(m.Groups[0]) != 2 || m.Groups[0][0].ToolCalls != 2 || m.Groups[0][1].ToolCalls != 1 {
		t.Errorf("tool calls = %+v", m.Groups[0])
	}
	if top := m.Top["tool_calls"].Sessions; len(top) != 1 || top[0].Session != keep || len(m.Top["output_tokens"].Sessions) != 0 {
		t.Errorf("top = %+v", m.Top)
	}
}
