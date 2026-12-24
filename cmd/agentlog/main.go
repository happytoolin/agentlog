// Command agentlog backs up AI agent transcripts as Parquet, syncs them between machines
// through S3, and lets agents search them over MCP.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/signal"
	"path/filepath"
	"runtime"
	"sort"
	"strings"
	"time"

	"github.com/happytoolin/agentlog/internal/config"
	"github.com/happytoolin/agentlog/internal/doctor"
	"github.com/happytoolin/agentlog/internal/index"
	"github.com/happytoolin/agentlog/internal/ingest"
	"github.com/happytoolin/agentlog/internal/mcpserver"
	"github.com/happytoolin/agentlog/internal/redact"
	"github.com/happytoolin/agentlog/internal/s3sync"
	"github.com/happytoolin/agentlog/internal/schedule"
	"github.com/happytoolin/agentlog/internal/sources"
	"github.com/happytoolin/agentlog/internal/state"
	"github.com/happytoolin/agentlog/internal/store"
	"github.com/happytoolin/agentlog/plugin/skills"
)

var version = "dev"

const usage = `agentlog: a permanent archive of AI agent sessions, and lossless context for agents.

Setup:
  agentlog detect                     what agent data exists on this machine (JSON with --json)
  agentlog init [flags]               write the config (see agentlog init -h)
  agentlog schedule install|remove|status
  agentlog guide                      print the setup guide, for an agent to follow
  agentlog keys [set|remove]          keep the S3 keys in the system's keychain
  agentlog connect [--dry-run|--yes]  add the plugin, or the skills and MCP server, to the agents found here
  agentlog install-skill [--dirs]     only write the skills into the given folders

Data:
  agentlog sync [--quiet]             ingest new lines, merge finished months, push/pull S3, copy to local backups
  agentlog ingest                     only read new transcript lines into the local store
  agentlog import [source...]         one-time import of old traces (see agentlog sources)
  agentlog push | pull                only the S3 part of sync
  agentlog compact [YYYY-MM...]       merge this machine's partitions into one file each (--repack: also
                                      rewrite the files of older versions to take less space)
  agentlog index [--rebuild]          update the local search index (sync does this too)
  agentlog redact [--check]           remove secrets from stored files (sync does this once per rule change)
  agentlog trash [list|empty]         files push replaced in the bucket, kept in .trash/
  agentlog ui [--port N] [--no-open]  browse, search and delete sessions in the browser
  agentlog status                     config, schedule, and what the store holds
  agentlog doctor                     compare transcript files on disk with the store and the index

Query:
  agentlog search <words> [flags]     find messages, best match first (see agentlog search -h)
  agentlog sessions [words] [flags]   list sessions, or the sessions that match words
  agentlog session <id>               print one session's messages (an id prefix is enough)
  agentlog context <id> <ref>         the messages around a search hit (ref from search)
  agentlog stats [--by day,model]     sessions, prompts, tool calls and tokens (--csv and --json to export)
  agentlog sql "<select>"             run read-only DuckDB SQL over view t (t_raw adds the raw line)
  agentlog mcp [--no-sql | --project <cwd>]  read-only MCP server on stdio
  agentlog hook                       for the hooks of the agentlog plugin (reads the event on stdin)

  agentlog health                     show sync health as JSON (exit 3 for degraded state)
  agentlog sources                    list live sources and importers
  agentlog version
`

