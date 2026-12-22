#!/usr/bin/env bash
# =============================================================================
# Golden render test: the agentTasks feature
# =============================================================================
# Verifies the guard, the feature signal on the three Deployments, the
# agenttasks rules of the three ClusterRoles in both namespace modes, the
# NATS grants of the start stream and of the sandbox verbs, and the operator's
# path to Agent Substrate.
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
echo "=== rule values ==="
# env prints the value of one environment variable of a rendered Deployment.
env() { grep -A1 "name: $2\$" <<< "$1" | sed -n 's/^ *value: //p'; }
VALUES=(
  --set agentTasks.maxTasksPerTenant=7 --set agentTasks.maxTimeout=90m
  --set-string agentTasks.limits.cpu=3 --set agentTasks.limits.memory=8Gi
  --set 'agentTasks.reach.allowedInternalHosts={models.svc,db.svc}'
)
for component in operator bff agentrunner; do
  out=$(helm template "$ROOT" "${COMMON[@]}" "${ENABLED[@]}" -s "templates/$component/deployment.yaml")
  equals "$component gets the default task limit" "$(env "$out" VARROA_AGENT_TASKS_MAX_PER_TENANT)" '"20"'
  equals "$component gets the default timeout" "$(env "$out" VARROA_AGENT_TASKS_MAX_TIMEOUT)" '"4h"'
  equals "$component gets the default CPU maximum" "$(env "$out" VARROA_AGENT_TASKS_MAX_CPU)" '"2"'
  equals "$component gets the default memory maximum" "$(env "$out" VARROA_AGENT_TASKS_MAX_MEMORY)" '"4Gi"'
  equals "$component gets no internal host by default" "$(env "$out" VARROA_AGENT_TASKS_ALLOWED_INTERNAL_HOSTS)" '""'
  equals "$component gets one dashboard URL" "$(env "$out" VARROA_DASHBOARD_URL)" '"https://varroa.example.test"'
  out=$(helm template "$ROOT" "${COMMON[@]}" "${ENABLED[@]}" "${VALUES[@]}" -s "templates/$component/deployment.yaml")
  equals "$component gets the set task limit" "$(env "$out" VARROA_AGENT_TASKS_MAX_PER_TENANT)" '"7"'
  equals "$component gets the set timeout" "$(env "$out" VARROA_AGENT_TASKS_MAX_TIMEOUT)" '"90m"'
  equals "$component gets the set CPU maximum" "$(env "$out" VARROA_AGENT_TASKS_MAX_CPU)" '"3"'
  equals "$component gets the set memory maximum" "$(env "$out" VARROA_AGENT_TASKS_MAX_MEMORY)" '"8Gi"'
  equals "$component gets the set internal hosts" "$(env "$out" VARROA_AGENT_TASKS_ALLOWED_INTERNAL_HOSTS)" '"models.svc,db.svc"'
done
for component in operator agentrunner; do
  out=$(helm template "$ROOT" "${COMMON[@]}" "${RUNNER[@]}" -s "templates/$component/deployment.yaml")
  equals "$component gets no dashboard URL with the feature off" "$(env "$out" VARROA_DASHBOARD_URL)" ""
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
echo "=== NATS grants ==="
# grants prints the agent task subjects that one NATS user can publish.
grants() {
  local user="$1"
  shift
  helm template "$ROOT" "${COMMON[@]}" "$@" -s templates/nats-auth-config.yaml |
    awk -v want="user: \"$user\"" '/^ *user: "/ { on = index($0, want) } on && /subscribe: \[/ { on = 0 } on' |
    grep -o '"[^"]*agent_\{0,1\}tasks[^"]*"' | tr -d '"' | sort || true
}
# shellcheck disable=SC2016 # the subjects hold a literal dollar sign
BFF_GRANTS='$JS.API.STREAM.CREATE.varroa_agent_tasks
$JS.API.STREAM.INFO.varroa_agent_tasks
$JS.API.STREAM.UPDATE.varroa_agent_tasks
agenttasks.start.>'
# shellcheck disable=SC2016 # the subjects hold a literal dollar sign
RUNNER_GRANTS='$JS.ACK.varroa_agent_tasks.>
$JS.API.CONSUMER.CREATE.varroa_agent_tasks.>
$JS.API.CONSUMER.DURABLE.CREATE.varroa_agent_tasks.>
$JS.API.CONSUMER.INFO.varroa_agent_tasks.>
$JS.API.CONSUMER.MSG.NEXT.varroa_agent_tasks.>
$JS.API.STREAM.INFO.varroa_agent_tasks
agenttasks.start.>'
equals "bff owns the start stream" "$(grants bff "${ENABLED[@]}" | LC_ALL=C sort)" "$(LC_ALL=C sort <<< "$BFF_GRANTS")"
equals "agent runner reads the start stream" "$(grants agentrunner "${ENABLED[@]}" | LC_ALL=C sort)" "$(LC_ALL=C sort <<< "$RUNNER_GRANTS")"
out=$(helm template "$ROOT" "${COMMON[@]}" "${RUNNER[@]}" -s templates/nats-auth-config.yaml)
rc=0; grep -q 'agenttasks.start\|varroa_agent_tasks' <<< "$out" && rc=1 || true
check "no start stream grant with the feature off" "$rc"

