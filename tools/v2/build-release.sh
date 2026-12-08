#!/usr/bin/env bash
# Monitor V2 offline release packages (V2.0-E E7).
#
#   tools/v2/build-release.sh --version 2.0.0-rc.1 [--out DIR] [--arch "amd64 arm64"] [--skip-web]
#
# Produces, per architecture, monitor-v2-<version>-linux-<arch>.tar.gz with
#   bin/monitor   static (CGO_ENABLED=0), frontend embedded
#   bin/v2soak    stability acceptance tool
#   deploy/       install, upgrade, rollback, uninstall, scrape profile, unit
#   docs/         bilingual install and operations manuals, release notes
#   SHA256SUMS    of every file in the package (checked by install.sh)
# and an outer SHA256SUMS over the archives. Builds are reproducible: the
# frontend is built from the lockfile (npm ci), Go uses -trimpath and
# -buildid= with the module versions in go.sum, and the archive has fixed
# order, owner and mtime (SOURCE_DATE_EPOCH, default: the commit time).
# Nothing is downloaded at install time; the packages need no network.

set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
VERSION=""
OUT="${TMPDIR:-/tmp}/monitor-v2-release"
ARCHES="amd64 arm64"
SKIP_WEB=0
while [ $# -gt 0 ]; do
  case "$1" in
    --version) VERSION="${2:?}"; shift 2 ;;
    --out) OUT="${2:?}"; shift 2 ;;
    --arch) ARCHES="${2:?}"; shift 2 ;;
    --skip-web) SKIP_WEB=1; shift ;;
    *) echo "unknown option: $1" >&2; exit 2 ;;
  esac
done
case "$VERSION" in
  ''|*/*|*' '*|.*) echo "--version is required (no spaces or slashes)" >&2; exit 2 ;;
esac
if [ -z "${SOURCE_DATE_EPOCH:-}" ]; then
  SOURCE_DATE_EPOCH="$(git -C "$ROOT" log -1 --format=%ct)"
fi
export SOURCE_DATE_EPOCH TZ=UTC LC_ALL=C
COMMIT="$(git -C "$ROOT" rev-parse HEAD)"

if [ "$SKIP_WEB" = 0 ]; then
  (cd "$ROOT/web" && npm ci --no-audit --no-fund && npm run -s build)
fi
[ -f "$ROOT/web/dist/app/index.html" ] || { echo "frontend build missing (web/dist/app); run without --skip-web" >&2; exit 1; }

mkdir -p "$OUT"
for arch in $ARCHES; do
  name="monitor-v2-$VERSION-linux-$arch"
  stage="$(mktemp -d)"
  pkg="$stage/$name"
  mkdir -p "$pkg/bin" "$pkg/deploy" "$pkg/docs"
  for cmd in monitor v2soak; do
    (cd "$ROOT" && CGO_ENABLED=0 GOOS=linux GOARCH="$arch" go build -mod=readonly -trimpath \
      -ldflags "-s -w -buildid= -X main.version=$VERSION" -o "$pkg/bin/$cmd" "./cmd/$cmd")
  done
  (cd "$ROOT/deploy/v2" && find . -type f ! -name '*_test.go' -print0 | xargs -0 -I{} install -D -m 0644 {} "$pkg/deploy/{}")
  chmod 0755 "$pkg"/deploy/*.sh
  install -m 0644 "$ROOT/docs/v2/operations/INSTALL.zh-CN.md" "$ROOT/docs/v2/operations/INSTALL.en-US.md" "$pkg/docs/"
  printf 'version=%s\ncommit=%s\nsource_date_epoch=%s\n' "$VERSION" "$COMMIT" "$SOURCE_DATE_EPOCH" >"$pkg/docs/RELEASE"
  (cd "$pkg" && find . -type f -printf '%P\n' | sort | xargs -d '\n' sha256sum >"$stage/sums" && mv "$stage/sums" SHA256SUMS)
  find "$pkg" -exec touch -h -d "@$SOURCE_DATE_EPOCH" {} +
  tar --sort=name --owner=0 --group=0 --numeric-owner --mtime="@$SOURCE_DATE_EPOCH" \
    --pax-option=exthdr.name=%d/PaxHeaders/%f,delete=atime,delete=ctime \
    -C "$stage" -cf - "$name" | gzip -n -9 >"$OUT/$name.tar.gz"
  rm -rf "$stage"
  echo "built $OUT/$name.tar.gz"
done
(cd "$OUT" && sha256sum monitor-v2-"$VERSION"-linux-*.tar.gz >"SHA256SUMS-$VERSION")
cat "$OUT/SHA256SUMS-$VERSION"
