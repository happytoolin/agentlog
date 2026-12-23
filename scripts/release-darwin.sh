#!/bin/sh
# Rehearse a tagged native macOS package locally. CI assembles the complete draft.
set -eu
v=${1:?usage: scripts/release-darwin.sh tag}
cd "$(dirname "$0")/.."
test "$(go env GOOS)" = darwin
test "$(git rev-parse HEAD)" = "$(git rev-parse --verify "refs/tags/$v^{commit}")"
test -z "$(git status --porcelain)" || { echo "Use a clean checkout" >&2; exit 1; }
go mod verify
go vet ./...
go test -race ./...
govulncheck ./...
scripts/package.sh "$v"
