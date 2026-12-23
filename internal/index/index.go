// Package index keeps a local full-text index (SQLite FTS5) over the Parquet store.
//
// The index is derived data: each machine builds its own from the store, it is never synced,
// and it can be deleted and rebuilt at any time. It holds the conversation text of each
// event (boilerplate removed), compaction summaries, and the first part of tool calls and
// output. Identical texts are stored and indexed once; docs point every event at its text.
package index

import (
	"context"
	"database/sql"
	"fmt"
	"hash/fnv"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	_ "github.com/duckdb/duckdb-go/v2"
	_ "modernc.org/sqlite"

	"github.com/happytoolin/agentlog/internal/extract"
	"github.com/happytoolin/agentlog/internal/store"
	"github.com/tidwall/gjson"
)

// version changes when the indexed content changes; an index with another version is rebuilt.
const version = "10" // 10: thinking and tool calls apart from the messages that hold them

const schema = `
CREATE TABLE IF NOT EXISTS meta(k TEXT PRIMARY KEY, v TEXT);
CREATE TABLE IF NOT EXISTS files(id INTEGER PRIMARY KEY, path TEXT UNIQUE NOT NULL, size INTEGER, mtime INTEGER);
CREATE TABLE IF NOT EXISTS texts(id INTEGER PRIMARY KEY, hash INTEGER UNIQUE NOT NULL, body TEXT NOT NULL);
CREATE VIRTUAL TABLE IF NOT EXISTS fts USING fts5(body, content='texts', content_rowid='id',
	tokenize="unicode61 remove_diacritics 2");
CREATE TABLE IF NOT EXISTS ses(id INTEGER PRIMARY KEY, agent TEXT NOT NULL, machine TEXT NOT NULL, session TEXT NOT NULL,
	sub INTEGER DEFAULT 0, cwd TEXT, branch TEXT, started INTEGER, ended INTEGER, events INTEGER, title TEXT, first_prompt TEXT,
	model INTEGER, exact INTEGER NOT NULL DEFAULT 0,
	UNIQUE(agent, machine, session));
CREATE INDEX IF NOT EXISTS ses_session ON ses(session);
CREATE INDEX IF NOT EXISTS ses_ended ON ses(ended);
CREATE TABLE IF NOT EXISTS srcs(id INTEGER PRIMARY KEY, path TEXT UNIQUE NOT NULL);
CREATE TABLE IF NOT EXISTS docs(id INTEGER PRIMARY KEY, file INTEGER NOT NULL, text_id INTEGER NOT NULL,
	kind INTEGER NOT NULL, sid INTEGER NOT NULL, ts INTEGER, role TEXT, tool TEXT, src INTEGER, line INTEGER, sub INTEGER NOT NULL DEFAULT 0,
	model INTEGER);
CREATE INDEX IF NOT EXISTS docs_text ON docs(text_id);
CREATE INDEX IF NOT EXISTS docs_sid ON docs(sid, ts, src, line);
CREATE INDEX IF NOT EXISTS docs_file ON docs(file);
CREATE TABLE IF NOT EXISTS titles(file INTEGER NOT NULL, sid INTEGER NOT NULL, title TEXT, prio INTEGER, ts INTEGER);
CREATE INDEX IF NOT EXISTS titles_sid ON titles(sid);
CREATE INDEX IF NOT EXISTS titles_file ON titles(file);
CREATE TABLE IF NOT EXISTS links(file INTEGER NOT NULL, sid INTEGER NOT NULL, parent_agent TEXT NOT NULL, parent TEXT NOT NULL);
CREATE INDEX IF NOT EXISTS links_sid ON links(sid);
CREATE INDEX IF NOT EXISTS links_parent ON links(parent, parent_agent);
CREATE INDEX IF NOT EXISTS links_file ON links(file);
CREATE TABLE IF NOT EXISTS models(id INTEGER PRIMARY KEY, name TEXT UNIQUE NOT NULL);
-- Model calls. used is how many tokens the context held afterwards (0 if the line does not say),
-- size is the size of the context if the agent says so. call identifies the call, because agents
-- write one call on several lines and copy lines into other sessions. running marks rows that
-- come from the running totals of Codex: they count only in sessions without exact ones.
CREATE TABLE IF NOT EXISTS usage(file INTEGER NOT NULL, sid INTEGER NOT NULL, ts INTEGER, src INTEGER, line INTEGER,
	sub INTEGER NOT NULL, used INTEGER NOT NULL, size INTEGER, call INTEGER, running INTEGER NOT NULL DEFAULT 0,
	model INTEGER, input INTEGER NOT NULL DEFAULT 0, cached INTEGER NOT NULL DEFAULT 0, output INTEGER NOT NULL DEFAULT 0);
CREATE INDEX IF NOT EXISTS usage_sid ON usage(sid, ts, src, line);
CREATE INDEX IF NOT EXISTS usage_file ON usage(file);
CREATE INDEX IF NOT EXISTS usage_ts ON usage(ts);
CREATE INDEX IF NOT EXISTS docs_ts ON docs(ts);
`

