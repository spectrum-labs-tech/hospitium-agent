#!/usr/bin/env bash
# SPDX-License-Identifier: Apache-2.0
#
# Builds a release's files into dist/: one archive per target (binary, units, README, LICENSE),
# install.sh stamped with the version, and checksums.txt. The release workflow publishes dist/;
# CI installs from it.
#
#   deploy/dist.sh v0.6.0 [target...]     targets default to every Raspberry Pi generation + amd64
set -euo pipefail
cd "$(dirname "$0")/.."

VERSION=${1:?usage: deploy/dist.sh vX.Y.Z [os/arch/arm:label ...]}
shift
targets=("$@")
[ ${#targets[@]} -gt 0 ] || targets=(linux/arm/6:armv6 linux/arm/7:armv7 linux/arm64/:arm64 linux/amd64/:amd64)

rm -rf build dist
mkdir -p dist
for t in "${targets[@]}"; do
  spec=${t%%:*}; label=${t##*:}
  IFS=/ read -r os arch arm <<<"$spec"
  out="build/hospitium-agent_${VERSION}_${os}_${label}"
  mkdir -p "$out"
  GOOS=$os GOARCH=$arch GOARM=$arm CGO_ENABLED=0 go build -trimpath \
    -ldflags "-s -w -X main.version=${VERSION}" -o "$out/" ./cmd/hospitium-agent
  cp LICENSE README.md deploy/hospitium-agent.service deploy/hospitium-access.service "$out/"
  tar -C build -czf "dist/$(basename "$out").tar.gz" "$(basename "$out")"
done
sed "s/__VERSION__/${VERSION}/" deploy/install.sh > dist/install.sh
grep -q "__VERSION__" dist/install.sh && { echo "install.sh was not stamped" >&2; exit 1; }
(cd dist && sha256sum -- * > checksums.txt)
ls -l dist
