#!/usr/bin/env bash
# Run what the firecracker driver needs from the two images it ships in:
#   scripts/image-check.sh <api image> <firecracker assets image>
# The API image has no shell, so each check runs one binary. Exit 0 = every check passed.
set -euo pipefail
api="${1:?usage: $0 <api image> <firecracker assets image>}"
assets="${2:?usage: $0 <api image> <firecracker assets image>}"
fail() { echo "FAIL: $1" >&2; exit 1; }

# The driver formats each volume with mkfs.ext4 and checks a built template with e2fsck (#98).
volume="image-check-$$"
docker volume create "$volume" >/dev/null
trap 'docker volume rm -f "$volume" >/dev/null' EXIT
in_api() { docker run --rm --user 0 -v "$volume:/work" --entrypoint "$1" "$api" "${@:2}"; }
in_api mkfs.ext4 -F -q -m 0 /work/volume.ext4 16M || fail "mkfs.ext4 does not run in $api"
in_api e2fsck -p -f /work/volume.ext4 || fail "e2fsck does not run in $api"
echo "PASS: the API image formats and checks an ext4 volume"

# The assets the chart copies to the API's pod.
in_assets() { docker run --rm "$assets" "$@"; }
in_assets /assets/firecracker --version >/dev/null || fail "firecracker does not run in $assets"
in_assets /assets/jailer --version >/dev/null || fail "the jailer does not run in $assets"
in_assets test -s /assets/vmlinux.bin || fail "$assets has no kernel"
docker run --rm -v "$volume:/work" "$assets" cp /assets/rootfs-lsb.ext4 /work/ || fail "$assets has no root filesystem"
in_api e2fsck -n -f /work/rootfs-lsb.ext4 >/dev/null || fail "the root filesystem in $assets is damaged"
echo "PASS: the assets image holds firecracker, the jailer, a kernel and a sound root filesystem"

# A guest verifies TLS servers against the CA bundle in its root filesystem (#80).
rootfs="$(mktemp)"
trap 'docker volume rm -f "$volume" >/dev/null; rm -f "$rootfs"' EXIT
in_assets cat /assets/rootfs-lsb.ext4 >"$rootfs" || fail "could not read the root filesystem of $assets"
debugfs="$(command -v debugfs || echo /usr/sbin/debugfs)"
certs="$("$debugfs" -R "cat /etc/ssl/certs/ca-certificates.crt" "$rootfs" 2>/dev/null | grep -c -- '-----BEGIN CERTIFICATE-----' || true)"
[ "$certs" -ge 50 ] || fail "the root filesystem in $assets has $certs CA certificates at /etc/ssl/certs/ca-certificates.crt"
"$debugfs" -R "stat /usr/lib/ssl/cert.pem" "$rootfs" 2>/dev/null | grep -q 'Fast link dest: "/etc/ssl/certs/ca-certificates.crt"' ||
  fail "OpenSSL's /usr/lib/ssl/cert.pem in $assets does not point at the CA bundle"
echo "PASS: the root filesystem trusts $certs public CA certificates"
