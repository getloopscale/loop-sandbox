#!/usr/bin/env bash
# Fails when a tracked _test.go file is compiled under none of the build tag sets the CI uses.
# A build constraint that no tag set satisfies (for example `!fakedriver && fakedriver`) makes
# `go test` skip the file without a word, so its tests silently never run.
set -euo pipefail

cd "$(dirname "$0")/.."

# Every tag set a CI job passes to go test or go vet, plus `browser`, whose tests are run by hand.
# Keep in step with .github/workflows/ci.yml and the Makefile.
tag_sets=(
  ""
  "fakedriver"
  "integration,conformance,load,firecracker,browser"
  "integration,conformance,load,firecracker,browser,fakedriver"
)

compiled="$(mktemp)"
trap 'rm -f "$compiled"' EXIT

for tags in "${tag_sets[@]}"; do
  # shellcheck disable=SC2016 # a Go template, not a shell expansion
  go list -e -tags="$tags" \
    -f '{{$d := .Dir}}{{range .TestGoFiles}}{{$d}}/{{.}}{{"\n"}}{{end}}{{range .XTestGoFiles}}{{$d}}/{{.}}{{"\n"}}{{end}}' \
    ./... >>"$compiled"
done

root="$(pwd)"
missing=0
while IFS= read -r file; do
  if ! grep -qxF "$root/$file" "$compiled"; then
    echo "never compiled by any CI tag set, check its //go:build line: $file" >&2
    missing=1
  fi
done < <(git ls-files '*_test.go' | grep -v '^vendor/')

if [ "$missing" -ne 0 ]; then
  exit 1
fi
echo "every _test.go file is compiled by at least one CI tag set"
