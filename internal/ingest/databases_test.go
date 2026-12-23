package ingest

import (
	"context"
	"database/sql"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/spa5k/agentlog/internal/config"
	"github.com/spa5k/agentlog/internal/deletions"
	"github.com/spa5k/agentlog/internal/index"
	"github.com/spa5k/agentlog/internal/store"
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
	p, err := r.Read(context.Background(), "opencode", "m", "ses_1", "", 0, 50, true)
	if err != nil {
		t.Fatal(err)
	}
	got := p.Info.Title + ":"
	for _, m := range p.Messages {
		got += " " + m.Kind
	}
	same(t, "conversation", got, "Old: message message message tool tool message summary")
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
