#!/usr/bin/env bash
# Tests for install_atryum.sh's checksum verification.
#
# Runs the real installer against a fake `curl` that serves a fake release
# from local fixtures, so nothing touches the network. Each case checks the
# exit status, whether a binary was installed, and that no download is left
# behind in TMPDIR.
#
# Usage: scripts/test_install_atryum.sh

set -uo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
INSTALLER="$ROOT/install_atryum.sh"
BASH_BIN="$(command -v bash)"

case "$(uname -s)" in
  Darwin) os="darwin" ;;
  Linux) os="linux" ;;
  *) echo "unsupported OS for this test: $(uname -s)" >&2; exit 1 ;;
esac
case "$(uname -m)" in
  x86_64 | amd64) arch="amd64" ;;
  arm64 | aarch64) arch="arm64" ;;
  *) echo "unsupported arch for this test: $(uname -m)" >&2; exit 1 ;;
esac
ARTIFACT="atryum-${os}-${arch}"

WORK="$(mktemp -d)"
trap 'rm -rf "$WORK"' EXIT

pass=0
fail=0

hash_of() {
  if command -v sha256sum >/dev/null 2>&1; then
    sha256sum "$1" | awk '{print $1}'
  else
    shasum -a 256 "$1" | awk '{print $1}'
  fi
}

# Fake curl: finds the URL and an optional -o target in its arguments and
# serves $FIXTURES/<URL with non-alphanumerics replaced by _>, or fails like
# `curl -f` on a 404 when the fixture is missing.
write_fake_curl() {
  local dir="$1"
  mkdir -p "$dir"
  cat >"$dir/curl" <<'SH'
#!/usr/bin/env bash
url="" out=""
while [ $# -gt 0 ]; do
  case "$1" in
    -o) out="$2"; shift 2 ;;
    -H) shift 2 ;;
    http://* | https://*) url="$1"; shift ;;
    *) shift ;;
  esac
done
key="$(printf '%s' "$url" | tr -c 'A-Za-z0-9' '_')"
src="$FIXTURES/$key"
[ -f "$src" ] || exit 22
if [ -n "$out" ]; then cp "$src" "$out"; else cat "$src"; fi
SH
  chmod +x "$dir/curl"
}

fixture() {
  local url="$1"
  printf '%s' "$url" | tr -c 'A-Za-z0-9' '_'
}

# new_case <name> <with_checksums: yes|no>
# Sets up $CASE with a fake release containing the binary and, optionally, a
# SHA256SUMS asset. The caller writes $CASE/fixtures/<sums fixture>.
new_case() {
  CASE="$WORK/$1"
  mkdir -p "$CASE/fixtures" "$CASE/bin" "$CASE/tmp" "$CASE/install"
  write_fake_curl "$CASE/bin"

  BIN_URL="https://downloads.example.test/v9.9.9/${ARTIFACT}"
  SUMS_URL="https://downloads.example.test/v9.9.9/SHA256SUMS"
  printf '#!/bin/sh\necho fake atryum\n' >"$CASE/fixtures/$(fixture "$BIN_URL")"
  BIN_FIXTURE="$CASE/fixtures/$(fixture "$BIN_URL")"
  SUMS_FIXTURE="$CASE/fixtures/$(fixture "$SUMS_URL")"

  local sums_asset=""
  if [ "$2" = "yes" ]; then
    sums_asset=$(printf ',{"name":"SHA256SUMS","browser_download_url":"%s","url":"https://api.example.test/assets/2"}' "$SUMS_URL")
  fi
  printf '[{"tag_name":"v9.9.9","assets":[{"name":"%s","browser_download_url":"%s","url":"https://api.example.test/assets/1"}%s]}]' \
    "$ARTIFACT" "$BIN_URL" "$sums_asset" \
    >"$CASE/fixtures/$(fixture "https://api.github.com/repos/validmind/atryum/releases?per_page=1")"
}

