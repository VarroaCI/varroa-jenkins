#!/usr/bin/env bash
# =============================================================================
# Golden render test: MCP OAuth Client ID Metadata Documents in the chart
# =============================================================================
#   1. The three CIMD variables of the BFF render with their defaults and
#      with overrides.
#   2. With the rule conditions true, an empty CIDR list fails the render
#      with the cidrs guard text, and an empty port list with the ports text.
#   3. 0.0.0.0/0 gets the IPv4 except entries, ::/0 gets the IPv6 entries,
#      and another CIDR gets none.
#   4. No guard fails and no rule renders when CIMD is off, when the network
#      policies are off, in hive mode, and for each "off" case of
#      internal/oauthserver/testdata/effective_cases.txt.
# =============================================================================
# No errexit: each assertion reads $? through check().
set -uo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
CASES="$ROOT/../../internal/oauthserver/testdata/effective_cases.txt"
failures=0

check() {
  if [[ "$2" == 0 ]]; then echo "  PASS: $1"; else echo "  FAIL: $1"; failures=$((failures + 1)); fi
}

check_eq() {
  if [[ "$2" == "$3" ]]; then echo "  PASS: $1"; else echo "  FAIL: $1 (got $2, want $3)"; failures=$((failures + 1)); fi
}

# env_value RENDER NAME: the value line of one BFF environment variable.
env_value() {
  grep -A1 "name: $2\$" <<< "$1" | sed -n 2p | sed 's/^ *value: //'
}

# cimd_rule RENDER: the egress rule of the metadata fetch in the BFF policy,
# from its comment to the start of the next rule.
cimd_rule() {
  awk '/# MCP OAuth: the Client ID Metadata Document fetch/{f=1} f&&/^---/{exit} f&&/^    - /{n++; if(n>1) exit} f{print}' <<< "$1"
}

CIDRS_TEXT='networkPolicy.clientMetadataEgress.cidrs must not be empty while client ID metadata documents are on. Set ["0.0.0.0/0"]; clientMetadataEgress.except removes the private ranges. Or set auth.mcp.oauth.clientMetadataDocuments.enabled to false.'
PORTS_TEXT='networkPolicy.clientMetadataEgress.ports must not be empty.'

