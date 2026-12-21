#!/usr/bin/env bash
# usage: npm/build.sh VERSION OUTDIR   (run from anywhere; needs Go and zip)
# Builds SQL Buddy for every supported platform and assembles, under OUTDIR,
# the npm packages: @yyx462/sqlbuddy and one @yyx462/sqlbuddy-<os>-<arch> per platform.
set -euo pipefail

version="$1"
root="$(cd "$(dirname "$0")/.." && pwd)"
mkdir -p "$2"
out="$(cd "$2" && pwd)"
main="$out/sqlbuddy"

rm -rf "$out/sqlbuddy" "$out/@yyx462"

for target in darwin/arm64 darwin/amd64 linux/amd64 linux/arm64 windows/amd64 windows/arm64; do
  goos="${target%/*}"
  arch="${target#*/}"
  npm_arch="$arch"
  [ "$arch" = "amd64" ] && npm_arch="x64"
  npm_os="$goos"
  [ "$goos" = "windows" ] && npm_os="win32"
  name="@yyx462/sqlbuddy-$goos-$npm_arch"
  program="$out/$name/bin/sql-buddy"
  [ "$goos" = "windows" ] && program="$out/$name/bin/sql-buddy.exe"

  mkdir -p "$out/$name/bin"
  (cd "$root/go" && CGO_ENABLED=0 GOOS="$goos" GOARCH="$arch" \
    go build -trimpath -ldflags "-s -w -X main.Version=$version" -o "$program" ./cmd/sql-buddy)
  chmod 755 "$program"
  sed -e "s|__NAME__|$name|" -e "s|__VERSION__|$version|" -e "s|__OS__|$npm_os|" -e "s|__CPU__|$npm_arch|" \
    "$root/npm/platform-package.json" > "$out/$name/package.json"

  archive="$out/sql-buddy-$goos-$npm_arch.zip"
  rm -f "$archive"
  (cd "$out/$name/bin" && zip -q -j -9 "$archive" "$(basename "$program")")
done

mkdir -p "$main/bin"
sed -E -e "s|(\"version\": )\"[^\"]*\"|\1\"$version\"|" \
    -e "s|(\"@yyx462/sqlbuddy-[a-z0-9-]+\": )\"[^\"]*\"|\1\"$version\"|" \
    "$root/npm/sqlbuddy/package.json" > "$main/package.json"
cp "$root/npm/sqlbuddy/bin/sqlbuddy.js" "$main/bin/sqlbuddy.js"
cp "$root/go/internal/agentguide/AGENTS.md" "$main/AGENTS.md"
cp "$root/npm/README.md" "$main/README.md"

for dep in $(node -p "Object.keys(require('$main/package.json').optionalDependencies).join(' ')"); do
  [ -f "$out/$dep/package.json" ] || { echo "built packages do not match the launcher: $dep is missing" >&2; exit 1; }
done

(cd "$out" && sha256sum sql-buddy-*.zip @yyx462/sqlbuddy-*/bin/* > SHA256SUMS 2>/dev/null || shasum -a 256 sql-buddy-*.zip @yyx462/sqlbuddy-*/bin/* > SHA256SUMS)

for package in "$main" "$out"/@yyx462/sqlbuddy-*; do
  (cd "$package" && npm pack --silent --pack-destination "$out" > /dev/null)
done
echo "built version $version in $out:"
ls "$out"/*.tgz | sed 's/^/  /'
