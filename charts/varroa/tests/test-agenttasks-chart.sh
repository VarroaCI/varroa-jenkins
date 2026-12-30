#!/usr/bin/env bash
# =============================================================================
# Golden render test: the agentTasks feature
# =============================================================================
# Verifies the guard, the feature signal on the five Deployments, the
# agenttasks rules of the three ClusterRoles in both namespace modes, the
# NATS grants of the start stream, of the sandbox verbs, of the token subject,
# and of the pipeline subjects, the operator's path to Agent Substrate, its token endpoint, and the
# Calico policy of the Substrate egress gateway.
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
for component in operator bff agentrunner gateway recorder; do
  out=$(helm template "$ROOT" "${COMMON[@]}" "${ENABLED[@]}" -s "templates/$component/deployment.yaml")
  equals "$component gets VARROA_AGENT_TASKS=1" \
    "$(grep -A1 'name: VARROA_AGENT_TASKS$' <<< "$out" | tail -1 | tr -d ' ')" 'value:"1"'
  out=$(helm template "$ROOT" "${COMMON[@]}" "${RUNNER[@]}" -s "templates/$component/deployment.yaml")
  rc=0; grep -q 'AGENT_TASKS' <<< "$out" && rc=1 || true
  check "$component gets no signal with the feature off" "$rc"
done
out=$(helm template "$ROOT" "${COMMON[@]}" "${RUNNER[@]}")
rc=0; grep -q 'VARROA_AGENT_TASKS' <<< "$out" && rc=1 || true
check "no component gets the signal with the feature off" "$rc"

echo ""
echo "=== rule values ==="
# env prints the value of one environment variable of a rendered Deployment.
env() { grep -A1 "name: $2\$" <<< "$1" | sed -n 's/^ *value: //p'; }
VALUES=(
  --set agentTasks.maxTasksPerTenant=7 --set agentTasks.maxTimeout=90m
  --set-string agentTasks.limits.cpu=3 --set agentTasks.limits.memory=8Gi
  --set 'agentTasks.reach.allowedInternalHosts={models.svc,db.svc}'
)
for component in operator bff agentrunner gateway recorder; do
  out=$(helm template "$ROOT" "${COMMON[@]}" "${ENABLED[@]}" -s "templates/$component/deployment.yaml")
  equals "$component gets the default task limit" "$(env "$out" VARROA_AGENT_TASKS_MAX_PER_TENANT)" '"20"'
  equals "$component gets the default timeout" "$(env "$out" VARROA_AGENT_TASKS_MAX_TIMEOUT)" '"4h"'
  equals "$component gets the default CPU maximum" "$(env "$out" VARROA_AGENT_TASKS_MAX_CPU)" '"2"'
  equals "$component gets the default memory maximum" "$(env "$out" VARROA_AGENT_TASKS_MAX_MEMORY)" '"4Gi"'
  equals "$component gets no internal host by default" "$(env "$out" VARROA_AGENT_TASKS_ALLOWED_INTERNAL_HOSTS)" '""'
  # The gateway checks no task spec, so it needs no dashboard host.
  if [[ "$component" != gateway ]]; then
    equals "$component gets one dashboard URL" "$(env "$out" VARROA_DASHBOARD_URL)" '"https://varroa.example.test"'
  fi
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
agenttasks.start.>
agenttasks.conflict.>'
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
equals "gateway holds no task or bundle grant" "$(grants gateway "${ENABLED[@]}")" ""
equals "recorder publishes only the pipeline subjects" "$(grants recorder "${ENABLED[@]}")" "agenttasks.pipeline.>"
for verb in bundlecheck pullrequest pullupdate reviewinfo mergecheck; do
  equals "agent runner publishes forge.$verb" "$(helm template "$ROOT" "${COMMON[@]}" "${ENABLED[@]}" -s templates/nats-auth-config.yaml |
    awk -F'"' -v want="operator.*.forge.$verb" '/^ *user: "/ { user=$2 } $2 == want { print user }' | grep -c agentrunner)" 1
