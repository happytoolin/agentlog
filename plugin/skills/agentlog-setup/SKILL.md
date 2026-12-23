---
name: agentlog-setup
description: Set up agentlog with the user, so every AI agent session on this machine (Claude Code, Codex, Cursor, pi, Factory, VS Code Copilot, OpenCode, Z Code, T3 Code and Orca links, and older goose/Cursor editor history) is backed up as Parquet, optionally synced through an S3-compatible bucket such as Cloudflare R2, AWS S3 or MinIO, and searchable by agents. Use when the user asks to install, set up, configure or change agentlog, its sources, schedule, redaction (secrets, gitleaks rules, personal data), charts, local backup folders or S3 bucket, or to add another machine.
---

# Set up agentlog

agentlog keeps a copy of every agent session in a local Parquet store, adds new
lines on a schedule, and can sync the store with an S3-compatible bucket so all
machines see each other's sessions. Agents search it with the `agentlog` skill
or the `agentlog mcp` server.

Work through these steps with the user. Ask before each choice; do not guess.

## 1. Install

Check `agentlog version`. If it is missing, install it with
`brew install happytoolin/happytap/agentlog`. Without Homebrew, and on Windows, follow step 1 of
https://raw.githubusercontent.com/happytoolin/agentlog/main/INSTALL.md

## 2. Find what is on this machine

Run `agentlog detect --json` and show the user a short table: each live source
with its file count and size, and each one-time import that was found.

## 3. Ask the user

Start with the storage choice. Offer local only by default, a local mirror for an extra drive, or S3 for multiple machines.
Explain that default connections can read across projects, including tool output. Use the installed binary's guide if it differs from these instructions.

1. **Machine name.** A short fixed id such as `laptop`, `macmini`, `work-pc`.
   It names this machine's folder in the store and must never change or be
   reused by another machine. Suggest one from the host name.
2. **Live sources.** Which agents to back up continuously. Default: every live
   source that `detect` found (`--sources detected`).
3. **Frequency.** How often to sync: `15m`, `30m`, `1h` (default) or `6h`.
4. **Local store.** Default `~/.agentlog/store`. Allow room for the store, index and temporary rebuilds. Compression varies.
5. **Extra local backups (optional).** Folders that get a mirror of the store,
   such as an external drive or NAS mount (`--copy-to`, repeatable).
6. **S3 sync (optional).** Needed to share sessions between machines or keep an
   off-machine copy. Ask for the provider, bucket and endpoint:
   - Cloudflare R2: endpoint `https://<account-id>.r2.cloudflarestorage.com`,
     region `auto`. Create a bucket, then an API token with Object Read & Write
     for that bucket only.
   - AWS S3: no endpoint, the bucket's region.
   - MinIO or other: its URL, and `--s3-path-style`.
   Ask whether this machine should also download the other machines' data
   (`--s3-pull`, default on).

7. **Secrets.** Common formats in text and display metadata are replaced by default
   (preset `secrets`). Offer `gitleaks` too: many more kinds of keys, and a slower
   first sync.
8. **Personal data.** Off by default. Always ask this as its own question, and
   turn on only what the user picks:
   - **Keep it** (default): the archive holds what was written.
   - **Replace what has a fixed format**: emails, phone numbers, cards, IBANs and
     US social security numbers (preset `pii`).
   - **Replace names and street addresses too**: `pii` and a local model. Needs
     `uv`, downloads 135 MB, and makes the first sync slow (two hours per GB).
     Set it up after `init` and before the first sync: see "Redaction filters"
     below.

   Say that replaced text cannot be brought back from the store, and that it is
   best chosen now: later, the sessions already stored have to be rewritten.

Pass the presets as `--redact`, such as `--redact secrets,gitleaks,pii`.

## 4. Preview and write the config

Run the planned command with `--dry-run` first. Show the sources, sizes, redaction example and destinations. Explain that source references and session IDs stay intact. Confirm the choices before writing. Never reuse existing state for a different machine or store.

```sh
agentlog init --machine <id> --sources detected --interval 1h \
  [--store <dir>] [--copy-to <dir>] [--redact <presets>] \
  [--s3 --s3-bucket <bucket> --s3-endpoint <url> --s3-region <region> --check=false]
```

`--check=false` leaves out the bucket test, because the keys come next.

## 5. S3 keys: never ask the user to paste them into the chat

Skip this entire step for local-only setups or an existing AWS role. Otherwise ask the user to run this in a terminal of their own (it needs one, so you cannot run
it for them), and wait until they say it worked:

```sh
agentlog keys set
```

