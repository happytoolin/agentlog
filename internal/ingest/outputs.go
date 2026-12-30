package ingest

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"errors"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/happytoolin/agentlog/internal/config"
	"github.com/happytoolin/agentlog/internal/sources"
	"github.com/happytoolin/agentlog/internal/state"
	"github.com/happytoolin/agentlog/internal/store"
	"github.com/happytoolin/agentlog/internal/trace"
)

// OutputType is the type of the rows that ToolOutputs stores.
const OutputType = "tool-output"

// maxOutput is the size above which only the name and size of a file are stored.
const maxOutput = 64 << 20

// output is the raw line of such a row. A file that is not text is in Data, in the form in
// which transcripts have images, so [slim] webp_images covers it.
type output struct {
	Type      string `json:"type"`
	File      string `json:"file"`
	Size      int64  `json:"size"`
	Text      string `json:"text,omitempty"`
	MediaType string `json:"media_type,omitempty"`
	Data      string `json:"data,omitempty"`
	Omitted   bool   `json:"omitted,omitempty"` // too large
}

// ToolOutputs stores the files in which Claude Code and Cursor keep tool results that are too long
// for the transcript, which has only their beginning. Each file is one row of its session, without a
// text column: the index has the beginning already. It returns the number of new rows.
func ToolOutputs(c *config.Config) (int64, error) {
	st, err := state.Load(config.StateDir())
	if err != nil {
		return 0, err
	}
	roots, _ := Roots(c) // Run reports the errors
	var files []sources.File
	var errs []error
	for name, list := range map[string]func([]sources.Root) ([]sources.File, []error){"claude": sources.ToolOutputs, "cursor": sources.CursorOutputs} {
		if slices.Contains(c.Sources, name) {
			found, issues := list(roots)
			files, errs = append(files, found...), append(errs, issues...)
		}
	}
	var w *store.Writer
	done := map[string]*state.File{}
	flush := func() error {
		if w == nil {
			return nil
		}
		if err := w.Flush(); err != nil {
			return err
		}
		for k, f := range done {
			st.Files[k] = f
		}
		clear(done)
		return st.Save()
	}
	for _, f := range files {
		fi, err := os.Stat(f.Path)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		key, sig := "output|"+f.Key(), []int64{fi.Size(), fi.ModTime().Unix()}
		if old := st.Files[key]; done[key] != nil || old != nil && slices.Equal(old.Sig, sig) {
			continue
		}
		if time.Since(fi.ModTime()) < sources.Quiet { // the command can still be writing it
			continue
		}
		session := filepath.Base(filepath.Dir(filepath.Dir(f.Path)))
		if f.Agent == "cursor" { // the message with the beginning says which session it is
			ref := st.Files[outputKey(f.Machine, strings.TrimSuffix(filepath.Base(f.Path), ".txt"))]
			if ref == nil {
				continue
			}
			session = ref.Path
		}
		raw, err := readOutput(f.Path, fi.Size())
		if err != nil {
			errs = append(errs, err)
			continue
		}
		if w == nil {
			if w, err = store.NewWriter(c.StoreDir(), "outputs-"+time.Now().UTC().Format("20060102T150405")); err != nil {
				return 0, err
			}
			defer w.Close()
		}
		at := fi.ModTime().UTC().Truncate(time.Millisecond)
		row := trace.Row{Agent: f.Agent, Machine: f.Machine, SessionID: session, TS: &at,
			Type: OutputType, Source: f.Rel() + "#output", Raw: raw}
		if err := w.Add(store.Partition{Agent: f.Agent, Machine: f.Machine, Month: row.Month("")}, &row); err != nil {
			return w.Rows, err
		}
		done[key] = &state.File{Sig: sig}
		if w.Buffered() >= FlushBytes {
			if err := flush(); err != nil {
				return w.Rows, err
			}
		}
	}
	if err := flush(); err != nil {
		return 0, err
	}
	if w == nil {
		return 0, errors.Join(errs...)
	}
	return w.Rows, errors.Join(errs...)
}

func readOutput(path string, size int64) (string, error) {
	o := output{Type: OutputType, File: filepath.Base(path), Size: size}
	if size > maxOutput {
		o.Omitted = true
	} else {
		b, err := os.ReadFile(path)
		if err != nil {
			return "", err
		}
		if utf8.Valid(b) && !bytes.HasPrefix(b, []byte("%PDF-")) {
			o.Text = string(b)
		} else {
			o.MediaType, o.Data = http.DetectContentType(b), base64.StdEncoding.EncodeToString(b)
		}
	}
	var out bytes.Buffer
	e := json.NewEncoder(&out)
	e.SetEscapeHTML(false)
	err := e.Encode(o)
	return string(bytes.TrimSpace(out.Bytes())), err
}
