package index

import (
	"context"
	"database/sql"
	"fmt"
	"hash/fnv"
	"strings"

	"github.com/happytoolin/agentlog/internal/store"
	"github.com/happytoolin/agentlog/internal/trace"
)

// addFiles indexes store files, each in a transaction of its own.
func (w *writer) addFiles(ctx context.Context, root string, files []file, readers int) error {
	duck, err := sql.Open("duckdb", "")
	if err != nil {
		return err
	}
	defer duck.Close()
	duck.SetMaxOpenConns(readers + 1) // and one that looks up the row groups
	for _, q := range append(store.Limits(store.IndexLimits), "SET preserve_insertion_order=false") {
		if _, err := duck.Exec(q); err != nil {
			return err
		}
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	parts := readFiles(ctx, duck, root, files, readers)
	next, more := <-parts
	for i, f := range files {
		// A file without rows has no parts, but it is indexed too.
		err := w.addFile(f, func(add func(*stored) error) error {
			for ; more && next.file == i; next, more = <-parts {
				for es := range next.events {
					for j := range es {
						if err := add(&es[j]); err != nil {
							return err
						}
					}
				}
				if next.err != nil {
					return next.err
				}
			}
			return ctx.Err()
		})
		if err != nil {
			return fmt.Errorf("%s: %w", f.rel, err)
		}
	}
	return nil
}

// quotaHour is how much of a limit was used at most in an hour.
type quotaHour struct {
	fact
	sid, ts int64
}

// addFile indexes the events of one store file, which read hands to its argument.
func (w *writer) addFile(f file, read func(add func(*stored) error) error) error {
	tx := w.tx
	res, err := tx.Exec("INSERT INTO files(path, size, mtime) VALUES(?,?,?)", f.rel, f.size, f.mtime)
	if err != nil {
		return err
	}
	fid, _ := res.LastInsertId()
	var stmtErr error
	prepare := func(q string) *sql.Stmt {
		s, err := tx.Prepare(q)
		if stmtErr == nil {
			stmtErr = err
		}
		return s
	}
	findText := prepare("SELECT id FROM bodies WHERE hash = ?")
	// Most texts are new, so insert first. A lookup in a transaction costs much more: it
	// starts a goroutine.
	insText := prepare("INSERT INTO bodies(hash, block, at, len) VALUES(?, ?, ?, ?) ON CONFLICT(hash) DO NOTHING")
	insFTS := prepare("INSERT INTO fts(rowid, body) VALUES(?, ?)")
	insDoc := prepare("INSERT INTO docs(file, text_id, kind, sid, ts, role, tool, src, line, sub, model) VALUES(?,?,?,?,?,?,?,?,?,?,?)")
	insTitle := prepare("INSERT INTO titles(file, sid, title, prio, ts) VALUES(?,?,?,?,?)")
	insPlace := prepare("INSERT INTO places VALUES(?,?,?,?,?,?)")
	insLink := prepare("INSERT INTO links(file, sid, parent_agent, parent) VALUES(?,?,?,?)")
	insUsage := prepare(`INSERT INTO usage(file, sid, ts, src, line, sub, used, size, call, running, model, input, cached, output,
		written, written1, reasoning, searches, fetches, recorded, effort, fast, request) VALUES(?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,?,nullif(?, ''),?,nullif(?, 0))`)
	insFact := prepare("INSERT INTO facts(file, sid, ts, kind, key, name, ok, a, b, c, note) VALUES(?,?,?,?,?,nullif(?, ''),nullif(?, -1),nullif(?, -1),nullif(?, -1),?,nullif(?, ''))")
	w.blocks.ins = prepare("INSERT INTO blocks(id, data) VALUES(?, ?)")
	if stmtErr != nil {
		return stmtErr
	}
	// textID stores a text unless the index has it already.
	textID := func(it *item) (int64, error) {
		if id, ok := w.texts[it.hash]; ok {
			return id, nil
		}
		res, err := insText.Exec(it.hash, w.blocks.next, len(w.blocks.buf), len(it.body))
		if err != nil {
			return 0, err
		}
		var id int64
		if n, err := res.RowsAffected(); err != nil {
			return 0, err
		} else if n == 0 {
			if err := findText.QueryRow(it.hash).Scan(&id); err != nil {
				return 0, err
			}
		} else {
			id, _ = res.LastInsertId()
			w.blocks.add(it.body)
			if err := w.blocks.flush(false); err != nil {
				return 0, err
			}
			if _, err := insFTS.Exec(id, it.body); err != nil {
				return 0, err
			}
			w.nTexts++
		}
		if len(w.texts) >= maxTextCache {
			// The UNIQUE(hash) lookup finds older texts; the cache only saves lookups.
			clear(w.texts)
		}
		w.texts[it.hash] = id
		return id, nil
	}
	linked := map[string]bool{}
	quota := map[int64]quotaHour{}
	places := map[int64]place{}
	err = read(func(e *stored) error {
		sid, err := w.sid(tx, sessionKey{e.agent, e.machine, e.session})
		if err != nil {
			return err
		}
		w.touched[sid] = true
		for i := range e.facts {
			f := &e.facts[i]
			if f.kind == factQuota { // every model call repeats it: keep the most of each hour
				k := hashText(fmt.Sprint(e.machine, "|", f.name, "|", f.b, "|", e.ts/3_600_000))
				if q, ok := quota[k]; !ok || f.a > q.a {
					f.key = k
					quota[k] = quotaHour{*f, sid, e.ts}
				}
				continue
			}
			if _, err := insFact.Exec(fid, sid, e.ts, int(f.kind), f.key, f.name, f.ok, f.a, f.b, f.c, f.note); err != nil {
				return err
			}
		}
		if e.plain {
			return nil
		}
		if e.cwd != "" || e.branch != "" {
			pl := places[sid]
			if e.cwd != "" && e.ts >= pl.cwdTS {
				pl.cwd, pl.cwdTS = e.cwd, e.ts
			}
			if e.branch != "" && e.ts >= pl.branchTS {
				pl.branch, pl.branchTS = e.branch, e.ts
			}
			places[sid] = pl
		}
		if e.agent == "cursor" { // …/<parent>/subagents/<session>.jsonl
			if dir, _, ok := strings.Cut(e.source, "/subagents/"); ok {
				e.parent.String = dir[strings.LastIndexByte(dir, '/')+1:]
			}
		}
		if p, a := e.parent.String, e.parentAgent.String; p != "" && p != e.session && a != "" {
			if link := fmt.Sprint(sid, "|", a, "|", p); !linked[link] {
				linked[link] = true
				if _, err := insLink.Exec(fid, sid, a, p); err != nil {
					return err
				}
			}
		}
		srcID, err := w.src(tx, e.source)
		if err != nil {
			return err
		}
		modelID, err := w.model(tx, e.model)
		if err != nil {
			return err
		}
		if e.used > 0 || e.input+e.cached+e.output > 0 {
			input := e.input
			if e.agent == "codex" || e.agent == "zcode" || e.agent == "cursor" {
				input = max(0, input-e.cached) // their input counts the cached part too
			}
			if e.call.String == "" {
				e.call.String = fmt.Sprint(e.source, "#", e.line)
			}
			h := fnv.New64a()
			h.Write([]byte(e.agent + "|" + e.call.String))
			if _, err := insUsage.Exec(fid, sid, e.ts, srcID, e.line, e.sub, e.used, e.size, int64(h.Sum64()), e.typ == "event_msg/token_count" || e.typ == "cursor/run",
				modelID, input, e.cached, e.output, min(input, e.written), e.written1, e.reasoning, e.searches, e.fetches, e.recorded, e.effort, e.fast, e.request); err != nil {
				return err
			}
		}
		if prio, ok := trace.TitleTypes[e.typ]; ok {
			if t := strings.TrimSpace(e.title.String); t != "" {
				if _, err := insTitle.Exec(fid, sid, cutBytes(t, 300), prio, e.ts); err != nil {
					return err
				}
			}
			return nil
		}
		for i := range e.items {
			it := &e.items[i]
			tid, err := textID(it)
			if err != nil {
				return err
			}
			if _, err := insDoc.Exec(fid, tid, it.kind, sid, e.ts, it.role, it.tool, srcID, e.line, e.sub, modelID); err != nil {
				return err
			}
			w.nDocs++
		}
		return nil
	})
	if err != nil {
		return err
	}
	for _, q := range quota {
		if _, err := insFact.Exec(fid, q.sid, q.ts, int(q.kind), q.key, q.name, q.ok, q.a, q.b, q.c, q.note); err != nil {
			return err
		}
	}
	for sid, p := range places {
		if _, err := insPlace.Exec(fid, sid, p.cwd, p.cwdTS, p.branch, p.branchTS); err != nil {
			return err
		}
	}
	return w.blocks.flush(true)
}
