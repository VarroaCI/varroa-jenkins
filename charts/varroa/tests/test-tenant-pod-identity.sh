#!/usr/bin/env bash
# Render-assertion test for the admission policy that refuses a tenant pod with
# a ServiceAccount outside the list, and a pod in the release namespace. It checks
# the policy and its binding in the default, scoped, and hive renders.
set -euo pipefail

CHART_DIR="$(cd "$(dirname "$0")/.." && pwd)"
COMMON=(--set auth.oidc.clientSecret=x --set auth.oidc.clientId=x
        --set global.domain=example.com --set bff.oidcClientSecret=x
        --set auth.dashboardUrl=https://example.com)

fail() { echo "FAIL: $*" >&2; exit 1; }

# check LABEL NAMESPACE RENDER checks one policy and one binding of the render.
check() {
  local label="$1" ns="$2" render="$3" name="rel-tenant-pod-identity"
  local policy binding
  policy="$(echo "$render" | yq eval-all "select(.kind==\"ValidatingAdmissionPolicy\" and .metadata.name==\"$name\")" -)"
  binding="$(echo "$render" | yq eval-all "select(.kind==\"ValidatingAdmissionPolicyBinding\" and .metadata.name==\"$name\")" -)"
  [ -n "$policy" ] || fail "$label: no ValidatingAdmissionPolicy $name"
  [ -n "$binding" ] || fail "$label: no ValidatingAdmissionPolicyBinding $name"

  [ "$(echo "$policy" | yq '.spec.failurePolicy')" = "Fail" ] || fail "$label: failurePolicy is not Fail"
  echo "$policy" | yq '.spec.matchConditions[].expression' \
    | grep -qxF "request.userInfo.username.startsWith('system:serviceaccount:$ns:varroa-cloud-')" \
    || fail "$label: match condition does not name namespace $ns"
  [ "$(echo "$policy" | yq '.spec.validations[0].expression')" = "request.namespace != '$ns'" ] \
    || fail "$label: first validation does not refuse namespace $ns"
  [ "$(echo "$policy" | yq -o=json -I=0 '.spec.matchConstraints.resourceRules')" = \
    '[{"apiGroups":[""],"apiVersions":["v1"],"operations":["CREATE"],"resources":["pods"]}]' ] \
    || fail "$label: resourceRules is not one rule for CREATE on pods"
  [ "$(echo "$policy" | yq '.spec.validations | length')" = "2" ] || fail "$label: validations count is not 2"
  [ "$(echo "$policy" | yq '.spec.matchConditions | length')" = "1" ] || fail "$label: matchConditions count is not 1"
  [ "$(echo "$binding" | yq '.spec.policyName')" = "$name" ] || fail "$label: binding policyName is not $name"
  [ "$(echo "$binding" | yq '.spec.validationActions[0]')" = "Deny" ] || fail "$label: validationActions is not Deny"
  echo "ok: $label"
}

check "default" ns-one "$(helm template rel "$CHART_DIR" -n ns-one "${COMMON[@]}")"
check "scoped" ns-one "$(helm template rel "$CHART_DIR" -n ns-one "${COMMON[@]}" --set 'managedNamespaces={tenant-a}')"
check "hive" ns-two "$(helm template rel "$CHART_DIR" -n ns-two -f "$CHART_DIR/values-hive.yaml" "${COMMON[@]}" --set cluster.name=member-b --set bus.url=nats://h:4222)"

echo "PASS: admission policy renders in default, scoped, and hive modes"
