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

Check `agentlog version`. If it is missing, install it:
- Download a release archive for the OS from https://github.com/spa5k/agentlog/releases
  and put `agentlog` on PATH (for example `~/.local/bin`).
- Or with Go 1.26+ and a C compiler: `CGO_ENABLED=1 go install github.com/spa5k/agentlog/cmd/agentlog@latest`

## 2. Find what is on this machine

Run `agentlog detect --json` and show the user a short table: each live source
with its file count and size, and each one-time import that was found.

## 3. Ask the user

1. **Machine name.** A short fixed id such as `laptop`, `macmini`, `work-pc`.
   It names this machine's folder in the store and must never change or be
   reused by another machine. Suggest one from the host name.
2. **Live sources.** Which agents to back up continuously. Default: every live
   source that `detect` found (`--sources detected`).
3. **Frequency.** How often to sync: `15m`, `30m`, `1h` (default) or `6h`.
4. **Local store.** Default `~/.agentlog/store`. Size is about one fifth of the
   transcript files.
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

7. **Redaction.** Known key formats are always replaced before anything is stored
   (preset `secrets`). Offer two more: `gitleaks` (many more kinds of keys; the
   first sync takes longer) and `pii` (emails, phone numbers, cards, IBANs, US
   social security numbers; not names or addresses). Pass them as
   `--redact secrets,gitleaks,pii`. Default: `secrets` only.

## 4. Keys: never ask the user to paste them into the chat

Create the key file, open it in their editor, and let them fill it in:

```sh
mkdir -p ~/.config/agentlog && chmod 700 ~/.config/agentlog
printf 'AGENTLOG_S3_ACCESS_KEY_ID=\nAGENTLOG_S3_SECRET_ACCESS_KEY=\n' > ~/.config/agentlog/s3.env
chmod 600 ~/.config/agentlog/s3.env
```

Then open it (`code ~/.config/agentlog/s3.env`, `open -t …`, `notepad …`) and wait
until the user says it is saved. Do not print the file.

## 5. Write the config

```sh
agentlog init --machine <id> --sources detected --interval 1h \
  [--store <dir>] [--copy-to <dir>] \
  [--s3 --s3-bucket <bucket> --s3-endpoint <url> --s3-region <region> \
   --s3-env-file ~/.config/agentlog/s3.env]
```

`init` tests the bucket (list and write) when S3 is on. If it fails, fix the
endpoint, bucket or key permissions and run `init` again with the same flags.

## 6. First sync, schedule

```sh
agentlog sync              # the first run reads everything; it can take minutes
agentlog schedule install  # launchd (macOS), systemd timer or cron (Linux), Task Scheduler (Windows)
```

If `detect` found one-time imports, ask whether to run them:
`agentlog import` (all) or `agentlog import cursor-ide opencode`. Imports skip
anything already stored, so they are safe to run again.

## 7. Connect the agents

For Claude Code, Codex and Factory Droid, install the plugin. It holds the MCP
server, the skills, and hooks that sync after a turn and tell the agent where its
earlier messages are after a compaction:

```sh
claude plugin marketplace add spa5k/agentlog && claude plugin install agentlog@agentlog
codex plugin marketplace add spa5k/agentlog && codex plugin add agentlog@agentlog
droid plugin marketplace add https://github.com/spa5k/agentlog && droid plugin install agentlog@agentlog
```

- Tell the user to open `/hooks` in Codex once and approve the hooks. Do not
  approve them for the user or bypass the approval.
- If the MCP server or the skills were added separately before, offer to remove
  those copies, or they appear twice.

For other agents, add the skills to their own folder, such as
`agentlog install-skill --dirs ~/.pi/agent/skills`, and a stdio MCP server with
command `agentlog mcp`.

## 8. Confirm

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
