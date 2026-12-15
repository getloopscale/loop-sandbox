#!/usr/bin/env bash
# Render the Helm chart for each value of `driver` and for each way to give it a database, and
# check what comes out.
# The chart runs only the container driver; any other value must fail to render,
# so no install starts pods that exit at startup. Exit 0 = every check passed.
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

for driver in firecracker fake ""; do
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

echo "chart-check: $pass passed, $fail failed"
[ "$fail" -eq 0 ]
