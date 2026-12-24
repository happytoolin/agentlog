// Package doctor compares the transcript files on this machine with what the store and the
// search index hold, so missing or duplicated lines are visible instead of silent.
package doctor

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/happytoolin/agentlog/internal/config"
	"github.com/happytoolin/agentlog/internal/deletions"
	"github.com/happytoolin/agentlog/internal/index"
	"github.com/happytoolin/agentlog/internal/ingest"
	"github.com/happytoolin/agentlog/internal/sources"
	"github.com/happytoolin/agentlog/internal/store"
)

// Report is the result of a check.
type Report struct {
	Files         int       // transcript files on disk
	Complete      int       // files whose every line is stored
	Active        int       // files written to in the last hour (may be ahead of the store)
	Missing       []Problem // files with lines that are not stored
	Unreadable    []error   // files and folders that could not be checked
	Duplicated    []Problem // files with a line stored more than once
	Deleted       int       // files with lines of sessions the user deleted
	Gone          int       // stored files that no longer exist on disk (kept in the store)
	Lines         int64     // lines on disk
	Stored        int64     // distinct stored lines of those files
	IndexDisabled bool
	Index         *index.Info
	IndexStale    int // store files the index has not read yet
	Took          time.Duration
}

// Problem is one file that does not match.
type Problem struct {
	Agent, Path string
	Disk, Store int64
}

type stored struct{ rows, distinct int64 }

// Run checks this machine's live sources against the store.
func Run(ctx context.Context, c *config.Config) (*Report, error) {
	t0 := time.Now()
	rep := &Report{IndexDisabled: c.SearchIndexDisabled()}
	q, err := store.Open(c.StoreDir())
	if err != nil {
		return nil, err
	}
	defer q.Close()
	res, err := q.Select(ctx, fmt.Sprintf(`SELECT machine, agent, source, count(*) AS n, count(DISTINCT line_no) AS d FROM t
		WHERE (machine = %[1]s OR starts_with(machine, %[1]s || '.')) AND source IS NOT NULL GROUP BY ALL`, store.Quote(c.Machine)), 10_000_000, 10_000)
	if err != nil {
		return nil, err
	}
	del, err := deletions.Load(c.StoreDir())
	if err != nil {
		return nil, err
	}
	have := map[string]stored{}
	for _, r := range res.Rows {
		machine, agent, source := fmt.Sprint(r[0]), fmt.Sprint(r[1]), fmt.Sprint(r[2])
		k := sources.Key(machine, agent, source)
		s := have[k]
		s.rows += toInt(r[3])
		s.distinct += toInt(r[4])
		have[k] = s
	}
	seen := map[string]bool{}
	roots, errs := ingest.Roots(c)
	files, issues := sources.Discover(roots, c.Sources)
	rep.Unreadable = append(errs, issues...)
	for _, f := range files {
		k := f.Key()
		if seen[k] {
			continue // the .jsonl and .zst copy of one Codex session
		}
		seen[k] = true
		n, mod, err := countLines(f.Path)
		if err != nil {
			rep.Unreadable = append(rep.Unreadable, fmt.Errorf("%s: %w", f.Path, err))
			continue
		}
		s := have[k]
		if s.distinct < n && len(del) > 0 {
			// Lines of sessions the user deleted are not missing.
			d, err := ingest.CountDeleted(f, del)
			if err != nil {
				return nil, err
			}
			if d > 0 {
				rep.Deleted++
				n -= d
			}
		}
		rep.Files++
		rep.Lines += n
		rep.Stored += min(s.distinct, n)
		switch {
		case s.distinct >= n:
			rep.Complete++
		case time.Since(mod) < time.Hour:
			rep.Active++
		default:
			rep.Missing = append(rep.Missing, Problem{f.Agent, f.Path, n, s.distinct})
		}
		if s.rows > s.distinct {
			rep.Duplicated = append(rep.Duplicated, Problem{f.Agent, f.Path, s.distinct, s.rows})
		}
	}
	live := map[string]bool{}
	for _, n := range c.Sources {
		live[n] = true
	}
	for k := range have {
		parts := strings.SplitN(k, "|", 3)
		if !seen[k] && live[parts[1]] && !strings.Contains(parts[2], "#") {
			rep.Gone++
		}
	}
	sort.Slice(rep.Missing, func(i, j int) bool {
		return rep.Missing[i].Disk-rep.Missing[i].Store > rep.Missing[j].Disk-rep.Missing[j].Store
	})
	if !c.SearchIndexDisabled() && index.Ready(config.StateDir()) {
		r := index.NewReader(config.StateDir(), c.StoreDir())
		defer r.Close()
		if in, err := r.Stat(ctx); err == nil {
			rep.Index = in
			rep.IndexStale = staleFiles(c.StoreDir(), in)
		} else {
			return nil, err
		}
	}
	rep.Took = time.Since(t0)
	return rep, nil
}

