#!/usr/bin/env bash
set -e

ICLOUDPD_VERSION="${1:-1.36.2}"
ICLOUDPD_VERSION="${ICLOUDPD_VERSION#v}"  # Strip leading 'v' if present
SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
BIN_DIR="$SCRIPT_DIR"

mkdir -p "$BIN_DIR"

# Detect current version from an existing binary
CURRENT_VERSION=""
for bin in "$BIN_DIR"/icloudpd-*; do
    [[ -x "$bin" ]] || continue
    ver=$("$bin" --version 2>/dev/null | head -1 | grep -oE '[0-9]+\.[0-9]+\.[0-9]+') || continue
    CURRENT_VERSION="$ver"
    break
done
CURRENT_VERSION="${CURRENT_VERSION:-unknown}"

BASE_URL="https://github.com/icloud-photos-downloader/icloud_photos_downloader/releases/download/v${ICLOUDPD_VERSION}"

# Sets ASSET_STATUS and ASSET_SIZE from the headers of the final response, after redirects.
check_asset() {
    local headers
    headers=$(curl -sIL "${BASE_URL}/icloudpd-${ICLOUDPD_VERSION}-$1" | tr -d '\r') || true
    ASSET_STATUS=$(awk '/^HTTP\// { s = $2 } END { print s }' <<< "$headers")
    ASSET_SIZE=$(awk '/^HTTP\// { n = "" } tolower($1) == "content-length:" { n = $2 } END { print n }' <<< "$headers")
}

# Clears UP_TO_DATE if a bundled binary is missing or its size differs from the checked asset.
compare_size() {
    local size
    size=$(wc -c 2>/dev/null < "$BIN_DIR/$1" | tr -d ' ') || true
    if [ -z "$size" ] || [ "$size" != "$ASSET_SIZE" ]; then
        UP_TO_DATE=false
    fi
}

# Only binaries for this platform can report their version, so also compare the size of
# every binary. This repairs an earlier update that stopped partway.
UP_TO_DATE=true
if [ "$CURRENT_VERSION" != "$ICLOUDPD_VERSION" ]; then
    UP_TO_DATE=false
fi

# Check every asset before downloading any, so that a missing one does not leave
# the bundled binaries at mixed versions.
for asset in linux-amd64 linux-arm64 macos-amd64 windows-amd64.exe; do
    check_asset "$asset"
    if [ "$ASSET_STATUS" != "200" ]; then
        echo "Error: icloudpd $ICLOUDPD_VERSION $asset is not available (HTTP ${ASSET_STATUS:-error}). No binaries were changed." >&2
        exit 1
    fi
    compare_size "icloudpd-${asset/macos/darwin}"
done

# Older releases have no macOS arm64 binary. Use the amd64 one in its place, which
# runs via Rosetta 2, so that an arm64 binary from another version is not left behind.
MACOS_ARM64_ASSET="macos-arm64"
check_asset "$MACOS_ARM64_ASSET"
if [ "$ASSET_STATUS" = "404" ]; then
    echo "icloudpd $ICLOUDPD_VERSION has no macOS arm64 binary; using the amd64 one (runs via Rosetta 2)."
    MACOS_ARM64_ASSET="macos-amd64"
    check_asset "$MACOS_ARM64_ASSET"
fi
if [ "$ASSET_STATUS" != "200" ]; then
    echo "Error: could not check for the macOS arm64 binary (HTTP ${ASSET_STATUS:-error}). No binaries were changed." >&2
    exit 1
fi
compare_size "icloudpd-darwin-arm64"

if [ "$UP_TO_DATE" = true ]; then
    echo "Already at icloudpd $ICLOUDPD_VERSION — nothing to do."
    exit 0
fi
if [ "$CURRENT_VERSION" = "$ICLOUDPD_VERSION" ]; then
    echo "Some bundled binaries do not match icloudpd $ICLOUDPD_VERSION; downloading all of them again."
fi

echo "=== icloudpd Update: $CURRENT_VERSION -> $ICLOUDPD_VERSION ==="
echo ""
echo "Release: https://github.com/icloud-photos-downloader/icloud_photos_downloader/releases/tag/v${ICLOUDPD_VERSION}"
echo ""
bash "$SCRIPT_DIR/../show-github-release-notes.sh" "icloud-photos-downloader/icloud_photos_downloader" "v${ICLOUDPD_VERSION}"
echo ""

WORK_DIR=$(mktemp -d)
trap 'rm -rf "$WORK_DIR"' EXIT

download_icloudpd() {
    local upstream_name="$1"
    local binary_name="$2"

    echo "Downloading icloudpd $ICLOUDPD_VERSION ($upstream_name)..."
    curl -sfL "${BASE_URL}/icloudpd-${ICLOUDPD_VERSION}-${upstream_name}" -o "$BIN_DIR/$binary_name"
    chmod +x "$BIN_DIR/$binary_name"
    echo "  -> $binary_name"
}

# Upstream uses "macos" not "darwin"
download_icloudpd "linux-amd64"     "icloudpd-linux-amd64"
download_icloudpd "linux-arm64"     "icloudpd-linux-arm64"
download_icloudpd "macos-amd64"     "icloudpd-darwin-amd64"
download_icloudpd "$MACOS_ARM64_ASSET" "icloudpd-darwin-arm64"

# Windows binary has .exe suffix upstream
echo "Downloading icloudpd $ICLOUDPD_VERSION (windows-amd64)..."
curl -sfL "${BASE_URL}/icloudpd-${ICLOUDPD_VERSION}-windows-amd64.exe" -o "$BIN_DIR/icloudpd-windows-amd64.exe"
echo "  -> icloudpd-windows-amd64.exe"

echo ""
echo "icloudpd $ICLOUDPD_VERSION downloaded."
echo "Files in $BIN_DIR:"
ls -lh "$BIN_DIR"/icloudpd-*
