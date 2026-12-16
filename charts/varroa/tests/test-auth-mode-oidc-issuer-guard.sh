#!/usr/bin/env bash
# Render-assertion test for the auth.mode value and the OIDC issuer guard.
# A full-mode release with the BFF in oidc mode needs an OIDC issuer, because
# the BFF builds no authentication provider without one. auth.mode accepts
# only oidc, ldap, and local.
set -euo pipefail

CHART_DIR="$(cd "$(dirname "$0")/.." && pwd)"
DASH=(--set auth.dashboardUrl=https://app.example.com)
ISSUER_MSG='auth.oidc.issuer must be set while auth.mode is "oidc" and dex.enabled is false.'
fail() { echo "FAIL: $*" >&2; exit 1; }

# (a) oidc, Dex off, no issuer: the render fails and names auth.oidc.issuer.
if out="$(helm template t "$CHART_DIR" "${DASH[@]}" --set dex.enabled=false 2>&1)"; then
  fail "oidc with dex.enabled=false and no issuer must fail the render"
fi
echo "$out" | grep -qF "$ISSUER_MSG" || fail "the error must name auth.oidc.issuer: $out"

# (b) Each issuer value satisfies the guard, and the BFF gets -oidc-issuer.
for src in auth.oidc.issuer bff.oidcIssuer; do
  render="$(helm template t "$CHART_DIR" "${DASH[@]}" --set dex.enabled=false --set "$src=https://login.example.com" --set auth.oidc.clientSecret=x)" \
    || fail "$src must satisfy the guard"
  echo "$render" | yq eval-all 'select(.kind=="Deployment" and (.metadata.name|test("varroa-bff$"))) | .spec.template.spec.containers[0].args[]' - \
    | grep -qx -- "-oidc-issuer=https://login.example.com" || fail "$src: the BFF must get -oidc-issuer"
done

# (c) Dex on with no auth.oidc.issuer renders, because the Dex issuer applies.
helm template t "$CHART_DIR" "${DASH[@]}" --set auth.oidc.clientSecret=x --set global.domain=example.com >/dev/null \
  || fail "the Dex issuer must satisfy the guard"

# (d) The guard applies only where the BFF renders.
helm template t "$CHART_DIR" "${DASH[@]}" --set dex.enabled=false --set bff.enabled=false >/dev/null \
  || fail "bff.enabled=false must not need an issuer"
helm template t "$CHART_DIR" -f "$CHART_DIR/values-hive.yaml" --set cluster.name=m1 --set bus.url=tls://core.example.com:4222 >/dev/null \
  || fail "hive mode must not need an issuer"

# (e) The local and ldap modes need no issuer.
for mode in local ldap; do
  helm template t "$CHART_DIR" --set auth.mode="$mode" --set dex.enabled=false --set auth.bffUrl=https://bff.example.com >/dev/null \
    || fail "auth.mode=$mode must not need an issuer"
done

# (f) auth.mode accepts only oidc, ldap, and local.
for mode in OIDC oidcc none; do
  if out="$(helm template t "$CHART_DIR" "${DASH[@]}" --set auth.mode="$mode" --set auth.oidc.clientSecret=x 2>&1)"; then
    fail "auth.mode=$mode must fail the render"
  fi
  echo "$out" | grep -qF "auth.mode must be \"oidc\", \"ldap\", or \"local\", got \"$mode\"" \
    || fail "auth.mode=$mode: the error must name the allowed values: $out"
done

echo "PASS: oidc mode needs an issuer where the BFF renders, and auth.mode accepts only oidc, ldap, and local"
