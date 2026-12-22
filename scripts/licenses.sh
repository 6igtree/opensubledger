#!/bin/sh
# Print the licenses of everything linked into the released binaries.
set -eu
work=$(mktemp -d "${TMPDIR:-/tmp}/osl-licenses.XXXXXXXX")
trap 'rm -rf "$work"' EXIT
trap 'exit 1' HUP INT TERM
# POSIX sh reports only the last pipeline command's status. Finish discovery
# before emitting any licenses, even if go list wrote partial results.
go list -deps -f '{{with .Module}}{{if not .Main}}{{.Path}} {{.Version}} {{.Dir}}{{end}}{{end}}' ./cmd/opensubledger ./cmd/worker ./cmd/logistics ./cmd/demo >"$work/modules"
sort -u "$work/modules" >"$work/sorted"
if [ ! -s "$work/sorted" ]; then echo "no dependency modules found" >&2; exit 1; fi
goroot=$(go env GOROOT)
echo "Go standard library and runtime"
echo
cat "$goroot/LICENSE"
while read -r path version dir; do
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
done <"$work/sorted"
