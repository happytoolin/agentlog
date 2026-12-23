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

[search]
index = true                              # false: no index, search scans the store (seconds)

[[charts]]                                # a chart of your own on the Insights page
title = "Sessions per machine"
sql = "SELECT machine, count(DISTINCT session_id) FROM t GROUP BY 1 ORDER BY 2 DESC"
```

`agentlog init` changes only the settings you give it flags for.

### S3 keys

agentlog takes the first of these that is set: `access_key_id` and `secret_access_key` in the config, the environment
(`AGENTLOG_S3_ACCESS_KEY_ID` and `AGENTLOG_S3_SECRET_ACCESS_KEY`, or the same with `R2_` or `AWS_`), `keychain`, `key_command`,
`env_file`, and last the AWS credential chain (profiles, SSO, roles).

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

- `sync` merges the part files of each finished month into one compact file.
- `push` uploads this machine's folders. It removes a remote file only when compaction or redaction replaced it (listed in
  the folder's `.superseded` file), and moves it to `.trash/<date>/` in the bucket first. A file that is only missing
  locally is kept, and `pull` restores it. `agentlog trash` lists the trash; `agentlog trash empty` deletes it.
- `pull` downloads the folders of the other machines. `push` uploads each folder's `.superseded` file after the new files, and
  `pull` ignores the files it names, so pulling while another machine replaces files does not leave both copies.

Each machine writes only its own `machine=<name>` folders, so machines never conflict.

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

Identical texts are stored once. Session titles come from the agents' own title lines.

On a store of 6.7M events (both of the author's machines), a full build takes about 3 minutes. The index is about 3.8 GB.
Most searches answer in 1–20 ms; a word in 70,000 messages takes about 300 ms. Turn the index off with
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
