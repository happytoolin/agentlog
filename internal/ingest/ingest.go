// Package ingest turns new transcript lines into Parquet rows.
package ingest

import (
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"

	"github.com/happytoolin/agentlog/internal/config"
	"github.com/happytoolin/agentlog/internal/deletions"
	"github.com/happytoolin/agentlog/internal/extract"
	"github.com/happytoolin/agentlog/internal/redact"
	"github.com/happytoolin/agentlog/internal/sources"
	"github.com/happytoolin/agentlog/internal/state"
	"github.com/happytoolin/agentlog/internal/store"
	"github.com/happytoolin/agentlog/internal/trace"
	"github.com/tidwall/gjson"
)

// FlushBytes is the buffered size at which rows are written to Parquet.
var FlushBytes = 96 << 20

// Roots are this machine's home folder plus one root per subfolder of each root_dirs
// entry (stored as machine "<machine>.<subfolder>").
func Roots(c *config.Config) ([]sources.Root, []error) {
	var errs []error
	roots := []sources.Root{{Machine: c.Machine, Dir: config.Home()}}
	for _, rd := range c.RootDirs {
		entries, err := os.ReadDir(config.Expand(rd))
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, e := range entries {
			if strings.ContainsAny(e.Name(), `*?[]{}\:`) {
				errs = append(errs, fmt.Errorf("%s: rename this folder. Its name has characters that a machine id cannot have, so it is not backed up", filepath.Join(config.Expand(rd), e.Name())))
			} else if e.IsDir() {
				roots = append(roots, sources.Root{Machine: c.Machine + "." + e.Name(), Dir: filepath.Join(config.Expand(rd), e.Name())})
			}
		}
	}
	return roots, errs
}

// Result summarizes one ingest run.
type Result struct {
	Rows    int64
	Files   int
	Took    time.Duration
	Skipped []error
}

// Run reads new lines from every configured live source.
func Run(c *config.Config) (Result, error) {
	t0 := time.Now()
	st, err := state.Load(config.StateDir())
	if err != nil {
		return Result{}, err
	}
	w, err := store.NewWriter(c.StoreDir(), time.Now().UTC().Format("20060102T150405"))
	if err != nil {
		return Result{}, err
	}
	defer w.Close()
	res := Result{}
	// Save progress only together with the data it describes: flush, then save the state.
	var flushErr error
	flush := func() error {
		if err := w.Flush(); err != nil {
			flushErr = err
			return err
		}
		if err := st.Save(); err != nil {
			flushErr = err
			return err
		}
		return nil
	}
	roots, errs := Roots(c)
	files, issues := sources.Discover(roots, c.Sources)
	res.Skipped = append(errs, issues...)
	for _, f := range files {
		n, err := File(w, st, f, flush)
		if flushErr != nil {
			return res, flushErr // never save state for rows that were not written
		}
		if errors.Is(err, redact.ErrFilter) {
			return res, err // nothing since the last flush is stored; the next run reads it again
		}
		if err != nil {
			res.Skipped = append(res.Skipped, fmt.Errorf("skip %s: %w", f.Path, err))
			continue
		}
		if n > 0 {
			res.Files++
		}
		if w.Buffered() >= FlushBytes {
			if err := flush(); err != nil {
				return res, err
			}
		}
	}
	if err := w.Flush(); err != nil {
		return res, err
	}
	if err := st.Save(); err != nil {
		return res, err
	}
	res.Rows, res.Took = w.Rows, time.Since(t0)
	return res, nil
}

// File ingests the new lines of one file and returns how many rows it added. flush, when
// set, is called whenever the writer's buffer is full, so a large file does not have to
// fit in memory; the file's state is updated first, so the saved state matches the data.
// When a row cannot be stored, the file's state is left as it was at the last flush.
func File(w *store.Writer, st *state.State, f sources.File, flush func() error) (int, error) {
	fi, err := os.Stat(f.Path)
	if err != nil {
		return 0, err
	}
	key := f.Key()
	saved := st.Files[key]
	if saved == nil {
		saved = &state.File{}
	}
	sig := []int64{fi.Size(), fi.ModTime().Unix()}
	zst := strings.HasSuffix(f.Path, ".zst")
	if slices.Equal(saved.Sig, sig) && (zst || saved.Offset >= fi.Size()) {
		return 0, nil
	}
	if zst && saved.Lines > 0 && slices.Equal(saved.ZstSig, sig) {
		return 0, nil
	}
	cur := *saved // work on a copy; commit it only with the rows it describes
	ctx := extract.Ctx{}
	maps.Copy(ctx, saved.Ctx)
	cur.Ctx = ctx
	if ctx.Str("session_id") == "" {
		ctx["session_id"] = extract.SessionFromName(filepath.Base(f.Path))
	}
	isSub := strings.Contains(filepath.ToSlash(f.Path), "/subagents/")
	rel := f.Rel()
	fallback := fi.ModTime().UTC().Format("2006-01")
	n := 0
	var storeErr error
	err = sources.Scan(f.Path, &cur, func(l sources.Line) error {
		row := parse(f, rel, ctx, l)
		if row.TS != nil {
			ctx["last_month"] = row.TS.UTC().Format("2006-01")
		}
		month := fallback
		if row.TS != nil {
			month = row.TS.UTC().Format("2006-01")
		} else if m := ctx.Str("last_month"); m != "" {
			month = m
		}
		sub, _ := ctx["subagent"].(bool)
		row.IsSubagent = isSub || sub
		if storeErr = w.Add(store.Partition{Agent: f.Agent, Machine: f.Machine, Month: month}, &row); storeErr != nil {
			return storeErr
		}
		n++
		if flush != nil && w.Buffered() >= FlushBytes {
			snap := cur // Sig stays old: the file is not finished
			snap.Ctx = maps.Clone(cur.Ctx)
			st.Files[key] = &snap
			storeErr = flush()
		}
		return storeErr
	})
	if err != nil {
		if storeErr == nil {
			st.Files[key] = &cur // the file is damaged here: do not store the lines before it again
		}
		return n, err
	}
	cur.Sig = sig
	if zst {
		cur.ZstSig = sig
	}
	st.Files[key] = &cur
	return n, nil
}

// parse turns one line into a row. ctx carries values between the lines of a file.
func parse(f sources.File, rel string, ctx extract.Ctx, l sources.Line) trace.Row {
	raw := extract.Line(l.Data)
	row := trace.Row{Agent: f.Agent, Machine: f.Machine, Source: rel, LineNo: l.No, Raw: raw}
	j := gjson.Parse(raw)
	if !gjson.Valid(raw) {
		j = gjson.Result{}
	}
	if extract.HasParser(f.Agent) {
		extract.Event(f.Agent, j, ctx, &row)
	} else {
		extract.Generic(j, &row)
	}
	row.SessionID = ctx.Str("session_id")
	return row
}

// CountDeleted counts the lines of f that belong to deleted sessions.
func CountDeleted(f sources.File, del deletions.Set) (int64, error) {
	ctx := extract.Ctx{"session_id": extract.SessionFromName(filepath.Base(f.Path))}
	var st state.File
	var n int64
	err := sources.Scan(f.Path, &st, func(l sources.Line) error {
		row := parse(f, "", ctx, l)
		if _, ok := del[deletions.Key{Agent: f.Agent, Session: row.SessionID}]; ok {
			n++
		}
		return nil
	})
	return n, err
}
