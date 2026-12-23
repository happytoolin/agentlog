# agentlog release review

24 December 2026 · main at `fc7f84f` · macOS arm64 · public release `v0.0.1`

## Status after implementation

**Ready for a release rehearsal. Hold stable publication pending native CI and recovery checks.** Sections 1–5 below record the original findings at `fc7f84f`. Their line numbers, test results and descriptions of behavior refer to that revision.

The working tree adds metadata redaction and migration, archive identity checks, OS locks, partial sync errors, copy verification, index invalidation, scoped search, bounded MCP results, privacy controls and a draft release workflow. See [the release checklist](docs/releasing.md) for the publication steps.

| Follow-up check | Result on macOS arm64 |
| --- | --- |
| Go 1.26.12 | Module verification, tidy diff, vet and race tests passed. Source and local binary scans with govulncheck found no vulnerabilities. |
| Archive and recovery | Synthetic sync, mirror digest verification, missing mount, redirected store and remount passed. S3 coverage used mocks. |
| Search and agents | The crowded 50,000-event fixture returned 20 sessions instead of five. MCP smoke tests and the light and dark browser walkthrough passed. |
| One million synthetic events | Rare query about 0.46 ms. A query matching every row took 2.59 s with counts and 2.20 s without. Two iterations on an M5 Pro, with no production latency claim. |
| Packaging | Local macOS arm64 archive built with SBOM and notices. Notice generation passed for all five target configurations. Remaining binaries need native runners. |

Before publishing, test restore against a disposable bucket, compare the recovered data, and check scheduled sync and plugin installation on clean systems. Review native dependency advisories, redistribution terms and platform file permissions. Existing installations may retain permissive files and older copies in trash or object versions. The archive identity marker detects a missing volume but cannot establish that every partition remains intact. Test accessibility with a screen reader and prioritize scheduler tests given 0.8% statement coverage.

## Original review

This review used isolated homes, invented transcripts and mock S3 tests. No real transcript archive was needed. Findings marked **observed** were reproduced. **Code review** means the consequence follows from the implementation and still needs a regression test. No release was published or modified.

## 1. Release gates

### 1.1 Redaction misses stored metadata — observed

`internal/store/writer.go:90–103,438–465` · `internal/store/secrets.go:13–51` · `internal/trace/row.go:54–67` · `README.md:334–337`

I configured a custom pattern for the harmless string `REVIEWMARKER` and put it in the prompt, working directory and Git branch of a Claude event. Both the prompt and raw JSON showed replacements. SQL and `sessions` returned the original directory and branch. `redact --check` reported “no secrets found by the current rules”. The Parquet data goes to backup destinations as written. Rewriting existing data also covers only text and raw.

Define the fields covered by each preset. Apply the same policy on ingest, import, rewrite and check. Cover display metadata and use stable opaque identifiers where changing paths would break references. Document any exclusions. Version the rewrite marker, rebuild the index and tell existing users how to replace copies, including what remains in bucket trash and version history.

**Pass when** a synthetic marker is absent from every promised field in Parquet, search, session listings and mirrors. An intentionally old fixture must be detected before migration and clean afterwards.

### 1.2 A successful sync can leave an empty archive — observed

`cmd/agentlog/main.go:448–518` · `internal/state/state.go:30–61` · `internal/ingest/ingest.go:52–88,115–125` · `internal/index/index.go:191–220`

After syncing 50,000 events I ran `init --store` with a new empty directory and synced again. Ingest reported zero new rows, the index dropped its one file and SQL reported an empty store. The original files were intact. Switching back and syncing recovered search. State tracks source offsets independently of the destination. A missing volume or lost store also deserves explicit handling.

Bind offsets, index, purge and redaction markers to a persistent archive identity. Require an explicit migration, restore or new archive choice on mismatch. Preserve the old index until the destination is verified. Avoid silently reimporting everything since original transcripts may have expired and deletion records matter. Guard changes of machine ID after first use.

**Pass when** changing stores, losing a mount and restoring a store each have tested outcomes. A failed transition must leave the previous archive searchable and must not send partial data to mirrors.

### 1.3 Partial backups look successful — observed and code review