// countLines counts the lines ingest stores, streaming the file.
func countLines(path string) (int64, time.Time, error) {
	fi, err := os.Stat(path)
	if err != nil {
		return 0, time.Time{}, err
	}
	n, err := sources.CountLines(path)
	return n, fi.ModTime(), err
}

func staleFiles(root string, in *index.Info) int {
	n := 0
	filepath.WalkDir(root, func(p string, d os.DirEntry, err error) error {
		if err == nil && d.IsDir() && p != root && strings.HasPrefix(d.Name(), ".") {
			return filepath.SkipDir
		}
		if err == nil && !d.IsDir() && strings.HasSuffix(p, ".parquet") {
			n++
		}
		return nil
	})
	return max(0, n-int(in.Files))
}

func toInt(v any) int64 {
	switch x := v.(type) {
	case int64:
		return x
	case int32:
		return int64(x)
	case uint64:
		return int64(x)
	case float64:
		return int64(x)
	}
	var n int64
	fmt.Sscan(fmt.Sprint(v), &n)
	return n
}

// Markdown renders the report.
func (r *Report) Markdown(maxList int) string {
	var b strings.Builder
	fmt.Fprintf(&b, "transcript files on this machine: %d (%d lines)\n", r.Files, r.Lines)
	fmt.Fprintf(&b, "  complete in the store: %d\n", r.Complete)
	fmt.Fprintf(&b, "  being written (last hour, next sync catches up): %d\n", r.Active)
	fmt.Fprintf(&b, "  missing lines: %d files\n", len(r.Missing))
	fmt.Fprintf(&b, "  stored more than once: %d files\n", len(r.Duplicated))
	fmt.Fprintf(&b, "  kept in the store after the agent deleted the file: %d files\n", r.Gone)
	if r.Deleted > 0 {
		fmt.Fprintf(&b, "  with sessions you deleted (not counted as missing): %d files\n", r.Deleted)
	}
	if r.Lines > 0 {
		fmt.Fprintf(&b, "  lines stored: %.3f%%\n", 100*float64(r.Stored)/float64(r.Lines))
	}
	list := func(title string, ps []Problem, a, bb string) {
		if len(ps) == 0 {
			return
		}
		fmt.Fprintf(&b, "\n%s:\n", title)
		for i, p := range ps {
			if i == maxList {
				fmt.Fprintf(&b, "  … %d more\n", len(ps)-maxList)
				break
			}
			fmt.Fprintf(&b, "  %s %s: %s %d, %s %d\n", p.Agent, p.Path, a, p.Disk, bb, p.Store)
		}
	}
	list("missing lines (run agentlog sync; if it stays, report it)", r.Missing, "on disk", "stored")
	list("stored more than once", r.Duplicated, "lines", "rows")
	if len(r.Unreadable) > 0 {
		fmt.Fprintf(&b, "\ncannot be read, so not backed up:\n  %v\n", strings.ReplaceAll(errors.Join(r.Unreadable...).Error(), "\n", "\n  "))
	}
	if r.IndexDisabled {
		b.WriteString("\nsearch index: disabled in config\n")
	} else if r.Index == nil {
		b.WriteString("\nsearch index: not built (run agentlog index)\n")
	} else {
		fmt.Fprintf(&b, "\nsearch index: %d store files, %d events, %d distinct texts, %d sessions, %.2f GiB, updated %s\n",
			r.Index.Files, r.Index.Docs, r.Index.Texts, r.Index.Sessions, float64(r.Index.Bytes)/(1<<30), r.Index.Updated)
		if r.IndexStale > 0 {
			fmt.Fprintf(&b, "  %d store files not indexed yet (run agentlog index)\n", r.IndexStale)
		}
	}
	fmt.Fprintf(&b, "\nchecked in %s\n", r.Took.Round(time.Millisecond))
	return b.String()
}
