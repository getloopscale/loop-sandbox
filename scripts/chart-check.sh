#!/usr/bin/env bash
# Render the Helm chart for each value of `driver` and for each way to give it a database, and
# check what comes out.
# The chart runs the container driver, and the firecracker driver when every value that
# mode needs is set. Any other driver, or firecracker with a value missing, must fail to
# render with a message that names the value, so no install starts pods that exit at
# startup. Exit 0 = every check passed.
set -euo pipefail
cd "$(dirname "$0")/.."
CHART=deployments/kubernetes/loopsandbox

if ! command -v helm >/dev/null 2>&1; then
  echo "helm is not installed; this check needs it" >&2
  exit 1
fi

pass=0
fail=0
ok() { echo "PASS: $1"; pass=$((pass + 1)); }
ko() { echo "FAIL: $1"; fail=$((fail + 1)); }

# A password used only to render the chart in this check.
PW=chart-check-only-password

# render DRIVER: prints the manifests, or the error when the chart refuses the value.
render() { helm template x "$CHART" --set "driver=$1" --set "postgres.password=$PW" 2>&1; }

# refused NAME PATTERN HELM_ARGS...: the render must fail with an error that matches PATTERN.
refused() {
  local name="$1" pattern="$2" out
  shift 2
  if out="$(helm template x "$CHART" "$@" 2>&1)"; then
    ko "$name (it rendered)"
  elif grep -q -- "$pattern" <<<"$out"; then
    ok "$name: $(grep -o -- "$pattern.*" <<<"$out" | head -1 | cut -c1-120)"
  else
    ko "$name with a message matching '$pattern'"
    echo "$out"
  fi
}

out="$(render container)" || { ko "driver=container renders"; echo "$out"; }
if grep -q '^  name: x-worker$' <<<"$out" && grep -q '^  name: x-api$' <<<"$out"; then
  ok "driver=container renders the API and the worker"
else
  ko "driver=container renders the API and the worker"
fi
if [ "$(grep -c 'value: "container"' <<<"$out")" -eq 2 ]; then
  ok "driver=container sets LOOPSANDBOX_DRIVER on the API and the worker"
else
  ko "driver=container sets LOOPSANDBOX_DRIVER on the API and the worker"
fi

for driver in fake ""; do
  if out="$(render "$driver")"; then
    ko "driver='$driver' is refused (it rendered)"
    grep -E '^  name: x-|value: "' <<<"$out" | sed 's/^/    /'
  elif grep -q "driver" <<<"$out"; then
    ok "driver='$driver' is refused: $(grep -o 'driver.*' <<<"$out" | head -1)"
  else
    ko "driver='$driver' is refused with a message about the driver"
    echo "$out"
  fi
done

# The database. The chart ships no password, and the clients reach the database over TLS.
refused "no postgres password is refused" "postgres.password is required"
refused "the password postgres is refused" "must not be .postgres." --set postgres.password=postgres
refused "an external database without a Secret is refused" "externalDatabase.existingSecret is required" \
  --set postgres.enabled=false

out="$(render container)"
if grep -q "$PW" <<<"$out"; then
  ko "the password appears in no manifest in clear text"
else
  ok "the password appears in no manifest in clear text"
