#!/usr/bin/env bash
# =============================================================================
# Test: the MCP OAuth consent and error pages refuse to render in a frame
# =============================================================================
# Verifies:
#   1. frontend/nginx.conf has the exact locations /oauth/consent and
#      /oauth/error.
#   2. Each of the two locations sends Content-Security-Policy
#      "frame-ancestors 'none'" and X-Frame-Options DENY with "always", and
#      serves /index.html.
#   3. A location ~* block covers the trailing slash and letter case of
#      both pages, with the same two headers.
#   4. nginx accepts the rendered config (only when docker is available).
# =============================================================================
set -uo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
REPO_ROOT="$(cd "$ROOT/../.." && pwd)"
NGINX_CONF="$REPO_ROOT/frontend/nginx.conf"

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

# location_block prints one nginx `location = <path> { ... }` block: the
# `location` line through its closing brace at column 4 (the fixed 4-space
# indentation of a block inside `server { }`).
location_block() {
  local path="$1" file="$2"
  awk -v want="location = ${path} {" '
    index($0, want) == 5 { f=1 }
    f { print }
    f && /^    }/ { exit }
  ' "$file"
}

if [[ ! -f "$NGINX_CONF" ]]; then
  echo "FAIL: $NGINX_CONF not found"
  exit 1
fi

for path in /oauth/consent /oauth/error; do
  echo "=== location = ${path} ==="
  BLOCK=$(location_block "$path" "$NGINX_CONF")

  [[ -n "$BLOCK" ]]
  check "location = ${path} block present" $?

  grep -qF "add_header Content-Security-Policy \"frame-ancestors 'none'\" always;" <<<"$BLOCK"
  check "${path} sends Content-Security-Policy frame-ancestors 'none' always" $?

  grep -qF "add_header X-Frame-Options DENY always;" <<<"$BLOCK"
  check "${path} sends X-Frame-Options DENY always" $?

  grep -qF "try_files /index.html =404;" <<<"$BLOCK"
  check "${path} serves /index.html" $?
done

echo "=== location ~* for trailing slash and letter case ==="
REGEX_BLOCK=$(awk '
  index($0, "location ~* ^/oauth/(consent|error)/?$ {") == 5 { f=1 }
  f { print }
  f && /^    }/ { exit }
' "$NGINX_CONF")
[[ -n "$REGEX_BLOCK" ]]
check "location ~* block present" $?
grep -qF "add_header Content-Security-Policy \"frame-ancestors 'none'\" always;" <<<"$REGEX_BLOCK"
check "regex block sends Content-Security-Policy frame-ancestors 'none' always" $?
grep -qF "add_header X-Frame-Options DENY always;" <<<"$REGEX_BLOCK"
check "regex block sends X-Frame-Options DENY always" $?
grep -qF "try_files /index.html =404;" <<<"$REGEX_BLOCK"
check "regex block serves /index.html" $?

echo "=== nginx accepts the rendered config ==="
if command -v docker >/dev/null 2>&1; then
  RENDERED_CONF=$(mktemp)
  LOG=$(mktemp)
  trap 'rm -f "$RENDERED_CONF" "$LOG"' EXIT
  # The single quotes are intended: envsubst takes the variable list literally.
  # shellcheck disable=SC2016
  VARROA_API_HOST=localhost envsubst '${VARROA_API_HOST}' <"$NGINX_CONF" >"$RENDERED_CONF"
  # Send the config on stdin, not a bind mount. A CI runner that uses a
  # docker-in-docker daemon cannot see the runner's own /tmp.
  if docker run --rm -i nginx:alpine \
      sh -c 'cat >/etc/nginx/conf.d/default.conf && nginx -t' <"$RENDERED_CONF" >"$LOG" 2>&1; then
    check "nginx -t accepts the rendered config" 0
  else
    cat "$LOG"
    check "nginx -t accepts the rendered config" 1
  fi
else
  echo "  SKIP: docker not available, cannot run nginx -t"
fi

echo ""
if [[ $failures -eq 0 ]]; then
  echo "All checks passed."
  exit 0
fi
echo "$failures check(s) failed."
exit 1