// Path is the index file inside the state folder.
func Path(stateDir string) string { return filepath.Join(stateDir, "index.db") }

// Exists reports whether an index has been built.
func Exists(stateDir string) bool {
	_, err := os.Stat(Path(stateDir))
	return err == nil
}

func open(path string, readOnly bool) (*sql.DB, error) {
	dsn := "file:" + filepath.ToSlash(path) + "?_pragma=busy_timeout(10000)"
	if readOnly {
		dsn += "&mode=ro"
	} else {
		// secure_delete overwrites deleted text, so text of replaced files does not linger.
		dsn += "&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=cache_size(-100000)&_pragma=secure_delete(ON)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if readOnly {
		db.SetMaxOpenConns(4) // a slow search must not hold up other reads
	}
	return db, nil
}

// Stats describes one Update.
type Stats struct {
	Added, Removed, Docs, Texts int
	Took                        time.Duration
	Rebuilt                     bool
}

type file struct {
	rel         string
	size, mtime int64
}

func storeFiles(root string) ([]file, error) {
	var out []file
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if d.IsDir() {
			if p != root && strings.HasPrefix(d.Name(), ".") {
				return filepath.SkipDir
			}
			return nil
		}
		if !strings.HasSuffix(p, ".parquet") {
			return nil
		}
		fi, err := d.Info()
		if err != nil {
			return err
		}
		rel, _ := filepath.Rel(root, p)
		out = append(out, file{filepath.ToSlash(rel), fi.Size(), fi.ModTime().Unix()})
		return nil
	})
	if os.IsNotExist(err) && len(out) == 0 {
		if _, rootErr := os.Stat(root); os.IsNotExist(rootErr) {
			return nil, nil
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].rel < out[j].rel })
	return out, err
}

