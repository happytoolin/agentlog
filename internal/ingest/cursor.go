package ingest

import (
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/happytoolin/agentlog/internal/config"
	"github.com/happytoolin/agentlog/internal/sources"
	"github.com/happytoolin/agentlog/internal/state"
	"github.com/happytoolin/agentlog/internal/store"
	"github.com/happytoolin/agentlog/internal/trace"
	"github.com/tidwall/gjson"
)

// outputKey is the state of a full tool output of Cursor: its session.
func outputKey(machine, name string) string { return "cursor-output|" + machine + "|" + name }

// Cursor stores what Cursor keeps in databases: messages with their times and the results of
// tools, the runs, and what the requests of the account cost. It returns the number of new rows.
func Cursor(c *config.Config) (int64, error) {
	if !slices.Contains(c.Sources, "cursor") {
		return 0, nil
	}
	st, err := state.Load(config.StateDir())
	if err != nil {
		return 0, err
	}
	w, err := store.NewWriter(c.StoreDir(), "cursor-"+time.Now().UTC().Format("20060102T150405"))
	if err != nil {
		return 0, err
	}
	defer w.Close()
	roots, _ := Roots(c) // Run reports the errors
	var errs []error
	// Files of the state change only after the rows that they describe are written.
	done := map[string]*state.File{}
	flush := func() error {
		if err := w.Flush(); err != nil {
			return err
		}
		for k, f := range done {
			st.Files[k] = f
		}
		clear(done)
		return st.Save()
	}
	add := func(row *trace.Row) error {
		return w.Add(store.Partition{Agent: row.Agent, Machine: row.Machine, Month: row.Month(time.Now().UTC().Format("2006-01"))}, row)
	}
	// changed lists the files that are not as they were at the last time.
	changed := func(list func([]sources.Root) ([]sources.File, []error)) (out []sources.File) {
		files, issues := list(roots)
		errs = append(errs, issues...)
		for _, f := range files {
			if old := st.Files["cursor-db|"+f.Key()]; old == nil || !slices.Equal(old.Sig, dbSig(f.Path)) {
				out = append(out, f)
			}
		}
		return out
	}
	// once stores the rows that are new, or that say something new since the last time.
	once := func(f sources.File, rows []trace.Row, sig []int64) error {
		for i := range rows {
			key, hash := "cursor-row|"+f.Machine+"|"+rows[i].Type+"|"+gjson.Get(rows[i].Raw, "id").String(), fmt.Sprintf("%016x", rawKey(rows[i].Raw))
			if old := st.Files[key]; old != nil && old.Path == hash {
				continue
			}
			if err := add(&rows[i]); err != nil {
				return err
			}
			done[key] = &state.File{Path: hash}
		}
		done["cursor-db|"+f.Key()] = &state.File{Sig: sig}
		return nil
	}

	for _, f := range changed(sources.CursorIndexes) {
		sig := dbSig(f.Path)
		rows, _, err := sources.CursorRuns(f)
		if err != nil {
			errs = append(errs, err)
		} else if err := once(f, rows, sig); err != nil {
			return w.Rows, err
		}
	}
	for _, f := range changed(sources.CursorAccounts) {
		sig := dbSig(f.Path)
		rows, err := sources.CursorAccount(f)
		if err != nil {
			errs = append(errs, err)
		} else if err := once(f, rows, sig); err != nil {
			return w.Rows, err
		}
	}
	if err := flush(); err != nil {
		return 0, err
	}

	helpers := sources.CursorHelpers(roots)
	for _, f := range changed(sources.CursorStores) {
		key, sig := "cursor-db|"+f.Key(), dbSig(f.Path)
		cur := state.File{}
		if old := st.Files[key]; old != nil {
			cur = *old
		}
		cur.Sig = nil
		var stop error
		last, at, err := sources.ReadCursor(f, cur.Lines, cur.Offset, func(m sources.CursorMessage) error {
			m.Row.IsSubagent = helpers[m.Row.SessionID]
			if stop = add(&m.Row); stop != nil {
				return stop
			}
			for _, name := range m.Outputs {
				if k := outputKey(f.Machine, name); st.Files[k] == nil && done[k] == nil {
					done[k] = &state.File{Path: m.Row.SessionID}
				}
			}
			if w.Buffered() >= FlushBytes {
				snap := cur
				snap.Lines, snap.Offset = m.Row.LineNo, m.Row.TS.UnixMilli()
				done[key] = &snap
				stop = flush()
			}
			return stop
		})
		if stop != nil {
			return w.Rows, stop
		}
		cur.Lines, cur.Offset = last, at
		if err != nil {
			errs = append(errs, err)
		} else if len(sig) > 0 && !recent(sig) {
			cur.Sig = sig
		}
		done[key] = &cur
	}
	return w.Rows, errors.Join(append(errs, flush())...)
}

// recent is true for a database that changed so lately that a message at its end can have been
// left for the next time.
func recent(sig []int64) bool { return time.Since(time.Unix(0, max(sig[1], sig[3]))) < 2*sources.Quiet }
