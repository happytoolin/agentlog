package main

import (
	"context"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"time"

	"github.com/happytoolin/agentlog/internal/config"
	"github.com/happytoolin/agentlog/internal/deletions"
	"github.com/happytoolin/agentlog/internal/index"
	"github.com/happytoolin/agentlog/internal/redact"
	"github.com/happytoolin/agentlog/internal/s3sync"
	"github.com/happytoolin/agentlog/internal/state"
	"github.com/happytoolin/agentlog/internal/store"
	"github.com/happytoolin/agentlog/internal/ui"
)

func cmdUI(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("ui", flag.ExitOnError)
	port := fs.Int("port", 7717, "port on 127.0.0.1 (0 = any free port)")
	noOpen := fs.Bool("no-open", false, "do not open the browser")
	fs.Parse(args)
	return withConfig(func(c *config.Config) error {
		if err := state.Check(config.StateDir(), c.StoreDir(), c.Machine); err != nil {
			return err
		}
		if c.SearchIndexDisabled() {
			return fmt.Errorf("the browser requires [search] index = true and a sync")
		}
		if !index.Ready(config.StateDir()) {
			return fmt.Errorf("no search index yet: run `agentlog sync` or `agentlog index`")
		}
		return ui.Serve(ctx, ui.Options{Root: c.StoreDir(), StateDir: config.StateDir(), Machine: c.Machine,
			Privacy: ui.Privacy{
				Sources: c.Sources, Cloud: c.S3.Enabled, Mirrors: len(c.Local.CopyTo),
				Rules: len(redact.Names()), Filters: len(c.Redact.Filters), Off: redact.Disabled(),
				Interval: c.Interval, Presets: c.Redact.Presets,
			},
			Version: version, Port: *port, Charts: c.Charts, Ready: func(url string, running bool) {
				if running {
					fmt.Println("agentlog ui is already running:", url)
				} else {
					fmt.Println("agentlog ui:", url, "  (Ctrl-C to stop)")
				}
				if !*noOpen {
					openBrowser(url)
				}
			}})
	})
}

func openBrowser(url string) {
	cmd := exec.Command("xdg-open", url)
	switch runtime.GOOS {
	case "darwin":
		cmd = exec.Command("open", url)
	case "windows":
		cmd = exec.Command("rundll32", "url.dll,FileProtocolHandler", url)
	}
	if cmd.Start() == nil {
		go cmd.Wait()
	}
}

func syncDeletions(ctx context.Context, c *config.Config) error {
	if !c.S3.Enabled {
		return nil
	}
	cl, err := s3sync.New(ctx, c)
	if err == nil {
		err = cl.SyncDeletions(ctx, c.StoreDir(), c.Machine)
	}
	if err != nil {
		return fmt.Errorf("deleted sessions: %w", err)
	}
	return nil
}

func purgeMarker() string { return filepath.Join(config.StateDir(), "purge.done") }

// doPurge removes the rows of sessions whose restore time is over from this machine's
// store files. It scans the store only when the set of such sessions changed: ingest
// stores no new rows for them.
func doPurge(c *config.Config) error {
	del, err := deletions.Load(c.StoreDir())
	if err != nil {
		return err
	}
	due := del.Due(time.Now())
	if len(due) == 0 {
		return nil
	}
	marker := purgeMarker()
	if b, err := os.ReadFile(marker); err == nil && strings.TrimSpace(string(b)) == due.Fingerprint() {
		return nil
	}
	if _, err := store.Purge(store.OwnDirs(c.StoreDir(), c.Machine), due, func(f string, a ...any) {
		fmt.Printf(stamp()+" "+f+"\n", a...)
	}); err != nil {
		return err
	}
	return os.WriteFile(marker, []byte(due.Fingerprint()+"\n"), 0o600)
}