fi
if [ "$(grep -c 'value: "postgres://postgres@x-postgres:5432/loopsandbox?sslmode=require"' <<<"$out")" -eq 2 ]; then
  ok "the API and the worker connect with sslmode=require and no password in the URL"
else
  ko "the API and the worker connect with sslmode=require and no password in the URL"
  grep -A1 'DATABASE_URL' <<<"$out" | sed 's/^/    /'
fi
if [ "$(grep -A3 'name: PGPASSWORD' <<<"$out" | grep -c 'name: x-postgres$')" -eq 2 ]; then
  ok "the API and the worker read PGPASSWORD from the x-postgres Secret"
else
  ko "the API and the worker read PGPASSWORD from the x-postgres Secret"
fi
if grep -q 'ssl=on' <<<"$out" && grep -q 'hostssl all all all scram-sha-256' <<<"$out" &&
  ! grep -qE '^ +host +all' <<<"$out"; then
  ok "the bundled PostgreSQL turns TLS on and accepts network connections only over TLS"
else
  ko "the bundled PostgreSQL turns TLS on and accepts network connections only over TLS"
fi

out="$(helm template x "$CHART" --set driver=container --set postgres.existingSecret=my-pg 2>&1)" ||
  { ko "postgres.existingSecret renders"; echo "$out"; }
if [ "$(grep -A3 'name: PGPASSWORD' <<<"$out" | grep -c 'name: my-pg$')" -eq 2 ] &&
  ! grep -q 'type: Opaque' <<<"$out"; then
  ok "postgres.existingSecret is used and the chart renders no password Secret"
else
  ko "postgres.existingSecret is used and the chart renders no password Secret"
fi

out="$(helm template x "$CHART" --set driver=container --set postgres.enabled=false \
  --set externalDatabase.existingSecret=rds-url 2>&1)" || { ko "an external database renders"; echo "$out"; }
if [ "$(grep -A3 'name: DATABASE_URL' <<<"$out" | grep -c 'name: rds-url$')" -eq 2 ] &&
  ! grep -q 'x-postgres' <<<"$out"; then
  ok "an external database: the URL comes from its Secret and no PostgreSQL is rendered"
else
  ko "an external database: the URL comes from its Secret and no PostgreSQL is rendered"
fi

# The firecracker driver on a dedicated node group with KVM.
FC=(--set driver=firecracker --set postgres.password="$PW"
  --set firecracker.assetsHostPath=/opt/firecracker
  --set firecracker.snapshotKey.existingSecret=fc-snapshot-key
  --set-string firecracker.nodeSelector.loopsandbox/firecracker=true)
for missing in assetsHostPath snapshotKey.existingSecret nodeSelector; do
  args=()
  for ((i = 0; i < ${#FC[@]}; i += 2)); do
    [[ "${FC[i + 1]}" == firecracker.$missing* ]] || args+=("${FC[i]}" "${FC[i + 1]}")
  done
  refused "driver=firecracker without firecracker.$missing is refused" "firecracker.$missing.* is required" "${args[@]}"
done
refused "driver=firecracker with more than one API replica is refused" "one API replica" "${FC[@]}" --set api.replicas=2

if out="$(helm template x "$CHART" "${FC[@]}" 2>&1)"; then
  ok "driver=firecracker renders with the required values"
else
  ko "driver=firecracker renders with the required values"
  echo "$out"
fi
api="$(awk '/^# Source: loopsandbox\/templates\/api.yaml/{p=1;next} /^# Source:/{p=0} p' <<<"$out")"
check() { if grep -qE -- "$2" <<<"$api"; then ok "driver=firecracker: $1"; else ko "driver=firecracker: $1"; fi; }
check "the API runs the firecracker driver" 'value: "firecracker"'
check "the API is pinned to the KVM nodes" 'loopsandbox/firecracker: "true"'
check "the API tolerates the taint of the dedicated node group" 'key: loopsandbox/firecracker'
check "/dev/kvm is mounted from the node as a character device" 'type: CharDevice'
check "every VM runs under the jailer" 'name: LOOPSANDBOX_FC_JAILER'
check "the state directory is on a PersistentVolumeClaim" 'claimName: x-firecracker-state'
check "the snapshot key comes from its Secret" 'name: fc-snapshot-key'
check "the API replaces its pod instead of rolling, so two never share the state" 'type: Recreate'
if grep -q 'docker' <<<"$out"; then
  ko "driver=firecracker: nothing mounts or names the Docker socket"
else
  ok "driver=firecracker: nothing mounts or names the Docker socket"
fi
if grep -q '^  name: x-worker$' <<<"$out"; then
  ko "driver=firecracker: no separate worker, since the API runs the worker loops"
else
  ok "driver=firecracker: no separate worker, since the API runs the worker loops"
fi
if grep -q '^kind: PersistentVolumeClaim' <<<"$out"; then
  ok "driver=firecracker: the chart renders the state PersistentVolumeClaim"
else
  ko "driver=firecracker: the chart renders the state PersistentVolumeClaim"
fi

# The snapshot bucket, reached with the pod's role through an IRSA service account.
out="$(helm template x "$CHART" "${FC[@]}" --set firecracker.snapshotStore.bucket=lsb-snapshots \
  --set firecracker.snapshotStore.region=us-east-1 --set serviceAccount.create=true \
  --set serviceAccount.annotations.eks\\.amazonaws\\.com/role-arn=arn:aws:iam::111111111111:role/lsb 2>&1)" ||
  { ko "driver=firecracker with a snapshot bucket renders"; echo "$out"; }
if grep -q 'name: LOOPSANDBOX_FC_SNAPSHOT_BUCKET' <<<"$out" && grep -q 'value: "lsb-snapshots"' <<<"$out" &&
  grep -q 'serviceAccountName: x-api' <<<"$out" && grep -q 'eks.amazonaws.com/role-arn: arn:aws:iam::111111111111:role/lsb' <<<"$out" &&
  ! grep -qiE 'ACCESS_KEY|SECRET_KEY' <<<"$out"; then
  ok "driver=firecracker: the snapshot bucket is reached with the service account's role and no access key"
else
  ko "driver=firecracker: the snapshot bucket is reached with the service account's role and no access key"
fi

# The assets: from a directory of the node, or from an image an init container copies them from.
IMG=("${FC[@]:0:4}" "${FC[@]:6}" --set firecracker.assetsImage=registry.example/loopsandbox-firecracker:abc)
refused "driver=firecracker with two sources of the assets is refused" "firecracker.assetsImage and firecracker.assetsHostPath" \
  "${FC[@]}" --set firecracker.assetsImage=registry.example/loopsandbox-firecracker:abc
expect() { # expect NAME OUTPUT PATTERN...: every pattern is in the output
  local name="$1" text="$2" pattern
  shift 2
  for pattern in "$@"; do
    grep -qE -- "$pattern" <<<"$text" || { ko "$name (no '$pattern')"; return 0; }
  done
  ok "$name"
}
out="$(helm template x "$CHART" "${IMG[@]}" 2>&1)" || { ko "firecracker.assetsImage renders"; echo "$out"; }
expect "firecracker.assetsImage: an init container copies the assets to a volume of the pod" "$out" \
  'initContainers:' 'image: "registry.example/loopsandbox-firecracker:abc"' 'emptyDir: \{\}'
if grep -q 'path: /opt/firecracker$' <<<"$out"; then
  ko "firecracker.assetsImage: nothing is expected on the node"
else
  ok "firecracker.assetsImage: nothing is expected on the node"
fi

# Authentication, and the key that seals the tenants' secrets.
out="$(render container)"
expect "the API authenticates its own keys unless told otherwise" "$out" 'name: LOOPSANDBOX_AUTH' 'value: "standalone"'
refused "auth.mode=gateway without public keys is refused" "auth.gateway.publicKeys.existingSecret is required" \
  --set postgres.password="$PW" --set auth.mode=gateway
refused "an unknown auth.mode is refused" "auth.mode" --set postgres.password="$PW" --set auth.mode=open
out="$(helm template x "$CHART" --set postgres.password="$PW" --set auth.mode=gateway --set auth.gateway.tenantPlan=team \
  --set auth.gateway.publicKeys.existingSecret=gateway-keys --set secretsKey.existingSecret=secrets-key 2>&1)" ||
  { ko "auth.mode=gateway renders"; echo "$out"; }
expect "auth.mode=gateway trusts the keys of its Secret and sets the tenants' plan" "$out" \
  'value: "gateway"' 'name: LOOPSANDBOX_GATEWAY_PUBKEYS' 'name: gateway-keys' 'name: LOOPSANDBOX_GATEWAY_TENANT_PLAN' 'value: "team"'
expect "the key of the tenants' secrets comes from its Secret" "$out" 'name: LOOPSANDBOX_SECRETS_KEY' 'name: secrets-key'

# A way in from another cluster.
if grep -q '^kind: Ingress' <<<"$out"; then ko "no Ingress by default"; else ok "no Ingress by default"; fi
out="$(helm template x "$CHART" --set postgres.password="$PW" --set ingress.enabled=true --set ingress.className=alb \
  --set ingress.host=sandbox.example.com --set ingress.annotations."alb\.ingress\.kubernetes\.io/scheme"=internal 2>&1)" ||
  { ko "ingress.enabled renders"; echo "$out"; }
expect "ingress.enabled sends its host to the API's Service" "$out" '^kind: Ingress' 'ingressClassName: "?alb' \
  'host: "sandbox.example.com"' 'alb.ingress.kubernetes.io/scheme: internal' 'name: x-api$'
refused "an Ingress without a host is refused" "ingress.host is required" --set postgres.password="$PW" --set ingress.enabled=true

# The bundled PostgreSQL keeps its data on a claim when it is given a size.
out="$(helm template x "$CHART" --set postgres.password="$PW" --set postgres.storage.size=5Gi 2>&1)" ||
  { ko "postgres.storage.size renders"; echo "$out"; }
expect "postgres.storage.size: the data is on a claim, and the old pod goes before the new one" "$out" \
  '^kind: PersistentVolumeClaim' 'storage: 5Gi' 'claimName: x-postgres-data' 'name: PGDATA' 'type: Recreate'

# The PriorityClass of every pod. On a cluster where other workloads preempt lower priority
# pods, the platform names a class above theirs, and each pod the chart renders must carry it.
pods() { grep -cE '^kind: (Deployment|StatefulSet|DaemonSet|Job|CronJob)$' <<<"$1"; }
classed() { grep -cE '^ +priorityClassName: "?platform-critical"?$' <<<"$1"; }
for setup in "container" "firecracker" "container-nats"; do
  case "$setup" in
  container) args=(--set driver=container --set postgres.password="$PW") ;;
  firecracker) args=("${FC[@]}") ;;
  container-nats) args=(--set driver=container --set postgres.password="$PW" --set nats.enabled=true) ;;
  esac
  out="$(helm template x "$CHART" "${args[@]}" --set priorityClassName=platform-critical 2>&1)" ||
    { ko "priorityClassName renders ($setup)"; echo "$out"; continue; }
  if [ "$(pods "$out")" -gt 0 ] && [ "$(pods "$out")" -eq "$(classed "$out")" ]; then
    ok "priorityClassName: all $(pods "$out") pods of the $setup setup run at the class"
  else
    ko "priorityClassName: $(classed "$out") of $(pods "$out") pods of the $setup setup run at the class"
  fi
done
out="$(render container)"
if grep -q 'priorityClassName' <<<"$out"; then
  ko "no priorityClassName by default"
else
  ok "no priorityClassName by default"
fi

echo "chart-check: $pass passed, $fail failed"
[ "$fail" -eq 0 ]
