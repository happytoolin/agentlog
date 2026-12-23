// Package sources finds agent transcript files and reads new lines from them.
package sources

import (
	"bufio"
	"bytes"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/happytoolin/agentlog/internal/state"
	"github.com/klauspost/compress/zstd"
)

// Live is a file source that is read incrementally on every sync.
type Live struct {
	Name  string
	Desc  string
	Globs []string // relative to a home folder; ** matches any depth
	DB    string   // or a database, relative to a home folder (see ingest.Databases)
}

// LiveSources are all incremental sources agentlog knows.
var LiveSources = []Live{
	{"claude", "Claude Code sessions and subagents (also Orca's accounts)", append([]string{".claude/projects/**/*.jsonl"},
		orcaGlobs("claude-profiles/*/home/projects/**/*.jsonl")...), ""},
	{"codex", "Codex CLI/app sessions, also archived .zst (also Orca's accounts)", append([]string{".codex/sessions/**/*.jsonl", ".codex/sessions/**/*.zst", ".codex/archived_sessions/*.jsonl", ".codex/archived_sessions/*.zst"},
		orcaGlobs("codex-runtime-home/home/sessions/**/*.jsonl", "codex-runtime-home/home/sessions/**/*.zst", "codex-accounts/*/home/sessions/**/*.jsonl", "codex-accounts/*/home/sessions/**/*.zst")...), ""},
	{"cursor", "Cursor agent transcripts", []string{".cursor/projects/*/agent-transcripts/**/*.jsonl"}, ""},
	{"pi", "pi coding agent sessions", []string{".pi/agent/sessions/**/*.jsonl"}, ""},
	{"droid", "Factory droid sessions", []string{".factory/sessions/**/*.jsonl"}, ""},
	{"copilot", "VS Code Copilot chat sessions", []string{
		"Library/Application Support/Code/User/workspaceStorage/*/chatSessions/*.jsonl",
		"Library/Application Support/Code/User/globalStorage/emptyWindowChatSessions/*.jsonl",
		".config/Code/User/workspaceStorage/*/chatSessions/*.jsonl",
		"AppData/Roaming/Code/User/workspaceStorage/*/chatSessions/*.jsonl"}, ""},
	{"opencode", "OpenCode sessions (database, versions 1 and 2)", nil, opencodeRel},
	{"zcode", "Z Code sessions (database)", nil, zcodeRel},
	{"t3", "T3 Code: which session started which (their messages come from the sources above)", nil, t3Rel},
	{"orca", "Orca: which worker started which (their messages come from the sources above)", nil, orcaRel},
}

