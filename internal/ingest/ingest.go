// Package ingest turns new transcript lines into Parquet rows.
package ingest

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/spa5k/agentlog/internal/config"
	"github.com/spa5k/agentlog/internal/extract"
	"github.com/spa5k/agentlog/internal/sources"
	"github.com/spa5k/agentlog/internal/state"
	"github.com/spa5k/agentlog/internal/store"
	"github.com/spa5k/agentlog/internal/trace"
	"github.com/tidwall/gjson"
)

// FlushBytes is the buffered size at which rows are written to Parquet.
const FlushBytes = 96 << 20

// Roots are this machine's home folder plus one root per subfolder of each root_dirs
// entry (stored as machine "<machine>.<subfolder>").
func Roots(c *config.Config) []sources.Root {
	roots := []sources.Root{{Machine: c.Machine, Dir: config.Home()}}
	for _, rd := range c.RootDirs {
		entries, err := os.ReadDir(config.Expand(rd))
		if err != nil {
			continue
		}
		for _, e := range entries {
			if e.IsDir() {
				roots = append(roots, sources.Root{Machine: c.Machine + "." + e.Name(), Dir: filepath.Join(config.Expand(rd), e.Name())})
			}
		}
	}
	return roots
}

// Result summarizes one ingest run.
type Result struct {
	Rows  int64
	Files int
	Took  time.Duration
}

// Run reads new lines from every configured live source.
func Run(c *config.Config, extraHomes map[string][]string) (Result, error) {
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
	for _, f := range sources.Find(Roots(c), c.Sources, extraHomes) {
		n, err := File(w, st, f)
		if err != nil {
			fmt.Fprintf(os.Stderr, "skip %s: %v\n", f.Path, err)
			continue
		}
		if n > 0 {
			res.Files++
		}
		// Save progress only together with the data it describes.
		if w.Buffered() >= FlushBytes {
			if err := w.Flush(); err != nil {
				return res, err
			}
			if err := st.Save(); err != nil {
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

// File ingests the new lines of one file and returns how many rows it added.
func File(w *store.Writer, st *state.State, f sources.File) (int, error) {
	fi, err := os.Stat(f.Path)
	if err != nil {
		return 0, err
	}
	key := f.Key()
	fs := st.Files[key]
	if fs == nil {
		fs = &state.File{}
		st.Files[key] = fs
	}
	sig := []int64{fi.Size(), fi.ModTime().Unix()}
	if equal(fs.Sig, sig) {
		return 0, nil
	}
	zst := strings.HasSuffix(f.Path, ".zst")
	if zst && fs.Lines > 0 && equal(fs.ZstSig, sig) {
		return 0, nil
	}
	if fs.Ctx == nil {
		fs.Ctx = map[string]any{}
	}
	ctx := extract.Ctx(fs.Ctx)
	if f.Agent != "claude" || ctx.Str("session_id") == "" {
		if ctx.Str("session_id") == "" {
			ctx["session_id"] = extract.SessionFromName(filepath.Base(f.Path))
		}
	}
	lines, err := sources.ReadNew(f.Path, fs)
	if err != nil {
		return 0, err
	}
	isSub := strings.Contains(filepath.ToSlash(f.Path), "/subagents/")
	rel := f.Rel()
	fallback := fi.ModTime().UTC().Format("2006-01")
	for _, l := range lines {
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
		if row.TS != nil {
			ctx["last_month"] = row.TS.UTC().Format("2006-01")
		}
		month := fallback
		if row.TS != nil {
			month = row.TS.UTC().Format("2006-01")
		} else if m := ctx.Str("last_month"); m != "" {
			month = m
		}
		row.SessionID = ctx.Str("session_id")
		sub, _ := ctx["subagent"].(bool)
		row.IsSubagent = isSub || sub
		if err := w.Add(store.Partition{Agent: f.Agent, Machine: f.Machine, Month: month}, &row); err != nil {
			return 0, err
		}
	}
	fs.Sig = sig
	if zst {
		fs.ZstSig = sig
	}
	return len(lines), nil
}

func equal(a, b []int64) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
