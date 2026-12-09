#!/usr/bin/env bash
# Builds a static iperf3 for the Monitor V2 offline package (E-R01).
#
#   tools/v2/build-iperf3.sh --arch amd64|arm64 --out FILE [--cache DIR]
#
# The upstream source tarball and the Zig toolchain are pinned by version and
# SHA-256 in deploy/v2/components.env and are additionally compared with the
# checksums upstream publishes. The build is a static musl binary without
# OpenSSL/SCTP (Monitor runs plain client tests to vetted addresses), built in
# a fixed path with file prefixes mapped, so it is reproducible.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source-path=SCRIPTDIR
# shellcheck source=../../deploy/v2/components.env
source "${ROOT}/deploy/v2/components.env"

ARCH=""
OUT=""
CACHE="${TMPDIR:-/tmp}/monitor-v2-components-cache"
while [ $# -gt 0 ]; do
  case "$1" in
    --arch) ARCH="${2:?}"; shift 2 ;;
    --out) OUT="${2:?}"; shift 2 ;;
    --cache) CACHE="${2:?}"; shift 2 ;;
    *) printf 'unknown option: %s\n' "$1" >&2; exit 2 ;;
  esac
done
case "$ARCH" in
  amd64) TARGET=x86_64-linux-musl ;;
  arm64) TARGET=aarch64-linux-musl ;;
  *) printf -- '--arch must be amd64 or arm64\n' >&2; exit 2 ;;
esac
[ -n "$OUT" ] || { printf -- '--out is required\n' >&2; exit 2; }

fetch() {
  local url sha dest tmp
  url="$1"
  sha="$2"
  dest="$3"
  mkdir -p "$(dirname "$dest")"
  if [ -f "$dest" ] && printf '%s  %s\n' "$sha" "$dest" | sha256sum -c - >/dev/null 2>&1; then
    return 0
  fi
  tmp="${dest}.tmp.$$"
  curl -fsSL --retry 3 --retry-delay 2 -o "$tmp" "$url"
  if ! printf '%s  %s\n' "$sha" "$tmp" | sha256sum -c - >/dev/null 2>&1; then
    printf 'SHA-256 mismatch for %s: pinned %s, got %s\n' "$url" "$sha" "$(sha256sum "$tmp" | cut -d' ' -f1)" >&2
    rm -f -- "$tmp"
    exit 1
  fi
  mv -f -- "$tmp" "$dest"
}

# upstream_matches FILE URL-OF-PUBLISHED-CHECKSUM: the pinned digest must also
# be the one upstream publishes (iperf: .sha256 file; Zig: index.json).
check_upstream_iperf() {
  local published
  published="$(curl -fsSL --retry 3 "${IPERF3_URL}.sha256" | awk '{print $1}')"
  [ "$published" = "$IPERF3_SHA256" ] || { printf 'iperf3 pin %s differs from upstream %s\n' "$IPERF3_SHA256" "$published" >&2; exit 1; }
}

check_upstream_zig() {
  local published
  published="$(curl -fsSL --retry 3 https://ziglang.org/download/index.json |
    python3 -c 'import json,sys; print(json.load(sys.stdin)[sys.argv[1]]["x86_64-linux"]["shasum"])' "$ZIG_VERSION")"
  [ "$published" = "$ZIG_SHA256" ] || { printf 'zig pin %s differs from upstream %s\n' "$ZIG_SHA256" "$published" >&2; exit 1; }
}

[ "$(uname -m)" = "x86_64" ] || { printf 'the build host must be x86_64 (pinned Zig toolchain)\n' >&2; exit 1; }
src_tgz="${CACHE}/iperf-${IPERF3_VERSION}.tar.gz"
zig_txz="${CACHE}/zig-linux-x86_64-${ZIG_VERSION}.tar.xz"
if [ ! -f "$src_tgz" ]; then check_upstream_iperf; fi
if [ ! -f "$zig_txz" ]; then check_upstream_zig; fi
fetch "$IPERF3_URL" "$IPERF3_SHA256" "$src_tgz"
fetch "$ZIG_URL" "$ZIG_SHA256" "$zig_txz"

# A fixed build path keeps the binary byte-identical between builds.
work="/tmp/monitor-v2-iperf3-build-${ARCH}"
rm -rf -- "$work"
mkdir -p "$work"
tar -xJf "$zig_txz" -C "$work"
tar -xzf "$src_tgz" -C "$work"
zig="${work}/zig-linux-x86_64-${ZIG_VERSION}/zig"
src="${work}/iperf-${IPERF3_VERSION}"
export ZIG_GLOBAL_CACHE_DIR="${work}/zig-cache" ZIG_LOCAL_CACHE_DIR="${work}/zig-cache"
(
  cd "$src"
  CC="${zig} cc -target ${TARGET}" AR="${zig} ar" RANLIB="${zig} ranlib" \
    CFLAGS="-O2 -ffile-prefix-map=${src}=. -ffile-prefix-map=${work}=." LDFLAGS="-static" \
    ./configure --host="${TARGET}" --disable-shared --enable-static --without-openssl --without-sctp --disable-profiling >/dev/null
  make -j"$(nproc)" -C src iperf3 >/dev/null
)
install -D -m 0755 "${src}/src/iperf3" "$OUT"
rm -rf -- "$work"
printf 'built %s (%s, iperf %s, zig %s)\n' "$OUT" "$TARGET" "$IPERF3_VERSION" "$ZIG_VERSION"
