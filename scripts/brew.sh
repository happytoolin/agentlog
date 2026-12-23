#!/bin/sh
# Point the Homebrew formula in happytoolin/homebrew-happytap at a release.
# Usage: scripts/brew.sh v0.1.0 [--print]   (after scripts/release-darwin.sh, which adds the macOS archives)
set -eu
v="${1:?usage: $0 <tag> [--print]}"
repo="happytoolin/agentlog"
tmp=$(mktemp -d)
trap 'rm -rf "$tmp"' EXIT
gh release download "$v" -R "$repo" -p checksums.txt -D "$tmp"
sum() {
  s=$(awk -v f="agentlog-$v-$1.tar.gz" '$2 == f { print $1 }' "$tmp/checksums.txt")
  [ -n "$s" ] || { echo "no $1 archive in $v" >&2; exit 1; }
  echo "$s"
}
da=$(sum darwin-arm64) di=$(sum darwin-amd64) la=$(sum linux-arm64) li=$(sum linux-amd64)
url="https://github.com/$repo/releases/download/$v/agentlog-$v"
cat > "$tmp/agentlog.rb" <<EOT
# Written by scripts/brew.sh in https://github.com/$repo
class Agentlog < Formula
  desc "Permanent archive and lossless context for AI coding agent sessions"
  homepage "https://github.com/$repo"
  license "MIT"
  version_scheme 1

  on_macos do
    on_arm do
      url "$url-darwin-arm64.tar.gz"
      sha256 "$da"
    end
    on_intel do
      url "$url-darwin-amd64.tar.gz"
      sha256 "$di"
    end
  end

  on_linux do
    on_arm do
      url "$url-linux-arm64.tar.gz"
      sha256 "$la"
    end
    on_intel do
      url "$url-linux-amd64.tar.gz"
      sha256 "$li"
    end
  end

  def install
    bin.install "agentlog"
  end

  def caveats
    <<~EOS
      To set it up, tell your coding agent:
        Run \`agentlog guide\` and set up agentlog with me.
      To only give your agents its plugin or skills: agentlog connect
    EOS
  end

  test do
    assert_match version.to_s, shell_output("#{bin}/agentlog version")
  end
end
EOT
if [ "${2:-}" = --print ]; then cat "$tmp/agentlog.rb"; exit; fi
gh repo clone happytoolin/homebrew-happytap "$tmp/tap" -- -q --depth 1
cp "$tmp/agentlog.rb" "$tmp/tap/Formula/agentlog.rb"
cd "$tmp/tap"
git add Formula/agentlog.rb
if git diff --cached --quiet; then echo "the formula is already at $v"; exit; fi
git commit -qm "agentlog ${v#v}"
git push -q origin HEAD
echo "brew install happytoolin/happytap/agentlog now installs $v"