AUTH=(--set auth.oidc.clientSecret=s --set auth.dashboardUrl=https://app.example.com)
ON=("${AUTH[@]}" --set networkPolicy.enabled=true --set auth.mcp.oauth.enabled=true)

echo "=== 1. CIMD variables ==="
R=$(helm template t "$ROOT" "${AUTH[@]}")
check_eq "VARROA_MCP_OAUTH_CIMD_ENABLED is \"true\"" "$(env_value "$R" VARROA_MCP_OAUTH_CIMD_ENABLED)" '"true"'
check_eq "VARROA_MCP_OAUTH_CIMD_ALLOWED_HOSTS is empty" "$(env_value "$R" VARROA_MCP_OAUTH_CIMD_ALLOWED_HOSTS)" '""'
check_eq "VARROA_MCP_OAUTH_CIMD_DENIED_CIDRS is empty" "$(env_value "$R" VARROA_MCP_OAUTH_CIMD_DENIED_CIDRS)" '""'
R=$(helm template t "$ROOT" "${AUTH[@]}" \
  --set auth.mcp.oauth.clientMetadataDocuments.enabled=false \
  --set 'auth.mcp.oauth.clientMetadataDocuments.allowedHosts={tools.example,Other.example}' \
  --set 'auth.mcp.oauth.clientMetadataDocuments.deniedCidrs={198.51.99.0/24,2001:db8:1::/48}')
check_eq "clientMetadataDocuments.enabled reaches the BFF" "$(env_value "$R" VARROA_MCP_OAUTH_CIMD_ENABLED)" '"false"'
check_eq "allowedHosts renders as a comma list" "$(env_value "$R" VARROA_MCP_OAUTH_CIMD_ALLOWED_HOSTS)" '"tools.example,Other.example"'
check_eq "deniedCidrs renders as a comma list" "$(env_value "$R" VARROA_MCP_OAUTH_CIMD_DENIED_CIDRS)" '"198.51.99.0/24,2001:db8:1::/48"'

echo "=== 2. Guards ==="
OUT=$(helm template t "$ROOT" "${ON[@]}" 2>&1)
check_eq "an empty CIDR list fails the render" "$?" 1
grep -qF "$CIDRS_TEXT" <<< "$OUT"; check "the failure holds the cidrs guard text" $?
OUT=$(helm template t "$ROOT" "${ON[@]}" --set 'networkPolicy.clientMetadataEgress.cidrs={0.0.0.0/0}' --set 'networkPolicy.clientMetadataEgress.ports=null' 2>&1)
check_eq "an empty port list fails the render" "$?" 1
grep -qF "$PORTS_TEXT" <<< "$OUT"; check "the failure holds the ports guard text" $?

echo "=== 3. Except entries for each family ==="
R=$(helm template t "$ROOT" "${ON[@]}" --set 'networkPolicy.clientMetadataEgress.cidrs={0.0.0.0/0}' -s templates/networkpolicy.yaml)
RULE=$(cimd_rule "$R")
grep -q 'cidr: 0.0.0.0/0' <<< "$RULE"; check "0.0.0.0/0 renders" $?
check_eq "0.0.0.0/0 gets the five IPv4 except entries" "$(grep -cE '^ {14}- [0-9.]+/[0-9]+$' <<< "$RULE")" 5
check_eq "0.0.0.0/0 gets no IPv6 except entry" "$(grep -cE '^ {14}- .*:' <<< "$RULE")" 0
grep -qE '^ {10}port: 443$' <<< "$RULE"; check "the rule allows port 443" $?
R=$(helm template t "$ROOT" "${ON[@]}" --set 'networkPolicy.clientMetadataEgress.cidrs={::/0}' -s templates/networkpolicy.yaml)
RULE=$(cimd_rule "$R")
grep -q 'cidr: ::/0' <<< "$RULE"; check "::/0 renders" $?
check_eq "::/0 gets the two IPv6 except entries" "$(grep -cE '^ {14}- (fc00::/7|fe80::/10)$' <<< "$RULE")" 2
check_eq "::/0 gets no IPv4 except entry" "$(grep -cE '^ {14}- [0-9.]+/[0-9]+$' <<< "$RULE")" 0
R=$(helm template t "$ROOT" "${ON[@]}" --set 'networkPolicy.clientMetadataEgress.cidrs={203.0.113.0/24}' --set 'networkPolicy.clientMetadataEgress.ports={443,8443}' -s templates/networkpolicy.yaml)
RULE=$(cimd_rule "$R")
grep -q 'cidr: 203.0.113.0/24' <<< "$RULE"; check "another CIDR renders" $?
! grep -q 'except:' <<< "$RULE"; check "another CIDR gets no except entry" $?
check_eq "the rule lists each port" "$(grep -cE '^ {10}port: (443|8443)$' <<< "$RULE")" 2

echo "=== 4. No guard and no rule when a condition is false ==="
R=$(helm template t "$ROOT" "${ON[@]}" --set auth.mcp.oauth.clientMetadataDocuments.enabled=false -s templates/networkpolicy.yaml 2>&1)
check_eq "CIMD off renders" "$?" 0
check_eq "CIMD off renders no rule" "$(cimd_rule "$R")" ""
R=$(helm template t "$ROOT" "${AUTH[@]}" --set auth.mcp.oauth.enabled=true 2>&1)
check_eq "network policies off render" "$?" 0
check_eq "network policies off render no rule" "$(cimd_rule "$R")" ""
R=$(helm template t "$ROOT" -f "$ROOT/values-hive.yaml" --set cluster.name=x --set bus.url=nats://h:4222 \
  --set 'networkPolicy.coreNatsEgress.cidrs={10.0.0.1/32}' "${ON[@]}" 2>&1)
check_eq "hive mode renders" "$?" 0
check_eq "hive mode renders no rule" "$(cimd_rule "$R")" ""

# probe URL: render the policies in local mode, which accepts an empty
# dashboard URL, with OAuth and the network policies on and no CIDR.
probe() {
  helm template t "$ROOT" --set auth.mode=local --set auth.bffUrl=https://bff.example.com \
    --set-string "auth.dashboardUrl=$1" --set auth.oidc.clientSecret=s \
    --set networkPolicy.enabled=true --set auth.mcp.oauth.enabled=true -s templates/networkpolicy.yaml 2>&1
}
off=0
while IFS= read -r line; do
  url="${line%%$'\t'*}"
  want="${line#*$'\t'}"
  [[ "$want" == off ]] || continue
  off=$((off + 1))
  R=$(probe "$url")
  check_eq "'$url' renders" "$?" 0
  check_eq "'$url' renders no rule" "$(cimd_rule "$R")" ""
done < "$CASES"
check_eq "effective_cases.txt holds the 14 off cases of D2" "$off" 14
R=$(probe https://app.example.com)
check_eq "an on case with no CIDR fails" "$?" 1

echo ""
if [[ "$failures" -eq 0 ]]; then echo "=== ALL ASSERTIONS PASSED ==="; else echo "=== $failures FAILURE(S) ==="; exit 1; fi