// Update brings the index in line with the store: it indexes new Parquet files and drops
// the docs of files that were removed or replaced (for example by compaction).
func Update(ctx context.Context, root, stateDir string, rebuild bool) (*Stats, error) {
	start := time.Now()
	st := &Stats{}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, err
	}
	p := Path(stateDir)
	if !rebuild && Exists(stateDir) {
		if db, err := open(p, false); err == nil {
			var v string
			db.QueryRow("SELECT v FROM meta WHERE k='version'").Scan(&v)
			db.Close()
			if v != version {
				rebuild = true
			}
		}
	}
	final := p
	if rebuild || !Exists(stateDir) {
		// Build a fresh index next to the old one and swap it in at the end, so readers keep
		// a complete index while the new one is built.
		p += ".new"
		removeDB(p)
		st.Rebuilt = true
	}
	db, err := open(p, false)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	if _, err := db.Exec(schema); err != nil {
		return nil, fmt.Errorf("index schema: %w", err)
	}
	if _, err := db.Exec("INSERT OR REPLACE INTO meta VALUES('version', ?)", version); err != nil {
		return nil, err
	}

	have := map[string]file{}
	ids := map[string]int64{}
	rows, err := db.Query("SELECT id, path, size, mtime FROM files")
	if err != nil {
		return nil, err
	}
	for rows.Next() {
		var f file
		var id int64
		if err := rows.Scan(&id, &f.rel, &f.size, &f.mtime); err != nil {
			rows.Close()
			return nil, err
		}
		have[f.rel], ids[f.rel] = f, id
	}
	rows.Close()
	if err := rows.Err(); err != nil {
		return nil, err
	}

	disk, err := storeFiles(root)
	if err != nil {
		return nil, err
	}
	onDisk := map[string]bool{}
	var add []file
	for _, f := range disk {
		onDisk[f.rel] = true
		if h, ok := have[f.rel]; !ok || h.size != f.size || h.mtime != f.mtime {
			add = append(add, f)
		}
	}
	var drop []int64
	for rel, id := range ids {
		if !onDisk[rel] || containsFile(add, rel) {
			drop = append(drop, id)
		}
	}
	touched := map[int64]bool{}
	if err := touchedBy(db, drop, touched); err != nil {
		return nil, err
	}
	if err := dropFiles(db, drop); err != nil {
		return nil, err
	}
	st.Removed = len(drop)

	w := &writer{db: db, texts: map[int64]int64{}, sids: map[sessionKey]int64{}, srcs: map[string]int64{}, models: map[string]int64{},
		place: map[int64]place{}, touched: touched}
	if len(add) > 0 {
		duck, err := sql.Open("duckdb", "")
		if err != nil {
			return nil, err
		}
		defer duck.Close()
		duck.SetMaxOpenConns(1)
		// Indexing runs in the background job: keep its memory and CPU use modest.
		for _, q := range append(store.Limits(store.IndexLimits), "SET preserve_insertion_order=false") {
			if _, err := duck.Exec(q); err != nil {
				return nil, err
			}
		}
		// One file at a time: raw lines can be large and DuckDB holds a whole row group.
		for _, f := range add {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			if err := w.addFile(ctx, duck, root, f); err != nil {
				return nil, fmt.Errorf("%s: %w", f.rel, err)
			}
		}
		st.Docs, st.Texts = w.nDocs, w.nTexts
		st.Added = len(add)
	}
	if st.Removed > 0 {
		if err := dropOrphans(db); err != nil {
			return nil, err
		}
	}
	if err := w.refreshSessions(); err != nil {
		return nil, err
	}
	if st.Rebuilt {
		db.Exec("INSERT INTO fts(fts) VALUES('optimize')")
	}
	if _, err := db.Exec("INSERT OR REPLACE INTO meta VALUES('updated', ?)", time.Now().UTC().Format(time.RFC3339)); err != nil {
		return nil, err
	}
	if st.Removed+st.Added > 0 || st.Rebuilt {
		db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	}
	if st.Rebuilt {
		if err := db.Close(); err != nil {
			return nil, err
		}
		removeDB(final)
		if err := os.Rename(p, final); err != nil {
			return nil, err
		}
		removeDB(p)
	}
	// The index holds trace text: keep it private like the store.
	for _, s := range []string{"", "-wal", "-shm"} {
		os.Chmod(final+s, 0o600)
	}
	st.Took = time.Since(start)
	return st, nil
}

func removeDB(p string) {
	for _, s := range []string{"", "-wal", "-shm"} {
		os.Remove(p + s)
	}
}

func containsFile(add []file, rel string) bool {
	i := sort.Search(len(add), func(i int) bool { return add[i].rel >= rel })
	return i < len(add) && add[i].rel == rel
}