It asks for the two keys, tests them on the bucket (list and write), and stores them
in the system's keychain. `agentlog keys` shows where the keys come from, never the
keys. If the test fails, fix the endpoint, bucket or key permissions with `init`.

- On a server without a keychain, or a Mac used only over SSH: `agentlog keys set --file`
  stores them in `~/.config/agentlog/s3.env`, which only the user can read.
- With a password manager: set `key_command` under `[s3]` in the config to a command
  that prints `AGENTLOG_S3_ACCESS_KEY_ID=…` and `AGENTLOG_S3_SECRET_ACCESS_KEY=…`. It
  has to work without a question, because the scheduled sync runs it.
- Already in a file: `agentlog keys set --current` moves them into the keychain. It
  asks nothing, so you can run it when the user agrees. Then offer to delete the file.

Do not print a key file, and do not read keys out of the keychain.

## 6. First sync, schedule

If the user chose to replace names and addresses, set up that filter first
(see "Redaction filters" below).

```sh
agentlog sync              # the first run reads everything; it can take minutes
agentlog schedule install  # launchd (macOS), systemd timer or cron (Linux), Task Scheduler (Windows)
```

If `detect` found one-time imports, ask whether to run them:
`agentlog import` (all) or `agentlog import cursor-ide opencode`. Imports skip
anything already stored, so they are safe to run again.

## 7. Connect the agents

Run `agentlog connect --dry-run`. It lists the agents it found and what it would
add, and changes nothing. Show the user the list, ask which ones they want, then:

```sh
agentlog connect --yes                # all of them
agentlog connect claude cursor --yes  # only these
```

- Claude Code, Codex and Factory Droid get the plugin: the MCP server, the skills,
  and hooks that sync after a turn and tell the agent where its earlier messages
  are after a compaction.
- Cursor and pi get the skills and the MCP server. GitHub Copilot, OpenCode and
  Z Code get the skills, which use the command line.
- Tell the user to open `/hooks` in Codex once and approve the hooks. Do not
  approve them for the user or bypass the approval.
- If it says that a skill shows twice, offer to remove the older copy.

For another agent, use `agentlog install-skill --dirs <its skill folder>` and a
stdio MCP server with command `agentlog mcp`.

## 8. Confirm

Run `agentlog health` and `agentlog doctor`. A partial run needs attention. Show skipped counts without sensitive filenames. Verify a search and context lookup with a non-sensitive term the user selected if messages are available.
Run `agentlog status` and show the user: sources, schedule, S3 state, and the
event counts per agent and machine.

## Another machine

Repeat on the other machine with a different `--machine` and the same bucket.
After both have synced, each store holds every machine's sessions.

## Change settings later

Run `agentlog init` again with only the flags to change; other values stay.
After changing `--interval`, run `agentlog schedule install` again.

These are edited in `~/.config/agentlog/config.toml`:

```toml
[redact]
presets = ["secrets", "gitleaks", "pii"]
rules = ["~/code/app/.gitleaks.toml"]   # rule files in the gitleaks format
patterns = ["corp-[0-9a-f]{32}"]        # RE2 patterns
skip = ["phone"]                        # rules to leave out
allow = ["@example\\.com$"]             # keep a match that contains one of these

[[charts]]                              # a chart on the Insights page: label, number
title = "Sessions per machine"
sql = "SELECT machine, count(DISTINCT session_id) FROM t GROUP BY 1 ORDER BY 2 DESC"
```

Changed redaction rules make the next sync rewrite the sessions this machine has
already stored, for good. So before you change them on a store with data, run
`agentlog redact --check --with <presets>`, show the user the counts, and get a
clear yes. `agentlog redact --try --with pii < file` shows the effect on a text.

### Redaction filters

A filter is a program that new text goes through after the rules. It reads one
JSON string per line and answers each with one JSON string, written out at once.

```toml
[[redact.filters]]
name = "names"
command = "uv run --quiet ~/.config/agentlog/pii-filter.py"
```

That one replaces names and street addresses with a local model (needs `uv`,
downloads 135 MB once). Get it with
`curl -fsSL -o ~/.config/agentlog/pii-filter.py https://raw.githubusercontent.com/happytoolin/agentlog/main/examples/pii-filter.py`,
then test with `echo "ask Jane Miller" | agentlog redact --try`.

A failing filter stops the sync, so test it before you leave it on. The scheduled
sync finds programs in the system folders, `~/.local/bin` and Homebrew; use the
full path for anything else.
Filters run on new lines only. `agentlog redact --filters` also runs them on
everything already stored, for good and slowly (two hours per GB with the
model), so get a clear yes first.
