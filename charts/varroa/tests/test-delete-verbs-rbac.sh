#!/usr/bin/env bash
# =============================================================================
# Golden render test: the delete verb of each kind that Varroa deletes
# =============================================================================
# The operator runs the cluster-routed deletes. The BFF runs the others.
# The test renders the default, scoped, and hive modes. A hive has no BFF.
# TestChartRolesGrantEveryDelete (internal/crdstore) reads the delete calls in
# the Go source and fails when a role template lacks the verb for a new kind.
# =============================================================================
set -euo pipefail

CHART_DIR="$(cd "$(dirname "$0")/.." && pwd)"
COMMON=(--set auth.oidc.clientSecret=x --set auth.dashboardUrl=https://example.com)

OPERATOR_KINDS=(controllers composedbundles catalogsources catalogitems
  jenkinsroles jenkinsrolebindings jenkinsversionprofiles varroarolebindings
  groups broodoperations broodschedules)
BFF_KINDS=(users groups tenants runners varroaroles varroarolebindings
  jenkinsrolebindings)

failures=0

# assert_delete <mode> <role> <render> <resource>...
assert_delete() {
  local mode="$1" role="$2" render="$3" granted resource
  shift 3
  granted="$(ROLE="t-$role" yq eval-all '
    select(.kind == "ClusterRole" and .metadata.name == strenv(ROLE))
    | .rules[]
    | select(.apiGroups[] == "varroa.dev")
    | select(.verbs[] == "delete")
    | .resources[]' - <<< "$render")"
  for resource in "$@"; do
    if grep -qx -- "$resource" <<< "$granted"; then
      echo "  PASS: $mode: $role deletes $resource"
    else
      echo "  FAIL: $mode: $role has no delete verb on $resource"
      failures=$((failures + 1))
    fi
  done
}

default_render="$(helm template t "$CHART_DIR" "${COMMON[@]}")"
scoped_render="$(helm template t "$CHART_DIR" "${COMMON[@]}" --set 'managedNamespaces={tenant-a}')"
hive_render="$(helm template t "$CHART_DIR" -f "$CHART_DIR/values-hive.yaml" "${COMMON[@]}" \
  --set cluster.name=member-b --set bus.url=nats://h:4222)"

assert_delete default varroa-operator "$default_render" "${OPERATOR_KINDS[@]}"
assert_delete default varroa-bff "$default_render" "${BFF_KINDS[@]}"
assert_delete scoped varroa-operator "$scoped_render" "${OPERATOR_KINDS[@]}"
assert_delete scoped varroa-bff "$scoped_render" "${BFF_KINDS[@]}"
assert_delete hive varroa-operator "$hive_render" "${OPERATOR_KINDS[@]}"

if [[ "$failures" -ne 0 ]]; then
  echo "=== $failures ASSERTION(S) FAILED ==="
  exit 1
fi
echo "=== ALL ASSERTIONS PASSED ==="
