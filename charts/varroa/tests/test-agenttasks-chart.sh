#!/usr/bin/env bash
# =============================================================================
# Golden render test: the agentTasks feature
# =============================================================================
# Verifies the guard, the feature signal on the three Deployments, the
# agenttasks rules of the three ClusterRoles in both namespace modes, the
# NATS grants of the start stream, of the sandbox verbs, and of the token
# subject, the operator's path to Agent Substrate, and its token endpoint.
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
out=$(helm template "$ROOT" "${COMMON[@]}" "${ENABLED[@]}" -s templates/bff/deployment.yaml)
equals "bff gets no canary host by default" "$(env "$out" VARROA_AGENT_TASKS_PROBE_CANARY_HOST)" '""'
out=$(helm template "$ROOT" "${COMMON[@]}" "${ENABLED[@]}" --set agentTasks.probe.privateCanaryHost=private.example.test -s templates/bff/deployment.yaml)
equals "bff gets the set canary host" "$(env "$out" VARROA_AGENT_TASKS_PROBE_CANARY_HOST)" '"private.example.test"'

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
    grep -o '"[^"]*agent_\{0,1\}\(tasks\|bundles\)[^"]*"' | tr -d '"' | sort || true
}
# shellcheck disable=SC2016 # the subjects hold a literal dollar sign
BFF_GRANTS='$JS.API.CONSUMER.CREATE.OBJ_varroa_agent_bundles.>
$JS.API.CONSUMER.DELETE.OBJ_varroa_agent_bundles.>
$JS.API.STREAM.CREATE.OBJ_varroa_agent_bundles
$JS.API.STREAM.INFO.OBJ_varroa_agent_bundles
$JS.API.STREAM.MSG.GET.OBJ_varroa_agent_bundles
$JS.API.STREAM.PURGE.OBJ_varroa_agent_bundles
$JS.API.STREAM.UPDATE.OBJ_varroa_agent_bundles
$JS.FC.OBJ_varroa_agent_bundles.>
$O.varroa_agent_bundles.>
$JS.API.STREAM.CREATE.varroa_agent_tasks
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
# shellcheck disable=SC2016 # the subjects hold a literal dollar sign
OPERATOR_GRANTS='$JS.API.CONSUMER.CREATE.OBJ_varroa_agent_bundles.>
$JS.API.CONSUMER.DELETE.OBJ_varroa_agent_bundles.>
$JS.API.STREAM.INFO.OBJ_varroa_agent_bundles
$JS.API.STREAM.MSG.GET.OBJ_varroa_agent_bundles
$JS.FC.OBJ_varroa_agent_bundles.>
agenttasks.token'
equals "operator only reads the bundle bucket" "$(grants operator "${ENABLED[@]}" | LC_ALL=C sort)" "$(LC_ALL=C sort <<< "$OPERATOR_GRANTS")"
for user in gateway recorder; do
  equals "$user holds no task or bundle grant" "$(grants "$user" "${ENABLED[@]}")" ""
done
for verb in bundlecheck pullrequest; do
  equals "agent runner publishes forge.$verb" "$(helm template "$ROOT" "${COMMON[@]}" "${ENABLED[@]}" -s templates/nats-auth-config.yaml |
    awk -F'"' -v want="operator.*.forge.$verb" '/^ *user: "/ { user=$2 } $2 == want { print user }' | grep -c agentrunner)" 1
done
equals "bff owns the start stream and the bundle bucket" "$(grants bff "${ENABLED[@]}" | LC_ALL=C sort)" "$(LC_ALL=C sort <<< "$BFF_GRANTS")"
equals "agent runner reads the start stream" "$(grants agentrunner "${ENABLED[@]}" | LC_ALL=C sort)" "$(LC_ALL=C sort <<< "$RUNNER_GRANTS")"
out=$(helm template "$ROOT" "${COMMON[@]}" "${RUNNER[@]}" -s templates/nats-auth-config.yaml)
rc=0; grep -q 'agenttasks.start\|varroa_agent_tasks\|varroa_agent_bundles\|forge.bundlecheck' <<< "$out" && rc=1 || true
check "no start stream, bucket, or bundle check grant with the feature off" "$rc"
equals "agent runner publishes no pull request with the feature off" \
  "$(awk -F'"' '/^ *user: "/ { user=$2 } user == "agentrunner" && $2 == "operator.*.forge.pullrequest"' <<< "$out")" ""