done
equals "bff owns the start stream and the bundle bucket" "$(grants bff "${ENABLED[@]}" | LC_ALL=C sort)" "$(LC_ALL=C sort <<< "$BFF_GRANTS")"
equals "agent runner reads the start stream" "$(grants agentrunner "${ENABLED[@]}" | LC_ALL=C sort)" "$(LC_ALL=C sort <<< "$RUNNER_GRANTS")"
out=$(helm template "$ROOT" "${COMMON[@]}" "${RUNNER[@]}" -s templates/nats-auth-config.yaml)
rc=0; grep -q 'agenttasks.start\|agenttasks.conflict\|varroa_agent_tasks\|varroa_agent_bundles\|forge.bundlecheck\|forge.mergecheck' <<< "$out" && rc=1 || true
check "no start stream, bucket, or bundle check grant with the feature off" "$rc"
equals "agent runner publishes no pull request with the feature off" \
  "$(awk -F'"' '/^ *user: "/ { user=$2 } user == "agentrunner" && $2 == "operator.*.forge.pullrequest"' <<< "$out")" ""
equals "agent runner publishes no pull update with the feature off" \
  "$(awk -F'"' '/^ *user: "/ { user=$2 } user == "agentrunner" && $2 == "operator.*.forge.pullupdate"' <<< "$out")" ""
equals "agent runner publishes no review read with the feature off" \
  "$(awk -F'"' '/^ *user: "/ { user=$2 } user == "agentrunner" && $2 == "operator.*.forge.reviewinfo"' <<< "$out")" ""
equals "agent runner publishes no merge check with the feature off" \
  "$(awk -F'"' '/^ *user: "/ { user=$2 } user == "agentrunner" && $2 == "operator.*.forge.mergecheck"' <<< "$out")" ""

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
echo "=== gateway egress policy ==="
CALICO=("${ENABLED[@]}" --set agentTasks.substrate.gatewayEgressPolicy.calico=true)
ALLOW=agentTasks.substrate.gatewayEgressPolicy.allow
# policies prints the kind and the namespace of each Calico object of a full render.
policies() {
  local out
  out=$(helm template rel "$ROOT" --namespace varroa-ns "${COMMON[@]}" "$@") || { echo "the render failed"; return; }
  awk '/^---/ { on=0 } /^apiVersion: projectcalico.org/ { on=1; print $2 } on && (/^kind: / || /^  namespace: /) { print $2 }' <<< "$out"
}
# rules prints one line for each egress rule of the policy, in the order of the render.
rules() {
  helm template rel "$ROOT" --namespace varroa-ns "${COMMON[@]}" "${CALICO[@]}" "$@" -s templates/agenttasks/gateway-egress-policy.yaml |
    awk '/^  egress:/ { on=1; next } !on || /^ *#/ || /destination:$/ { next }
      /^    - action: / { if (line) print line; line=$3; next }
      { sub(/^ */, ""); line = line " " $0 } END { print line }'
}
equals "no Calico policy by default" "$(policies)" ""
equals "no Calico policy without the calico value" "$(policies "${ENABLED[@]}")" ""
equals "no Calico policy with the feature off" "$(policies "${CALICO[@]}" --set agentTasks.enabled=false)" ""
equals "the Calico policy is in the Substrate namespace" "$(policies "${CALICO[@]}" "${SUBSTRATE[@]}")" \
  $'projectcalico.org/v3\nNetworkPolicy\nsandbox-system'
out=$(helm template rel "$ROOT" --namespace varroa-ns "${COMMON[@]}" "${CALICO[@]}")
equals "the Calico policy needs no networkPolicy.enabled" "$(grep -c '^kind: NetworkPolicy$' <<< "$out")" 1
rc=0; grep -q '^apiVersion: networking.k8s.io/v1$' <<< "$(grep -B1 '^kind: NetworkPolicy$' <<< "$out")" && rc=1 || true
check "no Kubernetes NetworkPolicy renders with it" "$rc"
out=$(helm template rel "$ROOT" --namespace varroa-ns "${COMMON[@]}" "${CALICO[@]}" -s templates/agenttasks/gateway-egress-policy.yaml)
for want in "  name: rel-atenet-egress-private-deny" "  namespace: ate-system" "  selector: app == 'atenet-egress'" "  order: 100" "  types: [Egress]"; do
  rc=0; grep -qxF -- "$want" <<< "$out" || rc=1
  check "the policy holds$want" "$rc"
