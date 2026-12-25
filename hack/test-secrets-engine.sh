#!/usr/bin/env bash
# Runs the conformance suite of the secrets provider against real engines.
#
# The script starts each engine in a container with its storage in memory. The
# test makes the unlock key, the root token, the signing keys, and the secrets,
# so the script needs no credential. It removes each container at its exit.
#
# Usage:
#   hack/test-secrets-engine.sh              Runs the suite against each engine.
#   hack/test-secrets-engine.sh --self-test  Proves that a run with no engine fails.
#   hack/test-secrets-engine.sh --image NAME Prints the pinned image of one engine.
#
# VARROA_ENGINE_PREFIX sets the start of each container name.
set -euo pipefail

# Each image is pinned by digest. To move a pin, change the tag and the digest of
# one line, and run this script. A failure of C6 or C7 then says that the engine
# changed the text of a refusal: correct internal/secrets/openbao/refusal.go.
# The digests are from the registry on 2026-12-24.
engines=(
  "openbao docker.io/openbao/openbao:2.7.4@sha256:6e7c059d654591ae0bc342e9d86d7f8e8c63ecc3353d1b7ea9087da302969908"
  "vault docker.io/hashicorp/vault:2.2.3@sha256:df86384e9c87a4b5fdabfd7440a2f00ca5689cbc78742278d53900dec781bf0f"
)

# The number of the last case of the suite.
cases=15

config='{"storage":{"inmem":{}},"listener":{"tcp":{"address":"0.0.0.0:8200","tls_disable":true}},"disable_mlock":true}'
prefix="${VARROA_ENGINE_PREFIX:-varroa-test-engine}-$$"
started=()

root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
cd "$root"

usage() {
  echo "usage: hack/test-secrets-engine.sh [--self-test | --image NAME]" >&2
  exit 2
}

work="$(mktemp -d)"
cleanup() {
  local rc=$?
  trap - EXIT
  if [ "${#started[@]}" -gt 0 ]; then
    if [ "$rc" -ne 0 ]; then
      local c
      for c in "${started[@]}"; do
        echo "--- the last log lines of $c" >&2
        docker logs --tail 20 "$c" >&2 || true
      done
    fi
    docker rm --force --volumes "${started[@]}" >/dev/null || true
  fi
  rm -rf "$work"
  exit "$rc"
}
trap cleanup EXIT
trap 'exit 130' INT
trap 'exit 143' TERM

# start runs one engine and prints nothing. It adds name=address to $list.
list=""
start() {
  local name="$1" image="$2" container="$prefix-$1" address attempt
  for attempt in 1 2 3; do
    if docker image inspect "$image" >/dev/null 2>&1 || docker pull --quiet "$image" >/dev/null; then break; fi
    if [ "$attempt" -eq 3 ]; then
      echo "the image of $name does not arrive: $image" >&2
      return 1
    fi
    sleep 5
  done
  started+=("$container")
  # Each product reads its own variable and ignores the other one.
  docker run --detach --name "$container" --publish 127.0.0.1::8200 \
    --env SKIP_SETCAP=1 --env "BAO_LOCAL_CONFIG=$config" --env "VAULT_LOCAL_CONFIG=$config" \
    "$image" server >/dev/null
  address="$(docker port "$container" 8200/tcp | head -n 1)"
  list="${list:+$list,}$name=http://$address"
}

# run_suite runs the tests against the engines of $1, and fails when a case did
# not run. The Go test skips with no engine, and a skip is not enough here.
run_suite() {
  local engines_env="$1" log="$work/test.log" name n
  shift
  VARROA_TEST_ENGINES="$engines_env" go test -race -count=1 -v -run '^TestEngineConformance$' \
    ./internal/secrets/openbao/ 2>&1 | tee "$log"
  for name in "$@"; do
    for n in $(seq 1 "$cases"); do
      if ! grep -Eq -- "--- (PASS|SKIP): TestEngineConformance/$name/C${n}_" "$log"; then
        echo "The case C$n did not run against the engine $name." >&2
        return 1
      fi
    done
    # C10 and C11 need a stub server, so exactly these two can skip.
    if [ "$(grep -c -- "--- SKIP: TestEngineConformance/$name/" "$log")" -ne 2 ]; then
      echo "A case other than C10 and C11 skipped against the engine $name." >&2
      return 1
    fi
  done
}

names=()
for e in "${engines[@]}"; do names+=("${e%% *}"); done

case "${1:-}" in
  --self-test)
    [ "$#" -eq 1 ] || usage
    # A condition turns off "set -e" in the function, so a new shell runs it.
    if VARROA_ENGINES_NONE=1 bash "$root/hack/test-secrets-engine.sh"; then
      echo "self-test: a run with no engine passed" >&2
      exit 1
    fi
    echo "self-test: a run with no engine fails, as it must"
    ;;
  "")
    [ "$#" -eq 0 ] || usage
    # Only the self-test sets VARROA_ENGINES_NONE.
    if [ -z "${VARROA_ENGINES_NONE:-}" ]; then
      for e in "${engines[@]}"; do start "${e%% *}" "${e#* }"; done
    fi
    run_suite "$list" "${names[@]}"
    echo "test-secrets-engine: each case ran against ${names[*]}"
    ;;
  --image)
    # hack/secrets-engine-live.sh reads its image here, so there is one pin.
    [ "$#" -eq 2 ] || usage
    for e in "${engines[@]}"; do
      if [ "${e%% *}" = "$2" ]; then
        echo "${e#* }"
        exit 0
      fi
    done
    echo "no engine has the name $2" >&2
    exit 1
    ;;
  *) usage ;;
esac
