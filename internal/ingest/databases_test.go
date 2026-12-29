package ingest

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/base64"
	"fmt"
	"image"
	"image/png"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/happytoolin/agentlog/internal/config"
	"github.com/happytoolin/agentlog/internal/deletions"
	"github.com/happytoolin/agentlog/internal/index"
	"github.com/happytoolin/agentlog/internal/slim"
	"github.com/happytoolin/agentlog/internal/sources"
	"github.com/happytoolin/agentlog/internal/store"
)

func database(t *testing.T, home, rel string, stmts ...string) {
	t.Helper()
	p := filepath.Join(home, filepath.FromSlash(rel))
	os.MkdirAll(filepath.Dir(p), 0o755)
	db, err := sql.Open("sqlite", "file:"+filepath.ToSlash(p))
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	for _, q := range stmts {
		if _, err := db.Exec(q); err != nil {
			t.Fatalf("%v\n%s", err, q)
		}
	}
}

func setup(t *testing.T, srcs ...string) (string, *config.Config) {
	d := t.TempDir()
	home := filepath.Join(d, "home")
	os.MkdirAll(home, 0o755)
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("AGENTLOG_STATE", filepath.Join(d, "state"))
	return home, &config.Config{Machine: "m", Store: filepath.Join(d, "store"), Sources: srcs}
}

func read(t *testing.T, c *config.Config, want int64) {
	t.Helper()
	n, err := Databases(c)
	if err != nil {
		t.Fatal(err)
	}
	if n != want {
		t.Fatalf("%d new rows, want %d", n, want)
	}
}

func rows(t *testing.T, c *config.Config, q string) string {
	t.Helper()
	s, err := store.Open(c.StoreDir())
	if err != nil {
		t.Fatal(err)
	}
	defer s.Close()
	r, err := s.Select(context.Background(), q, 100, 1000)
	if err != nil {
		t.Fatal(err)
	}
	return fmt.Sprint(r.Rows)
}

func same(t *testing.T, what, got, want string) {
	t.Helper()
	if got != want {
		t.Errorf("%s:\n got %s\nwant %s", what, got, want)
	}
}

// rewriteRaw changes the JSON formatting of the stored messages and parts.
func rewriteRaw(c *config.Config) (int, error) {
	db, err := sql.Open("duckdb", "")
	if err != nil {
		return 0, err
	}
	defer db.Close()
	files, _ := filepath.Glob(filepath.Join(c.StoreDir(), "agent=*", "machine=*", "month=*", "*.parquet"))
	for _, f := range files {
		q := store.Quote(f)
		if _, err := db.Exec(`CREATE OR REPLACE TABLE x AS SELECT * REPLACE (CASE WHEN type = 'db/session' THEN raw ELSE ' ' || raw END AS raw)
			FROM read_parquet(` + q + `, hive_partitioning=false); COPY x TO ` + q + ` (FORMAT parquet)`); err != nil {
			return 0, err
		}
	}
	return len(files), nil
}

const first = `CREATE TABLE session(id text, parent_id text, directory text, title text, version text, time_created int, time_updated int);
	CREATE TABLE message(id text, session_id text, time_created int, time_updated int, data text);
	CREATE TABLE part(id text, message_id text, session_id text, time_created int, time_updated int, data text);`

func TestZCode(t *testing.T) {
	home, c := setup(t, "zcode")
	const rel = ".zcode/cli/db/db.sqlite"
	database(t, home, rel, first, fmt.Sprintf(`INSERT INTO session VALUES
		('sess_1', NULL, '/w', 'Fix it', '1', 1783000000000, 1783000005000), ('sess_2', 'sess_1', '/w', 'Helper', '1', 1783000001000, 1783000005000),
		('sess_busy', NULL, '/w', 'Busy', '1', 1783000001000, %d)`, time.Now().UnixMilli()),
		`INSERT INTO message VALUES ('m1','sess_1',1783000001000,0,'{"role":"user"}'),
		('m2','sess_1',1783000002000,0,'{"role":"assistant","modelId":"glm","tokens":{"input":5,"output":7}}'), ('m3','sess_busy',1783000002000,0,'{"role":"user"}')`,
		`INSERT INTO part VALUES ('p1','m1','sess_1',1783000001000,0,'{"type":"text","text":"please fix"}'),
		('p2','m2','sess_1',1783000002000,0,'{"type":"tool","tool":"Bash","state":{"input":{"command":"ls"},"output":"a.txt"}}')`)
	read(t, c, 6)
	read(t, c, 0)
	// The importer before Go wrote the same rows with other JSON formatting.
	if n, err := rewriteRaw(c); err != nil || n == 0 {
		t.Fatal(n, err)
	}
	read(t, c, 0)
	same(t, "rows", rows(t, c, "SELECT type, role, model, tool, text, is_subagent FROM t ORDER BY session_id, source, line_no"),
		"[[message user <nil> <nil> <nil> false] [message assistant glm <nil> <nil> false] [part/text user <nil> <nil> please fix false]"+
			" [part/tool assistant glm Bash ls\na.txt false] [db/session <nil> <nil> <nil> <nil> false] [db/session <nil> <nil> <nil> <nil> true]]")
	// The busy session is read once it is quiet, although only its row changes.
	database(t, home, rel, "UPDATE session SET time_updated = 1783000005000")
	read(t, c, 2)
}

