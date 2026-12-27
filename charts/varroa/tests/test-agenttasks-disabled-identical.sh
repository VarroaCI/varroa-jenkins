#!/usr/bin/env bash
# =============================================================================
# Golden render test: a render without agent tasks holds nothing of the feature
# =============================================================================
# With agentTasks.enabled false, the render holds no agent task signal, rule,
# grant, volume, or object. That holds for the default values, and for a render
# with the agent runner on and every other agentTasks value set. Each text of the
# check must be in the render with the feature on, so a renamed text fails the
# test. When BASE_CHART names another chart directory
# (for example the chart of main), its masked render must equal this one byte
# for byte, for the default values and with the record store and the runner on. Per-render random values are masked first. The mask keeps each line, so
# an added or removed line fails the comparison.
# =============================================================================
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
COMMON="--set auth.oidc.clientSecret=test --set auth.dashboardUrl=https://varroa.example.test"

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

# mask replaces each per-render random value and keeps its line.
mask() {
  sed -E \
    -e 's|(dsn: "postgres://[^:]*:)[^@]*@|\1<masked>@|' \
    -e 's/\$2a\$[^"]*/<masked>/' \
    -e 's/((ca|tls)\.(crt|key): |password: |varroa\.dev\/nats-(tls|ca)-not-after: ).+/\1<masked>/' \
    -e 's/(secret: ").+/\1<masked>/' \
    -e 's/(key: )"?[A-Za-z0-9+\/=]{40,}"?$/\1<masked>/' \
    -e 's/(: )"?[A-Za-z0-9+\/=]{60,}"?$/\1<masked>/'
}

echo "=== Default render: agent tasks are absent ==="
RENDER=$(helm template "$ROOT" $COMMON 2>/dev/null) || { echo "FAIL: helm template (default) failed"; exit 1; }
MASKED=$(mask <<< "$RENDER")

# The two states of a chart that has each other component of the feature.
RUNNER="$COMMON --set assistant.enabled=true --set recordStore.enabled=true --set agentRunner.enabled=true --set networkPolicy.enabled=true --set networkPolicy.clientMetadataEgress.cidrs={0.0.0.0/0}"
# Every agentTasks value except enabled. Each part of the feature that a value turns on is on.
SET="--set agentTasks.maxTasksPerTenant=7 --set agentTasks.maxTimeout=90m --set agentTasks.maxBundleBytes=1048576
  --set-string agentTasks.limits.cpu=3 --set agentTasks.limits.memory=8Gi
  --set agentTasks.shim.image=registry.example.test/shim@sha256:$(printf '0%.0s' {1..64})
  --set agentTasks.substrate.namespace=sandbox-system --set agentTasks.substrate.telemetryNamespace=sandbox-telemetry
  --set agentTasks.substrate.atespace=tasks --set agentTasks.substrate.workerSelector.pool=varroa
  --set agentTasks.substrate.manageTrustBundle=true --set agentTasks.substrate.gatewayEgressPolicy.calico=true
  --set agentTasks.substrate.gatewayEgressPolicy.allow[0].cidr=192.168.10.20/32
  --set agentTasks.substrate.gatewayEgressPolicy.allow[0].ports={443}
  --set agentTasks.substrate.gatewayEgressPolicy.deny={203.0.113.0/24}
  --set agentTasks.reach.allowedInternalHosts={models.svc} --set agentTasks.probe.privateCanaryHost=private.example.test
  --set agentTasks.bundles.operatorMemoryLimit=1400Mi --set agentTasks.bundles.maxBytes=2097152"
OFF=$(helm template "$ROOT" $RUNNER 2>/dev/null | mask) || { echo "FAIL: helm template (runner) failed"; exit 1; }
OFF_SET=$(helm template "$ROOT" $RUNNER $SET 2>/dev/null | mask) || { echo "FAIL: helm template (values set) failed"; exit 1; }
ON=$(helm template "$ROOT" $RUNNER $SET --set agentTasks.enabled=true 2>/dev/null | mask) || { echo "FAIL: helm template (feature on) failed"; exit 1; }

