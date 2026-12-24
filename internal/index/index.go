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
const version = "14" // 14: the folder and branch of a session per store file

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
-- come from the running totals of Codex: they count only in sessions without exact ones.
CREATE TABLE IF NOT EXISTS usage(file INTEGER NOT NULL, sid INTEGER NOT NULL, ts INTEGER, src INTEGER, line INTEGER,
	sub INTEGER NOT NULL, used INTEGER NOT NULL, size INTEGER, call INTEGER, running INTEGER NOT NULL DEFAULT 0,
	model INTEGER, input INTEGER NOT NULL DEFAULT 0, cached INTEGER NOT NULL DEFAULT 0, output INTEGER NOT NULL DEFAULT 0);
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
CREATE INDEX IF NOT EXISTS docs_ts ON docs(ts);
CREATE INDEX IF NOT EXISTS bodies_block ON bodies(block);
`

// Path is the index file inside the state folder.
func Path(stateDir string) string { return filepath.Join(stateDir, "index.db") }

// Exists reports whether an index has been built.
func Exists(stateDir string) bool {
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
	start := time.Now()
	st := &Stats{}
	if err := os.MkdirAll(stateDir, 0o700); err != nil {
		return nil, err
	}
	p := Path(stateDir)
	if !rebuild && Exists(stateDir) {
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
	if rebuild || !Exists(stateDir) {
		// Build a fresh index next to the old one and swap it in at the end, so readers keep
		// a complete index while the new one is built.
		p += ".new"
		removeDB(p)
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
	setup := []string{schema, indexes}
	if st.Rebuilt {
		setup = []string{schema, bulkFTS}
	}
	for _, q := range setup {
		if _, err := db.Exec(q); err != nil {
			return nil, fmt.Errorf("index schema: %w", err)
		}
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
	// An update that stopped halfway has removed or added files, but not refreshed the sessions
	// in them or removed their texts. Which these were is not known any more, so look at all.
	var unfinished bool
	if err := db.QueryRow("SELECT EXISTS (SELECT 1 FROM meta WHERE k = 'unfinished')").Scan(&unfinished); err != nil {
		return nil, err
	}
	if len(drop)+len(add) > 0 {
		if _, err := db.Exec("INSERT OR REPLACE INTO meta VALUES('unfinished', '1')"); err != nil {
			return nil, err
		}
	}
	if len(drop) > 0 && !st.Rebuilt {
		// Until their replacements are in, the events of these files are missing.
		if err := MarkDirty(stateDir); err != nil {
			return nil, err
		}
	}
	touched := map[int64]bool{}
	if unfinished {
		if err := allSessions(db, touched); err != nil {
			return nil, err
		}
	}
	if err := touchedBy(db, drop, touched); err != nil {
		return nil, err
	}
	if err := dropFiles(db, drop); err != nil {
		return nil, err
	}
	st.Removed = len(drop)

	w := &writer{db: db, texts: map[int64]int64{}, sids: map[sessionKey]int64{}, srcs: map[string]int64{}, models: map[string]int64{},
		touched: touched}
	if len(add) > 0 {
		if w.blocks, err = newBlockWriter(db); err != nil {
			return nil, err
		}
		if err := w.addFiles(ctx, root, add); err != nil {
			return nil, err
		}
		st.Docs, st.Texts = w.nDocs, w.nTexts
		st.Added = len(add)
	}
	if st.Rebuilt {
		if _, err := db.Exec(indexes); err != nil {
			return nil, fmt.Errorf("index schema: %w", err)
		}
	}
	if st.Removed > 0 || unfinished {
		if err := dropOrphans(db); err != nil {
			return nil, err
		}
	}
	if err := w.refreshSessions(); err != nil {
		return nil, err
	}
	if st.Rebuilt {
		if _, err := db.Exec(finishFTS); err != nil {
			return nil, fmt.Errorf("index full text: %w", err)
		}
	}
	if _, err := db.Exec("INSERT OR REPLACE INTO meta VALUES('updated', ?)", time.Now().UTC().Format(time.RFC3339)); err != nil {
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
	return st, MarkReady(stateDir)
}

// Building writes the full text in large pieces and merges them once at the end, instead of
// again and again on the way. finishFTS sets the defaults again, because the file keeps them.
const (
	bulkFTS = `INSERT INTO fts(fts, rank) VALUES('automerge', 0), ('crisismerge', 1999), ('hashsize', 67108864)`

	finishFTS = `INSERT INTO fts(fts) VALUES('optimize');
		INSERT INTO fts(fts, rank) VALUES('automerge', 4), ('crisismerge', 16), ('hashsize', 1048576)`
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

func touchedBy(db *sql.DB, files []int64, out map[int64]bool) error {
	for _, id := range files {
		rows, err := db.Query(`SELECT DISTINCT sid FROM docs WHERE file = ? UNION SELECT DISTINCT sid FROM titles WHERE file = ?
			UNION SELECT DISTINCT sid FROM links WHERE file = ? UNION SELECT DISTINCT sid FROM places WHERE file = ?
			UNION SELECT DISTINCT sid FROM usage WHERE file = ?`, id, id, id, id, id)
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

func allSessions(db *sql.DB, out map[int64]bool) error {
	rows, err := db.Query("SELECT id FROM ses")
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var sid int64
		if err := rows.Scan(&sid); err != nil {
			return err
		}
		out[sid] = true
	}
	return rows.Err()
}

// dropFiles removes what came from these files, except their texts: files that replace them
// often hold the same ones. dropOrphans removes the rest later.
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
		for _, q := range []string{"DELETE FROM docs WHERE file=?", "DELETE FROM titles WHERE file=?", "DELETE FROM links WHERE file=?", "DELETE FROM places WHERE file=?", "DELETE FROM usage WHERE file=?", "DELETE FROM files WHERE id=?"} {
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
	if err := dropTexts(tx); err != nil {
		return err
	}
	return tx.Commit()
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
	db            *sql.DB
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

// refreshSessions recomputes the summary columns of every session this update touched and
// drops sessions that have nothing left. After that the update is finished. Of values with the
// same time, or none, the one from the last file counts, whenever that file was indexed.
func (w *writer) refreshSessions() error {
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
	if _, err := tx.Exec(`DELETE FROM ses WHERE NOT EXISTS (SELECT 1 FROM docs WHERE docs.sid = ses.id)
		AND NOT EXISTS (SELECT 1 FROM titles WHERE titles.sid = ses.id)
		AND NOT EXISTS (SELECT 1 FROM links WHERE links.sid = ses.id)
		AND NOT EXISTS (SELECT 1 FROM places WHERE places.sid = ses.id)
		AND NOT EXISTS (SELECT 1 FROM usage WHERE usage.sid = ses.id)`); err != nil {
		return err
	}
	if _, err := tx.Exec("DELETE FROM meta WHERE k = 'unfinished'"); err != nil {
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

// ErrNotReady is returned while events are missing from the index or while it can hold text
// that the store no longer has.
var ErrNotReady = errors.New("the search index is not available: wait for the running sync, or run `agentlog sync`")

// MarkDirty makes the index unavailable until an Update is complete. A sync that only adds
// lines does not need it: the index is then complete up to the time it gives in its results.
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
