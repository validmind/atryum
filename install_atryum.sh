#!/usr/bin/env bash
# Install the latest Atryum release binary for this machine.
#
# The binary is checked against the release's SHA256SUMS file before it is
# made executable; a missing checksum or a mismatch aborts the install and
# deletes the download.
#
# Usage:
#   curl -fsSL https://github.com/validmind/atryum/raw/main/install_atryum.sh | bash
#
# Optional environment variables:
#   ATRYUM_INSTALL_DIR  Destination directory (default: current directory)
#   ATRYUM_BINARY_NAME  Installed binary name (default: atryum)
#   ATRYUM_VERSION      Release tag to install (default: latest GitHub release)
#   GITHUB_TOKEN        GitHub token for private repositories or higher API limits

set -euo pipefail

REPO="validmind/atryum"
INSTALL_DIR="${ATRYUM_INSTALL_DIR:-.}"
BINARY_NAME="${ATRYUM_BINARY_NAME:-atryum}"
CHECKSUMS_ASSET="SHA256SUMS"

# Temporary files, removed on exit whatever happens.
TMP_BINARY=""
TMP_CHECKSUMS=""
cleanup() {
  rm -f "$TMP_BINARY" "$TMP_CHECKSUMS"
}
trap cleanup EXIT

die() {
  echo "error: $*" >&2
  exit 1
}

need_cmd() {
  command -v "$1" >/dev/null 2>&1 || die "required command not found: $1"
}

github_curl() {
  local args=(-fsSL)
  if [ -n "${GITHUB_TOKEN:-}" ]; then
    args+=(-H "Authorization: Bearer ${GITHUB_TOKEN}")
  fi
  curl "${args[@]}" "$@"
}

detect_platform() {
  local os arch uname_os uname_arch

  uname_os="$(uname -s)"
  uname_arch="$(uname -m)"

  case "$uname_os" in
    Darwin) os="darwin" ;;
    Linux) os="linux" ;;
    *) die "unsupported operating system: $uname_os (supported: Linux, macOS)" ;;
  esac

  case "$uname_arch" in
    x86_64 | amd64) arch="amd64" ;;
    arm64 | aarch64) arch="arm64" ;;
    *) die "unsupported CPU architecture: $uname_arch (supported: amd64, arm64)" ;;
  esac

  printf '%s-%s' "$os" "$arch"
}

release_json() {
  local tag="${ATRYUM_VERSION:-}"

  if [ -n "$tag" ]; then
    github_curl "https://api.github.com/repos/${REPO}/releases/tags/${tag}"
    return
  fi

  github_curl "https://api.github.com/repos/${REPO}/releases?per_page=1"
}

# Prints the tag, then the binary's browser and API URLs, then the checksum
# file's browser and API URLs (two empty lines if the release has none).
resolve_release_asset() {
  local artifact="$1"
  local payload="$2"

  python3 - "$artifact" "$payload" "$CHECKSUMS_ASSET" <<'PY'
import json
import sys

artifact = sys.argv[1]
payload = sys.argv[2]
checksums = sys.argv[3]
release = json.loads(payload)
if isinstance(release, list):
    if not release:
        raise SystemExit(1)
    release = release[0]

assets = {a.get("name"): a for a in release.get("assets", [])}
binary = assets.get(artifact)
if binary is None:
    raise SystemExit(1)

sums = assets.get(checksums, {})
print(release["tag_name"])
print(binary["browser_download_url"])
print(binary["url"])
print(sums.get("browser_download_url", ""))
print(sums.get("url", ""))
PY
}

download_asset() {
  local browser_url="$1"
  local api_url="$2"
  local tmp="$3"

  if curl -fsSL "$browser_url" -o "$tmp" 2>/dev/null; then
    return 0
  fi

  if [ -n "${GITHUB_TOKEN:-}" ]; then
    curl -fsSL \
      -H "Authorization: Bearer ${GITHUB_TOKEN}" \
      -H "Accept: application/octet-stream" \
      "$api_url" -o "$tmp"
    return 0
  fi

  die "failed to download release asset; set GITHUB_TOKEN if this repository is private"
}

sha256_of() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print $1}'
  elif command -v shasum >/dev/null 2>&1; then
    shasum -a 256 "$1" | awk '{print $1}'
  else
    return 1
  fi
}

# Aborts unless the file's SHA-256 matches the artifact's line in the checksum
# file. On any failure the file is deleted first.
verify_checksum() {
  local file="$1"
  local artifact="$2"
  local checksums="$3"
  local expected actual

  expected="$(awk -v name="$artifact" '{ n = $2; sub(/^\*/, "", n); if (n == name) { print tolower($1); exit } }' "$checksums")"
  if ! printf '%s' "$expected" | grep -Eq '^[0-9a-f]{64}$'; then
    rm -f "$file"
    die "${CHECKSUMS_ASSET} has no SHA-256 for ${artifact}; refusing to install"
  fi

  if ! actual="$(sha256_of "$file")" || [ -z "$actual" ]; then
    rm -f "$file"
    die "could not compute SHA-256 of the download (need sha256sum or shasum)"
  fi

  if [ "$actual" != "$expected" ]; then
    rm -f "$file"
    die "checksum mismatch for ${artifact}: expected ${expected}, got ${actual}; the download was deleted"
  fi
}

main() {
  local platform artifact release tag browser_url api_url sums_browser_url sums_api_url target resolved

  need_cmd curl
  need_cmd chmod
  need_cmd mv
  need_cmd mkdir
  need_cmd python3
  need_cmd awk
  need_cmd grep
  command -v sha256sum >/dev/null 2>&1 || command -v shasum >/dev/null 2>&1 \
    || die "required command not found: sha256sum or shasum"

  platform="$(detect_platform)"
  artifact="atryum-${platform}"

  release="$(release_json)" || die "could not fetch Atryum release metadata"
  resolved="$(resolve_release_asset "$artifact" "$release")" \
    || die "release metadata does not include ${artifact}"

  tag="$(printf '%s\n' "$resolved" | sed -n '1p')"
  browser_url="$(printf '%s\n' "$resolved" | sed -n '2p')"
  api_url="$(printf '%s\n' "$resolved" | sed -n '3p')"
  sums_browser_url="$(printf '%s\n' "$resolved" | sed -n '4p')"
  sums_api_url="$(printf '%s\n' "$resolved" | sed -n '5p')"

  [ -n "$sums_browser_url" ] \
    || die "release ${tag} does not publish ${CHECKSUMS_ASSET}; refusing to install an unverified binary"

  TMP_BINARY="$(mktemp)"
  TMP_CHECKSUMS="$(mktemp)"
  target="${INSTALL_DIR%/}/${BINARY_NAME}"

  mkdir -p "$INSTALL_DIR"

  echo "Installing Atryum ${tag} (${artifact}) to ${target}..."
  download_asset "$sums_browser_url" "$sums_api_url" "$TMP_CHECKSUMS"
  download_asset "$browser_url" "$api_url" "$TMP_BINARY"
  verify_checksum "$TMP_BINARY" "$artifact" "$TMP_CHECKSUMS"
  echo "Verified SHA-256 against ${CHECKSUMS_ASSET}."
  chmod +x "$TMP_BINARY"
  mv "$TMP_BINARY" "$target"
  TMP_BINARY=""

  echo "Installed ${target}"
  echo "Run: ./${BINARY_NAME} setup demo"
}

main "$@"
