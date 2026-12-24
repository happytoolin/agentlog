package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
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
	if err := store.FinishMerges(store.OwnDirs(c.StoreDir(), c.Machine)); err != nil {
		return err
	}
	if err := newLines(); err != nil {
		return err
	}
	return index.MarkDirty(config.StateDir())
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

func runSync(ctx context.Context, c *config.Config, quiet bool) (ret error) {
	dir := config.StateDir()
	h := state.ReadHealth(dir)
	h.Attempt, h.Outcome, h.Stage, h.Skipped = nowUTC(), "running", "archive", 0
	if !c.S3.Enabled {
		h.Cloud = ""
	}
	if len(c.Local.CopyTo) == 0 {
		h.Mirrors = ""
	}
	if c.SearchIndexDisabled() {
		h.Indexed = ""
	}
	if err := h.Save(dir); err != nil {
		return err
	}
	defer func() {
		h.Outcome = "failed"
		if ret == nil {
			h.Outcome = "ok"
			h.Stage = ""
		} else if errors.Is(ret, errPartial) {
			h.Outcome = "partial"
		}
		ret = errors.Join(ret, h.Save(dir))
	}()
	if err := beginWrite(c); err != nil {
		return err
	}
	var errs []error
	var failed string
	record := func(stage string, err error) {
		if err != nil {
			if failed == "" {
				failed = stage
			}
			errs = append(errs, err)
		}
	}
	h.Stage = "deletions"
	delErr := syncDeletions(ctx, c)
	record(h.Stage, delErr)
	h.Stage = "ingest"
	if err := ingestSources(c, quiet, &h); err != nil {
		if !errors.Is(err, errPartial) {
			return errors.Join(append(errs, err)...)
		}
		record(h.Stage, err)
	} else {
		h.Ingest = nowUTC()
	}
	h.Stage = "purge"
	if err := doPurge(c); err != nil {
		return errors.Join(append(errs, err)...)
	}
	h.Stage = "redaction"
	rewrote, err := doRedact(c, false, false, quiet)
	if err != nil {
		return errors.Join(append(errs, err)...)
	}
	record("compaction", doCompact(c, nil, true))
	if c.S3.Enabled && delErr == nil {
		if err := doS3(ctx, c, true, true, quiet); err != nil {
			if errors.Is(err, errRestoreRewrite) {
				h.Stage = "redaction"
				return err
			}
			record("cloud", fmt.Errorf("s3: %w", err))
		} else {
			h.Cloud = nowUTC()
		}
	}
	copiesOK := true
	for _, dst := range c.Local.CopyTo {
		n, rm, err := localcopy.Mirror(c.StoreDir(), config.Expand(dst), c.Machine)
		if err != nil {
			copiesOK = false
			record("mirror", fmt.Errorf("local copy to %s: %w", dst, err))
			continue
		}
		if !quiet || n+rm > 0 {
			fmt.Printf("%s local copy %s: %d copied, %d removed\n", stamp(), dst, n, rm)
		}
	}
	if copiesOK && len(c.Local.CopyTo) > 0 {
		h.Mirrors = nowUTC()
	}
	if !c.SearchIndexDisabled() {
		if err := doIndex(ctx, c, rewrote > 0, quiet); err != nil {
			record("index", err)
		} else {
			h.Indexed = nowUTC()
		}
	}
	h.Stage = failed
	return errors.Join(errs...)
}
