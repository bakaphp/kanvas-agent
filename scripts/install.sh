#!/bin/sh
# One-line install: downloads the release for this machine, checks it against the release's SHA256SUMS,
# keeps it in ~/.kanvas/bin, and runs `kanvas-agent install` with the arguments given.
#
#   curl -fsSL https://raw.githubusercontent.com/bakaphp/kanvas-agent/main/scripts/install.sh | sh -s -- --app <app key>
#
# KANVAS_AGENT_VERSION=v0.3.1-beta pins a release; the default is the newest one, prereleases included.
set -eu

REPO="bakaphp/kanvas-agent"
BIN_DIR="${KANVAS_AGENT_BIN:-$HOME/.kanvas/bin}"

case "$(uname -s)" in
  Darwin) os=darwin ;;
  Linux) os=linux ;;
  *) echo "kanvas-agent installs on macOS and Linux only." >&2; exit 1 ;;
esac

case "$(uname -m)" in
  arm64|aarch64) arch=arm64 ;;
  x86_64|amd64) arch=amd64 ;;
  *) echo "Unsupported processor: $(uname -m)" >&2; exit 1 ;;
esac

version="${KANVAS_AGENT_VERSION:-}"
if [ -z "$version" ]; then
  version="$(curl -fsSL "https://api.github.com/repos/$REPO/releases?per_page=1" \
    | sed -n 's/.*"tag_name": *"\([^"]*\)".*/\1/p' | head -n 1)"
fi
if [ -z "$version" ]; then
  echo "Could not find a kanvas-agent release." >&2
  exit 1
fi

name="kanvas-agent-$os-$arch"
base="https://github.com/$REPO/releases/download/$version"
tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

echo "Downloading kanvas-agent $version for $os/$arch"
curl -fsSL "$base/$name" -o "$tmp/$name"
curl -fsSL "$base/SHA256SUMS" -o "$tmp/SHA256SUMS"

expected="$(grep " $name\$" "$tmp/SHA256SUMS" | cut -d' ' -f1)"
if command -v shasum >/dev/null 2>&1; then
  actual="$(shasum -a 256 "$tmp/$name" | cut -d' ' -f1)"
else
  actual="$(sha256sum "$tmp/$name" | cut -d' ' -f1)"
fi
if [ -z "$expected" ] || [ "$expected" != "$actual" ]; then
  echo "Checksum mismatch for $name; nothing was installed." >&2
  exit 1
fi

mkdir -p "$BIN_DIR"
install -m 0755 "$tmp/$name" "$BIN_DIR/kanvas-agent"
echo "Installed $BIN_DIR/kanvas-agent"

exec "$BIN_DIR/kanvas-agent" install "$@"