func touchedBy(db *sql.DB, files []int64, out map[int64]bool) error {
	for _, id := range files {
		rows, err := db.Query(`SELECT DISTINCT sid FROM docs WHERE file = ? UNION SELECT DISTINCT sid FROM titles WHERE file = ?
			UNION SELECT DISTINCT sid FROM links WHERE file = ?`, id, id, id)
		if err != nil {
			return err
		}
		for rows.Next() {
			var sid int64
			rows.Scan(&sid)
			out[sid] = true
		}
		rows.Close()
	}
	return nil
}

func dropFiles(db *sql.DB, ids []int64) error {
	if len(ids) == 0 {
		return nil
	}
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	for _, id := range ids {
		for _, q := range []string{"DELETE FROM docs WHERE file=?", "DELETE FROM titles WHERE file=?", "DELETE FROM links WHERE file=?", "DELETE FROM usage WHERE file=?", "DELETE FROM files WHERE id=?"} {
			if _, err := tx.Exec(q, id); err != nil {
				return err
			}
		}
	}
	return tx.Commit()
}

// dropOrphans removes texts that no doc points to any more.
func dropOrphans(db *sql.DB) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	if _, err := tx.Exec(`INSERT INTO fts(fts, rowid, body) SELECT 'delete', id, body FROM texts
		WHERE NOT EXISTS (SELECT 1 FROM docs WHERE docs.text_id = texts.id)`); err != nil {
		return err
	}
	if _, err := tx.Exec(`DELETE FROM texts WHERE NOT EXISTS (SELECT 1 FROM docs WHERE docs.text_id = texts.id)`); err != nil {
		return err
	}
	return tx.Commit()
}

type sessionKey struct{ agent, machine, session string }

// maxTextCache bounds the text-hash cache of one update (about 40 bytes per entry).
const maxTextCache = 500_000

// place is the latest folder and branch seen for a session during this update.
type place struct {
	ts          int64
	cwd, branch string
}

type writer struct {
	db            *sql.DB
	texts         map[int64]int64 // text hash -> id
	sids          map[sessionKey]int64
	srcs          map[string]int64
	models        map[string]int64
	place         map[int64]place
	touched       map[int64]bool
	nDocs, nTexts int
}

var titleList = func() string {
	var q []string
	for t := range titleTypes {
		q = append(q, store.Quote(t))
	}
	sort.Strings(q)
	return strings.Join(q, ", ")
}()

func (w *writer) sid(tx *sql.Tx, k sessionKey) (int64, error) {
	if id, ok := w.sids[k]; ok {
		return id, nil
	}
	var id int64
	err := tx.QueryRow("SELECT id FROM ses WHERE agent=? AND machine=? AND session=?", k.agent, k.machine, k.session).Scan(&id)
	if err == sql.ErrNoRows {
		res, err := tx.Exec("INSERT INTO ses(agent, machine, session) VALUES(?,?,?)", k.agent, k.machine, k.session)
		if err != nil {
			return 0, err
		}
		id, _ = res.LastInsertId()
	} else if err != nil {
		return 0, err
	}
	w.sids[k] = id
	return id, nil
}

func (w *writer) src(tx *sql.Tx, path string) (int64, error) {
	return nameID(tx, w.srcs, "srcs", "path", path)
}

// model is the id of a model name, or nil when the agent did not record one.
func (w *writer) model(tx *sql.Tx, name string) (any, error) {
	if name == "" || name == "<synthetic>" { // Claude Code's own notices
		return nil, nil
	}
	return nameID(tx, w.models, "models", "name", name)
}

func nameID(tx *sql.Tx, known map[string]int64, table, col, name string) (int64, error) {
	if id, ok := known[name]; ok {
		return id, nil
	}
	var id int64
	err := tx.QueryRow("SELECT id FROM "+table+" WHERE "+col+"=?", name).Scan(&id)
	if err == sql.ErrNoRows {
		res, err := tx.Exec("INSERT INTO "+table+"("+col+") VALUES(?)", name)
		if err != nil {
			return 0, err
		}
		id, _ = res.LastInsertId()
	} else if err != nil {
		return 0, err
	}
	known[name] = id
	return id, nil
}

