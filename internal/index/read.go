package index

import (
	"context"
	"database/sql"
	"fmt"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/happytoolin/agentlog/internal/extract"
	"github.com/happytoolin/agentlog/internal/store"
	"github.com/happytoolin/agentlog/internal/trace"
	"github.com/tidwall/gjson"
)

// stored is a stored event with what the index keeps of it.
type stored struct {
	agent, machine, session, typ, cwd, branch, source, model string
	sub                                                      bool
	ts, line, used, input, cached, output                    int64
	size                                                     sql.NullInt64
	title, parentAgent, parent, call                         sql.NullString
	items                                                    []item
	role                                                     string
	plain                                                    bool // it is there for its facts only
	facts                                                    []fact
	billed
}

// item is a text to index: an event can hold several.
type item struct {
	kind             int
	role, tool, body string
	hash             int64
}

// readers is how many row groups are read at once. Each reader holds one in memory, and
// indexing runs in the background job, so keep it modest.
var readers = max(1, min(3, runtime.NumCPU()/2))

// shareBytes is how much of a row group one reader's share of the memory covers. A larger one
// takes the shares of other readers too: with images in it, it can have hundreds of MB, and
// the query needs a few times that.
const shareBytes = 128 << 20

// batch is how many events a reader hands over at once.
const batch = 256

// part is a row group of a store file on its way to the index.
type part struct {
	file   int // position in the list of files
	events chan []stored
	err    error // set before events is closed
}

// readFiles reads files with several readers and returns their row groups in order. The
// caller has to read each part to its end, or cancel ctx.
func readFiles(ctx context.Context, duck *sql.DB, root string, files []file, readers int) <-chan *part {
	parts := make(chan *part, readers)
	free := make(chan struct{}, readers)
	go func() {
		defer close(parts)
		send := func(p *part) bool {
			select {
			case parts <- p:
				return true
			case <-ctx.Done():
				return false
			}
		}
		for i, f := range files {
			abs := filepath.ToSlash(filepath.Join(root, filepath.FromSlash(f.rel)))
			groups, err := store.RowGroups(duck, abs)
			if err != nil {
				p := &part{file: i, events: make(chan []stored), err: fmt.Errorf("read store file: %w", err)}
				close(p.events)
				send(p)
				return
			}
			for _, g := range groups {
				shares := int(min(int64(readers), 1+g.Bytes/shareBytes))
				for range shares { // only this goroutine takes shares, so it gets them all in the end
					select {
					case free <- struct{}{}:
					case <-ctx.Done():
						return
					}
				}
				p := &part{file: i, events: make(chan []stored, 4)}
				go func() {
					defer func() {
						for range shares {
							<-free
						}
					}()
					defer close(p.events)
					p.err = readRows(ctx, duck, eventQuery(abs, g), p.events)
				}()
				if !send(p) {
					return
				}
			}
		}
	}()
	return parts
}

// searched is true for the lines that are more than facts.
const searched = `(text IS NOT NULL OR input_tokens IS NOT NULL OR type IN (%[2]s, 'session_meta', 'event_msg/token_count'))`

