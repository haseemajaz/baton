#!/usr/bin/env bash
# Builds the release archives of Baton: darwin and linux, amd64 and arm64, each as
#   baton_<version>_<os>_<arch>.tar.gz     the binary, LICENSE, NOTICE, README, THIRD_PARTY_NOTICES, config.example.toml
#   baton_<version>_<os>_<arch>.cdx.json   a CycloneDX SBOM of that binary
# and SHA256SUMS over all of them. The version comes from the argument (a tag, vMAJOR.MINOR.PATCH with an
# optional -prerelease), never from git describe. The web UI must be built first (make ui): it is embedded.
#
#   scripts/build-release.sh v1.2.3 [out-dir]        (make release VERSION=v1.2.3)
set -euo pipefail

tag="${1:-}"
out="${2:-dist}"
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

if ! [[ "$tag" =~ ^v[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.]+)?$ ]]; then
  echo "usage: $0 vMAJOR.MINOR.PATCH[-prerelease] [out-dir]   (got: '${tag}')" >&2
  exit 2
fi
version="${tag#v}"

if [ ! -f "$root/internal/web/dist/index.html" ]; then
  echo "the web UI is not built (internal/web/dist/index.html missing): run make ui first" >&2
  exit 1
fi
for f in LICENSE NOTICE README.md THIRD_PARTY_NOTICES.md config.example.toml; do
  [ -f "$root/$f" ] || { echo "missing $f" >&2; exit 1; }
done

sha256() {
  if command -v sha256sum > /dev/null 2>&1; then sha256sum "$@"; else shasum -a 256 "$@"; fi
}

cd "$root"
rm -rf "$out"
mkdir -p "$out"
out="$(cd "$out" && pwd)"

tool="$out/.release-tool"
CGO_ENABLED=0 go build -trimpath -o "$tool" ./cmd/release-tool

for os in darwin linux; do
  for arch in amd64 arm64; do
    name="baton_${version}_${os}_${arch}"
    mkdir -p "$out/$name"
    CGO_ENABLED=0 GOOS="$os" GOARCH="$arch" go build -trimpath \
      -ldflags "-s -w -X main.version=${tag}" -o "$out/$name/baton" ./cmd/baton
    cp LICENSE NOTICE README.md THIRD_PARTY_NOTICES.md config.example.toml "$out/$name/"
    "$tool" sbom -binary "$out/$name/baton" -version "$tag" -root "$root" -out "$out/$name.cdx.json"
    tar -C "$out" -czf "$out/$name.tar.gz" "$name"
    rm -rf "${out:?}/$name"
  done
done
rm -f "$tool"

(cd "$out" && sha256 ./*.tar.gz ./*.cdx.json | sed 's#\./##' > SHA256SUMS)
echo "built $tag into $out:"
cat "$out/SHA256SUMS"
