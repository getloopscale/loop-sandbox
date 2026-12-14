#!/usr/bin/env bash
# Render the Helm chart for each value of `driver` and check what comes out.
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

# render DRIVER: prints the manifests, or the error when the chart refuses the value.
render() { helm template x "$CHART" --set "driver=$1" 2>&1; }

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

echo "chart-check: $pass passed, $fail failed"
[ "$fail" -eq 0 ]
