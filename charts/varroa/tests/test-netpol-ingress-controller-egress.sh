#!/usr/bin/env bash
# =============================================================================
# Golden render test: egress to the in-cluster ingress controller pods
# =============================================================================
# Calico matches an egress rule after kube-proxy rewrites a Service address
# to the pod address. A host behind the in-cluster ingress controller is
# therefore reached on the container port of the controller pod.
# networkPolicy.ingressControllerEgress adds one rule to the operator,
# gateway, BFF, Dex, recorder, and update-center policies. Its peer is
# networkPolicy.ingressControllerNamespaceSelector. Verifies that the rule
# is off by default, that it renders on exactly those policies when enabled,
# that hive mode keeps four policies, that a pinned egress set stays free of
# 0.0.0.0/0, and that an empty selector or an empty ports list fails.
# Guard: charts/varroa/templates/networkpolicy-guard.yaml.
# =============================================================================
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
COMMON="--set auth.oidc.clientSecret=test --set auth.dashboardUrl=http://example.com"
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT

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

# render: helm template into OUT, exit code into RC (failures do not abort).
render() {
  RC=0
  OUT=$(helm template "$ROOT" $COMMON "$@" 2>&1) || RC=$?
}

# policy_doc prints the rendered NetworkPolicy named release-name-$1.
policy_doc() {
  yq "select(.kind == \"NetworkPolicy\" and .metadata.name == \"release-name-$1\")" <<< "$OUT"
}

