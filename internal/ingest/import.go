package ingest

import (
	"crypto/md5"
	"database/sql"
	"encoding/binary"
	"fmt"
	"path/filepath"
	"strings"
	"time"

	"github.com/happytoolin/agentlog/internal/config"
	"github.com/happytoolin/agentlog/internal/extract"
	"github.com/happytoolin/agentlog/internal/redact"
	"github.com/happytoolin/agentlog/internal/slim"
	"github.com/happytoolin/agentlog/internal/sources"
	"github.com/happytoolin/agentlog/internal/store"
	"github.com/tidwall/gjson"
)

// rawKey is the first 64 bits of md5(raw); DuckDB computes the same value with
// left(md5(raw), 16).
func rawKey(raw string) uint64 {
	h := md5.Sum([]byte(raw))
	return binary.BigEndian.Uint64(h[:8])
}

// ImportStats is the result of one importer.
type ImportStats struct {
	Name           string
	Added, Skipped int64
}

// Import runs one-time importers. A row is skipped when the same exact raw text is
// already stored for this machine, so reruns and overlapping sources are safe.
func Import(c *config.Config, names []string, logf func(string, ...any)) ([]ImportStats, error) {
	if len(names) == 0 {
		for _, im := range sources.Importers {
			names = append(names, im.Name)
		}
	}
	root := c.StoreDir()
	haveRaw := map[uint64]struct{}{}
	have := map[string]bool{}
	used := slim.Active() // together with the settings that were on at some time
	g := store.Glob(root, c.Machine)
	// These databases are the only source of their agent: compare with its rows only.
	if len(names) == 1 && (names[0] == "opencode" || names[0] == "zcode" || names[0] == "goose") {
		g = strings.Replace(g, "agent=*", "agent="+names[0], 1)
	}
	if store.HasFiles(g) {
		db, err := sql.Open("duckdb", "")
		if err != nil {
			return nil, err
		}
		defer db.Close()
		db.SetMaxOpenConns(1)
		for _, q := range store.Limits(store.IndexLimits) {
			if _, err := db.Exec(q); err != nil {
				return nil, err
			}
		}
		rows, err := db.Query(fmt.Sprintf("SELECT left(md5(raw), 16) FROM read_parquet(%s)", store.Quote(g)))
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var h string
			if err := rows.Scan(&h); err != nil {
				rows.Close()
				return nil, err
			}
			var v uint64
			fmt.Sscanf(h, "%016x", &v)
			haveRaw[v] = struct{}{}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
		marks, err := store.SlimMarks(db, store.Quote(g))
		if err != nil {
			return nil, err
		}
		for _, m := range marks {
			o := slim.FromMark(m)
			used.Encrypted, used.RequestLogs, used.Images = used.Encrypted || o.Encrypted, used.RequestLogs || o.RequestLogs, used.Images || o.Images
		}
		rows, err = db.Query(fmt.Sprintf(`SELECT DISTINCT raw->>'$.table', raw->>'$.id', raw->>'$.time_updated'
			FROM read_parquet(%s) WHERE agent IN ('opencode', 'zcode') AND (type = 'message' OR starts_with(type, 'part/'))`, store.Quote(g)))
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var table, id, updated sql.NullString
			if err := rows.Scan(&table, &id, &updated); err != nil {
				rows.Close()
				return nil, err
			}
			if id.String != "" {
				have[sources.RowKey(table.String, id.String, updated.String)] = true
				if table.String == "message" {
					have[sources.MessageKey(id.String)] = true
				}
			}
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
		rows, err = db.Query(fmt.Sprintf("SELECT DISTINCT session_id, source FROM read_parquet(%s)", store.Quote(g)))
		if err != nil {
			return nil, err
		}
		for rows.Next() {
			var sid, src sql.NullString
			if err := rows.Scan(&sid, &src); err != nil {
				rows.Close()
				return nil, err
			}
			have[sid.String] = true
			if strings.Contains(src.String, "#bubbleId:") { // see importCursorIDE
				have[src.String] = true
			}
			have[strings.SplitN(filepath.Base(strings.SplitN(src.String, "#", 2)[0]), ".", 2)[0]] = true
		}
		if err := rows.Err(); err != nil {
			rows.Close()
			return nil, err
		}
		rows.Close()
	}
	logf("import: %d rows and %d session ids already stored", len(haveRaw), len(have))
	w, err := store.NewWriter(root, "import-"+time.Now().UTC().Format("20060102T150405"))
	if err != nil {
		return nil, err
	}
	defer w.Close()
	home := config.Home()
	var out []ImportStats
	for _, name := range names {
		im, ok := sources.ImporterByName(name)
		if !ok {
			return out, fmt.Errorf("unknown importer %q (see `agentlog sources`)", name)
		}
		st := ImportStats{Name: name}
		ctxs := map[string]extract.Ctx{}
		err := im.Run(home, have, func(ev sources.Event) error {
			r := ev.Row
			// The store holds redacted lines, so compare the redacted form.
			var err error
			if r.Raw, err = redact.Full(r.Raw); err != nil {
				return err
			}
			// The same row can be stored as it is, or in the smaller form of any settings that were
			// on at some time.
			typ := r.Type
			if ev.Parsed && typ == "" {
				typ = gjson.Get(r.Raw, "type").String()
			}
			for _, o := range used.Parts() {
				for _, form := range o.Forms(r.Agent, typ, r.Raw) {
					if _, dup := haveRaw[rawKey(form)]; dup {
						st.Skipped++
						return nil
					}
				}
			}
			haveRaw[rawKey(r.Raw)] = struct{}{}
			if ev.Parsed {
				j := gjson.Parse(r.Raw)
				if !gjson.Valid(r.Raw) {
					j = gjson.Result{}
				}
				ctx := ctxs[r.Source]
				if ctx == nil {
					ctx = extract.Ctx{"session_id": r.SessionID}
					ctxs[r.Source] = ctx
				}
				sub := r.IsSubagent
				if extract.HasParser(r.Agent) {
					extract.Event(r.Agent, j, ctx, &r)
				} else {
					extract.Generic(j, &r)
				}
				if s := ctx.Str("session_id"); s != "" {
					r.SessionID = s
				}
				ctxSub, _ := ctx["subagent"].(bool)
				r.IsSubagent = sub || ctxSub
			}
			r.Machine = c.Machine
			month := r.Month("unknown")
			have[r.SessionID] = true
			if err := w.AddFilteredRaw(store.Partition{Agent: r.Agent, Machine: c.Machine, Month: month}, &r); err != nil {
				return err
			}
			st.Added++
			if w.Buffered() >= FlushBytes {
				return w.Flush()
			}
			return nil
		})
		if err != nil {
			return out, fmt.Errorf("import %s: %w", name, err)
		}
		logf("import %s: %d new rows, %d already stored", name, st.Added, st.Skipped)
		out = append(out, st)
	}
	return out, w.Flush()
}
