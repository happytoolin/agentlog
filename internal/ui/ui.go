// Package ui serves a small web page on 127.0.0.1 to browse, search and delete sessions.
package ui

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"net"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/spa5k/agentlog/internal/deletions"
	"github.com/spa5k/agentlog/internal/index"
	"github.com/spa5k/agentlog/internal/store"
)

//go:embed static
var static embed.FS

// Options configure Serve.
type Options struct {
	Root, StateDir, Machine, Version string
	Port                             int
	Ready                            func(url string, alreadyRunning bool)
	Children                         func(context.Context) (map[string][]string, error) // see CodexChildren
}

type server struct {
	Options
	idx *index.Reader

	mu       sync.Mutex
	children map[string][]string // Codex session -> its subagent sessions
	childAt  string              // index update the map was read at
}

// Serve runs until ctx is done.
func Serve(ctx context.Context, o Options) error {
	ln, err := net.Listen("tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(o.Port)))
	if err != nil {
		url := fmt.Sprintf("http://127.0.0.1:%d/", o.Port)
		if o.Port != 0 && isAgentlog(url) {
			o.Ready(url, true)
			return nil
		}
		return fmt.Errorf("%w (choose another port with --port)", err)
	}
	s := newServer(o)
	defer s.idx.Close()
	srv := &http.Server{Handler: s.handler(), ReadHeaderTimeout: 10 * time.Second}
	go func() {
		<-ctx.Done()
		c, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		srv.Shutdown(c)
	}()
	go s.codexChildren(ctx) // takes seconds: have it ready for the first delete
	o.Ready("http://"+ln.Addr().String()+"/", false)
	if err := srv.Serve(ln); !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}

func newServer(o Options) *server {
	return &server{Options: o, idx: index.NewReader(o.StateDir, o.Root)}
}

func isAgentlog(url string) bool {
	c := http.Client{Timeout: 2 * time.Second}
	res, err := c.Get(url + "api/meta")
	if err != nil {
		return false
	}
	defer res.Body.Close()
	return res.Header.Get("X-Agentlog") != ""
}

func (s *server) handler() http.Handler {
	mux := http.NewServeMux()
	files, _ := fs.Sub(static, "static")
	mux.Handle("GET /", http.FileServerFS(files))
	mux.HandleFunc("GET /api/meta", s.api(s.meta))
	mux.HandleFunc("GET /api/sessions", s.api(s.sessions))
	mux.HandleFunc("GET /api/session", s.api(s.session))
	mux.HandleFunc("GET /api/event", s.api(s.event))
	mux.HandleFunc("POST /api/delete", s.api(func(r *http.Request) (any, error) { return s.change(r, false) }))
	mux.HandleFunc("POST /api/restore", s.api(func(r *http.Request) (any, error) { return s.change(r, true) }))
	return guard(mux)
}

// guard keeps other web pages out. The Host check stops DNS rebinding, and the custom
// header, which a page of another origin cannot send, stops forged deletes.
func guard(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		host, _, err := net.SplitHostPort(r.Host)
		if err != nil {
			host = r.Host
		}
		if host != "127.0.0.1" && host != "localhost" {
			http.Error(w, "forbidden host", http.StatusForbidden)
			return
		}
		if r.Method != http.MethodGet && r.Method != http.MethodHead && r.Header.Get("X-Agentlog") == "" {
			http.Error(w, "forbidden", http.StatusForbidden)
			return
		}
		h := w.Header()
		h.Set("X-Agentlog", "1")
		h.Set("Content-Security-Policy", "default-src 'none'; script-src 'self'; style-src 'self'; img-src 'self'; connect-src 'self'; base-uri 'none'; form-action 'none'; frame-ancestors 'none'")
		h.Set("X-Content-Type-Options", "nosniff")
		h.Set("Referrer-Policy", "no-referrer")
		h.Set("Cache-Control", "no-store")
		next.ServeHTTP(w, r)
	})
}

type badRequest struct{ error }

func (s *server) api(fn func(*http.Request) (any, error)) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		v, err := fn(r)
		if err != nil {
			code := http.StatusInternalServerError
			if errors.As(err, &badRequest{}) {
				code = http.StatusBadRequest
			}
			w.WriteHeader(code)
			v = map[string]string{"error": err.Error()}
		}
		json.NewEncoder(w).Encode(v)
	}
}

func (s *server) meta(r *http.Request) (any, error) {
	f, err := s.idx.Facets(r.Context())
	if err != nil {
		return nil, err
	}
	updated, err := s.idx.Updated(r.Context())
	if err != nil {
		return nil, err
	}
	return map[string]any{"facets": f, "updated": updated, "machine": s.Machine, "version": s.Version,
		"grace_days": int(deletions.Grace.Hours() / 24)}, nil
}

func intParam(r *http.Request, name string, def, most int) int {
	n, err := strconv.Atoi(r.URL.Query().Get(name))
	if err != nil || n < 0 {
		return def
	}
	return min(n, most)
}

func (s *server) sessions(r *http.Request) (any, error) {
	q := r.URL.Query()
	if q.Get("deleted") != "" {
		out, err := s.idx.Deleted(r.Context())
		return map[string]any{"sessions": out, "total": len(out)}, err
	}
	f := store.Filter{Agent: q.Get("agent"), Machine: q.Get("machine"), Project: q.Get("project"), Since: q.Get("since")}
	out, total, err := s.idx.Browse(r.Context(), q.Get("q"), f, intParam(r, "offset", 0, 1<<30), intParam(r, "limit", 100, 200))
	return map[string]any{"sessions": out, "total": total}, err
}