echo ""
echo "=== bundles ==="
SIZES=(--set agentTasks.maxBundleBytes=67108864 --set agentTasks.bundles.maxBytes=4294967296)
for component in operator bff; do
  out=$(helm template "$ROOT" "${COMMON[@]}" "${ENABLED[@]}" -s "templates/$component/deployment.yaml")
  equals "$component gets the default bundle limit" "$(env "$out" VARROA_AGENT_TASKS_MAX_BUNDLE_BYTES)" '"33554432"'
  out=$(helm template "$ROOT" "${COMMON[@]}" "${ENABLED[@]}" "${SIZES[@]}" -s "templates/$component/deployment.yaml")
  equals "$component gets the set bundle limit" "$(env "$out" VARROA_AGENT_TASKS_MAX_BUNDLE_BYTES)" '"67108864"'
done
equals "bff gets the set bucket limit" "$(env "$out" VARROA_AGENT_TASKS_BUNDLES_MAX_BYTES)" '"4294967296"'
out=$(helm template "$ROOT" "${COMMON[@]}" "${ENABLED[@]}" -s templates/operator/deployment.yaml)
equals "operator gets the work directory" "$(env "$out" VARROA_AGENT_TASKS_WORK_DIR)" "/var/run/varroa/taskwork"
equals "operator mounts the work directory" "$(grep -c 'mountPath: /var/run/varroa/taskwork' <<< "$out")" 1
equals "the work directory has a size limit" "$(grep -A2 'name: taskwork$' <<< "$out" | sed -n 's/^ *sizeLimit: //p')" 2Gi
out=$(helm template "$ROOT" "${COMMON[@]}" "${RUNNER[@]}" -s templates/operator/deployment.yaml)
equals "no work directory with the feature off" "$(grep -c taskwork <<< "$out" || true)" 0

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

# forgeUsers prints the users that may use a forge verb of the agent tasks by name.
forgeUsers() {
  helm template "$ROOT" "${COMMON[@]}" "$@" -s templates/nats-auth-config.yaml |
    awk -F'"' '/^ *user: "/ { user=$2 } /"operator\.\*\.forge\.(permission|pullinfo|review)"/ { print user, $2 }'
}
equals "only the agent runner reads the permission and the pull request" "$(forgeUsers "${ENABLED[@]}")" \
  "$(printf 'agentrunner operator.*.forge.%s\n' permission pullinfo)"
equals "no such forge grant with the feature off" "$(forgeUsers "${RUNNER[@]}")" ""

echo ""
echo "=== token endpoint ==="
# tokenUsers prints the users and the lists that hold the token subject.
tokenUsers() {
  helm template "$ROOT" "${COMMON[@]}" "$@" -s templates/nats-auth-config.yaml |
    awk -F'"' '/^ *user: "/ { user=$2 } /publish: \[/ { list="publish" } /subscribe: \[/ { list="subscribe" } /"agenttasks\.token"/ { print user, list }'
}
equals "only the operator publishes agenttasks.token" "$(tokenUsers "${ENABLED[@]}")" $'operator publish\nagentrunner subscribe'
equals "no token grant with the feature off" "$(tokenUsers "${RUNNER[@]}")" ""

out=$(helm template rel "$ROOT" --namespace varroa-ns "${COMMON[@]}" "${ENABLED[@]}" -s templates/operator/service-tasks.yaml)
equals "the token Service has the name of the token URL" "$(sed -n 's/^  name: //p' <<< "$out")" rel-operator-tasks
equals "the token Service has the port 8444" "$(sed -n 's/^ *port: //p' <<< "$out")" 8444
equals "the token Service selects the operator" "$(sed -n '/selector:/,$ s/^ *app.kubernetes.io\/component: //p' <<< "$out")" varroa-operator
port=$(sed -n 's/^ *targetPort: //p' <<< "$out")
out=$(helm template rel "$ROOT" --namespace varroa-ns "${COMMON[@]}" "${ENABLED[@]}" -s templates/operator/deployment.yaml)
equals "the operator container has the port of the Service" "$(grep -A1 "name: $port\$" <<< "$out" | sed -n 's/^ *containerPort: //p')" 8444
equals "operator gets the name of the token Service" "$(env "$out" VARROA_AGENT_TASKS_TOKEN_SERVICE)" '"rel-operator-tasks.varroa-ns.svc"'
equals "operator writes the trust bundle by default" "$(env "$out" VARROA_AGENT_TASKS_MANAGE_TRUST_BUNDLE)" '"1"'
rc=0; helm template "$ROOT" "${COMMON[@]}" "${RUNNER[@]}" | grep -q 'operator-tasks\|tasks-token\|clustertrustbundles\|atenet-egress' && rc=1 || true
check "no token Service, port, or trust bundle rule with the feature off" "$rc"

