#!/usr/bin/env bash
# =============================================================================
# Golden render test: the secrets engine chart surface
# =============================================================================
# Verifies the three settings that fail the render, the SecretsEngine object, the
# signal and the grants of the operator, and that no other workload gets the
# signal or a grant.
# =============================================================================
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
SECRET="--set auth.oidc.clientSecret=test"
URL="--set auth.dashboardUrl=https://varroa.example.test"
# The mode oidc always needs auth.dashboardUrl, so the cases with none use local.
LOCAL="$SECRET --set auth.mode=local --set auth.bffUrl=https://bff.example.test"
STORE="--set recordStore.enabled=true"
ENGINE="--set secretsEngine.enabled=true"
ADDRESS="--set secretsEngine.openbao.address=http://engine.secrets.svc:8200"
HIVE="-f $ROOT/values-hive.yaml --set cluster.name=member-b --set bus.url=nats://bus.example.test:4222
  --set recordStore.enabled=true --set recordStore.postgres.mode=external
  --set recordStore.postgres.external.existingSecret=rs-dsn"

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

# refuses renders with the arguments, and expects a failure with one text.
refuses() {
  local desc="$1" text="$2" out
  shift 2
  if out=$(helm template "$ROOT" "$@" 2>&1); then
    check "$desc" 1
    return
  fi
  local rc=0
  grep -qF -- "$text" <<< "$out" || { rc=1; tail -3 <<< "$out"; }
  check "$desc" "$rc"
}

render() {
  helm template "$ROOT" "$@" 2>/dev/null || { echo "FAIL: helm template $*" >&2; exit 1; }
}

echo "=== Secrets engine chart golden render assertions ==="

echo "--- (a) Settings that fail the render ---"
# shellcheck disable=SC2086
{
  refuses "the engine needs the record store" \
    "secretsEngine.enabled needs recordStore.enabled. The recorder signs the identity of each read." \
    $SECRET $URL $ENGINE $ADDRESS --set recordStore.enabled=false
  refuses "an engine with no address fails in full mode" "secretsEngine.openbao.address is required." \
    $SECRET $URL $STORE $ENGINE
  refuses "an engine with no address fails in hive mode" "secretsEngine.openbao.address is required." \
    $HIVE $ENGINE
  refuses "full mode needs an issuer or a dashboard URL" \
    "secretsEngine.identity.issuer needs a value when auth.dashboardUrl is empty." \
    $LOCAL $STORE $ENGINE $ADDRESS
}

echo "--- (b) The object, the signal, and the grants ---"
# shellcheck disable=SC2086
ON=$(render $SECRET $URL $STORE $ENGINE $ADDRESS)
OBJECT=$(yq 'select(.kind == "SecretsEngine")' <<< "$ON")
rc=0; [[ "$(yq '.metadata.name' <<< "$OBJECT")" == main ]] || rc=1
check "the object has the name main" "$rc"
WANT='{"audience":"varroa","openbao":{"address":"http://engine.secrets.svc:8200","authMount":"jwt"}}'
GOT=$(yq -o=json -I=0 '.spec' <<< "$OBJECT")
rc=0; [[ "$GOT" == "$WANT" ]] || { rc=1; echo "    $GOT"; }
check "the object holds the default values" "$rc"

# signals prints each workload that gets the signal.
signals() {
  yq -N 'select(.kind == "Deployment" or .kind == "StatefulSet")
    | select(.spec.template.spec.containers[].env[] | select(.name == "VARROA_SECRETS_ENGINE" and .value == "1"))
    | .metadata.name' <<< "$1"
}
rc=0; [[ "$(signals "$ON")" == *operator && "$(signals "$ON" | wc -l)" == 1 ]] || { rc=1; signals "$ON"; }
check "only the operator gets the signal" "$rc"

# grants prints role, resource, and verbs of each grant on the kind.
grants() {
  yq -N 'select(.kind == "ClusterRole" or .kind == "Role") | .metadata.name as $n | .rules[]
    | select(.resources[] | test("^secretsengines")) | $n + " " + .resources[0] + " " + (.verbs | join(","))' <<< "$1"
}
rc=0
[[ "$(grants "$ON" | cut -d' ' -f2-)" == $'secretsengines get,list,watch\nsecretsengines/status update,patch' ]] || rc=1
[[ "$(grants "$ON" | cut -d' ' -f1 | sort -u)" == *operator* ]] || rc=1
[[ "$(grants "$ON" | cut -d' ' -f1 | sort -u | wc -l)" == 1 ]] || rc=1
[[ "$rc" == 0 ]] || grants "$ON"
check "only the operator role holds the grants" "$rc"

# shellcheck disable=SC2086
ALL=$(render $LOCAL $STORE $ENGINE --set secretsEngine.name=second --set secretsEngine.audience=builds \
  --set secretsEngine.identity.issuer=https://varroa.example.test/api/v1/identity \
  --set secretsEngine.openbao.address=https://engine.example.test:8200 --set secretsEngine.openbao.authMount=jwt-ci \
  --set secretsEngine.openbao.namespace=ci --set-string secretsEngine.openbao.caBundle=pem \
  --set 'secretsEngine.openbao.kvMounts[0].path=kv' --set 'secretsEngine.openbao.kvMounts[0].version=2' \
  --set 'secretsEngine.egress.cidrs={192.0.2.7/32}')
WANT='{"audience":"builds","egress":{"cidrs":["192.0.2.7/32"]},"openbao":{"address":"https://engine.example.test:8200","authMount":"jwt-ci","caBundle":"pem","namespace":"ci","kvMounts":[{"path":"kv","version":2}]}}'
GOT=$(yq -o=json -I=0 'select(.kind == "SecretsEngine") | .spec' <<< "$ALL")
rc=0; [[ "$GOT" == "$WANT" ]] || { rc=1; echo "    $GOT"; }
check "each value reaches the object, and an issuer replaces the dashboard URL" "$rc"

echo "--- (c) A hive member ---"
# shellcheck disable=SC2086
MEMBER=$(render $HIVE $ENGINE $ADDRESS)
rc=0; [[ "$(yq 'select(.kind == "SecretsEngine") | .metadata.name' <<< "$MEMBER")" == main ]] || rc=1
[[ "$(signals "$MEMBER")" == *operator ]] || rc=1
check "a member needs no issuer, and gets the object and the signal" "$rc"

echo ""
if [[ "$failures" -gt 0 ]]; then
  echo "FAILED: $failures assertion(s)"
  exit 1
fi
echo "PASSED"
