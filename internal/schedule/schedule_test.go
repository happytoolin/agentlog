package schedule

import "testing"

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