# tokenIngress prints the operator ingress rule of the token port.
tokenIngress() {
  helm template "$ROOT" "${COMMON[@]}" "$@" --set networkPolicy.enabled=true --set "networkPolicy.clientMetadataEgress.cidrs={0.0.0.0/0}" -s templates/networkpolicy.yaml |
    awk '/^---/ { op=0 } /name: release-name-np-operator$/ { op=1 } /^  egress:/ { op=0 } op' | grep -B4 -A4 "app: atenet-egress" | tr -d ' ' || true
}
equals "the operator takes token requests from the egress gateway" "$(tokenIngress "${ENABLED[@]}" "${SUBSTRATE[@]}")" \
  $'matchLabels:\nkubernetes.io/metadata.name:sandbox-system\npodSelector:\nmatchLabels:\napp:atenet-egress\nports:\n-protocol:TCP\nport:8444'
equals "no token ingress with the feature off" "$(tokenIngress "${RUNNER[@]}")" ""

echo ""
echo "=== memory of the operator ==="
# memoryLimit prints the memory limit of the operator container.
memoryLimit() {
  helm template "$ROOT" "${COMMON[@]}" "$@" -s templates/operator/deployment.yaml |
    awk '/^          resources:/ { on=1; next } on && /^          [^ ]/ { on=0 } on && /limits:/ { l=1 } on && /requests:/ { l=0 } l && /memory:/ { print $2 }'
}
equals "the operator gets memory for git" "$(memoryLimit "${ENABLED[@]}")" 1536Mi
equals "an empty value keeps the limit of the operator" "$(memoryLimit "${ENABLED[@]}" --set agentTasks.bundles.operatorMemoryLimit= --set operator.resources.limits.memory=700Mi)" 700Mi
equals "the feature off keeps the limit of the operator" "$(memoryLimit "${RUNNER[@]}")" 512Mi
equals "a higher own limit stays" "$(memoryLimit "${ENABLED[@]}" --set operator.resources.limits.memory=4Gi --set operator.resources.requests.memory=2Gi)" 4Gi
equals "a lower own limit stays" "$(memoryLimit "${ENABLED[@]}" --set operator.resources.limits.memory=1Gi)" 1Gi
equals "an absent limit gets memory for git" "$(memoryLimit "${ENABLED[@]}" --set operator.resources.limits.memory=null)" 1536Mi
equals "an own request with no limit gets no limit" "$(memoryLimit "${ENABLED[@]}" --set operator.resources.limits=null --set operator.resources.requests.memory=2Gi)" ""
equals "no resources get memory for git" "$(memoryLimit "${ENABLED[@]}" --set operator.resources=null)" 1536Mi
rc=0; helm template "$ROOT" "${COMMON[@]}" "${ENABLED[@]}" --set agentTasks.maxBundleBytes=67108865 >/dev/null 2>&1 && rc=1 || true
check "a bundle limit above 64 MiB fails" "$rc"

echo ""
echo "=== trust bundle ==="
# bundleRules prints the names and the verbs of each trust bundle rule.
bundleRules() {
  helm template "$ROOT" "${COMMON[@]}" "$@" -s templates/operator/clusterrole.yaml |
    awk '/resources: \["clustertrustbundles"\]/ { on=1; next } on && /apiGroups|#|^[^ ]/ { on=0 } on { sub(/^ */, ""); print }'
}
equals "operator writes only its own trust bundle" "$(bundleRules "${ENABLED[@]}")" \
  $'verbs: ["get", "list", "watch", "create"]\nresourceNames: ["atenet-token-exchange-ca"]\nverbs: ["update", "patch"]'
equals "no trust bundle rule with manageTrustBundle=false" \
  "$(bundleRules "${ENABLED[@]}" --set agentTasks.substrate.manageTrustBundle=false)" ""
out=$(helm template "$ROOT" "${COMMON[@]}" "${ENABLED[@]}" --set agentTasks.substrate.manageTrustBundle=false -s templates/operator/deployment.yaml)
equals "operator writes no trust bundle with manageTrustBundle=false" "$(env "$out" VARROA_AGENT_TASKS_MANAGE_TRUST_BUNDLE)" '"0"'

echo ""
if [[ "$failures" -gt 0 ]]; then
  echo "FAILED: $failures assertion(s)"
  exit 1
fi
echo "PASSED"
