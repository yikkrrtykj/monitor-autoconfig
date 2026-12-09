#!/usr/bin/env bash
# Monitor V2 offline release packages (V2.0-E E-R01 / E-R06).
#
#   tools/v2/build-release.sh --version 2.0.0-rc.1 [--out DIR] [--arch "amd64 arm64"] [--skip-web]
#                             [--components-cache DIR] [--no-components]
#
# Produces, per architecture, monitor-v2-<version>-linux-<arch>.tar.gz with
#   bin/monitor             static (CGO_ENABLED=0), frontend embedded
#   bin/v2soak              stability acceptance tool
#   bin/prometheus          pinned Standalone Prometheus (unless --no-components)
#   bin/promtool            pinned Standalone promtool (unless --no-components)
#   bin/blackbox_exporter   pinned Standalone Blackbox Exporter (unless --no-components)
#   bin/snmp_exporter       pinned Standalone SNMP Exporter (unless --no-components)
#   bin/iperf3              static iperf3 built from pinned source (unless --no-components)
#   deploy/                 install, upgrade, rollback, uninstall, scrape profile, systemd units,
#                           Standalone configs + bundled upstream snmp-upstream.yml
#   docs/                   bilingual install and operations manuals, release notes (docs/RELEASE)
#   SHA256SUMS              of every file in the package (checked by install.sh)
# and an outer SHA256SUMS-<version> over the archives.

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
# shellcheck source-path=SCRIPTDIR
# shellcheck source=../../deploy/v2/components.env
source "${ROOT}/deploy/v2/components.env"

VERSION=""
OUT="${TMPDIR:-/tmp}/monitor-v2-release"
ARCHES="amd64 arm64"
SKIP_WEB=0
BUNDLE_COMPONENTS=1
COMPONENTS_CACHE="${TMPDIR:-/tmp}/monitor-v2-components-cache"

while [ $# -gt 0 ]; do
  case "$1" in
    --version)
      VERSION="${2:?--version requires a value}"
      shift 2
      ;;
    --out)
      OUT="${2:?--out requires a value}"
      shift 2
      ;;
    --arch)
      ARCHES="${2:?--arch requires a value}"
      shift 2
      ;;
    --skip-web)
      SKIP_WEB=1
      shift
      ;;
    --components-cache)
      COMPONENTS_CACHE="${2:?--components-cache requires a value}"
      shift 2
      ;;
    --no-components)
      BUNDLE_COMPONENTS=0
      shift
      ;;
    *)
      printf 'unknown option: %s\n' "$1" >&2
      exit 2
      ;;
  esac
done

