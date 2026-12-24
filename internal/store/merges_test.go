package store

import (
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/happytoolin/agentlog/internal/trace"
)

const month = "agent=claude/machine=m/month=2026-01"

// folder makes a partition folder with these files and lists, and returns the store.
func folder(t *testing.T, files, merges, list string) (root, dir string) {
	t.Helper()
	root = t.TempDir()
	dir = filepath.Join(root, filepath.FromSlash(month))
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, n := range strings.Fields(files) {
		if err := os.WriteFile(filepath.Join(dir, n), nil, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for name, text := range map[string]string{mergesFile: merges, SupersededFile: list} {
		if text == "" {
			continue
		}
		if err := os.WriteFile(filepath.Join(dir, name), []byte(text), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	return root, dir
}

func TestSuperseded(t *testing.T) {
	for _, c := range []struct {
		name, files, elsewhere, merges, list, want string
	}{
		{"an older version", "c", "", "", "a\nb\n", "a b"},
		{"merged", "c", "", "c\ta\tb\n", "a\nb\n", "a b"},
		{"merged twice", "d", "", "c\ta\tb\nd\tc\n", "a\nb\nc\n", "a b c"},
		{"the new file is lost", "", "", "c\ta\tb\n", "a\nb\n", ""},
		{"the new file is only elsewhere", "", "c", "c\ta\tb\n", "a\nb\n", "a b"},
		{"lost, then a merge of other files", "f", "", "c\ta\tb\nf\tx\ty\n", "a\nb\nx\ny\n", "x y"},
		{"stopped before the new file had its name", "b", "", "c\tb\n", "a\n", "a"},
		{"stopped, then merged", "d", "", "c\ta\tb\nd\ta\tb\n", "a\nb\n", "a b"},
		{"then merged by an older version", "e", "", "c\ta\tb\n", "a\nb\nc\nd\n", "a b c d"},
	} {
		root, dir := folder(t, c.files, c.merges, c.list)
		elsewhere := strings.Fields(c.elsewhere)
		look := func() string {
			sup := NewSuperseded(root, func(rel string) bool { return slices.Contains(elsewhere, strings.TrimPrefix(rel, month+"/")) })
			var got []string
			for _, n := range []string{"a", "b", "c", "d", "e", "f", "x", "y"} {
				if sup.Has(month + "/" + n) {
					got = append(got, n)
				}
			}
			before, _ := os.ReadFile(filepath.Join(dir, SupersededFile))
			if err := sup.Correct(month); err != nil {
				t.Fatal(err)
			}
			// Other machines read the names in the list and nothing else.
			after, _ := os.ReadFile(filepath.Join(dir, SupersededFile))
			names := slices.DeleteFunc(strings.Fields(string(after)), func(n string) bool { return strings.HasPrefix(n, takenBack) })
			if slices.Sort(names); !slices.Equal(names, got) {
				t.Errorf("%s: the list names %v, want %v", c.name, names, got)
			}
			if changed := string(before) != string(after); changed && len(after) <= len(before) {
				t.Errorf("%s: the list changed without getting longer", c.name)
			}
			return strings.Join(got, " ")
		}
		if got := look(); got != c.want {
			t.Errorf("%s: replaced %q, want %q", c.name, got, c.want)
		}
		if got := look(); got != c.want {
			t.Errorf("%s: after the correction %q, want %q", c.name, got, c.want)
		}
	}
}

// A merge can stop after each of its steps. The next run finishes it, or finds nothing changed.
func TestInterruptedMerge(t *testing.T) {
	p := Partition{"claude", "m", "2026-01"}
	for _, step := range []string{"noted", "named", "listed", "one removed", "a cut-off line"} {
		root := t.TempDir()
		dir := addAll(t, root, "r1", p, trace.Row{SessionID: "s1", Source: "a", Raw: "{}"})
		addAll(t, root, "r2", p, trace.Row{SessionID: "s2", Source: "b", Raw: "{}"})
		old, _ := filepath.Glob(filepath.Join(dir, "*.parquet"))
		kept := map[string][]byte{}
		for _, f := range old {
			kept[f], _ = os.ReadFile(f)
		}
		if err := Compact([]string{dir}, t.Logf); err != nil {
			t.Fatal(err)
		}
		merged, _ := filepath.Glob(filepath.Join(dir, "compact-*.parquet"))
		list := filepath.Join(dir, SupersededFile)
		// Go back to how the folder was after this step.
		for i, f := range old {
			if step != "one removed" || i > 0 {
				os.WriteFile(f, kept[f], 0o600)
			}
		}
		switch step {
		case "noted":
			os.Remove(list)
			os.Remove(merged[0])
		case "named":
			os.Remove(list)
		case "a cut-off line":
			os.WriteFile(list, []byte(filepath.Base(old[0])+"\npart-"), 0o600)
		}
		if err := FinishMerges([]string{dir}); err != nil {
			t.Fatal(err)
		}
		now, _ := filepath.Glob(filepath.Join(dir, "*.parquet"))
		want := merged
		if step == "noted" {
			want = old
		}
		if !slices.Equal(now, want) {
			t.Errorf("%s: files %v, want %v", step, now, want)
		}
		if got := column(t, root, "SELECT session_id FROM t ORDER BY 1"); !slices.Equal(got, []string{"s1", "s2"}) {
			t.Errorf("%s: sessions %v", step, got)
		}
		sup := NewSuperseded(root, nil)
		for _, f := range old {
			if rel, _ := filepath.Rel(root, f); sup.Has(filepath.ToSlash(rel)) != (step != "noted") {
				t.Errorf("%s: %s replaced: %v", step, filepath.Base(f), step == "noted")
			}
		}
	}
}

// Without its notes, a list alone does not justify removing anything.
func TestUnreadableNotes(t *testing.T) {
	root, dir := folder(t, "c", "", "a\n")
	if !NewSuperseded(root, nil).Has(month + "/a") {
		t.Fatal("a file merged by an older version is not replaced")
	}
	if err := os.Mkdir(filepath.Join(dir, mergesFile), 0o700); err != nil {
		t.Fatal(err)
	}
	unknown := func(why string) {
		t.Helper()
		sup := NewSuperseded(root, nil)
		if sup.Has(month + "/a") {
			t.Errorf("%s: replaced", why)
		}
		if err := sup.Correct(month); err == nil {
			t.Errorf("%s: no error", why)
		}
		if b, err := os.ReadFile(filepath.Join(dir, SupersededFile)); err != nil || string(b) != "a\n" {
			t.Errorf("%s: the list is %q, %v", why, b, err)
		}
	}
	unknown("the notes cannot be read")
	if err := os.Remove(filepath.Join(dir, mergesFile)); err != nil {
		t.Fatal(err)
	}
	// The system cannot say whether a file with such a name exists.
	if err := os.WriteFile(filepath.Join(dir, mergesFile), []byte("c\x00\ta\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	unknown("the new file cannot be looked up")
}
