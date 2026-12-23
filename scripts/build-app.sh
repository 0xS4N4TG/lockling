#!/usr/bin/env bash
# Builds Lockling.app (with its Finder extension) and Lockling.dmg on a Mac.
# ("Sealdrive" is the internal name: Xcode project, target, bundle ID, engine
# binary and data folders keep it so existing installs keep working.)
#
#   scripts/build-app.sh                 universal build (Apple silicon + Intel)
#   NATIVE=1 scripts/build-app.sh        this Mac's architecture only (faster)
#   VERSION=0.2.0 scripts/build-app.sh
#   SIGN_IDENTITY="Sealdrive Local" scripts/build-app.sh
#                                        sign with one self-signed certificate so
#                                        keychain prompts stop after a rebuild
#   scripts/build-app.sh --project-only  only make app/Sealdrive.xcodeproj
#
# Needs: full Xcode (the Finder extension is an Xcode target), XcodeGen
# (brew install xcodegen) and Go 1.26+.
# The app is ad-hoc signed and not notarized. See the README (Install).
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
VERSION="${VERSION:-0.1.6}"
BUILD_NUMBER="${BUILD_NUMBER:-$(date +%Y%m%d%H%M)}"
OUT="$ROOT/build"
PROJECT_ONLY=0
[[ "${1:-}" == "--project-only" ]] && PROJECT_ONLY=1

if [[ "$(uname)" != "Darwin" ]]; then
  echo "error: build the app on a Mac." >&2
  exit 1
fi
if ! command -v xcodegen >/dev/null 2>&1; then
  echo "error: XcodeGen is missing. Install it with: brew install xcodegen" >&2
  exit 1
fi
if ! xcodebuild -version >/dev/null 2>&1; then
  echo "error: full Xcode is needed (the Finder extension is an Xcode target)." >&2
  echo "       Install Xcode from the App Store, then: sudo xcode-select -s /Applications/Xcode.app" >&2
  exit 1
fi

# Google OAuth client (Desktop app). See docs/google-setup.md.
if [[ -f "$ROOT/config/google.env" ]]; then
  # shellcheck disable=SC1091
  source "$ROOT/config/google.env"
fi
CLIENT_ID="${SEALDRIVE_GOOGLE_CLIENT_ID:-}"
CLIENT_SECRET="${SEALDRIVE_GOOGLE_CLIENT_SECRET:-}"
if [[ -z "$CLIENT_ID" || "$CLIENT_ID" == REPLACE_ME* ]]; then
  echo "warning: no Google OAuth client set. The app will build, but sign-in shows setup steps." >&2
  echo "         Copy config/google.env.example to config/google.env and fill it in." >&2
  CLIENT_ID="REPLACE_ME.apps.googleusercontent.com"
  CLIENT_SECRET="REPLACE_ME"
fi
for v in "$CLIENT_ID" "$CLIENT_SECRET"; do
  if [[ ! "$v" =~ ^[A-Za-z0-9._-]+$ ]]; then
    echo "error: the Google client ID or secret has unexpected characters." >&2
    exit 1
  fi
done

# Cloudflare R2 OAuth public client (PKCE). See docs/cloudflare-setup.md.
if [[ -f "$ROOT/config/cloudflare.env" ]]; then
  # shellcheck disable=SC1091
  source "$ROOT/config/cloudflare.env"
fi
CLOUDFLARE_APP_ID="${SEALDRIVE_CLOUDFLARE_CLIENT_ID:-}"
CLOUDFLARE_APP_SCOPES="${SEALDRIVE_CLOUDFLARE_SCOPES:-}"
if [[ ! "$CLOUDFLARE_APP_ID" =~ ^[A-Za-z0-9._-]*$ || ! "$CLOUDFLARE_APP_SCOPES" =~ ^[A-Za-z0-9._:[:blank:]-]*$ ]]; then
  echo "error: the Cloudflare OAuth client ID or scopes have unexpected characters." >&2
  exit 1
fi

# Dropbox app key (public, no secret; "App folder" app with PKCE). See docs/dropbox-setup.md.
if [[ -f "$ROOT/config/dropbox.env" ]]; then
  # shellcheck disable=SC1091
  source "$ROOT/config/dropbox.env"
fi
DROPBOX_APP_KEY="${SEALDRIVE_DROPBOX_APP_KEY:-}"
if [[ ! "$DROPBOX_APP_KEY" =~ ^[A-Za-z0-9]*$ ]]; then
  echo "error: the Dropbox app key has unexpected characters." >&2
  exit 1
fi

# Sparkle updates. The public half of the update signing key is committed
# (config/sparkle-public-key); the private half stays in the maintainer's
# login Keychain. Without the key file the build has no updater.
SPARKLE_FEED="https://actuallyopenmount.space/appcast.xml"
SPARKLE_KEY=""
if [[ -f "$ROOT/config/sparkle-public-key" ]]; then
  SPARKLE_KEY="$(tr -d '[:space:]' < "$ROOT/config/sparkle-public-key")"
fi
if [[ ! "$SPARKLE_KEY" =~ ^[A-Za-z0-9+/=]*$ ]]; then
  echo "error: config/sparkle-public-key has unexpected characters." >&2
  exit 1
fi
if [[ -z "$SPARKLE_KEY" ]]; then
  echo "warning: no config/sparkle-public-key, so this build has no updater." >&2
  SPARKLE_FEED=""
fi

