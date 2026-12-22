#!/bin/bash

set -euo pipefail

# Always build from the repository root, wherever this script is run from.
cd "$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd -P)/.."

readonly RED=$'\033[0;31m'
readonly GREEN=$'\033[0;32m'
readonly YELLOW=$'\033[0;33m'
readonly BLUE=$'\033[0;34m'
readonly CYAN=$'\033[0;36m'
readonly RST=$'\033[0m'

warn()    { echo -e "${YELLOW}[WARN]${RST} $1"; }
info()    { echo -e "${BLUE}[INFO]${RST} $1"; }
ok()      { echo -e "${GREEN}[SUCCESS]${RST} $1"; }
err()     { echo -e "${RED}[ERROR]${RST} $1"; }
die()     { err "$1" >&2; exit 1; }

section() {
    echo -e "\n${CYAN}════════════════════════════════════════${RST}"
    echo -e "${CYAN}  $1${RST}"
    echo -e "${CYAN}════════════════════════════════════════${RST}"
}

BINARY="Guanaco-Web"
ICON_LOWER="guanaco"
DIST_DIR="dist"
CACHE_DIR="${XDG_CACHE_HOME:-$HOME/.cache}/guanaco-build"

# Build tools are downloaded at a fixed version and checked against these hashes (the ones GitHub
# lists for the release files). To update, change a version together with its hashes.
readonly APPIMAGETOOL_VERSION="1.9.1"
readonly RUNTIME_VERSION="20251108"

section "Building $BINARY AppImage"

[[ -f go.mod ]] || die "go.mod not found in $(pwd) - run this script from the repository's scripts folder."
command -v go >/dev/null 2>&1 || die "go: command not found in PATH"
command -v sha256sum >/dev/null 2>&1 || die "sha256sum: command not found in PATH"

# Detect target architecture
HOST_ARCH="$(uname -m)"
case "$HOST_ARCH" in
    x86_64|amd64)
        GOARCH="amd64"
        APPIMAGE_ARCH="x86_64"
        APPIMAGETOOL_SHA256="ed4ce84f0d9caff66f50bcca6ff6f35aae54ce8135408b3fa33abfc3cb384eb0"
        RUNTIME_SHA256="2fca8b443c92510f1483a883f60061ad09b46b978b2631c807cd873a47ec260d"
        ;;
    aarch64|arm64)
        GOARCH="arm64"
        APPIMAGE_ARCH="aarch64"
        APPIMAGETOOL_SHA256="f0837e7448a0c1e4e650a93bb3e85802546e60654ef287576f46c71c126a9158"
        RUNTIME_SHA256="00cbdfcf917cc6c0ff6d3347d59e0ca1f7f45a6df1a428a0d6d8a78664d87444"
        ;;
    *)
        die "Unsupported architecture: $HOST_ARCH"
        ;;
esac

VERSION="$(git describe --tags --always --dirty 2>/dev/null || echo dev)"
VERSION="${VERSION#v}"

WORK_DIR="$(mktemp -d "${TMPDIR:-/tmp}/${BINARY}-appimage.XXXXXX")"
FETCH_TMP=""
trap 'rm -rf "$WORK_DIR" ${FETCH_TMP:+"$FETCH_TMP"}' EXIT

sha256_ok() { echo "$2  $1" | sha256sum -c --status - 2>/dev/null; }

# fetch_pinned URL SHA256 FILE: FILE ends up holding exactly the pinned download. A cached copy is
# checked again, and a new one gets its name only once it has passed.
fetch_pinned() {
    local url="$1" sha="$2" file="$3"
    sha256_ok "$file" "$sha" && return
    info "Downloading $(basename "$file")..."
    mkdir -p "$CACHE_DIR"
    FETCH_TMP="$(mktemp "$CACHE_DIR/.download.XXXXXX")"
    if command -v curl >/dev/null 2>&1; then
        curl -fsSL "$url" -o "$FETCH_TMP" || die "Failed to download $url"
    elif command -v wget >/dev/null 2>&1; then
        wget -q "$url" -O "$FETCH_TMP" || die "Failed to download $url"
    else
        die "Neither curl nor wget is installed; install one or put appimagetool in PATH."
    fi
    sha256_ok "$FETCH_TMP" "$sha" || die "Checksum mismatch for $url (expected SHA-256 $sha); not using it."
    mv -f "$FETCH_TMP" "$file"
    FETCH_TMP=""
}

