#!/bin/bash
# Builds a release into dist/: the macOS binaries signed with the Developer ID and notarized by Apple, the
# Linux binaries, and SHA256SUMS. Run on the Mac that holds the Developer ID certificate.
#
#   make release                      # signs, notarizes
#   NOTARIZE=0 make release           # signs only (no notary profile yet)
#
# Signing is what keeps a Mac's Screen Recording and Accessibility grants across updates: macOS ties them to
# the signing identity, and every unsigned or ad-hoc build is a stranger to it.
set -euo pipefail

cd "$(dirname "$0")/.."

IDENTITY="${SIGN_IDENTITY:-Developer ID Application: Prompt Mine AI LLC (QT5P9B392U)}"
IDENTIFIER="dev.kanvas.agent"
NOTARY_PROFILE="${NOTARY_PROFILE:-kanvas-notary}"
NOTARIZE="${NOTARIZE:-1}"
VERSION="$(sed -n 's/^const Version = "\(.*\)"/\1/p' internal/agent/agent.go)"
DIST="dist"

if [ -z "$VERSION" ]; then
  echo "Could not read the version from internal/agent/agent.go." >&2
  exit 1
fi

if ! security find-identity -v -p codesigning | grep -qF "$IDENTITY"; then
  echo "The signing identity is not in this Mac's keychain, or not valid: $IDENTITY" >&2
  exit 1
fi

if [ "$NOTARIZE" = "1" ] && ! xcrun notarytool history --keychain-profile "$NOTARY_PROFILE" >/dev/null 2>&1; then
  echo "No notary credentials named $NOTARY_PROFILE. Store them once with:" >&2
  echo "  xcrun notarytool store-credentials $NOTARY_PROFILE --key AuthKey_XXXX.p8 --key-id <id> --issuer <issuer>" >&2
  echo "or build without notarizing: NOTARIZE=0 make release" >&2
  exit 1
fi

rm -rf "$DIST" && mkdir -p "$DIST"

for platform in darwin/arm64 darwin/amd64 linux/amd64 linux/arm64; do
  os="${platform%/*}"; arch="${platform#*/}"
  out="$DIST/kanvas-agent-$os-$arch"
  echo "build $out"
  CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath -ldflags "-s -w" -o "$out" ./cmd/kanvas-agent

  if [ "$os" = "darwin" ]; then
    codesign --force --options runtime --timestamp --identifier "$IDENTIFIER" --sign "$IDENTITY" "$out"
    codesign --verify --strict "$out"

    if [ "$NOTARIZE" = "1" ]; then
      # Apple notarizes an archive; a bare binary cannot be stapled, and Gatekeeper checks the ticket online.
      ditto -c -k --keepParent "$out" "$out.zip"
      xcrun notarytool submit "$out.zip" --keychain-profile "$NOTARY_PROFILE" --wait
      rm -f "$out.zip"
    fi
  fi
done

(cd "$DIST" && shasum -a 256 kanvas-agent-* > SHA256SUMS)

echo
echo "Release $VERSION in $DIST/:"
cat "$DIST/SHA256SUMS"
echo
echo "Publish with: gh release create v$VERSION $DIST/* --repo bakaphp/kanvas-agent --prerelease --title v$VERSION"
