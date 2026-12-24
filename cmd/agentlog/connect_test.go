package main

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/tidwall/gjson"
)

func put(t *testing.T, path, text string, mode os.FileMode) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(text), mode); err != nil {
		t.Fatal(err)
	}
}

func TestConnectFiles(t *testing.T) {
	home := t.TempDir()
	mcp := filepath.Join(home, ".cursor/mcp.json")
	put(t, mcp, "{\n  \"other\": 1,\n  \"mcpServers\": {\"mine\": {\"command\": \"x\"}}\n}\n", 0o600)
	broken := "{ // a comment\n}"
	put(t, filepath.Join(home, ".pi/agent/mcp.json"), broken, 0o600)
	os.MkdirAll(filepath.Join(home, ".zcode"), 0o755)

	for range 2 { // the second time there is nothing to do
		if err := connect(context.Background(), home, "/bin/agentlog", []string{"cursor", "pi", "zcode"}, true, false); err != nil {
			t.Fatal(err)
		}
	}
	b, _ := os.ReadFile(mcp)
	if !strings.HasPrefix(string(b), "{\n  \"other\": 1,") || gjson.GetBytes(b, "mcpServers.mine.command").Str != "x" ||
		gjson.GetBytes(b, "mcpServers.agentlog.command").Str != "/bin/agentlog" || gjson.GetBytes(b, "mcpServers.agentlog.args.0").Str != "mcp" {
		t.Errorf("mcp.json: %s", b)
	}
	if b, _ := os.ReadFile(filepath.Join(home, ".pi/agent/mcp.json")); string(b) != broken {
		t.Errorf("changed a file it cannot read: %s", b)
	}
	for _, p := range []string{".cursor/skills/agentlog/SKILL.md", ".zcode/skills/agentlog-setup/SKILL.md"} {
		if !exists(filepath.Join(home, p)) {
			t.Error("missing", p)
		}
	}
	if exists(filepath.Join(home, ".copilot")) || exists(filepath.Join(home, ".config")) {
		t.Error("wrote files for an agent that is not here")
	}
}
