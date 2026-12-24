package mcpserver

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/happytoolin/agentlog/internal/index"
	"github.com/happytoolin/agentlog/internal/store"
	"github.com/happytoolin/agentlog/internal/trace"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func client(t *testing.T, root, dir string, o Options) *mcp.ClientSession {
	t.Helper()
	s, cleanup := New(root, dir, "test", o)
	t.Cleanup(cleanup)
	c := mcp.NewClient(&mcp.Implementation{Name: "test", Version: "test"}, nil)
	a, b := mcp.NewInMemoryTransports()
	ss, err := s.Connect(t.Context(), a, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { ss.Close() })
	cs, err := c.Connect(t.Context(), b, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { cs.Close() })
	return cs
}
func call(t *testing.T, c *mcp.ClientSession, name string, args map[string]any) store.Result {
	t.Helper()
	r, err := c.CallTool(t.Context(), &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil || r.IsError {
		t.Fatal(name, r, err)
	}
	b, err := json.Marshal(r.StructuredContent)
	if err != nil {
		t.Fatal(err)
	}
	var out store.Result
	if err = json.Unmarshal(b, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestScopeAndPaging(t *testing.T) {
	root, dir := t.TempDir(), t.TempDir()
	w, err := store.NewWriter(root, "test")
	if err != nil {
		t.Fatal(err)
	}
	for i := range 6 {
		cwd, text := "/one", "visible"
		if i == 5 {
			cwd, text = "/other", "elsewhere"
		}
		if err := w.Add(store.Partition{Agent: "claude", Machine: "m", Month: "2026-01"}, &trace.Row{Agent: "claude", Machine: "m", Type: "user", Role: "user", SessionID: "session-1", Cwd: cwd, Text: text, Source: "f", LineNo: int64(i), Raw: "{}"}); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 2 { // what a subagent wrote has the id of the session too
		if err := w.Add(store.Partition{Agent: "claude", Machine: "m", Month: "2026-01"}, &trace.Row{Agent: "claude", Machine: "m", Type: "user", Role: "user", SessionID: "session-1", IsSubagent: true, Text: "helper", Source: "sub", LineNo: int64(i), Raw: "{}"}); err != nil {
			t.Fatal(err)
		}
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	w.Close()
	if _, err := index.Update(context.Background(), root, dir, true); err != nil {
		t.Fatal(err)
	}
	c := client(t, root, dir, Options{})
	r := call(t, c, "context", map[string]any{"session_id": "session-1", "ref": "f#2", "before": 0, "after": 0})
	if len(r.Rows) != 1 || r.Backend != "index" || r.Indexed == "" {
		t.Fatal(r)
	}
	r = call(t, c, "session", map[string]any{"session_id": "session-1", "all_events": true, "limit": 1})
	if r.NextOffset == nil || *r.NextOffset != 1 {
		t.Fatal(r)
	}
	if r = call(t, c, "session", map[string]any{"session_id": "session-1"}); len(r.Rows) != 6 {
		t.Fatal("not only the messages of the session itself", r.Rows)
	}
	if r = call(t, c, "context", map[string]any{"session_id": "session-1", "ref": "sub#1"}); len(r.Rows) != 1 && len(r.Rows) != 2 || r.Rows[0][3] != "helper" {
		t.Fatal("not the messages of the subagent", r.Rows)
	}
	r = call(t, client(t, root, dir, Options{NoIndex: true}), "search", map[string]any{"query": "visible"})
	if r.Backend != "parquet" || len(r.Rows) != 3 {
		t.Fatal(r)
	}
	restricted := client(t, root, dir, Options{Project: "/one"})
	listed, err := restricted.ListTools(t.Context(), nil)
	if err != nil || len(listed.Tools) != 3 {
		t.Fatal(listed, err)
	}
	for _, tool := range listed.Tools {
		switch tool.Name {
		case "search", "sessions", "health":
		default:
			t.Fatal(tool.Name)
		}
	}
	if got := call(t, restricted, "search", map[string]any{"query": "elsewhere"}); len(got.Rows) != 0 {
		t.Fatal(got)
	}
}
func TestBudget(t *testing.T) {
	s := &server{}
	r := &store.Result{Backend: "parquet", Columns: []string{"text"}}
	for range 40 {
		r.Rows = append(r.Rows, []any{strings.Repeat("<", 2000)})
	}
	r.Page(20)
	out, _, err := s.result(r, nil)
	b, _ := json.Marshal(out)
	if err != nil || out.IsError || len(b) > resultBudget || r.NextOffset == nil || *r.NextOffset != 20+len(r.Rows) {
		t.Fatal(err, len(b), r.NextOffset)
	}
}
