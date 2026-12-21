// Package sources finds agent transcript files and reads new lines from them.
package sources

import (
	"bytes"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/klauspost/compress/zstd"
	"github.com/spa5k/agentlog/internal/state"
)

// Live is a file source that is read incrementally on every sync.
type Live struct {
	Name  string
	Desc  string
	Globs []string // relative to a home folder; ** matches any depth
}

// LiveSources are all incremental sources agentlog knows.
var LiveSources = []Live{
	{"claude", "Claude Code sessions and subagents", []string{".claude/projects/**/*.jsonl"}},
	{"codex", "Codex CLI/app sessions (also archived .zst)", []string{".codex/sessions/**/*.jsonl", ".codex/sessions/**/*.zst", ".codex/archived_sessions/*.jsonl", ".codex/archived_sessions/*.zst"}},
	{"cursor", "Cursor agent transcripts", []string{".cursor/projects/*/agent-transcripts/**/*.jsonl"}},
	{"pi", "pi coding agent sessions", []string{".pi/agent/sessions/**/*.jsonl"}},
	{"droid", "Factory droid sessions", []string{".factory/sessions/**/*.jsonl"}},
	{"copilot", "VS Code Copilot chat sessions", []string{
		"Library/Application Support/Code/User/workspaceStorage/*/chatSessions/*.jsonl",
		"Library/Application Support/Code/User/globalStorage/emptyWindowChatSessions/*.jsonl",
		".config/Code/User/workspaceStorage/*/chatSessions/*.jsonl",
		"AppData/Roaming/Code/User/workspaceStorage/*/chatSessions/*.jsonl"}},
}

func LiveByName(name string) (Live, bool) {
	for _, s := range LiveSources {
		if s.Name == name {
			return s, true
		}
	}
	return Live{}, false
}

// File is one transcript file to read.
type File struct {
	Agent   string
	Machine string
	Root    string // home folder the source path is relative to
	Path    string
}

// Rel is the file path relative to its root, with forward slashes.
func (f File) Rel() string {
	r, err := filepath.Rel(f.Root, f.Path)
	if err != nil {
		return filepath.ToSlash(f.Path)
	}
	return filepath.ToSlash(r)
}

// Key identifies the file in the state. Codex moves a finished session from sessions/ to
// archived_sessions/<name>.zst; both paths map to one key, so the archived copy only
// contributes lines not stored yet. Copies of a session in other Codex homes share it too.
func (f File) Key() string {
	if f.Agent == "codex" {
		return f.Machine + "|codex|" + strings.TrimSuffix(filepath.Base(f.Path), ".zst")
	}
	return f.Machine + "|" + f.Agent + "|" + f.Rel()
}

// Root is a home-like folder and the machine id its data is stored under.
type Root struct{ Machine, Dir string }

// Find lists the files of the given sources under each root, in a stable order.
// extra maps a source name to more home folders (for example other Codex homes).
func Find(roots []Root, names []string, extra map[string][]string) []File {
	var out []File
	for _, r := range roots {
		for _, n := range names {
			src, ok := LiveByName(n)
			if !ok {
				continue
			}
			homes := []string{r.Dir}
			if r.Machine == roots[0].Machine {
				homes = append(homes, extra[n]...)
			}
			for _, home := range homes {
				for _, g := range src.Globs {
					for _, p := range glob(home, g) {
						if fi, err := os.Stat(p); err == nil && fi.Mode().IsRegular() {
							out = append(out, File{Agent: n, Machine: r.Machine, Root: rootFor(home, r.Dir, g), Path: p})
						}
					}
				}
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out
}

// rootFor keeps source paths readable: files in an extra home are stored relative to
// the main home (for example ".codex-profiles/work/sessions/...").
func rootFor(home, main, _ string) string {
	if strings.HasPrefix(home, main+string(filepath.Separator)) {
		return main
	}
	return home
}

// glob expands a pattern where ** matches zero or more folders.
func glob(root, pattern string) []string {
	parts := strings.Split(pattern, "/")
	var walk func(dir string, i int) []string
	walk = func(dir string, i int) []string {
		if i == len(parts) {
			return []string{dir}
		}
		if parts[i] == "**" {
			var res []string
			res = append(res, walk(dir, i+1)...)
			entries, err := os.ReadDir(dir)
			if err != nil {
				return res
			}
			for _, e := range entries {
				if e.IsDir() {
					res = append(res, walk(filepath.Join(dir, e.Name()), i)...)
				}
			}
			return res
		}
		matches, _ := filepath.Glob(filepath.Join(dir, parts[i]))
		var res []string
		for _, m := range matches {
			if i < len(parts)-1 {
				if fi, err := os.Stat(m); err != nil || !fi.IsDir() {
					continue
				}
			}
			res = append(res, walk(m, i+1)...)
		}
		return res
	}
	res := walk(root, 0)
	// ** can reach a file through more than one expansion; keep each once.
	seen := map[string]bool{}
	out := res[:0]
	for _, p := range res {
		if !seen[p] {
			seen[p] = true
			out = append(out, p)
		}
	}
	return out
}

// Line is one complete, non-blank line and its index among non-blank lines.
type Line struct {
	No   int64
	Data []byte
}

// ReadNew returns the lines past the saved position and updates st.
func ReadNew(path string, st *state.File) ([]Line, error) {
	if strings.HasSuffix(path, ".zst") {
		return readZst(path, st)
	}
	fi, err := os.Stat(path)
	if err != nil {
		return nil, err
	}
	size := fi.Size()
	samePath := st.Path == path
	var off, skip int64
	if samePath {
		off = st.Offset
	} else {
		skip = st.Lines // same key, new path (Codex archive or another Codex home)
	}
	if size < off { // the file was rewritten: read it again; compaction drops exact repeats
		off, st.Lines = 0, 0
	}
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return nil, err
	}
	buf, err := io.ReadAll(f)
	if err != nil {
		return nil, err
	}
	end := bytes.LastIndexByte(buf, '\n')
	if end < 0 {
		return nil, nil
	}
	var n int64
	if off > 0 {
		n = st.Lines
	}
	var out []Line
	for _, l := range bytes.Split(buf[:end], []byte{'\n'}) {
		if len(bytes.TrimSpace(l)) == 0 {
			continue
		}
		if n >= skip {
			out = append(out, Line{n, l})
		}
		n++
	}
	st.Offset = off + int64(end) + 1
	st.Path = path
	st.Lines = max(n, st.Lines)
	return out, nil
}

func readZst(path string, st *state.File) ([]Line, error) {
	data, err := ReadZst(path)
	if err != nil {
		return nil, err
	}
	skip := st.Lines
	var n int64
	var out []Line
	for _, l := range bytes.Split(data, []byte{'\n'}) {
		if len(bytes.TrimSpace(l)) == 0 {
			continue
		}
		if n >= skip {
			out = append(out, Line{n, l})
		}
		n++
	}
	st.Lines = max(skip, n)
	return out, nil
}

// ReadZst decompresses a whole zstd file (all frames).
func ReadZst(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	d, err := zstd.NewReader(f, zstd.WithDecoderMaxMemory(8<<30))
	if err != nil {
		return nil, err
	}
	defer d.Close()
	return io.ReadAll(d)
}

// AllLines returns every complete non-blank line of a file (.zst or plain).
func AllLines(path string) ([]Line, error) {
	var st state.File
	return ReadNew(path, &st)
}
