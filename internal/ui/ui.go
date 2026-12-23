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
	"time"

	"github.com/spa5k/agentlog/internal/config"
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
	Charts                           []config.Chart
	Ready                            func(url string, alreadyRunning bool)
}

type server struct {
	Options
	idx *index.Reader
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
	mux.HandleFunc("GET /api/related", s.api(s.related))
	mux.HandleFunc("GET /api/metrics", s.api(s.metrics))
	mux.HandleFunc("GET /api/chart", s.api(s.chart))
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
	titles := []string{}
	for _, c := range s.Charts {
		titles = append(titles, c.Title)
	}
	return map[string]any{"facets": f, "updated": updated, "machine": s.Machine, "version": s.Version,
		"charts": titles, "grace_days": int(deletions.Grace.Hours() / 24)}, nil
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
	f := store.Filter{Agent: q.Get("agent"), Machine: q.Get("machine"), Project: q.Get("project"), Since: q.Get("since"), Subagents: q.Get("helpers") != ""}
	out, total, helpers, err := s.idx.Browse(r.Context(), q.Get("q"), f, intParam(r, "offset", 0, 1<<30), intParam(r, "limit", 100, 200))
	return map[string]any{"sessions": out, "total": total, "helpers": helpers}, err
}

func (s *server) session(r *http.Request) (any, error) {
	q := r.URL.Query()
	return s.idx.Read(r.Context(), q.Get("agent"), q.Get("machine"), q.Get("session"), q.Get("at"),
		intParam(r, "offset", 0, 1<<30), intParam(r, "limit", 100, 500), q.Get("tools") != "")
}

func (s *server) related(r *http.Request) (any, error) {
	parent, helpers, err := s.idx.Related(r.Context(), r.URL.Query().Get("agent"), r.URL.Query().Get("session"))
	return map[string]any{"parent": parent, "helpers": helpers}, err
}

// metrics returns one list of groups per by parameter, such as by=day,agent.
func (s *server) metrics(r *http.Request) (any, error) {
	q := r.URL.Query()
	var by [][]string
	for _, b := range q["by"] {
		if b == "" {
			by = append(by, nil)
			continue
		}
		by = append(by, strings.Split(b, ","))
	}
	out, err := s.idx.Metrics(r.Context(), store.Filter{Agent: q.Get("agent"), Machine: q.Get("machine"), Project: q.Get("project"), Since: q.Get("since")}, by)
	return map[string]any{"groups": out}, err
}

// chart runs one of the user's own charts from the config.
func (s *server) chart(r *http.Request) (any, error) {
	i := intParam(r, "i", -1, len(s.Charts))
	if i < 0 || i >= len(s.Charts) {
		return nil, badRequest{errors.New("no such chart")}
	}
	q, err := store.Open(s.Root)
	if err != nil {
		return nil, err
	}
	defer q.Close()
	return q.Select(r.Context(), s.Charts[i].SQL, 100, 200)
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
	// The sessions they started go along.
	helpers, err := s.idx.Descendants(r.Context(), in.Sessions)
	if err != nil {
		return nil, err
	}
	keys := append(in.Sessions, helpers...)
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
	return map[string]any{"sessions": len(in.Sessions), "helpers": len(helpers)}, nil
}
