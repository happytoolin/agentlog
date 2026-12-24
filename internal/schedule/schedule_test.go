package schedule

import (
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStablePath(t *testing.T) {
	for in, want := range map[string]string{
		"/opt/homebrew/Cellar/agentlog/0.1.0-alpha.13/bin/agentlog":       "/opt/homebrew/opt/agentlog/bin/agentlog",
		"/home/linuxbrew/.linuxbrew/Cellar/agentlog/0.1.0_1/bin/agentlog": "/home/linuxbrew/.linuxbrew/opt/agentlog/bin/agentlog",
		"/home/demo/.local/bin/agentlog":                                  "/home/demo/.local/bin/agentlog",
	} {
		if got := StablePath(in); got != want {
			t.Errorf("StablePath(%q) = %q, want %q", in, got, want)
		}
	}
}

// A hook may only start the job that syncs its own archive.
func TestLaunchdJobOfThisArchive(t *testing.T) {
	for _, k := range envVars {
		t.Setenv(k, "")
	}
	dir := filepath.Join(t.TempDir(), "a&b")
	job := func() string { return launchdJob("/bin/agentlog", time.Hour, filepath.Join(dir, "logs")) }
	plain := job()
	if !strings.Contains(plain, launchdArchive(dir)) || strings.Contains(plain, launchdArchive(dir+"2")) {
		t.Fatal(plain)
	}
	t.Setenv("AGENTLOG_CONFIG", "/other.toml")
	if strings.Contains(plain, launchdArchive(dir)) || !strings.Contains(job(), launchdArchive(dir)) {
		t.Fatal("a job with another config")
	}
	other := job()
	t.Setenv("AGENTLOG_CONFIG", "")
	if strings.Contains(other, launchdArchive(dir)) {
		t.Fatal("a job with another config")
	}
}
