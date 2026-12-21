package store

import (
	"fmt"
	"path/filepath"
	"sort"
	"strings"

	"github.com/spa5k/agentlog/internal/redact"
)

// SecretCounts counts, per machine and kind, the stored rows whose text or raw line holds
// a secret by the current redaction rules. It reads one partition folder at a time with
// one thread: raw is most of the store, and a whole-store scan would need gigabytes.
func SecretCounts(root string) (*Result, error) {
	db, err := compactDB()
	if err != nil {
		return nil, err
	}
	defer db.Close()
	names := redact.Names()
	var cols []string
	for _, n := range names {
		cols = append(cols, fmt.Sprintf("count(*) FILTER (WHERE %s OR %s)", redact.MatchesKind("text", n), redact.MatchesKind("raw", n)))
	}
	dirs, _ := filepath.Glob(filepath.Join(root, "agent=*", "machine=*", "month=*"))
	sort.Strings(dirs)
	type key struct{ machine, kind string }
	counts := map[key]int64{}
	for _, d := range dirs {
		parts, _ := filepath.Glob(filepath.Join(d, "*.parquet"))
		if len(parts) == 0 {
			continue
		}
		machine := strings.TrimPrefix(filepath.Base(filepath.Dir(d)), "machine=")
		vals := make([]int64, len(names))
		ptrs := make([]any, len(names))
		for i := range vals {
			ptrs[i] = &vals[i]
		}
		if err := loadCandidates(db, quotedList(parts)); err != nil {
			return nil, fmt.Errorf("%s: %w", d, err)
		}
		if err := db.QueryRow("SELECT " + strings.Join(cols, ", ") + " FROM cand").Scan(ptrs...); err != nil {
			return nil, fmt.Errorf("%s: %w", d, err)
		}
		for i, v := range vals {
			if v > 0 {
				counts[key{machine, names[i]}] += v
			}
		}
	}
	res := &Result{Columns: []string{"machine", "kind", "rows"}, Rows: [][]any{}}
	for k, v := range counts {
		res.Rows = append(res.Rows, []any{k.machine, k.kind, v})
	}
	sort.Slice(res.Rows, func(i, j int) bool {
		a, b := res.Rows[i], res.Rows[j]
		if a[0] != b[0] {
			return a[0].(string) < b[0].(string)
		}
		return a[2].(int64) > b[2].(int64)
	})
	if len(res.Rows) == 0 {
		res.Note = "no secrets found by the current rules"
	}
	return res, nil
}