func eventQuery(file string, r store.RowRange) string {
	// Some stored lines are not valid JSON (cut off or damaged transcripts): a condition that
	// reads raw must sit inside a CASE on type, because DuckDB evaluates both sides of an AND.
	return fmt.Sprintf(`SELECT agent, machine, coalesce(session_id, ''), coalesce(is_subagent, false),
		coalesce(epoch_ms(ts), 0), coalesce(type, ''), coalesce(role, ''), coalesce(tool, ''), coalesce(cwd, ''),
		coalesce(git_branch, ''), coalesce(text, ''), coalesce(source, ''), coalesce(line_no, 0),
		CASE WHEN agent = 'claude' AND type = 'user' THEN contains(raw, '"type":"tool_result"') ELSE false END,
		CASE WHEN agent = 'claude' AND type = 'user' THEN contains(raw, '"isCompactSummary":true') ELSE false END,
		CASE WHEN type IN (%[2]s) THEN coalesce(raw->>'$.customTitle', raw->>'$.aiTitle', raw->>'$.agentName',
			raw->>'$.name', raw->>'$.payload.thread_name', raw->>'$.title') END,
		CASE WHEN agent = 'claude' AND type IN ('user', 'assistant') THEN (raw->'$.message.content')::VARCHAR
			WHEN agent = 'codex' AND type = 'response_item/message' THEN (raw->'$.payload.content')::VARCHAR
			WHEN agent = 'codex' AND type = 'response_item/reasoning' THEN to_json([raw->'$.payload.summary', raw->'$.payload.content'])::VARCHAR
			WHEN agent IN ('pi', 'cursor', 'droid') AND type = 'message' AND role = 'assistant' THEN (raw->'$.message.content')::VARCHAR
			WHEN agent = 'cursor' AND type = 'message/assistant' THEN (raw->'$.message.content')::VARCHAR
			WHEN agent = 'pi' AND type = 'compaction' THEN (raw->'$.summary')::VARCHAR END,
		CASE WHEN type IN ('t3/thread', 'orca/worker') THEN CASE raw->>'$.relationship' WHEN 'subagent' THEN raw->>'$.parent.agent' END ELSE agent END,
		CASE type WHEN 't3/thread' THEN raw->>'$.parent.session' WHEN 'orca/worker' THEN raw->>'$.parent.session'
			WHEN 'db/session' THEN raw->>'$.parent_id'
			WHEN 'session_meta' THEN CASE raw->>'$.payload.id' WHEN session_id THEN raw->>'$.payload.parent_thread_id' END END,
		coalesce(model, ''),
		coalesce(CASE WHEN type = 'event_msg/token_count' THEN TRY_CAST(raw->>'$.payload.info.last_token_usage.total_tokens' AS BIGINT)
			WHEN input_tokens IS NULL OR agent = 'codex' THEN 0
			ELSE coalesce(TRY_CAST(raw->>'$.message.usage.totalTokens' AS BIGINT), TRY_CAST(raw->>'$.data.tokens.total' AS BIGINT),
				input_tokens + coalesce(output_tokens, 0) + coalesce(cache_read_tokens, 0)
				+ coalesce(TRY_CAST(raw->>'$.message.usage.cache_creation_input_tokens' AS BIGINT), TRY_CAST(raw->>'$.data.tokens.cache.write' AS BIGINT), 0)) END, 0),
		CASE WHEN type = 'event_msg/token_count' THEN TRY_CAST(raw->>'$.payload.info.model_context_window' AS BIGINT) END,
		CASE WHEN type = 'event_msg/token_count' THEN array_to_string(json_extract_string(raw, ['$.payload.info.total_token_usage.input_tokens',
				'$.payload.info.total_token_usage.cached_input_tokens', '$.payload.info.total_token_usage.output_tokens',
				'$.payload.info.total_token_usage.reasoning_output_tokens', '$.payload.info.total_token_usage.total_tokens']), '|')
			WHEN input_tokens IS NULL THEN NULL
			WHEN agent = 'claude' THEN raw->>'$.message.id'
			WHEN agent = 'codex' THEN raw->>'$.payload.response_id'
			WHEN agent = 'pi' THEN ts::VARCHAR || (raw->>'$.id')
			ELSE raw->>'$.id' END,
		coalesce(CASE WHEN type = 'event_msg/token_count' THEN TRY_CAST(raw->>'$.payload.info.last_token_usage.input_tokens' AS BIGINT)
			ELSE input_tokens + CASE agent WHEN 'claude' THEN coalesce(TRY_CAST(raw->>'$.message.usage.cache_creation_input_tokens' AS BIGINT), 0)
				WHEN 'pi' THEN coalesce(TRY_CAST(raw->>'$.message.usage.cacheWrite' AS BIGINT), 0) ELSE 0 END END, 0),
		coalesce(CASE WHEN type = 'event_msg/token_count' THEN TRY_CAST(raw->>'$.payload.info.last_token_usage.cached_input_tokens' AS BIGINT) ELSE cache_read_tokens END, 0),
		coalesce(CASE WHEN type = 'event_msg/token_count' THEN TRY_CAST(raw->>'$.payload.info.last_token_usage.output_tokens' AS BIGINT)
			WHEN agent = 'opencode' THEN output_tokens + coalesce(TRY_CAST(raw->>'$.data.tokens.reasoning' AS BIGINT), 0) ELSE output_tokens END, 0),
		`+factSQL+`,
		`+searched+`
		FROM read_parquet(%[1]s, hive_partitioning = true, union_by_name = true, file_row_number = true)
		WHERE file_row_number >= %[3]d AND file_row_number < %[4]d AND (`+searched+`
			OR type IN (`+factTypes+`) OR type IN ('user', 'assistant') OR type = 'event_msg/item_completed' AND `+toolItem+`)`, store.Quote(file), titleList, r.From, r.To)
}