done

META="namespaceSelector: kubernetes.io/metadata.name =="
FIRST="Allow protocol: UDP $META 'kube-system' selector: k8s-app == 'kube-dns' ports: [53]
Allow protocol: TCP $META 'kube-system' selector: k8s-app == 'kube-dns' ports: [53]
Allow $META 'ate-system'
Allow $META 'otel-system'
Allow protocol: TCP $META 'varroa-ns' selector: app.kubernetes.io/component == 'varroa-operator' && app.kubernetes.io/instance == 'rel' ports: [8444]"
V4='"0.0.0.0/8","10.0.0.0/8","100.64.0.0/10","169.254.0.0/16","172.16.0.0/12","192.0.0.0/24","192.168.0.0/16","198.18.0.0/15","240.0.0.0/4"'
V6='"64:ff9b::/96","64:ff9b:1::/48","fc00::/7","fe80::/10"'
LAST="Deny nets: [$V4]
Deny nets: [$V6]
Allow"
DENY=agentTasks.substrate.gatewayEgressPolicy.deny
equals "the rules have the fixed order" "$(rules)" "$FIRST"$'\n'"$LAST"
equals "the allow entries are above the deny rules" "$(rules \
  --set "${ALLOW}[0].namespace=ingress" --set "${ALLOW}[0].podSelector.app=proxy" --set "${ALLOW}[0].podSelector.tier=edge" \
  --set "${ALLOW}[0].ports={8443}" --set "${ALLOW}[1].cidr=192.168.10.20/32" --set "${ALLOW}[1].ports={443,3000}")" \
  "$FIRST