APPDIR="$WORK_DIR/${BINARY}.AppDir"
mkdir -p "$APPDIR/usr/bin"

info "Compiling static Linux binary (${GOARCH}, version ${VERSION})..."
CGO_ENABLED=0 GOOS=linux GOARCH="$GOARCH" go build \
    -trimpath \
    -ldflags="-s -w -X main.version=${VERSION}" \
    -o "$APPDIR/usr/bin/${BINARY}" \
    ./cmd/guanaco || die "Compilation failed"
chmod 755 "$APPDIR/usr/bin/${BINARY}"

# Create AppRun entrypoint
cat << 'EOF' > "$APPDIR/AppRun"
#!/bin/sh
HERE="$(dirname "$(readlink -f "${0}")")"
exec "${HERE}/usr/bin/Guanaco-Web" "$@"
EOF
chmod 755 "$APPDIR/AppRun"

# Create root .desktop entry required by appimagetool
cat << EOF > "$APPDIR/${BINARY}.desktop"
[Desktop Entry]
Name=Guanaco
Comment=Private chat UI for local and cloud AI models
Exec=${BINARY}
Icon=${ICON_LOWER}
Terminal=false
Type=Application
Categories=Utility;Network;Chat;
StartupNotify=true
EOF

# Bundle icon (appimagetool requires the icon referenced in Icon= to exist at AppDir root)
if [[ -f "assets/guanaco.png" ]]; then
    info "Bundling assets/guanaco.png..."
    cp "assets/guanaco.png" "$APPDIR/${ICON_LOWER}.png"
else
    warn "assets/guanaco.png not found — generating a temporary placeholder icon so packaging succeeds."
    # Minimal 1x1 transparent PNG fallback
    printf 'iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAAC0lEQVQI12NgAAIAAAUAAeImBZsAAAAASUVORK5CYII=' | base64 -d > "$APPDIR/${ICON_LOWER}.png"
fi
ln -sf "${ICON_LOWER}.png" "$APPDIR/.DirIcon"

# Locate or download appimagetool
APPIMAGETOOL_BIN=""
TOOL_ARGS=()
if command -v appimagetool >/dev/null 2>&1; then
    APPIMAGETOOL_BIN="$(command -v appimagetool)"
else
    APPIMAGETOOL_BIN="$CACHE_DIR/appimagetool-${APPIMAGETOOL_VERSION}-${APPIMAGE_ARCH}.AppImage"
    fetch_pinned "https://github.com/AppImage/appimagetool/releases/download/${APPIMAGETOOL_VERSION}/appimagetool-${APPIMAGE_ARCH}.AppImage" \
        "$APPIMAGETOOL_SHA256" "$APPIMAGETOOL_BIN"
    chmod 755 "$APPIMAGETOOL_BIN"

    # The runtime becomes the first part of the finished AppImage. Left to itself, appimagetool
    # downloads the newest one without checking it.
    RUNTIME_FILE="$CACHE_DIR/runtime-${RUNTIME_VERSION}-${APPIMAGE_ARCH}"
    fetch_pinned "https://github.com/AppImage/type2-runtime/releases/download/${RUNTIME_VERSION}/runtime-${APPIMAGE_ARCH}" \
        "$RUNTIME_SHA256" "$RUNTIME_FILE"

    # Extract-and-run avoids requiring libfuse2 on newer distros (e.g. Ubuntu 22.04+)
    TOOL_ARGS+=(--appimage-extract-and-run --runtime-file "$RUNTIME_FILE")
fi

mkdir -p "$DIST_DIR"
OUT_FILE="$DIST_DIR/${BINARY}-${VERSION//\//-}-${APPIMAGE_ARCH}.AppImage"   # a tag may contain slashes

info "Packaging AppImage..."
TOOL_LOG="$WORK_DIR/appimagetool.log"
if ! ARCH="$APPIMAGE_ARCH" "$APPIMAGETOOL_BIN" "${TOOL_ARGS[@]}" "$APPDIR" "$OUT_FILE" >"$TOOL_LOG" 2>&1; then
    cat "$TOOL_LOG" >&2
    die "appimagetool failed"
fi

chmod 755 "$OUT_FILE"

section "Build Complete"
ok "Created $OUT_FILE"