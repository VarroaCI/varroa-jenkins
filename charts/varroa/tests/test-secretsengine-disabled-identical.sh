#!/usr/bin/env bash
# =============================================================================
# Golden render test: a render without the secrets engine holds nothing of it
# =============================================================================
# With secretsEngine.enabled false, the render holds no object, signal, grant, or
# NATS subject of the feature. That holds for the default values, and for a render
# with every other secretsEngine value set. When BASE_CHART names another chart
# directory (for example the chart of main), its masked render must equal this one
# byte for byte. helm template prints no CRD, so the new CRD is no difference.
# Per-render random values are masked first. The mask keeps each line, so an added
# or removed line fails the comparison.
# =============================================================================
set -euo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
COMMON="--set auth.oidc.clientSecret=test --set auth.dashboardUrl=https://varroa.example.test"
# Each component that the feature touches.
WIDE="$COMMON --set recordStore.enabled=true --set assistant.enabled=true --set agentRunner.enabled=true
  --set networkPolicy.enabled=true --set networkPolicy.clientMetadataEgress.cidrs={0.0.0.0/0}"
SET="--set secretsEngine.name=second --set secretsEngine.audience=builds
  --set secretsEngine.recorderCpuRequest=333m
  --set secretsEngine.identity.issuer=https://varroa.example.test/x/api/v1/identity
  --set secretsEngine.openbao.address=https://engine.example.test:8200 --set secretsEngine.openbao.caBundle=pem
  --set secretsEngine.openbao.namespace=ci --set secretsEngine.openbao.authMount=jwt-ci
  --set secretsEngine.openbao.kvMounts[0].path=kv --set secretsEngine.openbao.kvMounts[0].version=2
  --set secretsEngine.egress.cidrs={192.0.2.7/32}"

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

# mask replaces each per-render random value and keeps its line.
mask() {
  sed -E \
    -e 's|(dsn: "postgres://[^:]*:)[^@]*@|\1<masked>@|' \
    -e 's/\$2a\$[^"]*/<masked>/' \
    -e 's/((ca|tls)\.(crt|key): |password: |varroa\.dev\/nats-(tls|ca)-not-after: ).+/\1<masked>/' \
    -e 's/(secret: ").+/\1<masked>/' \
    -e 's/(key: )"?[A-Za-z0-9+\/=]{40,}"?$/\1<masked>/' \
    -e 's/(: )"?[A-Za-z0-9+\/=]{60,}"?$/\1<masked>/'
}

render() {
  helm template release-name "$@" 2>/dev/null | mask || { echo "FAIL: helm template $*" >&2; exit 1; }
}

echo "=== Renders with the secrets engine off ==="
# shellcheck disable=SC2086
{
  DEFAULT=$(render "$ROOT" $COMMON)
  OFF=$(render "$ROOT" $WIDE)
  OFF_SET=$(render "$ROOT" $WIDE $SET)
  ON=$(render "$ROOT" $WIDE $SET --set secretsEngine.enabled=true)
}

# A text of this list must be in the render with the feature on, so a renamed text
# fails the test.
for text in secretsengine VARROA_SECRETS_ENGINE VARROA_IDENTITY_ISSUER VARROA_IDENTITY_KEYS_DIR varroa.ledger.identity varroa-identity-keys; do
  rc=0; grep -qi -- "$text" <<< "$ON" || rc=1
  check "$text is in the render with the feature on" "$rc"
done
for text in secretsengine VARROA_SECRETS_ENGINE VARROA_IDENTITY_ISSUER VARROA_IDENTITY_KEYS_DIR varroa.ledger.identity varroa-identity-keys secrets-engine; do
  rc=0; grep -qi -- "$text" <<< "$DEFAULT" && rc=1 || true
  check "$text is not in the default render" "$rc"
  rc=0; grep -qi -- "$text" <<< "$OFF_SET" && rc=1 || true
  check "$text is not in the render with every other value set" "$rc"
done
rc=0; diff <(printf '%s\n' "$OFF") <(printf '%s\n' "$OFF_SET") | head -40 || rc=1
check "no secretsEngine value has an effect while the feature is off" "$rc"

if [[ -n "${BASE_CHART:-}" ]]; then
  echo ""
  echo "=== Masked renders equal the base chart: $BASE_CHART ==="
  # shellcheck disable=SC2086
  for args in "$COMMON" "$WIDE"; do
    BASE=$(render "$BASE_CHART" $args)
    HERE=$(render "$ROOT" $args)
    rc=0; diff <(printf '%s\n' "$BASE") <(printf '%s\n' "$HERE") | head -40 || rc=1
    check "the masked render is byte-identical to the base render" "$rc"
  done
  rc=0
  CRDS=$(diff -rq "$BASE_CHART/crds" "$ROOT/crds" || true)
  # The base chart can already have the CRD.
  [[ -z "$CRDS" || "$CRDS" == "Only in $ROOT/crds: varroa.dev_secretsengines.yaml" ]] || { rc=1; echo "$CRDS"; }
  check "the CRD of the engine is the only new CRD" "$rc"
fi

echo ""
if [[ "$failures" -gt 0 ]]; then
  echo "FAILED: $failures assertion(s)"
  exit 1
fi
echo "PASSED"