# run_installer [path]: runs the installer with the fake curl first on PATH
# (or with exactly the given PATH), output in $CASE/out.
run_installer() {
  local path="${1:-$CASE/bin:$PATH}"
  (
    cd "$CASE" &&
      env -u GITHUB_TOKEN -u ATRYUM_VERSION \
        PATH="$path" FIXTURES="$CASE/fixtures" TMPDIR="$CASE/tmp" \
        ATRYUM_INSTALL_DIR="$CASE/install" \
        "$BASH_BIN" "$INSTALLER"
  ) >"$CASE/out" 2>&1
  STATUS=$?
}

check() {
  local name="$1"
  shift
  if "$@"; then
    pass=$((pass + 1))
    echo "  ok   $name"
  else
    fail=$((fail + 1))
    echo "  FAIL $name"
    sed 's/^/       | /' "$CASE/out"
  fi
}

installed() { [ -x "$CASE/install/atryum" ] && cmp -s "$CASE/install/atryum" "$BIN_FIXTURE"; }
not_installed() { [ ! -e "$CASE/install/atryum" ]; }
tmp_empty() { [ -z "$(ls -A "$CASE/tmp")" ]; }
exit_ok() { [ "$STATUS" -eq 0 ]; }
exit_fail() { [ "$STATUS" -ne 0 ]; }
output_has() { grep -q -- "$1" "$CASE/out"; }

echo "match: checksum matches, binary installed"
new_case match yes
printf '%s  %s\nffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff  atryum-other\n' \
  "$(hash_of "$BIN_FIXTURE")" "$ARTIFACT" >"$SUMS_FIXTURE"
run_installer
check "exits 0" exit_ok
check "binary installed and executable" installed
check "says it verified" output_has "Verified SHA-256"
check "no temp files left" tmp_empty

echo "match with shasum only (macOS path, no sha256sum on PATH)"
new_case match_shasum yes
printf '%s *%s\n' "$(hash_of "$BIN_FIXTURE")" "$ARTIFACT" >"$SUMS_FIXTURE"
# A PATH with the installer's tools but no sha256sum.
mkdir -p "$CASE/onlyshasum"
for tool in bash uname python3 sed mktemp mkdir chmod mv rm awk grep shasum cp cat tr env; do
  src="$(command -v "$tool" || true)"
  [ -n "$src" ] && ln -s "$src" "$CASE/onlyshasum/$tool"
done
if [ -e "$CASE/onlyshasum/shasum" ] && [ -e "$CASE/onlyshasum/python3" ]; then
  run_installer "$CASE/bin:$CASE/onlyshasum"
  check "exits 0" exit_ok
  check "binary installed and executable" installed
  check "no temp files left" tmp_empty
else
  echo "  skip shasum or python3 not available"
fi

echo "mismatch: checksum differs, install aborted and download deleted"
new_case mismatch yes
printf '0000000000000000000000000000000000000000000000000000000000000000  %s\n' "$ARTIFACT" >"$SUMS_FIXTURE"
run_installer
check "exits non-zero" exit_fail
check "nothing installed" not_installed
check "says checksum mismatch" output_has "checksum mismatch"
check "download deleted" tmp_empty

echo "missing: release has no SHA256SUMS, install aborted"
new_case missing no
run_installer
check "exits non-zero" exit_fail
check "nothing installed" not_installed
check "says SHA256SUMS is missing" output_has "does not publish SHA256SUMS"
check "no temp files left" tmp_empty

echo "missing entry: SHA256SUMS has no line for this platform, install aborted"
new_case missing_entry yes
printf 'ffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffffff  atryum-other\n' >"$SUMS_FIXTURE"
run_installer
check "exits non-zero" exit_fail
check "nothing installed" not_installed
check "says no SHA-256 for the binary" output_has "has no SHA-256 for ${ARTIFACT}"
check "download deleted" tmp_empty

echo "unreachable: SHA256SUMS listed but cannot be downloaded, install aborted"
new_case unreachable yes
# No SUMS fixture written: the fake curl returns 22 for it.
run_installer
check "exits non-zero" exit_fail
check "nothing installed" not_installed
check "no temp files left" tmp_empty

echo
echo "$pass passed, $fail failed"
[ "$fail" -eq 0 ]
