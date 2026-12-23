#!/bin/sh
# Build the macOS archives on a Mac, add them to a GitHub release, and update the Homebrew formula.
# Usage: scripts/release-darwin.sh v0.1.0   (the release must exist, or run after the release workflow)
set -eu
v="${1:?usage: $0 <tag>}"
cd "$(dirname "$0")/.."
go vet ./... && go test ./...
out="dist/darwin"
rm -rf "$out" && mkdir -p "$out"
for arch in arm64 amd64; do
  cc="clang"; [ "$arch" = amd64 ] && cc="clang -arch x86_64"
  name="agentlog-$v-darwin-$arch"
  mkdir -p "$out/$name"
  CGO_ENABLED=1 GOOS=darwin GOARCH=$arch CC="$cc" \
    go build -trimpath -ldflags "-s -w -X main.version=$v" -o "$out/$name/agentlog" ./cmd/agentlog
  cp README.md LICENSE "$out/$name/"
  tar -C "$out" -czf "$out/$name.tar.gz" "$name"
done
"$out/agentlog-$v-darwin-$(uname -m | sed 's/x86_64/amd64/')/agentlog" version
gh release download "$v" -p checksums.txt -D "$out" --clobber 2>/dev/null || touch "$out/checksums.txt"
(cd "$out" && grep -v darwin checksums.txt > c.tmp || true; shasum -a 256 agentlog-*.tar.gz >> c.tmp; mv c.tmp checksums.txt)
gh release upload "$v" "$out"/agentlog-*.tar.gz "$out/checksums.txt" --clobber
echo "uploaded macOS archives to $v"
scripts/brew.sh "$v"
