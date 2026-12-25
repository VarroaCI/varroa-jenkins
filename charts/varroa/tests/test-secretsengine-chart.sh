#!/usr/bin/env bash
# =============================================================================
# Golden render test: the secrets engine chart surface
# =============================================================================
# Verifies the four settings that fail the render, the SecretsEngine object, the
# signal and the grants of the operator and the BFF, the issuer, and that no other
# workload gets the signal or a grant.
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
  # An origin can be the issuer of a sign-in, and the engine would trust its keys.
  for issuer in https://varroa.example.test https://api/v1/identity https://varroa.example.test/api/v1/identity/ \
    https://a@varroa.example.test/api/v1/identity varroa.example.test/api/v1/identity; do
    refuses "the issuer $issuer fails" \
      "secretsEngine.identity.issuer must be an http or https URL that ends with /api/v1/identity." \
      $SECRET $URL $STORE $ENGINE $ADDRESS --set secretsEngine.identity.issuer=$issuer
  done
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
rc=0; [[ "$(signals "$ON" | sed 's/.*varroa-//' | sort | xargs)" == "bff operator" ]] || { rc=1; signals "$ON"; }
check "only the operator and the BFF get the signal" "$rc"

# grants prints role, resource, and verbs of each grant on the kind.
grants() {
  yq -N 'select(.kind == "ClusterRole" or .kind == "Role") | .metadata.name as $n | .rules[]
    | select(.resources[] | test("^secretsengines")) | $n + " " + .resources[0] + " " + (.verbs | join(","))' <<< "$1"
}
WANT=$'bff secretsengines get,list,watch\noperator secretsengines get,list,watch\noperator secretsengines/status update,patch'
rc=0; [[ "$(grants "$ON" | sed 's/.*varroa-//' | sort)" == "$WANT" ]] || { rc=1; grants "$ON"; }
check "the operator reads and patches, and the BFF only reads" "$rc"

# issuers prints each workload with the issuer that it gets.
issuers() {
  yq -N 'select(.kind == "Deployment" or .kind == "StatefulSet") | .metadata.name as $n
    | .spec.template.spec.containers[].env[] | select(.name == "VARROA_IDENTITY_ISSUER") | $n + " " + .value' <<< "$1" | sed 's/.*varroa-//'
}
rc=0; [[ "$(issuers "$ON")" == "operator https://varroa.example.test/api/v1/identity" ]] || { rc=1; issuers "$ON"; }
check "the issuer comes from the dashboard URL, and only the operator gets it" "$rc"
# shellcheck disable=SC2086
SLASH=$(render $SECRET --set auth.dashboardUrl=https://varroa.example.test/ $STORE $ENGINE $ADDRESS)
rc=0; [[ "$(issuers "$SLASH")" == "operator https://varroa.example.test/api/v1/identity" ]] || { rc=1; issuers "$SLASH"; }
check "a slash at the end of the dashboard URL gives one slash in the issuer" "$rc"

# shellcheck disable=SC2086
ALL=$(render $LOCAL $STORE $ENGINE --set secretsEngine.name=second --set secretsEngine.audience=builds \
  --set secretsEngine.identity.issuer=https://identity.example.test/varroa/api/v1/identity \
  --set secretsEngine.openbao.address=https://engine.example.test:8200 --set secretsEngine.openbao.authMount=jwt-ci \
  --set secretsEngine.openbao.namespace=ci --set-string secretsEngine.openbao.caBundle=pem \
  --set 'secretsEngine.openbao.kvMounts[0].path=kv' --set 'secretsEngine.openbao.kvMounts[0].version=2' \
  --set 'secretsEngine.egress.cidrs={192.0.2.7/32}')
WANT='{"audience":"builds","egress":{"cidrs":["192.0.2.7/32"]},"openbao":{"address":"https://engine.example.test:8200","authMount":"jwt-ci","caBundle":"pem","namespace":"ci","kvMounts":[{"path":"kv","version":2}]}}'
GOT=$(yq -o=json -I=0 'select(.kind == "SecretsEngine") | .spec' <<< "$ALL")
rc=0; [[ "$GOT" == "$WANT" ]] || { rc=1; echo "    $GOT"; }
check "each value reaches the object" "$rc"
rc=0; [[ "$(issuers "$ALL")" == "operator https://identity.example.test/varroa/api/v1/identity" ]] || { rc=1; issuers "$ALL"; }
check "an issuer replaces the dashboard URL" "$rc"

echo "--- (c) A hive member ---"
# shellcheck disable=SC2086
MEMBER=$(render $HIVE $ENGINE $ADDRESS)
rc=0; [[ "$(yq 'select(.kind == "SecretsEngine") | .metadata.name' <<< "$MEMBER")" == main ]] || rc=1
[[ "$(signals "$MEMBER")" == *operator ]] || rc=1
check "a member needs no issuer, and gets the object and the signal" "$rc"
rc=0; [[ -z "$(issuers "$MEMBER")" ]] || { rc=1; issuers "$MEMBER"; }
check "a member gets no issuer, so its operator makes no key" "$rc"

echo ""
if [[ "$failures" -gt 0 ]]; then
  echo "FAILED: $failures assertion(s)"
  exit 1
fi
echo "PASSED"
