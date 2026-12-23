// Package shell runs the commands that a user puts in the config.
package shell

import (
	"context"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
)

// Command prepares a command line for the system's shell.
func Command(ctx context.Context, line string) *exec.Cmd {
	shell, flag := "sh", "-c"
	if runtime.GOOS == "windows" {
		shell, flag = "cmd", "/C"
	}
	cmd := exec.CommandContext(ctx, shell, flag, line)
	cmd.Env = append(os.Environ(), "PATH="+searchPath())
	return cmd
}

// searchPath is PATH and the usual places of installed programs, which launchd, systemd and
// cron leave out when they run the scheduled sync.
func searchPath() string {
	dirs := []string{os.Getenv("PATH")}
	if home, err := os.UserHomeDir(); err == nil {
		dirs = append(dirs, filepath.Join(home, ".local", "bin"))
	}
	if runtime.GOOS != "windows" {
		dirs = append(dirs, "/opt/homebrew/bin", "/usr/local/bin", "/home/linuxbrew/.linuxbrew/bin")
	}
	return strings.Join(dirs, string(os.PathListSeparator))
}
