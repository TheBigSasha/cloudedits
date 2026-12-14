#!/usr/bin/env bash
set -euo pipefail

if [[ "$(uname -s)" != "Darwin" ]]; then
  echo "ERROR: build-dmg.sh must run on macOS (needs lipo, iconutil, and hdiutil)." >&2
  exit 1
fi

ROOT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
VERSION="${VERSION:-dev}"
OUT_DIR="${OUT_DIR:-$ROOT_DIR/dist}"
SMOKE_TEST=0
SIGN_IDENTITY="${MACOS_SIGN_IDENTITY:-}"
SIGN_KEYCHAIN="${MACOS_SIGN_KEYCHAIN:-}"
CODESIGN_TIMESTAMP="${MACOS_CODESIGN_TIMESTAMP:-default}"
AUTO_SIGN=0
REQUIRE_SIGNED=0
NOTARIZE_PROFILE="${APPLE_NOTARY_PROFILE:-}"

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
    --smoke-test)
      SMOKE_TEST=1
      shift
      ;;
    --sign-identity)
      SIGN_IDENTITY="$2"
      shift 2
      ;;
    --keychain)
      SIGN_KEYCHAIN="$2"
      shift 2
      ;;
    --no-timestamp)
      CODESIGN_TIMESTAMP="none"
      shift
      ;;
    --auto-sign)
      AUTO_SIGN=1
      shift
      ;;
    --require-signed)
      REQUIRE_SIGNED=1
      shift
      ;;
    --notarize-profile)
      NOTARIZE_PROFILE="$2"
      shift 2
      ;;
    *)
      echo "unknown argument: $1" >&2
      exit 2
      ;;
  esac
done

discover_developer_id() {
  if ! command -v security >/dev/null 2>&1; then
    return 0
  fi
  security find-identity -v -p codesigning 2>/dev/null \
    | sed -n 's/.*"\(Developer ID Application: [^"]*\)".*/\1/p' \
    | head -n 1 || true
}

if [[ -z "$SIGN_IDENTITY" && "$AUTO_SIGN" -eq 1 ]]; then
  SIGN_IDENTITY="$(discover_developer_id)"
fi

if [[ "$REQUIRE_SIGNED" -eq 1 && -z "$SIGN_IDENTITY" ]]; then
  echo "ERROR: --require-signed was specified, but no valid Developer ID Application signing identity was provided or discovered." >&2
  echo "Hint: pass --sign-identity \"Developer ID Application: ...\" or set MACOS_SIGN_IDENTITY." >&2
  exit 1
fi

mkdir -p "$OUT_DIR"
OUT_DIR="$(cd "$OUT_DIR" && pwd)"

# Strip leading v and prerelease suffix for macOS numeric CFBundleVersion.
NUMERIC_VERSION="${VERSION#v}"
NUMERIC_VERSION="${NUMERIC_VERSION%%-*}"
if [[ ! "$NUMERIC_VERSION" =~ ^[0-9]+(\.[0-9]+){0,2}$ ]]; then
  NUMERIC_VERSION="0.0.0"
fi

WORK="$(mktemp -d)"
MOUNT_POINT=""
ATTACHED_DEV=""
detach_devices_for_image() {
  local img="$1"
  local devs
  devs="$(hdiutil info | awk -v img="$img" '
    $0 ~ /^image-path[[:space:]]*:/ { match_img = (index($0, img) > 0) }
    match_img && /^\/dev\/disk[0-9]+[[:space:]]/ { print $1; match_img = 0 }
  ' || true)"
  if [[ -n "$devs" ]]; then
    while IFS= read -r dev; do
      [[ -n "$dev" ]] && hdiutil detach "$dev" -force >/dev/null 2>&1 || true
    done <<< "$devs"
  fi
}
cleanup() {
  if [[ -n "$ATTACHED_DEV" ]]; then
    hdiutil detach "$ATTACHED_DEV" -force >/dev/null 2>&1 || true
  elif [[ -n "$MOUNT_POINT" && -d "$MOUNT_POINT" ]]; then
    hdiutil detach "$MOUNT_POINT" -force >/dev/null 2>&1 || true
  fi
  if [[ -n "${OUT_DMG:-}" ]]; then
    detach_devices_for_image "$OUT_DMG"
  fi
  rm -rf "$WORK"
}
trap cleanup EXIT

cd "$ROOT_DIR"

echo "==> Cross-compiling darwin/arm64 and darwin/amd64 (${VERSION})"
CGO_ENABLED=0 GOOS=darwin GOARCH=arm64 \
  go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" \
  -o "$WORK/cloudedits-arm64" ./cmd/cloudedits

CGO_ENABLED=0 GOOS=darwin GOARCH=amd64 \
  go build -trimpath -ldflags="-s -w -X main.version=${VERSION}" \
  -o "$WORK/cloudedits-amd64" ./cmd/cloudedits

