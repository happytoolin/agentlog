// Package schedule installs the periodic `agentlog sync` job for the current OS:
// launchd on macOS, a systemd user timer (or cron) on Linux, Task Scheduler on Windows.
package schedule

import (
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"
	"time"
)

const label = "dev.agentlog.sync"

// envVars are passed into the job so it uses the same config and state as the shell that installed it.
var envVars = []string{"AGENTLOG_HOME", "AGENTLOG_CONFIG", "AGENTLOG_STATE"}

func jobEnv() [][2]string {
	var kv [][2]string
	for _, k := range envVars {
		if v := os.Getenv(k); v != "" {
			kv = append(kv, [2]string{k, v})
		}
	}
	return kv
}

// Install schedules `<exe> sync` every interval. logDir receives the job output.
func Install(exe string, interval time.Duration, logDir string) (string, error) {
	if err := os.MkdirAll(logDir, 0o700); err != nil {
		return "", err
	}
	switch runtime.GOOS {
	case "darwin":
		return installLaunchd(exe, interval, logDir)
	case "linux":
		return installLinux(exe, interval, logDir)
	case "windows":
		return installWindows(exe, interval)
	}
	return "", fmt.Errorf("scheduling is not supported on %s: run `agentlog sync` from your own scheduler", runtime.GOOS)
}

// Homebrew keeps each version in a folder of its own and deletes the old one on upgrade.
var cellar = regexp.MustCompile(`^(.+)/Cellar/([^/]+)/[^/]+/(bin/.+)$`)

// StablePath returns the path of a program that still works after Homebrew upgrades it.
func StablePath(exe string) string {
	return cellar.ReplaceAllString(exe, "$1/opt/$2/$3")
}

// Start runs the installed job now and says whether it could. An app that stops everything an
// agent session started, as T3 Code does, does not reach the job, which belongs to the system.
// Only macOS has this, and only for the job of the same archive.
func Start(stateDir string) bool {
	if runtime.GOOS != "darwin" {
		return false
	}
	b, err := os.ReadFile(launchdPlist())
	if err != nil || !strings.Contains(string(b), launchdArchive(stateDir)) {
		return false
	}
	cmd := exec.Command("launchctl", "kickstart", "gui/"+strconv.Itoa(os.Getuid())+"/"+label)
	if cmd.Start() != nil {
		return false
	}
	done := make(chan error, 1)
	go func() { done <- cmd.Wait() }()
	select {
	case err := <-done:
		return err == nil
	case <-time.After(300 * time.Millisecond):
		return true // launchd starts a job at most every 10 seconds, and does it then
	}
}

// Uninstall removes the job.
func Uninstall() (string, error) {
	switch runtime.GOOS {
	case "darwin":
		p := launchdPlist()
		exec.Command("launchctl", "bootout", "gui/"+strconv.Itoa(os.Getuid())+"/"+label).Run()
		os.Remove(p)
		return "removed launchd job " + label, nil
	case "linux":
		home, _ := os.UserHomeDir()
		d := filepath.Join(home, ".config", "systemd", "user")
		exec.Command("systemctl", "--user", "disable", "--now", "agentlog.timer").Run()
		os.Remove(filepath.Join(d, "agentlog.timer"))
		os.Remove(filepath.Join(d, "agentlog.service"))
		exec.Command("systemctl", "--user", "daemon-reload").Run()
		removeCron()
		return "removed systemd timer and cron entry", nil
	case "windows":
		out, err := exec.Command("schtasks", "/Delete", "/F", "/TN", "agentlog-sync").CombinedOutput()
		return strings.TrimSpace(string(out)), err
	}
	return "", fmt.Errorf("not supported on %s", runtime.GOOS)
}

