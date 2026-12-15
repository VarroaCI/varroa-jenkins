#!/usr/bin/env bash
# =============================================================================
# Golden render test: MCP OAuth values and the effective-state helper
# =============================================================================
#   1. The default render gives the BFF an empty VARROA_MCP_ALLOWED_ORIGINS.
#   2. auth.mcp.oauth.allowedOrigins renders as a comma list on the BFF.
#   3. The OAuth variables of the BFF render with their defaults. OAuth is
#      on by default.
#   4. Overrides of the OAuth values reach the BFF variables.
#   5. For each case of internal/oauthserver/testdata/effective_cases.txt,
#      varroa.mcpOAuthEffective agrees with the case when enabled is true, and
#      is empty when enabled is false.
#   6. NOTES.txt holds the "MCP OAuth is off" line only when enabled is true
#      and the helper is empty.
#   7. A render with the default values does not fail: OIDC mode with an
#      https dashboard URL, and local mode with no dashboard URL.
# Helm 3 renders NOTES.txt only with a cluster, so cases 5 and 6 render a
# probe template in a copy of the chart.
# =============================================================================
# No errexit: each assertion reads $? through check().
set -uo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
CASES="$ROOT/../../internal/oauthserver/testdata/effective_cases.txt"
failures=0

check() {
  if [[ "$2" == 0 ]]; then echo "  PASS: $1"; else echo "  FAIL: $1"; failures=$((failures + 1)); fi
}

# check_eq DESC GOT WANT: one assertion of an exact value.
check_eq() {
  if [[ "$2" == "$3" ]]; then echo "  PASS: $1"; else echo "  FAIL: $1 (got $2, want $3)"; failures=$((failures + 1)); fi
}

# env_value RENDER NAME: the value line of one BFF environment variable.
env_value() {
  grep -A1 "name: $2\$" <<< "$1" | sed -n 2p | sed 's/^ *value: //'
}

