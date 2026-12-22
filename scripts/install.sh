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

spinner() {
    local pid=$1
    local msg="${2:-Working...}"
    local frames=('⠋' '⠙' '⠹' '⠸' '⠼' '⠴' '⠦' '⠧' '⠇' '⠏')   # an array: these are multibyte, so string indexing breaks outside UTF-8 locales
    local count=${#frames[@]}
    local i=0
    local start=$SECONDS

    while kill -0 "$pid" 2>/dev/null; do
        local elapsed=$(( SECONDS - start ))
        local h=$(( elapsed / 3600 ))
        local m=$(( (elapsed % 3600) / 60 ))
        local s=$(( elapsed % 60 ))
        printf "\r${CYAN}%s${RST} %s ${BLUE}[%02d:%02d:%02d elapsed]${RST}" \
            "${frames[$i]}" "$msg" "$h" "$m" "$s"
        i=$(( (i + 1) % count ))
        sleep 0.08
    done

    printf "\r\033[K"
}

SPIN_PID=""; SPIN_TMP=""
spin_abort() {   # Ctrl+C / kill: stop the build and leave nothing behind
    [[ -n "$SPIN_PID" ]] && kill "$SPIN_PID" 2>/dev/null || true
    [[ -n "$SPIN_TMP" ]] && rm -f "$SPIN_TMP"
    printf "\r\033[K"
    exit 130
}

run_spin() {
    local msg="$1"; shift

    if [[ -t 1 ]]; then
        SPIN_TMP=$(mktemp)
        "$@" >"$SPIN_TMP" 2>&1 &
        SPIN_PID=$!
        trap spin_abort INT TERM
        spinner "$SPIN_PID" "$msg"
        local st
        wait "$SPIN_PID" && st=0 || st=$?
        trap - INT TERM
        if (( st != 0 )); then
            tail -n 20 "$SPIN_TMP" >&2
        fi
        rm -f "$SPIN_TMP"; SPIN_PID=""; SPIN_TMP=""
        return $st
    else
        "$@"
    fi
}

BUILD_MODE="desktop"
for arg in "$@"; do
    case "$arg" in
        --browser) BUILD_MODE="browser" ;;
        *) die "Unknown option: $arg (supported: --browser)" ;;
    esac
done

if [[ "$BUILD_MODE" == "desktop" ]]; then
    BINARY="Guanaco"
    DESKTOP_NAME="Guanaco"
    BUILD_TAGS=(-tags desktop)
else
    BINARY="Guanaco-Web"
    DESKTOP_NAME="Guanaco (Web)"
    BUILD_TAGS=()
fi

INSTALL_DIR="$HOME/.local/bin"
DESKTOP_DIR="$HOME/.local/share/applications"
ICON_DIR="$HOME/.local/share/icons/hicolor/256x256/apps"

section "Building & Installing $BINARY ($BUILD_MODE)"

[[ -f go.mod ]] || die "go.mod not found in $(pwd) - run this script from the repository's scripts folder."
command -v go >/dev/null 2>&1 || die "go: command not found in PATH (install Go 1.26 or newer)"

VERSION="$(git describe --tags --always --dirty 2>/dev/null || echo dev)"
VERSION="${VERSION#v}"

# Build to a temp file, then move it into place: replacing the file by rename works even while
# the old binary is running (copying over it fails with "Text file busy"), and the repo stays clean.
STAGED_BIN=""
BUILD_TMP="$(mktemp "${TMPDIR:-/tmp}/${BINARY}.XXXXXX")"
trap 'rm -f "$BUILD_TMP" ${STAGED_BIN:+"$STAGED_BIN"}' EXIT

if run_spin "Compiling $BINARY ($BUILD_MODE, version ${VERSION})" go build -trimpath "${BUILD_TAGS[@]}" -ldflags="-s -w -X main.version=${VERSION}" -o "$BUILD_TMP" ./cmd/guanaco; then
    ok "Successfully compiled ${BINARY}"
else
    die "Compilation failed"
fi

info "Installing binary to $INSTALL_DIR..."
mkdir -p "$INSTALL_DIR"
STAGED_BIN="$(mktemp "$INSTALL_DIR/.${BINARY}.XXXXXX")"
cp "$BUILD_TMP" "$STAGED_BIN"
chmod 755 "$STAGED_BIN"
mv -f "$STAGED_BIN" "$INSTALL_DIR/${BINARY}"
STAGED_BIN=""

ICON_PATH="utilities-terminal"
if [ -f "assets/guanaco.png" ]; then
    info "Installing custom icon..."
    mkdir -p "$ICON_DIR"
    cp "assets/guanaco.png" "$ICON_DIR/${BINARY}.png"
    ICON_PATH="$ICON_DIR/${BINARY}.png"
    gtk-update-icon-cache -f -t "$HOME/.local/share/icons/hicolor" 2>/dev/null || true
fi

info "Configuring desktop shortcut..."
mkdir -p "$DESKTOP_DIR"
cat << EOF > "$DESKTOP_DIR/${BINARY}.desktop"
[Desktop Entry]
Name=$DESKTOP_NAME
Comment=Private chat UI for local and cloud AI models
Exec="$INSTALL_DIR/${BINARY}"
Icon=$ICON_PATH
Terminal=false
Type=Application
Categories=Utility;Network;Chat;
StartupNotify=true
EOF

update-desktop-database "$DESKTOP_DIR" 2>/dev/null || true

section "Setup Complete"
ok "$DESKTOP_NAME is ready and installed in your app menu!"
case ":$PATH:" in
    *":$INSTALL_DIR:"*) ;;
    *) warn "$INSTALL_DIR is not in your PATH; add it to run '$BINARY' from a terminal." ;;
esac