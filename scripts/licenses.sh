#!/bin/sh
# Print the licenses of everything linked into the released binaries.
set -eu
echo "Go standard library and runtime"
echo
cat "$(go env GOROOT)/LICENSE"
go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}} {{.Dir}}{{end}}{{end}}' ./cmd/opensubledger ./cmd/worker ./cmd/logistics ./cmd/demo |
 sort -u | while read -r path version dir; do
 found=
 # v0.1.0 was tagged before upstream added its MIT license.
 if [ "$path $version" = "github.com/nexus-rpc/nexus-proto-annotations v0.1.0" ]; then
  dir=scripts/licenses/nexus-proto-annotations
 fi
 for f in "$dir"/LICENSE* "$dir"/LICENCE* "$dir"/COPYING* "$dir"/NOTICE*; do
  [ -f "$f" ] || continue
  found=1
  printf '\n----------------------------------------\n%s %s (%s)\n\n' "$path" "$version" "${f##*/}"
  cat "$f"
 done
 if [ -z "$found" ]; then echo "no license file: $path" >&2; exit 1; fi
done
