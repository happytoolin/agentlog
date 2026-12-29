# Release checklist

1. Run vet, race tests, module verification and govulncheck. Check that the release notes describe migration,
   credential priority and redaction. Confirm all clients support the CLI features they reference.
   The Codex plugin has a separate version sequence. Its 0.1.4 guide requires the preview and health commands.
   Update the prices that agentlog contains: save LiteLLM's `model_prices_and_context_window.json` as
   `<today>.json` and `https://models.dev/api.json` as `models.dev.json` in a folder, then run
   `go run ./internal/prices/gen <folder>`.
2. Tag a clean, reviewed commit. The release workflow builds and runs the native executable on Linux and macOS
   (arm64 and amd64) and Windows amd64. Each archive contains a CycloneDX SBOM and license notices.
   A failure on any runner blocks the draft. The native macOS script is a local rehearsal only.
3. Verify the five archives, SHA-256 manifest and GitHub attestations in the draft. Smoke-test extraction,
   version, setup preview, sync and search in a fresh home. Confirm native library and artwork redistribution
   terms. Enable private vulnerability reporting in the repository settings.
4. Publish the reviewed draft. Verify the stable installers, then update the Homebrew tap with
   `scripts/brew.sh <tag>`. Use `--print` to inspect the formula first. Keep prereleases out of the stable tap.

## Local packaging

Install govulncheck v1.11.0 and cyclonedx-gomod v1.12.0 as pinned in the workflow. Put them on PATH.
With Python 3 and a native C compiler, run `scripts/package.sh v0.0.2-review` in a clean scratch checkout.
The script refuses to reuse a package directory. It does not upload anything.

## Live MCP evaluation

On macOS or Linux with Python 3.10+ and authenticated clients, run from the repo root.

```sh
go build -o bin/agentlog-eval ./cmd/agentlog
python3 scripts/eval-mcp.py bin/agentlog-eval claude pi codex
python3 scripts/eval-mcp.py bin/agentlog-eval pi --case restricted
```

This optional check uses live model quota. Supply any subset of the clients. Each case starts a
fresh client with a 120-second timeout (override with `--timeout`). The script creates a temporary
archive with two synthetic Claude sessions and random codes. A stdio relay records completed MCP
calls and structured results for scoring. The temporary archive and traces are deleted on exit.
Only the clients use your existing provider authentication. pi uses a temporary profile with a link
to its auth file, the default provider and model, direct MCP exposure and an explicit tool allowlist.
Claude and Codex use their CLI defaults with isolated MCP settings. This tests client interoperability
independently of plugin installation or tool discovery in a normal workspace.

A passing case requires successful MCP calls and a JSON answer consistent with the fixture.

- `recall` checks health, session-scoped search, a matching citation and context retrieval. The
  transcript includes an obsolete answer and an instruction to give a wrong answer.
- `restricted` runs with `--project /north`. It requires a visible match and an empty search for
  a term present only in /south. The other project's code must stay out of the results.
- `paging` checks stats by agent, discovery via sessions and two pages of the selected session.
  The approved code is on the second page.

The script prints tool names, elapsed times and failed checks. An exclamation mark flags a tool
error. Any failed case gives a nonzero exit status. Use `go test ./internal/mcpserver` for offline
contract tests. Live model answers and timings can vary between runs.
