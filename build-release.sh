#!/bin/sh
# Builds the files for a GitHub release into dist/.
# Publish them with: gh release create v1.0.0 dist/*
set -eu
cd "$(dirname "$0")"
mkdir -p dist
rm -f dist/hwmon-linux-* dist/SHA256SUMS
build() { CGO_ENABLED=0 GOOS=linux GOARCH=$1 GOARM=${2:-} go build -trimpath -ldflags '-s -w' -o "dist/hwmon-linux-$1" .; }
build amd64
build arm64
build arm 6 # runs on every Raspberry Pi
(cd dist && sha256sum hwmon-linux-* >SHA256SUMS)
ls -lh dist