func main() {
	if len(os.Args) < 2 {
		fmt.Print(usage)
		os.Exit(2)
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt)
	defer stop()
	store.TempDir = filepath.Join(config.StateDir(), "tmp")
	sources.SetStateDir(config.StateDir())
	cmd, args := os.Args[1], os.Args[2:]
	var err error
	switch cmd {
	case "detect":
		err = cmdDetect(args)
	case "init":
		err = cmdInit(ctx, args)
	case "sources":
		cmdSources()
	case "sync":
		err = cmdSync(ctx, args)
	case "ingest":
		err = withConfig(func(c *config.Config) error { return locked(func() error { return doIngest(c, false) }) })
	case "import":
		err = withConfig(func(c *config.Config) error {
			return locked(func() error {
				if err := beginWrite(c); err != nil {
					return err
				}
				if _, err := ingest.Import(c, args, logf(false)); err != nil {
					return err
				}
				return doIndex(ctx, c, false, false)
			})
		})
	case "push", "pull":
		err = withConfig(func(c *config.Config) error {
			return locked(func() error {
				if err := beginWrite(c); err != nil {
					return err
				}
				if cmd == "pull" && c.S3.Enabled {
					if err := syncDeletions(ctx, c); err != nil {
						return err
					}
				}
				if cmd == "push" {
					if _, err := doRedact(c, false, false, false); err != nil {
						return err
					}
				}
				if err := doS3(ctx, c, cmd == "push", cmd == "pull", false); err != nil {
					return err
				}
				return doIndex(ctx, c, false, false)
			})
		})
	case "index":
		err = cmdIndex(ctx, args)
	case "doctor":
		err = cmdDoctor(ctx, args)
	case "redact":
		err = cmdRedact(ctx, args)
	case "trash":
		err = cmdTrash(ctx, args)
	case "context":
		err = cmdContext(ctx, args)
	case "compact":
		err = cmdCompact(ctx, args)
	case "health":
		err = cmdHealth()
	case "status":
		err = cmdStatus(ctx)
	case "search":
		err = cmdSearch(ctx, args)
	case "sessions":
		err = cmdSessions(ctx, args)
	case "session":
		err = cmdSession(ctx, args)
	case "stats":
		err = cmdStats(ctx, args)
	case "sql":
		err = cmdSQL(ctx, args)
	case "mcp":
		fs := flag.NewFlagSet("mcp", flag.ExitOnError)
		noSQL := fs.Bool("no-sql", false, "omit the SQL tool")
		project := fs.String("project", "", "restrict to search and sessions for an exact working directory")
		fs.Parse(args)
		emptyScope := false
		fs.Visit(func(f *flag.Flag) {
			if f.Name == "project" && strings.TrimSpace(*project) == "" {
				emptyScope = true
			}
		})
		if fs.NArg() != 0 || emptyScope {
			err = errors.New("usage: agentlog mcp [--no-sql] [--project <exact cwd>]")
			break
		}
		err = withConfig(func(c *config.Config) error {
			if err := state.Check(config.StateDir(), c.StoreDir(), c.Machine); err != nil {
				return err
			}
			return mcpserver.Serve(ctx, c.StoreDir(), config.StateDir(), version, mcpserver.Options{NoSQL: *noSQL, NoIndex: c.SearchIndexDisabled(), Project: *project})
		})
	case "hook":
		cmdHook(ctx)
	case "ui":
		err = cmdUI(ctx, args)
	case "schedule":
		err = cmdSchedule(args)
	case "guide":
		var g string
		if g, err = skills.Text("agentlog-setup"); err == nil {
			fmt.Print(g)
		}
	case "keys":
		err = cmdKeys(ctx, args)
	case "connect":
		err = cmdConnect(ctx, args)
	case "install-skill":
		err = cmdInstallSkill(args)
	case "version", "--version", "-v":
		fmt.Println("agentlog", version)
	case "help", "-h", "--help":
		fmt.Print(usage)
	default:
		fmt.Fprintf(os.Stderr, "unknown command %q\n\n%s", cmd, usage)
		os.Exit(2)
	}
	if err != nil {
		fmt.Fprintln(os.Stderr, "agentlog:", err)
		if errors.Is(err, errPartial) {
			os.Exit(3)
		}
		os.Exit(1)
	}
}

func withConfig(fn func(*config.Config) error) error {
	c, err := config.Load()
	if err != nil {
		return err
	}
	defer redact.CloseFilters()
	return fn(c)
}

func locked(fn func() error) error {
	l, err := state.Acquire(config.StateDir())
	if errors.Is(err, state.ErrLocked) {
		fmt.Fprintln(os.Stderr, "agentlog: another run is active; exiting")
		return nil
	}
	if err != nil {
		return err
	}
	defer l.Release()
	return fn()
}

func againNote() string { return filepath.Join(config.StateDir(), "sync.again") }

// syncLocked runs a sync. When another run is active, it leaves a note and returns, and the
// active sync goes again, so the lines written since it started are not left waiting.
func syncLocked(fn func() error) error {
	again := againNote()
	l, err := state.Acquire(config.StateDir())
	if errors.Is(err, state.ErrLocked) {
		if err := os.WriteFile(again, nil, 0o600); err != nil {
			return err
		}
		// The active run may have looked for the note just before it was written.
		l, err = state.Acquire(config.StateDir())
		if errors.Is(err, state.ErrLocked) {
			fmt.Fprintln(os.Stderr, "agentlog: another run is active; it will sync again")
			return nil
		}
	}
	for err == nil {
		os.Remove(again)
		err = fn()
		l.Release()
		if _, e := os.Stat(again); err != nil || e != nil {
			return err
		}
		l, err = state.Acquire(config.StateDir())
	}
	if errors.Is(err, state.ErrLocked) {
		return nil // a newer run took over
	}
	return err
}

func logf(quiet bool) func(string, ...any) {
	return func(f string, a ...any) {
		if !quiet {
			fmt.Printf(f+"\n", a...)
		}
	}
}

func doIngest(c *config.Config, quiet bool) error {
	if err := beginWrite(c); err != nil {
		return err
	}
	return ingestSources(c, quiet, &state.Health{})
}

func ingestSources(c *config.Config, quiet bool, h *state.Health) error {
	r, err := ingest.Run(c, nil)
	if err != nil {
		return err
	}
	if !quiet || r.Rows > 0 {
		fmt.Printf("%s ingest: %d new rows from %d files in %s\n", stamp(), r.Rows, r.Files, r.Took.Round(time.Millisecond))
	}
	// A database that cannot be read must not stop the backup of the transcript files.
	n, err := ingest.Databases(c)
	if err != nil {
		r.Skipped = append(r.Skipped, err)
	}
	if n > 0 {
		fmt.Printf("%s ingest: %d new rows from databases\n", stamp(), n)
	}
	h.Skipped = len(r.Skipped)
	if h.Skipped > 0 {
		return fmt.Errorf("%w (%d issues): %w", errPartial, h.Skipped, errors.Join(r.Skipped...))
	}
	return nil
}

