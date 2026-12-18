#!/usr/bin/env bash
# =============================================================================
# Golden render test: the control-plane pods spread across nodes by default
# =============================================================================
# Verifies that:
#   - the operator, gateway, BFF, recorder, and agent runner pods each carry
#     one preferred pod anti-affinity term on kubernetes.io/hostname
#   - each term selects the pods of its own component only
#   - the default holds no required term, so a one-node cluster still schedules
#   - hive mode gives the operator and the gateway the same term
#   - <component>.affinity: null removes the default
#   - a user nodeAffinity keeps the default term
#   - <component>.affinity.podAntiAffinity: null removes the term only
#   - Dex, the frontend, and the update center get no default affinity
# =============================================================================
# No errexit: each assertion reads $? through check().
set -uo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
COMMON=(--set auth.oidc.clientSecret=test --set auth.dashboardUrl=https://varroa.example.test)
ALL=(--set recordStore.enabled=true --set assistant.enabled=true --set agentRunner.enabled=true
  --set updateCenter.enabled=true)
SPREAD=(varroa-operator varroa-gateway varroa-bff varroa-recorder varroa-agent)
TMP=$(mktemp -d)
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

# affinity_of <component> prints the pod affinity of the Deployment whose pod
# template carries that component label, as compact JSON ("null" when unset).
affinity_of() {
  yq -o=json -I=0 "select(.kind == \"Deployment\" and .spec.template.metadata.labels.\"app.kubernetes.io/component\" == \"$1\") | .spec.template.spec.affinity"
}

# default_term_ok <component> exits 0 when the affinity JSON on stdin holds
# exactly the default term for that component and nothing else.
default_term_ok() {
  python3 -c '
import json, sys
comp = sys.argv[1]
a = json.load(sys.stdin)
want = {"podAntiAffinity": {"preferredDuringSchedulingIgnoredDuringExecution": [{
    "weight": 100,
    "podAffinityTerm": {
        "topologyKey": "kubernetes.io/hostname",
        "labelSelector": {"matchLabels": {
            "app.kubernetes.io/name": "varroa",
            "app.kubernetes.io/component": comp}}}}]}}
sys.exit(0 if a == want else 1)
' "$1"
}

echo "=== 1. Default render: each component carries the default term ==="
RENDER=$(helm template "$ROOT" "${COMMON[@]}" "${ALL[@]}" 2>/dev/null) || {
  echo "FAIL: helm template (default) failed"; exit 1; }
for comp in "${SPREAD[@]}"; do
  rc=0; affinity_of "$comp" <<< "$RENDER" | default_term_ok "$comp" || rc=1
  check "$comp carries exactly the preferred hostname term and no required term" "$rc"
  # The selector must match the pod template labels, or the term spreads nothing.
  rc=0
  python3 -c '
import json, sys
labels = json.loads(sys.argv[1])
want = {"app.kubernetes.io/name": "varroa", "app.kubernetes.io/component": sys.argv[2]}
sys.exit(0 if all(labels.get(k) == v for k, v in want.items()) else 1)
' "$(yq -o=json -I=0 "select(.kind == \"Deployment\" and .spec.template.metadata.labels.\"app.kubernetes.io/component\" == \"$comp\") | .spec.template.metadata.labels" <<< "$RENDER")" "$comp" || rc=1
  check "$comp pod labels match the term selector" "$rc"
done
for comp in dex frontend varroa-updatecenter; do
  rc=0; [[ "$(affinity_of "$comp" <<< "$RENDER")" == "null" ]] || rc=1
  check "$comp carries no default affinity" "$rc"
done

echo ""
echo "=== 2. Hive render: the operator and the gateway carry the default term ==="
HIVE=$(helm template "$ROOT" -f "$ROOT/values-hive.yaml" --set cluster.name=x \
  --set bus.url=nats://h:4222 "${COMMON[@]}" 2>/dev/null) || {
  echo "FAIL: helm template (hive) failed"; exit 1; }
for comp in varroa-operator varroa-gateway; do
  rc=0; affinity_of "$comp" <<< "$HIVE" | default_term_ok "$comp" || rc=1
  check "hive $comp carries the default term" "$rc"
done

echo ""
echo "=== 3. Overrides ==="
OFF=$(helm template "$ROOT" "${COMMON[@]}" --set operator.affinity=null 2>/dev/null) || {
  echo "FAIL: helm template (operator.affinity=null) failed"; exit 1; }
rc=0; [[ "$(affinity_of varroa-operator <<< "$OFF")" == "null" ]] || rc=1
check "operator.affinity: null renders no operator affinity" "$rc"
rc=0; affinity_of varroa-gateway <<< "$OFF" | default_term_ok varroa-gateway || rc=1
check "operator.affinity: null leaves the gateway term" "$rc"

cat > "$TMP/node.yaml" <<'EOF'
operator:
  affinity:
    nodeAffinity:
      requiredDuringSchedulingIgnoredDuringExecution:
        nodeSelectorTerms:
          - matchExpressions:
              - key: example.test/pool
                operator: In
                values: [control-plane]
EOF
NODE=$(helm template "$ROOT" "${COMMON[@]}" -f "$TMP/node.yaml" 2>/dev/null) || {
  echo "FAIL: helm template (nodeAffinity) failed"; exit 1; }
rc=0
affinity_of varroa-operator <<< "$NODE" | python3 -c '
import json, sys
a = json.load(sys.stdin)
ok = (set(a) == {"nodeAffinity", "podAntiAffinity"}
      and a["podAntiAffinity"]["preferredDuringSchedulingIgnoredDuringExecution"][0]["podAffinityTerm"]["topologyKey"] == "kubernetes.io/hostname")
sys.exit(0 if ok else 1)
' || rc=1
check "a user nodeAffinity keeps the default operator term" "$rc"

NODEONLY=$(helm template "$ROOT" "${COMMON[@]}" -f "$TMP/node.yaml" \
  --set operator.affinity.podAntiAffinity=null 2>/dev/null) || {
  echo "FAIL: helm template (podAntiAffinity=null) failed"; exit 1; }
rc=0
affinity_of varroa-operator <<< "$NODEONLY" | python3 -c '
import json, sys
sys.exit(0 if set(json.load(sys.stdin)) == {"nodeAffinity"} else 1)
' || rc=1
check "operator.affinity.podAntiAffinity: null keeps only the user nodeAffinity" "$rc"

echo ""
if [[ "$failures" -gt 0 ]]; then
  echo "FAILED: $failures assertion(s)"
  exit 1
fi
echo "PASSED"