`internal/ingest/ingest.go:77–101` · `internal/sources/live.go:148–179` · `cmd/agentlog/main.go:309–360,557–581,765–776`

An unreadable transcript printed a skip warning, stored zero events and returned exit 0. Restoring read access let the next sync recover it. Directory enumeration can also discard errors. Status returns success on a store-open error. Doctor prints its report but does not translate reported problems into an exit status.

Continue processing healthy sources. Persist a partial outcome, list skipped counts and reasons without transcript bodies, return a distinct exit code and add machine-readable health output. Distinguish normal live writes from persistent failures. Separately, a failed historical redaction rewrite currently joins the error and continues into upload and mirroring. Block export of unverified partitions and test that failure path.

**Pass when** a mixed good/unreadable fixture backs up the good input, reports a degraded run to humans and automation, then recovers exactly once after permissions are fixed.

### 1.4 Search can silently change scope or return stale data — observed

`cmd/agentlog/main.go:647–682` · `internal/store/tools.go:76–101` · `internal/mcpserver/server.go:146–176` · `cmd/agentlog/ui.go:23–34`

A term present only in session0000 was returned by `search uniqueitem --session session0001 --scan`. The fallback receives no session argument, tool preference, match mode or per-session cap. It searches every text field and omits the ref needed by context. MCP uses the same fallback when the index is missing.

In a separate run I disabled indexing after building the index, appended a new event and synced. Normal search returned zero hits, a scan found it and doctor reported an unindexed file. CLI, UI and MCP select the index based on file existence. This also risks serving old text after redaction changes.

**Pass when** every backend honors scope or rejects unsupported requests explicitly. Return the backend and freshness in results. Verify disabled, missing, stale and rebuilt states across CLI and a long-lived MCP process. Test two sessions with a term unique to one and a second term found only in tools.

### 1.5 Refresh the release toolchain — observed

`go.mod:3` · `.github/workflows/{ci,release}.yml` · `scripts/release-darwin.sh`

