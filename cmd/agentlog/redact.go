package main

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/happytoolin/agentlog/internal/config"
	"github.com/happytoolin/agentlog/internal/index"
	"github.com/happytoolin/agentlog/internal/redact"
	"github.com/happytoolin/agentlog/internal/s3sync"
	"github.com/happytoolin/agentlog/internal/slim"
	"github.com/happytoolin/agentlog/internal/store"
)

// rewriteVersion changes when Rewrite starts fixing something new, so stores written
// before are scanned again.
const rewriteVersion = "3" // 3: other forms of the letters s and k in the names of AWS secrets

func redactMarker() string { return filepath.Join(config.StateDir(), "redact.done") }

// rewriteMark says what a rewrite does to stored lines now.
func rewriteMark() string {
	m := rewriteVersion + ":" + redact.Fingerprint()
	if s := slim.Active().Mark(); s != "" {
		m += ":" + s
	}
	return m
}

// newLines runs before lines are written. If the last rewrite made lines smaller by other settings,
// its mark must not stay: these lines are not covered by it if the settings change back.
func newLines() error {
	b, err := os.ReadFile(redactMarker())
	if os.IsNotExist(err) {
		return nil
	}
	if err != nil {
		return err
	}
	was := ""
	if parts := strings.SplitN(strings.TrimSpace(string(b)), ":", 3); len(parts) == 3 {
		was = parts[2]
	}
	if was == slim.Active().Mark() {
		return nil
	}
	return os.Remove(redactMarker())
}

// doRedact rewrites this machine's partitions that hold secrets by the current rules (or
// old large row groups). Sync calls it with force unset: it then runs only when the rules
// changed since the last rewrite. It reports how many partitions were rewritten.
func doRedact(c *config.Config, force, filters, quiet bool) (int, error) {
	want := rewriteMark()
	if !force {
		if b, err := os.ReadFile(redactMarker()); err == nil && strings.TrimSpace(string(b)) == want {
			return 0, nil
		}
	}
	if !quiet {
		fmt.Printf("%s redact: checking this machine's store files against the current rules\n", stamp())
	}
	// The index must not serve text that the store is about to lose.
	if err := index.MarkDirty(config.StateDir()); err != nil {
		return 0, err
	}
	n, err := store.Rewrite(store.OwnDirs(c.StoreDir(), c.Machine), filters, func(f string, a ...any) {
		fmt.Printf(stamp()+" "+f+"\n", a...)
	})
	if err != nil {
		return n, fmt.Errorf("redact: %w", err)
	}
	if err := os.MkdirAll(config.StateDir(), 0o700); err != nil {
		return n, err
	}
	if !quiet || n > 0 {
		fmt.Printf("%s redact: %d partitions rewritten\n", stamp(), n)
	}
	return n, os.WriteFile(redactMarker(), []byte(want+"\n"), 0o600)
}

func cmdRedact(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("redact", flag.ExitOnError)
	check := fs.Bool("check", false, "only count stored rows that hold secrets, per machine and kind")
	with := fs.String("with", "", "with --check or --try: use these presets instead of the config's, such as secrets,gitleaks,pii")
	try := fs.Bool("try", false, "redact standard input and print it; changes nothing")
	filters := fs.Bool("filters", false, "also run the filter programs of the config on everything stored; can take hours with a model")
	asJSON := fs.Bool("json", false, "print JSON (with --check)")
	fs.Usage = func() {
		fmt.Fprint(os.Stderr, `usage: agentlog redact
       agentlog redact --filters
       agentlog redact --check [--with presets]
       agentlog redact --try [--with presets] < file

Without flags: rewrite this machine's store files so they hold no secrets by the current
rules, then rebuild the search index. Run agentlog sync afterwards (or wait for the
schedule) to replace the files in S3 and the local copies. Sync does this on its own
once after the rules change. Old files that push replaces go to .trash/ in the bucket:
see agentlog trash.

Filter programs ([[redact.filters]] in the config) run on new lines. Only --filters runs
them on lines that are already stored.

`)
		fs.PrintDefaults()
	}
	fs.Parse(args)
	return withConfig(func(c *config.Config) error {
		if *with != "" {
			if !*check && !*try {
				return errors.New("--with only works with --check or --try; to use the presets, set them in the config")
			}
			o := c.Redact.Options()
			o.Off, o.Presets = false, strings.Split(*with, ",")
			if err := redact.Configure(o); err != nil {
				return err
			}
		}
		if *try {
			b, err := io.ReadAll(os.Stdin)
			if err == nil {
				var s string
				if s, err = redact.Full(string(b)); err == nil {
					_, err = fmt.Print(s)
				}
			}
			return err
		}
		if *check {
			return printResult(*asJSON)(store.SecretCounts(c.StoreDir()))
		}
		if redact.Disabled() {
			return errors.New("redaction is off in the config ([redact] off = true)")
		}
		if *filters && !redact.HasFilters() {
			return errors.New("the config has no [[redact.filters]]")
		}
		return locked(func() error {
			if err := beginWrite(c); err != nil {
				return err
			}
			if _, err := doRedact(c, true, *filters, false); err != nil {
				return err
			}
			return doIndex(ctx, c, true, false)
		})
	})
}

func cmdTrash(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("trash", flag.ExitOnError)
	before := fs.String("before", "", "with empty: only days before YYYY-MM-DD")
	yes := fs.Bool("yes", false, "with empty: delete without asking")
	fs.Usage = func() {
		fmt.Fprint(os.Stderr, `usage: agentlog trash [list]
       agentlog trash empty [--before YYYY-MM-DD] [--yes]

Push moves the bucket files it replaces (merged by compaction, or rewritten by
agentlog redact) to .trash/<date>/ instead of deleting them. The trash is shared by
every machine of the bucket and is never emptied on its own.

`)
		fs.PrintDefaults()
	}
	pos := parseInterspersed(fs, args)
	sub := "list"
	if len(pos) > 0 {
		sub = pos[0]
	}
	if sub != "list" && sub != "empty" {
		fs.Usage()
		os.Exit(2)
	}
	return withConfig(func(c *config.Config) error {
		if !c.S3.Enabled {
			return errors.New("s3 is disabled in the config")
		}
		cl, err := s3sync.New(ctx, c)
		if err != nil {
			return err
		}
		days, err := cl.Trash(ctx)
		if err != nil {
			return err
		}
		var objs int
		var bytes int64
		for _, d := range days {
			if sub == "list" || *before == "" || d.Date < *before {
				fmt.Printf("%s  %5d files  %8.1f MiB\n", d.Date, d.Objects, float64(d.Bytes)/(1<<20))
				objs += d.Objects
				bytes += d.Bytes
			}
		}
		if objs == 0 {
			fmt.Println("trash: empty")
			return nil
		}
		fmt.Printf("total       %5d files  %8.1f MiB\n", objs, float64(bytes)/(1<<20))
		if sub == "list" {
			return nil
		}
		if !*yes {
			fmt.Print("Delete these files from the bucket for good? Type yes: ")
			var answer string
			fmt.Scanln(&answer)
			if answer != "yes" {
				return errors.New("nothing deleted")
			}
		}
		n, b, err := cl.EmptyTrash(ctx, *before)
		fmt.Printf("%s trash: %d files deleted (%.1f MiB)\n", stamp(), n, float64(b)/(1<<20))
		return err
	})
}
