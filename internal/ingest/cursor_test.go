package ingest

import (
	"encoding/binary"
	"encoding/hex"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/happytoolin/agentlog/internal/config"
	"github.com/happytoolin/agentlog/internal/index"
	"github.com/happytoolin/agentlog/internal/store"
)

// Cursor's databases as of December 2026: the messages get their times and results, a request that
// the account lists counts once and not again as a run, and the transcript is not indexed too.
func TestCursor(t *testing.T) {
	home, c := setup(t, "cursor")
	const project, output = ".cursor/projects/p/", "11111111-2222-3333-4444-555555555555"
	start := time.Date(2026, 12, 4, 10, 0, 0, 0, time.UTC).UnixMilli()
	part := func(n int, b []byte) []byte {
		return append(binary.AppendUvarint(binary.AppendUvarint(nil, uint64(n<<3|2)), uint64(len(b))), b...)
	}
	number := func(n int, v int64) []byte {
		return binary.AppendUvarint(binary.AppendUvarint(nil, uint64(n<<3)), uint64(v))
	}
	call := part(2, append(append(part(57, []byte("call1")), number(59, start+1000)...), number(60, start+3000)...))
	id := 0
	blob := func(b string) string {
		id++
		return fmt.Sprintf("INSERT INTO blobs VALUES ('b%d', x'%x')", id, b)
	}
	meta := hex.EncodeToString(fmt.Appendf(nil, `{"agentId":"agent-0ed372ee-c69a-43d1-8623-3910158b59a4","createdAt":%d,"blobEncryptionKey":"hidden"}`, start))
	database(t, home, project+"sdk-agent-store/x/agents/a/store.db", "CREATE TABLE blobs (id TEXT PRIMARY KEY, data BLOB)", "CREATE TABLE meta (key TEXT PRIMARY KEY, value TEXT)",
		"INSERT INTO meta VALUES ('0', '"+meta+"')",
		blob(`{"role":"user","content":"where you are","providerOptions":{"cursor":{}}}`),
		blob(`{"role":"user","content":"List the files","providerOptions":{"cursor":{"requestId":"r"}}}`),
		blob(`{"role":"assistant","content":[{"type":"reasoning","text":"I think"},{"type":"text","text":"I will look"},{"type":"tool-call","toolCallId":"call1","toolName":"Shell","args":{"command":"ls"}}]}`),
		blob(`{"role":"tool","content":[{"type":"tool-result","toolCallId":"call1","toolName":"Shell","result":"needle in agent-tools/`+output+`.txt"}],"providerOptions":{"cursor":{"highLevelToolCallResult":{"isError":true}}}}`),
		blob(string(call)), blob(`{"a file":"that a tool read"}`),
		blob(string(append(number(26, start+80*365*24*3600*1000), 0xff))), // looks like a record
		blob(`{"role":"tool","content":[{"type":"tool-result","toolCallId":"call2","toolName":"Shell","result":"Rejected"}]}`),
		blob(`{"role":"assistant","content":"Done"}`))
	os.Chtimes(filepath.Join(home, project, "sdk-agent-store/x/agents/a/store.db"), time.Unix(start/1000, 0), time.Unix(start/1000, 0))
	run := func(id string, turn int, at string) string {
		return fmt.Sprintf(`INSERT INTO runs VALUES ('%s','agent-0ed372ee-c69a-43d1-8623-3910158b59a4',%d,'FINISHED','gemini-4-neon','[{"id":"reasoning_effort","value":"high"}]',NULL,
			'{"inputTokens":100,"cacheReadTokens":60,"cacheWriteTokens":0,"outputTokens":7}','%s','%[3]s','%[3]s','%[3]s',NULL,NULL)`, id, turn, at)
	}
	database(t, home, project+"sdk-agent-store/x/index.db", "CREATE TABLE agents (agent_id TEXT, workspace_ref TEXT)",
		`CREATE TABLE runs (run_id TEXT, agent_id TEXT, turn_number INTEGER, status TEXT, model TEXT, model_params_json TEXT, error_code TEXT, usage_json TEXT,
			created_at TEXT, updated_at TEXT, started_at TEXT, finished_at TEXT, cancelled_at TEXT, expired_at TEXT)`,
		"INSERT INTO agents VALUES ('agent-0ed372ee-c69a-43d1-8623-3910158b59a4', '/work')", run("run1", 1, "2026-12-04T10:00:00Z"), run("run2", 2, "2026-12-04T11:00:00Z"))
	write := func(rel, data string) {
		p := filepath.Join(home, filepath.FromSlash(rel))
		os.MkdirAll(filepath.Dir(p), 0o755)
		os.WriteFile(p, []byte(data), 0o644)
		old := time.Now().Add(-time.Hour)
		os.Chtimes(p, old, old)
	}
	write(project+"agent-tools/"+output+".txt", "all of it")
	write(project+"agent-transcripts/agent-0ed372ee-c69a-43d1-8623-3910158b59a4/agent-0ed372ee-c69a-43d1-8623-3910158b59a4.jsonl", `{"role":"user","message":{"content":[{"type":"text","text":"List the files"}]}}`+"\n")
	record := func(id string) string { return fmt.Sprintf(`[%d,0,1,40,60,0,7,0.5,"%s"]`, start+5, id) }
	write(".t3/userdata/usage-cursor-account-cache-v2.json", `{"version":2,"strings":["gemini-4-neon-high","agent-0ed372ee-c69a-43d1-8623-3910158b59a4"],"accounts":{"secret":{"records":[`+record("x")+","+record("y")+`]}}}`)

	if _, err := Run(c); err != nil {
		t.Fatal(err)
	}
	for _, want := range []int64{9, 0} { // two runs, one request, six messages
		if n, err := Cursor(c); err != nil || n != want {
			t.Fatalf("%d rows, want %d: %v", n, want, err)
		}
	}
	if n, err := ToolOutputs(c); err != nil || n != 1 {
		t.Fatalf("%d outputs: %v", n, err)
	}
	same(t, "outputs", rows(t, c, "SELECT session_id, raw->>'$.text' FROM t_raw WHERE type = 'tool-output'"), "[[0ed372ee-c69a-43d1-8623-3910158b59a4 all of it]]")
	same(t, "last time", rows(t, c, "SELECT max(epoch_ms(ts)) FROM t WHERE type LIKE 'message/%'"), fmt.Sprintf("[[%d]]", start+3000))
	same(t, "secrets", rows(t, c, "SELECT count(*) FROM t_raw WHERE contains(raw, 'hidden') OR contains(raw, 'secret')"), "[[0]]")

	ctx := t.Context()
	if _, err := index.Update(ctx, c.StoreDir(), config.StateDir(), false); err != nil {
		t.Fatal(err)
	}
	r := index.NewReader(config.StateDir(), c.StoreDir())
	defer r.Close()
	gs, err := r.Metrics(ctx, store.Filter{}, [][]string{{"model", "effort"}, {"agent"}})
	if err != nil || len(gs[0]) != 1 {
		t.Fatal(gs, err)
	}
	g, all := gs[0][0], gs[1][0]
	same(t, "usage", fmt.Sprint(g.Keys, g.Calls, g.Input, g.Cached, g.Output, g.Recorded, all.Prompts, all.ToolCalls), "[gemini-4-neon high] 2 80 120 14 0.5 1 1")
	res, err := r.Report(ctx, "tools", nil, store.Filter{})
	if err != nil || len(res.Rows) != 1 {
		t.Fatal(res, err)
	}
	same(t, "tools", fmt.Sprint(res.Rows[0][:3], res.Rows[0][4]), "[Shell 2 1] 2")
	found, err := r.Search(ctx, "needle", store.Filter{}, index.Options{Tools: true, Limit: 5, Snippet: 10})
	if err != nil || len(found.Rows) != 1 {
		t.Errorf("search: %v, %v", found, err)
	}
}