func readRows(ctx context.Context, duck *sql.DB, q string, out chan<- []stored) error {
	rows, err := duck.QueryContext(ctx, q)
	if err != nil {
		return fmt.Errorf("read store file: %w", err)
	}
	defer rows.Close()
	send := func(es []stored) error {
		select {
		case out <- es:
			return nil
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	es := make([]stored, 0, batch)
	for rows.Next() {
		var e stored
		var role, tool, text string
		var toolResult, compact bool
		var content, part sql.NullString
		var isSearched bool
		if err := rows.Scan(&e.agent, &e.machine, &e.session, &e.sub, &e.ts, &e.typ, &role, &tool, &e.cwd, &e.branch,
			&text, &e.source, &e.line, &toolResult, &compact, &e.title, &content, &e.parentAgent, &e.parent,
			&e.model, &e.used, &e.size, &e.call, &e.input, &e.cached, &e.output, &part, &isSearched); err != nil {
			return err
		}
		e.role, e.plain = role, !isSearched
		if part.String != "" || content.String != "" || e.typ == "compacted" {
			e.readFacts(part.String, content.String)
		}
		if e.plain && len(e.facts) == 0 {
			continue
		}
		if _, ok := trace.TitleTypes[e.typ]; !ok && !e.plain {
			e.items = items(&e, role, tool, text, content, toolResult, compact)
		}
		if es = append(es, e); len(es) == batch {
			if err := send(es); err != nil {
				return err
			}
			es = make([]stored, 0, batch)
		}
	}
	if err := rows.Err(); err != nil {
		return err
	}
	return send(es)
}

// items returns the texts of an event to index. content is the part of the line that holds
// the conversation, for the agents where the query reads it.
func items(e *stored, role, tool, text string, content sql.NullString, toolResult, compact bool) []item {
	var all []item
	if content.Valid && role == "assistant" {
		// One line can hold thinking, an answer and tool calls: index each on its own.
		thinking, message, names, calls := extract.Split(gjson.Parse(content.String))
		all = append(all, item{kind: KindMessage, role: RoleThinking, body: thinking}, item{kind: KindMessage, role: role, body: message})
		for i, c := range calls {
			all = append(all, item{kind: KindTool, role: role, tool: names[i], body: c})
		}
	} else if content.Valid {
		// Claude and Codex messages: index only the content. Stored text can also hold
		// strings from message metadata (usage tiers, turn ids, phases).
		var parts []string
		extract.CollectText(gjson.Parse(content.String), &parts, 0)
		text = strings.Join(parts, "\n")
	}
	kind := classify(row{agent: e.agent, typ: e.typ, role: role, tool: tool, text: text, toolResult: toolResult, compactSummary: compact})
	if kind == 0 {
		return nil
	}
	if all == nil {
		if strings.HasSuffix(e.typ, "/reasoning") {
			role = RoleThinking
		}
		all = []item{{kind: kind, role: role, tool: tool, body: text}}
	}
	out := all[:0]
	for _, it := range all {
		if it.body = strings.Clone(body(it.kind, it.body)); it.body != "" { // not a part of the whole line
			it.hash = hashText(it.body)
			out = append(out, it)
		}
	}
	return out
}