// Nothing else says that sessions are not backed up any more.
func TestUnreadableDatabaseIsAnError(t *testing.T) {
	home, c := setup(t, "opencode")
	const rel = ".local/share/opencode/opencode.db"
	database(t, home, rel, "CREATE TABLE sessions_v9(id text)")
	if _, err := Databases(c); err == nil {
		t.Error("no error for an unknown layout")
	}
	os.WriteFile(filepath.Join(home, rel), []byte(strings.Repeat("damaged ", 1000)), 0o600)
	for range 2 {
		if _, err := Databases(c); err == nil {
			t.Error("no error for a damaged database")
		}
	}
}

func TestOpenCode2(t *testing.T) {
	home, c := setup(t, "opencode")
	const rel = ".local/share/opencode/opencode.db"
	// Read with the first layout, then again after OpenCode moved the session.
	database(t, home, rel, first, `INSERT INTO session VALUES ('ses_1', NULL, '/w', 'Old', '1', 1783000000000, 1783000005000)`,
		`INSERT INTO message VALUES ('msg_1','ses_1',1783000001000,0,'{"role":"user"}')`,
		`INSERT INTO part VALUES ('p1','msg_1','ses_1',1783000001000,0,'{"type":"text","text":"old question"}')`)
	read(t, c, 3)
	database(t, home, rel, `DROP TABLE session; DROP TABLE message; DROP TABLE part`,
		`CREATE TABLE session_v2(id text, parent_id text, directory text, title text, version text, time_created int, time_updated int)`,
		`CREATE TABLE session_message(id text, session_id text, type text, seq int, time_created int, time_updated int, data text)`,
		`CREATE TABLE session_part(message_id text, session_id text, ordinal int, type text, call_id text, time_created int, time_updated int, data text)`,
		`INSERT INTO session_v2 VALUES ('ses_1', NULL, '/w', 'Old', '2', 1783000000000, 1783000009000)`,
		`INSERT INTO session_message VALUES ('msg_1','ses_1','user',0,1783000001000,0,'{"text":"old question"}'),
		('msg_2','ses_1','user',1,1783000006000,0,'{"text":"new question"}'),
		('msg_3','ses_1','assistant',2,1783000007000,0,'{"content":[],"model":{"id":"glm-5","providerID":"zai"},"tokens":{"input":3,"output":4,"cache":{"read":1}}}'),
		('msg_4','ses_1','assistant',3,1783000008000,0,'{"content":[{"type":"text","text":"inline answer"}],"model":{"id":"glm-5"}}'),
		('msg_5','ses_1','shell',4,1783000008000,0,'{"command":"pwd","output":"/w"}'),
		('msg_6','ses_1','compaction',5,1783000008500,0,'{"status":"completed","summary":"what happened"}'),
		('msg_7','ses_1','idle',6,1783000009000,0,'{"outcome":"succeeded"}')`,
		`INSERT INTO session_part VALUES ('msg_3','ses_1',0,'reasoning',NULL,1783000007000,0,'{"type":"reasoning","text":"hmm"}'),
		('msg_3','ses_1',1,'tool','c1',1783000007100,0,'{"type":"tool","id":"c1","name":"read","state":{"status":"completed","input":{"path":"a.go"},"content":[{"type":"text","text":"package a"}]}}')`)
	read(t, c, 10)
	read(t, c, 0)
	same(t, "rows", rows(t, c, "SELECT type, role, model, tool, text FROM t WHERE text IS NOT NULL ORDER BY ts, source, line_no"),
		"[[part/text user <nil> <nil> old question] [message/user user <nil> <nil> new question] [part/reasoning assistant glm-5 <nil> hmm]"+
			" [part/tool assistant glm-5 read a.go\npackage a] [part/text assistant glm-5 <nil> inline answer] [message/shell tool <nil> shell pwd\n/w]"+
			" [message/compaction assistant <nil> <nil> what happened]]")
	if _, err := index.Update(context.Background(), c.StoreDir(), config.StateDir(), false); err != nil {
		t.Fatal(err)
	}
	r := index.NewReader(config.StateDir(), c.StoreDir())
	defer r.Close()
	p, err := r.Read(context.Background(), "opencode", "m", "ses_1", "", 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	got := p.Info.Title + ":"
	for _, m := range p.Messages {
		got += " " + m.Kind
		if m.Tools != nil {
			got += fmt.Sprintf("+%d", m.Tools.Events)
		}
	}
	same(t, "conversation", got, "Old: message message message+2 message summary")
}

func TestT3Links(t *testing.T) {
	home, c := setup(t, "t3")
	const p = "orchestration_v2_projection_"
	const rel = ".t3/userdata/statev2.sqlite"
	th := func(id, title, parent, kind string) string {
		return fmt.Sprintf(`INSERT INTO %sthreads VALUES ('%s','%s','{"worktreePath":"/w","branch":"b","lineage":{"parentThreadId":%s,"relationshipToParent":%s,"rootThreadId":"top"}}')`, p, id, title, parent, kind)
	}
	pt := func(id, thread, driver, native string, at int) string {
		return fmt.Sprintf(`INSERT INTO %sprovider_threads VALUES ('%s','%s','%s',%d,'{"nativeThreadRef":{"nativeId":"%s"}}')`, p, id, thread, driver, at, native)
	}
	database(t, home, rel,
		`CREATE TABLE `+p+`threads(thread_id text, title text, payload_json text)`,
		`CREATE TABLE `+p+`provider_threads(provider_thread_id text, thread_id text, driver text, updated_at int, payload_json text)`,
		`CREATE TABLE `+p+`subagents(child_thread_id text, run_id text, started_at int)`,
		`CREATE TABLE `+p+`runs(run_id text, provider_thread_id text)`,
		th("top", "Main", "null", "null"), pt("pt1", "top", "claudeAgent", "claude-old", 1), pt("pt2", "top", "claudeAgent", "claude-new", 2),
		th("kid", "Cursor helper", `"top"`, `"subagent"`), pt("pt3", "kid", "cursor", "agent-cur-1", 3),
		`INSERT INTO `+p+`runs VALUES ('r1','pt1')`, `INSERT INTO `+p+`subagents VALUES ('kid','r1',1)`,
		// A helper of a subagent inside Claude, which has a thread but no session.
		th("inner", "Inner", `"top"`, `"subagent"`), th("deep", "Deep", `"inner"`, `"subagent"`),
		pt("pt4", "deep", "pi", "/h/.pi/agent/sessions/x/2026-11-17T09-55-08-060Z_pi-1.jsonl", 4),
		th("fork", "Fork", `"top"`, `"fork"`), pt("pt5", "fork", "claudeAgent", "claude-fork", 5))
	read(t, c, 5)
	read(t, c, 0)
	same(t, "links", rows(t, c, `SELECT agent, session_id, raw->>'$.relationship', raw->>'$.parent.session' FROM t_raw ORDER BY session_id`),
		"[[claude claude-fork fork claude-new] [claude claude-new <nil> <nil>] [claude claude-old <nil> <nil>]"+
			" [cursor cur-1 subagent claude-old] [pi pi-1 subagent claude-new]]")
	database(t, home, rel, `UPDATE `+p+`threads SET title = 'Renamed' WHERE thread_id = 'kid'`)
	read(t, c, 1)
	ctx := context.Background()
	if _, err := index.Update(ctx, c.StoreDir(), config.StateDir(), false); err != nil {
		t.Fatal(err)
	}
	r := index.NewReader(config.StateDir(), c.StoreDir())
	defer r.Close()
	got, err := r.Descendants(ctx, []deletions.Key{{Agent: "claude", Session: "claude-old"}, {Agent: "claude", Session: "claude-new"}})
	if err != nil {
		t.Fatal(err)
	}
	same(t, "descendants (not the fork)", fmt.Sprint(len(got)), "2")
}

// A finished run of T3 Code is stored once, with its time in the queue; one that still runs is not stored.
func TestT3Runs(t *testing.T) {
	home, c := setup(t, "t3")
	const p = "orchestration_v2_projection_"
	run := func(id, status, completed string) string {
		return fmt.Sprintf(`INSERT INTO %sruns VALUES ('%s','top','pt1','%s','2026-03-04T10:00:00Z',%s,'{"startedAt":"2026-03-04T10:00:05Z"}')`, p, id, status, completed)
	}
	database(t, home, ".t3/userdata/statev2.sqlite",
		`CREATE TABLE `+p+`threads(thread_id text, title text, payload_json text)`,
		`CREATE TABLE `+p+`provider_threads(provider_thread_id text, thread_id text, driver text, updated_at int, payload_json text)`,
		`CREATE TABLE `+p+`subagents(child_thread_id text, run_id text, started_at int)`,
		`CREATE TABLE `+p+`runs(run_id text, thread_id text, provider_thread_id text, status text, requested_at text, completed_at text, payload_json text)`,
		`INSERT INTO `+p+`threads VALUES ('top','Main','{"lineage":{}}')`,
		`INSERT INTO `+p+`provider_threads VALUES ('pt1','top','claudeAgent',1,'{"nativeThreadRef":{"nativeId":"ses"}}')`,
		run("r1", "completed", "'2026-03-04T10:01:05Z'"), run("r2", "failed", "'2026-03-04T10:02:05Z'"), run("r3", "running", "NULL"))
	read(t, c, 3) // the thread and two runs
	read(t, c, 0)
	ctx := context.Background()
	if _, err := index.Update(ctx, c.StoreDir(), config.StateDir(), false); err != nil {
		t.Fatal(err)
	}
	r := index.NewReader(config.StateDir(), c.StoreDir())
	defer r.Close()
	res, err := r.Report(ctx, "runs", nil, store.Filter{})
	if err != nil || len(res.Rows) != 1 {
		t.Fatal(res, err)
	}
	got := map[string]any{}
	for i, name := range res.Columns {
		got[name] = res.Rows[0][i]
	}
	same(t, "runs", fmt.Sprint([]any{got["agent"], got["completed"], got["failed"], got["queued_median_s"]}), "[claude 1 1 5]")
}

// Claude Code's long tool results are stored once, in the session of their folder, and not while
// a command can still be writing them.
func TestToolOutputs(t *testing.T) {
	home, c := setup(t, "claude")
	dir := filepath.Join(home, ".claude/projects/p/ses/tool-results")
	os.MkdirAll(dir, 0o755)
	old := time.Now().Add(-time.Hour)
	for name, data := range map[string]string{"a.txt": "one <two>\n", "b.bin": "\xff\x00", "new.txt": "now"} {
		os.WriteFile(filepath.Join(dir, name), []byte(data), 0o644)
		if name != "new.txt" {
			os.Chtimes(filepath.Join(dir, name), old, old)
		}
	}
	for _, want := range []int64{2, 0} {
		if n, err := ToolOutputs(c); err != nil || n != want {
			t.Fatalf("%d rows, want %d: %v", n, want, err)
		}
	}
	same(t, "outputs", rows(t, c, `SELECT agent, session_id, type, raw->>'$.file', raw->>'$.text', raw->>'$.data' FROM t_raw ORDER BY 4`),
		"[[claude ses tool-output a.txt one <two>\n <nil>] [claude ses tool-output b.bin <nil> /wA=]]")
}

// Orca's layout as of December 2026 (columns that agentlog does not read are left out).
func TestOrca(t *testing.T) {
	home, c := setup(t, "claude", "codex", "orca")
	orca, _ := sources.LiveByName("orca")
	base := filepath.Dir(orca.DB)
	ses := func(agent, id, path string) string {
		return fmt.Sprintf(`{"agent":"%s","connectionId":null,"providerSession":{"key":"session_id","id":"%s","transcriptPath":"%s","cwd":"/w"}}`, agent, id, path)
	}
	database(t, home, orca.DB,
		`CREATE TABLE runs(id text, objective text)`,
		`CREATE TABLE tasks(id text, task_title text, display_name text)`,
		`CREATE TABLE dispatch_contexts(id text, run_id text, task_id text, creator_dispatch_id text, creator_pane_key text)`,
		`CREATE TABLE worker_terminal_resources(id text, owner_dispatch_id text, pane_key text, resume_session text, created_at text)`,
		`INSERT INTO runs VALUES ('run1','Ship it')`,
		`INSERT INTO tasks VALUES ('t1','Build the API',NULL),('t2',NULL,'Write tests'),('t3','Docs',NULL)`,
		`INSERT INTO dispatch_contexts VALUES ('d1','run1','t1',NULL,'pane0'),('d2','run1','t2','d1','pane1'),('d3','run1','t3',NULL,'pane2'),('d4','run1','t3',NULL,NULL)`,
		`INSERT INTO worker_terminal_resources VALUES ('w1','d1','pane1','`+ses("claude", "other-id", "/x/claude-1.jsonl")+`','1'),
			('w2','d2','pane2','`+ses("codex", "codex-1", "/x/rollout-codex-1.jsonl")+`','2'),
			('w3','d3','pane3','`+ses("claude", "claude-2", "/x/claude-2.jsonl")+`','3'),
			('w4','d4','pane4','`+ses("grok", "g", "")+`','4')`)
	write := func(rel, text string) {
		p := filepath.Join(home, rel)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(p, []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	line := func(n int) string {
		return fmt.Sprintf(`{"type":"user","sessionId":"claude-1","message":{"role":"user","content":"line %d"}}`+"\n", n)
	}
	// The session was moved from the default home to an account, and went on there.
	write(".claude/projects/p/claude-1.jsonl", line(1)+line(2))
	write(base+"/claude-profiles/a1/home/projects/p/claude-1.jsonl", line(1)+line(2)+line(3))
	write(base+"/codex-accounts/a2/home/sessions/2026/rollout-codex-1.jsonl", `{"type":"session_meta","payload":{"id":"codex-1"}}`+"\n")
	write(base+"/codex-runtime-home/home/sessions/2026/rollout-codex-2.jsonl", `{"type":"session_meta","payload":{"id":"codex-2"}}`+"\n")
	// An account whose history is linked to the default home is not read twice.
	linked := filepath.Join(home, base, "claude-profiles/a3/home")
	if err := os.MkdirAll(linked, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(filepath.Join(home, ".claude/projects"), filepath.Join(linked, "projects")); err != nil {
		t.Skip(err)
	}
	roots, _ := Roots(c)
	if fs, _ := sources.Discover(roots, []string{"claude"}); len(fs) != 2 {
		t.Errorf("claude files: %v", fs)
	}
	if _, err := Run(c); err != nil {
		t.Fatal(err)
	}
	if _, err := Run(c); err != nil {
		t.Fatal(err)
	}
	same(t, "transcripts", rows(t, c, `SELECT session_id, count(*) FROM t GROUP BY 1 ORDER BY 1`), "[[claude-1 3] [codex-1 1] [codex-2 1]]")
	read(t, c, 3)
	read(t, c, 0)
	same(t, "links", rows(t, c, `SELECT agent, session_id, raw->>'$.title', raw->>'$.parent.session', raw->>'$.objective' FROM t_raw WHERE type = 'orca/worker' ORDER BY session_id`),
		"[[claude claude-1 Build the API <nil> Ship it] [claude claude-2 Docs codex-1 Ship it] [codex codex-1 Write tests claude-1 Ship it]]")
}

// An import finds new rows by comparing them with the stored ones. An image that is stored in its
// smaller form, or was stored before that was switched on, is not a new row.
func TestImagesAreImportedOnce(t *testing.T) {
	home, c := setup(t)
	m := image.NewNRGBA(image.Rect(0, 0, 200, 150))
	r := rand.New(rand.NewPCG(1, 1))
	for i := range m.Pix {
		if m.Pix[i] = uint8(100 + i%600/10 + r.IntN(8)); i%4 == 3 {
			m.Pix[i] = 255
		}
	}
	var b bytes.Buffer
	if err := png.Encode(&b, m); err != nil {
		t.Fatal(err)
	}
	database(t, home, ".local/share/goose/sessions/sessions.db", "CREATE TABLE messages(session_id text, role text, content_json text, created_timestamp int)",
		`INSERT INTO messages VALUES ('s1', 'user', '[{"type":"image","url":"data:image/png;base64,`+base64.StdEncoding.EncodeToString(b.Bytes())+`"}]', 1783000001)`,
		`INSERT INTO messages VALUES ('s1', 'user', '[{"type":"text","text":"hello"}]', 1783000002)`)
	step := func(what string, added int64, images string) {
		t.Helper()
		st, err := Import(c, []string{"goose"}, t.Logf)
		if err != nil {
			t.Fatal(err)
		}
		if st[0].Added != added {
			t.Errorf("%s: %d new rows, want %d", what, st[0].Added, added)
		}
		same(t, what, rows(t, c, "SELECT count(*), count(*) FILTER (contains(raw, 'iVBORw0KGgo')), count(*) FILTER (contains(raw, 'UklGR')) FROM t_raw"), images)
	}
	step("as it is", 2, "[[2 1 0]]")
	slim.Configure(slim.Options{Images: true})
	defer slim.Configure(slim.Options{})
	step("switched on", 0, "[[2 1 0]]")
	if _, err := store.Rewrite(store.OwnDirs(c.StoreDir(), c.Machine), false, t.Logf); err != nil {
		t.Fatal(err)
	}
	step("rewritten", 0, "[[2 0 1]]")
	slim.Configure(slim.Options{})
	step("switched off", 0, "[[2 0 1]]")
}
