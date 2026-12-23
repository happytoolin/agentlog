<img src="internal/ui/static/icon.svg" width="56" alt="">

# agentlog

Back up every AI coding agent session on every machine you use, and let your agents search them.

agentlog reads the transcripts that Claude Code, Codex, Cursor, pi, Factory droid, VS Code Copilot, OpenCode and Z Code
write, and appends each new line to a local Parquet store. A scheduled `agentlog sync` keeps that store up to date. It can also push to an
S3-compatible bucket (Cloudflare R2, AWS S3, MinIO) so that each machine has the sessions of all the others.
Agents query the store through an MCP server or a skill.

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/ui-dark.png">
  <img src="docs/ui-light.png" alt="agentlog ui: sessions of several agents and machines, with one conversation open">
</picture>

<sub>`agentlog ui`, with invented sessions.</sub>

- **Lossless.** Each event keeps the original line in `raw`, plus parsed columns (time, role, model,
  tool, project, branch, tokens, text).
- **Secrets redacted.** API keys and tokens in known formats (Anthropic, OpenAI, GitHub, AWS, Google, Slack, Stripe,
  npm, Hugging Face, JWTs, `Authorization: Bearer` headers, private keys) are replaced with `[REDACTED:<kind>]` before
  anything is stored or uploaded. This is the one change made to `raw`. See [Redaction](#redaction).
- **Incremental.** Only new lines are read. A normal run takes well under a second.
- **Multi-machine.** Each machine writes only its own `machine=<name>` folders, so machines never conflict.
- **Read-only for agents.** The MCP tools and `agentlog sql` accept only SELECT statements. They run in a DuckDB sandbox that can read the store and nothing else.

## Set it up with your agent

Install the binary (see [Install](#install)), then:

```sh
agentlog install-skill
```

Then ask your agent: *"set up agentlog"*. The `agentlog-setup` skill walks it through finding your agent data,
choosing sources and how often to sync, choosing local backup folders, and setting up an optional S3 bucket. S3 keys
go into a file you edit yourself, never into the chat. Your agent then schedules the job and registers the MCP server.

## Set it up by hand

```sh
agentlog detect                       # what agent data is on this machine
agentlog init --machine laptop --sources detected --interval 1h \
  --copy-to /Volumes/Backup/agentlog  # optional extra local copy
agentlog sync                         # first run reads everything
agentlog schedule install             # launchd / systemd timer / cron / Task Scheduler
agentlog import                       # optional: one-time import of older data (see `agentlog sources`)
```

With an S3 bucket (R2 shown):

```sh
mkdir -p ~/.config/agentlog
cat > ~/.config/agentlog/s3.env <<'EOT'
AGENTLOG_S3_ACCESS_KEY_ID=
AGENTLOG_S3_SECRET_ACCESS_KEY=
EOT
chmod 600 ~/.config/agentlog/s3.env   # then fill in the keys in your editor

agentlog init --machine laptop --s3 \
  --s3-endpoint https://<account-id>.r2.cloudflarestorage.com \
  --s3-bucket agent-traces --s3-env-file ~/.config/agentlog/s3.env
```

`init` checks the bucket by writing and then deleting a test object. Give every machine its own fixed `--machine` name,
and point them all at the same bucket.

## Sources

| Source | Reads |
|---|---|
| `claude` | `~/.claude/projects/**/*.jsonl` (sessions and subagents) |
| `codex` | `~/.codex/sessions`, `~/.codex/archived_sessions` (also `.zst`) |
| `cursor` | `~/.cursor/projects/*/agent-transcripts` |
| `pi` | `~/.pi/agent/sessions` |
| `droid` | `~/.factory/sessions` |
| `copilot` | VS Code `chatSessions` (macOS, Linux, Windows) |
| `opencode` | `~/.local/share/opencode/opencode.db`, the layouts of OpenCode 1 and 2 |
| `zcode` | `~/.zcode/cli/db/db.sqlite` |
| `t3` | `~/.t3/userdata/statev2.sqlite`: only which session started which. The messages come from the agents T3 Code runs |

The last three are databases. Their sessions are read once they have been unchanged for 10 minutes, because agents
rewrite rows while they stream.

One-time importers (`agentlog import [name]`):
- `files`: other Codex homes and restored transcript files.
- `cursor-ide`: Cursor editor chats.
- `goose`.
- `codex-db`: Codex threads whose rollout files are gone.
- `tracedecay`.

Imports skip rows that are already in the store.

`root_dirs` in the config adds extra home folders. Each subfolder is read as machine `<machine>.<subfolder>`. Use this
for sandbox traces that you copy back from Daytona, E2B or containers.

## Use it from agents

### Plugin for Claude Code, Codex and Factory Droid

One plugin holds the MCP server, the skills and the hooks. Install the `agentlog` binary first, then:

```sh
claude plugin marketplace add spa5k/agentlog && claude plugin install agentlog@agentlog
codex plugin marketplace add spa5k/agentlog && codex plugin add agentlog@agentlog
droid plugin marketplace add https://github.com/spa5k/agentlog && droid plugin install agentlog@agentlog
```

In Codex, open `/hooks` once and approve the hooks; it skips them until you do. If you registered the MCP server or ran
`agentlog install-skill` before, remove those copies, or the tools and skills appear twice.

The hooks start a sync in the background and never hold up the agent:

| When | What happens |
|---|---|
| A turn ends | Sync, if the last one from a hook was 15 minutes ago or more |
| The session ends | Sync, if the last one from a hook was a minute ago or more |
| Before a compaction | Sync |
| After a compaction | The agent gets a short note: its earlier messages are still in agentlog, under this session id, and how to look them up |

The hooks need `sh`; on Windows that is Git Bash. Keep the scheduled sync: it covers the other agents and anything a hook missed.

### Other agents

`agentlog install-skill` adds the skills, and the MCP server runs on stdio:

```sh
agentlog mcp    # for Claude Code without the plugin: claude mcp add --scope user agentlog -- agentlog mcp
```

Tools:

| Tool | What it does |
|---|---|
| `search` | Ranked full-text search over messages and compaction summaries (BM25 with a mild recency boost). Tool calls and output are included only with `include_tools`. Each hit has a session title, how many hits the session has, and a `ref`. |
| `context` | The messages around a hit (`session_id` + `ref`), with repeats and tool noise left out. |
| `session` | One conversation, paged. A 6-character session id prefix is enough. |
| `sessions` | Recent sessions with title, folder, branch and first prompt, or the sessions that match a query. |
| `stats` | Events, sessions and tokens by agent, machine, model, month, day, project or branch. |
| `sql` | One read-only DuckDB SELECT over every stored event (view `t`, or `t_raw` with the raw line). |

Every tool accepts filters by agent, machine, project, branch and time, such as `since: "7d"`. Every response has a hard
size limit and tells the agent how to page.

The CLI offers the same queries:

```sh
agentlog search "duckdb appender" --since 30d
agentlog search "permission denied" --tools --project agentlog
agentlog sessions --project agentlog
agentlog context <session-id> <ref>
agentlog session <session-id>
agentlog sql "SELECT model, sum(output_tokens) FROM t WHERE ts > now() - INTERVAL 7 DAY GROUP BY 1 ORDER BY 2 DESC"
agentlog doctor     # are all lines on disk in the store, and is the index current?
```

### Browse and delete in the browser

```sh
agentlog ui          # opens http://127.0.0.1:7717
```

The page is part of the binary and is served on this machine only. It lists the sessions of every machine, searches them,
shows a conversation with or without its tool calls, the model of each reply and how full the context was, and deletes sessions (one, a range with shift-click, or all shown).

Sessions that another session started are listed under that session instead of on their own. *Show helper sessions* lists
them all; a search always includes the ones that are not built-in subagents.

Where the agent compacted its context, the page shows the summary and the tokens before and after. Cursor and goose do not
record models or tokens. Only Codex records the size of its context, so only its sessions show a percentage.

- A deleted session disappears at once from the page, search, SQL and the MCP tools on this machine, and from the others
  after they sync. For 7 days you can restore it under *Recently deleted*.
- After that, or with *Delete forever*, each machine removes the session's rows from its own store files on its next sync
  and never stores that session again, even if you resume it in the agent.
- The sessions it started (subagents, T3 Code helpers) go with it, and come back with it. Forks stay.
- The agent's own transcript file (such as in `~/.claude/projects`) is not touched. The bucket's `.trash/` keeps the
  replaced store files until you run `agentlog trash empty`.
- Deletes are shared as `.deleted/<machine>.jsonl` in the store and the bucket. Every machine needs a version of agentlog
  that has `agentlog ui`; older versions ignore the lists.

### Search index

`sync` keeps a local SQLite FTS5 index in the state folder (`index.db`). It is built from the Parquet store, never synced,
and can be deleted or rebuilt at any time (`agentlog index --rebuild`). It stores:
- what the user and agents said, with injected blocks such as system reminders and command output removed;
- compaction summaries;
- the model of each reply, and the tokens in the context after each model call;
- the first 1,500 characters of each tool call and its output.

Identical texts are stored once. Session titles come from the agents' own title lines.

On a store of 6.7M events (both of the author's machines), a full build takes about 3 minutes. The index is about 3.8 GB.
Most searches answer in 1–20 ms; a word in 70,000 messages takes about 300 ms. Turn the index off with
`[search] index = false`; search then scans the store (seconds).

The index also links sessions to the session that started them: T3 Code threads, and the subagents of Codex, Cursor,
OpenCode and Z Code. (Claude Code stores its subagents under the parent's session id.) In SQL, the T3 links are the rows
with `type = 't3/thread'` in `t_raw`: `raw->>'$.parent.session'`, `raw->>'$.relationship'` and `raw->>'$.title'`.

View `t` has these columns: `agent, machine, month, session_id, is_subagent, ts, type, role, model, tool, cwd, git_branch,
input_tokens, output_tokens, cache_read_tokens, text, source, line_no`. View `t_raw` adds `raw`, the source line as JSON.
`raw` is most of the store's bytes, so it is kept out of `t`: `SELECT *` stays cheap, and only queries that need it read it.

The store is plain Hive-partitioned Parquet, so DuckDB, Polars, pandas or Spark can read it directly:

```sql
SELECT * FROM read_parquet('~/.agentlog/store/**/*.parquet', hive_partitioning = true, union_by_name = true);
```

## Store layout

```
<store>/agent=<agent>/machine=<machine>/month=<YYYY-MM>/part-*.parquet | compact-*.parquet
```

- `sync` merges the part files of each finished month into one compact file.
- `push` uploads this machine's folders. It removes a remote file only when compaction or redaction replaced it (listed in
  the folder's `.superseded` file), and moves it to `.trash/<date>/` in the bucket first. A file that is only missing
  locally is kept, and `pull` restores it. `agentlog trash` lists the trash; `agentlog trash empty` deletes it.
- `pull` downloads the folders of the other machines. `push` uploads each folder's `.superseded` file after the new files, and
  `pull` ignores the files it names, so pulling while another machine replaces files does not leave both copies.

## Configuration

`~/.config/agentlog/config.toml` (override the location with `AGENTLOG_HOME` or `AGENTLOG_CONFIG`). The state is kept in
`~/.local/state/agentlog` (override with `AGENTLOG_STATE`). Run `agentlog status` to see what is set up.

```toml
machine = "laptop"
store = "~/.agentlog/store"
sources = ["claude", "codex", "cursor", "pi"]
interval = "1h"
root_dirs = []

[s3]
enabled = true
endpoint = "https://<account-id>.r2.cloudflarestorage.com"
region = "auto"
bucket = "agent-traces"
prefix = ""
pull = true
env_file = "~/.config/agentlog/s3.env"

[local]
copy_to = ["/Volumes/Backup/agentlog"]

[redact]
# off = true          # store text exactly as the agents wrote it
patterns = []         # extra RE2 patterns to redact, such as "corp-[0-9a-f]{32}"
```

### Redaction

Secrets are redacted when a line is stored, so they never reach the store, the bucket, the local copies or the
search index. Run `agentlog redact --check` to count the stored rows that still hold secrets, per machine and kind.

When the rules change (a new agentlog version, or new `patterns`), the next `sync` rewrites this machine's store files
that hold secrets, and push replaces them in the bucket. Each machine rewrites its own files, so run the new version on
every machine. The replaced files go to `.trash/` in the bucket: run `agentlog trash empty` after the rewrite to
delete those copies for good.

Redaction covers the store only. The agents' own transcript files (such as `~/.claude/projects`) and any other backups
keep the original text.

## Install

DuckDB is linked in with cgo. The release workflow builds Linux (amd64, arm64) and Windows (amd64) on
GitHub runners. The macOS archives (arm64, amd64) are built on a Mac with `scripts/release-darwin.sh <tag>`.

- Releases: download the archive for your OS from [Releases](https://github.com/spa5k/agentlog/releases) and put
  `agentlog` on your `PATH`.
- From source, with Go 1.26+ and a C compiler:
  `CGO_ENABLED=1 go install github.com/spa5k/agentlog/cmd/agentlog@latest`

## License

MIT. The agents' names and icons are trademarks of their owners. The icons come from
[Lobe Icons](https://github.com/lobehub/lobe-icons) (MIT), [pi](https://github.com/earendil-works/pi) (MIT) and
[Factory](https://github.com/Factory-AI/factory).
