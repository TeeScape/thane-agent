#!/usr/bin/env bash
# Build the release archives into dist/: one thane_<version>_<os>_<arch>.tar.gz
# per target, each holding a thane_<version>_<os>_<arch>/ folder with the
# binary, LICENSE, NOTICE and README.md, plus SHA256SUMS.
#
#   bash scripts/build-release.sh          # version from cmd/thane/main.go
#   OUT=/tmp/dist bash scripts/build-release.sh
#
# The release workflow (.github/workflows/release.yml) runs this on a tag.
set -euo pipefail
cd "$(dirname "$0")/.."

version="$(sed -n 's/^const version = "\(.*\)"$/\1/p' cmd/thane/main.go)"
[ -n "$version" ] || { echo "cannot read the version from cmd/thane/main.go" >&2; exit 1; }
out="${OUT:-dist}"
rm -rf "$out" && mkdir -p "$out"

# Archive entries carry no local user name, and with GNU tar a fixed time
# and order, so the same commit gives the same archive.
mtime="$(git log -1 --format=%ct 2>/dev/null || date +%s)"
if tar --version 2>/dev/null | grep -q 'GNU tar'; then
  tarflags=(--owner=0 --group=0 --numeric-owner --sort=name --mtime="@$mtime")
else
  tarflags=(--uid 0 --gid 0 --uname root --gname root)
fi

# target = name goos goarch goarm
targets=(
  "linux_amd64  linux  amd64 -"
  "linux_arm64  linux  arm64 -"
  "linux_armv7  linux  arm   7"
  "darwin_amd64 darwin amd64 -"
  "darwin_arm64 darwin arm64 -"
)
for t in "${targets[@]}"; do
  read -r name goos goarch goarm <<<"$t"
  dir="thane_${version}_${name}"
  mkdir -p "$out/$dir"
  vars=(CGO_ENABLED=0 GOOS="$goos" GOARCH="$goarch")
  [ "$goarm" = - ] || vars+=(GOARM="$goarm")
  env "${vars[@]}" go build -trimpath -ldflags "-s -w" -o "$out/$dir/thane" ./cmd/thane
  cp LICENSE NOTICE README.md "$out/$dir/"
  chmod 0755 "$out/$dir/thane"; chmod 0644 "$out/$dir/LICENSE" "$out/$dir/NOTICE" "$out/$dir/README.md"
  (cd "$out" && COPYFILE_DISABLE=1 tar "${tarflags[@]}" -czf "$dir.tar.gz" "$dir")
  rm -rf "${out:?}/$dir"
  echo "built $dir.tar.gz"
done

(cd "$out" && if command -v sha256sum >/dev/null; then sha256sum ./*.tar.gz; else shasum -a 256 ./*.tar.gz; fi \
  | sed 's#  \./#  #' > SHA256SUMS)
echo "version $version"
cat "$out/SHA256SUMS"
