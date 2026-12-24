#!/usr/bin/env bash
# =============================================================================
# Golden render test: each telemetry value has an effect
# =============================================================================
# Changes each value of the telemetry block of values.yaml, one at a time, on a
# render with every component on and a collector set. The render must change. A
# value that no template reads leaves the render the same, and fails here.
# Then verifies that the dashboard and the BFF agree on the browser spans, that
# the operator gets the mite variables only with a collector, and that the
# NetworkPolicy of each component that exports reaches the collector.
# =============================================================================
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
COMMON=(--set auth.oidc.clientSecret=test --set auth.dashboardUrl=https://varroa.example.test)
COMPONENTS=(--set assistant.enabled=true --set recordStore.enabled=true
  --set agentRunner.enabled=true --set updateCenter.enabled=true)
COLLECTOR=(--set telemetry.endpoint=otel.example.test:4317)

failures=0

check() {
  local desc="$1"
  local result="$2"
  if [[ "$result" == 0 ]]; then
    echo "  PASS: $desc"
  else
    echo "  FAIL: $desc"
    failures=$((failures + 1))
  fi
}

# settings prints the Deployments and the dashboard configuration, which hold
# every telemetry value. The other objects hold random values of each render.
settings() {
  helm template "$ROOT" "${COMMON[@]}" "${COMPONENTS[@]}" "${COLLECTOR[@]}" "$@" |
    yq 'select(.kind == "Deployment" or .data."telemetry-config.js" != null)'
}

# env_value prints the value of the variable $2 in the render $1.
env_value() {
  yq -N 'select(.kind == "Deployment") | .spec.template.spec.containers[].env[]
    | select(.name == "'"$2"'") | .value' <<< "$1"
}

echo "=== Each telemetry value changes the render ==="
mapfile -t LEAVES < <(yq '.telemetry | .. | select(tag != "!!map")
  | [(path | join(".")), (tag | sub("!!", "")), (. | tostring)] | join(" ")' "$ROOT/values.yaml")
check "values.yaml holds telemetry values" "$([[ "${#LEAVES[@]}" -gt 0 ]] && echo 0 || echo 1)"

# A service switch shows only while the switch of its signal is on, so the base
# render has every switch on.
ALL_ON=()
for leaf in "${LEAVES[@]}"; do
  read -r path tag _ <<< "$leaf"
  if [[ "$tag" == bool && "$path" != telemetry.disabled ]]; then
    ALL_ON+=(--set "$path=true")
  fi
done
BASE=$(settings "${ALL_ON[@]}")
check "two renders with the same values are equal" "$([[ "$BASE" == "$(settings "${ALL_ON[@]}")" ]] && echo 0 || echo 1)"

for leaf in "${LEAVES[@]}"; do
  read -r path tag _ <<< "$leaf"
  case "$tag" in
    bool) [[ "$path" == telemetry.disabled ]] && probe=true || probe=false ;;
    int | float) probe=0.37 ;;
    *) probe=probe.example.test:1 ;;
  esac
  check "$path" "$([[ "$BASE" != "$(settings "${ALL_ON[@]}" --set "$path=$probe")" ]] && echo 0 || echo 1)"
done

echo ""
echo "=== The dashboard and the BFF agree on the browser spans ==="
browser_case() {
  local desc="$1" want="$2" out js
  shift 2
  out=$(settings "$@")
  js=$(yq -N 'select(.data."telemetry-config.js" != null) | .data."telemetry-config.js"' <<< "$out")
  check "$desc: the dashboard has tracesEnabled $want" "$(grep -q "tracesEnabled: $want," <<< "$js" && echo 0 || echo 1)"
  check "$desc: the BFF has VARROA_BROWSER_TRACES_ENABLED $want" \
    "$([[ "$(env_value "$out" VARROA_BROWSER_TRACES_ENABLED)" == "$want" ]] && echo 0 || echo 1)"
}
browser_case "collector set" true
browser_case "no collector" false --set telemetry.endpoint=
browser_case "telemetry disabled" false --set telemetry.disabled=true
browser_case "all traces off" false --set telemetry.traces.enabled=false
browser_case "dashboard traces off" false --set telemetry.services.frontend.traces.enabled=false

echo ""
echo "=== The operator gets the mite variables only with a collector ==="
MITE=$(env_value "$(settings)" VARROA_MITE_TELEMETRY_ENV)
WANT='{"OTEL_EXPORTER_OTLP_ENDPOINT":"otel.example.test:4317","OTEL_LOGS_ENABLED":"true","OTEL_LOG_LEVEL":"info","OTEL_METRICS_ENABLED":"true","OTEL_RESOURCE_ATTRIBUTES":"deployment.environment=,cluster.name=","OTEL_TRACES_ENABLED":"false","OTEL_TRACES_SAMPLER_RATIO":"0.1"}'
GOT=$(yq -p=json -o=json -I=0 'map({"key": .name, "value": .value}) | from_entries | sort_keys(.)' <<< "$MITE")
check "the mite variables follow telemetry.services.mite" "$([[ "$GOT" == "$WANT" ]] && echo 0 || echo 1)"
for off in telemetry.endpoint= telemetry.disabled=true; do
  OUT=$(settings --set "$off")
  for name in VARROA_MITE_TELEMETRY_ENV VARROA_NETWORKPOLICY_TELEMETRY_EGRESS; do
    check "$off: no $name" "$([[ -z "$(env_value "$OUT" "$name")" ]] && echo 0 || echo 1)"
  done
done

echo ""
echo "=== Each component that exports reaches the collector ==="
NETPOL=$(helm template "$ROOT" "${COMMON[@]}" "${COMPONENTS[@]}" "${COLLECTOR[@]}" --set networkPolicy.enabled=true \
  --set-string 'networkPolicy.telemetryEgress.cidrs={10.1.2.3/32}' \
  --set-string 'networkPolicy.clientMetadataEgress.cidrs={198.51.100.7/32}')
for policy in operator gateway bff recorder updatecenter agentrunner; do
  GOT=$(yq -N -o=json -I=0 'select(.kind == "NetworkPolicy" and .metadata.name == "release-name-np-'"$policy"'")
    | .spec.egress[] | select(.to[0].ipBlock.cidr == "10.1.2.3/32") | .ports | map(.port)' <<< "$NETPOL")
  check "np-$policy allows the collector on 4317 and 4318" "$([[ "$GOT" == "[4317,4318]" ]] && echo 0 || echo 1)"
done
GOT=$(env_value "$NETPOL" VARROA_NETWORKPOLICY_TELEMETRY_EGRESS)
check "the operator gets the collector address for the cell policies" \
  "$([[ "$GOT" == '{"cidrs":["10.1.2.3/32"],"ports":[4317,4318]}' ]] && echo 0 || echo 1)"

echo ""
if [[ "$failures" -gt 0 ]]; then
  echo "FAILED: $failures assertion(s)"
  exit 1
fi
echo "PASSED"
