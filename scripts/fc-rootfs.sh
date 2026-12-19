#!/usr/bin/env bash
# Build a LoopSandbox Firecracker rootfs: inject the static lsb-agent as the guest
# init into a base ext4 image, root-free via debugfs (no loop-mount / sudo). The
# kernel boots with init=/usr/bin/lsb-agent (set by the driver's boot_args).
#
# Usage: scripts/fc-rootfs.sh [base.ext4] [out.ext4]
# Defaults to the assets under ~/.cache/loopsandbox/fc. LSB_AGENT_BIN names an agent that is
# already built; without it the script builds one.
#
# The base image has no CA certificates, so nothing in the guest could verify a TLS server
# (getloopscale/loop-sandbox#80). The script installs LSB_CA_BUNDLE, a PEM bundle of the public
# web PKI (default: this host's /etc/ssl/certs/ca-certificates.crt), where Ubuntu's curl, git,
# Python and Go look for it: /etc/ssl/certs/ca-certificates.crt, with OpenSSL's /usr/lib/ssl
# pointing there.
set -euo pipefail

FCDIR="${LOOPSANDBOX_FC_DIR:-$HOME/.cache/loopsandbox/fc}"
BASE="${1:-$FCDIR/rootfs.ext4}"
OUT="${2:-$FCDIR/rootfs-lsb.ext4}"
ROOT="$(cd "$(dirname "$0")/.." && pwd)"
DEBUGFS="$(command -v debugfs || echo /usr/sbin/debugfs)"

[ -f "$BASE" ] || { echo "base rootfs not found: $BASE" >&2; exit 1; }

CA_BUNDLE="${LSB_CA_BUNDLE:-/etc/ssl/certs/ca-certificates.crt}"
[ -s "$CA_BUNDLE" ] || { echo "CA bundle not found: $CA_BUNDLE (set LSB_CA_BUNDLE to a PEM bundle, such as the one of the ca-certificates package)" >&2; exit 1; }
CA_COUNT="$(grep -c -- '-----BEGIN CERTIFICATE-----' "$CA_BUNDLE" || true)"
[ "$CA_COUNT" -ge 50 ] || { echo "$CA_BUNDLE holds $CA_COUNT certificates; a public web PKI bundle holds more than 100" >&2; exit 1; }

AGENT="${LSB_AGENT_BIN:-$FCDIR/lsb-agent}"
if [ -z "${LSB_AGENT_BIN:-}" ]; then
  echo "==> build static lsb-agent (linux/amd64)"
  # Build from the module root so `go` finds go.mod even when invoked with a different cwd
  # (e.g. fc-assets.sh runs with cwd = the asset cache dir).
  ( cd "$ROOT" && CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -ldflags='-s -w' -o "$AGENT" ./cmd/lsb-agent )
fi

echo "==> clone base image → $OUT"
cp -f "$BASE" "$OUT"

echo "==> inject agent + workspace via debugfs"
"$DEBUGFS" -w "$OUT" >/dev/null 2>&1 <<EOF || true
rm /usr/bin/lsb-agent
EOF
"$DEBUGFS" -w "$OUT" >/dev/null <<EOF
write $AGENT /usr/bin/lsb-agent
set_inode_field /usr/bin/lsb-agent mode 0100755
mkdir /workspace
EOF

echo "==> install the CA bundle ($CA_COUNT certificates from $CA_BUNDLE)"
"$DEBUGFS" -w "$OUT" >/dev/null 2>&1 <<EOF || true
rm /etc/ssl/certs/ca-certificates.crt
rm /usr/lib/ssl/cert.pem
rm /usr/lib/ssl/certs
mkdir /etc/ssl
mkdir /etc/ssl/certs
mkdir /usr/lib/ssl
EOF
"$DEBUGFS" -w "$OUT" >/dev/null <<EOF
write $CA_BUNDLE /etc/ssl/certs/ca-certificates.crt
set_inode_field /etc/ssl/certs/ca-certificates.crt mode 0100644
set_inode_field /etc/ssl/certs/ca-certificates.crt uid 0
set_inode_field /etc/ssl/certs/ca-certificates.crt gid 0
symlink /usr/lib/ssl/cert.pem /etc/ssl/certs/ca-certificates.crt
symlink /usr/lib/ssl/certs /etc/ssl/certs
EOF

echo "==> verify"
if "$DEBUGFS" -R "stat /usr/bin/lsb-agent" "$OUT" 2>/dev/null | grep -q 'Mode:  0755'; then
  echo "    lsb-agent injected (mode 0755)"
else
  echo "    the agent is not in $OUT with mode 0755" >&2
  exit 1
fi
for path in /etc/ssl/certs/ca-certificates.crt /usr/lib/ssl/cert.pem /usr/lib/ssl/certs; do
  "$DEBUGFS" -R "stat $path" "$OUT" 2>/dev/null | grep -q 'Inode:' || { echo "    $path is missing from $OUT" >&2; exit 1; }
done
if "$DEBUGFS" -R "cat /etc/ssl/certs/ca-certificates.crt" "$OUT" 2>/dev/null | cmp -s - "$CA_BUNDLE"; then
  echo "    CA bundle installed"
else
  echo "    the CA bundle in $OUT differs from $CA_BUNDLE" >&2
  exit 1
fi
echo "rootfs ready: $OUT"