"$ROOT_DIR/packaging/scripts/check-release-symbols.sh" \
  "$WORK/cloudedits-arm64" \
  "$WORK/cloudedits-amd64"

echo "==> Combining universal binary with lipo"
lipo -create -output "$WORK/cloudedits-universal" \
  "$WORK/cloudedits-arm64" \
  "$WORK/cloudedits-amd64"
lipo -info "$WORK/cloudedits-universal"

echo "==> Generating AppIcon.icns"
ICONSET="$WORK/AppIcon.iconset"
mkdir -p "$ICONSET"
SRC_PNG="$ROOT_DIR/packaging/assets/cloudedits-1024.png"
for sz in 16 32 128 256 512; do
  sips -z "$sz" "$sz" "$SRC_PNG" --out "$ICONSET/icon_${sz}x${sz}.png" >/dev/null
  sz2=$((sz * 2))
  sips -z "$sz2" "$sz2" "$SRC_PNG" --out "$ICONSET/icon_${sz}x${sz}@2x.png" >/dev/null
done
iconutil -c icns "$ICONSET" -o "$WORK/AppIcon.icns"

echo "==> Assembling cloudedits.app bundle"
STAGING="$WORK/dmg-root"
APP="$STAGING/cloudedits.app"
mkdir -p "$APP/Contents/MacOS" "$APP/Contents/Resources"

cp "$WORK/cloudedits-universal" "$APP/Contents/MacOS/cloudedits"
chmod 755 "$APP/Contents/MacOS/cloudedits"

echo "==> Compiling universal Cocoa launcher (provides macOS Dock icon + CLI passthrough)"
clang -fobjc-arc -O2 -framework Cocoa \
  -arch arm64 -arch x86_64 \
  -o "$WORK/cloudedits-launcher" \
  "$ROOT_DIR/packaging/macos/cloudedits-launcher.m"
lipo -info "$WORK/cloudedits-launcher"

cp "$WORK/cloudedits-launcher" "$APP/Contents/MacOS/cloudedits-launcher"
chmod 755 "$APP/Contents/MacOS/cloudedits-launcher"

cp "$WORK/AppIcon.icns" "$APP/Contents/Resources/AppIcon.icns"

sed \
  -e "s|@SHORT_VERSION@|${NUMERIC_VERSION}|g" \
  -e "s|@BUNDLE_VERSION@|${NUMERIC_VERSION}|g" \
  "$ROOT_DIR/packaging/macos/Info.plist" > "$APP/Contents/Info.plist"

if [[ -n "$SIGN_IDENTITY" ]]; then
  echo "==> Signing cloudedits.app inside-out with Hardened Runtime (${SIGN_IDENTITY})"
  SIGN_ARGS=(--force --options runtime --sign "$SIGN_IDENTITY")
  DMG_SIGN_ARGS=(--force --sign "$SIGN_IDENTITY")
  if [[ "$CODESIGN_TIMESTAMP" == "none" ]]; then
    SIGN_ARGS+=(--timestamp=none)
    DMG_SIGN_ARGS+=(--timestamp=none)
  else
    SIGN_ARGS+=(--timestamp)
    DMG_SIGN_ARGS+=(--timestamp)
  fi
  if [[ -n "$SIGN_KEYCHAIN" ]]; then
    SIGN_ARGS+=(--keychain "$SIGN_KEYCHAIN")
    DMG_SIGN_ARGS+=(--keychain "$SIGN_KEYCHAIN")
  fi
  codesign "${SIGN_ARGS[@]}" "$APP/Contents/MacOS/cloudedits"
  codesign "${SIGN_ARGS[@]}" "$APP/Contents/MacOS/cloudedits-launcher"
  codesign "${SIGN_ARGS[@]}" "$APP"
  codesign --verify --deep --strict --verbose=2 "$APP"
elif command -v codesign >/dev/null 2>&1; then
  echo "==> Ad-hoc signing cloudedits.app inside-out (unsigned local/dev build)"
  codesign --force --sign - "$APP/Contents/MacOS/cloudedits"
  codesign --force --sign - "$APP/Contents/MacOS/cloudedits-launcher"
  codesign --force --sign - "$APP"
  codesign --verify --deep --strict "$APP"
fi

ln -s /Applications "$STAGING/Applications"

cat > "$STAGING/README.txt" <<EOF
cloudedits ${VERSION}

1. Drag cloudedits.app into Applications.
2. Double-click cloudedits.app to launch the browser setup wizard.
3. For headless CLI usage, run:
   /Applications/cloudedits.app/Contents/MacOS/cloudedits --help
EOF

OUT_DMG="$OUT_DIR/cloudedits-macos-universal.dmg"
rm -f "$OUT_DMG"

