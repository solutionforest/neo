#!/bin/sh
# Installs the neo CLI.
#   curl -fsSL https://neo.vxero.dev/neo | sh
#
# Set NEO_INSTALL_DIR to install somewhere other than /usr/local/bin.
set -eu

BASE_URL="${NEO_BASE:-https://neo.vxero.dev}"

fail() {
    echo "Error: $1" >&2
    exit 1
}

# fetch <url> <file>
fetch() {
    if command -v curl > /dev/null 2>&1; then
        curl -fsSL -o "$2" "$1"
    elif command -v wget > /dev/null 2>&1; then
        wget -q -O "$2" "$1"
    else
        fail "curl or wget is required"
    fi
}

sha256() {
    if command -v sha256sum > /dev/null 2>&1; then
        sha256sum "$1" | cut -d ' ' -f 1
    elif command -v shasum > /dev/null 2>&1; then
        shasum -a 256 "$1" | cut -d ' ' -f 1
    else
        fail "sha256sum or shasum is required to verify the download"
    fi
}

# Everything runs from main, called on the last line, so a download of this
# script that is cut off half way runs nothing.
main() {
    # Detect OS
    OS="$(uname -s)"
    case "$OS" in
        Darwin)  OS="darwin" ;;
        Linux)   OS="linux" ;;
        MINGW*|MSYS*|CYGWIN*) OS="windows" ;;
        *) fail "unsupported OS: $OS" ;;
    esac

    # Detect architecture
    ARCH="$(uname -m)"
    case "$ARCH" in
        x86_64|amd64) ARCH="amd64" ;;
        arm64|aarch64) ARCH="arm64" ;;
        i686|i386)
            # 32-bit Git Bash on 64-bit Windows reports i686; check real arch
            if [ "$OS" = "windows" ] && [ "${PROCESSOR_ARCHITECTURE:-}" = "AMD64" ]; then
                ARCH="amd64"
            else
                fail "32-bit systems are not supported"
            fi
            ;;
        *) fail "unsupported architecture: $ARCH" ;;
    esac

    BINARY="neo"
    INSTALL_DIR="${NEO_INSTALL_DIR:-/usr/local/bin}"
    if [ "$OS" = "windows" ]; then
        BINARY="neo.exe"
        INSTALL_DIR="${NEO_INSTALL_DIR:-$HOME/bin}"
    fi

    WORK_DIR="$(mktemp -d)"
    trap 'rm -rf "$WORK_DIR"' EXIT

    # Look up the version once, so the binary and the checksum always match.
    fetch "${BASE_URL}/api/neo/version.json" "$WORK_DIR/version.json" || fail "could not reach $BASE_URL"
    VERSION="$(sed -n 's/.*"version" *: *"\([0-9A-Za-z._-]*\)".*/\1/p' "$WORK_DIR/version.json")"
    EXPECTED="$(sed -n "s/.*\"${OS}-${ARCH}\" *: *\"sha256:\([0-9a-f]*\)\".*/\1/p" "$WORK_DIR/version.json")"
    [ -n "$VERSION" ] || fail "could not read the latest version from $BASE_URL"
    [ -n "$EXPECTED" ] || fail "no checksum published for ${OS}-${ARCH}, so the download can't be verified"

    echo "Downloading neo v$VERSION (${OS}-${ARCH})..."
    fetch "${BASE_URL}/api/download/${OS}/${ARCH}?version=${VERSION}" "$WORK_DIR/$BINARY" || fail "download failed"
    ACTUAL="$(sha256 "$WORK_DIR/$BINARY")"
    [ "$ACTUAL" = "$EXPECTED" ] || fail "checksum mismatch, nothing was installed (expected $EXPECTED, got $ACTUAL)"
    chmod 755 "$WORK_DIR/$BINARY"

    if mkdir -p "$INSTALL_DIR" 2> /dev/null && [ -w "$INSTALL_DIR" ]; then
        mv "$WORK_DIR/$BINARY" "$INSTALL_DIR/$BINARY"
    else
        echo "Installing to $INSTALL_DIR (needs sudo)..."
        sudo mkdir -p "$INSTALL_DIR"
        sudo mv "$WORK_DIR/$BINARY" "$INSTALL_DIR/$BINARY"
    fi

    echo "Installed neo v$VERSION to $INSTALL_DIR/$BINARY"
    case ":$PATH:" in
        *":$INSTALL_DIR:"*) ;;
        *) echo "Add $INSTALL_DIR to your PATH to run it as: neo" ;;
    esac
    echo ""
    echo "Next, set up a server:"
    echo "  neo init root@your-server-ip"
}

main "$@"
