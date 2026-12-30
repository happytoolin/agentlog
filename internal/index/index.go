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
	"errors"
	"fmt"
	"hash/fnv"
	"io/fs"
	"os"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	_ "github.com/duckdb/duckdb-go/v2"
	_ "modernc.org/sqlite"

	"github.com/happytoolin/agentlog/internal/store"
	"github.com/happytoolin/agentlog/internal/trace"
)

// version changes when the indexed content changes; an index with another version is rebuilt.
const version = "19" // 16: facts, and what else a model call used

const schema = `
CREATE TABLE IF NOT EXISTS meta(k TEXT PRIMARY KEY, v TEXT);
CREATE TABLE IF NOT EXISTS files(id INTEGER PRIMARY KEY, path TEXT UNIQUE NOT NULL, size INTEGER, mtime INTEGER);
-- A text is len bytes of a block, from at on. See blocks.go.
CREATE TABLE IF NOT EXISTS bodies(id INTEGER PRIMARY KEY, hash INTEGER UNIQUE NOT NULL, block INTEGER NOT NULL, at INTEGER NOT NULL, len INTEGER NOT NULL);
CREATE TABLE IF NOT EXISTS blocks(id INTEGER PRIMARY KEY, data BLOB NOT NULL);
CREATE VIEW IF NOT EXISTS texts AS SELECT id, piece((SELECT data FROM blocks WHERE blocks.id = bodies.block), at, len) AS body FROM bodies;
CREATE VIRTUAL TABLE IF NOT EXISTS fts USING fts5(body, content='texts', content_rowid='id',
	tokenize="unicode61 remove_diacritics 2");
CREATE TABLE IF NOT EXISTS ses(id INTEGER PRIMARY KEY, agent TEXT NOT NULL, machine TEXT NOT NULL, session TEXT NOT NULL,
	sub INTEGER DEFAULT 0, cwd TEXT, branch TEXT, started INTEGER, ended INTEGER, events INTEGER, title TEXT, first_prompt TEXT,
	model INTEGER, exact INTEGER NOT NULL DEFAULT 0,
	UNIQUE(agent, machine, session));
CREATE TABLE IF NOT EXISTS srcs(id INTEGER PRIMARY KEY, path TEXT UNIQUE NOT NULL);
CREATE TABLE IF NOT EXISTS docs(id INTEGER PRIMARY KEY, file INTEGER NOT NULL, text_id INTEGER NOT NULL,
	kind INTEGER NOT NULL, sid INTEGER NOT NULL, ts INTEGER, role TEXT, tool TEXT, src INTEGER, line INTEGER, sub INTEGER NOT NULL DEFAULT 0,
	model INTEGER);
CREATE TABLE IF NOT EXISTS titles(file INTEGER NOT NULL, sid INTEGER NOT NULL, title TEXT, prio INTEGER, ts INTEGER);
-- The last folder and branch of a session in each file, and when it was there.
CREATE TABLE IF NOT EXISTS places(file INTEGER NOT NULL, sid INTEGER NOT NULL, cwd TEXT, cwd_ts INTEGER, branch TEXT, branch_ts INTEGER);
CREATE TABLE IF NOT EXISTS links(file INTEGER NOT NULL, sid INTEGER NOT NULL, parent_agent TEXT NOT NULL, parent TEXT NOT NULL);
CREATE TABLE IF NOT EXISTS models(id INTEGER PRIMARY KEY, name TEXT UNIQUE NOT NULL);
-- Model calls. used is how many tokens the context held afterwards (0 if the line does not say),
-- size is the size of the context if the agent says so. call identifies the call, because agents
-- write one call on several lines and copy lines into other sessions. running marks rows that
-- come from the running totals of Codex, or the runs of Cursor: they count only before ses.exact, the time of the first
-- exact one of the session, because Codex began to write those in the middle of some sessions. For
-- Cursor, exact is the time of the last request that the account lists: only later runs count.
CREATE TABLE IF NOT EXISTS usage(file INTEGER NOT NULL, sid INTEGER NOT NULL, ts INTEGER, src INTEGER, line INTEGER,
	sub INTEGER NOT NULL, used INTEGER NOT NULL, size INTEGER, call INTEGER, running INTEGER NOT NULL DEFAULT 0,
	model INTEGER, input INTEGER NOT NULL DEFAULT 0, cached INTEGER NOT NULL DEFAULT 0, output INTEGER NOT NULL DEFAULT 0,
	written INTEGER NOT NULL DEFAULT 0, written1 INTEGER NOT NULL DEFAULT 0, reasoning INTEGER NOT NULL DEFAULT 0, searches INTEGER NOT NULL DEFAULT 0, fetches INTEGER NOT NULL DEFAULT 0,
	recorded REAL NOT NULL DEFAULT 0, effort TEXT, fast INTEGER NOT NULL DEFAULT 0, request INTEGER);
-- What happened besides messages. See facts.go for the kinds and what a, b and c are.
CREATE TABLE IF NOT EXISTS facts(id INTEGER PRIMARY KEY, file INTEGER NOT NULL, sid INTEGER NOT NULL, ts INTEGER, kind INTEGER NOT NULL, key INTEGER NOT NULL,
	name TEXT, ok INTEGER, a INTEGER, b INTEGER, c INTEGER, note TEXT);
`

