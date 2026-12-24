package state

import (
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"
)

// The state belongs to a specific machine and archive. An unavailable mount must
// never be silently replaced by a new directory with the old source offsets.
type archive struct{ Root, Machine, ID string }

func readBinding(dir string) (archive, error) {
	var a archive
	b, err := os.ReadFile(filepath.Join(dir, "archive.json"))
	if err == nil {
		err = json.Unmarshal(b, &a)
	}
	return a, err
}

func Check(dir, root, machine string) error {
	a, err := readBinding(dir)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	if abs != a.Root || machine != a.Machine {
		return fmt.Errorf("state belongs to %s at %s. Restore those settings or use a separate AGENTLOG_STATE for a new archive", a.Machine, a.Root)
	}
	b, err := os.ReadFile(filepath.Join(root, ".agentlog-id"))
	if err != nil || a.ID == "" || strings.TrimSpace(string(b)) != a.ID {
		return fmt.Errorf("archive identity missing or changed at %s. Reconnect the volume or restore the original archive including .agentlog-id before syncing", root)
	}
	return nil
}

// Bind is called while holding the state lock. Legacy stores get a marker on
// their first successful identification, before any new offsets are committed.
func Bind(dir, root, machine string) error {
	if _, err := readBinding(dir); !errors.Is(err, os.ErrNotExist) {
		return Check(dir, root, machine)
	}
	st, err := Load(dir)
	if err != nil {
		return err
	}
	if len(st.Files) > 0 {
		matches, err := filepath.Glob(filepath.Join(root, "agent=*", "machine="+machine+"*", "month=*", "*.parquet"))
		if err != nil {
			return err
		}
		own := false
		for _, m := range matches {
			name := filepath.Base(filepath.Dir(filepath.Dir(m)))
			if name == "machine="+machine || strings.HasPrefix(name, "machine="+machine+".") {
				own = true
				break
			}
		}
		if !own {
			return errors.New("existing offsets but no matching archive. Restore the original store, or use a fresh AGENTLOG_STATE for a new archive")
		}
	}
	abs, err := filepath.Abs(root)
	if err != nil {
		return err
	}
	if err = os.MkdirAll(abs, 0700); err != nil {
		return err
	}
	p := filepath.Join(abs, ".agentlog-id")
	f, err := os.OpenFile(p, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err == nil {
		_, err = f.WriteString(rand.Text() + "\n")
		if e := f.Close(); err == nil {
			err = e
		}
	}
	if err != nil && !errors.Is(err, os.ErrExist) {
		return err
	}
	b, err := os.ReadFile(p)
	if err != nil {
		return err
	}
	id := strings.TrimSpace(string(b))
	if id == "" {
		return errors.New("empty archive identity")
	}
	return saveJSON(dir, "archive.json", archive{abs, machine, id})
}

func saveJSON(dir, name string, v any) error {
	f, err := os.CreateTemp(dir, ".state-*")
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	err = json.NewEncoder(f).Encode(v)
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err != nil {
		return err
	}
	return os.Rename(f.Name(), filepath.Join(dir, name))
}

// Health contains no source paths, credentials or transcript content.
type Health struct {
	Outcome string `json:"outcome"`
	Stage   string `json:"stage,omitempty"`
	Attempt string `json:"attempt,omitempty"`
	Ingest  string `json:"ingest,omitempty"`
	Indexed string `json:"indexed,omitempty"`
	Cloud   string `json:"cloud,omitempty"`
	Mirrors string `json:"mirrors,omitempty"`
	Skipped int    `json:"skipped"`
}

// ReadHealth returns the health that the last sync saved. The outcome is "interrupted" if that
// sync was killed, and "stale" if there was none for a day.
func ReadHealth(dir string) Health {
	b, err := os.ReadFile(filepath.Join(dir, "health.json"))
	var h Health
	if err != nil || json.Unmarshal(b, &h) != nil {
		return Health{Outcome: "unknown"}
	}
	if h.Outcome == "running" {
		if l, err := Acquire(dir); err == nil {
			l.Release()
			h.Outcome = "interrupted"
		}
	}
	if at, err := time.Parse(time.RFC3339, h.Attempt); h.Outcome == "ok" && err == nil && time.Since(at) > 24*time.Hour {
		h.Outcome = "stale"
	}
	return h
}

func (h Health) Save(dir string) error { return saveJSON(dir, "health.json", h) }