case "$VERSION" in
  ''|*/*|*' '*|.*)
    printf -- '--version is required (no spaces or slashes)\n' >&2
    exit 2
    ;;
esac

if [ -z "${SOURCE_DATE_EPOCH:-}" ]; then
  SOURCE_DATE_EPOCH="$(git -C "$ROOT" log -1 --format=%ct)"
fi
export SOURCE_DATE_EPOCH TZ=UTC LC_ALL=C
COMMIT="$(git -C "$ROOT" rev-parse HEAD)"
TREE_SHA="$(git -C "$ROOT" rev-parse 'HEAD^{tree}')"
SCHEMA_VERSION="$(find "${ROOT}/internal/storage/migrations" -maxdepth 1 -type f -name '*.sql' | wc -l | tr -d '[:space:]')"

expand_template() {
  local tmpl ver arch out
  tmpl="$1"
  ver="$2"
  arch="$3"
  out="${tmpl//__VERSION__/$ver}"
  out="${out//__ARCH__/$arch}"
  printf '%s\n' "$out"
}

fetch_component() {
  local url sha dest tmp
  url="$1"
  sha="$2"
  dest="$3"
  mkdir -p "$(dirname "$dest")"
  if [ -f "$dest" ]; then
    if printf '%s  %s\n' "$sha" "$dest" | sha256sum -c - >/dev/null 2>&1; then
      return 0
    fi
    rm -f -- "$dest"
  fi
  command -v curl >/dev/null 2>&1 || { printf 'curl is required to download %s\n' "$url" >&2; exit 1; }
  tmp="${dest}.tmp.$$"
  curl -fsSL --retry 3 --retry-delay 2 -o "$tmp" "$url"
  if ! printf '%s  %s\n' "$sha" "$tmp" | sha256sum -c - >/dev/null 2>&1; then
    rm -f -- "$tmp"
    printf 'SHA-256 verification failed for %s\n' "$url" >&2
    exit 1
  fi
  mv -f -- "$tmp" "$dest"
}

bundle_components() {
  local arch pkg cache_dir prom_url bb_url snmp_url prom_sha bb_sha snmp_sha
  local prom_tgz bb_tgz snmp_tgz work
  arch="$1"
  pkg="$2"
  cache_dir="${COMPONENTS_CACHE}/${arch}"

  prom_url="$(expand_template "$PROMETHEUS_URL_TEMPLATE" "$PROMETHEUS_VERSION" "$arch")"
  bb_url="$(expand_template "$BLACKBOX_EXPORTER_URL_TEMPLATE" "$BLACKBOX_EXPORTER_VERSION" "$arch")"
  snmp_url="$(expand_template "$SNMP_EXPORTER_URL_TEMPLATE" "$SNMP_EXPORTER_VERSION" "$arch")"

  case "$arch" in
    amd64)
      prom_sha="$PROMETHEUS_SHA256_AMD64"
      bb_sha="$BLACKBOX_EXPORTER_SHA256_AMD64"
      snmp_sha="$SNMP_EXPORTER_SHA256_AMD64"
      ;;
    arm64)
      prom_sha="$PROMETHEUS_SHA256_ARM64"
      bb_sha="$BLACKBOX_EXPORTER_SHA256_ARM64"
      snmp_sha="$SNMP_EXPORTER_SHA256_ARM64"
      ;;
    *)
      printf 'unsupported arch for bundled components: %s (expected amd64 or arm64)\n' "$arch" >&2
      exit 1
      ;;
  esac

  prom_tgz="${cache_dir}/prometheus-${PROMETHEUS_VERSION}.linux-${arch}.tar.gz"
  bb_tgz="${cache_dir}/blackbox_exporter-${BLACKBOX_EXPORTER_VERSION}.linux-${arch}.tar.gz"
  snmp_tgz="${cache_dir}/snmp_exporter-${SNMP_EXPORTER_VERSION}.linux-${arch}.tar.gz"

  fetch_component "$prom_url" "$prom_sha" "$prom_tgz"
  fetch_component "$bb_url" "$bb_sha" "$bb_tgz"
  fetch_component "$snmp_url" "$snmp_sha" "$snmp_tgz"

  work="$(mktemp -d)"
  tar -xzf "$prom_tgz" -C "$work"
  tar -xzf "$bb_tgz" -C "$work"
  tar -xzf "$snmp_tgz" -C "$work"

  install -m 0755 \
    "${work}/prometheus-${PROMETHEUS_VERSION}.linux-${arch}/prometheus" \
    "${work}/prometheus-${PROMETHEUS_VERSION}.linux-${arch}/promtool" \
    "${pkg}/bin/"
  install -m 0755 \
    "${work}/blackbox_exporter-${BLACKBOX_EXPORTER_VERSION}.linux-${arch}/blackbox_exporter" \
    "${pkg}/bin/"
  install -m 0755 \
    "${work}/snmp_exporter-${SNMP_EXPORTER_VERSION}.linux-${arch}/snmp_exporter" \
    "${pkg}/bin/"
  install -m 0644 \
    "${work}/snmp_exporter-${SNMP_EXPORTER_VERSION}.linux-${arch}/snmp.yml" \
    "${pkg}/deploy/standalone/snmp-upstream.yml"
  rm -rf -- "$work"
  "${ROOT}/tools/v2/build-iperf3.sh" --arch "$arch" --out "${pkg}/bin/iperf3" --cache "$COMPONENTS_CACHE"
}

write_release_metadata() {
  local pkg arch prom_url bb_url snmp_url prom_sha bb_sha snmp_sha
  pkg="$1"
  arch="$2"

  prom_url="$(expand_template "$PROMETHEUS_URL_TEMPLATE" "$PROMETHEUS_VERSION" "$arch")"
  bb_url="$(expand_template "$BLACKBOX_EXPORTER_URL_TEMPLATE" "$BLACKBOX_EXPORTER_VERSION" "$arch")"
  snmp_url="$(expand_template "$SNMP_EXPORTER_URL_TEMPLATE" "$SNMP_EXPORTER_VERSION" "$arch")"

  case "$arch" in
    amd64)
      prom_sha="$PROMETHEUS_SHA256_AMD64"
      bb_sha="$BLACKBOX_EXPORTER_SHA256_AMD64"
      snmp_sha="$SNMP_EXPORTER_SHA256_AMD64"
      ;;
    arm64)
      prom_sha="$PROMETHEUS_SHA256_ARM64"
      bb_sha="$BLACKBOX_EXPORTER_SHA256_ARM64"
      snmp_sha="$SNMP_EXPORTER_SHA256_ARM64"
      ;;
    *)
      prom_sha="n/a"
      bb_sha="n/a"
      snmp_sha="n/a"
      ;;
  esac

  {
    printf 'version=%s\n' "$VERSION"
    printf 'commit=%s\n' "$COMMIT"
    printf 'tree=%s\n' "$TREE_SHA"
    printf 'arch=%s\n' "$arch"
    printf 'schema_version=%s\n' "$SCHEMA_VERSION"
    printf 'source_date_epoch=%s\n' "$SOURCE_DATE_EPOCH"
    if [ "$BUNDLE_COMPONENTS" = "1" ]; then
      printf 'bundled_components=true\n'
      printf 'prometheus_version=%s\n' "$PROMETHEUS_VERSION"
      printf 'prometheus_url=%s\n' "$prom_url"
      printf 'prometheus_sha256=%s\n' "$prom_sha"
      printf 'blackbox_exporter_version=%s\n' "$BLACKBOX_EXPORTER_VERSION"
      printf 'blackbox_exporter_url=%s\n' "$bb_url"
      printf 'blackbox_exporter_sha256=%s\n' "$bb_sha"
      printf 'snmp_exporter_version=%s\n' "$SNMP_EXPORTER_VERSION"
      printf 'snmp_exporter_url=%s\n' "$snmp_url"
      printf 'snmp_exporter_sha256=%s\n' "$snmp_sha"
      printf 'iperf3_version=%s\n' "$IPERF3_VERSION"
      printf 'iperf3_source_url=%s\n' "$IPERF3_URL"
      printf 'iperf3_source_sha256=%s\n' "$IPERF3_SHA256"
      printf 'iperf3_toolchain=zig-%s (%s)\n' "$ZIG_VERSION" "$ZIG_SHA256"
      printf 'iperf3_binary_sha256=%s\n' "$(sha256sum "${pkg}/bin/iperf3" | cut -d' ' -f1)"
    else
      printf 'bundled_components=false\n'
    fi
  } >"${pkg}/docs/RELEASE"
}

if [ "$SKIP_WEB" = "0" ]; then
  (cd "${ROOT}/web" && npm ci --no-audit --no-fund && npm run -s build)
fi
[ -f "${ROOT}/web/dist/app/index.html" ] || {
  printf 'frontend build missing (web/dist/app); run without --skip-web\n' >&2
  exit 1
}

mkdir -p "$OUT"
read -ra ARCH_LIST <<< "$ARCHES"
for arch in "${ARCH_LIST[@]}"; do
  name="monitor-v2-${VERSION}-linux-${arch}"
  stage="$(mktemp -d)"
  pkg="${stage}/${name}"
  mkdir -p "${pkg}/bin" "${pkg}/deploy" "${pkg}/docs"
  for cmd in monitor v2soak; do
    (cd "$ROOT" && CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -mod=readonly -trimpath \
      -ldflags "-s -w -buildid= -X main.version=${VERSION}" -o "${pkg}/bin/${cmd}" "./cmd/${cmd}")
  done
  (cd "${ROOT}/deploy/v2" && find . -type f ! -name '*_test.go' -print0 | xargs -0 -I{} install -D -m 0644 {} "${pkg}/deploy/{}")
  chmod 0755 "${pkg}"/deploy/*.sh
  if [ "$BUNDLE_COMPONENTS" = "1" ]; then
    bundle_components "$arch" "$pkg"
  fi
  install -m 0644 "${ROOT}/docs/v2/operations/INSTALL.zh-CN.md" "${ROOT}/docs/v2/operations/INSTALL.en-US.md" "${pkg}/docs/"
  write_release_metadata "$pkg" "$arch"
  (cd "$pkg" && find . -type f -printf '%P\n' | sort | xargs -d '\n' sha256sum >"${stage}/sums" && mv "${stage}/sums" SHA256SUMS)
  find "$pkg" -exec touch -h -d "@${SOURCE_DATE_EPOCH}" {} +
  tar --sort=name --owner=0 --group=0 --numeric-owner --mtime="@${SOURCE_DATE_EPOCH}" \
    --pax-option=exthdr.name=%d/PaxHeaders/%f,delete=atime,delete=ctime \
    -C "$stage" -cf - "$name" | gzip -n -9 >"${OUT}/${name}.tar.gz"
  rm -rf -- "$stage"
  printf 'built %s/%s.tar.gz\n' "$OUT" "$name"
done
(cd "$OUT" && sha256sum monitor-v2-"${VERSION}"-linux-*.tar.gz >"SHA256SUMS-${VERSION}")
cat "${OUT}/SHA256SUMS-${VERSION}"
