package sources

import (
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"strings"
)

// orcaDirs are the places of Orca's data folder on macOS, Linux and Windows.
var orcaDirs = []string{"Library/Application Support/orca", ".config/orca", "AppData/Roaming/orca"}

// orcaRel is Orca's record of the workers that agents start, on this system.
var orcaRel = orcaDir() + "/orchestration.db"

func orcaDir() string {
	switch runtime.GOOS {
	case "darwin":
		return orcaDirs[0]
	case "windows":
		return orcaDirs[2]
	}
	return orcaDirs[1]
}

// orcaGlobs puts patterns under each of Orca's data folders. Orca runs the normal agents,
// but gives accounts that are added to it a home of their own there.
func orcaGlobs(patterns ...string) []string {
	var out []string
	for _, d := range orcaDirs {
		for _, p := range patterns {
			out = append(out, d+"/"+p)
		}
	}
	return out
}

// OrcaType is the type of the rows that say which Orca worker a session is.
const OrcaType = "orca/worker"

// OrcaSource is the source column of these rows.
const OrcaSource = "orca/orchestration.db#workers"

func detectOrca(home string) string {
	if _, err := os.Stat(filepath.Join(home, orcaRel)); err != nil {
		return ""
	}
	return "links between workers"
}

// OrcaLinks reads the sessions of the workers that Orca's orchestration started, and the
// worker that started each. Orca does not record the session of a coordinator that is not
// a worker itself, so those workers have a task and a run but no parent.
func OrcaLinks(home string) ([]Link, error) {
	p := filepath.Join(home, orcaRel)
	if _, err := os.Stat(p); err != nil {
		return nil, nil
	}
	db, err := openDB(p)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	t := tables(db)
	for _, n := range []string{"worker_terminal_resources", "dispatch_contexts", "tasks", "runs"} {
		if !t[n] {
			return nil, nil // another version of Orca
		}
	}
	type worker struct {
		Link
		parent string // dispatch
		pane   string
	}
	var workers []worker
	byDispatch, byPane := map[string]Session{}, map[string]Session{}
	err = rowMaps(db, `SELECT w.owner_dispatch_id dispatch, w.resume_session ses, w.pane_key pane, d.creator_dispatch_id parent,
		d.creator_pane_key parent_pane, coalesce(t.task_title, t.display_name) title, r.id run, r.objective objective
		FROM worker_terminal_resources w JOIN dispatch_contexts d ON d.id = w.owner_dispatch_id
		LEFT JOIN tasks t ON t.id = d.task_id LEFT JOIN runs r ON r.id = d.run_id
		WHERE w.resume_session IS NOT NULL ORDER BY w.created_at, w.id`, nil, func(m map[string]any) error {
		var in struct {
			Agent    string `json:"agent"`
			Provider struct {
				ID         string `json:"id"`
				Transcript string `json:"transcriptPath"`
				Cwd        string `json:"cwd"`
			} `json:"providerSession"`
		}
		if json.Unmarshal([]byte(s(m["ses"])), &in) != nil {
			return nil
		}
		ses, ok := orcaSession(in.Agent, in.Provider.ID, in.Provider.Transcript)
		if !ok {
			return nil
		}
		byDispatch[s(m["dispatch"])] = ses
		if pane := s(m["pane"]); pane != "" {
			byPane[pane] = ses
		}
		workers = append(workers, worker{Link{Session: ses, Cwd: in.Provider.Cwd, Worker: s(m["dispatch"]), Title: s(m["title"]),
			Relationship: "subagent", ParentThread: s(m["parent"]), RootThread: s(m["run"]), Objective: s(m["objective"])}, s(m["parent"]), s(m["parent_pane"])})
		return nil
	})
	if err != nil {
		return nil, err
	}
	seen := map[Session]bool{}
	var out []Link
	for _, w := range workers {
		if seen[w.Session] {
			continue
		}
		seen[w.Session] = true
		parent, ok := byDispatch[w.parent]
		if !ok {
			parent, ok = byPane[w.pane]
		}
		if ok && parent != w.Session {
			w.Parent = &parent
		}
		out = append(out, w.Link)
	}
	return out, nil
}

// orcaSession maps a session as Orca records it to the agent and session id in the store.
// The transcript's name wins, because Claude Code can write a session under another id.
func orcaSession(agent, id, transcript string) (Session, bool) {
	stem := strings.TrimSuffix(filepath.Base(filepath.ToSlash(transcript)), ".jsonl")
	switch agent {
	case "claude":
		if transcript != "" {
			id = stem
		}
	case "pi":
		return t3Session("pi", id)
	case "codex", "cursor", "opencode", "droid", "copilot", "zcode":
	default:
		return Session{}, false // an agent that agentlog does not read
	}
	return Session{agent, id}, id != ""
}