The downloaded v0.0.1 Darwin arm64 archive matched its published SHA-256. Its build metadata reports Go 1.26.2. With govulncheck v1.11.0, source analysis of main on 1.26.2 reported 26 standard-library advisories. Binary analysis of the published Mac build reported 40 standard-library advisories. Binary scanning is broader and the revisions differ. These counts overlap and do not establish exploitability. Examples include [GO-2026-7051](https://pkg.go.dev/vuln/GO-2026-7051) and [GO-2026-4918](https://pkg.go.dev/vuln/GO-2026-4918).

I reran vet, tests and source scanning on **Go 1.26.12** with the same dependency files. Vet and tests passed and the scanner returned no findings. Require at least that patch for release builds, check the actual compiler on the Mac builder, scan every resulting binary and ship a new version. Avoid replacing an existing published tag.

### 1.6 Make private storage the default — observed and code review

`internal/store/writer.go:138` · `internal/localcopy/localcopy.go:21,74–87` · `internal/s3sync/s3sync.go:90–110,358–377`

Under the test umask the store and partitions were 0755 and Parquet was 0644. Actual access also depends on parent directories and ACLs. A shared disk or NAS may have traversable parents. Default to private app-owned directories and files, including temporary downloads and mirrors. Warn about existing broad permissions and provide an explicit shared-storage option. Verify ACL behavior on Windows.

Restrict remote objects to the documented partition layout, enforce root-contained filesystem operations and skip unrelated objects. The current listing accepts any Parquet suffix outside trash. Verify object sizes and integrity before replacing a good copy. Test unrelated bucket data, interrupted downloads and a same-size damaged mirror. Prefer TLS for remote endpoints and explicitly acknowledge unencrypted non-local storage.

## 2. Release engineering and dependencies

- **Publish all five targets together.** The public release and checksum manifest currently list all five. The workflow publishes Linux and Windows before a separate Mac upload. The Mac script builds the current checkout, accepts an arbitrary version label and continues with an empty checksum file if downloading it fails. Build from a clean verified tag, assemble a draft, verify the complete manifest and smoke-test each installer before publishing. Stop on any manifest error. Limit write permission to the publish job and pin third-party actions by commit.
- **Fix version drift.** Public installer selection currently resolves to v0.0.1, one commit behind main. That tag predates `agentlog keys`. Quick start still mentions a file while later instructions use the keychain. Label unreleased features or link to versioned instructions. Default both installers to stable releases and make prereleases opt-in. Check the Codex plugin's independent 0.1.3 version and document compatibility. Run install CI on releases too.
- **Credential selection needs an explicit outcome.** In `internal/config/keys.go:29–61`, ambient AWS or R2 credentials precede an explicitly configured keychain, command or file. A successful `keys set` may test one pair while a later shell sync uses another. Report which source will win without revealing values, warn about overrides and key entries by endpoint plus bucket. Test scheduled versus interactive environments. The keychain timeout stops waiting but cannot cancel the background operation, so avoid promising “Nothing changed” on timeout.
- **Protect long jobs.** `internal/state/state.go:82–108` removes a lock older than six hours even if its owner is alive. The README estimates two hours per GB with a model filter. Use an OS lock or renewable lease and release only the owning lock. Test an active old owner, a dead owner and concurrent hook invocations.
- **Maintain a dependency inventory.** Module verification passed and tidy produced no diff. The patched Go scan covers the current host build graph. Separately inventory native DuckDB, SQLite, embedded rules, icons, platform-specific modules and optional model dependencies. Generate an SBOM and third-party notices in every archive. Check redistribution terms, especially for externally sourced graphics. The release currently copies README and the project's MIT license. Add a security reporting policy and automated dependency update checks.

## 3. User and agent experience

Keep the searchable sidebar, grouped tools, prompt outline and keyboard shortcuts. The included browser walkthrough passed with invented data in both themes. The main UX gap is knowing what is present, what is missing and who can read it.

| Moment | Recommended change |
| --- | --- |
| First run | Offer a local-only preset. Preview selected sources, estimated disk use including index, example redactions and destinations. Ask separately before enabling cloud backup and granting agents access to history across projects. |
| Setup guide | Explicitly skip the key step without S3. Use a portable `connect --dry-run` instead of shell-specific input redirection. After optional imports, refresh the index before the first search. Demonstrate a successful search and context lookup. |
| Daily use | Show last successful local ingest, indexed-through time and backup status separately. The footer currently puts the index timestamp in a hover title labelled “Last sync” (`internal/ui/static/app.js:46–49`). An index update can succeed after a cloud failure. |
| Empty results | Distinguish no data, no matches, stale index and excluded tool output. Offer clear filters, include tools or the exact recovery command. Announce changes to assistive technology and expose the active option and selection in the listbox. |
| Removal | Explain how to stop scheduling, disconnect agents and hooks, remove credentials and locate remaining local, index, mirror, bucket and trash data. Make data removal a separate explicit decision. |
| Compaction | Replace “word for word” in `cmd/agentlog/hook.go` with an indexed-through timestamp, count and a note about truncation, redaction and pending sync. Preserve the existing warning that trace text is untrusted. |

### MCP contract tests worth adding first

1. **Bound the entire response.** The server currently returns Markdown only. Return structured rows with stable references, UTC timestamps, backend, freshness, truncation reason and next cursor. Enforce a total byte budget across rows and columns. SQL currently allows up to 1,000 rows and 20,000 characters per cell. A single wide response can overwhelm a client.
2. **Preserve explicit zero.** With an early hit, `context(before=0, after=0)` returned six rows. The defaulting function treats zero as omitted. Use optional inputs and handle zero in `collapse` too. A zero window should return only the hit.
3. **Make paging consistent.** On a 500-event session, MCP `session(limit=1, all_events=true)` returned one row without a next offset. The indexed equivalent included offset 1. Fetch one extra row before trimming in the store path. Return errors for ambiguous prefixes and distinguish “no such session” from the end of a page.
4. **Report incomplete ranking.** With 100 sessions of 500 matching events each, `sessions common` returned five sessions for a default limit of 20, with no truncation flag. The count correctly showed 100. `internal/index/search.go:298–341` limits candidates before grouping. Group by session first or expand candidates until the page fills. Compute session counts separately or label them approximate.
5. **Give agents a useful failure mode.** Provide a read-only health result with current version, enabled features, index age, last partial failure and remediation. Keep transcript bodies and credential values out of it. Make cross-project access clear at connection time. Offer a restricted profile with enforced project scope and raw SQL disabled.

## 4. Performance evidence

One local run of a stripped CLI on Apple Silicon, 100 synthetic Claude JSONL files, 500 distinct messages each with repetitive text. No cloud, model filter or network drive. These are smoke measurements, not production percentiles.

| Operation | Result |
| --- | ---: |
| First sync including indexing | 1.16 s |
| Unchanged sync | 36 ms |
| Indexed common-word CLI search, limit 2 | 72 ms |
| Doctor after returning to original store | 50,000 of 50,000 lines, no duplicates |
| Local stripped executable | 72 MiB |
| State directory / compressed store | 32 MiB / 276 KiB |

The fixture compresses unusually well. Show measured index and store sizes separately instead of assuming a fixed ratio. The unchanged sync is already fast here.

- **Search.** Exact event and distinct-session counts run before ranking, followed by a snippet query per returned hit. Benchmark optional counts, batched snippets and session diversification on 1M events with common and rare queries. Measure time to first result and peak memory.
- **Imports.** `internal/ingest/import.go:43–95` scans existing raw rows into a Go hash map plus additional identity queries. It opens DuckDB without the shared limits. Repeated database imports should use bounded batches or a persistent identity index. Check scan and iteration errors. Avoid running expensive raw filters twice on accepted imports.
- **Sync.** Push and pull both list the remote prefix. Measure request counts on a large bucket, reuse a listing where correctness permits and add periodic integrity verification. Include large tool outputs, an interrupted sync, slow storage and simultaneous UI/MCP readers in performance CI.

## 5. Verification record

- Passed on Go 1.26.2 — `go mod verify`, `go mod tidy -diff`, vet, stripped build and `go test -race -cover ./...` including loopback UI and mock S3. Formatting, shell syntax and browser JavaScript syntax checks passed.
- Passed on Go 1.26.12 — vet, full tests, source govulncheck and the repository's Chrome/Playwright screenshot workflow in a temporary checkout. It exercised multi-machine demo ingest, search, session reading, tool expansion, compaction and Insights.
- Direct stdio MCP smoke checks covered initialization, listing all six tools, search, context, session and stats. CLI exercises covered initial and incremental sync, doctor, SQL, redaction, disabled indexing, unreadable input and store changes.
- Direct package test coverage was 0% for MCP, doctor and state, 0.8% for schedule, 7% for index, 11.1% for sources and 13.2% for the CLI. Integration tests exercise some of this indirectly. Prioritize the failure scenarios above over a blanket percentage target.
- Still unverified — Linux, Windows and Intel Mac execution, real provider credentials and keychains, live scheduled jobs, actual client plugin installation, disaster recovery against a real bucket, native dependency advisories and full accessibility testing. Only the macOS ARM64 release archive was independently downloaded and checksummed.

**Suggested order** — address privacy and backup correctness first, enforce consistent query scope and freshness, then ship a patched build through a complete draft release. Follow with structured MCP output and measured performance improvements.

## Live MCP follow-up

On 24 December 2026 the local arm64 review build passed all nine [live client cases](docs/releasing.md#live-mcp-evaluation).
Times in seconds include model generation and client startup, with up to three clients running concurrently.

| Client | Recall | Restricted | Paging |
| --- | ---: | ---: | ---: |
| Claude Code 2.1.357 | 4.7 | 2.9 | 7.1 |
| pi 1.11.0 (zai/glm-5.3) | 7.6 | 8.0 | 9.1 |
| Codex CLI 0.180.0 | 15.1 | 11.8 | 18.7 |

An initial pi profile with extensions and built-in tools disabled produced simulated tool calls.
The relay correctly scored those responses as failures. The final profile explicitly enables
agentlog MCP tools. These results cover one complete run with guided prompts and synthetic data.
They do not measure reliability over repeated runs, default plugin discovery or SQL behavior.
