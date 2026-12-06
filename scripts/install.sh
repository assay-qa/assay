#!/usr/bin/env sh
set -eu

REPO="assay-qa/assay"
VERSION="${ASSAY_VERSION:-latest}"
INSTALL_DIR="${ASSAY_INSTALL_DIR:-}"
FROM_DIR=""

usage() {
  cat <<'EOF'
Install the Assay CLI static binary.

Usage:
  install.sh [--version <tag>] [--install-dir <dir>] [--from-dir <dir>]

Options:
  --version <tag>       Release tag to install (e.g. v0.1.0 or latest). Default: latest
  --install-dir <dir>   Target bin directory. Default: /usr/local/bin (if writable) or ~/.local/bin
  --from-dir <dir>      Install from a local GoReleaser dist directory (offline/smoke verification)
  -h, --help            Show this help message
EOF
}

while [ "$#" -gt 0 ]; do
  case "$1" in
    --version)
      [ "$#" -ge 2 ] || { echo "error: --version requires an argument" >&2; exit 2; }
      VERSION="$2"
      shift 2
      ;;
    --install-dir)
      [ "$#" -ge 2 ] || { echo "error: --install-dir requires an argument" >&2; exit 2; }
      INSTALL_DIR="$2"
      shift 2
      ;;
    --from-dir)
      [ "$#" -ge 2 ] || { echo "error: --from-dir requires an argument" >&2; exit 2; }
      FROM_DIR="$2"
      shift 2
      ;;
    -h|--help)
      usage
      exit 0
      ;;
    *)
      echo "error: unknown argument: $1" >&2
      usage >&2
      exit 2
      ;;
  esac
done

detect_os() {
  raw_os="$(uname -s)"
  case "$raw_os" in
    Darwin) echo "macos" ;;
    Linux)  echo "linux" ;;
    *)
      echo "error: unsupported OS: $raw_os (supported: Darwin, Linux)" >&2
      exit 1
      ;;
  esac
}

detect_arch() {
  raw_arch="$(uname -m)"
  case "$raw_arch" in
    x86_64|amd64) echo "amd64" ;;
    arm64|aarch64) echo "arm64" ;;
    *)
      echo "error: unsupported architecture: $raw_arch (supported: amd64, arm64)" >&2
      exit 1
      ;;
  esac
}

verify_sha256() {
  archive_path="$1"
  checksums_path="$2"
  archive_name="$(basename "$archive_path")"

  expected="$(awk -v name="$archive_name" '$2 == name || $2 == ("./" name) { print $1; exit }' "$checksums_path")"
  if [ -z "$expected" ]; then
    echo "error: checksum for $archive_name not found in $checksums_path" >&2
    exit 1
  fi

  if command -v sha256sum >/dev/null 2>&1; then
    actual="$(sha256sum "$archive_path" | awk '{print $1}')"
  elif command -v shasum >/dev/null 2>&1; then
    actual="$(shasum -a 256 "$archive_path" | awk '{print $1}')"
  else
    echo "error: neither sha256sum nor shasum is installed" >&2
    exit 1
  fi

  if [ "$actual" != "$expected" ]; then
    echo "error: checksum mismatch for $archive_name (expected $expected, got $actual)" >&2
    exit 1
  fi
}

OS="$(detect_os)"
ARCH="$(detect_arch)"

if [ -z "$INSTALL_DIR" ]; then
  if [ -d "/usr/local/bin" ] && [ -w "/usr/local/bin" ]; then
    INSTALL_DIR="/usr/local/bin"
  else
    INSTALL_DIR="${HOME}/.local/bin"
  fi
fi

TMP_DIR="$(mktemp -d)"
cleanup() {
  rm -rf "$TMP_DIR"
}
trap cleanup EXIT INT TERM

if [ -n "$FROM_DIR" ]; then
  [ -d "$FROM_DIR" ] || { echo "error: --from-dir does not exist: $FROM_DIR" >&2; exit 1; }
  CHECKSUMS_FILE="${FROM_DIR}/checksums.txt"
  [ -f "$CHECKSUMS_FILE" ] || { echo "error: missing checksums.txt in $FROM_DIR" >&2; exit 1; }

  ARCHIVE_FILE=""
  for candidate in "${FROM_DIR}"/assay_*_"${OS}"_"${ARCH}".tar.gz; do
    if [ -f "$candidate" ]; then
      ARCHIVE_FILE="$candidate"
      break
    fi
  done
  [ -n "$ARCHIVE_FILE" ] || {
    echo "error: no archive matching assay_*_${OS}_${ARCH}.tar.gz in $FROM_DIR" >&2
    exit 1
  }
else
  command -v curl >/dev/null 2>&1 || { echo "error: curl is required" >&2; exit 1; }

  if [ "$VERSION" = "latest" ]; then
    RELEASE_JSON="$(curl -fsSL "https://api.github.com/repos/${REPO}/releases/latest")"
    VERSION="$(printf '%s' "$RELEASE_JSON" | sed -n 's/.*"tag_name"[[:space:]]*:[[:space:]]*"\([^"]*\)".*/\1/p' | head -n 1)"
    [ -n "$VERSION" ] || {
      echo "error: failed to resolve latest release tag from GitHub API" >&2
      exit 1
    }
  fi

  VERSION_NO_V="${VERSION#v}"
  ARCHIVE_NAME="assay_${VERSION_NO_V}_${OS}_${ARCH}.tar.gz"
  BASE_URL="https://github.com/${REPO}/releases/download/${VERSION}"

  ARCHIVE_FILE="${TMP_DIR}/${ARCHIVE_NAME}"
  CHECKSUMS_FILE="${TMP_DIR}/checksums.txt"

  echo "Downloading ${BASE_URL}/${ARCHIVE_NAME}..."
  curl -fsSL -o "$ARCHIVE_FILE" "${BASE_URL}/${ARCHIVE_NAME}"
  curl -fsSL -o "$CHECKSUMS_FILE" "${BASE_URL}/checksums.txt"
fi

verify_sha256 "$ARCHIVE_FILE" "$CHECKSUMS_FILE"
echo "Verified SHA-256 checksum for $(basename "$ARCHIVE_FILE")."

EXTRACT_DIR="${TMP_DIR}/extract"
mkdir -p "$EXTRACT_DIR" "$INSTALL_DIR"
tar -xzf "$ARCHIVE_FILE" -C "$EXTRACT_DIR"

[ -f "${EXTRACT_DIR}/assay" ] || {
  echo "error: assay binary not found inside $(basename "$ARCHIVE_FILE")" >&2
  exit 1
}

cp "${EXTRACT_DIR}/assay" "${INSTALL_DIR}/assay"
chmod 755 "${INSTALL_DIR}/assay"

echo "Installed $("${INSTALL_DIR}/assay" version) to ${INSTALL_DIR}/assay"
case ":${PATH}:" in
  *":${INSTALL_DIR}:"*) ;;
  *)
    echo "Note: add ${INSTALL_DIR} to your PATH to invoke 'assay' directly."
    ;;
esac
