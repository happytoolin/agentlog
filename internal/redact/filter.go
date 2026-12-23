package redact

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/tidwall/gjson"
)

// Filter is a program of the user's own that redacts text after the rules. It reads one JSON
// string per line and answers each with one line: the text to store, as a JSON string. It
// stays running, so it can load a model once.
type Filter struct {
	Name    string
	Command string // run by the shell
}

// ErrFilter is the cause of every error of a filter. Text that a filter did not see must not
// be stored, so the caller has to give up.
var ErrFilter = errors.New("redaction filter failed")

// filterWait is how long a filter may take for its next answer. The first one can include
// the download of a model.
var filterWait = 10 * time.Minute

var filters []*process

// SetFilters chooses the filters, which run in the given order.
func SetFilters(fs []Filter) error {
	CloseFilters()
	filters = nil
	for i, f := range fs {
		if strings.TrimSpace(f.Command) == "" {
			return fmt.Errorf("redact filter %d has no command", i+1)
		}
		if f.Name == "" {
			f.Name = fmt.Sprintf("filter-%d", i+1)
		}
		filters = append(filters, &process{Filter: f})
	}
	return nil
}

// HasFilters reports whether Full does more than String.
func HasFilters() bool { return len(filters) > 0 && !active.off }

// CloseFilters stops the programs.
func CloseFilters() {
	for _, p := range filters {
		p.mu.Lock()
		p.stop()
		p.mu.Unlock()
	}
}

// Full applies the rules and then the filters. In a JSON line, a filter sees each value on
// its own and never the names of fields, so it cannot break the line.
func Full(s string) (string, error) {
	s = String(s)
	if !HasFilters() || s == "" {
		return s, nil
	}
	for _, p := range filters {
		var texts []string
		at := map[string]int{}
		leaves(s, 0, func(v string) string {
			if _, ok := at[v]; !ok {
				at[v] = len(texts)
				texts = append(texts, v)
			}
			return v
		})
		if len(texts) == 0 {
			continue
		}
		out, err := p.ask(texts)
		if err != nil {
			return "", fmt.Errorf("%w: %s: %w", ErrFilter, p.Name, err)
		}
		s = leaves(s, 0, func(v string) string { return out[at[v]] })
	}
	return s, nil
}

// structure are the fields that say what a line is. Their values are no text of a person,
// and agentlog needs them unchanged.
var structure = func() map[string]bool {
	m := map[string]bool{}
	for _, k := range strings.Fields(`type id uuid parentUuid parentId role model signature thinkingSignature encrypted_content
		call_id tool_use_id toolCallId stop_reason stopReason status media_type mimeType data timestamp requestId sessionId session_id
		version userType entrypoint provider api responseId service_tier agent session relationship subtype level leafUuid promptId messageId`) {
		m[k] = true
	}
	return m
}()

// leaves calls fn with every text in s: s itself, or the values in it when it is JSON, also
// JSON inside a string. It returns s with the results in their place.
func leaves(s string, depth int, fn func(string) string) string {
	if depth < 4 && len(s) > 1 && (s[0] == '{' || s[0] == '[') && gjson.Valid(s) {
		key := ""
		return eachValue(s, func(v string, _, isKey bool) string {
			if isKey {
				key = v
				return v
			}
			k := key
			key = ""
			if structure[k] {
				return v
			}
			return leaves(v, depth+1, fn)
		})
	}
	if len(s) < 2 || strings.IndexFunc(s, func(r rune) bool { return r > ' ' }) < 0 {
		return s
	}
	return fn(s)
}

// process is one running filter.
type process struct {
	Filter
	mu     sync.Mutex
	cmd    *exec.Cmd
	in     io.WriteCloser
	lines  chan []byte
	stderr *tail
	err    error // it failed: do not start it again for every line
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

func (p *process) start() error {
	shell, flag := "sh", "-c"
	if runtime.GOOS == "windows" {
		shell, flag = "cmd", "/C"
	}
	p.stderr = &tail{}
	p.cmd = exec.Command(shell, flag, p.Command)
	p.cmd.Env = append(os.Environ(), "PATH="+searchPath())
	p.cmd.Stderr = p.stderr
	p.cmd.WaitDelay = 2 * time.Second
	in, err := p.cmd.StdinPipe()
	if err != nil {
		return err
	}
	out, err := p.cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := p.cmd.Start(); err != nil {
		p.cmd = nil
		return err
	}
	p.in, p.lines = in, make(chan []byte, 256)
	go func(lines chan []byte) {
		defer close(lines)
		r := bufio.NewReaderSize(out, 1<<16)
		for {
			b, err := r.ReadBytes('\n')
			if len(bytes.TrimSpace(b)) > 0 {
				lines <- b
			}
			if err != nil {
				return
			}
		}
	}(p.lines)
	return nil
}

func (p *process) stop() {
	if p.cmd == nil {
		return
	}
	p.in.Close() // a filter ends when its input ends
	done := make(chan struct{})
	go func(lines chan []byte) {
		for range lines {
		}
		close(done)
	}(p.lines)
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		p.cmd.Process.Kill()
	}
	p.cmd.Wait()
	p.cmd = nil
}

// ask sends the texts and returns the answers in the same order.
func (p *process) ask(texts []string) ([]string, error) {
	p.mu.Lock()
	defer p.mu.Unlock()
	if p.err != nil {
		return nil, p.err
	}
	out, err := p.talk(texts)
	if err != nil {
		p.stop()
		if msg := p.stderr.String(); msg != "" {
			err = fmt.Errorf("%w\n%s", err, msg)
		}
		p.err = err
	}
	return out, err
}

func (p *process) talk(texts []string) ([]string, error) {
	if p.cmd == nil {
		if err := p.start(); err != nil {
			return nil, err
		}
	}
	// Write all lines while reading the answers, so the program can work on them together
	// and neither side waits for a full pipe.
	go func(in io.Writer) {
		w := bufio.NewWriter(in)
		enc := json.NewEncoder(w)
		enc.SetEscapeHTML(false)
		for _, t := range texts {
			if enc.Encode(t) != nil {
				return
			}
		}
		w.Flush()
	}(p.in)
	out := make([]string, len(texts))
	wait := time.NewTimer(filterWait)
	defer wait.Stop()
	slow := time.NewTimer(20 * time.Second)
	defer slow.Stop()
	for i := 0; i < len(out); {
		select {
		case b, ok := <-p.lines:
			if !ok {
				return nil, errors.New("it stopped before it answered every line")
			}
			if json.Unmarshal(b, &out[i]) != nil {
				return nil, fmt.Errorf("its answer is not a JSON string: %.200s", bytes.TrimSpace(b))
			}
			i++
			wait.Reset(filterWait)
		case <-slow.C:
			fmt.Fprintf(os.Stderr, "still waiting for the redaction filter %s (it has to write out each line at once)\n", p.Name)
		case <-wait.C:
			return nil, fmt.Errorf("no answer for %s; it has to write out each line at once", filterWait)
		}
	}
	return out, nil
}

// tail keeps the end of what a filter writes to its standard error.
type tail struct {
	mu sync.Mutex
	b  []byte
}

func (t *tail) Write(p []byte) (int, error) {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.b = append(t.b, p...)
	if n := len(t.b) - 2000; n > 0 {
		t.b = append([]byte(nil), t.b[n:]...)
	}
	return len(p), nil
}

func (t *tail) String() string {
	t.mu.Lock()
	defer t.mu.Unlock()
	return strings.TrimSpace(string(t.b))
}
