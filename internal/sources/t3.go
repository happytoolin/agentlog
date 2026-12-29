package sources

import (
	"database/sql"
	"encoding/json"
	"fmt"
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

	// Of a T3 thread: what created it, such as web/user, what it was set to run, and what
	// became of it.
	Source   string `json:"source,omitempty"`
	Model    string `json:"model,omitempty"`
	Effort   string `json:"effort,omitempty"`
	Settled  string `json:"settled_at,omitempty"`
	Archived string `json:"archived_at,omitempty"`
	PRs      []Pull `json:"prs,omitempty"`
}

// Pull is a pull request that a thread is linked to.
type Pull struct {
	URL    string `json:"url"`
	Linked string `json:"linked_at,omitempty"`
}

// Types of the rows with the runs of T3 Code, and with the times it waited for the user.
const (
	T3RunType  = "t3/run"
	T3WaitType = "t3/wait"
)

// T3Event is a run of a thread that has ended (one turn of its agent), or a question to the
// user that was answered. Only T3 Code knows when a run was asked for and how it ended.
type T3Event struct {
	Session   `json:"-"`
	Type      string `json:"-"`
	Run       string `json:"run,omitempty"`
	Request   string `json:"request,omitempty"`
	Thread    string `json:"t3_thread"`
	Kind      string `json:"kind,omitempty"` // of a question
	Status    string `json:"status"`
	Instance  string `json:"instance,omitempty"` // the account or program that ran it
	Model     string `json:"model,omitempty"`
	Effort    string `json:"effort,omitempty"`
	Requested string `json:"requested,omitempty"`
	Started   string `json:"started,omitempty"`
	Completed string `json:"completed,omitempty"`
}

// ID names the event in the ingest state.
func (e T3Event) ID() string { return e.Type + "|" + e.Run + e.Request }

const t3Tables = "orchestration_v2_projection_"

// effortSQL picks the effort from the options of a model selection.
const effortSQL = `(SELECT json_extract(o.value, '$.value') FROM json_each(%s.payload_json, '$.modelSelection.options') o
	WHERE json_extract(o.value, '$.id') IN ('effort', 'reasoning_effort', 'reasoningEffort') LIMIT 1)`

// T3Events reads the runs and questions that have ended.
func T3Events(home string) ([]T3Event, error) {
	p := filepath.Join(home, t3Rel)
	if _, err := os.Stat(p); err != nil {
		return nil, nil
	}
	db, err := openDB(p)
	if err != nil {
		return nil, err
	}
	defer db.Close()
	const pre = t3Tables
	if t := tables(db); !t[pre+"runs"] || !t[pre+"provider_threads"] || !hasColumn(db, pre+"runs", "completed_at") {
		return nil, nil // another version of T3 Code
	}
	var out []T3Event
	add := func(e T3Event, m map[string]any) {
		if ses, ok := t3Session(s(m["driver"]), s(m["native"])); ok {
			e.Session, e.Thread, e.Status = ses, s(m["thread_id"]), s(m["status"])
			out = append(out, e)
		}
	}
	err = rowMaps(db, `SELECT r.run_id, r.thread_id, r.status, r.requested_at, r.completed_at, json_extract(r.payload_json, '$.startedAt') started,
		json_extract(r.payload_json, '$.modelSelection.instanceId') instance, json_extract(r.payload_json, '$.modelSelection.model') model,
		`+fmt.Sprintf(effortSQL, "r")+` effort, p.driver, json_extract(p.payload_json, '$.nativeThreadRef.nativeId') native
		FROM `+pre+`runs r JOIN `+pre+`provider_threads p ON p.provider_thread_id = r.provider_thread_id
		WHERE r.completed_at IS NOT NULL ORDER BY r.completed_at, r.run_id`, nil, func(m map[string]any) error {
		add(T3Event{Type: T3RunType, Run: s(m["run_id"]), Instance: s(m["instance"]), Model: s(m["model"]), Effort: s(m["effort"]),
			Requested: s(m["requested_at"]), Started: s(m["started"]), Completed: s(m["completed_at"])}, m)
		return nil
	})
	if err != nil || !hasColumn(db, pre+"runtime_requests", "resolved_at") {
		return out, err
	}
	// A question names its thread; the session is the one of the run at that time.
	err = rowMaps(db, `SELECT q.runtime_request_id, q.thread_id, q.kind, q.status, q.created_at, q.resolved_at, p.driver, json_extract(p.payload_json, '$.nativeThreadRef.nativeId') native
		FROM `+pre+`runtime_requests q JOIN `+pre+`provider_threads p ON p.provider_thread_id = (SELECT r.provider_thread_id FROM `+pre+`runs r
			WHERE r.thread_id = q.thread_id AND r.requested_at <= q.created_at AND r.provider_thread_id IS NOT NULL ORDER BY r.requested_at DESC LIMIT 1)
		WHERE q.resolved_at IS NOT NULL ORDER BY q.resolved_at, q.runtime_request_id`, nil, func(m map[string]any) error {
		add(T3Event{Type: T3WaitType, Request: s(m["runtime_request_id"]), Kind: s(m["kind"]), Requested: s(m["created_at"]), Completed: s(m["resolved_at"])}, m)
		return nil
	})
	return out, err
}

func hasColumn(db *sql.DB, table, column string) bool {
	var n int
	err := db.QueryRow("SELECT count(*) FROM pragma_table_info(?) WHERE name = ?", table, column).Scan(&n)
	return err == nil && n > 0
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
	const pre = t3Tables
	t := tables(db)
	for _, n := range []string{"threads", "provider_threads", "subagents", "runs"} {
		if !t[pre+n] {
			return nil, nil // another version of T3 Code
		}
	}
	type thread struct {
		title, parent, root, rel, cwd, branch            string
		source, model, effort, settled, archived, pulled string
	}
	threads := map[string]thread{}
	err = rowMaps(db, `SELECT thread_id, title, json_extract(payload_json, '$.lineage.parentThreadId') parent,
		json_extract(payload_json, '$.lineage.rootThreadId') root, json_extract(payload_json, '$.lineage.relationshipToParent') rel,
		json_extract(payload_json, '$.worktreePath') cwd, json_extract(payload_json, '$.branch') branch,
		coalesce(json_extract(payload_json, '$.creationSource'), '') || coalesce('/' || json_extract(payload_json, '$.createdBy'), '') source,
		json_extract(payload_json, '$.modelSelection.model') model, `+fmt.Sprintf(effortSQL, "t")+` effort, json_extract(payload_json, '$.settledAt') settled,
		json_extract(payload_json, '$.archivedAt') archived, json_extract(payload_json, '$.pullRequests') pulled FROM `+pre+`threads t`, nil,
		func(m map[string]any) error {
			threads[s(m["thread_id"])] = thread{s(m["title"]), s(m["parent"]), s(m["root"]), s(m["rel"]), s(m["cwd"]), s(m["branch"]),
				s(m["source"]), s(m["model"]), s(m["effort"]), s(m["settled"]), s(m["archived"]), s(m["pulled"])}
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
			Relationship: th.rel, ParentThread: th.parent,
			Source: th.source, Model: th.model, Effort: th.effort, Settled: th.settled, Archived: th.archived}
		if th.pulled != "" {
			var prs []struct{ URL, LinkedAt string }
			if err := json.Unmarshal([]byte(th.pulled), &prs); err != nil {
				return nil, fmt.Errorf("pull requests of thread %s: %w", l.thread, err)
			}
			for _, p := range prs {
				x.PRs = append(x.PRs, Pull{p.URL, p.LinkedAt})
			}
		}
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
