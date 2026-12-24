// Package deletions records which sessions the user deleted.
//
// Each machine appends to its own list, <store>/.deleted/<machine>.jsonl, and sync shares
// the lists through the bucket, so a session can be deleted from any machine. A deleted
// session is hidden from every query at once. When its purge time has passed, each machine
// removes the session's rows from its own store files and no longer stores new ones; until
// then it can be restored.
package deletions

import (
	"bufio"
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"
)

// Dir is the folder in the store (and in the bucket) that holds the lists.
const Dir = ".deleted"

// Grace is how long a deleted session can be restored.
const Grace = 7 * 24 * time.Hour

// Key names a session on every machine.
type Key struct {
	Agent   string `json:"agent"`
	Session string `json:"session"`
}

// Entry is one line of a list: a session was deleted (Purge is set) or restored.
type Entry struct {
	Key
	At       time.Time `json:"at"`
	Purge    time.Time `json:"purge,omitzero"`
	Restored bool      `json:"restored,omitempty"`
}

// Set holds the sessions that are deleted now.
type Set map[Key]Entry

// File is the list machine writes.
func File(root, machine string) string { return filepath.Join(root, Dir, machine+".jsonl") }

func files(root string) []string {
	fs, _ := filepath.Glob(filepath.Join(root, Dir, "*.jsonl"))
	sort.Strings(fs)
	return fs
}

// Stamp changes whenever a list changes, so long-lived readers know when to load again.
func Stamp(root string) string {
	var b strings.Builder
	for _, f := range files(root) {
		if fi, err := os.Stat(f); err == nil {
			fmt.Fprintf(&b, "%s:%d:%d;", filepath.Base(f), fi.Size(), fi.ModTime().UnixNano())
		}
	}
	return b.String()
}

// Load merges the lists of every machine. The latest entry of a session wins, but a
// session whose purge time passed before it was restored stays deleted: its rows are gone.
func Load(root string) (Set, error) {
	var all []Entry
	for _, f := range files(root) {
		b, err := os.ReadFile(f)
		if err != nil {
			return nil, err
		}
		sc := bufio.NewScanner(bytes.NewReader(b))
		for sc.Scan() {
			var e Entry
			// A line cut off by a crash must not stop backups.
			if json.Unmarshal(sc.Bytes(), &e) == nil && e.Session != "" && e.Agent != "" {
				all = append(all, e)
			}
		}
	}
	sort.SliceStable(all, func(i, j int) bool { return all[i].At.Before(all[j].At) })
	s := Set{}
	for _, e := range all {
		if old, ok := s[e.Key]; ok && !old.Purge.After(e.At) {
			continue
		}
		if e.Restored {
			delete(s, e.Key)
		} else {
			s[e.Key] = e
		}
	}
	return s, nil
}

// Append adds entries to machine's own list.
func Append(root, machine string, es []Entry) error {
	var b bytes.Buffer
	for _, e := range es {
		if e.Agent == "" || e.Session == "" {
			return fmt.Errorf("a deletion needs an agent and a session id")
		}
		l, err := json.Marshal(e)
		if err != nil {
			return err
		}
		b.Write(append(l, '\n'))
	}
	return AppendRaw(root, machine, b.Bytes())
}

// AppendRaw adds complete lines to machine's own list.
func AppendRaw(root, machine string, lines []byte) error {
	if len(lines) == 0 {
		return nil
	}
	p := File(root, machine)
	if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
		return err
	}
	old, err := os.ReadFile(p)
	if err != nil && !os.IsNotExist(err) {
		return err
	}
	if len(old) > 0 && old[len(old)-1] != '\n' {
		lines = append([]byte{'\n'}, lines...) // the last write was cut off
	}
	f, err := os.OpenFile(p, os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	_, err = f.Write(lines)
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	return err
}

// Due returns the sessions whose rows must be gone from the store at time now.
func (s Set) Due(now time.Time) Set {
	out := Set{}
	for k, e := range s {
		if !e.Purge.After(now) {
			out[k] = e
		}
	}
	return out
}

// ByAgent groups the session ids by agent, sorted.
func (s Set) ByAgent() map[string][]string {
	out := map[string][]string{}
	for k := range s {
		out[k.Agent] = append(out[k.Agent], k.Session)
	}
	for _, ids := range out {
		sort.Strings(ids)
	}
	return out
}

// Fingerprint identifies the sessions in the set.
func (s Set) Fingerprint() string {
	var ks []string
	for k := range s {
		ks = append(ks, k.Agent+"|"+k.Session)
	}
	sort.Strings(ks)
	h := sha256.Sum256([]byte(strings.Join(ks, "\n")))
	return hex.EncodeToString(h[:])
}
