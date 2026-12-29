package store

import (
	"fmt"
	"os"
	"path/filepath"
	"runtime"
)

// TempDir is where DuckDB spills when a query needs more memory than its limit. main sets
// it to a folder in the state directory; without it DuckDB would use ./.tmp in whatever
// folder the process runs in (/ for launchd jobs, where it cannot write).
var TempDir string

// Memory limits per DuckDB use. Queries run inside the long-lived MCP server; ingest,
// compaction and indexing run in the scheduled job. DuckDB's limit does not cover large
// string values held by scans, so jobs that read the raw column in bulk use one thread:
// each reading thread holds a whole row group.
var (
	QueryLimits   = DuckLimits{Memory: "2GB", Threads: 2}
	WideLimits    = DuckLimits{Memory: "2GB", Threads: max(2, min(8, runtime.NumCPU()/2))} // for queries that do not read raw
	WriterLimits  = DuckLimits{Memory: "1GB", Threads: 4}
	CompactLimits = DuckLimits{Memory: "2GB", Threads: 1}
	IndexLimits   = DuckLimits{Memory: "3GB", Threads: 1} // several readers share it
)

// DuckLimits bound one DuckDB database.
type DuckLimits struct {
	Memory  string
	Threads int
}

// Limits returns the SET statements that apply l.
func Limits(l DuckLimits) []string {
	s := []string{
		fmt.Sprintf("SET memory_limit=%s", Quote(l.Memory)),
		fmt.Sprintf("SET threads=%d", min(l.Threads, max(1, runtime.NumCPU()))),
	}
	if TempDir != "" && os.MkdirAll(TempDir, 0o700) == nil {
		s = append(s, fmt.Sprintf("SET temp_directory=%s", Quote(filepath.ToSlash(TempDir))))
	}
	return s
}
