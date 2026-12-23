package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/happytoolin/agentlog/internal/config"
	"github.com/happytoolin/agentlog/internal/schedule"
	"github.com/happytoolin/agentlog/plugin/skills"
	"github.com/tidwall/gjson"
	"github.com/tidwall/sjson"
)

const pluginID = "agentlog@agentlog"

// agentTarget is an agent that connect can give access to the archive: through the plugin
// if it has plugins, else through files. Every folder is below the home folder.
type agentTarget struct {
	ID, Name string
	Dirs     []string // one of them exists when the agent is used here

	CLI       string // the program that installs the plugin
	List      []string
	Installed func(out string) bool
	Install   [][]string
	Copies    []string // skill folders that the agent also reads, so a copy there shows twice
	After     string   // what the user still has to do

	Skills string // a skill folder
	MCP    string // a JSON file with "mcpServers"
}

var agentTargets = []agentTarget{
	{ID: "claude", Name: "Claude Code", Dirs: []string{".claude"}, CLI: "claude",
		List:      []string{"plugin", "list", "--json"},
		Installed: func(out string) bool { return gjson.Get(out, `#(id=="`+pluginID+`")`).Exists() },
		Install:   [][]string{{"plugin", "marketplace", "add", "happytoolin/agentlog"}, {"plugin", "install", pluginID}},
		Copies:    []string{".claude/skills"}},
	{ID: "codex", Name: "Codex", Dirs: []string{".codex"}, CLI: "codex",
		// Without -m it also asks remote marketplaces, which can take minutes.
		List:      []string{"plugin", "list", "-m", "agentlog", "--json"},
		Installed: func(out string) bool { return gjson.Get(out, `installed.#(pluginId=="`+pluginID+`")`).Exists() },
		Install:   [][]string{{"plugin", "marketplace", "add", "happytoolin/agentlog"}, {"plugin", "add", pluginID}},
		Copies:    []string{".codex/skills", ".agents/skills"},
		After:     "In Codex, open /hooks once and approve the agentlog hooks. It skips them until you do."},
	{ID: "droid", Name: "Factory Droid", Dirs: []string{".factory"}, CLI: "droid",
		List:      []string{"plugin", "list"},
		Installed: func(out string) bool { return strings.Contains(out, pluginID) },
		Install:   [][]string{{"plugin", "marketplace", "add", "https://github.com/happytoolin/agentlog"}, {"plugin", "install", pluginID}},
		Copies:    []string{".factory/skills"}},
	{ID: "cursor", Name: "Cursor", Dirs: []string{".cursor"}, Skills: ".cursor/skills", MCP: ".cursor/mcp.json"},
	{ID: "pi", Name: "pi", Dirs: []string{".pi/agent"}, Skills: ".pi/agent/skills", MCP: ".pi/agent/mcp.json"},
	{ID: "copilot", Name: "GitHub Copilot", Dirs: []string{".copilot",
		"Library/Application Support/Code/User/globalStorage/github.copilot-chat",
		".config/Code/User/globalStorage/github.copilot-chat",
		"AppData/Roaming/Code/User/globalStorage/github.copilot-chat"}, Skills: ".copilot/skills"},
	{ID: "opencode", Name: "OpenCode", Dirs: []string{".config/opencode", ".local/share/opencode"}, Skills: ".config/opencode/skills"},
	{ID: "zcode", Name: "Z Code", Dirs: []string{".zcode"}, Skills: ".zcode/skills"},
}

// connectStep is what connect found for one agent.
type connectStep struct {
	agentTarget
	todo []string // what it will add; none when the agent is connected
	err  error    // why it cannot
}

func (a agentTarget) found(home string) bool {
	return slices.ContainsFunc(a.Dirs, func(d string) bool {
		fi, err := os.Stat(filepath.Join(home, d))
		return err == nil && fi.IsDir()
	})
}

