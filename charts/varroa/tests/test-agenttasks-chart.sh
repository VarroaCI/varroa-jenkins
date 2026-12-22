#!/usr/bin/env bash
# =============================================================================
# Golden render test: the agentTasks feature
# =============================================================================
# Verifies the guard, the feature signal on the three Deployments, and the
# agenttasks rules of the three ClusterRoles in both namespace modes.
# =============================================================================
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
COMMON=(--set auth.oidc.clientSecret=test --set auth.dashboardUrl=https://varroa.example.test)
RUNNER=(
  --set assistant.enabled=true
  --set recordStore.enabled=true
  --set agentRunner.enabled=true
)
DIGEST="sha256:$(printf '0%.0s' {1..64})"
ENABLED=(
  "${RUNNER[@]}"
  --set agentTasks.enabled=true
  --set "agentTasks.shim.image=registry.example.test/shim@$DIGEST"
)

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

# refuses renders the chart with the given flags. It passes when the render
# fails and the error holds each of the comma-separated texts.
refuses() {
  local desc="$1" texts="$2" out rc=0 text
  shift 2
  if out=$(helm template "$ROOT" "${COMMON[@]}" "$@" 2>&1 >/dev/null); then
    rc=1
  fi
  IFS=',' read -ra want <<< "$texts"
  for text in "${want[@]}"; do
    grep -qF -- "$text" <<< "$out" || rc=1
  done
  check "$desc" "$rc"
}

# verbs prints the verbs of the rule for one resource of a ClusterRole template.
verbs() {
  local template="$1" resource="$2"
  shift 2
  helm template "$ROOT" "${COMMON[@]}" "$@" -s "templates/$template/clusterrole.yaml" |
    awk -v want="resources: [\"$resource\"]" 'index($0, want) { getline; sub(/^ *verbs: /, ""); print }'
}

equals() {
  local desc="$1" got="$2" want="$3"
  if [[ "$got" == "$want" ]]; then
    check "$desc" 0
  else
    echo "    got '$got', want '$want'"
    check "$desc" 1
  fi
}

echo "=== agentTasks guard ==="
refuses "agentTasks.enabled refuses agentRunner.enabled=false" "agentTasks.enabled,agentRunner.enabled" \
  "${ENABLED[@]}" --set agentRunner.enabled=false
refuses "agentTasks.enabled refuses mode=hive" "agentTasks.enabled,mode=hive" \
  -f "$ROOT/values-hive.yaml" --set cluster.name=member-b --set bus.url=nats://bus.example.test:4222 \
  --set agentTasks.enabled=true --set "agentTasks.shim.image=registry.example.test/shim@$DIGEST"
refuses "agentTasks.enabled refuses an empty shim image" "agentTasks.shim.image" \
  "${RUNNER[@]}" --set agentTasks.enabled=true
refuses "agentTasks.enabled refuses a shim image with a tag" "agentTasks.shim.image" \
  "${ENABLED[@]}" --set agentTasks.shim.image=registry.example.test/shim:v1

echo ""
echo "=== feature signal ==="
for component in operator bff agentrunner; do
  out=$(helm template "$ROOT" "${COMMON[@]}" "${ENABLED[@]}" -s "templates/$component/deployment.yaml")
  equals "$component gets VARROA_AGENT_TASKS=1" \
    "$(grep -A1 'name: VARROA_AGENT_TASKS$' <<< "$out" | tail -1 | tr -d ' ')" 'value:"1"'
  out=$(helm template "$ROOT" "${COMMON[@]}" "${RUNNER[@]}" -s "templates/$component/deployment.yaml")
  rc=0; grep -q 'AGENT_TASKS' <<< "$out" && rc=1 || true
  check "$component gets no signal with the feature off" "$rc"
done

echo ""
echo "=== RBAC ==="
READ='["get", "list", "watch"]'
WRITE='["get", "list", "watch", "create", "update", "patch", "delete"]'
for mode in "all namespaces" "managed namespaces"; do
  flags=("${ENABLED[@]}")
  if [[ "$mode" == "managed namespaces" ]]; then
    flags+=(--set 'managedNamespaces={ns-a}')
  fi
  equals "operator reads and writes agenttasks ($mode)" "$(verbs operator agenttasks "${flags[@]}")" "$WRITE"
  equals "bff only reads agenttasks ($mode)" "$(verbs bff agenttasks "${flags[@]}")" "$READ"
  equals "agent runner only reads agenttasks ($mode)" "$(verbs agentrunner agenttasks "${flags[@]}")" "$READ"
  equals "agent runner writes the agenttasks status ($mode)" "$(verbs agentrunner agenttasks/status "${flags[@]}")" '["update", "patch"]'
done
for component in operator bff agentrunner; do
  equals "$component has no agenttasks rule with the feature off" "$(verbs "$component" agenttasks "${RUNNER[@]}")" ""
done

echo ""
if [[ "$failures" -gt 0 ]]; then
  echo "FAILED: $failures assertion(s)"
  exit 1
fi
echo "PASSED"
