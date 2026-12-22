#!/bin/sh
# Exercise both the license collector and the release entry point in isolation.
set -eu
work=$(mktemp -d "${TMPDIR:-/tmp}/osl-test-licenses.XXXXXXXX")
trap 'rm -rf "$work"' EXIT
trap 'exit 1' HUP INT TERM
mkdir "$work/scripts" "$work/bin" "$work/module" "$work/empty"
cp scripts/licenses.sh scripts/package.sh "$work/scripts/"
cd "$work"
export PATH="$PWD/bin:$PATH"
echo runtime >LICENSE
echo library >module/LICENSE
cat >bin/go <<'MOCK'
#!/bin/sh
case "$1" in
 env) pwd ;;
 list)
  case "$MODE" in
   fail) exit 1 ;;
   partial) echo "example.org/mod v1.0.0 $PWD/module"; exit 1 ;;
   missing) echo "example.org/mod v1.0.0 $PWD/empty" ;;
   ok) for i in 1 2; do echo "example.org/mod v1.0.0 $PWD/module"; done ;;
  esac ;;
 build) touch build-started; exit 1 ;;
 *) exit 2 ;;
esac
MOCK
chmod +x bin/go
for mode in fail partial missing; do
 if MODE=$mode sh scripts/licenses.sh >output 2>errors; then
  echo "license collection succeeded for $mode" >&2
  exit 1
 fi
 if [ "$mode" = missing ]; then
  grep -q 'no license file: example.org/mod' errors
 else
  test ! -s output
 fi
 if MODE=$mode sh scripts/package.sh test >output 2>errors || [ -e build-started ]; then
  echo "packaging continued after $mode" >&2
  exit 1
 fi
done
MODE=ok sh scripts/licenses.sh >output
grep -q '^runtime$' output
test "$(grep -c '^library$' output)" = 1
