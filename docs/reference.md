# Reference

[Back to the README](../README.md)

- [Configuration](#configuration)
- [Store layout and sync](#store-layout-and-sync)
- [SQL](#sql)
- [Search index](#search-index)
- [Building](#building)

## Configuration

`~/.config/agentlog/config.toml` (override the location with `AGENTLOG_HOME` or `AGENTLOG_CONFIG`). The state is kept in
`~/.local/state/agentlog` (override with `AGENTLOG_STATE`). Run `agentlog status` to see what is set up.

```toml
machine = "laptop"
store = "~/.agentlog/store"
sources = ["claude", "codex", "cursor", "pi", "t3", "orca"]   # see `agentlog sources`
interval = "1h"
root_dirs = []

[s3]
enabled = true
endpoint = "https://<account-id>.r2.cloudflarestorage.com"
region = "auto"
bucket = "agent-traces"
prefix = ""
pull = true
keychain = true                           # set by `agentlog keys set`; see "S3 keys"

[local]
copy_to = ["/Volumes/Backup/agentlog"]

[redact]                                  # see "Redaction" in the README
presets = ["secrets"]                     # also "gitleaks" and "pii"
rules = []                                # rule files in the gitleaks format
patterns = []                             # extra RE2 patterns
skip = []                                 # names of rules to leave out
allow = []                                # RE2 patterns; a match that contains one is kept
off = false                               # true stores text exactly as the agents wrote it

[[redact.filters]]                        # a program that sees new text after the rules; repeat for more
name = "customer"
command = "jq --unbuffered -c 'gsub(\"Acme Corp\"; \"[CUSTOMER]\")'"   # one JSON string per line in and out

[slim]                                    # all off by default; see "A smaller store"
drop_encrypted = false                    # leave out reasoning that only the provider can read
drop_request_logs = false                 # leave out the contents of Claude Code's logs of its API requests
webp_images = false                       # store PNG and JPEG images as WebP

[search]
index = true                              # false: no index, search scans the store (seconds)

[[charts]]                                # a chart of your own on the Insights page
title = "Sessions per machine"
sql = "SELECT machine, count(DISTINCT session_id) FROM t GROUP BY 1 ORDER BY 2 DESC"
```

`agentlog init` changes only the settings you give it flags for.

### S3 keys

Explicit sources take priority in this order. First come inline credentials, then the keychain, key command and environment file.
After these, agentlog checks complete pairs in the environment (AGENTLOG_S3_, R2_, AWS_) and finally the AWS credential chain.
Use `agentlog keys` to see the selected source. A scheduler may have a different environment.
Keychain entries are scoped to endpoint and bucket. Re-enter keys from pre-release bucket-only builds with `agentlog keys set`.
Remote HTTP needs an explicit `allow_http = true` under `[s3]`. Prefer HTTPS. Plain HTTP exposes transcript contents in transit.

`key_command` runs in the shell and has a minute to print the keys, as `NAME=value` lines or as the JSON of AWS's
[`credential_process`](https://docs.aws.amazon.com/sdkref/latest/guide/feature-process-credentials.html). With 1Password, for example:

```toml
[s3]
key_command = "op inject -i ~/.config/agentlog/keys.tpl"   # AGENTLOG_S3_ACCESS_KEY_ID={{ op://Private/agentlog/id }} ...
```

The scheduled sync runs it too, so it must not need an answer from you. When a place you chose has no keys, the sync stops
with an error; it never falls back to another one.

## Store layout and sync

```
<store>/agent=<agent>/machine=<machine>/month=<YYYY-MM>/part-*.parquet | compact-*.parquet
```

- `sync` merges the part files of each finished month into one compact file. Agents store the same screenshots and tool output many
  times (in subagents, forks and compactions), so this file has each row that repeats a large string right after the row it repeats,
  where zstd finds it. Use `ORDER BY` when you read the files yourself and need the order of a session. Rows of Cursor stay in
  order, because they have no times to sort by.
- `agentlog compact --repack [YYYY-MM...]` rewrites merged files of older versions in this way. It only touches this machine's
  folders, so run it on each machine. The next `push` uploads the new files and moves the old ones to `.trash/` in the bucket, which
  takes more space there until you run `agentlog trash empty`. It needs free disk space for a second copy of the largest month or two.
- A merge drops a row only if the same session has the same source line twice. It stops, and leaves the files as they are, when
  a newer version of agentlog wrote them with columns that it does not know. The folder's `.merges` file, which stays on this
  machine, says which files each new one is made of. With it, the next run finishes a merge that was interrupted.
- `push` uploads this machine's folders. It removes a remote file only when compaction or redaction replaced it (listed in
  the folder's `.superseded` file) and the file with its rows still exists. It moves the old file to `.trash/<date>/` in the
  bucket first. A file that is only missing
  locally is kept, and `pull` restores it while the original archive identity remains available, then redacts and purges it again. `agentlog trash` lists the trash; `agentlog trash empty` deletes it.
- `pull` downloads the folders of the other machines. `push` uploads each folder's `.superseded` file after the new files, and
  `pull` ignores the files it names, so pulling while another machine replaces files does not leave both copies.

Each machine writes only its own `machine=<name>` folders, so machines never conflict.

## A smaller store

Three settings under `[slim]` trade something for space. They apply to every new line after redaction. When you switch one on,
the next sync also changes what this machine has stored already, once; set them on each machine. The agents' own files stay as
they are, but in the archive this cannot be undone after `agentlog trash empty`.

- `drop_encrypted`: Codex, Claude Code and pi store reasoning in an encrypted form that only the provider can read.
  It becomes `[REMOVED:encrypted <length> <hash>]`. Readable summaries stay. A session cannot be resumed from the archive without
  it. Only the fields in which these agents keep it are touched, not a `signature` in the output of a tool.
- `drop_request_logs`: Claude Code logs its API requests (`api-request*`, `call-started`, `data-flow-*`), which repeat the
  conversation, along with system prompts and tool definitions. Their rows stay, with only the type of the line.
- `webp_images`: PNG and JPEG images become WebP with quality 75 at their full size, in data URLs and in objects with one image
  and its media type. An image stays as it is if WebP is not smaller, if it is animated or rotated by its Exif data, or if it
  cannot be read. Each result is decoded again and compared with the original. Color profiles are not kept. The line gets
  a field `agentlog_images` with the hashes of the originals. In the `text` column, the data of an image becomes `[image <length>]`.

On a store of 10.6 GiB with many screenshots, all three together left 4.3 GiB. The one-time change took 9 minutes on one machine
and 13 on the other, and up to 4 GB of memory. The next `push` uploads the new files and moves the old ones to the bucket's trash.

## SQL

`agentlog sql` and the `sql` tool accept only SELECT statements. They run in a DuckDB sandbox that can read the store and nothing else.

View `t` has these columns: `agent, machine, month, session_id, is_subagent, ts, type, role, model, tool, cwd, git_branch,
input_tokens, output_tokens, cache_read_tokens, text, source, line_no`. View `t_raw` adds `raw`, the source line as JSON.
`raw` is most of the store's bytes, so it is kept out of `t`: `SELECT *` stays cheap, and only queries that need it read it.

The store is plain Hive-partitioned Parquet, so DuckDB, Polars, pandas or Spark can read it directly:

```sql
SELECT * FROM read_parquet('~/.agentlog/store/**/*.parquet', hive_partitioning = true, union_by_name = true);
```

For token counts use `agentlog stats`: agents repeat the tokens of one model call on several lines.

## Search index

`sync` keeps a local SQLite FTS5 index in the state folder (`index.db`). It is built from the Parquet store, never synced,
and can be deleted or rebuilt at any time (`agentlog index --rebuild`). It stores:
- what the user and agents said, with injected blocks such as system reminders and command output removed;
- the agents' thinking, where they record it, apart from their answers;
- compaction summaries;
- the model of each reply, and the tokens in the context after each model call;
- the first 1,500 characters of each tool call and its output.

Identical texts are stored once, in compressed blocks, so other SQLite programs cannot read them. Session titles come from the
agents' own title lines. An update that changes the format of the index builds it again on the next sync. Restart agents that
were open during that update: their MCP server is still the old version and cannot search the new index.

On a store of 6.9M events (both of the author's machines), a full build takes about 1 minute. The index is about 1.9 GB.
When enough messages have every word, a search answers in 1–20 ms. Otherwise it also looks for messages with some of
the words, which takes about 200 ms. Common words can take up to a second. Turn the index off with
`[search] index = false`; search then scans the store (seconds).

The index also links sessions to the session that started them: T3 Code threads, Orca workers, and the subagents of Codex, Cursor,
OpenCode and Z Code. (Claude Code stores its subagents under the parent's session id.) In SQL, the T3 links are the rows
with `type = 't3/thread'` in `t_raw`: `raw->>'$.parent.session'`, `raw->>'$.relationship'` and `raw->>'$.title'`.
Orca's have `type = 'orca/worker'`, and the task in `raw->>'$.objective'`.

## Building

DuckDB is linked in with cgo, so a C compiler is needed. The release workflow builds Linux (amd64, arm64) and Windows
(amd64) on GitHub runners. The macOS archives (arm64, amd64) are built on a Mac with `scripts/release-darwin.sh <tag>`,
which also updates the Homebrew formula (`scripts/brew.sh <tag>`).
The pictures in `docs/` come from `scripts/screenshots.mjs`, which invents its sessions.

## Agent access

The default connection is read-only and can search all configured machines. The optional
`agentlog mcp --no-sql` removes the SQL tool. For a narrower connection, configure an MCP client
manually with a command like the following, using the exact working directory as stored.

```json
{"command":"agentlog","args":["mcp","--project","/home/me/project"]}
```

This profile exposes only health, search and sessions. It scans Parquet with an exact, case-sensitive
working-directory filter on each row. Rows without a matching directory are excluded, including some
events of the same session. It does not constrain a separate CLI, plugin or direct filesystem access.
Remove any wider connection separately. Avoid connecting agents you do not trust with the selected history.

Use `agentlog search --skip-counts` or MCP `skip_counts` to skip exact index totals on broad searches.
Search scans use plain words ordered newest first. Phrase, prefix and relevance search require indexing.
Search results include event references. Use the structured `next_offset` for paged session results.
If an MCP result exceeds 128 KiB, request fewer columns, less text or a smaller window. A zero-sized
context window returns only the referenced hit. Check `health` before relying on a recent conversation.

## Upgrading and recovery

1. Stop older writers and restart MCP clients and the browser after upgrading. Keep a protected, verified
   copy of the archive and state, including hidden files. Older versions used a different writer lock.
2. Check `agentlog status` and `agentlog redact --check`. Review matches before the next sync. A sync
   checks this machine's older partitions against the expanded metadata rules and rewrites matching rows.
   Replacements are irreversible. Run `agentlog redact --filters` separately to apply external filters to older rows.
3. Run `agentlog sync`, `agentlog health`, `agentlog doctor` and another `agentlog redact --check` on each owner.
   Review bucket trash, prior object versions, offline copies and original files separately. Rotate exposed keys.
   Rebuild the index with `agentlog index --rebuild` after a failed rewrite once the problem is resolved.
   A disabled index stays on disk until removed. Protect the state directory and review old file permissions.
4. Use `agentlog health` for the latest sync outcome. The timestamps identify the last successful stage.
   Search keeps working during a sync and after an interrupted one, up to the `indexed` time of the results. Only
   redaction and replaced store files make the index unavailable until the next successful sync or rebuild.
   Exit 3 means a partial backup or degraded health. Exit 1 means an operational error. Exit 2 indicates usage errors.

Keep the same machine ID and store location after the first sync. The state directory records the archive ID,
absolute path and machine. When a volume disappears, reconnect it at its original location. Restore a complete
backup with its original `.agentlog-id` and deletion records before reusing old offsets. A Parquet-only mirror
does not include this identity or deletion records. Do not fabricate an ID or delete the old state to bypass a check.

For an independent archive, use new `AGENTLOG_HOME` and `AGENTLOG_STATE` directories, unset `AGENTLOG_CONFIG`,
and specify a different store and a unique machine name. To recover from a trusted bucket without old state,
use a fresh configuration, review the bucket and credentials, then pull before enabling scheduled writes.
Check the results against the old archive before removing anything. Expired original transcripts cannot be
recreated from offsets. Retain independent backups for recovery.

### Checking backup integrity

Run `agentlog doctor --copies` periodically to compare SHA-256 digests for the current local Parquet files
against all configured mirrors and this machine's copies on S3. This reads each expected object in full
and can incur cloud transfer charges. It cannot detect a file missing everywhere. New uploads include
a digest checked on download. Older objects without that metadata still get a size check.

## Removing agentlog

Run `agentlog schedule remove`, uninstall the agentlog plugin in each connected client and remove agentlog
entries from MCP settings and skill directories. Stop running UI and MCP processes. Remove stored keychain
credentials with `agentlog keys remove` while the old configuration is available. Revoke dedicated cloud credentials.
Uninstall the binary. Separately review the configuration, any key file, store, state directory, mirrors, remote
bucket, version history and trash. Uninstalling the program leaves these data in place.
