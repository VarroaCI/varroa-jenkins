#!/usr/bin/env bash
# Render-assertion test for the "use" right on ServiceAccounts. The operator
# grants "use" on each permitted ServiceAccount to a tenant cloud, so it must
# hold the right itself: in the ClusterRole in default mode, and in the
# per-namespace Role in scoped mode.
set -euo pipefail

CHART_DIR="$(cd "$(dirname "$0")/.." && pwd)"
COMMON=(--set auth.oidc.clientSecret=x --set auth.oidc.clientId=x
        --set global.domain=example.com --set bff.oidcClientSecret=x
        --set auth.dashboardUrl=https://example.com)

fail() { echo "FAIL: $*" >&2; exit 1; }

# holds_use RENDER KIND NAME NAMESPACE succeeds when a matching object grants "use".
holds_use() {
  echo "$1" | yq eval-all "
    select(.kind==\"$2\" and (.metadata.name|test(\"$3\")) and (.metadata.namespace // \"\")==\"$4\")
    | .rules[] | select((.resources // [])[]==\"serviceaccounts\") | .verbs[]" - \
    | grep -qx use
}

# --- Default mode ---
default_render="$(helm template t "$CHART_DIR" -n rel "${COMMON[@]}")"
holds_use "$default_render" ClusterRole '^t-varroa-operator$' "" \
  || fail "default: operator ClusterRole missing use on serviceaccounts"

# --- Scoped mode ---
scoped_render="$(helm template t "$CHART_DIR" -n rel "${COMMON[@]}" --set 'managedNamespaces={tenant-a,tenant-b}')"
if echo "$scoped_render" | yq eval-all '
  select(.kind=="ClusterRole") | .rules[] | select((.resources // [])[]=="serviceaccounts") | .verbs[]' - \
  | grep -qx use; then
  fail "scoped: no ClusterRole may grant use on serviceaccounts when managedNamespaces is set"
fi
for ns in rel tenant-a tenant-b; do
  holds_use "$scoped_render" Role '^t-varroa-operator-managed$' "$ns" \
    || fail "scoped: operator Role missing use on serviceaccounts in ns=$ns"
done

echo "PASS: operator use right on serviceaccounts renders correctly in default and scoped modes"
