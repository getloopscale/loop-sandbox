#!/usr/bin/env bash
# Refuse an image that has a CRITICAL or HIGH vulnerability with a fix:
#   scripts/image-scan.sh <image> [<image>...]
# The policy is the one getloopscale/loop-runtime applies before it publishes an image and again
# before it installs one in preprod (infra/preprod/preflight.sh). Pinned images once carried a
# Go toolchain and golang.org/x/net with fixed HIGH CVEs, and preprod refused them (#103).
# .trivyignore lists the accepted CVEs. Exit 0 = every image passed, 1 = a finding or a failed scan.
set -euo pipefail
(($# > 0)) || { echo "usage: $0 <image> [<image>...]" >&2; exit 2; }
cd "$(dirname "${BASH_SOURCE[0]}")/.."

status=0
for image in "$@"; do
  if trivy image --quiet --scanners vuln --severity CRITICAL,HIGH --ignore-unfixed \
    --ignorefile .trivyignore --exit-code 1 --format table "$image"; then
    echo "PASS: $image has no CRITICAL or HIGH vulnerability with a fix"
  else
    echo "FAIL: $image has a CRITICAL or HIGH vulnerability with a fix, or could not be scanned" >&2
    status=1
  fi
done
exit "$status"
