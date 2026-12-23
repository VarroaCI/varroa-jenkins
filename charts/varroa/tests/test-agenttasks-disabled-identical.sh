#!/usr/bin/env bash
# =============================================================================
# Golden render test: the default render is unchanged by agent tasks
# =============================================================================
# With agentTasks.enabled false, the render holds no agent task signal, rule,
# grant, or object. When BASE_CHART names another chart directory
# (for example the chart of main), its masked render must equal this one byte
# for byte. Per-render random values are masked first, as in
# test-assistant-disabled-identical.sh.
# =============================================================================
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
COMMON="--set auth.oidc.clientSecret=test --set auth.dashboardUrl=https://varroa.example.test"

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

# mask removes the lines that hold a per-render random value.
mask() {
  grep -v -E '\$2a\$|ca\.(crt|key):|tls\.(crt|key):|password:|secret: "|-password:|key: "?[A-Za-z0-9+/=]{40,}"?$|: "?[A-Za-z0-9+/=]{60,}"?$|varroa\.dev/nats-(tls|ca)-not-after:' || true
}

echo "=== Default render: agent tasks are absent ==="
RENDER=$(helm template "$ROOT" $COMMON 2>/dev/null) || { echo "FAIL: helm template (default) failed"; exit 1; }
MASKED=$(mask <<< "$RENDER")

for text in agenttask AGENT_TASKS agent-tasks agent_bundles taskwork; do
  rc=0; grep -qi -- "$text" <<< "$MASKED" && rc=1 || true
  check "no $text string in the masked default render" "$rc"
done

if [[ -n "${BASE_CHART:-}" ]]; then
  echo ""
  echo "=== Masked render equals the base chart: $BASE_CHART ==="
  BASE=$(helm template release-name "$BASE_CHART" $COMMON 2>/dev/null) || { echo "FAIL: helm template (base) failed"; exit 1; }
  BASE_MASKED=$(mask <<< "$BASE")
  rc=0
  diff_out=$(mktemp)
  if ! diff <(printf '%s\n' "$BASE_MASKED") <(printf '%s\n' "$MASKED") > "$diff_out" 2>&1; then
    rc=1
    head -40 "$diff_out"
  fi
  rm -f "$diff_out"
  check "masked default render is byte-identical to the base render" "$rc"
fi

echo ""
if [[ "$failures" -gt 0 ]]; then
  echo "FAILED: $failures assertion(s)"
  exit 1
fi
echo "PASSED"