// Status describes the installed job.
func Status() string {
	switch runtime.GOOS {
	case "darwin":
		out, err := exec.Command("launchctl", "print", "gui/"+strconv.Itoa(os.Getuid())+"/"+label).CombinedOutput()
		if err != nil {
			return "not installed"
		}
		var keep []string
		seen := map[string]bool{}
		for _, l := range strings.Split(string(out), "\n") {
			l = strings.TrimSpace(l)
			k, _, _ := strings.Cut(l, " =")
			if (k == "state" || k == "last exit code" || k == "run interval" || k == "runs") && !seen[k] {
				seen[k] = true
				keep = append(keep, l)
			}
		}
		return "launchd " + label + ": " + strings.Join(keep, ", ")
	case "linux":
		if out, err := exec.Command("systemctl", "--user", "list-timers", "agentlog.timer", "--no-pager").CombinedOutput(); err == nil && strings.Contains(string(out), "agentlog") {
			return strings.TrimSpace(string(out))
		}
		if strings.Contains(crontab(), "agentlog sync") {
			return "cron entry installed"
		}
		return "not installed"
	case "windows":
		out, err := exec.Command("schtasks", "/Query", "/TN", "agentlog-sync").CombinedOutput()
		if err != nil {
			return "not installed"
		}
		return strings.TrimSpace(string(out))
	}
	return "unknown"
}

func launchdPlist() string {
	home, _ := os.UserHomeDir()
	return filepath.Join(home, "Library", "LaunchAgents", label+".plist")
}

func xmlEscape(s string) string {
	return strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;").Replace(s)
}

func launchdEnv() string {
	kv := jobEnv()
	if len(kv) == 0 {
		return ""
	}
	var b strings.Builder
	b.WriteString("  <key>EnvironmentVariables</key><dict>")
	for _, e := range kv {
		fmt.Fprintf(&b, "<key>%s</key><string>%s</string>", e[0], xmlEscape(e[1]))
	}
	b.WriteString("</dict>\n")
	return b.String()
}

// launchdArchive is the part of the job file that says which archive the job syncs. It starts
// at the end of the line before, so that a job with variables is not taken for one without.
func launchdArchive(stateDir string) string {
	return "</integer>\n" + launchdEnv() + "  <key>WorkingDirectory</key><string>" + xmlEscape(filepath.Clean(stateDir)) + "</string>\n"
}

func launchdJob(exe string, interval time.Duration, logDir string) string {
	log := xmlEscape(filepath.Join(logDir, "sync.log"))
	return fmt.Sprintf(`<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
  <key>Label</key><string>%s</string>
  <key>ProgramArguments</key><array><string>%s</string><string>sync</string><string>--quiet</string></array>
  <key>StartInterval</key><integer>%d%s  <key>RunAtLoad</key><true/>
  <key>LowPriorityIO</key><true/>
  <key>Nice</key><integer>10</integer>
  <key>StandardOutPath</key><string>%s</string>
  <key>StandardErrorPath</key><string>%s</string>
</dict>
</plist>
`, label, xmlEscape(exe), int(interval.Seconds()), launchdArchive(filepath.Dir(logDir)), log, log)
}

func installLaunchd(exe string, interval time.Duration, logDir string) (string, error) {
	p := launchdPlist()
	if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
		return "", err
	}
	if err := os.WriteFile(p, []byte(launchdJob(exe, interval, logDir)), 0o644); err != nil {
		return "", err
	}
	dom := "gui/" + strconv.Itoa(os.Getuid())
	exec.Command("launchctl", "bootout", dom+"/"+label).Run()
	if out, err := exec.Command("launchctl", "bootstrap", dom, p).CombinedOutput(); err != nil {
		return "", fmt.Errorf("launchctl bootstrap: %v: %s", err, out)
	}
	return fmt.Sprintf("launchd job %s every %s (%s)", label, interval, p), nil
}

