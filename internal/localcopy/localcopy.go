// Package localcopy mirrors the store into backup folders (external drive, NAS).
package localcopy

import (
	"fmt"
	"io"
	"os"
	"path/filepath"
	"strings"
)

// Mirror copies new or changed Parquet files from src to dst and removes files in dst
// that are gone from src. It only touches agent=*/machine=*/month=*/*.parquet.
func Mirror(src, dst string) (copied, removed int, err error) {
	if err := os.MkdirAll(dst, 0o755); err != nil {
		return 0, 0, err
	}
	want := map[string]os.FileInfo{}
	files, _ := filepath.Glob(filepath.Join(src, "agent=*", "machine=*", "month=*", "*.parquet"))
	for _, f := range files {
		fi, err := os.Stat(f)
		if err != nil {
			return copied, removed, err
		}
		rel, _ := filepath.Rel(src, f)
		want[rel] = fi
		d := filepath.Join(dst, rel)
		if di, err := os.Stat(d); err == nil && di.Size() == fi.Size() {
			continue
		}
		if err := copyFile(f, d); err != nil {
			return copied, removed, fmt.Errorf("copy %s: %w", rel, err)
		}
		copied++
	}
	have, _ := filepath.Glob(filepath.Join(dst, "agent=*", "machine=*", "month=*", "*.parquet"))
	for _, f := range have {
		rel, _ := filepath.Rel(dst, f)
		if _, ok := want[rel]; !ok && strings.HasSuffix(f, ".parquet") {
			if os.Remove(f) == nil {
				removed++
			}
		}
	}
	return copied, removed, nil
}

func copyFile(src, dst string) error {
	if err := os.MkdirAll(filepath.Dir(dst), 0o755); err != nil {
		return err
	}
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()
	tmp := dst + ".tmp"
	out, err := os.Create(tmp)
	if err != nil {
		return err
	}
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
