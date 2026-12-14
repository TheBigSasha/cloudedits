#!/usr/bin/env bash
set -euo pipefail

if [[ "$(uname -s)" != "Darwin" ]]; then
  echo "ERROR: build-signed-macos.sh must run on macOS." >&2
  exit 1
fi

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
VERSION="${VERSION:-dev}"
OUT_DIR="${OUT_DIR:-$ROOT_DIR/dist}"
SIGN_IDENTITY="${MACOS_SIGN_IDENTITY:-}"
NOTARIZE_PROFILE="${APPLE_NOTARY_PROFILE:-}"
ALLOW_ADHOC=0
SMOKE_TEST=0

while [[ $# -gt 0 ]]; do
  case "$1" in
    --version)
      VERSION="$2"
      shift 2
      ;;
    --out-dir)
      OUT_DIR="$2"
      shift 2
      ;;
    --sign-identity)
      SIGN_IDENTITY="$2"
      shift 2
      ;;
    --notarize-profile)
      NOTARIZE_PROFILE="$2"
      shift 2
      ;;
    --allow-adhoc)
      ALLOW_ADHOC=1
      shift
      ;;
    --smoke-test)
      SMOKE_TEST=1
      shift
      ;;
    -h|--help)
      cat <<'EOF'
Usage: ./scripts/build-signed-macos.sh [options]

Builds a signed (and optionally notarized) macOS universal DMG for cloudedits.
Auto-discovers a valid "Developer ID Application" certificate in the keychain.

Options:
  --version <ver>              Release version (default: $VERSION or dev)
  --out-dir <dir>              Output directory (default: ./dist)
  --sign-identity <identity>   Explicit codesign identity (or $MACOS_SIGN_IDENTITY)
  --notarize-profile <name>    notarytool keychain profile (or $APPLE_NOTARY_PROFILE)
  --allow-adhoc                Fall back to ad-hoc signing when no Developer ID cert is installed
  --smoke-test                 Mount and verify the produced DMG
EOF
      exit 0
      ;;
    *)
      echo "unknown argument: $1" >&2
      exit 2
      ;;
  esac
done

if [[ -z "$SIGN_IDENTITY" ]]; then
  SIGN_IDENTITY="$(
    security find-identity -v -p codesigning 2>/dev/null \
      | sed -n 's/.*"\(Developer ID Application: [^"]*\)".*/\1/p' \
      | head -n 1 || true
  )"
fi

if [[ -z "$SIGN_IDENTITY" ]]; then
  if [[ "$ALLOW_ADHOC" -eq 0 ]]; then
    cat >&2 <<'EOF'
ERROR: No valid "Developer ID Application" signing certificate found in your macOS keychain.

To create and install one:
  1. Open Xcode -> Settings -> Accounts -> Manage Certificates -> "+" -> Developer ID Application
     (requires an Apple Developer Program membership).
  2. Verify it appears with:
       security find-identity -v -p codesigning
  3. (Optional, for Gatekeeper notarization) store notarytool credentials once:
       xcrun notarytool store-credentials "cloudedits-notary" \
         --apple-id "<you@example.com>" \
         --team-id "<TEAMID>" \
         --password "<app-specific-password>"
  4. Re-run this script (or pass --notarize-profile cloudedits-notary).

To build an unsigned ad-hoc DMG for local testing instead, pass --allow-adhoc.
EOF
    exit 1
  fi
  echo "WARNING: No valid Developer ID Application certificate found; continuing with ad-hoc signing (--allow-adhoc)." >&2
fi

ARGS=(--version "$VERSION" --out-dir "$OUT_DIR")
if [[ -n "$SIGN_IDENTITY" ]]; then
  ARGS+=(--require-signed --sign-identity "$SIGN_IDENTITY")
fi
if [[ -n "$NOTARIZE_PROFILE" ]]; then
  ARGS+=(--notarize-profile "$NOTARIZE_PROFILE")
fi
if [[ "$SMOKE_TEST" -eq 1 ]]; then
  ARGS+=(--smoke-test)
fi

exec "$ROOT_DIR/packaging/macos/build-dmg.sh" "${ARGS[@]}"
