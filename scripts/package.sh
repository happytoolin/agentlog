#!/bin/sh
# Build one release target. Run from the repository root with a native Go toolchain.
set -eu
v=${1:?expected a release tag}
printf '%s\n' "$v" | grep -Eq '^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$' || exit 1
os=$(go env GOOS)
arch=$(go env GOARCH)
name="agentlog-$v-$os-$arch"
dir="dist/$name"
ext=""
if [ "$os" = windows ]; then ext=".exe"; fi
mkdir -p dist
mkdir "$dir"
go build -trimpath -ldflags "-s -w -X main.version=$v" -o "$dir/agentlog$ext" ./cmd/agentlog
"$dir/agentlog$ext" version | grep -Fx "agentlog $v"
govulncheck -mode=binary "$dir/agentlog$ext"
cyclonedx-gomod bin -std -json -version "$v" -output "$dir/sbom.cdx.json" "$dir/agentlog$ext"
python3 -X utf8 scripts/notices.py > "$dir/NOTICES.txt"
cp README.md LICENSE SECURITY.md "$dir/"
cd dist
if [ "$os" = windows ]; then
  7z a "$name.zip" "$name" >/dev/null
  7z t "$name.zip" >/dev/null
else
  tar czf "$name.tar.gz" "$name"
  tar tzf "$name.tar.gz" >/dev/null
fi
