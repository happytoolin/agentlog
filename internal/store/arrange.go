package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"fmt"
	"hash/maphash"
	"maps"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"

	duckdb "github.com/duckdb/duckdb-go/v2"
	"github.com/happytoolin/agentlog/internal/trace"
)

// Agents store the same large strings again and again: a screenshot is in the line of the
// tool call, in the lines of every subagent that starts with the same context, and in each
// compaction. zstd finds a repeat only a few MB back, and these are often gigabytes apart.
// So a merged file has each row that repeats a large string right after the row it repeats.
// All other rows keep their order, and the file stays plain Parquet with the same rows. Rows that
// name a session never move: of two with the same time, the last one in the file counts.

// inFileOrder are the agents whose rows never move. Cursor writes no times, or one time for a
// whole chat, so the order in the file is the only one there is.
var inFileOrder = []string{"cursor", "cursor-ide"}

// layoutKey is the Parquet metadata key that marks arranged files.
const (
	layoutKey     = "agentlog_layout"
	layoutVersion = "2"
)

const (
	// minRepeat is the length from which a repeated string is worth moving a row.
	minRepeat = 1024
	// smallRow is the size below which a row without a time stays where it is: the search index
	// takes the last of these in the file, such as the last title of a session.
	smallRow = 16 << 10
	// fast are the options of temporary files. Their row groups are small, so that several
	// threads can read them at once.
	fast = "FORMAT parquet, COMPRESSION zstd, COMPRESSION_LEVEL 1, ROW_GROUP_SIZE 10000, ROW_GROUP_SIZE_BYTES '32MB'"
	// writeThreads compress the final file.
	writeThreads = 2
	// chunkBytes is about how much uncompressed data is sorted in memory at a time.
	chunkBytes = 192 << 20
)

// writeArranged writes the rows of the query body to the file out in the arranged order.
// DuckDB cannot sort rows this large within the memory limit, so it goes in steps: write the
// rows as they come, find the order, write sorted chunks, and join these. When file is set,
// it is a Parquet file that already holds the rows of body, which saves the first step. Without
// move, the rows keep the order of body. mark and forms are what slimMark and
// SlimMarks say about the rows.
func writeArranged(db *sql.DB, body, file, out string, move bool, mark string, forms []string) error {
	if TempDir != "" {
		if err := os.MkdirAll(TempDir, 0o700); err != nil {
			return err
		}
		// What an interrupted run left. Only one runs at a time, because it holds the state lock.
		// No Glob here: the path of the folder can hold characters that mean something in a pattern.
		old, _ := os.ReadDir(TempDir)
		for _, d := range old {
			if strings.HasPrefix(d.Name(), "arrange-") {
				os.RemoveAll(filepath.Join(TempDir, d.Name()))
			}
		}
	}
	dir, err := os.MkdirTemp(TempDir, "arrange-")
	if err != nil {
		return err
	}
	defer os.RemoveAll(dir)
	write := func(query, file, options string) error {
		_, err := db.Exec(fmt.Sprintf("COPY (%s) TO %s (%s)", query, Quote(filepath.ToSlash(file)), options))
		return err
	}
	merged := file
	if merged == "" {
		merged = filepath.Join(dir, "merged.parquet")
		if err := write(body, merged, fast); err != nil {
			return err
		}
	}
	chunks := 0
	if move {
		if chunks, err = findOrder(db, merged); err != nil {
			return fmt.Errorf("find repeated strings: %w", err)
		}
	}
	files := []string{merged}
	if chunks > 0 {
		if files, err = sortChunks(db, merged, dir, chunks, write); err != nil {
			return err
		}
	}
	if chunks > 0 || file == "" { // files with small row groups: compress with more threads
		if _, err := db.Exec(fmt.Sprintf("SET threads=%d", min(writeThreads, runtime.NumCPU()))); err != nil {
			return err
		}
	}
	err = write("SELECT "+columnNames()+" FROM read_parquet(["+quotedList(files)+"], hive_partitioning=false)", out, compactOptions+metadata(true, mark, forms...))
	if _, e := db.Exec(fmt.Sprintf("SET threads=%d", CompactLimits.Threads)); err == nil {
		err = e
	}
	if err != nil {
		return err
	}
	// The caller deletes the files that hold these rows now, so make sure that none is lost.
	var want, got string
	for f, sum := range map[string]*string{merged: &want, out: &got} {
		if err := db.QueryRow(fmt.Sprintf("SELECT count(*) || ' rows, sum ' || coalesce(sum(hash(%s)), 0) FROM read_parquet(%s, hive_partitioning=false)",
			columnNames(), Quote(filepath.ToSlash(f)))).Scan(sum); err != nil {
			return err
		}
	}
	if want != got {
		return fmt.Errorf("the new file differs from its source: %s, not %s", got, want)
	}
	return nil
}