func (w *writer) addFile(ctx context.Context, duck *sql.DB, root string, f file) error {
	tx, err := w.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	res, err := tx.Exec("INSERT INTO files(path, size, mtime) VALUES(?,?,?)", f.rel, f.size, f.mtime)
	if err != nil {
		return err
	}
	fid, _ := res.LastInsertId()
	abs := filepath.ToSlash(filepath.Join(root, filepath.FromSlash(f.rel)))
	// Some stored lines are not valid JSON (cut off or damaged transcripts): a condition that
	// reads raw must sit inside a CASE on type, because DuckDB evaluates both sides of an AND.
	q := fmt.Sprintf(`SELECT agent, machine, coalesce(session_id, ''), coalesce(is_subagent, false),
		coalesce(epoch_ms(ts), 0), coalesce(type, ''), coalesce(role, ''), coalesce(tool, ''), coalesce(cwd, ''),
		coalesce(git_branch, ''), coalesce(text, ''), coalesce(source, ''), coalesce(line_no, 0),
		CASE WHEN agent = 'claude' AND type = 'user' THEN contains(raw, '"type":"tool_result"') ELSE false END,
		CASE WHEN agent = 'claude' AND type = 'user' THEN contains(raw, '"isCompactSummary":true') ELSE false END,
		CASE WHEN type IN (%[2]s) THEN coalesce(raw->>'$.customTitle', raw->>'$.aiTitle', raw->>'$.agentName',
			raw->>'$.name', raw->>'$.payload.thread_name', raw->>'$.title') END,
		CASE WHEN agent = 'claude' AND type IN ('user', 'assistant') THEN (raw->'$.message.content')::VARCHAR
			WHEN agent = 'codex' AND type = 'response_item/message' THEN (raw->'$.payload.content')::VARCHAR
			WHEN agent = 'codex' AND type = 'response_item/reasoning' THEN to_json([raw->'$.payload.summary', raw->'$.payload.content'])::VARCHAR
			WHEN agent IN ('pi', 'cursor', 'droid') AND type = 'message' AND role = 'assistant' THEN (raw->'$.message.content')::VARCHAR
			WHEN agent = 'pi' AND type = 'compaction' THEN (raw->'$.summary')::VARCHAR END,
		CASE WHEN type IN ('t3/thread', 'orca/worker') THEN CASE raw->>'$.relationship' WHEN 'subagent' THEN raw->>'$.parent.agent' END ELSE agent END,
		CASE type WHEN 't3/thread' THEN raw->>'$.parent.session' WHEN 'orca/worker' THEN raw->>'$.parent.session'
			WHEN 'db/session' THEN raw->>'$.parent_id'
			WHEN 'session_meta' THEN CASE raw->>'$.payload.id' WHEN session_id THEN raw->>'$.payload.parent_thread_id' END END,
		coalesce(model, ''),
		coalesce(CASE WHEN type = 'event_msg/token_count' THEN TRY_CAST(raw->>'$.payload.info.last_token_usage.total_tokens' AS BIGINT)
			WHEN input_tokens IS NULL OR agent = 'codex' THEN 0
			ELSE coalesce(TRY_CAST(raw->>'$.message.usage.totalTokens' AS BIGINT), TRY_CAST(raw->>'$.data.tokens.total' AS BIGINT),
				input_tokens + coalesce(output_tokens, 0) + coalesce(cache_read_tokens, 0)
				+ coalesce(TRY_CAST(raw->>'$.message.usage.cache_creation_input_tokens' AS BIGINT), TRY_CAST(raw->>'$.data.tokens.cache.write' AS BIGINT), 0)) END, 0),
		CASE WHEN type = 'event_msg/token_count' THEN TRY_CAST(raw->>'$.payload.info.model_context_window' AS BIGINT) END,
		CASE WHEN type = 'event_msg/token_count' THEN (raw->'$.payload.info.total_token_usage')::VARCHAR
			WHEN input_tokens IS NULL THEN NULL
			WHEN agent = 'claude' THEN raw->>'$.message.id'
			WHEN agent = 'codex' THEN raw->>'$.payload.response_id'
			WHEN agent = 'pi' THEN ts::VARCHAR || (raw->>'$.id')
			ELSE raw->>'$.id' END,
		coalesce(CASE WHEN type = 'event_msg/token_count' THEN TRY_CAST(raw->>'$.payload.info.last_token_usage.input_tokens' AS BIGINT)
			ELSE input_tokens + CASE agent WHEN 'claude' THEN coalesce(TRY_CAST(raw->>'$.message.usage.cache_creation_input_tokens' AS BIGINT), 0)
				WHEN 'pi' THEN coalesce(TRY_CAST(raw->>'$.message.usage.cacheWrite' AS BIGINT), 0) ELSE 0 END END, 0),
		coalesce(CASE WHEN type = 'event_msg/token_count' THEN TRY_CAST(raw->>'$.payload.info.last_token_usage.cached_input_tokens' AS BIGINT) ELSE cache_read_tokens END, 0),
		coalesce(CASE WHEN type = 'event_msg/token_count' THEN TRY_CAST(raw->>'$.payload.info.last_token_usage.output_tokens' AS BIGINT)
			WHEN agent = 'opencode' THEN output_tokens + coalesce(TRY_CAST(raw->>'$.data.tokens.reasoning' AS BIGINT), 0) ELSE output_tokens END, 0)
		FROM read_parquet(%[1]s, hive_partitioning = true, union_by_name = true)
		WHERE text IS NOT NULL OR input_tokens IS NOT NULL OR type IN (%[2]s, 'session_meta', 'event_msg/token_count')`, store.Quote(abs), titleList)
	rows, err := duck.QueryContext(ctx, q)
	if err != nil {
		return fmt.Errorf("read store file: %w", err)
	}
	defer rows.Close()

	findText, err := tx.Prepare("SELECT id FROM texts WHERE hash = ?")
	if err != nil {
		return err
	}
	insText, err := tx.Prepare("INSERT INTO texts(hash, body) VALUES(?, ?)")
	if err != nil {
		return err
	}
	insFTS, err := tx.Prepare("INSERT INTO fts(rowid, body) VALUES(?, ?)")
	if err != nil {
		return err
	}
	insDoc, err := tx.Prepare(`INSERT INTO docs(file, text_id, kind, sid, ts, role, tool, src, line, sub, model) VALUES(?,?,?,?,?,?,?,?,?,?,?)`)
	if err != nil {
		return err
	}
	insTitle, err := tx.Prepare("INSERT INTO titles(file, sid, title, prio, ts) VALUES(?,?,?,?,?)")
	if err != nil {
		return err
	}
	insLink, err := tx.Prepare("INSERT INTO links(file, sid, parent_agent, parent) VALUES(?,?,?,?)")
	if err != nil {
		return err
	}
	insUsage, err := tx.Prepare("INSERT INTO usage(file, sid, ts, src, line, sub, used, size, call, running, model, input, cached, output) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?)")
	if err != nil {
		return err
	}
	linked := map[string]bool{}
	for rows.Next() {
		var agent, machine, session, typ, role, tool, cwd, branch, text, source, model string
		var sub, toolResult, compact bool
		var ts, line, used, input, cached, output int64
		var size sql.NullInt64
		var title, content, parentAgent, parent, call sql.NullString
		if err := rows.Scan(&agent, &machine, &session, &sub, &ts, &typ, &role, &tool, &cwd, &branch,
			&text, &source, &line, &toolResult, &compact, &title, &content, &parentAgent, &parent,
			&model, &used, &size, &call, &input, &cached, &output); err != nil {
			return err
		}
		type item struct {
			kind             int
			role, tool, text string
		}
		var items []item
		if content.Valid && role == "assistant" {
			// One line can hold thinking, an answer and tool calls: index each on its own.
			thinking, message, names, calls := extract.Split(gjson.Parse(content.String))
			items = append(items, item{KindMessage, RoleThinking, "", thinking}, item{KindMessage, role, "", message})
			for i, c := range calls {
				items = append(items, item{KindTool, role, names[i], c})
			}
		} else if content.Valid {
			// Claude and Codex messages: index only the content. Stored text can also hold
			// strings from message metadata (usage tiers, turn ids, phases).
			var parts []string
			extract.CollectText(gjson.Parse(content.String), &parts, 0)
			text = strings.Join(parts, "\n")
		}
		sid, err := w.sid(tx, sessionKey{agent, machine, session})
		if err != nil {
			return err
		}
		w.touched[sid] = true
		if pl := w.place[sid]; ts >= pl.ts || pl.cwd == "" {
			if cwd != "" {
				pl.cwd = cwd
			}
			if branch != "" {
				pl.branch = branch
			}
			pl.ts = max(pl.ts, ts)
			w.place[sid] = pl
		}
		if agent == "cursor" { // …/<parent>/subagents/<session>.jsonl
			if dir, _, ok := strings.Cut(source, "/subagents/"); ok {
				parent.String = dir[strings.LastIndexByte(dir, '/')+1:]
			}
		}
		link := fmt.Sprint(sid, "|", parentAgent.String, "|", parent.String)
		if parent.String != "" && parent.String != session && parentAgent.String != "" && !linked[link] {
			linked[link] = true
			if _, err := insLink.Exec(fid, sid, parentAgent.String, parent.String); err != nil {
				return err
			}
		}
		srcID, err := w.src(tx, source)
		if err != nil {
			return err
		}
		modelID, err := w.model(tx, model)
		if err != nil {
			return err
		}
		if used > 0 || input+cached+output > 0 {
			if agent == "codex" || agent == "zcode" {
				input = max(0, input-cached) // their input counts the cached part too
			}
			if call.String == "" {
				call.String = fmt.Sprint(source, "#", line)
			}
			h := fnv.New64a()
			h.Write([]byte(agent + "|" + call.String))
			if _, err := insUsage.Exec(fid, sid, ts, srcID, line, sub, used, size, int64(h.Sum64()), typ == "event_msg/token_count",
				modelID, input, cached, output); err != nil {
				return err
			}
		}
		if prio, ok := titleTypes[typ]; ok {
			if t := strings.TrimSpace(title.String); t != "" {
				if _, err := insTitle.Exec(fid, sid, cutBytes(t, 300), prio, ts); err != nil {
					return err
				}
			}
			continue
		}
		kind := classify(row{agent: agent, typ: typ, role: role, tool: tool, text: text, toolResult: toolResult, compactSummary: compact})
		if kind == 0 {
			continue
		}
		if items == nil {
			if strings.HasSuffix(typ, "/reasoning") {
				role = RoleThinking
			}
			items = []item{{kind, role, tool, text}}
		}
		for _, it := range items {
			b := body(it.kind, it.text)
			if b == "" {
				continue
			}
			h := hashText(b)
			tid, ok := w.texts[h]
			if !ok {
				err := findText.QueryRow(h).Scan(&tid)
				if err == sql.ErrNoRows {
					res, err := insText.Exec(h, b)
					if err != nil {
						return err
					}
					tid, _ = res.LastInsertId()
					if _, err := insFTS.Exec(tid, b); err != nil {
						return err
					}
					w.nTexts++
				} else if err != nil {
					return err
				}
				if len(w.texts) >= maxTextCache {
					// The UNIQUE(hash) lookup finds older texts; the cache only saves lookups.
					clear(w.texts)
				}
				w.texts[h] = tid
			}
			if _, err := insDoc.Exec(fid, tid, it.kind, sid, ts, it.role, it.tool, srcID, line, sub, modelID); err != nil {
				return err
			}
			w.nDocs++
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return tx.Commit()
}

// refreshSessions recomputes the summary columns of every session this update touched and
// drops sessions that have nothing left.
func (w *writer) refreshSessions() error {
	if len(w.touched) == 0 {
		return nil
	}
	tx, err := w.db.Begin()
	if err != nil {
		return err
	}
	defer tx.Rollback()
	upd, err := tx.Prepare(`UPDATE ses SET
		started = (SELECT min(ts) FROM docs WHERE sid = ?1 AND ts > 0),
		ended = (SELECT max(ts) FROM docs WHERE sid = ?1),
		events = (SELECT count(*) FROM docs WHERE sid = ?1 AND kind IN (1, 2)
			AND sub <= (SELECT min(sub) FROM docs WHERE sid = ?1)),
		sub = coalesce((SELECT min(sub) FROM docs WHERE sid = ?1), 0),
		model = (SELECT model FROM docs WHERE sid = ?1 AND model IS NOT NULL ORDER BY sub, ts DESC, src DESC, line DESC LIMIT 1),
		exact = EXISTS (SELECT 1 FROM usage WHERE sid = ?1 AND running = 0 AND output > 0),
		title = (SELECT title FROM titles WHERE sid = ?1 ORDER BY prio DESC, ts DESC, rowid DESC LIMIT 1),
		first_prompt = (SELECT substr(x.body, 1, 400) FROM docs d JOIN texts x ON x.id = d.text_id
			WHERE d.sid = ?1 AND d.kind = 1 AND d.role = 'user' ORDER BY d.sub, d.ts, d.src, d.line LIMIT 1)
		WHERE id = ?1`)
	if err != nil {
		return err
	}
	setPlace, err := tx.Prepare(`UPDATE ses SET cwd = coalesce(nullif(?, ''), cwd), branch = coalesce(nullif(?, ''), branch) WHERE id = ?`)
	if err != nil {
		return err
	}
	for sid := range w.touched {
		if _, err := upd.Exec(sid); err != nil {
			return fmt.Errorf("sessions: %w", err)
		}
		if pl, ok := w.place[sid]; ok {
			if _, err := setPlace.Exec(pl.cwd, pl.branch, sid); err != nil {
				return err
			}
		}
	}
	if _, err := tx.Exec(`DELETE FROM ses WHERE NOT EXISTS (SELECT 1 FROM docs WHERE docs.sid = ses.id)
		AND NOT EXISTS (SELECT 1 FROM titles WHERE titles.sid = ses.id)
		AND NOT EXISTS (SELECT 1 FROM links WHERE links.sid = ses.id)
		AND NOT EXISTS (SELECT 1 FROM usage WHERE usage.sid = ses.id)`); err != nil {
		return err
	}
	return tx.Commit()
}

// hashText identifies a text by its words, so whitespace-only differences share one entry.
func hashText(s string) int64 {
	h := fnv.New64a()
	for i, f := range strings.Fields(s) {
		if i > 0 {
			h.Write([]byte{' '})
		}
		h.Write([]byte(f))
	}
	return int64(h.Sum64())
}

// A failed or interrupted writer must not leave an apparently current index.
func MarkDirty(dir string) error { return os.WriteFile(filepath.Join(dir, "index.dirty"), nil, 0600) }
func MarkReady(dir string) error {
	err := os.Remove(filepath.Join(dir, "index.dirty"))
	if os.IsNotExist(err) {
		return nil
	}
	return err
}
func Ready(dir string) bool {
	_, err := os.Stat(filepath.Join(dir, "index.dirty"))
	return os.IsNotExist(err) && Exists(dir)
}
