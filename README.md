<div align="center">

<img src="internal/ui/static/icon.svg" width="72" alt="">

# agentlog

### Your agents forget. agentlog doesn't.

**Search your coding sessions across agents and machines, even after a conversation is compacted.**

[![CI](https://github.com/happytoolin/agentlog/actions/workflows/ci.yml/badge.svg)](https://github.com/happytoolin/agentlog/actions/workflows/ci.yml)
[![Release](https://img.shields.io/github/v/release/happytoolin/agentlog?include_prereleases&sort=date&label=release)](https://github.com/happytoolin/agentlog/releases)
[![License: MIT](https://img.shields.io/badge/license-MIT-blue)](LICENSE)

[Quick start](#quick-start) · [Agents](#supported-agents) · [Lossless context](#lossless-context) · [Use it from agents](#use-it-from-agents) · [Insights](#insights) · [Redaction](#redaction) · [Reference](docs/reference.md)

</div>

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/ui-dark.png">
  <img src="docs/ui-light.png" alt="agentlog ui: sessions of several agents and machines, with one conversation open">
</picture>

Your agent sessions hold the decisions, dead ends and fixes behind your code, and they do not last. Claude Code
[deletes transcripts after 30 days](https://code.claude.com/docs/en/claude-directory#cleaned-up-automatically) by default. A compaction
replaces a long conversation with a short summary. What is left sits on one machine, in a format of its own for each agent.

### An archive that outlives the agent

- **Keep the sessions you choose.** agentlog saves transcript lines with your redaction settings and keeps them after the agent
  deletes its file. Only you delete from the archive.
- **Every agent and machine in one place.** Eight coding agents, one format, and a bucket of your own (Cloudflare R2, AWS S3, MinIO) to share it.
- **Yours, in an open format.** Plain Parquet files that DuckDB, pandas or Spark can read. One binary, no account, no telemetry, and
  built-in redaction for common key formats. Treat the archive as sensitive.

### Lossless context for your agents

- **Recover context.** After compaction the agent learns how many messages are indexed and how to find them.
- **Memory across sessions.** Any agent can search what any other agent did, on any machine: *"how did we fix this in March?"*
- **Pick up anywhere.** Copy a session as a prompt and continue it in another agent.

[How it works](#lossless-context)

> [!NOTE]
> agentlog is early. Commands and settings can still change.

## Supported agents

<table>
  <tr>
    <td align="center" width="110"><a href="https://claude.com/product/claude-code"><img src="docs/logos/claude.svg" width="44" alt=""><br><sub>Claude Code</sub></a></td>
    <td align="center" width="110"><a href="https://github.com/openai/codex"><img src="docs/logos/codex.svg" width="44" alt=""><br><sub>Codex</sub></a></td>
    <td align="center" width="110"><a href="https://cursor.com"><img src="docs/logos/cursor.svg" width="44" alt=""><br><sub>Cursor</sub></a></td>
    <td align="center" width="110"><a href="https://github.com/earendil-works/pi"><img src="docs/logos/pi.svg" width="44" alt=""><br><sub>pi</sub></a></td>
    <td align="center" width="110"><a href="https://factory.ai"><img src="docs/logos/droid.svg" width="44" alt=""><br><sub>Factory Droid</sub></a></td>
    <td align="center" width="110"><a href="https://github.com/features/copilot"><img src="docs/logos/copilot.svg" width="44" alt=""><br><sub>VS Code Copilot</sub></a></td>
  </tr>
  <tr>
    <td align="center" width="110"><a href="https://opencode.ai"><img src="docs/logos/opencode.svg" width="44" alt=""><br><sub>OpenCode</sub></a></td>
    <td align="center" width="110"><a href="https://z.ai"><img src="docs/logos/zcode.svg" width="44" alt=""><br><sub>Z Code</sub></a></td>
    <td align="center" width="110"><a href="https://github.com/block/goose"><img src="docs/logos/goose.svg" width="44" alt=""><br><sub>goose <i>(import)</i></sub></a></td>
    <td align="center" width="110"><a href="https://t3.codes"><img src="docs/logos/t3.svg" width="44" alt=""><br><sub>T3 Code <i>(links)</i></sub></a></td>
    <td align="center" width="110"><a href="https://github.com/stablyai/orca"><img src="docs/logos/orca.svg" width="44" alt=""><br><sub>Orca <i>(links)</i></sub></a></td>
  </tr>
</table>

T3 Code and Orca run other agents. Their messages come from those agents' own transcripts; from T3 Code and Orca, agentlog
reads which session started which, so helpers are listed under the session that started them.

<details>
<summary><b>What each source reads</b></summary>

| Source | Reads |
|---|---|
| `claude` | `~/.claude/projects/**/*.jsonl` (sessions and subagents), the full tool outputs next to them, and the accounts Orca keeps |
| `codex` | `~/.codex/sessions`, `~/.codex/archived_sessions` (also `.zst`), and the accounts Orca keeps |
| `cursor` | `~/.cursor/projects/*/agent-transcripts`, the databases of the agents (`sdk-agent-store`, `~/.cursor/chats`), the full tool outputs, and what T3 Code knows about the cost of requests |
| `pi` | `~/.pi/agent/sessions` |
| `droid` | `~/.factory/sessions` |
| `copilot` | VS Code `chatSessions` (macOS, Linux, Windows) |
| `opencode` | `~/.local/share/opencode/opencode.db`, the layouts of OpenCode 1 and 2 |
| `zcode` | `~/.zcode/cli/db/db.sqlite` |
| `t3` | `~/.t3/userdata/statev2.sqlite`: links between sessions |
| `orca` | `orchestration.db` in Orca's data folder: links between workers |

- OpenCode, Z Code, T3 Code and Orca use databases. Their sessions are read once they have been unchanged for 10 minutes, because
  agents rewrite rows while they stream.
- Orca support is new and lightly tested. It covers agents that write their own transcript, so not Orca's own Cursor and Devin chats.

One-time imports (`agentlog import [name]`) skip rows that are already stored:

| Import | Reads |
|---|---|
| `files` | Other Codex homes and restored transcript files |
| `cursor-ide` | Chats of the Cursor editor |
| `goose` | goose's session database |
| `codex-db` | Codex threads whose transcript files are gone |

`root_dirs` in the config adds extra home folders. Each subfolder is read as machine `<machine>.<subfolder>`. Use this
for traces that you copy back from Daytona, E2B or containers. Databases (the last four sources above) are only read from
your own home folder.

</details>

## Quick start

> This page describes main. The published v0.0.1 predates keychain support, health reporting and preview flags. Run `agentlog version` and `agentlog guide` for the installed build.

Choose a local archive for one machine, add a mirror for an external drive, or enable S3 for multiple machines. The default stays local. A connected agent can read history across projects. Review [what stays visible](#redaction) before connecting it.

Paste this into Claude Code, Codex, Cursor or any other coding agent:

```text
Read https://raw.githubusercontent.com/happytoolin/agentlog/main/INSTALL.md and set up agentlog on this machine with me.
```

Your agent installs agentlog, finds your agent data, asks what to back up, how often and where, and schedules the job. With S3, enter credentials yourself in a terminal. Never send them in chat.

### Or by hand

```sh
brew install happytoolin/happytap/agentlog
```

<details>
<summary><b>Without Homebrew</b></summary>

macOS and Linux, into `~/.local/bin`:

```sh
curl -fsSL https://raw.githubusercontent.com/happytoolin/agentlog/main/install.sh | sh
```

Windows: see [INSTALL.md](INSTALL.md), or take an archive from [Releases](https://github.com/happytoolin/agentlog/releases). With Go 1.26.12+ and
a C compiler:

```sh
CGO_ENABLED=1 go install github.com/happytoolin/agentlog/cmd/agentlog@latest
```

</details>

Then set it up:

```sh
agentlog detect                       # what agent data is on this machine
agentlog init --machine laptop --sources detected --dry-run  # inspect before saving
agentlog init --machine laptop --sources detected --interval 1h
agentlog sync                         # the first run reads everything
agentlog health                       # last sync and backup stages as JSON
agentlog doctor                       # compare transcripts and archive
agentlog schedule install             # launchd, systemd timer, cron or Task Scheduler
agentlog ui                           # browse it
```

<details>
<summary><b>Share between machines with an S3 bucket</b></summary>

```sh
agentlog init --machine laptop --s3 --check=false \
  --s3-endpoint https://<account-id>.r2.cloudflarestorage.com --s3-bucket agent-traces
agentlog keys set   # asks for the keys, tests them, and stores them in your system's keychain
```

Use a key that works for this one bucket only. Give every machine its own fixed `--machine` name, and point them all at the
same bucket.

| Where the keys can live | How |
|---|---|
| macOS Keychain, Windows Credential Manager, Linux Secret Service | `agentlog keys set`, or `agentlog keys set --current` to move the ones you use now |
| A password manager | `key_command` in the [config](docs/reference.md#s3-keys) |
| A file that only you can read, for servers without a keychain | `agentlog keys set --file` |
| The environment, or your AWS profile | Nothing to set up |

A keychain keeps the keys out of plain files, and so out of backups, dotfiles and agent transcripts. Programs that run as you can still
ask it for them.

</details>

## Lossless context

When a conversation outgrows the context window, the agent compacts it: a summary stays, and exact commands, errors, file contents and
decisions are gone. *Lossless context management* ([LCM](https://arxiv.org/abs/2605.04050)) means that the full history stays
retrievable behind the summary. agentlog brings that to the agents you already use, with no proxy and no change to the agent:

1. **Before a compaction**, a hook starts a background sync. Recent turns can still be pending.
2. **After it**, the agent gets a note like this one, next to its own summary:

   > agentlog indexed 711 messages for this session. Recent turns may be pending. Redaction and text limits apply.
   > Use search with the session ID and then context with the hit reference.

3. **When it needs a detail**, it calls `search` and `context` and reads the original messages. Most searches take less than half a second.

The same tools reach every other session in the archive, so one agent can continue where another one stopped.

Steps 1 and 2 come with the plugin for Claude Code, Codex and Factory Droid. Other agents search the archive through the MCP
tools and skills.

## Use it from agents

```sh
agentlog connect --dry-run
agentlog connect
```

It finds the agents on this machine, shows what it will add, and asks first. Name agents to connect only those
(`agentlog connect claude cursor`), and run it again after an update.

| Agent | Gets |
|---|---|
| Claude Code, Codex, Factory Droid | The plugin: MCP server, skills and hooks |
| Cursor, pi | Skills and MCP server |
| GitHub Copilot, OpenCode, Z Code | Skills, which use the command line |

In Codex, open `/hooks` once and approve the hooks; it skips them until you do. For any other agent, `agentlog install-skill --dirs <folder>`
writes the skills, and `agentlog mcp` is the MCP server on stdio.

### Plugin

To install it by hand:

```sh
claude plugin marketplace add happytoolin/agentlog && claude plugin install agentlog@agentlog
codex plugin marketplace add happytoolin/agentlog && codex plugin add agentlog@agentlog
droid plugin marketplace add https://github.com/happytoolin/agentlog && droid plugin install agentlog@agentlog
```

If `claude plugin update` says it could not refresh the marketplace, run `claude plugin marketplace remove agentlog` and then the
two `claude` commands above again.

The hooks start a sync in the background and never hold up the agent. On macOS they run the scheduled job, so the sync
goes on when an app stops everything the session started:

| When | What happens |
|---|---|
| A turn ends | Sync, if the last one from a hook was 15 minutes ago or more |
| The session ends | Sync, if the last one from a hook was a minute ago or more |
| Before a compaction | Sync |
| After a compaction | The agent gets a short note: its earlier messages are still in agentlog, under this session id, and how to look them up |

The hooks need `sh`; on Windows that is Git Bash. Keep the scheduled sync: it covers the other agents and anything a hook missed.

### Tools

| Tool | What it does |
|---|---|
| `health` | Last sync outcome, index readiness and capabilities |
| `search` | Ranked full-text search over messages and compaction summaries; with `include_tools`, also tool calls and output |
| `context` | The messages around a hit |
| `session` | One conversation, paged |
| `sessions` | Recent sessions, or the ones that match a query |
| `stats` | Sessions, prompts, tool calls, tokens and cost by agent, model, project, pull request, tool, day and more; also failures, durations, errors, compactions and limits |
| `sql` | One read-only DuckDB SELECT over every stored event |

Tools are read-only. Search, sessions and stats accept filters. Session pages include a next offset when more events remain.
MCP returns structured rows alongside Markdown, with a 128 KiB result budget. For reduced access, use `agentlog mcp --no-sql`
or [restrict reads to an exact working directory](docs/reference.md#agent-access). CLI examples follow.

```sh
agentlog search "duckdb appender" --since 30d
agentlog search "permission denied" --tools --project agentlog
agentlog sessions --project agentlog
agentlog context <session-id> <ref>
agentlog sql "SELECT tool, count(*) FROM t WHERE month = '2026-03' GROUP BY 1 ORDER BY 2 DESC"
```

## Browse in the browser

`agentlog ui` opens a page on this machine only. It lists and searches the sessions of every machine and shows
conversations with their tool calls, models, context size and compactions. It also deletes sessions.

![A session with its tool calls open: an edit is shown as a diff](docs/tools.png)

- Tool calls fold into one line per group. Open one to see commands, output, and edits as diffs.
- The outline lists your prompts in a long session, and find looks through all of it, tool calls too.
- The sparkle button copies a prompt with the session ID and how to read it. Paste it into any agent, on any of your
  machines, to carry on there.
- Filter by agent, project, machine and time. The address keeps your filters and your place, so reload and back work.

| Key | |
|---|---|
| <kbd>/</kbd> | Search all sessions |
| <kbd>↑</kbd> <kbd>↓</kbd> or <kbd>j</kbd> <kbd>k</kbd> | Move through sessions |
| <kbd>n</kbd> <kbd>p</kbd> | Next and previous prompt |
| <kbd>f</kbd> | Find in this session |
| <kbd>t</kbd> | Show or hide all tool calls |
| <kbd>c</kbd> | Copy a prompt that continues the session in any agent |
| <kbd>⌫</kbd> | Delete the session |

![Search results with one hit open](docs/search.png)

<details>
<summary><b>How deleting works</b></summary>

- A deleted session disappears at once from the page, search, SQL and the MCP tools on this machine, and from the others
  after they sync. For 7 days you can restore it under *Recently deleted*.
- After that, or with *Delete forever*, each machine removes the session's rows from its own store files on its next sync
  and never stores that session again, even if you resume it in the agent.
- The sessions it started (subagents, T3 Code helpers) go with it, and come back with it. Forks stay.
- The agent's own transcript file (such as in `~/.claude/projects`) is not touched. The bucket's `.trash/` keeps the
  replaced store files until you run `agentlog trash empty`.
- Deletes are shared as `.deleted/<machine>.jsonl` in the store and the bucket. Every machine needs a version of agentlog
  that has `agentlog ui`; older versions ignore the lists.

</details>

goose does not record models or tokens, and Cursor only for some sessions. Only Codex records the size of its context, so only its sessions show a
percentage.

## Insights

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="docs/insights-dark.png">
  <img src="docs/insights-light.png" alt="The Insights page: output tokens per day by agent, and the most used agents, models, projects and tools">
</picture>

The *Insights* page of `agentlog ui` shows how you use your agents: over time, by agent, model, project, tool and machine, and
by hour of the week. It compares the totals with the period before and lists the largest sessions. It follows the filters of
the list, and a click on an agent or project narrows it further.

`agentlog stats` gives the same numbers in the terminal, or as CSV and JSON for a spreadsheet or a script:

```sh
agentlog stats --by day,model --since 30d
agentlog stats --by project,agent --since 2026-01-01 --csv > usage.csv
agentlog stats --show cost --by pr --since 30d      # what each pull request cost
agentlog stats --show tools                         # which tools fail, and which are slow
```

The cost is what the same calls would cost through the API, at the prices of the day of each call. It is not what a
subscription costs. Once a day, `sync` downloads public price lists; `[prices] update = false` stops that.
[All the numbers, and where the prices come from](docs/reference.md#statistics-and-prices).

Agents write one model call on several lines and copy lines into resumed sessions. Insights and `stats` count each call
once; a plain `sum(output_tokens)` in SQL does not, and can be several times too high.

Add charts of your own to the config. The first column is the label and the second is the number:

```toml
[[charts]]
title = "Test runs per project"
sql = """
SELECT regexp_extract(cwd, '[^/]+$'), count(*) FROM t
WHERE tool IS NOT NULL AND text LIKE '%npm test%' GROUP BY 1 ORDER BY 2 DESC LIMIT 10
"""
```

## Redaction

Built-in rules apply to message text, raw JSON, working directory, Git branch, model and tool name. Matches become
`[REDACTED:<kind>]`. Source paths, session IDs, roles, event types, machine names and timestamps stay intact for references and sync.
Sensitive values can remain. Protect the store and the search index. Custom filters can exclude structural JSON fields.
The checker covers configured rules and excludes external filters. See [upgrading and recovery](docs/reference.md#upgrading-and-recovery).

| Preset | Finds | Speed per core |
|---|---|---|
| `secrets` (default) | Keys and tokens with a fixed format: Anthropic, OpenAI, GitHub, AWS, Google, Slack, Stripe, npm, Hugging Face, JWTs, bearer headers, private keys | about 50 MB/s |
| `gitleaks` (off) | The rules of [gitleaks](https://github.com/gitleaks/gitleaks), without its broad `generic-api-key` rule | about 12 MB/s |
| `pii` (off) | Email addresses, phone numbers, credit cards, IBANs and US social security numbers | about 55 MB/s |

Only `secrets` is on unless you choose more; the setup asks you. Combine presets, and add your own rules or an existing `.gitleaks.toml`:

```toml
[redact]
presets = ["secrets", "gitleaks", "pii"]
rules = ["~/code/app/.gitleaks.toml"]     # rule files in the gitleaks format
patterns = ["corp-[0-9a-f]{32}"]          # RE2 patterns
skip = ["phone"]                          # rules to leave out
allow = ["@example\\.com$"]               # keep a match that contains one of these
```

Try rules before you turn them on. Neither command changes anything:

```sh
agentlog redact --check --with secrets,gitleaks,pii   # count what they find in the store
agentlog redact --try --with pii < notes.txt          # print a text as it would be stored
```

> [!WARNING]
> When the rules change, the next `sync` rewrites the sessions that this machine already stored. That cannot be undone in the store.

- Each machine rewrites only its own files, so change the config on every machine.
- The bucket keeps the replaced files in `.trash/` until you run `agentlog trash empty`.
- `pii` finds things with a recognisable format. For names and addresses, add the model filter below.
- The agents' own transcript files (such as `~/.claude/projects`) keep the original text.
- `off = true` stores text exactly as the agents wrote it.

### Add your own program

New text can also go through any program, after the rules. The program reads one JSON string per line and answers each with one line,
the JSON string to store. It keeps running, so it can load a model once. Several filters run in order, like a pipeline:

```toml
[[redact.filters]]
name = "customer"
command = "jq --unbuffered -c 'gsub(\"Acme Corp\"; \"[CUSTOMER]\")'"

[[redact.filters]]
name = "names"
command = "uv run --quiet ~/.config/agentlog/pii-filter.py"
```

The second one is [`examples/pii-filter.py`](examples/pii-filter.py). It finds names and street addresses in 11 languages with
[PrivAiTe PII MiniLM](https://huggingface.co/crp4222/privaite-pii-minilm), a 135 MB model that runs on your CPU. It needs
[uv](https://docs.astral.sh/uv/):

```sh
curl -fsSL -o ~/.config/agentlog/pii-filter.py https://raw.githubusercontent.com/happytoolin/agentlog/main/examples/pii-filter.py
echo "ask Jane Miller to review it" | agentlog redact --try   # ask [REDACTED:person] to review it
```

- A filter gets the values in a JSON line one at a time, without field names, so it cannot break the line.
- It has to write out each answer at once (`jq --unbuffered`, `sed -l` on macOS, `sed -u` on Linux) and give the same answer for the same text.
- If it fails, the sync stops and stores nothing unfiltered. The next sync continues from there.
- Filters run on new lines. `agentlog redact --filters` runs them on everything this machine already stored, which cannot be undone. The
  model does about 130 KB/s on an 18-core MacBook, or two hours per GB.

## A smaller store

Screenshots and encrypted reasoning take most of the space in a store. Three settings give up what you may not need; all are off
unless you add them:

```toml
[slim]
drop_encrypted = true      # reasoning that only the provider can read
drop_request_logs = true   # Claude Code's logs of its own API requests
webp_images = true         # PNG and JPEG images as WebP, at full size
```

They apply to new lines, and once to what is stored already. See [the reference](docs/reference.md#a-smaller-store) for what you lose.

## Archive health

Open **Privacy & sync** in the browser to check the last ingest, index, cloud and mirror stages separately.
A partial run saves readable sources and exits with code 3. Check the errors, fix access and sync again.
Use [the recovery guide](docs/reference.md#upgrading-and-recovery) before moving a store or removing agentlog.

## More

- [Reference](docs/reference.md): all settings, the store layout, SQL columns, the search index, and how sync works.
- `agentlog doctor` checks that every line on disk is in the store and that the index is current.
- `agentlog help` lists all commands.

## License and credits

agentlog is [MIT](LICENSE) licensed. The `gitleaks` preset uses the rules of [gitleaks](https://github.com/gitleaks/gitleaks) (MIT).

Agent names and logos are trademarks of their owners. The logos come from
[Lobe Icons](https://github.com/lobehub/lobe-icons) (MIT), [pi](https://github.com/earendil-works/pi) (MIT),
[Factory](https://github.com/Factory-AI/factory), [T3 Code](https://github.com/pingdotgg/t3code) (MIT) and [Orca](https://github.com/stablyai/orca) (MIT).
