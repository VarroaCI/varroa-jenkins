#!/usr/bin/env bash
# Render-assertion test for the two reads of ingresses. The operator lists the
# ingresses of all namespaces for the ingress host check, so it holds a
# cluster-wide list in every mode. The BFF reads one live ingress by name for
# the overlay preview, so it holds get and no list.
set -euo pipefail

CHART_DIR="$(cd "$(dirname "$0")/.." && pwd)"
COMMON=(--set auth.oidc.clientSecret=x --set auth.oidc.clientId=x
        --set global.domain=example.com --set bff.oidcClientSecret=x
        --set auth.dashboardUrl=https://example.com)
HIVE=(-f "$CHART_DIR/values-hive.yaml" --set cluster.name=member-b
      --set bus.url=tls://nats.example.com:4222)

fail() { echo "FAIL: $*" >&2; exit 1; }

# verbs RENDER KIND NAME NAMESPACE prints the ingress verbs, sorted, on one line.
# NAMESPACE is empty for a ClusterRole.
verbs() {
  KIND="$2" NAME="$3" NS="$4" yq eval-all '
    select(.kind == strenv(KIND) and (.metadata.name | test(strenv(NAME)))
      and ((.metadata.namespace // "") == strenv(NS)))
    | .rules[] | select(.resources[] == "ingresses") | .verbs[]' - <<<"$1" \
    | grep -v '^---$' | sort | paste -sd' ' -
}

expect() { # WHAT GOT WANT
  [ "$2" = "$3" ] || fail "$1: ingress verbs are \"$2\", want \"$3\""
}

ALL="create delete get list patch update watch"
default_render="$(helm template t "$CHART_DIR" "${COMMON[@]}")"
scoped_render="$(helm template t "$CHART_DIR" "${COMMON[@]}" --set 'managedNamespaces={tenant-a,tenant-b}')"
hive_render="$(helm template t "$CHART_DIR" "${COMMON[@]}" "${HIVE[@]}" --set 'managedNamespaces={tenant-a}')"

expect "default: operator ClusterRole" "$(verbs "$default_render" ClusterRole varroa-operator "")" "$ALL"
expect "default: BFF ClusterRole" "$(verbs "$default_render" ClusterRole varroa-bff "")" "get"

expect "scoped: operator ClusterRole" "$(verbs "$scoped_render" ClusterRole varroa-operator "")" "list"
expect "scoped: BFF ClusterRole" "$(verbs "$scoped_render" ClusterRole varroa-bff "")" ""
for ns in default tenant-a tenant-b; do
  expect "scoped: BFF Role in $ns" "$(verbs "$scoped_render" Role varroa-bff "$ns")" "get"
done

expect "scoped hive: operator ClusterRole" "$(verbs "$hive_render" ClusterRole varroa-operator "")" "list"

echo "PASS: the operator lists ingresses in every mode, and the BFF only gets them by name"