func installLinux(exe string, interval time.Duration, logDir string) (string, error) {
	if _, err := exec.LookPath("systemctl"); err == nil {
		if err := exec.Command("systemctl", "--user", "show-environment").Run(); err == nil {
			home, _ := os.UserHomeDir()
			d := filepath.Join(home, ".config", "systemd", "user")
			if err := os.MkdirAll(d, 0o755); err != nil {
				return "", err
			}
			env := ""
			for _, e := range jobEnv() {
				env += fmt.Sprintf("Environment=%q\n", e[0]+"="+e[1])
			}
			svc := fmt.Sprintf("[Unit]\nDescription=agentlog sync\n\n[Service]\nType=oneshot\nNice=10\nIOSchedulingClass=idle\nWorkingDirectory=%s\n%sExecStart=%q sync --quiet\n", filepath.Dir(logDir), env, exe)
			tmr := fmt.Sprintf("[Unit]\nDescription=agentlog sync every %s\n\n[Timer]\nOnBootSec=2min\nOnUnitActiveSec=%ds\nPersistent=true\n\n[Install]\nWantedBy=timers.target\n", interval, int(interval.Seconds()))
			if err := os.WriteFile(filepath.Join(d, "agentlog.service"), []byte(svc), 0o644); err != nil {
				return "", err
			}
			if err := os.WriteFile(filepath.Join(d, "agentlog.timer"), []byte(tmr), 0o644); err != nil {
				return "", err
			}
			exec.Command("systemctl", "--user", "daemon-reload").Run()
			if out, err := exec.Command("systemctl", "--user", "enable", "--now", "agentlog.timer").CombinedOutput(); err != nil {
				return "", fmt.Errorf("systemctl enable: %v: %s", err, out)
			}
			return fmt.Sprintf("systemd user timer agentlog.timer every %s", interval), nil
		}
	}
	// No user systemd (containers, WSL without systemd): use cron.
	mins := int(interval.Minutes())
	spec := fmt.Sprintf("*/%d * * * *", mins)
	if mins >= 60 {
		spec = fmt.Sprintf("17 */%d * * *", max(1, mins/60))
	}
	removeCron()
	env := ""
	for _, e := range jobEnv() {
		env += e[0] + "=" + strconv.Quote(e[1]) + " "
	}
	line := fmt.Sprintf("%s cd %q && %s%q sync --quiet >> %q 2>&1 # agentlog sync\n", spec, filepath.Dir(logDir), env, exe, filepath.Join(logDir, "sync.log"))
	cmd := exec.Command("crontab", "-")
	cmd.Stdin = strings.NewReader(crontab() + line)
	if out, err := cmd.CombinedOutput(); err != nil {
		return "", fmt.Errorf("crontab: %v: %s", err, out)
	}
	return "cron entry: " + strings.TrimSpace(line), nil
}

func crontab() string {
	out, err := exec.Command("crontab", "-l").Output()
	if err != nil {
		return ""
	}
	return string(out)
}

func removeCron() {
	cur := crontab()
	if !strings.Contains(cur, "# agentlog sync") {
		return
	}
	var keep []string
	for _, l := range strings.Split(cur, "\n") {
		if l != "" && !strings.Contains(l, "# agentlog sync") {
			keep = append(keep, l)
		}
	}
	cmd := exec.Command("crontab", "-")
	cmd.Stdin = strings.NewReader(strings.Join(keep, "\n") + "\n")
	cmd.Run()
}

func installWindows(exe string, interval time.Duration) (string, error) {
	mins := max(1, int(interval.Minutes()))
	args := []string{"/Create", "/F", "/TN", "agentlog-sync", "/TR", fmt.Sprintf(`"%s" sync --quiet`, exe)}
	if mins < 60 || mins%60 != 0 {
		args = append(args, "/SC", "MINUTE", "/MO", strconv.Itoa(mins))
	} else {
		args = append(args, "/SC", "HOURLY", "/MO", strconv.Itoa(mins/60))
	}
	out, err := exec.Command("schtasks", args...).CombinedOutput()
	if err != nil {
		return "", fmt.Errorf("schtasks: %v: %s", err, out)
	}
	return fmt.Sprintf("Task Scheduler task agentlog-sync every %s", interval), nil
}
