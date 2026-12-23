package ingest

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"time"

	"github.com/spa5k/agentlog/internal/config"
	"github.com/spa5k/agentlog/internal/sources"
	"github.com/spa5k/agentlog/internal/state"
	"github.com/spa5k/agentlog/internal/store"
	"github.com/spa5k/agentlog/internal/trace"
)

// Databases reads the configured sources that are databases instead of transcript files,
// and returns the number of new rows. One failing database does not stop the others.
func Databases(c *config.Config) (int64, error) {
	st, err := state.Load(config.StateDir())
	if err != nil {
		return 0, err
	}
	var total int64
	var errs []error
	for _, name := range c.Sources {
		src, ok := sources.LiveByName(name)
		if !ok || src.DB == "" {
			continue
		}
		key := "db|" + name
		sig := dbSig(filepath.Join(config.Home(), src.DB))
		if sig == nil || (st.Files[key] != nil && equal(st.Files[key].Sig, sig)) {
			continue
		}
		var n int64
		if name == "t3" {
			n, err = t3(c, st)
		} else {
			var res []ImportStats
			if res, err = Import(c, []string{name}, func(string, ...any) {}); err == nil {
				n = res[0].Added
			}
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
			continue
		}
		total += n
		// Sessions that changed just now were skipped: read again next time, even if
		// nothing changes any more.
		if name == "t3" || time.Since(time.Unix(0, max(sig[1], sig[3]))) > 2*sources.Quiet {
			st.Files[key] = &state.File{Sig: sig}
		}
	}
	return total, errors.Join(append(errs, st.Save())...)
}

// dbSig changes when a SQLite database or its write-ahead log changes.
func dbSig(p string) []int64 {
	fi, err := os.Stat(p)
	if err != nil {
		return nil
	}
	sig := []int64{fi.Size(), fi.ModTime().UnixNano(), 0, 0}
	if w, err := os.Stat(p + "-wal"); err == nil {
		sig[2], sig[3] = w.Size(), w.ModTime().UnixNano()
	}
	return sig
}

// t3 stores one row per session that T3 Code runs, and a new one when it changes. The
// caller saves st after the rows are written.
func t3(c *config.Config, st *state.State) (int64, error) {
	links, err := sources.T3Links(config.Home())
	if err != nil || len(links) == 0 {
		return 0, err
	}
	now := time.Now().UTC()
	w, err := store.NewWriter(c.StoreDir(), "t3-"+now.Format("20060102T150405"))
	if err != nil {
		return 0, err
	}
	defer w.Close()
	done := map[string]*state.File{}
	for _, l := range links {
		raw, err := json.Marshal(l)
		if err != nil {
			return 0, err
		}
		h := sha256.Sum256(raw)
		key, hash := "t3|"+l.Agent+"|"+l.Session, hex.EncodeToString(h[:8])
		if old := st.Files[key]; old != nil && old.Path == hash {
			continue
		}
		// The row has no time, because it is no event of the session, and it goes to the
		// current month, so finished months are not rewritten for it.
		row := trace.Row{Agent: l.Agent, Machine: c.Machine, SessionID: l.Session, Type: sources.T3Type,
			Cwd: l.Cwd, GitBranch: l.Branch, Source: sources.T3Source, Raw: string(raw)}
		if err := w.Add(store.Partition{Agent: l.Agent, Machine: c.Machine, Month: now.Format("2006-01")}, &row); err != nil {
			return 0, err
		}
		done[key] = &state.File{Path: hash}
	}
	if err := w.Flush(); err != nil {
		return 0, err
	}
	for k, f := range done {
		st.Files[k] = f
	}
	return w.Rows, nil
}
