// Package state records how far each source file has been read.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"
)

// File is the read position of one source file.
//
// Offset/Path/Lines describe plain JSONL files. Codex moves finished sessions to
// archived_sessions/<name>.zst; both paths share one key, and Lines tells how many
// lines of the archived copy were already stored.
type File struct {
	Sig    []int64        `json:"sig,omitempty"`     // size, mtime (seconds) at the last read
	ZstSig []int64        `json:"zst_sig,omitempty"` // same, for a .zst copy
	Offset int64          `json:"offset,omitempty"`
	Path   string         `json:"path,omitempty"`
	Lines  int64          `json:"lines,omitempty"`
	Ctx    map[string]any `json:"ctx,omitempty"` // per-file values carried across lines
}

// State is the whole ingest state.
type State struct {
	Files map[string]*File `json:"files"`
	path  string
}

func Load(dir string) (*State, error) {
	p := filepath.Join(dir, "state.json")
	s := &State{Files: map[string]*File{}, path: p}
	b, err := os.ReadFile(p)
	if errors.Is(err, os.ErrNotExist) {
		return s, nil
	}
	if err != nil {
		return nil, err
	}
	if err := json.Unmarshal(b, s); err != nil {
		return nil, fmt.Errorf("%s: %w", p, err)
	}
	if s.Files == nil {
		s.Files = map[string]*File{}
	}
	return s, nil
}

func (s *State) Save() error {
	if err := os.MkdirAll(filepath.Dir(s.path), 0o700); err != nil {
		return err
	}
	b, err := json.Marshal(s)
	if err != nil {
		return err
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, s.path)
}

// CtxString returns a string value from a file's context.
func (f *File) CtxString(k string) string {
	if v, ok := f.Ctx[k].(string); ok {
		return v
	}
	return ""
}

// Lock makes sure only one agentlog run writes at a time. A lock older than 6 hours
// is treated as left over from a crash.
type Lock struct{ path string }

var ErrLocked = errors.New("another agentlog run is active")

func Acquire(dir string) (*Lock, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	p := filepath.Join(dir, "lock")
	if b, err := os.ReadFile(p); err == nil {
		// A lock whose process is gone was left by a crash; a lock older than 6 hours is
		// treated the same where process checks are not available.
		pid, _ := strconv.Atoi(strings.TrimSpace(string(b)))
		fi, _ := os.Stat(p)
		if (pid > 0 && !processAlive(pid)) || (fi != nil && time.Since(fi.ModTime()) > 6*time.Hour) {
			os.Remove(p)
		}
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		if errors.Is(err, os.ErrExist) {
			return nil, ErrLocked
		}
		return nil, err
	}
	f.WriteString(strconv.Itoa(os.Getpid()))
	f.Close()
	return &Lock{p}, nil
}

func (l *Lock) Release() { os.Remove(l.path) }
