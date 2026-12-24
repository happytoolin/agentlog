package store

import (
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
)

// A merge puts the rows of all files of a folder into one new file. The old files are then in
// the way: here, in the bucket, on other machines and in local copies. They may go from each
// place only if their rows are in a file that exists, so a merge goes in these steps, and can
// stop after any of them:
//
//  1. note in mergesFile which files the new one is made of
//  2. give the new file its name
//  3. add the old files to SupersededFile
//  4. remove the old files
//
// FinishMerges does what is left after step 2.

const (
	// SupersededFile lists, per partition folder, the files that a merge replaced, one name per
	// line. push uploads it, so that other machines ignore these files from then on.
	SupersededFile = ".superseded"
	// mergesFile has a line for each merge: the name of the new file and those of the old ones,
	// with tabs between them. It stays on this machine.
	mergesFile = ".merges"
)

// merges returns the new files that each file of a folder was merged into. There can be more
// than one: the first may never have got its name.
func merges(dir string) (map[string][]string, error) {
	b, err := os.ReadFile(filepath.Join(dir, mergesFile))
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	out := map[string][]string{}
	for l := range strings.Lines(string(b)) {
		names := strings.Split(strings.TrimSpace(l), "\t")
		for _, n := range names[1:] {
			out[n] = append(out[n], names[0])
		}
	}
	return out, nil
}

// takenBack stands before names in the list that do not count any more. The list never gets
// shorter, because push sees by its size whether the bucket has it.
const takenBack = "-"

func listed(dir string) ([]string, error) {
	b, err := os.ReadFile(filepath.Join(dir, SupersededFile))
	if err != nil && !os.IsNotExist(err) {
		return nil, err
	}
	return strings.Fields(string(b)), nil
}

// exists is false only if the file is certainly not there.
func exists(file string) (bool, error) {
	_, err := os.Stat(file)
	if os.IsNotExist(err) {
		return false, nil
	}
	return err == nil, err
}

// Superseded knows which files of the store at root have their rows in another file.
type Superseded struct {
	root  string
	also  func(rel string) bool
	cache map[string]replaced
}

// replaced are the files of a folder whose rows are in another file, or why that is not known.
type replaced struct {
	names map[string]bool
	err   error
}

// NewSuperseded looks at the lists in the store at root. A new file counts if it is there, or if
// also reports it, which says what another place has (nil for none).
func NewSuperseded(root string, also func(rel string) bool) *Superseded {
	return &Superseded{root: root, also: also, cache: map[string]replaced{}}
}

// Has reports whether the rows of the store file at rel (agent=…/machine=…/month=…/name.parquet,
// with forward slashes) are in a file that replaced it. It is false for the last copy of rows,
// also when the list names it: the new file can get lost before it is anywhere else. It is false
// too when that cannot be found out.
func (s *Superseded) Has(rel string) bool {
	i := strings.LastIndexByte(rel, '/')
	return i >= 0 && s.look(rel[:i]).names[rel[i+1:]]
}

func (s *Superseded) look(dir string) replaced {
	r, ok := s.cache[dir]
	if !ok {
		if r.names, r.err = s.names(dir); r.err != nil {
			r.names = nil
		}
		s.cache[dir] = r
	}
	return r
}

func (s *Superseded) names(dir string) (map[string]bool, error) {
	folder := filepath.Join(s.root, filepath.FromSlash(dir))
	by, err := merges(folder)
	if err != nil {
		return nil, err
	}
	list, err := listed(folder)
	if err != nil {
		return nil, err
	}
	inList := map[string]bool{}
	for _, n := range list {
		inList[n] = true
	}
	var kept func(name string, depth int) bool
	kept = func(name string, depth int) bool { // whether a file with the rows of this one exists
		for _, n := range by[name] {
			here, e := exists(filepath.Join(folder, n))
			if e != nil {
				err = e
			}
			if here || s.also != nil && s.also(dir+"/"+n) {
				return true
			}
			if depth < 1000 && kept(n, depth+1) {
				return true
			}
		}
		// Older versions listed what they merged, but not into which file.
		return len(by[name]) == 0 && inList[name]
	}
	m := map[string]bool{}
	for _, n := range list {
		if kept(n, 0) {
			m[n] = true
		}
	}
	return m, err
}

// Correct takes back the names of files that are the last copy of their rows from the list of a
// folder, because other machines go by the list alone. If it is not certain which these are, it
// returns an error: a name that is taken back by mistake brings an old file back to them.
func (s *Superseded) Correct(dir string) error {
	folder := filepath.Join(s.root, filepath.FromSlash(dir))
	r := s.look(dir)
	if r.err != nil {
		return r.err
	}
	list, err := listed(folder)
	if err != nil {
		return err
	}
	changed := false
	for i, name := range list {
		if !r.names[name] && !strings.HasPrefix(name, takenBack) {
			list[i], changed = takenBack+name, true
		}
	}
	if !changed {
		return nil
	}
	file := filepath.Join(folder, SupersededFile)
	tmp := file + ".tmp"
	if err := os.WriteFile(tmp, []byte(strings.Join(list, "\n")+"\n"), 0o600); err != nil {
		return err
	}
	return os.Rename(tmp, file)
}

// FinishMerges completes merges of these folders that were interrupted after the new file got
// its name. Until then the rows are there twice, or the list lacks an old file that is gone.
func FinishMerges(dirs []string) error {
	for _, d := range dirs {
		there := func(name string) bool {
			ok, _ := exists(filepath.Join(d, name))
			return ok
		}
		all, err := merges(d)
		if err != nil {
			return err
		}
		list, err := listed(d)
		if err != nil {
			return err
		}
		var old []string
		for name, by := range all {
			if !there(name) && slices.Contains(list, name) {
				continue
			}
			for _, n := range by {
				if there(n) {
					old = append(old, name)
					break
				}
			}
		}
		if err := dropMerged(d, old); err != nil {
			return err
		}
	}
	return nil
}

// RemoveTemp removes the files that a killed run was still writing. Only the holder of the lock
// may call it.
func RemoveTemp(root string) {
	files, _ := filepath.Glob(filepath.Join(root, "agent=*", "machine=*", "month=*", "*.tmp"))
	for _, f := range files {
		os.Remove(f)
	}
}

// dropMerged lists the files as superseded and removes them.
func dropMerged(dir string, names []string) error {
	if len(names) == 0 {
		return nil
	}
	if err := appendLines(filepath.Join(dir, SupersededFile), strings.Join(names, "\n")); err != nil {
		return err
	}
	var errs []error
	for _, n := range names {
		if err := os.Remove(filepath.Join(dir, n)); err != nil && !os.IsNotExist(err) {
			errs = append(errs, err)
		}
	}
	return errors.Join(errs...)
}

// appendLines adds text to a file, on a line of its own even if the last write was cut off, and
// waits for the disk.
func appendLines(file, text string) error {
	f, err := os.OpenFile(file, os.O_CREATE|os.O_APPEND|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	if n := fi.Size(); n > 0 {
		last := make([]byte, 1)
		if _, err := f.ReadAt(last, n-1); err != nil {
			return err
		}
		if last[0] != '\n' {
			text = "\n" + text
		}
	}
	if _, err := f.WriteString(text + "\n"); err != nil {
		return err
	}
	return errors.Join(f.Sync(), f.Close())
}