// check looks at what the agent has and changes nothing.
func (a agentTarget) check(ctx context.Context, home string) connectStep {
	st := connectStep{agentTarget: a}
	if a.CLI != "" {
		if _, err := exec.LookPath(a.CLI); err != nil {
			st.err = fmt.Errorf("the %s command is not on the PATH", a.CLI)
			return st
		}
		// An error here can mean that it does not know the marketplace yet.
		if out, _, _ := a.run(ctx, 30*time.Second, a.List); !a.Installed(out) {
			st.todo = append(st.todo, "plugin")
		}
		return st
	}
	names, err := skills.Names()
	if err != nil {
		st.err = err
		return st
	}
	if slices.ContainsFunc(names, func(n string) bool { return !skills.Current(n, filepath.Join(home, a.Skills, n)) }) {
		st.todo = append(st.todo, "skills")
	}
	if a.MCP != "" {
		p := filepath.Join(home, a.MCP)
		if b, err := readMCP(p); err != nil {
			st.err = err
		} else if !gjson.GetBytes(b, "mcpServers.agentlog").Exists() {
			st.todo = append(st.todo, "MCP server")
		}
	}
	return st
}

func (st connectStep) apply(ctx context.Context, home, exe string) error {
	for _, what := range st.todo {
		switch what {
		case "plugin":
			var failed []error
			for i, args := range st.Install {
				out, warnings, err := st.run(ctx, 3*time.Minute, args)
				if err == nil {
					continue
				}
				failed = append(failed, fmt.Errorf("%s %s: %w\n%s", st.CLI, strings.Join(args, " "), err, strings.TrimSpace(warnings+out)))
				if i == len(st.Install)-1 { // adding a marketplace twice is an error in some versions
					return errors.Join(failed...)
				}
			}
			if again := st.check(ctx, home); len(again.todo) > 0 {
				return fmt.Errorf("%s says it installed the plugin but does not list it", st.CLI)
			}
		case "skills":
			names, err := skills.Names()
			if err != nil {
				return err
			}
			for _, n := range names {
				if err := skills.Write(n, filepath.Join(home, st.Skills, n)); err != nil {
					return err
				}
			}
		case "MCP server":
			if err := addMCP(filepath.Join(home, st.MCP), exe); err != nil {
				return err
			}
		}
	}
	return nil
}

func (a agentTarget) run(ctx context.Context, limit time.Duration, args []string) (stdout, stderr string, err error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	cmd := exec.CommandContext(ctx, a.CLI, args...)
	cmd.WaitDelay = time.Second
	var out, warnings strings.Builder // apart: a warning would break the JSON
	cmd.Stdout, cmd.Stderr = &out, &warnings
	err = cmd.Run()
	if ctx.Err() == context.DeadlineExceeded {
		err = fmt.Errorf("no answer after %s", limit)
	}
	return out.String(), warnings.String(), err
}

// readMCP reads an MCP config. A missing or empty file is an empty config.
func readMCP(path string) ([]byte, error) {
	b, err := os.ReadFile(path)
	if err != nil && !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	if len(strings.TrimSpace(string(b))) == 0 {
		return []byte("{}\n"), nil
	}
	if !gjson.ValidBytes(b) || !gjson.ParseBytes(b).IsObject() {
		return nil, fmt.Errorf("%s is not plain JSON; add the server by hand: command agentlog, argument mcp", path)
	}
	return b, nil
}

// addMCP adds the MCP server to a config and leaves the rest of the file as it is.
func addMCP(path, exe string) error {
	b, err := readMCP(path)
	if err != nil {
		return err
	}
	fresh := !gjson.GetBytes(b, "@this|@keys|0").Exists()
	for _, kv := range [][2]any{{"command", exe}, {"args", []string{"mcp"}}} {
		if b, err = sjson.SetBytes(b, "mcpServers.agentlog."+kv[0].(string), kv[1]); err != nil {
			return err
		}
	}
	if fresh {
		var nice bytes.Buffer
		if json.Indent(&nice, b, "", "  ") == nil {
			b = nice.Bytes()
		}
	}
	mode := os.FileMode(0o600) // these files can hold keys
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
		if fi, err := os.Stat(path); err == nil {
			mode = fi.Mode().Perm()
		}
	} else if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	tmp := path + ".agentlog-new"
	if err := os.WriteFile(tmp, b, mode); err != nil {
		return err
	}
	return os.Rename(tmp, path)
}

