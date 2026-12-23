package sources

import (
	"os"
	"path/filepath"
	"strings"
)

const t3Rel = ".t3/userdata/statev2.sqlite"

// T3Source is the source column of T3 link rows.
const T3Source = t3Rel + "#threads"

// T3Type is the type of the rows that say which T3 Code thread a session belongs to.
const T3Type = "t3/thread"

// Session names a session in the store.
type Session struct {
	Agent string `json:"agent"`
	ID    string `json:"session"`
}

// Link describes one agent session that T3 Code or Orca runs. They start the normal agents,
// which write their own transcripts; only they know which session started which.
type Link struct {
	Session      `json:"-"`
	Cwd          string   `json:"-"`
	Branch       string   `json:"-"`
	Thread       string   `json:"t3_thread,omitempty"`
	Worker       string   `json:"orca_worker,omitempty"`
	Title        string   `json:"title,omitempty"`
	Relationship string   `json:"relationship,omitempty"` // subagent or fork
	Parent       *Session `json:"parent,omitempty"`
	ParentThread string   `json:"parent_thread,omitempty"`
	RootThread   string   `json:"root_thread,omitempty"`
	Objective    string   `json:"objective,omitempty"`
}

func detectT3(home string) string {
	if _, err := os.Stat(filepath.Join(home, t3Rel)); err != nil {
		return ""
	}
	return "links between threads"
}

// t3Session maps a provider's own thread id to the agent and session id in the store.
func t3Session(driver, id string) (Session, bool) {
	switch driver {
	case "claudeAgent":
		return Session{"claude", id}, id != ""
	case "cursor":
		return Session{"cursor", strings.TrimPrefix(id, "agent-")}, id != ""
	case "pi": // the path of the transcript: <time>_<session id>.jsonl
		stem := strings.TrimSuffix(filepath.Base(filepath.ToSlash(id)), ".jsonl")
		if i := strings.LastIndexByte(stem, '_'); i >= 0 {
			stem = stem[i+1:]
		}
		return Session{"pi", stem}, id != ""
	}
	return Session{driver, id}, driver != "" && id != ""
}

// T3Links reads the sessions of T3 Code's threads and their parents. It does not read
// T3's own copies of the messages.
func T3Links(home string) ([]Link, error) {
	p := filepath.Join(home, t3Rel)
	if _, err := os.Stat(p); err != nil {
		return nil, nil
	}
	db, err := openDB(p)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	const pre = "orchestration_v2_projection_"
	t := tables(db)
	for _, n := range []string{"threads", "provider_threads", "subagents", "runs"} {
		if !t[pre+n] {
			return nil, nil // another version of T3 Code
		}
	}
	type thread struct{ title, parent, root, rel, cwd, branch string }
	threads := map[string]thread{}
	err = rowMaps(db, `SELECT thread_id, title, json_extract(payload_json, '$.lineage.parentThreadId') parent,
		json_extract(payload_json, '$.lineage.rootThreadId') root, json_extract(payload_json, '$.lineage.relationshipToParent') rel,
		json_extract(payload_json, '$.worktreePath') cwd, json_extract(payload_json, '$.branch') branch FROM `+pre+`threads`, nil,
		func(m map[string]any) error {
			threads[s(m["thread_id"])] = thread{s(m["title"]), s(m["parent"]), s(m["root"]), s(m["rel"]), s(m["cwd"]), s(m["branch"])}
			return nil
		})
	if err != nil {
		return nil, err
	}
	type link struct {
		thread string
		ses    Session
	}
	var links []link
	byProvider := map[string]Session{}
	last := map[string]Session{} // the latest session of a thread
	err = rowMaps(db, `SELECT provider_thread_id, thread_id, driver, json_extract(payload_json, '$.nativeThreadRef.nativeId') native
		FROM `+pre+`provider_threads ORDER BY updated_at, provider_thread_id`, nil, func(m map[string]any) error {
		ses, ok := t3Session(s(m["driver"]), s(m["native"]))
		if !ok {
			return nil
		}
		id := s(m["thread_id"])
		byProvider[s(m["provider_thread_id"])] = ses
		last[id] = ses
		links = append(links, link{id, ses})
		return nil
	})
	if err != nil {
		return nil, err
	}
	// The run that started a helper names the exact session, also when its thread has
	// switched sessions since.
	starter := map[string]Session{}
	err = rowMaps(db, `SELECT a.child_thread_id child, r.provider_thread_id pt FROM `+pre+`subagents a
		JOIN `+pre+`runs r ON r.run_id = a.run_id WHERE a.child_thread_id IS NOT NULL ORDER BY a.started_at DESC`, nil,
		func(m map[string]any) error {
			if ses, ok := byProvider[s(m["pt"])]; ok {
				starter[s(m["child"])] = ses
			}
			return nil
		})
	if err != nil {
		return nil, err
	}
	// Subagents that run inside an agent have a thread but no session of their own: go up
	// until a thread has one.
	parentOf := func(id string) *Session {
		for range 32 {
			if ses, ok := starter[id]; ok {
				return &ses
			}
			if id = threads[id].parent; id == "" {
				return nil
			}
			if ses, ok := last[id]; ok {
				return &ses
			}
		}
		return nil
	}
	seen := map[Session]bool{}
	var out []Link
	for _, l := range links {
		if seen[l.ses] {
			continue
		}
		seen[l.ses] = true
		th := threads[l.thread]
		x := Link{Session: l.ses, Cwd: th.cwd, Branch: th.branch, Thread: l.thread, Title: th.title,
			Relationship: th.rel, ParentThread: th.parent}
		if th.root != l.thread {
			x.RootThread = th.root
		}
		if th.rel != "" {
			if x.Parent = parentOf(l.thread); x.Parent != nil && *x.Parent == l.ses {
				x.Parent = nil
			}
		}
		out = append(out, x)
	}
	return out, nil
}
