// Package skills embeds the agent skills that `agentlog install-skill` writes.
package skills

import (
	"bytes"
	"embed"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
)

//go:embed */SKILL.md
var files embed.FS

// Names lists the embedded skills.
func Names() ([]string, error) {
	entries, err := fs.ReadDir(files, ".")
	if err != nil {
		return nil, err
	}
	var out []string
	for _, e := range entries {
		if e.IsDir() {
			out = append(out, e.Name())
		}
	}
	return out, nil
}

// Text is the content of skill name, without the header that is for the agent's skill list.
func Text(name string) (string, error) {
	b, err := files.ReadFile(name + "/SKILL.md")
	s := strings.ReplaceAll(string(b), "\r\n", "\n")
	if _, body, ok := strings.Cut(strings.TrimPrefix(s, "---\n"), "\n---\n"); ok {
		s = strings.TrimLeft(body, "\n")
	}
	return s, err
}

// Current reports whether dir holds this version of skill name.
func Current(name, dir string) bool {
	want, _ := files.ReadFile(name + "/SKILL.md")
	have, err := os.ReadFile(filepath.Join(dir, "SKILL.md"))
	return err == nil && bytes.Equal(want, have)
}

// Write writes skill name to dir/SKILL.md. A symlink at dir is replaced.
func Write(name, dir string) error {
	b, err := files.ReadFile(name + "/SKILL.md")
	if err != nil {
		return err
	}
	if fi, err := os.Lstat(dir); err == nil && fi.Mode()&os.ModeSymlink != 0 {
		os.Remove(dir)
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(dir, "SKILL.md"), b, 0o644)
}