// sortChunks writes the rows of file to one sorted file per chunk of the table arranged. It
// reads the file once, a row group at a time, and splits each by chunk.
func sortChunks(db *sql.DB, file, dir string, chunks int, write func(query, file, options string) error) ([]string, error) {
	groups, err := RowGroups(db, file)
	if err != nil {
		return nil, err
	}
	for i, g := range groups {
		if err := write(fmt.Sprintf(`SELECT %s, pos, chunk FROM read_parquet(%s, hive_partitioning=false, file_row_number=true)
			JOIN (SELECT * FROM arranged WHERE rn >= %d AND rn < %d) ON rn = file_row_number WHERE file_row_number >= %d AND file_row_number < %d`,
			columnNames(), Quote(filepath.ToSlash(file)), g.From, g.To, g.From, g.To), filepath.Join(dir, fmt.Sprintf("split-%05d", i)), fast+", PARTITION_BY (chunk)"); err != nil {
			return nil, err
		}
	}
	files := make([]string, chunks)
	for i := range files {
		files[i] = filepath.Join(dir, fmt.Sprintf("chunk-%05d.parquet", i))
		var split []string
		for g := range groups {
			part := filepath.Join(dir, fmt.Sprintf("split-%05d", g), fmt.Sprintf("chunk=%d", i))
			names, err := os.ReadDir(part)
			if err != nil && !os.IsNotExist(err) { // a row group can have no rows of this chunk
				return nil, err
			}
			for _, n := range names {
				split = append(split, filepath.Join(part, n.Name()))
			}
		}
		if err := write(fmt.Sprintf("SELECT %s FROM read_parquet([%s], hive_partitioning=false) ORDER BY pos", columnNames(), quotedList(split)), files[i], fast); err != nil {
			return nil, err
		}
		for _, f := range split {
			os.Remove(f) // not needed any more, and they are large
		}
	}
	return files, nil
}

// findOrder fills the table arranged with the new position of every row of file, and the
// chunk it is in. It returns the number of chunks, or 0 when the rows can stay as they are.
func findOrder(db *sql.DB, file string) (int, error) {
	rows, err := db.Query(fmt.Sprintf(`SELECT ts IS NOT NULL, coalesce(strlen(raw), 0) + coalesce(strlen(text), 0),
		CASE WHEN strlen(raw) >= %d AND coalesce(type, '') NOT IN (%s) THEN long_strings(raw) ELSE '' END
		FROM read_parquet(%s, hive_partitioning=false, file_row_number=true) ORDER BY file_row_number`,
		minRepeat, quoteAll(slices.Sorted(maps.Keys(trace.TitleTypes))), Quote(filepath.ToSlash(file))))
	if err != nil {
		return 0, err
	}
	defer rows.Close()
	var o order
	for rows.Next() {
		var timed bool
		var size int64
		var strs string
		if err := rows.Scan(&timed, &size, &strs); err != nil {
			return 0, err
		}
		o.add(strs, size, timed)
	}
	if err := rows.Err(); err != nil {
		return 0, err
	}
	rows.Close()
	if o.moved == 0 {
		return 0, nil
	}
	ctx := context.Background()
	conn, err := db.Conn(ctx)
	if err != nil {
		return 0, err
	}
	defer conn.Close()
	if _, err := conn.ExecContext(ctx, "CREATE OR REPLACE TEMP TABLE arranged (rn BIGINT, pos BIGINT, chunk INTEGER)"); err != nil {
		return 0, err
	}
	chunk, filled := 0, int64(0)
	err = conn.Raw(func(c any) error {
		app, err := duckdb.NewAppender(c.(driver.Conn), "temp", "main", "arranged")
		if err != nil {
			return err
		}
		for pos, rn := range o.rows() {
			if filled > chunkBytes {
				chunk, filled = chunk+1, 0
			}
			filled += o.size[rn] + 200
			if err := app.AppendRow(int64(rn), int64(pos), int32(chunk)); err != nil {
				app.Close()
				return err
			}
		}
		return app.Close()
	})
	return chunk + 1, err
}

