#!/bin/sh
# Build release archives into dist/. Usage: scripts/package.sh v0.1.0
set -eu
version=$1
rm -rf dist
mkdir -p dist/work
licenses=dist/work/THIRD_PARTY_LICENSES
sh scripts/licenses.sh >"$licenses"
for target in linux/amd64 linux/arm64 darwin/amd64 darwin/arm64 windows/amd64; do
 os=${target%/*} arch=${target#*/}
 name="opensubledger_${version}_${os}_${arch}"
 dir="dist/work/$name"
 mkdir -p "$dir"
 CGO_ENABLED=0 GOOS=$os GOARCH=$arch go build -trimpath -o "$dir/" ./cmd/opensubledger ./cmd/worker
 cp -R LICENSE README.md README.ja.md CHANGELOG.md examples "$licenses" "$dir/"
 tar -C dist/work -czf "dist/$name.tar.gz" "$name"
done
rm -rf dist/work
(cd dist && sha256sum *.tar.gz >SHA256SUMS)