// indexes are made after the tables are filled when the index is built, which is faster and
// packs them tightly.
const indexes = `
CREATE INDEX IF NOT EXISTS ses_session ON ses(session);
CREATE INDEX IF NOT EXISTS ses_ended ON ses(ended);
CREATE INDEX IF NOT EXISTS docs_text ON docs(text_id);
CREATE INDEX IF NOT EXISTS docs_sid ON docs(sid, ts, src, line);
CREATE INDEX IF NOT EXISTS docs_file ON docs(file);
CREATE INDEX IF NOT EXISTS titles_sid ON titles(sid);
CREATE INDEX IF NOT EXISTS titles_file ON titles(file);
CREATE INDEX IF NOT EXISTS places_sid ON places(sid);
CREATE INDEX IF NOT EXISTS places_file ON places(file);
CREATE INDEX IF NOT EXISTS links_sid ON links(sid);
CREATE INDEX IF NOT EXISTS links_parent ON links(parent, parent_agent);
CREATE INDEX IF NOT EXISTS links_file ON links(file);
CREATE INDEX IF NOT EXISTS usage_sid ON usage(sid, ts, src, line);
CREATE INDEX IF NOT EXISTS usage_file ON usage(file);
CREATE INDEX IF NOT EXISTS usage_ts ON usage(ts);
CREATE INDEX IF NOT EXISTS facts_kind ON facts(kind, ts);
CREATE INDEX IF NOT EXISTS facts_sid ON facts(sid);
CREATE INDEX IF NOT EXISTS facts_file ON facts(file);
CREATE INDEX IF NOT EXISTS docs_ts ON docs(ts);
CREATE INDEX IF NOT EXISTS bodies_block ON bodies(block);
`

// Path is the index file inside the state folder.
func Path(stateDir string) string { return filepath.Join(stateDir, "index.db") }

// Ready reports whether there is an index. Each update is one transaction, so an index is always
// complete up to the time that it gives in its results.
func Ready(stateDir string) bool {
	_, err := os.Stat(Path(stateDir))
	return err == nil
}

// How a database is opened.
type mode int

const (
	forReading mode = iota
	forUpdate
	forBuild // of a new file that is thrown away when anything goes wrong
)