echo "==> Creating compressed UDZO DMG: $OUT_DMG"
hdiutil create \
  -volname "cloudedits ${VERSION}" \
  -srcfolder "$STAGING" \
  -ov \
  -format UDZO \
  -imagekey zlib-level=9 \
  "$OUT_DMG"

if [[ -n "$SIGN_IDENTITY" ]]; then
  echo "==> Signing DMG with ${SIGN_IDENTITY}"
  codesign "${DMG_SIGN_ARGS[@]}" "$OUT_DMG"
  codesign --verify --verbose=2 "$OUT_DMG"

  if [[ -n "$NOTARIZE_PROFILE" ]]; then
    echo "==> Notarizing DMG using keychain profile ${NOTARIZE_PROFILE}"
    xcrun notarytool submit "$OUT_DMG" --keychain-profile "$NOTARIZE_PROFILE" --wait
    xcrun stapler staple "$OUT_DMG"
    xcrun stapler validate "$OUT_DMG"
  elif [[ -n "${APPLE_ID:-}" && -n "${APPLE_TEAM_ID:-}" && -n "${APPLE_APP_PASSWORD:-}" ]]; then
    echo "==> Notarizing DMG using APPLE_ID / APPLE_TEAM_ID"
    xcrun notarytool submit "$OUT_DMG" \
      --apple-id "$APPLE_ID" \
      --team-id "$APPLE_TEAM_ID" \
      --password "$APPLE_APP_PASSWORD" \
      --wait
    xcrun stapler staple "$OUT_DMG"
    xcrun stapler validate "$OUT_DMG"
  fi
fi

ls -lh "$OUT_DMG"

if [[ "$SMOKE_TEST" -eq 1 ]]; then
  echo "==> Smoke-testing $OUT_DMG"
  MOUNT_POINT="$WORK/mnt"
  mkdir -p "$MOUNT_POINT"
  ATTACH_OK=0
  for attempt in 1 2 3 4 5; do
    detach_devices_for_image "$OUT_DMG"
    if [[ "$attempt" -gt 1 ]]; then
      sleep "$attempt"
    fi
    if hdiutil attach -nobrowse -readonly -noverify -noautoopen -mountpoint "$MOUNT_POINT" "$OUT_DMG" >"$WORK/hdiutil.out" 2>"$WORK/hdiutil.err"; then
      ATTACHED_DEV="$(awk '/^\/dev\/disk[0-9]+[[:space:]]/{print $1; exit}' "$WORK/hdiutil.out" || true)"
      ATTACH_OK=1
      break
    fi
  done
  if [[ "$ATTACH_OK" -ne 1 ]]; then
    cat "$WORK/hdiutil.err" >&2
    exit 1
  fi

  APP_MOUNTED="$MOUNT_POINT/cloudedits.app"
  APP_BIN="$APP_MOUNTED/Contents/MacOS/cloudedits"
  APP_LAUNCHER="$APP_MOUNTED/Contents/MacOS/cloudedits-launcher"

  if command -v codesign >/dev/null 2>&1; then
    codesign --verify --deep --strict "$APP_MOUNTED"
  fi

  LIPO_OUT="$(lipo -info "$APP_BIN")"
  echo "lipo: $LIPO_OUT"
  if [[ "$LIPO_OUT" != *"arm64"* || "$LIPO_OUT" != *"x86_64"* ]]; then
    echo "ERROR: expected universal arm64 + x86_64 binary, got: $LIPO_OUT" >&2
    exit 1
  fi

  VER_JSON="$("$APP_BIN" version --json)"
  echo "version --json: $VER_JSON"
  if [[ "$VER_JSON" != *"\"version\": \"${VERSION}\""* && "$VER_JSON" != *"\"version\":\"${VERSION}\""* ]]; then
    echo "ERROR: version mismatch in DMG binary: $VER_JSON" >&2
    exit 1
  fi

  LAUNCHER_JSON="$("$APP_LAUNCHER" version --json)"
  echo "launcher passthrough version --json: $LAUNCHER_JSON"
  if [[ "$LAUNCHER_JSON" != *"\"version\": \"${VERSION}\""* && "$LAUNCHER_JSON" != *"\"version\":\"${VERSION}\""* ]]; then
    echo "ERROR: version mismatch via launcher passthrough: $LAUNCHER_JSON" >&2
    exit 1
  fi

  if [[ ! -L "$MOUNT_POINT/Applications" ]]; then
    echo "ERROR: /Applications symlink missing in DMG" >&2
    exit 1
  fi

  DETACH_TARGET="${ATTACHED_DEV:-$MOUNT_POINT}"
  if ! hdiutil detach "$DETACH_TARGET" >/dev/null 2>&1; then
    sleep 1
    hdiutil detach "$DETACH_TARGET" -force >/dev/null
  fi
  ATTACHED_DEV=""
  MOUNT_POINT=""
  echo "OK: macOS DMG smoke test passed."
fi