func cmdConnect(ctx context.Context, args []string) error {
	fs := flag.NewFlagSet("connect", flag.ExitOnError)
	dry := fs.Bool("dry-run", false, "preview changes without installing anything")
	yes := fs.Bool("yes", false, "do not ask first")
	var ids []string
	for _, a := range agentTargets {
		ids = append(ids, a.ID)
	}
	fs.Usage = func() {
		fmt.Fprintf(os.Stderr, `usage: agentlog connect [agent...] [--yes]

Lets the agents on this machine use the archive. Claude Code, Codex and Factory Droid get
the agentlog plugin; the others get the skills, and Cursor and pi also the MCP server.
It shows what it will add and asks first. Run it again after an update of agentlog.

Agents: %s (default: every one found)

`, strings.Join(ids, ", "))
		fs.PrintDefaults()
	}
	var only []string
	for fs.Parse(args); fs.NArg() > 0; fs.Parse(args) {
		if !slices.Contains(ids, fs.Arg(0)) {
			return fmt.Errorf("unknown agent %q: use %s", fs.Arg(0), strings.Join(ids, ", "))
		}
		only = append(only, fs.Arg(0))
		args = fs.Args()[1:]
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	return planConnect(ctx, config.Home(), schedule.StablePath(exe), only, *yes, *dry)
}

func connect(ctx context.Context, home, exe string, only []string, yes bool) error {
	return planConnect(ctx, home, exe, only, yes, false)
}
func planConnect(ctx context.Context, home, exe string, only []string, yes, dry bool) error {
	var steps []connectStep
	for _, a := range agentTargets {
		if slices.Contains(only, a.ID) || len(only) == 0 && a.found(home) {
			steps = append(steps, connectStep{agentTarget: a})
		}
	}
	if len(steps) == 0 {
		fmt.Println("No agent found that agentlog can connect to.")
		return nil
	}
	var wg sync.WaitGroup
	for i := range steps {
		wg.Go(func() { steps[i] = steps[i].check(ctx, home) })
	}
	wg.Wait()

	work := false
	for _, st := range steps {
		state := "connected"
		switch {
		case st.err != nil:
			state = "skipped: " + st.err.Error()
		case len(st.todo) > 0:
			state = "add the " + strings.Join(st.todo, " and the ")
			work = true
		}
		fmt.Printf("  %-15s %s\n", st.Name, state)
	}
	if work {
		fmt.Println("Connected agents can read archive history across projects and machines, including tool output.")
	}
	if dry {
		return nil
	}
	if work && !yes {
		fmt.Print("\nConnect these agents? [Y/n] ")
		line, err := bufio.NewReader(os.Stdin).ReadString('\n')
		answer := strings.ToLower(strings.TrimSpace(line))
		if err != nil && answer == "" {
			fmt.Println("\nNothing changed. To connect them without a question: agentlog connect --yes")
			return nil
		}
		if answer != "" && answer != "y" && answer != "yes" {
			fmt.Println("Nothing changed. Run agentlog connect when you want to.")
			return nil
		}
	}
	if work {
		fmt.Println()
	}

	var failed []error
	var notes []string
	for _, st := range steps {
		if st.err != nil {
			continue
		}
		if len(st.todo) > 0 {
			if err := st.apply(ctx, home, exe); err != nil {
				fmt.Printf("  %-15s failed\n", st.Name)
				failed = append(failed, fmt.Errorf("%s: %w", st.Name, err))
				continue
			}
			fmt.Printf("  %-15s connected\n", st.Name)
			if st.After != "" {
				notes = append(notes, st.After)
			}
		}
		for _, d := range st.Copies {
			if p := filepath.Join(home, d, "agentlog"); st.CLI != "" && exists(p) {
				notes = append(notes, fmt.Sprintf("%s has the plugin and also reads the older copy in %s, so the skill shows twice there.", st.Name, p))
			}
		}
	}
	if work && len(failed) == 0 {
		notes = append([]string{"Restart the agents that are open."}, notes...)
	}
	if len(notes) > 0 {
		fmt.Println("\n" + strings.Join(notes, "\n"))
	}
	return errors.Join(failed...)
}

func exists(p string) bool {
	_, err := os.Stat(p)
	return err == nil
}