echo "==> Making the Xcode project"
GEN="$ROOT/app/Generated"
mkdir -p "$GEN"
sed -e "s|@VERSION@|$VERSION|g" \
    -e "s|@BUILD@|$BUILD_NUMBER|g" \
    -e "s|@CLIENT_ID@|$CLIENT_ID|g" \
    -e "s|@CLIENT_SECRET@|$CLIENT_SECRET|g" \
    -e "s|@CLOUDFLARE_CLIENT_ID@|$CLOUDFLARE_APP_ID|g" \
    -e "s|@CLOUDFLARE_SCOPES@|$CLOUDFLARE_APP_SCOPES|g" \
    -e "s|@DROPBOX_APP_KEY@|$DROPBOX_APP_KEY|g" \
    -e "s|@SPARKLE_FEED@|$SPARKLE_FEED|g" \
    -e "s|@SPARKLE_KEY@|$SPARKLE_KEY|g" \
    "$ROOT/app/Info.plist.in" > "$GEN/Info.plist"
plutil -lint "$GEN/Info.plist" >/dev/null
(cd "$ROOT/app" && xcodegen generate --quiet)
if [[ "$PROJECT_ONLY" == "1" ]]; then
  echo "Made app/Sealdrive.xcodeproj. Build the engine into the app with this script before running it."
  exit 0
fi

rm -rf "$OUT"
mkdir -p "$OUT"
SIGN_IDENTITY="${SIGN_IDENTITY:--}"

echo "==> Building the engine (Go)"
if [[ "${NATIVE:-0}" == "1" ]]; then
  GOARCHES=("$(go env GOARCH)")
  XC_ARCHS="$(uname -m)"
else
  GOARCHES=(arm64 amd64)
  XC_ARCHS="arm64 x86_64"
fi
ENGINES=()
for arch in "${GOARCHES[@]}"; do
  (cd "$ROOT/engine" && CGO_ENABLED=0 GOOS=darwin GOARCH="$arch" \
    go build -trimpath -ldflags "-s -w -X main.version=$VERSION" \
    -o "$OUT/sealdrive-engine-$arch" ./cmd/sealdrive-engine)
  ENGINES+=("$OUT/sealdrive-engine-$arch")
done
lipo -create -output "$OUT/sealdrive-engine" "${ENGINES[@]}"

echo "==> Building the app and Finder extension (Xcode)"
xcodebuild -project "$ROOT/app/Sealdrive.xcodeproj" -scheme Sealdrive -configuration Release \
  -derivedDataPath "$OUT/DerivedData" \
  ARCHS="$XC_ARCHS" ONLY_ACTIVE_ARCH=NO \
  MARKETING_VERSION="$VERSION" CURRENT_PROJECT_VERSION="$BUILD_NUMBER" \
  CODE_SIGN_IDENTITY="$SIGN_IDENTITY" \
  -quiet build

APP="$OUT/Lockling.app"
cp -R "$OUT/DerivedData/Build/Products/Release/Lockling.app" "$APP"
APPEX="$APP/Contents/PlugIns/SealdriveFileProvider.appex"
if [[ ! -d "$APPEX" ]]; then
  echo "error: the Finder extension is missing from the built app." >&2
  exit 1
fi
cp "$OUT/sealdrive-engine" "$APP/Contents/MacOS/sealdrive-engine"
chmod 755 "$APP/Contents/MacOS/"*

echo "==> Making the icon"
ICONSET="$OUT/AppIcon.iconset"
mkdir -p "$ICONSET"
for s in 16 32 128 256 512; do
  sips -z "$s" "$s" "$ROOT/app/Resources/AppIcon.png" --out "$ICONSET/icon_${s}x${s}.png" >/dev/null
  sips -z "$((s * 2))" "$((s * 2))" "$ROOT/app/Resources/AppIcon.png" --out "$ICONSET/icon_${s}x${s}@2x.png" >/dev/null
done
# The Xcode-built app has no Resources folder of its own (no asset
# catalog), and iconutil won't create it, which left the app iconless.
mkdir -p "$APP/Contents/Resources"
iconutil -c icns "$ICONSET" -o "$APP/Contents/Resources/AppIcon.icns"

echo "==> Signing (ad-hoc, not notarized)"
# Inside out: the extension keeps its sandbox entitlements, then the
# engine, then the app itself (adding the engine and icon changed it).
codesign --force --sign "$SIGN_IDENTITY" --entitlements "$GEN/SealdriveFileProvider.entitlements" "$APPEX"
codesign --force --sign "$SIGN_IDENTITY" "$APP/Contents/MacOS/sealdrive-engine"
# Sparkle's helpers, innermost first (Sparkle's guide for custom signing).
SPK="$APP/Contents/Frameworks/Sparkle.framework"
if [[ -d "$SPK" ]]; then
  for x in "$SPK"/Versions/B/XPCServices/*.xpc; do
    codesign --force --sign "$SIGN_IDENTITY" --preserve-metadata=entitlements "$x"
  done
  codesign --force --sign "$SIGN_IDENTITY" "$SPK/Versions/B/Autoupdate"
  codesign --force --sign "$SIGN_IDENTITY" "$SPK/Versions/B/Updater.app"
  codesign --force --sign "$SIGN_IDENTITY" "$SPK"
fi
codesign --force --sign "$SIGN_IDENTITY" --entitlements "$GEN/Sealdrive.entitlements" "$APP"
codesign --verify --deep --strict "$APP"

echo "==> Making the disk image"
STAGE="$OUT/dmg"
mkdir -p "$STAGE"
cp -R "$APP" "$STAGE/"
ln -s /Applications "$STAGE/Applications"
hdiutil create -volname "Lockling" -srcfolder "$STAGE" -ov -format UDZO "$OUT/Lockling.dmg" >/dev/null
rm -rf "$STAGE" "$ICONSET" "$OUT"/sealdrive-engine-* "$OUT/DerivedData"

echo
echo "Done:"
echo "  $APP"
echo "  $OUT/Lockling.dmg"
echo "After installing, turn Lockling on in System Settings > General > Login Items & Extensions > File Providers."