AUTH=(--set auth.oidc.clientSecret=s --set auth.dashboardUrl=https://example.com)

echo "=== 1. Default allowed origins ==="
R=$(helm template t "$ROOT" "${AUTH[@]}")
grep -A1 "name: VARROA_MCP_ALLOWED_ORIGINS" <<< "$R" | grep -q 'value: ""'; check "BFF sets an empty VARROA_MCP_ALLOWED_ORIGINS" $?

echo "=== 2. Two allowed origins ==="
R2=$(helm template t "$ROOT" "${AUTH[@]}" --set 'auth.mcp.oauth.allowedOrigins={https://a.example,https://b.example}')
grep -A1 "name: VARROA_MCP_ALLOWED_ORIGINS" <<< "$R2" | grep -q 'value: "https://a.example,https://b.example"'; check "BFF joins the origins with a comma" $?

echo "=== 3. OAuth variable defaults ==="
check_eq "VARROA_MCP_OAUTH_ENABLED is \"true\"" "$(env_value "$R" VARROA_MCP_OAUTH_ENABLED)" '"true"'
check_eq "VARROA_MCP_OAUTH_DCR_ENABLED is \"true\"" "$(env_value "$R" VARROA_MCP_OAUTH_DCR_ENABLED)" '"true"'
check_eq "VARROA_MCP_OAUTH_DCR_RATE is \"30\"" "$(env_value "$R" VARROA_MCP_OAUTH_DCR_RATE)" '"30"'
check_eq "VARROA_MCP_OAUTH_DCR_MAX_PENDING is \"500\"" "$(env_value "$R" VARROA_MCP_OAUTH_DCR_MAX_PENDING)" '"500"'
check_eq "VARROA_MCP_OAUTH_STATIC_CLIENTS is \"[]\"" "$(env_value "$R" VARROA_MCP_OAUTH_STATIC_CLIENTS)" '"[]"'
check_eq "VARROA_MCP_OAUTH_REDIRECT_SCHEMES is empty" "$(env_value "$R" VARROA_MCP_OAUTH_REDIRECT_SCHEMES)" '""'
check_eq "VARROA_MCP_OAUTH_ACCESS_TTL is \"1h\"" "$(env_value "$R" VARROA_MCP_OAUTH_ACCESS_TTL)" '"1h"'
check_eq "VARROA_MCP_OAUTH_REFRESH_IDLE_TTL is \"720h\"" "$(env_value "$R" VARROA_MCP_OAUTH_REFRESH_IDLE_TTL)" '"720h"'
check_eq "VARROA_MCP_OAUTH_REFRESH_MAX_TTL is \"2160h\"" "$(env_value "$R" VARROA_MCP_OAUTH_REFRESH_MAX_TTL)" '"2160h"'

echo "=== 4. OAuth variable overrides ==="
TMP="$(mktemp -d)"
trap 'rm -rf "$TMP"' EXIT
cat > "$TMP/override.yaml" <<'YAML'
auth:
  mcp:
    oauth:
      enabled: false
      dynamicRegistration:
        enabled: false
        perMinute: 5
        maxPending: 2000000
      staticClients:
        - clientId: cli
          clientName: CLI
          redirectUris: ["http://127.0.0.1/cb"]
      extraRedirectSchemes: [com.example.app, vscode]
      accessTokenLifetime: 30m
      refreshIdleLifetime: 240h
      refreshMaxLifetime: 720h
YAML
R4=$(helm template t "$ROOT" "${AUTH[@]}" -f "$TMP/override.yaml")
check_eq "enabled false renders \"false\"" "$(env_value "$R4" VARROA_MCP_OAUTH_ENABLED)" '"false"'
check_eq "dynamicRegistration.enabled reaches the BFF" "$(env_value "$R4" VARROA_MCP_OAUTH_DCR_ENABLED)" '"false"'
check_eq "dynamicRegistration.perMinute reaches the BFF" "$(env_value "$R4" VARROA_MCP_OAUTH_DCR_RATE)" '"5"'
check_eq "dynamicRegistration.maxPending renders a whole number" "$(env_value "$R4" VARROA_MCP_OAUTH_DCR_MAX_PENDING)" '"2000000"'
check_eq "staticClients renders as JSON" "$(env_value "$R4" VARROA_MCP_OAUTH_STATIC_CLIENTS)" '"[{\"clientId\":\"cli\",\"clientName\":\"CLI\",\"redirectUris\":[\"http://127.0.0.1/cb\"]}]"'
check_eq "extraRedirectSchemes renders as a comma list" "$(env_value "$R4" VARROA_MCP_OAUTH_REDIRECT_SCHEMES)" '"com.example.app,vscode"'
check_eq "accessTokenLifetime reaches the BFF" "$(env_value "$R4" VARROA_MCP_OAUTH_ACCESS_TTL)" '"30m"'
check_eq "refreshIdleLifetime reaches the BFF" "$(env_value "$R4" VARROA_MCP_OAUTH_REFRESH_IDLE_TTL)" '"240h"'
check_eq "refreshMaxLifetime reaches the BFF" "$(env_value "$R4" VARROA_MCP_OAUTH_REFRESH_MAX_TTL)" '"720h"'

echo "=== 5 and 6. Effective-state helper and NOTES line ==="
CHART="$TMP/chart"
cp -r "$ROOT" "$CHART"
{
  printf '{{- define "zz.notes" -}}\n'
  cat "$CHART/templates/NOTES.txt"
  printf '{{- end -}}\n'
} > "$CHART/templates/_zz_notes.tpl"
rm "$CHART/templates/NOTES.txt"
# shellcheck disable=SC2016 # template text, not shell expansions
printf 'effective: {{ include "varroa.mcpOAuthEffective" . | quote }}\nnotes: {{ include "zz.notes" . | toJson }}\n' > "$CHART/templates/zz-probe.yaml"

# probe ENABLED URL: render the probe template. Local mode renders with an
# empty dashboard URL.
probe() {
  printf 'auth:\n  mode: local\n  bffUrl: https://bff.example.com\n  dashboardUrl: "%s"\n  oidc:\n    clientSecret: s\n  mcp:\n    oauth:\n      enabled: %s\n' "$2" "$1" > "$TMP/case.yaml"
  helm template t "$CHART" -f "$TMP/case.yaml" -s templates/zz-probe.yaml
}

n=0
while IFS= read -r line; do
  url="${line%%$'\t'*}"
  want="${line#*$'\t'}"
  n=$((n + 1))
  on=$(probe true "$url")
  off=$(probe false "$url")
  got=off
  if grep -q '^effective: "true"$' <<< "$on"; then got=on; fi
  check_eq "enabled, '$url' is $want" "$got" "$want"
  grep -q '^effective: ""$' <<< "$off"; check "disabled, '$url' is off" $?
  if [[ "$want" == off ]]; then
    grep -q 'MCP OAuth is off: auth.dashboardUrl must be an https origin' <<< "$on"; check "enabled, '$url' prints the NOTES line" $?
  else
    ! grep -q 'MCP OAuth is off' <<< "$on"; check "enabled, '$url' prints no NOTES line" $?
  fi
  ! grep -q 'MCP OAuth is off' <<< "$off"; check "disabled, '$url' prints no NOTES line" $?
done < "$CASES"
check_eq "effective_cases.txt holds the 23 cases of D2" "$n" 23

echo "=== 7. Default renders ==="
helm template t "$ROOT" "${AUTH[@]}" > /dev/null 2>&1; check "OIDC mode with an https dashboard URL renders" $?
helm template t "$ROOT" --set auth.mode=local --set auth.bffUrl=https://bff.example.com --set auth.oidc.clientSecret=s > /dev/null 2>&1
check "local mode with no dashboard URL renders" $?

echo ""
if [[ "$failures" -eq 0 ]]; then echo "=== ALL ASSERTIONS PASSED ==="; else echo "=== $failures FAILURE(S) ==="; exit 1; fi