// Detect says what a database source holds under home, or "" if nothing.
func (l Live) Detect(home string) string {
	if l.Name == "t3" {
		return detectT3(home)
	}
	if l.Name == "orca" {
		return detectOrca(home)
	}
	if im, ok := ImporterByName(l.Name); ok {
		return im.Detect(home)
	}
	return ""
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
// contributes lines not stored yet. Copies of a session in other Codex homes share it too,
// and so do the copies of a Claude Code session that Orca makes when it changes accounts.
func (f File) Key() string { return Key(f.Machine, f.Agent, f.Rel()) }

// Key is File.Key for the source path of a stored row.
func Key(machine, agent, rel string) string {
	switch agent {
	case "codex":
		rel = strings.TrimSuffix(rel[strings.LastIndexByte(rel, '/')+1:], ".zst")
	case "claude":
		if _, after, ok := strings.Cut(rel, "/claude-profiles/"); ok {
			if _, session, ok := strings.Cut(after, "/projects/"); ok {
				rel = ".claude/projects/" + session
			}
		}
	}
	return machine + "|" + agent + "|" + rel
}

// Root is a home-like folder and the machine id its data is stored under.
type Root struct{ Machine, Dir string }

// Find lists the files of the given sources under each root, in a stable order.
// extra maps a source name to more home folders (for example other Codex homes).
func Find(roots []Root, names []string, extra map[string][]string) []File {
	out, _ := Discover(roots, names, extra)
	return out
}
func Discover(roots []Root, names []string, extra map[string][]string) ([]File, []error) {
	var errs []error
	record := func(err error) {
		if err != nil && !os.IsNotExist(err) {
			errs = append(errs, err)
		}
	}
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
					for _, p := range globChecked(home, g, record) {
						if fi, err := os.Stat(p); err != nil {
							record(err)
						} else if fi.Mode().IsRegular() {
							out = append(out, File{Agent: n, Machine: r.Machine, Root: rootFor(home, r.Dir, g), Path: p})
						}
					}
				}
			}
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Path < out[j].Path })
	return out, errs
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
	return globChecked(root, pattern, func(error) {})
}
func globChecked(root, pattern string, record func(error)) []string {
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
				record(err)
				return res
			}
			for _, e := range entries {
				if e.IsDir() {
					res = append(res, walk(filepath.Join(dir, e.Name()), i)...)
				}
			}
			return res
		}
		var matches []string
		if strings.ContainsAny(parts[i], "*?[") {
			entries, err := os.ReadDir(dir)
			if err != nil {
				record(err)
				return nil
			}
			for _, e := range entries {
				if match, _ := filepath.Match(parts[i], e.Name()); match {
					matches = append(matches, filepath.Join(dir, e.Name()))
				}
			}
		} else {
			matches = []string{filepath.Join(dir, parts[i])}
		}
		var res []string
		for _, m := range matches {
			if i < len(parts)-1 {
				if fi, err := os.Stat(m); err != nil || !fi.IsDir() {
					record(err)
					continue
				}
				// Orca links the history of its accounts to ~/.claude: do not read it twice.
				if fi, err := os.Lstat(m); err == nil && i > 0 && fi.Mode()&os.ModeSymlink != 0 && strings.Contains(pattern, "claude-profiles/") {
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

// Scan streams the complete non-blank lines past the saved position to fn, keeping st
// current as it goes: when fn runs, st already counts the line it is given, so st may be
// saved from inside fn once the rows of every line so far are stored. Memory use does not
// depend on the file size. A last line without a newline is left for the next run.
func Scan(path string, st *state.File, fn func(Line) error) error {
	if strings.HasSuffix(path, ".zst") {
		return scanZst(path, st, fn)
	}
	fi, err := os.Stat(path)
	if err != nil {
		return err
	}
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	var off, skip int64
	if st.Path == path {
		off = st.Offset
	} else {
		skip = st.Lines // same key, new path (Codex archive or another Codex home)
	}
	if off > fi.Size() || (off > 0 && !newlineAt(f, off-1)) {
		// The file was rewritten (it shrank, or the saved position is no longer the end of a
		// line): read it again from the start. Compaction drops the exact repeats.
		off, skip, st.Lines = 0, 0, 0
	}
	if _, err := f.Seek(off, io.SeekStart); err != nil {
		return err
	}
	n := int64(0)
	if off > 0 {
		n = st.Lines
	}
	st.Path = path
	r := bufio.NewReaderSize(f, 1<<20)
	pos := off
	for {
		b, err := r.ReadBytes('\n')
		if err == io.EOF {
			return nil // a partial last line is read again next time
		}
		if err != nil {
			return err
		}
		pos += int64(len(b))
		st.Offset = pos
		if len(bytes.TrimSpace(b)) == 0 {
			continue
		}
		no := n
		n++
		st.Lines = max(st.Lines, n)
		if no >= skip {
			if err := fn(Line{no, b[:len(b)-1]}); err != nil {
				return err
			}
		}
	}
}

func newlineAt(f *os.File, at int64) bool {
	b := make([]byte, 1)
	_, err := f.ReadAt(b, at)
	return err == nil && b[0] == '\n'
}

// scanZst streams a zstd file's lines; the saved position is the line count.
func scanZst(path string, st *state.File, fn func(Line) error) error {
	f, err := os.Open(path)
	if err != nil {
		return err
	}
	defer f.Close()
	d, err := zstd.NewReader(f, zstd.WithDecoderConcurrency(1), zstd.WithDecoderLowmem(true))
	if err != nil {
		return err
	}
	defer d.Close()
	skip := st.Lines
	r := bufio.NewReaderSize(d, 1<<20)
	var n int64
	for {
		b, err := r.ReadBytes('\n')
		if err != nil && err != io.EOF {
			return err
		}
		last := err == io.EOF
		if last && len(b) == 0 {
			return nil
		}
		// An archived file is complete, so its last line counts even without a newline.
		b = bytes.TrimSuffix(b, []byte{'\n'})
		if len(bytes.TrimSpace(b)) > 0 {
			no := n
			n++
			if no >= skip {
				st.Lines = max(st.Lines, n)
				if err := fn(Line{no, b}); err != nil {
					return err
				}
			}
		}
		if last {
			return nil
		}
	}
}

// AllLines returns every complete non-blank line of a file (.zst or plain).
func AllLines(path string) ([]Line, error) {
	var st state.File
	var out []Line
	err := Scan(path, &st, func(l Line) error { out = append(out, l); return nil })
	return out, err
}

// CountLines counts a file's complete non-blank lines (for .zst, every line) without
// holding the file in memory.
func CountLines(path string) (int64, error) {
	var st state.File
	var n int64
	err := Scan(path, &st, func(Line) error { n++; return nil })
	return n, err
}