Allow protocol: TCP $META 'ingress' selector: app == 'proxy' && tier == 'edge' ports: [8443]
Allow protocol: TCP nets: [\"192.168.10.20/32\"] ports: [443,3000]
$LAST"

equals "the deny entries join the rule of their address family" \
  "$(rules --set "$DENY={203.0.113.0/24,2001:db8:1::/48,::/0}" --set "${ALLOW}[0].cidr=2001:db8:1::5/128" --set "${ALLOW}[0].ports={443}")" \
  "$FIRST
Allow protocol: TCP nets: [\"2001:db8:1::5/128\"] ports: [443]
Deny nets: [$V4,\"203.0.113.0/24\"]
Deny nets: [$V6,\"2001:db8:1::/48\",\"::/0\"]
Allow"
for bad in 203.0.113.0 203.0.113.0/33 203.0.113/24 256.0.113.0/24 203.0/113.0/24 10.0.0/0.8 2001:db8::/129 2001:db8::1::/64 2001:db8:1/48 pods; do
  refuses "the deny entry $bad is refused" "deny[0] is not an address range" "${CALICO[@]}" --set "$DENY={$bad}"
done
for bad in 192.168.10.20 10.0.0/0.8; do
  refuses "the allow cidr $bad is refused" "allow[0].cidr is not an address range" "${CALICO[@]}" --set "${ALLOW}[0].cidr=$bad" --set "${ALLOW}[0].ports={443}"
done
for wide in 0.0.0.0/0 10.0.0.0/7 ::/0 fc00::/15; do
  refuses "the allow cidr $wide is refused" "allow[0].cidr is too wide" "${CALICO[@]}" --set "${ALLOW}[0].cidr=$wide" --set "${ALLOW}[0].ports={443}"
done
for edge in 10.0.0.0/8 fd00::/16; do
  rc=0; grep -qF "nets: [\"$edge\"] ports: [443]" <<< "$(rules --set "${ALLOW}[0].cidr=$edge" --set "${ALLOW}[0].ports={443}")" || rc=1
  check "the allow cidr $edge renders" "$rc"
done

NAMED=(--set "${ALLOW}[0].namespace=ingress" --set "${ALLOW}[0].podSelector.app=proxy")
refuses "an entry without ports is refused" "allow[0] needs ports" "${CALICO[@]}" "${NAMED[@]}"
refuses "an entry with a port name is refused" "allow[0].ports must hold" "${CALICO[@]}" "${NAMED[@]}" --set "${ALLOW}[0].ports={https}"
refuses "an entry with both forms is refused" "allow[0] needs cidr" "${CALICO[@]}" "${NAMED[@]}" \
  --set "${ALLOW}[0].ports={443}" --set "${ALLOW}[0].cidr=192.168.10.20/32"
refuses "an entry with a namespace alone is refused" "allow[0] needs cidr" "${CALICO[@]}" \
  --set "${ALLOW}[0].namespace=ingress" --set "${ALLOW}[0].ports={443}"
refuses "a podSelector with matchLabels is refused" "podSelector must map" "${CALICO[@]}" \
  --set "${ALLOW}[0].namespace=ingress" --set "${ALLOW}[0].podSelector.matchLabels.app=proxy" --set "${ALLOW}[0].ports={443}"

# entry prints the JSON value of one allow entry with a namespace, a label key, and a label value.
entry() {
  printf '[{"namespace": "%s", "podSelector": {"%s": "%s"}, "ports": [443]}]' "$1" "$2" "$3"
}
L63=$(printf 'a%.0s' {1..63})
for bad in "x' || app != 'x" "" "proxy-" "a/b" "${L63}a"; do
  refuses "the label value \"$bad\" is refused" "allow[0].podSelector holds a value" "${CALICO[@]}" --set-json "$ALLOW=$(entry ingress app "$bad")"
done
for bad in "app == 'x' || app" "has(app)" "" "/app" "example.com/" "a/b/c" "Example.com/app" "a..b/app" "${L63}a"; do
  refuses "the label key \"$bad\" is refused" "allow[0].podSelector holds a key" "${CALICO[@]}" --set-json "$ALLOW=$(entry ingress "$bad" proxy)"
done
for bad in "x' || projectcalico.org/name != 'x" "Ingress" "a.b" "ingress-" "${L63}a"; do
  refuses "the namespace \"$bad\" is refused" "allow[0].namespace is not" "${CALICO[@]}" --set-json "$ALLOW=$(entry "$bad" app proxy)"
done
for good in "ingress app.kubernetes.io/name Traefik_1.x" "$L63 $L63 $L63" "0 a 1"; do
  read -r ns key value <<< "$good"
  rc=0; grep -qF "$META '$ns' selector: $key == '$value' ports: [443]" <<< "$(rules --set-json "$ALLOW=$(entry "$ns" "$key" "$value")")" || rc=1
  check "the entry with the label $key and the value $value renders" "$rc"
done

echo ""
echo "=== names of the Substrate namespaces ==="
NAMESPACE=agentTasks.substrate.namespace
TELEMETRY=agentTasks.substrate.telemetryNamespace
for bad in "x' || all() || y == 'x" "a b" $'ate-system\n' $'x\n  y: z' "Ate" "a.b" "ate-" "" "${L63}a"; do
  shown=${bad//$'\n'/\\n}
  refuses "the Substrate namespace \"$shown\" is refused" "$NAMESPACE is not a namespace name" "${ENABLED[@]}" --set-string "$NAMESPACE=$bad"
  refuses "the telemetry namespace \"$shown\" is refused" "$TELEMETRY is not a namespace name" "${CALICO[@]}" --set-string "$TELEMETRY=$bad"
done
for good in "$L63 a" "a $L63" "0-a 1a"; do
  read -r system telemetry <<< "$good"
  equals "the names $system and $telemetry render" \
    "$(rules --set-string "$NAMESPACE=$system" --set-string "$TELEMETRY=$telemetry" | sed -n 3,4p)" \
    "Allow $META '$system'"$'\n'"Allow $META '$telemetry'"
done
rc=0; helm template "$ROOT" "${COMMON[@]}" "${ENABLED[@]}" --set-string "$TELEMETRY=a b" >/dev/null 2>&1 || rc=1
check "the telemetry namespace is not checked without the Calico policy" "$rc"
rc=0; helm template "$ROOT" "${COMMON[@]}" "${RUNNER[@]}" --set-string "$NAMESPACE=a b" --set-string "$TELEMETRY=a b" >/dev/null 2>&1 || rc=1
check "no name is checked with the feature off" "$rc"

echo ""
if [[ "$failures" -gt 0 ]]; then
  echo "FAILED: $failures assertion(s)"
  exit 1
fi
echo "PASSED"
