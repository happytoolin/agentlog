package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"strings"
	"time"

	"github.com/happytoolin/agentlog/internal/config"
	"github.com/happytoolin/agentlog/internal/index"
	"github.com/happytoolin/agentlog/internal/localcopy"
	"github.com/happytoolin/agentlog/internal/state"
	"github.com/happytoolin/agentlog/internal/store"
)

var errRestoreRewrite = errors.New("failed to secure restored data")
var errPartial = errors.New("archive incomplete")

func beginWrite(c *config.Config) error {
	if err := state.Bind(config.StateDir(), c.StoreDir(), c.Machine); err != nil {
		return err
	}
	store.RemoveTemp(c.StoreDir())
	if err := store.FinishMerges(store.OwnDirs(c.StoreDir(), c.Machine)); err != nil {
		return err
	}
	return newLines()
}

func nowUTC() string { return time.Now().UTC().Format(time.RFC3339) }

func cmdHealth() error {
	return withConfig(func(c *config.Config) error {
		h := state.ReadHealth(config.StateDir())
		ready := !c.SearchIndexDisabled() && index.Ready(config.StateDir())
		err := state.Check(config.StateDir(), c.StoreDir(), c.Machine)
		if e := json.NewEncoder(os.Stdout).Encode(map[string]any{"sync": h, "index_ready": ready, "archive_available": err == nil, "cloud_enabled": c.S3.Enabled, "index_enabled": !c.SearchIndexDisabled()}); e != nil {
			return e
		}
		if err != nil {
			return err
		}
		if h.Outcome != "ok" || (!ready && !c.SearchIndexDisabled()) {
			return errPartial
		}
		return nil
	})
}

// runSync is one sync. The backup comes first: new lines are stored before anything waits for the
// network, and uploaded before finished months are merged, which can take minutes. If a step fails,
// the others still run, except that nothing is uploaded that may hold what purge or redaction
// remove. A sync that is killed leaves its step in the health file.
func runSync(ctx context.Context, c *config.Config, quiet bool) error {
	dir := config.StateDir()
	h := state.ReadHealth(dir)
	h.Attempt, h.Outcome, h.Skipped = nowUTC(), "running", 0
	if !c.S3.Enabled {
		h.Cloud = ""
	}
	if len(c.Local.CopyTo) == 0 {
		h.Mirrors = ""
	}
	if c.SearchIndexDisabled() {
		h.Indexed = ""
	}
	var errs []error
	var failed []string
	outcome := "ok"
	step := func(name string, done *string, fn func() error) bool {
		h.Stage = name
		err := h.Save(dir)
		if err == nil {
			err = fn()
		}
		if err == nil {
			if done != nil {
				*done = nowUTC()
			}
			return true
		}
		errs, failed = append(errs, err), append(failed, name)
		if !errors.Is(err, errPartial) {
			outcome = "failed"
		} else if outcome == "ok" {
			outcome = "partial"
		}
		return false
	}
	rewrote := 0
	index := func() bool {
		return c.SearchIndexDisabled() || step("index", &h.Indexed, func() error {
			defer func() { rewrote = 0 }()
			return doIndex(ctx, c, rewrote > 0, quiet)
		})
	}
	if step("start", nil, func() error { return beginWrite(c) }) {
		step("ingest", &h.Ingest, func() error { return ingestSources(c, quiet, &h) })
		shared := step("deletions", nil, func() error { return syncDeletions(ctx, c) })
		clean := step("purge", nil, func() error { return doPurge(c) }) &&
			step("redaction", nil, func() (err error) { rewrote, err = doRedact(c, false, false, quiet); return err })
		indexed := index()
		if c.S3.Enabled && shared && clean {
			clean = step("cloud", &h.Cloud, func() error { return doS3(ctx, c, true, c.S3.Pull, quiet) }) || !errors.Is(errs[len(errs)-1], errRestoreRewrite)
		}
		if clean {
			step("compaction", nil, func() error { return doCompact(c, nil, true) })
			if len(c.Local.CopyTo) > 0 {
				step("mirrors", &h.Mirrors, func() error { return mirror(c, quiet) })
			}
		}
		if indexed {
			index() // what pull and compaction changed
		}
	}
	updatePrices(ctx, c, quiet)
	h.Outcome, h.Stage = outcome, strings.Join(failed, ", ")
	return errors.Join(append(errs, h.Save(dir))...)
}

func mirror(c *config.Config, quiet bool) error {
	var errs []error
	for _, dst := range c.Local.CopyTo {
		n, rm, err := localcopy.Mirror(c.StoreDir(), config.Expand(dst), c.Machine)
		if err != nil {
			errs = append(errs, fmt.Errorf("local copy to %s: %w", dst, err))
		} else if !quiet || n+rm > 0 {
			fmt.Printf("%s local copy %s: %d copied, %d removed\n", stamp(), dst, n, rm)
		}
	}
	return errors.Join(errs...)
}