echo ""
echo "=== Agent Substrate ==="
SUBSTRATE=(--set agentTasks.substrate.namespace=sandbox-system --set agentTasks.substrate.atespace=tasks
  --set agentTasks.substrate.workerSelector.pool=varroa)
out=$(helm template rel "$ROOT" --namespace varroa-ns "${COMMON[@]}" "${ENABLED[@]}" "${SUBSTRATE[@]}" -s templates/operator/deployment.yaml)
equals "operator gets the shim image" "$(env "$out" VARROA_AGENT_TASKS_SHIM_IMAGE)" "\"registry.example.test/shim@$DIGEST\""
equals "operator gets the Substrate namespace" "$(env "$out" VARROA_AGENT_TASKS_SUBSTRATE_NAMESPACE)" '"sandbox-system"'
equals "operator gets the atespace" "$(env "$out" VARROA_AGENT_TASKS_SUBSTRATE_ATESPACE)" '"tasks"'
equals "operator gets the worker selector" "$(env "$out" VARROA_AGENT_TASKS_SUBSTRATE_WORKER_SELECTOR)" '"{\"pool\":\"varroa\"}"'
equals "operator gets the token URL" "$(env "$out" VARROA_AGENT_TASKS_TOKEN_URL)" '"https://rel-operator-tasks.varroa-ns.svc:8444/v1/token"'
equals "the token audience is the API name" "$(grep 'audience:' <<< "$out" | tr -d ' ')" 'audience:"api.sandbox-system.svc"'
rc=0; grep -A5 'signerName: servicedns.podcert.ate.dev/identity' <<< "$out" | grep -q 'optional: true' || rc=1
check "the trust bundle is optional" "$rc"
rc=0; grep -q 'mountPath: /var/run/varroa/substrate' <<< "$out" || rc=1
check "operator mounts the Substrate volume" "$rc"

# egress prints the peers and the ports of one Substrate workload.
egress() {
  helm template "$ROOT" "${COMMON[@]}" "$@" --set networkPolicy.enabled=true --set "networkPolicy.clientMetadataEgress.cidrs={0.0.0.0/0}" -s templates/networkpolicy.yaml |
    awk '/^---/ { op=0 } /name: release-name-np-operator$/ { op=1 } op' | grep -B4 -A4 "app: ate-" | tr -d ' ' || true
}
out=$(egress "${ENABLED[@]}" "${SUBSTRATE[@]}")
for want in app:ate-api-server port:443 app:ate-idp-server port:8443 kubernetes.io/metadata.name:sandbox-system; do
  rc=0; grep -qx -- "$want" <<< "$out" || rc=1
  check "operator egress holds $want" "$rc"
done
equals "no Substrate egress with the feature off" "$(egress "${RUNNER[@]}")" ""
out=$(helm template "$ROOT" "${COMMON[@]}" "${RUNNER[@]}" -s templates/operator/deployment.yaml)
rc=0; grep -q 'podcert.ate.dev\|varroa/substrate' <<< "$out" && rc=1 || true
check "no Substrate volume with the feature off" "$rc"

# natsUsers prints the users that may use a sandbox subject by name.
natsUsers() {
  helm template "$ROOT" "${COMMON[@]}" "$@" -s templates/nats-auth-config.yaml |
    awk -F'"' '/^ *user: "/ { user=$2 } /\.sandbox\./ { print user, $2 }'
}
equals "only the agent runner publishes the sandbox verbs" "$(natsUsers "${ENABLED[@]}")" \
  "$(printf 'agentrunner operator.*.sandbox.%s\n' status start get stop)"
equals "no sandbox grant with the feature off" "$(natsUsers "${RUNNER[@]}")" ""

echo ""
if [[ "$failures" -gt 0 ]]; then
  echo "FAILED: $failures assertion(s)"
  exit 1
fi
echo "PASSED"