for text in agenttask AGENT_TASKS agent_tasks agent_bundles 'agent tasks:' taskwork tasks-token operator-tasks \
  sandbox 'forge\.\(permission\|pullinfo\|bundlecheck\|pullrequest\|pullupdate\|reviewinfo\|mergecheck\)' agenttasks.conflict 'agenttasks\.pipeline\.' projectcalico atenet ate-api-server ate-idp-server podcert \
  clustertrustbundle private.example.test 1400Mi '203\.0\.113\.0/24'; do
  rc=0; grep -qi -- "$text" <<< "$ON" || rc=1
  check "$text is in the render with the feature on" "$rc"
  rc=0; grep -qi -- "$text" <<< "$MASKED" && rc=1 || true
  check "$text is not in the default render" "$rc"
  rc=0; grep -qi -- "$text" <<< "$OFF_SET" && rc=1 || true
  check "$text is not in the render with every other value set" "$rc"
done
rc=0; diff <(printf '%s\n' "$OFF") <(printf '%s\n' "$OFF_SET") | head -40 || rc=1
check "no agentTasks value has an effect while the feature is off" "$rc"

# sharedGrants prints the user, the list, and the subject of each grant of the feature
# that other parts of the chart name too.
sharedGrants() {
  awk -F'"' '/^ *user: "/ { user=$2 } /publish: \[/ { list="publish" } /subscribe: \[/ { list="subscribe" }
    (user == "recorder" && $2 ~ /^agentsessions\./) || (user == "agentrunner" && $2 ~ /^_INBOX_recorder\./) { print user, list, $2 }' <<< "$1"
}
RECORDER=$(helm template "$ROOT" $COMMON --set recordStore.enabled=true 2>/dev/null) || { echo "FAIL: helm template (record store) failed"; exit 1; }
rc=0; grep -qi 'agent_tasks\|agenttasks\.' <<< "$RECORDER" && rc=1 || true
check "the default render with the record store holds no signal and no task subject" "$rc"
rc=0; [[ -z "$(sharedGrants "$RECORDER")$(sharedGrants "$OFF_SET")" ]] || rc=1
check "the recorder reads no session notice, and the runner answers no recorder, with the feature off" "$rc"
rc=0; [[ "$(sharedGrants "$ON")" == $'agentrunner publish _INBOX_recorder.>\nrecorder subscribe agentsessions.>' ]] || { rc=1; sharedGrants "$ON"; }
check "the feature gives those two grants" "$rc"

# objects prints the kind and the name of each object of a render.
objects() {
  awk '/^---/ { kind="" } /^kind: / { kind=$2 } /^  name: / && kind != "" { print kind, $2; kind="" }' <<< "$1" | sort
}
ADDED=$(comm -13 <(objects "$OFF") <(objects "$ON"))
WANT=$'NetworkPolicy release-name-atenet-egress-private-deny\nService release-name-operator-tasks'
rc=0; [[ "$ADDED" == "$WANT" ]] || { rc=1; echo "    the feature adds: $ADDED"; }
check "the feature adds only the objects that this test names" "$rc"

if [[ -n "${BASE_CHART:-}" ]]; then
  echo ""
  echo "=== Masked render equals the base chart: $BASE_CHART ==="
  # equalsBase compares one masked render with the render of the base chart.
  equalsBase() {
    local desc="$1" values="$2" render="$3" base diff_out rc=0
    base=$(helm template release-name "$BASE_CHART" $values 2>/dev/null | mask) || { echo "FAIL: helm template (base) failed"; exit 1; }
    diff_out=$(mktemp)
    if ! diff <(printf '%s\n' "$base") <(printf '%s\n' "$render") > "$diff_out" 2>&1; then
      rc=1
      head -40 "$diff_out"
    fi
    rm -f "$diff_out"
    check "$desc" "$rc"
  }
  equalsBase "masked default render is byte-identical to the base render" "$COMMON" "$MASKED"
  equalsBase "masked render with the record store and the runner is byte-identical to the base render" "$RUNNER" "$OFF"
fi

echo ""
if [[ "$failures" -gt 0 ]]; then
  echo "FAILED: $failures assertion(s)"
  exit 1
fi
echo "PASSED"