// order finds which rows repeat a large string of an earlier one. Rows are added in order.
type order struct {
	last   map[uint64]int32 // the last row with a string, by its hash
	parent []int32          // the row that a row goes after, or -1
	size   []int64
	moved  int
	shared map[int32]int
}

// add adds the next row. strs are its long strings, from listStrings.
func (o *order) add(strs string, size int64, timed bool) {
	if o.last == nil {
		o.last, o.shared = map[uint64]int32{}, map[int32]int{}
	}
	rn := int32(len(o.parent))
	clear(o.shared)
	for ; len(strs) >= 24; strs = strs[24:] {
		h, _ := strconv.ParseUint(strs[:16], 16, 64)
		n, _ := strconv.ParseUint(strs[16:24], 16, 32)
		if p, ok := o.last[h]; ok && p != rn {
			o.shared[p] += int(n)
		}
		o.last[h] = rn
	}
	best := int32(-1)
	for p, n := range o.shared {
		if best < 0 || n > o.shared[best] || n == o.shared[best] && p > best {
			best = p
		}
	}
	if !timed && size < smallRow {
		best = -1
	}
	if best >= 0 {
		o.moved++
	}
	o.parent, o.size = append(o.parent, best), append(o.size, size)
}

// rows returns the rows in their new order: each is followed by the ones that repeat it.
func (o *order) rows() []int32 {
	n := int32(len(o.parent))
	child, next := make([]int32, n), make([]int32, n)
	for i := range child {
		child[i], next[i] = -1, -1
	}
	for rn := n - 1; rn >= 0; rn-- { // backwards, so that children are in file order
		if p := o.parent[rn]; p >= 0 {
			next[rn], child[p] = child[p], rn
		}
	}
	out := make([]int32, 0, n)
	var stack []int32
	for root := range n {
		if o.parent[root] >= 0 {
			continue
		}
		stack = append(stack, root)
		for len(stack) > 0 {
			rn := stack[len(stack)-1]
			stack = stack[:len(stack)-1]
			out = append(out, rn)
			if rn != root && next[rn] >= 0 {
				stack = append(stack, next[rn])
			}
			if child[rn] >= 0 {
				stack = append(stack, child[rn])
			}
		}
	}
	return out
}

var stringSeed = maphash.MakeSeed()

// listStrings returns the hash and the length of every long string of a JSON text, as 16 and
// 8 hexadecimal digits. compactDB makes it a function of DuckDB, so that the lines themselves
// need not fit in memory as the result of a query.
func listStrings(raw string) (string, error) {
	var b []byte
	longStrings(raw, func(s string) {
		b = fmt.Appendf(b, "%016x%08x", maphash.String(stringSeed, s), uint32(len(s)))
	})
	return string(b), nil
}

// longStrings calls fn with every string of a JSON text that has at least minRepeat bytes,
// as it is written, without its quotes.
func longStrings(s string, fn func(string)) {
	for {
		i := strings.IndexByte(s, '"')
		if i < 0 {
			return
		}
		s = s[i+1:]
		end := 0
		for {
			j := strings.IndexByte(s[end:], '"')
			if j < 0 {
				return
			}
			end += j
			slashes := 0
			for slashes < end && s[end-1-slashes] == '\\' {
				slashes++
			}
			if slashes%2 == 0 {
				break
			}
			end++
		}
		if end >= minRepeat {
			fn(s[:end])
		}
		s = s[end+1:]
	}
}

// RowRange is a range of rows of a Parquet file: From is in it, To is not. Bytes is about how
// much memory the rows take.
type RowRange struct{ From, To, Bytes int64 }

// RowGroups returns the rows of each row group of a Parquet file. Reading a file by these
// ranges bounds the memory it takes.
func RowGroups(db *sql.DB, file string) ([]RowRange, error) {
	rows, err := db.Query("SELECT any_value(row_group_num_rows), sum(total_uncompressed_size)::BIGINT FROM parquet_metadata(" + Quote(filepath.ToSlash(file)) + ") GROUP BY row_group_id ORDER BY row_group_id")
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	var out []RowRange
	at := int64(0)
	for rows.Next() {
		var n, size int64
		if err := rows.Scan(&n, &size); err != nil {
			return nil, err
		}
		out = append(out, RowRange{at, at + n, size})
		at += n
	}
	return out, rows.Err()
}
