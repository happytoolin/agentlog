#!/bin/sh
# Install the latest agentlog release for macOS or Linux.
# Usage: curl -fsSL https://raw.githubusercontent.com/happytoolin/agentlog/main/install.sh | sh
# It asks before it connects agentlog to your agents (agentlog connect), and does not without a terminal.
# Settings: AGENTLOG_VERSION=v0.1.0 for another version, AGENTLOG_BIN=<folder> instead of ~/.local/bin.
set -eu

main() {
  repo="happytoolin/agentlog"
  bin="${AGENTLOG_BIN:-$HOME/.local/bin}"
  fail() { echo "agentlog: $*" >&2; exit 1; }
  command -v curl >/dev/null || fail "curl is needed"

  case "$(uname -s)" in
    Darwin) os=darwin ;;
    Linux) os=linux ;;
    *) fail "no build for $(uname -s). See https://github.com/$repo/blob/main/INSTALL.md" ;;
  esac
  case "$(uname -m)" in
    arm64 | aarch64) arch=arm64 ;;
    x86_64 | amd64) arch=amd64 ;;
    *) fail "no build for $(uname -m)" ;;
  esac
  # A shell under Rosetta says x86_64 on an Apple chip.
  if [ "$os" = darwin ] && [ "$(sysctl -n hw.optional.arm64 2>/dev/null || true)" = 1 ]; then arch=arm64; fi

  tag="${AGENTLOG_VERSION:-}"
  if [ -z "$tag" ]; then
    # The list is not in order of date, and "latest" leaves out pre-releases.
    tag=$(curl -fsSL "https://api.github.com/repos/$repo/releases?per_page=100" | tr ',' '\n' |
      awk -F'"' '$2 == "tag_name" { t = $4 } $2 == "published_at" { print $4, t }' | sort | tail -n 1 | cut -d ' ' -f 2)
    [ -n "$tag" ] || fail "could not find the latest release"
  fi

  name="agentlog-$tag-$os-$arch"
  url="https://github.com/$repo/releases/download/$tag"
  tmp=$(mktemp -d)
  trap 'rm -rf "$tmp"' EXIT
  echo "Downloading agentlog $tag ($os, $arch)"
  curl -fsSL -o "$tmp/$name.tar.gz" "$url/$name.tar.gz" || fail "could not download $url/$name.tar.gz"
  curl -fsSL -o "$tmp/checksums.txt" "$url/checksums.txt" || fail "could not download the checksums"

  want=$(awk -v f="$name.tar.gz" '$2 == f || $2 == "*" f { print $1 }' "$tmp/checksums.txt")
  if command -v sha256sum >/dev/null; then got=$(sha256sum "$tmp/$name.tar.gz"); else got=$(shasum -a 256 "$tmp/$name.tar.gz"); fi
  [ -n "$want" ] && [ "$want" = "${got%% *}" ] || fail "the checksum does not match, so nothing was installed"

  tar -xzf "$tmp/$name.tar.gz" -C "$tmp"
  "$tmp/$name/agentlog" version >/dev/null || fail "this build does not run on this system"
  mkdir -p "$bin"
  # Rename into place, so that a running sync keeps the old file.
  cp "$tmp/$name/agentlog" "$bin/agentlog.new"
  chmod 755 "$bin/agentlog.new"
  mv "$bin/agentlog.new" "$bin/agentlog"
  echo "Installed $("$bin/agentlog" version) in $bin"

  case ":$PATH:" in
    *":$bin:"*) ;;
    *) echo "Add $bin to your PATH, for example: export PATH=\"$bin:\$PATH\"" ;;
  esac
  # The script itself can come in on standard input, so ask on the terminal.
  if "$bin/agentlog" help | grep -q 'agentlog connect'; then
    if [ -t 1 ] && (: </dev/tty) 2>/dev/null; then
      printf '\nYour coding agents can use the archive through a plugin, or skills and an MCP server:\n'
      "$bin/agentlog" connect </dev/tty || echo "Not every agent is connected. Try again with: agentlog connect"
      echo
    else
      echo "To let your agents use it: agentlog connect"
    fi
  fi
  echo "Next: choose what to back up. Run 'agentlog guide', or tell your agent: run agentlog guide and set up agentlog with me."
}

main "$@"