func stamp() string { return time.Now().Format("2006-01-02 15:04:05") }

func cmdCompact(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("compact", flag.ExitOnError)
	repack := fs.Bool("repack", false, "also rewrite merged files of older versions so that they take less space")
	months := parseInterspersed(fs, args)
	return withConfig(func(c *config.Config) error {
		return locked(func() error {
			if err := beginWrite(c); err != nil {
				return err
			}
			if err := doCompact(c, months, false); err != nil {
				return err
			}
			if *repack {
				before, after, err := store.Repack(ownMonths(c, months, false), logf(false))
				if err != nil {
					return err
				}
				if before == 0 {
					fmt.Println("nothing to repack")
				} else {
					fmt.Printf("repacked: %.2f GiB -> %.2f GiB\n", float64(before)/(1<<30), float64(after)/(1<<30))
				}
			}
			return doIndex(ctx, c, false, false)
		})
	})
}

func doCompact(c *config.Config, months []string, onlyFinished bool) error {
	return store.Compact(ownMonths(c, months, onlyFinished), logf(false))
}

// ownMonths are this machine's partition folders of the given months, or of all.
func ownMonths(c *config.Config, months []string, onlyFinished bool) []string {
	cur := time.Now().UTC().Format("2006-01")
	var sel []string
	for _, d := range store.OwnDirs(c.StoreDir(), c.Machine) {
		m := strings.TrimPrefix(filepath.Base(d), "month=")
		if len(months) > 0 && !contains(months, m) {
			continue
		}
		if onlyFinished && m == cur {
			continue
		}
		sel = append(sel, d)
	}
	return sel
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

// restoreMarker exists while the store can hold restored files that are not checked yet.
func restoreMarker() string { return filepath.Join(config.StateDir(), "restore.pending") }

// beforeRestore runs before pull brings back files of this machine. They may have been backed up
// before a rules change or a purge, so both have to look at the store again.
func beforeRestore() error {
	if err := os.MkdirAll(config.StateDir(), 0o700); err != nil {
		return err
	}
	if err := os.WriteFile(restoreMarker(), nil, 0o600); err != nil {
		return err
	}
	for _, m := range []string{redactMarker(), purgeMarker()} {
		if err := os.Remove(m); err != nil && !os.IsNotExist(err) {
			return err
		}
	}
	return nil
}

// finishRestore purges and redacts the store if files were restored since it last did.
func finishRestore(c *config.Config, quiet bool) error {
	if _, err := os.Stat(restoreMarker()); os.IsNotExist(err) {
		return nil
	}
	if err := doPurge(c); err != nil {
		return fmt.Errorf("%w: %w", errRestoreRewrite, err)
	}
	if _, err := doRedact(c, true, false, quiet); err != nil {
		return fmt.Errorf("%w: %w", errRestoreRewrite, err)
	}
	return os.Remove(restoreMarker())
}

func doS3(ctx context.Context, c *config.Config, push, pull, quiet bool) error {
	if !c.S3.Enabled {
		if !quiet {
			fmt.Println("s3: disabled in config")
		}
		return nil
	}
	cl, err := s3sync.New(ctx, c)
	if err != nil {
		return err
	}
	if err := finishRestore(c, quiet); err != nil { // of a run that was interrupted
		return err
	}
	cl.BeforeRestore = beforeRestore
	var errs []error
	if push {
		st, err := cl.Push(ctx, c.StoreDir(), c.Machine)
		if err != nil {
			errs = append(errs, fmt.Errorf("push: %w", err))
		}
		if !quiet || st.Uploaded+st.Deleted > 0 {
			fmt.Printf("%s push: %d files uploaded (%.1f MiB), %d moved to trash\n", stamp(), st.Uploaded, float64(st.Bytes)/(1<<20), st.Deleted)
		}
	}
	if pull && c.S3.Pull {
		st, err := cl.Pull(ctx, c.StoreDir(), c.Machine)
		if err != nil {
			errs = append(errs, fmt.Errorf("pull: %w", err))
		}
		if !quiet || st.Downloaded+st.Deleted > 0 {
			fmt.Printf("%s pull: %d files downloaded (%.1f MiB), %d removed\n", stamp(), st.Downloaded, float64(st.Bytes)/(1<<20), st.Deleted)
		}
		if st.Unclear > 0 {
			fmt.Printf("%s pull: %d folders left as they are, because replacing files in them was not finished\n", stamp(), st.Unclear)
		}
		if st.Restored > 0 {
			if err := finishRestore(c, quiet); err != nil {
				return err
			}
			fmt.Printf("%s pull: restored %d of this machine's files that were missing from the local store\n", stamp(), st.Restored)
		}
	}
	return errors.Join(errs...)
}

func cmdSync(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("sync", flag.ExitOnError)
	quiet := fs.Bool("quiet", false, "print only when something changed (for the scheduled job)")
	fs.Parse(args)
	return withConfig(func(c *config.Config) error {
		return syncLocked(func() error { return runSync(ctx, c, *quiet) })
	})
}

// ---------------------------------------------------------------- detect / init

type detected struct {
	Name   string `json:"name"`
	Kind   string `json:"kind"` // live or import
	Desc   string `json:"description"`
	Found  string `json:"found,omitempty"`
	Files  int    `json:"files,omitempty"`
	SizeMB int64  `json:"size_mb,omitempty"`
}

func detect() []detected {
	home := config.Home()
	var out []detected
	for _, s := range sources.LiveSources {
		files := sources.Find([]sources.Root{{Machine: "x", Dir: home}}, []string{s.Name}, nil)
		var size int64
		for _, f := range files {
			if fi, err := os.Stat(f.Path); err == nil {
				size += fi.Size()
			}
		}
		d := detected{Name: s.Name, Kind: "live", Desc: s.Desc, Files: len(files), SizeMB: size >> 20}
		if len(files) > 0 {
			d.Found = fmt.Sprintf("%d files, %d MB", len(files), size>>20)
		}
		if s.DB != "" {
			d.Found = s.Detect(home)
		}
		out = append(out, d)
	}
	for _, im := range sources.Importers {
		if _, live := sources.LiveByName(im.Name); live {
			continue
		}
		out = append(out, detected{Name: im.Name, Kind: "import", Desc: im.Desc, Found: im.Detect(home)})
	}
	return out
}

func cmdDetect(args []string) error {
	fs := flag.NewFlagSet("detect", flag.ExitOnError)
	asJSON := fs.Bool("json", false, "print JSON")
	fs.Parse(args)
	d := detect()
	if *asJSON {
		return json.NewEncoder(os.Stdout).Encode(map[string]any{"home": config.Home(), "sources": d})
	}
	fmt.Println("Live sources (read on every sync):")
	for _, x := range d {
		if x.Kind == "live" {
			fmt.Printf("  %-11s %-44s %s\n", x.Name, x.Desc, orNone(x.Found))
		}
	}
	fmt.Println("\nOne-time imports (agentlog import <name>):")
	for _, x := range d {
		if x.Kind == "import" {
			fmt.Printf("  %-11s %s\n              %s\n", x.Name, orNone(x.Found), x.Desc)
		}
	}
	return nil
}

func orNone(s string) string {
	if s == "" {
		return "not found"
	}
	return s
}

func cmdSources() {
	fmt.Println("Live sources:")
	for _, s := range sources.LiveSources {
		fmt.Printf("  %-11s %s\n              %s\n", s.Name, s.Desc, strings.Join(append(s.Globs, s.DB), "\n              "))
	}
	fmt.Println("\nImporters:")
	for _, im := range sources.Importers {
		fmt.Printf("  %-11s %s\n", im.Name, im.Desc)
	}
}

type multi []string

func (m *multi) String() string     { return strings.Join(*m, ",") }
func (m *multi) Set(v string) error { *m = append(*m, v); return nil }

func cmdInit(ctx context.Context, args []string) error {
	c, err := config.Load()
	if errors.Is(err, config.ErrNotConfigured) {
		c = config.Default()
	} else if err != nil {
		return err
	}
	fs := flag.NewFlagSet("init", flag.ExitOnError)
	dry := fs.Bool("dry-run", false, "preview sources, privacy and destinations without saving or contacting S3")
	machine := fs.String("machine", c.Machine, "fixed name of this machine (lowercase, digits, dashes); never reuse or change it")
	storeDir := fs.String("store", c.Store, "local Parquet store folder")
	src := fs.String("sources", strings.Join(c.Sources, ","), "comma-separated live sources, or \"detected\" for every source found on this machine")
	interval := fs.String("interval", c.Interval, "how often the scheduled sync runs (30m, 1h, 6h, ...)")
	s3on := fs.Bool("s3", c.S3.Enabled, "sync with an S3-compatible bucket")
	endpoint := fs.String("s3-endpoint", c.S3.Endpoint, "S3 endpoint URL (empty for AWS; https://<account>.r2.cloudflarestorage.com for R2)")
	region := fs.String("s3-region", c.S3.Region, "S3 region (auto for R2)")
	bucket := fs.String("s3-bucket", c.S3.Bucket, "bucket name")
	prefix := fs.String("s3-prefix", c.S3.Prefix, "key prefix inside the bucket")
	envFile := fs.String("s3-env-file", c.S3.EnvFile, "file with AGENTLOG_S3_ACCESS_KEY_ID and AGENTLOG_S3_SECRET_ACCESS_KEY (or R2_*/AWS_*)")
	pull := fs.Bool("s3-pull", c.S3.Pull, "download the other machines' data too")
	pathStyle := fs.Bool("s3-path-style", c.S3.PathStyle, "path-style URLs (MinIO)")
	redactSets := fs.String("redact", strings.Join(c.Redact.Presets, ","), "what to redact: secrets (the default), gitleaks, pii, comma-separated")
	check := fs.Bool("check", true, "test the bucket after writing the config")
	var copyTo, rootDirs multi
	fs.Var(&copyTo, "copy-to", "extra local backup folder (repeatable)")
	fs.Var(&rootDirs, "root-dir", "folder whose subfolders are extra homes, such as sandbox trace copies (repeatable)")
	fs.Parse(args)
	if fs.NArg() != 0 {
		return fmt.Errorf("unexpected init argument %q", fs.Arg(0))
	}
	if *machine == "" {
		h, _ := os.Hostname()
		return fmt.Errorf("--machine is required, for example --machine %s", suggestMachine(h))
	}
	if c.Machine != "" && (*machine != c.Machine || config.Expand(*storeDir) != c.StoreDir()) {
		if _, err := os.Stat(filepath.Join(config.StateDir(), "state.json")); err == nil || index.Exists(config.StateDir()) || store.HasFiles(store.Glob(c.StoreDir(), "")) {
			return errors.New("cannot change a populated archive's store or machine in place. Restore the original settings or use a new AGENTLOG_HOME and AGENTLOG_STATE")
		}
	}
	if err := state.Check(config.StateDir(), config.Expand(*storeDir), *machine); err != nil {
		return err
	}
	c.Machine, c.Store, c.Interval = *machine, *storeDir, *interval
	if *src == "detected" {
		c.Sources = nil
		for _, d := range detect() {
			if d.Kind == "live" && d.Found != "" {
				c.Sources = append(c.Sources, d.Name)
			}
		}
	} else {
		c.Sources = nil
		for _, s := range strings.Split(*src, ",") {
			if s = strings.TrimSpace(s); s == "" {
				continue
			}
			if _, ok := sources.LiveByName(s); !ok {
				return fmt.Errorf("unknown source %q (see agentlog sources)", s)
			}
			c.Sources = append(c.Sources, s)
		}
	}
	if *envFile != c.S3.EnvFile {
		c.S3.AccessKeyID, c.S3.SecretAccessKey = "", ""
		c.S3.Keychain, c.S3.KeyCommand = false, "" // the user chose the file
	}
	c.S3.Enabled, c.S3.Endpoint, c.S3.Region, c.S3.Bucket, c.S3.Prefix = *s3on, *endpoint, *region, *bucket, *prefix
	c.S3.EnvFile, c.S3.Pull, c.S3.PathStyle = *envFile, *pull, *pathStyle
	if len(copyTo) > 0 {
		c.Local.CopyTo = copyTo
	}
	if len(rootDirs) > 0 {
		c.RootDirs = rootDirs
	}
	if *redactSets != "" {
		c.Redact.Presets = strings.Split(*redactSets, ",")
	}
	if err := redact.Configure(c.Redact.Options()); err != nil {
		return err
	}
	if err := c.Validate(); err != nil {
		return err
	}
	if *dry {
		roots, errs := ingest.CheckedRoots(c)
		files, issues := sources.Discover(roots, c.Sources, nil)
		issues = append(issues, errs...)
		var size int64
		for _, f := range files {
			if fi, e := os.Stat(f.Path); e == nil {
				size += fi.Size()
			}
		}
		fmt.Printf("Preview for %s\nSources: %s (%d transcript files, %.1f MiB before compression, excluding databases)\nStore: %s\nIndex: %t, in %s\nRedaction: %d rules and %d filters\n", c.Machine, strings.Join(c.Sources, ", "), len(files), float64(size)/(1<<20), c.StoreDir(), !c.SearchIndexDisabled(), config.StateDir(), len(redact.Names()), len(c.Redact.Filters))
		fmt.Println("Allow space for the archive, search index and temporary rebuilds. Compression varies.")
		if !redact.Disabled() {
			fmt.Println("Example (built-in rules):", redact.String("Authorization: Bearer abcdefghijklmnopqrstuvwxyz0123456789"))
		}
		for _, dst := range c.Local.CopyTo {
			fmt.Println("Mirror:", dst)
		}
		if c.S3.Enabled {
			fmt.Printf("Cloud: s3://%s/%s (pull %t)\n", c.S3.Bucket, c.S3.Prefix, c.S3.Pull)
		} else {
			fmt.Println("Cloud: off")
		}
		fmt.Println("Session IDs and source references stay intact. Other sensitive text can remain. Nothing saved.")
		return errors.Join(issues...)
	}
	if err := c.Save(); err != nil {
		return err
	}
	fmt.Printf("wrote %s\n  machine %s, store %s, sources %s, every %s\n", config.Path(), c.Machine, c.Store, strings.Join(c.Sources, ","), c.Interval)
	if c.S3.Enabled && *check {
		cl, err := s3sync.New(ctx, c)
		if err == nil {
			err = cl.Check(ctx)
		}
		if err != nil {
			hint := ""
			if k, kerr := c.S3Keys(); kerr != nil || k.ID == "" {
				hint = "\nTo store its keys, run this in a terminal: agentlog keys set"
			}
			return fmt.Errorf("config saved, but the bucket check failed: %w%s", err, hint)
		}
		fmt.Printf("  s3://%s/%s: list and write OK\n", c.S3.Bucket, c.S3.Prefix)
	}
	fmt.Println("next: agentlog sync, then agentlog schedule install")
	return nil
}

func suggestMachine(h string) string {
	h = strings.ToLower(strings.TrimSuffix(h, ".local"))
	var b strings.Builder
	for _, r := range h {
		switch {
		case r >= 'a' && r <= 'z', r >= '0' && r <= '9':
			b.WriteRune(r)
		default:
			b.WriteRune('-')
		}
	}
	s := strings.Trim(b.String(), "-")
	if s == "" {
		return "laptop"
	}
	return s
}

// ---------------------------------------------------------------- status

func cmdStatus(ctx context.Context) error {
	c, err := config.Load()
	if err != nil {
		return err
	}
	h := state.ReadHealth(config.StateDir())
	fmt.Printf("sync     %s %s (skipped %d)\ningested %s\nindexed  %s\ncloud    %s\nmirrors  %s\n", h.Outcome, h.Stage, h.Skipped, orNone(h.Ingest), orNone(h.Indexed), orNone(h.Cloud), orNone(h.Mirrors))
	for _, p := range append([]string{c.StoreDir()}, c.Local.CopyTo...) {
		if fi, e := os.Stat(config.Expand(p)); e == nil && fi.Mode().Perm()&0077 != 0 && runtime.GOOS != "windows" {
			fmt.Printf("warning: %s allows group or other access. Review archive permissions.\n", p)
		}
	}
	fmt.Printf("config   %s\nmachine  %s\nstore    %s\nsources  %s\ninterval %s\nschedule %s\n", config.Path(), c.Machine, c.StoreDir(), strings.Join(c.Sources, ","), c.Interval, schedule.Status())
	if c.S3.Enabled {
		fmt.Printf("s3       s3://%s/%s (endpoint %s, pull %v)\n", c.S3.Bucket, c.S3.Prefix, orNone(c.S3.Endpoint), c.S3.Pull)
		if w := c.KeyWarning(); w != "" {
			fmt.Println("warning  " + w)
		}
	} else {
		fmt.Println("s3       disabled")
	}
	for _, d := range c.Local.CopyTo {
		fmt.Printf("copy to  %s\n", d)
	}
	q, err := store.Open(c.StoreDir())
	if err != nil {
		return err
	}
	defer q.Close()
	r, err := q.Select(ctx, `SELECT agent, machine, count(*) AS events, count(DISTINCT session_id) AS sessions,
		min(ts)::DATE AS first, max(ts)::DATE AS last FROM t GROUP BY ALL ORDER BY machine, agent`, 500, 100)
	if err != nil {
		return err
	}
	var size int64
	filepath.Walk(c.StoreDir(), func(_ string, fi os.FileInfo, err error) error {
		if err == nil && !fi.IsDir() && strings.HasSuffix(fi.Name(), ".parquet") {
			size += fi.Size()
		}
		return nil
	})
	fmt.Printf("\n%s\nlocal store: %.2f GiB\n", r.Markdown(), float64(size)/(1<<30))
	return nil
}

// ---------------------------------------------------------------- query commands

func filterFlags(fs *flag.FlagSet) *store.Filter {
	f := &store.Filter{}
	fs.StringVar(&f.Agent, "agent", "", "agent (claude, codex, cursor, pi, ...)")
	fs.StringVar(&f.Machine, "machine", "", "machine id, or prefix*")
	fs.StringVar(&f.Project, "project", "", "substring of the working folder")
	fs.StringVar(&f.Branch, "branch", "", "git branch")
	fs.StringVar(&f.Since, "since", "", "YYYY-MM-DD or a duration such as 7d")
	fs.StringVar(&f.Until, "until", "", "YYYY-MM-DD")
	fs.BoolVar(&f.Subagents, "subagents", false, "include subagents and automatic sessions")
	return f
}

func openQuery() (*store.Query, error) {
	c, err := config.Load()
	if err != nil {
		return nil, err
	}
	if err := state.Check(config.StateDir(), c.StoreDir(), c.Machine); err != nil {
		return nil, err
	}
	return store.Open(c.StoreDir())
}

// printResult returns a printer, so it can wrap a (result, error) call directly.
func printResult(asJSON bool) func(*store.Result, error) error {
	return func(r *store.Result, err error) error {
		if err != nil {
			return err
		}
		if asJSON {
			return json.NewEncoder(os.Stdout).Encode(r)
		}
		fmt.Print(r.Markdown())
		return nil
	}
}

// parseInterspersed lets flags follow positional words (agentlog search foo --agent codex).
func parseInterspersed(fs *flag.FlagSet, args []string) []string {
	var pos []string
	for {
		fs.Parse(args)
		args = fs.Args()
		if len(args) == 0 {
			return pos
		}
		pos = append(pos, args[0])
		args = args[1:]
	}
}

// reader returns the search index reader, or nil when no index has been built.
func reader() *index.Reader {
	if !index.Exists(config.StateDir()) {
		return nil
	}
	c, err := config.Load()
	if err != nil || c.SearchIndexDisabled() || !index.Ready(config.StateDir()) || state.Check(config.StateDir(), c.StoreDir(), c.Machine) != nil {
		return nil
	}
	return index.NewReader(config.StateDir(), c.StoreDir())
}

func cmdSearch(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("search", flag.ExitOnError)
	f := filterFlags(fs)
	limit := fs.Int("limit", 20, "maximum hits")
	skipCounts := fs.Bool("skip-counts", false, "skip exact index totals for broad searches")
	perSession := fs.Int("per-session", 3, "hits per session (0 = no limit)")
	tools := fs.Bool("tools", false, "also search tool calls and output")
	anyWord := fs.Bool("any", false, "match any word instead of all")
	sortBy := fs.String("sort", "", "hybrid (relevance with a mild boost for recent), relevance, or recent")
	session := fs.String("session", "", "only this session (id or prefix)")
	scan := fs.Bool("scan", false, "scan the whole store instead of the index (finds text the index cuts, slow)")
	asJSON := fs.Bool("json", false, "print JSON")
	words := parseInterspersed(fs, args)
	query := strings.Join(words, " ")
	if r := reader(); r != nil && !*scan {
		defer r.Close()
		return printResult(*asJSON)(r.Search(ctx, query, *f, index.Options{SkipCounts: *skipCounts, Tools: *tools, Any: *anyWord, Sort: *sortBy,
			Session: *session, Limit: *limit, Snippet: 24, PerSession: *perSession}))
	}
	q, err := openQuery()
	if err != nil {
		return err
	}
	defer q.Close()
	return printResult(*asJSON)(q.Scan(ctx, query, *f, *limit, store.ScanOptions{Session: *session, Tools: *tools, Any: *anyWord, PerSession: *perSession, Sort: *sortBy}))
}

func cmdSessions(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("sessions", flag.ExitOnError)
	f := filterFlags(fs)
	limit := fs.Int("limit", 20, "maximum sessions")
	tools := fs.Bool("tools", false, "with words: also match tool calls and output")
	asJSON := fs.Bool("json", false, "print JSON")
	words := parseInterspersed(fs, args)
	if r := reader(); r != nil {
		defer r.Close()
		return printResult(*asJSON)(r.Sessions(ctx, strings.Join(words, " "), *f, *limit, *tools))
	}
	q, err := openQuery()
	if err != nil {
		return err
	}
	defer q.Close()
	if len(words) > 0 {
		return printResult(*asJSON)(q.Scan(ctx, strings.Join(words, " "), *f, *limit, store.ScanOptions{Tools: *tools, PerSession: 1}))
	}
	return printResult(*asJSON)(q.Sessions(ctx, strings.Join(words, " "), *f, *limit))
}

func cmdStats(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("stats", flag.ExitOnError)
	f := filterFlags(fs)
	by := fs.String("by", "agent", "group by, comma-separated: "+strings.Join(index.Dimensions, ", "))
	asCSV := fs.Bool("csv", false, "print CSV")
	asJSON := fs.Bool("json", false, "print JSON")
	fs.Parse(args)
	r := reader()
	if r == nil {
		return errors.New("no search index yet: run `agentlog sync` or `agentlog index`")
	}
	defer r.Close()
	res, err := r.Stats(ctx, strings.Split(*by, ","), *f)
	if err == nil && *asCSV {
		return index.WriteCSV(os.Stdout, res)
	}
	return printResult(*asJSON)(res, err)
}

func cmdSession(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("session", flag.ExitOnError)
	offset := fs.Int("offset", 0, "events to skip")
	limit := fs.Int("limit", 100, "events to print")
	maxText := fs.Int("max-text", 2000, "characters per event")
	tools := fs.Bool("tools", false, "include tool calls and output")
	all := fs.Bool("all", false, "every stored event, from the store (metadata too, full text)")
	asJSON := fs.Bool("json", false, "print JSON")
	pos := parseInterspersed(fs, args)
	if len(pos) != 1 {
		return errors.New("usage: agentlog session <session-id>")
	}
	if r := reader(); r != nil && !*all {
		defer r.Close()
		return printResult(*asJSON)(r.Session(ctx, pos[0], *offset, *limit, *maxText, *tools))
	}
	q, err := openQuery()
	if err != nil {
		return err
	}
	defer q.Close()
	return printResult(*asJSON)(q.Session(ctx, pos[0], *offset, *limit, *maxText, *all, *tools))
}

func cmdContext(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("context", flag.ExitOnError)
	before := fs.Int("before", 4, "messages before the hit")
	after := fs.Int("after", 4, "messages after the hit")
	maxText := fs.Int("max-text", 2000, "characters per event")
	tools := fs.Bool("tools", false, "include tool calls and output")
	asJSON := fs.Bool("json", false, "print JSON")
	pos := parseInterspersed(fs, args)
	if len(pos) != 2 {
		return errors.New("usage: agentlog context <session-id> <ref>   (both from agentlog search)")
	}
	r := reader()
	if r == nil {
		return errors.New("no search index yet: run agentlog index")
	}
	defer r.Close()
	return printResult(*asJSON)(r.Context(ctx, pos[0], pos[1], *before, *after, *maxText, *tools))
}

func cmdDoctor(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("doctor", flag.ExitOnError)
	copies := fs.Bool("copies", false, "compare every local mirror and owned S3 object byte for byte (downloads data)")
	list := fs.Int("list", 20, "files to list per problem")
	fs.Parse(args)
	return withConfig(func(c *config.Config) error {
		rep, err := doctor.Run(ctx, c)
		if err != nil {
			return err
		}
		fmt.Print(rep.Markdown(*list))
		if *copies {
			if err := doctor.CheckCopies(ctx, c); err != nil {
				return fmt.Errorf("%w: %w", errPartial, err)
			}
			fmt.Println("All configured copies match.")
		}
		if len(rep.Missing)+len(rep.Duplicated)+rep.IndexStale > 0 || (!c.SearchIndexDisabled() && rep.Index == nil) {
			return errPartial
		}
		return nil
	})
}

func cmdSQL(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("sql", flag.ExitOnError)
	maxRows := fs.Int("max-rows", 200, "maximum rows")
	maxCell := fs.Int("max-cell", 2000, "characters per value")
	asJSON := fs.Bool("json", false, "print JSON")
	pos := parseInterspersed(fs, args)
	if len(pos) == 0 {
		return errors.New(`usage: agentlog sql "SELECT ... FROM t ..."`)
	}
	q, err := openQuery()
	if err != nil {
		return err
	}
	defer q.Close()
	return printResult(*asJSON)(q.Select(ctx, strings.Join(pos, " "), *maxRows, *maxCell))
}

func cmdIndex(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("index", flag.ExitOnError)
	rebuild := fs.Bool("rebuild", false, "delete the index and build it again")
	fs.Parse(args)
	return withConfig(func(c *config.Config) error {
		return locked(func() error {
			if c.SearchIndexDisabled() {
				return errors.New("index disabled in config")
			}
			if err := state.Bind(config.StateDir(), c.StoreDir(), c.Machine); err != nil {
				return err
			}
			return doIndex(ctx, c, *rebuild, false)
		})
	})
}

func doIndex(ctx context.Context, c *config.Config, rebuild, quiet bool) error {
	if c.SearchIndexDisabled() {
		return nil
	}
	st, err := index.Update(ctx, c.StoreDir(), config.StateDir(), rebuild)
	if err != nil {
		return fmt.Errorf("index: %w", err)
	}
	if !quiet || st.Added+st.Removed > 0 {
		fmt.Printf("%s index: %d store files added, %d dropped, %d events, %d new texts in %s\n",
			stamp(), st.Added, st.Removed, st.Docs, st.Texts, st.Took.Round(time.Millisecond))
	}
	return nil
}

// ---------------------------------------------------------------- schedule / skills

func cmdSchedule(args []string) error {
	if len(args) != 1 {
		return errors.New("usage: agentlog schedule install|remove|status")
	}
	switch args[0] {
	case "install":
		return withConfig(func(c *config.Config) error {
			d, _ := c.IntervalDuration()
			exe, err := os.Executable()
			if err != nil {
				return err
			}
			if exe, err = filepath.EvalSymlinks(exe); err != nil {
				return err
			}
			msg, err := schedule.Install(schedule.StablePath(exe), d, filepath.Join(config.StateDir(), "logs"))
			if err == nil {
				fmt.Println("installed:", msg)
			}
			return err
		})
	case "remove":
		msg, err := schedule.Uninstall()
		if err == nil {
			fmt.Println(msg)
		}
		return err
	case "status":
		fmt.Println(schedule.Status())
		return nil
	}
	return fmt.Errorf("unknown schedule command %q", args[0])
}

func cmdInstallSkill(args []string) error {
	fs := flag.NewFlagSet("install-skill", flag.ExitOnError)
	dirs := fs.String("dirs", "~/.agents/skills,~/.claude/skills", "comma-separated skill folders")
	fs.Parse(args)
	names, err := skills.Names()
	if err != nil {
		return err
	}
	sort.Strings(names)
	for _, d := range strings.Split(*dirs, ",") {
		d = config.Expand(strings.TrimSpace(d))
		for _, n := range names {
			dst := filepath.Join(d, n)
			if err := skills.Write(n, dst); err != nil {
				return err
			}
			fmt.Println("wrote", filepath.Join(dst, "SKILL.md"))
		}
	}
	return nil
}
