// Package state records how far each source file has been read.
package state

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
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
	return saveJSON(filepath.Dir(s.path), filepath.Base(s.path), s)
}

// CtxString returns a string value from a file's context.
func (f *File) CtxString(k string) string {
	if v, ok := f.Ctx[k].(string); ok {
		return v
	}
	return ""
}

// Keep the inode in place. The OS releases the advisory lock on close or crash.
type Lock struct{ file *os.File }

var ErrLocked = errors.New("another agentlog run is active")

func Acquire(dir string) (*Lock, error) {
	if err := os.MkdirAll(dir, 0700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(dir, "writer.lock"), os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return nil, err
	}
	if err := tryLock(f); err != nil {
		f.Close()
		return nil, err
	}
	return &Lock{f}, nil
}

func (l *Lock) Release() { l.file.Close() }