func open(path string, m mode) (*sql.DB, error) {
	dsn := "file:" + filepath.ToSlash(path) + "?_pragma=busy_timeout(10000)"
	// secure_delete overwrites deleted text, so text of replaced files does not linger.
	switch m {
	case forReading:
		// The default cache is 2 MB, so most reads were system calls. Mapped pages are shared
		// by all processes that read the index, such as an MCP server per agent session.
		dsn += "&mode=ro&_pragma=cache_size(-16000)"
		if runtime.GOOS != "windows" { // there a mapped file cannot be replaced
			dsn += "&_pragma=mmap_size(2147418112)" // the most that SQLite takes
		}
	case forUpdate:
		dsn += "&_pragma=journal_mode(WAL)&_pragma=synchronous(NORMAL)&_pragma=cache_size(-100000)&_pragma=secure_delete(ON)"
	case forBuild:
		dsn += "&_pragma=journal_mode(OFF)&_pragma=synchronous(OFF)&_pragma=cache_size(-200000)&_pragma=secure_delete(ON)"
	}
	db, err := sql.Open("sqlite", dsn)
	if err != nil {
		return nil, err
	}
	db.SetMaxOpenConns(1)
	if m == forReading {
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
	st, err := update(ctx, root, stateDir, rebuild, readers)
	if err != nil && readers > 1 && strings.Contains(err.Error(), "Out of Memory Error") {
		return update(ctx, root, stateDir, rebuild, 1) // which large lines meet in memory is chance
	}
	return st, err
}

func update(ctx context.Context, root, stateDir string, rebuild bool, readers int) (*Stats, error) {
	start := time.Now()
	st := &Stats{}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, err
	}
	p := Path(stateDir)
	if !rebuild && Ready(stateDir) {
		if db, err := open(p, forUpdate); err == nil {
			var v string
			db.QueryRow("SELECT v FROM meta WHERE k='version'").Scan(&v)
			db.Close()
			if v != version {
				rebuild = true
			}
		}
	}
	final := p
	removeDB(p + ".new") // what a killed run left
	if rebuild || !Ready(stateDir) {
		// Build a fresh index next to the old one and swap it in at the end, so readers keep
		// a complete index while the new one is built.
		p += ".new"
		st.Rebuilt = true
	}
	m := forUpdate
	if st.Rebuilt {
		m = forBuild
	}
	db, err := open(p, m)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	tx, err := db.Begin()
	if err != nil {
		return nil, err
	}
	defer tx.Rollback()
	setup := []string{schema, indexes}
	if st.Rebuilt {
		setup = []string{schema, bulkFTS}
	}
	for _, q := range setup {
		if _, err := tx.Exec(q); err != nil {
			return nil, fmt.Errorf("index schema: %w", err)
		}
	}
	if _, err := tx.Exec("INSERT OR REPLACE INTO meta VALUES('version', ?)", version); err != nil {
		return nil, err
	}

	have := map[string]file{}
	ids := map[string]int64{}
	rows, err := tx.Query("SELECT id, path, size, mtime FROM files")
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
	if err := touchedBy(tx, drop, touched); err != nil {
		return nil, err
	}
	if err := dropFiles(tx, drop); err != nil {
		return nil, err
	}
	st.Removed = len(drop)

	w := &writer{tx: tx, texts: map[int64]int64{}, sids: map[sessionKey]int64{}, srcs: map[string]int64{}, models: map[string]int64{},
		touched: touched}
	if len(add) > 0 {
		if w.blocks, err = newBlockWriter(tx); err != nil {
			return nil, err
		}
		if err := w.addFiles(ctx, root, add, readers); err != nil {
			return nil, err
		}
		st.Docs, st.Texts = w.nDocs, w.nTexts
		st.Added = len(add)
	}
	if st.Rebuilt {
		if _, err := tx.Exec(indexes); err != nil {
			return nil, fmt.Errorf("index schema: %w", err)
		}
	}
	twice, err := dropCursorTranscripts(tx)
	if err != nil {
		return nil, err
	}
	if st.Removed > 0 || twice {
		if err := dropTexts(tx); err != nil {
			return nil, err
		}
		if _, err := tx.Exec(`DELETE FROM srcs WHERE id NOT IN (SELECT src FROM docs WHERE src IS NOT NULL UNION SELECT src FROM usage WHERE src IS NOT NULL)`); err != nil {
			return nil, err
		}
	}
	if err := w.refreshSessions(); err != nil {
		return nil, err
	}
	if st.Rebuilt {
		if _, err := tx.Exec(finishFTS); err != nil {
			return nil, fmt.Errorf("index full text: %w", err)
		}
	}
	if _, err := tx.Exec("INSERT OR REPLACE INTO meta VALUES('updated', ?)", time.Now().UTC().Format(time.RFC3339)); err != nil {
		return nil, err
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	if st.Removed+st.Added > 0 || st.Rebuilt {
		db.Exec("PRAGMA wal_checkpoint(TRUNCATE)")
	}
	if st.Rebuilt {
		if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
			return nil, err
		}
		if err := db.Close(); err != nil {
			return nil, err
		}
		if err := syncFile(p); err != nil { // it was written without waiting for the disk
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

// Building writes the full text in large pieces and merges them once at the end, instead of
// again and again on the way. finishFTS sets the defaults again, because the file keeps them.
// With secure-delete, the words of a deleted text do not stay in the file.
const (
	bulkFTS = `INSERT INTO fts(fts, rank) VALUES('automerge', 0), ('crisismerge', 1999), ('hashsize', 67108864)`

	finishFTS = `INSERT INTO fts(fts) VALUES('optimize');
		INSERT INTO fts(fts, rank) VALUES('automerge', 4), ('crisismerge', 16), ('hashsize', 1048576), ('secure-delete', 1)`
)

func syncFile(p string) error {
	f, err := os.OpenFile(p, os.O_RDWR, 0)
	if err != nil {
		return err
	}
	err = f.Sync()
	if e := f.Close(); err == nil {
		err = e
	}
	return err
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

func touchedBy(db *sql.Tx, files []int64, out map[int64]bool) error {
	for _, id := range files {
		rows, err := db.Query(`SELECT DISTINCT sid FROM docs WHERE file = ? UNION SELECT DISTINCT sid FROM titles WHERE file = ?
			UNION SELECT DISTINCT sid FROM links WHERE file = ? UNION SELECT DISTINCT sid FROM places WHERE file = ?
			UNION SELECT DISTINCT sid FROM usage WHERE file = ? UNION SELECT DISTINCT sid FROM facts WHERE file = ?`, id, id, id, id, id, id)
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

// dropFiles removes what came from these files, except their texts: files that replace them
// often hold the same ones. dropTexts removes the rest later.
func dropFiles(tx *sql.Tx, ids []int64) error {
	for _, id := range ids {
		for _, q := range []string{"DELETE FROM docs WHERE file=?", "DELETE FROM titles WHERE file=?", "DELETE FROM links WHERE file=?", "DELETE FROM places WHERE file=?", "DELETE FROM usage WHERE file=?", "DELETE FROM facts WHERE file=?", "DELETE FROM files WHERE id=?"} {
			if _, err := tx.Exec(q, id); err != nil {
				return err
			}
		}
	}
	return nil
}

type sessionKey struct{ agent, machine, session string }

// maxTextCache bounds the text-hash cache of one update (about 40 bytes per entry).
const maxTextCache = 500_000

// place is the latest folder and branch of a session in one store file. Each has its own time,
// because the rows of a store file are not in the order of time.
type place struct {
	cwd, branch     string
	cwdTS, branchTS int64
}

type writer struct {
	tx            *sql.Tx
	texts         map[int64]int64 // text hash -> id
	sids          map[sessionKey]int64
	srcs          map[string]int64
	models        map[string]int64
	touched       map[int64]bool
	blocks        *blockWriter
	nDocs, nTexts int
}

var titleList = func() string {
	var q []string
	for t := range trace.TitleTypes {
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

// dropCursorTranscripts removes the messages of transcripts of Cursor from sessions whose database
// is stored: that has the same messages, with their times and the results of tools.
func dropCursorTranscripts(tx *sql.Tx) (bool, error) {
	res, err := tx.Exec(`DELETE FROM docs WHERE src IN (SELECT id FROM srcs WHERE path LIKE '.cursor/%/agent-transcripts/%')
		AND sid IN (SELECT sid FROM docs WHERE src IN (SELECT id FROM srcs WHERE path LIKE '.cursor/%/store.db'))`)
	if err != nil {
		return false, err
	}
	n, err := res.RowsAffected()
	return n > 0, err
}

// refreshSessions recomputes the summary columns of every session this update touched and
// drops sessions that have nothing left. After that the update is finished. Of values with the
// same time, or none, the one from the last file counts, whenever that file was indexed.
func (w *writer) refreshSessions() error {
	tx := w.tx
	upd, err := tx.Prepare(`UPDATE ses SET
		started = (SELECT min(ts) FROM docs WHERE sid = ?1 AND ts > 0),
		ended = (SELECT max(ts) FROM docs WHERE sid = ?1),
		events = (SELECT count(*) FROM docs WHERE sid = ?1 AND kind IN (1, 2)
			AND sub <= (SELECT min(sub) FROM docs WHERE sid = ?1)),
		sub = coalesce((SELECT min(sub) FROM docs WHERE sid = ?1), 0),
		model = (SELECT model FROM docs WHERE sid = ?1 AND model IS NOT NULL ORDER BY sub, ts DESC, src DESC, line DESC LIMIT 1),
		exact = coalesce((SELECT CASE ses.agent WHEN 'cursor' THEN max(ts) ELSE min(ts) END FROM usage WHERE sid = ?1 AND running = 0 AND output > 0), 0),
		title = (SELECT title FROM titles t JOIN files f ON f.id = t.file WHERE sid = ?1 ORDER BY prio DESC, ts DESC, path DESC, t.rowid DESC LIMIT 1),
		cwd = (SELECT cwd FROM places p JOIN files f ON f.id = p.file WHERE sid = ?1 AND cwd <> '' ORDER BY cwd_ts DESC, path DESC LIMIT 1),
		branch = (SELECT branch FROM places p JOIN files f ON f.id = p.file WHERE sid = ?1 AND branch <> '' ORDER BY branch_ts DESC, path DESC LIMIT 1),
		first_prompt = (SELECT substr(x.body, 1, 400) FROM docs d JOIN texts x ON x.id = d.text_id
			WHERE d.sid = ?1 AND d.kind = 1 AND d.role = 'user' ORDER BY d.sub, d.ts, d.src, d.line LIMIT 1)
		WHERE id = ?1`)
	if err != nil {
		return err
	}
	for sid := range w.touched {
		if _, err := upd.Exec(sid); err != nil {
			return fmt.Errorf("sessions: %w", err)
		}
	}
	_, err = tx.Exec(`DELETE FROM ses WHERE NOT EXISTS (SELECT 1 FROM docs WHERE docs.sid = ses.id)
		AND NOT EXISTS (SELECT 1 FROM titles WHERE titles.sid = ses.id)
		AND NOT EXISTS (SELECT 1 FROM links WHERE links.sid = ses.id)
		AND NOT EXISTS (SELECT 1 FROM places WHERE places.sid = ses.id)
		AND NOT EXISTS (SELECT 1 FROM usage WHERE usage.sid = ses.id)
		AND NOT EXISTS (SELECT 1 FROM facts WHERE facts.sid = ses.id)`)
	return err
}

// hashText identifies a text.
func hashText(s string) int64 {
	h := fnv.New64a()
	h.Write([]byte(s))
	return int64(h.Sum64())
}

var ErrNotReady = errors.New("no search index yet: run `agentlog sync` or `agentlog index`")
