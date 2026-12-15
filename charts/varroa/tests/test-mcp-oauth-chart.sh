#!/usr/bin/env bash
# =============================================================================
# Golden render test: MCP allowed origins (VARROA_MCP_ALLOWED_ORIGINS)
# =============================================================================
#   1. The default render gives the BFF an empty VARROA_MCP_ALLOWED_ORIGINS.
#   2. auth.mcp.oauth.allowedOrigins renders as a comma list on the BFF.
# =============================================================================
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
failures=0

check() {
  if [[ "$2" == 0 ]]; then echo "  PASS: $1"; else echo "  FAIL: $1"; failures=$((failures + 1)); fi
}

AUTH=(--set auth.oidc.clientSecret=s --set auth.dashboardUrl=https://example.com)

echo "=== 1. Default allowed origins ==="
R=$(helm template t "$ROOT" "${AUTH[@]}")
grep -A1 "name: VARROA_MCP_ALLOWED_ORIGINS" <<< "$R" | grep -q 'value: ""'; check "BFF sets an empty VARROA_MCP_ALLOWED_ORIGINS" $?

echo "=== 2. Two allowed origins ==="
R=$(helm template t "$ROOT" "${AUTH[@]}" --set 'auth.mcp.oauth.allowedOrigins={https://a.example,https://b.example}')
grep -A1 "name: VARROA_MCP_ALLOWED_ORIGINS" <<< "$R" | grep -q 'value: "https://a.example,https://b.example"'; check "BFF joins the origins with a comma" $?

echo ""
if [[ "$failures" -eq 0 ]]; then echo "=== ALL ASSERTIONS PASSED ==="; else echo "=== $failures FAILURE(S) ==="; exit 1; fi
