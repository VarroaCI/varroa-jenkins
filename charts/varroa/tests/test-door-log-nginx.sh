#!/usr/bin/env bash
# =============================================================================
# Test: the frontend nginx logs hold no door token
# =============================================================================
# Verifies:
#   1. frontend/nginx.conf has the three log maps, the masked server access_log,
#      and the error_log level emerg of /hibernation/, /runners/, and /badges/.
#   2. A running nginx with that file writes no door token to a log and no stream
#      ticket to the access log. It keeps the line of another path (only when docker
#      is available).
# =============================================================================
set -uo pipefail

ROOT="$(cd "$(dirname "$0")/.." && pwd)"
REPO_ROOT="$(cd "$ROOT/../.." && pwd)"
NGINX_CONF="$REPO_ROOT/frontend/nginx.conf"
TOKEN="0123456789abcdef0123456789abcdef"
TICKET="vst_test-ticket"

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

echo "=== 1. The file holds the log rules ==="
# The single quotes are intended: each pattern is literal nginx text.
# shellcheck disable=SC2016
for line in \
  'map $request $varroa_log_raw_request {' \
  'map $uri $varroa_log_request {' \
  'map $http_referer $varroa_log_referer {' \
  '    access_log /var/log/nginx/access.log varroa;'; do
  grep -qxF -- "$line" "$NGINX_CONF"
  check "nginx.conf has: $line" $?
done
awk '/access_log/ { n++ } END { exit n != 1 }' "$NGINX_CONF"
check "no location sets another access_log" $?
for door in hibernation runners badges; do
  BLOCK=$(awk -v want="location /$door/ {" 'index($0, want) == 5 { f=1 } f { print } f && /^    }/ { exit }' "$NGINX_CONF")
  grep -qxF '        error_log /var/log/nginx/error.log emerg;' <<<"$BLOCK"
  check "location /$door/ logs no error line of a request" $?
done

echo "=== 2. A running nginx writes no token ==="
if command -v docker >/dev/null 2>&1; then
  RENDERED_CONF=$(mktemp)
  LOG=$(mktemp)
  trap 'rm -f "$RENDERED_CONF" "$LOG"' EXIT
  # The single quotes are intended: envsubst takes the variable list literally.
  # shellcheck disable=SC2016
  VARROA_API_HOST=127.0.0.1 envsubst '${VARROA_API_HOST}' <"$NGINX_CONF" >"$RENDERED_CONF"
  # The config goes in on stdin and the requests run in the container, because a
  # docker-in-docker daemon shares no /tmp and no port with the CI runner.
  # Port 9 refuses the connection, so each proxied request ends with 502.
  sed -i 's#http://127.0.0.1:8080#http://127.0.0.1:9#' "$RENDERED_CONF"
  docker run --rm -i --entrypoint sh nginx:alpine -c '
    cat >/etc/nginx/conf.d/default.conf
    rm -f /var/log/nginx/access.log /var/log/nginx/error.log
    nginx || exit 1
    t='"$TOKEN"'
    k='"$TICKET"'
    b=http://127.0.0.1:8080
    c() { curl -s -o /dev/null --path-as-is "$@"; }
    c -X POST "$b/hibernation/$t/tenants/tenant-a/queue/github-webhook/"
    c -X POST "$b/hibernation/$t/clusters/core/ns/tenant-a/catalogsources/src?x=1"
    c "$b//%68ibernation/$t/x"
    c "$b/hibernation/$t/%zz"
    c -H "Referer: $b/hibernation/$t/clusters/core/ns/a/redirect/b" "$b/favicon.ico"
    head -c 40000 /dev/zero | c -X POST --data-binary @- "$b/hibernation/$t/big40k"
    head -c 1100000 /dev/zero | c -X POST --data-binary @- "$b/hibernation/$t/big1m"
    c "$b/runners/$t/login"
    c -m 2 -H "Connection: Upgrade" -H "Upgrade: websocket" "$b/runners/$t/wsagents/"
    c "$b//%72unners/$t/login"
    c "$b/runners/$t/%zz"
    c "$b/runners/$t"
    c "$b/x/../runners/$t/%zz"
    c "$b/runners/$t/../../x"
    c "$b/badges/tenant-a/$t/folder%2Fjob.svg?branch=main"
    c "$b/badges/tenant-a/$t/folder/job.svg"
    c "$b/badges/tenant-a/$t"
    c "$b/badges/$t/job.svg"
    c "$b/badges/tenant-a/$t/%zz"
    c -H "Referer: $b/badges/tenant-a/$t/job.svg" "$b/favicon.ico"
    c -H "Referer: $b/runners/$t/login" "$b/favicon.ico"
    c "$b/api/v1/runners/lin-1"
    c "$b/api/v1/runs/run-a/log?ticket=$k"
    c "$b/api/v1/runs/run-b/log?follow=true&ticket=$k"
    c "$b/api/v1/clusters/core/catalogsources/hibernation/src"
    c -H "Referer: $b/sources" "$b/api/v1/clusters/core/catalogsources/tenant-a/src"
    sleep 1
    cat /var/log/nginx/access.log /var/log/nginx/error.log
  ' <"$RENDERED_CONF" >"$LOG" 2>&1
  check "nginx starts with the file" $?
  ! grep -qF "$TOKEN" "$LOG"
  check "no log line holds the token" $?
  # The error log of /api/ keeps the request line. A ticket is valid for 30 seconds.
  ! grep -F "$TICKET" "$LOG" | grep -qvF ' [error] '
  check "no access log line holds the stream ticket" $?
  grep -qF '"POST /hibernation/***/tenants/tenant-a/queue/github-webhook/ HTTP/1.1" 502' "$LOG"
  check "the tenant door line keeps its path and status 502" $?
  grep -qF '"POST /hibernation/***/clusters/core/ns/tenant-a/catalogsources/src HTTP/1.1" 502' "$LOG"
  check "the catalog door line keeps its path" $?
  grep -qF '"GET /runners/***/login HTTP/1.1" 502' "$LOG"
  check "the runner door line keeps its path" $?
  grep -qF '"GET /runners/***/wsagents/ HTTP/1.1" 502' "$LOG"
  check "the runner upgrade line keeps its path" $?
  grep -qF '"GET /badges/tenant-a/***/folder/job.svg HTTP/1.1" 502' "$LOG"
  check "the badge line keeps its tenant and its job" $?
  grep -qF '"GET /api/v1/runners/lin-1 HTTP/1.1" 502' "$LOG"
  check "the API line of a runner keeps the runner name" $?
  grep -qF '"GET /api/v1/runs/run-b/log?ticket=***" 502' "$LOG"
  check "an event stream line keeps its path" $?
  grep -qF '"/hibernation/***" 502' "$LOG"
  check "an API path with the segment hibernation keeps only its status" $?
  grep -F '"GET /api/v1/clusters/core/catalogsources/tenant-a/src HTTP/1.1" 502' "$LOG" | grep -qF '"http://127.0.0.1:8080/sources"'
  check "another path keeps its line and its referer" $?
  [[ $failures -eq 0 ]] || cat "$LOG"
else
  echo "  SKIP: docker not available, cannot run nginx"
fi

echo ""
if [[ $failures -eq 0 ]]; then
  echo "All checks passed."
  exit 0
fi
echo "$failures check(s) failed."
exit 1