func (s *server) session(r *http.Request) (any, error) {
	q := r.URL.Query()
	return s.idx.Read(r.Context(), q.Get("agent"), q.Get("machine"), q.Get("session"), q.Get("at"),
		intParam(r, "offset", 0, 1<<30), intParam(r, "limit", 100, 500), q.Get("tools") != "")
}

// event returns the whole stored text of one event; the index holds only its first part.
func (s *server) event(r *http.Request) (any, error) {
	p := r.URL.Query()
	i := strings.LastIndexByte(p.Get("ref"), '#')
	if i < 0 {
		return nil, badRequest{errors.New("ref is path#line")}
	}
	line, err := strconv.ParseInt(p.Get("ref")[i+1:], 10, 64)
	if err != nil {
		return nil, badRequest{err}
	}
	q, err := store.Open(s.Root)
	if err != nil {
		return nil, err
	}
	defer q.Close()
	res, err := q.Select(r.Context(), fmt.Sprintf(`SELECT text FROM t WHERE agent = %s AND machine = %s AND session_id = %s AND source = %s AND line_no = %d AND text IS NOT NULL`,
		store.Quote(p.Get("agent")), store.Quote(p.Get("machine")), store.Quote(p.Get("session")), store.Quote(p.Get("ref")[:i]), line), 1, 2_000_000)
	if err != nil {
		return nil, err
	}
	if len(res.Rows) == 0 {
		return nil, badRequest{errors.New("the full text is not in the store")}
	}
	return map[string]any{"text": res.Rows[0][0]}, nil
}

type changeIn struct {
	Sessions []deletions.Key `json:"sessions"`
	Now      bool            `json:"now"` // no restore time
}

// change deletes or restores sessions. The rows leave the store on later syncs.
func (s *server) change(r *http.Request, restore bool) (any, error) {
	var in changeIn
	if err := json.NewDecoder(http.MaxBytesReader(nil, r.Body, 4<<20)).Decode(&in); err != nil {
		return nil, badRequest{err}
	}
	if len(in.Sessions) == 0 {
		return nil, badRequest{errors.New("no sessions given")}
	}
	keys, err := s.withChildren(r.Context(), in.Sessions)
	if err != nil {
		return nil, err
	}
	now := time.Now().UTC()
	es := make([]deletions.Entry, 0, len(keys))
	for _, k := range keys {
		if k.Agent == "" || k.Session == "" {
			return nil, badRequest{errors.New("a session needs an agent and an id")}
		}
		e := deletions.Entry{Key: k, At: now, Restored: restore}
		switch {
		case restore:
		case in.Now:
			e.Purge = now
		default:
			e.Purge = now.Add(deletions.Grace)
		}
		es = append(es, e)
	}
	if err := deletions.Append(s.Root, s.Machine, es); err != nil {
		return nil, err
	}
	return map[string]any{"sessions": len(in.Sessions), "subagents": len(keys) - len(in.Sessions)}, nil
}

// withChildren adds the subagent sessions of Codex sessions, which are stored apart from
// their parent. Other agents store subagents under the parent's session id.
func (s *server) withChildren(ctx context.Context, keys []deletions.Key) ([]deletions.Key, error) {
	seen := map[deletions.Key]bool{}
	var out []deletions.Key
	var children map[string][]string
	for _, k := range keys {
		if !seen[k] {
			seen[k] = true
			out = append(out, k)
		}
	}
	for i := 0; i < len(out); i++ { // out grows: children can have children
		if out[i].Agent != "codex" {
			continue
		}
		if children == nil {
			var err error
			if children, err = s.codexChildren(ctx); err != nil {
				return nil, err
			}
		}
		for _, c := range children[out[i].Session] {
			k := deletions.Key{Agent: "codex", Session: c}
			if !seen[k] {
				seen[k] = true
				out = append(out, k)
			}
		}
	}
	return out, nil
}

// codexChildren maps each Codex session to its subagents. Reading them takes seconds, so
// the map is kept until the index changes.
func (s *server) codexChildren(ctx context.Context) (map[string][]string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	at, err := s.idx.Updated(ctx)
	if err != nil {
		return nil, err
	}
	if s.children != nil && s.childAt == at {
		return s.children, nil
	}
	m, err := s.Children(ctx)
	if err != nil {
		return nil, fmt.Errorf("find subagents: %w", err)
	}
	s.children, s.childAt = m, at
	return m, nil
}

// CodexChildren reads the subagents of every Codex session from the store. It reads raw
// lines, and the process keeps over a gigabyte afterwards: long-lived callers should run
// it in a child process.
func CodexChildren(ctx context.Context, root string) (map[string][]string, error) {
	q, err := store.OpenAll(root)
	if err != nil {
		return nil, err
	}
	defer q.Close()
	res, err := q.Select(ctx, `SELECT DISTINCT raw->>'$.payload.parent_thread_id' AS parent, session_id FROM t_raw
		WHERE agent = 'codex' AND type = 'session_meta' AND is_subagent AND session_id IS NOT NULL
		AND raw->>'$.payload.id' = session_id AND parent IS NOT NULL AND parent <> session_id`, 1_000_000, 1000)
	if err != nil {
		return nil, err
	}
	m := map[string][]string{}
	for _, r := range res.Rows {
		p := r[0].(string)
		m[p] = append(m[p], r[1].(string))
	}
	return m, nil
}