# ingress_ports prints the ports of the egress rules of one policy whose only
# peer is a namespaceSelector for the namespace in $2, as a JSON list. A
# policy that does not render prints [].
ingress_ports() {
  local policy="$1" ns="$2" doc
  doc=$(policy_doc "$policy")
  if [[ -z "$doc" ]]; then
    echo "[]"
    return
  fi
  yq -o=json -I=0 "[(.spec.egress // [])[]
    | select((.to | length) == 1 and .to[0].podSelector == null
        and .to[0].namespaceSelector.matchLabels.\"kubernetes.io/metadata.name\" == \"${ns}\")
    | .ports[] | .protocol + \"/\" + (.port | tostring)]" <<< "$doc"
}

# policy_names prints the name of each rendered NetworkPolicy.
policy_names() {
  yq 'select(.kind == "NetworkPolicy") | .metadata.name' <<< "$OUT" | grep -v '^---$'
}

echo "=== In-cluster ingress controller egress golden render assertions ==="

ALL=(--set networkPolicy.enabled=true --set recordStore.enabled=true
  --set updateCenter.enabled=true --set agentRunner.enabled=true
  --set assistant.enabled=true)
TRAEFIK=(--set networkPolicy.ingressControllerEgress.enabled=true
  --set-string 'networkPolicy.ingressControllerNamespaceSelector.kubernetes\.io/metadata\.name=traefik')
CARRIERS=(np-operator np-gateway np-bff np-dex np-recorder np-updatecenter)
OTHERS=(np-default-deny np-dns np-brood-schedule np-frontend np-nats np-nats-clients
  np-agentrunner np-recordstore-db)

# ---------------------------------------------------------------------------
# (1) Default: no policy carries the rule.
# ---------------------------------------------------------------------------
echo ""
echo "--- (1) default render ---"

render "${ALL[@]}"
check "networkPolicy.enabled with every component renders" "$RC"
grep -q 'ingressControllerEgress:' <<< "$OUT" && rc=1 || rc=0
check "default: no policy carries the ingress controller egress rule" "$rc"
for policy in "${CARRIERS[@]}"; do
  [[ "$(ingress_ports "$policy" ingress-nginx)" == "[]" ]] && rc=0 || rc=1
  check "default: $policy allows no egress to the ingress controller namespace" "$rc"
done

# ---------------------------------------------------------------------------
# (2) Enabled: the six control-plane policies carry the rule, no other does.
# ---------------------------------------------------------------------------
echo ""
echo "--- (2) enabled with a traefik selector ---"

render "${ALL[@]}" "${TRAEFIK[@]}"
check "enabled with a traefik selector renders" "$RC"
for policy in "${CARRIERS[@]}"; do
  got=$(ingress_ports "$policy" traefik)
  [[ "$got" == '["TCP/443","TCP/8443"]' ]] && rc=0 || rc=1
  check "$policy allows the traefik namespace on TCP 443 and 8443 (got $got)" "$rc"
done
for policy in "${OTHERS[@]}"; do
  policy_names | grep -qx "release-name-$policy" && rc=0 || rc=1
  check "$policy renders" "$rc"
  [[ "$(ingress_ports "$policy" traefik)" == "[]" ]] && rc=0 || rc=1
  check "$policy carries no ingress controller egress rule" "$rc"
done

# The operator gets the same value for the cell policies.
OP_ENV=$(yq 'select(.kind == "Deployment" and .metadata.name == "release-name-varroa-operator")
  | .spec.template.spec.containers[0].env[]
  | select(.name == "VARROA_NETWORKPOLICY_INGRESS_CONTROLLER_EGRESS") | .value' <<< "$OUT")
if python3 -c '
import json, sys
v = json.load(sys.stdin)
assert v == {"enabled": True, "namespaceSelector": {"kubernetes.io/metadata.name": "traefik"}, "ports": [443, 8443]}, v
' <<< "$OP_ENV" > /dev/null 2>&1; then rc=0; else rc=1; fi
check "operator env carries the enabled value, the selector, and the ports (got $OP_ENV)" "$rc"

# ---------------------------------------------------------------------------
# (3) Explicit ports replace the default list.
# ---------------------------------------------------------------------------
echo ""
echo "--- (3) explicit ports ---"

cat > "$TMP/ports.yaml" <<'EOF'
networkPolicy:
  ingressControllerEgress:
    ports: [8443, 2222]
EOF
render --set networkPolicy.enabled=true "${TRAEFIK[@]}" -f "$TMP/ports.yaml"
check "enabled with explicit ports renders" "$RC"
got=$(ingress_ports np-operator traefik)
[[ "$got" == '["TCP/8443","TCP/2222"]' ]] && rc=0 || rc=1
check "np-operator carries exactly the explicit ports (got $got)" "$rc"

# ---------------------------------------------------------------------------
# (4) A pinned egress set stays closed with the rule on.
# ---------------------------------------------------------------------------
echo ""
echo "--- (4) pinned egress set ---"

render --set networkPolicy.enabled=true "${TRAEFIK[@]}" \
  --set-string 'networkPolicy.apiServerEgress.cidrs={192.0.2.1/32}' \
  --set-string 'networkPolicy.gitEgress.cidrs={198.51.100.7/32}' \
  --set-string 'networkPolicy.dexConnectorEgress.cidrs={203.0.113.5/32}'
check "pinned set with the rule on renders" "$RC"
for policy in np-operator np-bff np-gateway np-dex; do
  policy_doc "$policy" | grep -q 'cidr: 0.0.0.0/0' && rc=1 || rc=0
  check "$policy has no 0.0.0.0/0" "$rc"
  [[ "$(ingress_ports "$policy" traefik)" == '["TCP/443","TCP/8443"]' ]] && rc=0 || rc=1
  check "$policy still reaches the traefik namespace" "$rc"
done

# ---------------------------------------------------------------------------
# (5) Hive mode: the operator and the gateway carry the rule; four policies.
# ---------------------------------------------------------------------------
echo ""
echo "--- (5) hive mode ---"

render -f "$ROOT/values-hive.yaml" --set cluster.name=test \
  --set networkPolicy.enabled=true --set bus.url=tls://core.example:4222 \
  --set-string 'networkPolicy.coreNatsEgress.cidrs={192.0.2.10/32}' "${TRAEFIK[@]}"
check "hive with the rule on renders" "$RC"
count=$(policy_names | wc -l | tr -d ' ')
[[ "$count" == 4 ]] && rc=0 || rc=1
check "hive renders exactly four policies (got $count)" "$rc"
for policy in np-operator np-gateway; do
  [[ "$(ingress_ports "$policy" traefik)" == '["TCP/443","TCP/8443"]' ]] && rc=0 || rc=1
  check "hive: $policy reaches the traefik namespace" "$rc"
done

# ---------------------------------------------------------------------------
# (6) Fail closed: an empty ports list or an empty selector fails the render.
# ---------------------------------------------------------------------------
echo ""
echo "--- (6) fail closed ---"

cat > "$TMP/empty-ports.yaml" <<'EOF'
networkPolicy:
  ingressControllerEgress:
    enabled: true
    ports: []
EOF
render --set networkPolicy.enabled=true -f "$TMP/empty-ports.yaml"
check "enabled with empty ports fails" "$([[ "$RC" -ne 0 ]] && echo 0 || echo 1)"
grep -q 'networkPolicy.ingressControllerEgress.ports must not be empty' <<< "$OUT" && rc=0 || rc=1
check "empty ports failure names ingressControllerEgress.ports" "$rc"

cat > "$TMP/off-empty-ports.yaml" <<'EOF'
networkPolicy:
  ingressControllerEgress:
    enabled: false
    ports: []
EOF
render --set networkPolicy.enabled=true -f "$TMP/off-empty-ports.yaml"
check "disabled with empty ports renders" "$RC"

# Helm merges a {} override into the default map, so only null empties it.
render --set networkPolicy.enabled=true --set networkPolicy.ingressControllerEgress.enabled=true \
  --set networkPolicy.ingressControllerNamespaceSelector=null
check "enabled with an empty selector fails" "$([[ "$RC" -ne 0 ]] && echo 0 || echo 1)"
grep -q 'networkPolicy.ingressControllerNamespaceSelector must name the ingress controller namespace' <<< "$OUT" && rc=0 || rc=1
check "empty selector failure names ingressControllerNamespaceSelector" "$rc"

echo ""
if [[ "$failures" -eq 0 ]]; then
  echo "=== ALL ASSERTIONS PASSED ==="
else
  echo "=== $failures ASSERTION(S) FAILED ==="
fi
exit "$failures"
