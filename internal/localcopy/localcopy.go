// Package localcopy mirrors the store into backup folders (external drive, NAS).
package localcopy

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"

	"github.com/happytoolin/agentlog/internal/store"
)

// Mirror copies new or changed Parquet files from src to dst. It removes a file from dst
// only when src shows it is obsolete: for this machine's partitions, when compaction
// recorded it as merged; for other machines, when src has files of that machine but not
// this one (it was merged on its own machine and pulled away). A lost or empty src, or a
// folder shared with other machines' backups, never loses data. It only touches
// agent=*/machine=*/month=*/*.parquet.
func Mirror(src, dst, machine string) (copied, removed int, err error) {
	if err := os.MkdirAll(dst, 0o700); err != nil {
		return 0, 0, err
	}
	want := map[string]bool{}
	machines := map[string]bool{}
	files, _ := filepath.Glob(filepath.Join(src, "agent=*", "machine=*", "month=*", "*.parquet"))
	for _, f := range files {
		fi, err := os.Stat(f)
		if err != nil {
			return copied, removed, err
		}
		rel, _ := filepath.Rel(src, f)
		rel = filepath.ToSlash(rel)
		want[rel] = true
		machines[machineOf(rel)] = true
		d := filepath.Join(dst, filepath.FromSlash(rel))
		if di, err := os.Stat(d); err == nil && di.Size() == fi.Size() && di.ModTime().Equal(fi.ModTime()) {
			continue
		}
		if err := copyFile(f, d); err != nil {
			return copied, removed, fmt.Errorf("copy %s: %w", rel, err)
		}
		if err := os.Chtimes(d, fi.ModTime(), fi.ModTime()); err != nil {
			return copied, removed, err
		}
		copied++
	}
	sup := store.NewSuperseded(src, func(rel string) bool {
		_, err := os.Stat(filepath.Join(dst, filepath.FromSlash(rel)))
		return err == nil
	})
	have, _ := filepath.Glob(filepath.Join(dst, "agent=*", "machine=*", "month=*", "*.parquet"))
	for _, f := range have {
		rel, _ := filepath.Rel(dst, f)
		rel = filepath.ToSlash(rel)
		if want[rel] {
			continue
		}
		m := machineOf(rel)
		obsolete := sup.Has(rel)
		if !store.IsOwn(m, machine) {
			obsolete = machines[m]
		}
		if obsolete {
			if err := os.Remove(f); err != nil {
				return copied, removed, err
			}
			removed++
		}
	}
	return copied, removed, nil
}

func machineOf(rel string) string {
	parts := strings.Split(rel, "/")
	if len(parts) < 2 {
		return ""
	}
	return strings.TrimPrefix(parts[1], "machine=")
}

func copyFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o700); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	out, err := os.CreateTemp(filepath.Dir(dst), ".copy-*")
	if err != nil {
		return err
	}
	tmp := out.Name()
	defer os.Remove(tmp)
	if _, err := io.Copy(out, in); err != nil {
		out.Close()
		os.Remove(tmp)
		return err
	}
	if err := out.Close(); err != nil {
		return err
	}
	return os.Rename(tmp, dst)
}
