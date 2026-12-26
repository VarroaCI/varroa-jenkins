#!/usr/bin/env bash
# Runs the conformance suite of the secrets provider, and the rules of the docs
# page with signed identities, against real engines.
#
# The script starts each engine in a container with its storage in memory. The
# test makes the unlock key, the root token, the signing keys, and the secrets,
# so the script needs no credential. It removes each container at its exit.
#
# Usage:
#   hack/test-secrets-engine.sh              Runs both tests against each engine.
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

# port_opens waits at most 10 seconds for a listener on the address $1.
port_opens() {
  for _ in $(seq 1 100); do
    if (exec 3<>"/dev/tcp/${1%:*}/${1##*:}") 2>/dev/null; then return; fi
    sleep 0.1
  done
  return 1
}

# start runs one engine for one test and prints nothing. It adds name=address to
# $list. A test sets up its engine itself, so two tests cannot share one.
list=""
start() {
  local name="$1" image="$2" container address attempt
  for attempt in 1 2 3; do
    if docker image inspect "$image" >/dev/null 2>&1 || docker pull --quiet "$image" >/dev/null; then break; fi
    if [ "$attempt" -eq 3 ]; then
      echo "the image of $name does not arrive: $image" >&2
      return 1
    fi
    sleep 5
  done
  # Docker Desktop sometimes opens no listener for the port of a container that
  # runs. Only a new container then helps.
  for attempt in 1 2 3; do
    container="$prefix-$name-$3-$attempt"
    started+=("$container")
    # Each product reads its own variable and ignores the other one.
    docker run --detach --name "$container" --publish 127.0.0.1::8200 \
      --env SKIP_SETCAP=1 --env "BAO_LOCAL_CONFIG=$config" --env "VAULT_LOCAL_CONFIG=$config" \
      "$image" server >/dev/null
    address="$(docker port "$container" 8200/tcp | head -n 1)"
    if port_opens "$address"; then break; fi
    echo "Docker opens no port for $container (attempt $attempt of 3)." >&2
    if [ "$attempt" -eq 3 ]; then return 1; fi
  done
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

# run_rules runs the test $2 with the examples of the docs page against the engines
# of $1, and fails when its case $3 did not run.
run_rules() {
  local engines_env="$1" test="$2" case="$3" log="$work/rules.log" name
  shift 3
  VARROA_TEST_ENGINES="$engines_env" go test -race -count=1 -v -run "^$test\$" \
    ./internal/recordstore/ 2>&1 | tee "$log"
  for name in "$@"; do
    if ! grep -Eq -- "--- PASS: $test/$name/$case " "$log"; then
      echo "The rules of the docs page did not run against the engine $name." >&2
      return 1
    fi
  done
}

# start_all starts one new engine of each product for the test $1.
start_all() {
  local e
  list=""
  # Only the self-test sets VARROA_ENGINES_NONE.
  if [ -n "${VARROA_ENGINES_NONE:-}" ]; then return; fi
  for e in "${engines[@]}"; do start "${e%% *}" "${e#* }" "$1"; done
}

names=()
for e in "${engines[@]}"; do names+=("${e%% *}"); done

case "${1:-}" in
  --self-test)
    [ "$#" -eq 1 ] || usage
    # A condition turns off "set -e" in the function, so a new shell runs it.
    for part in suite rules; do
      if VARROA_ENGINES_NONE=1 VARROA_ENGINES_PART="$part" bash "$root/hack/test-secrets-engine.sh"; then
        echo "self-test: the $part passed with no engine" >&2
        exit 1
      fi
    done
    echo "self-test: a run with no engine fails, as it must"
    ;;
  "")
    [ "$#" -eq 0 ] || usage
    # Only the self-test sets VARROA_ENGINES_PART.
    case "${VARROA_ENGINES_PART:-both}" in
      both | suite)
        start_all suite
        run_suite "$list" "${names[@]}"
        ;;&
      both | rules)
        start_all rules
        run_rules "$list" TestIdentityRules a_build_of_main "${names[@]}"
        start_all tenants
        run_rules "$list" TestDeclarationForAnotherTenant billing "${names[@]}"
        ;;
    esac
    echo "test-secrets-engine: each case and each rule ran against ${names[*]}"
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
