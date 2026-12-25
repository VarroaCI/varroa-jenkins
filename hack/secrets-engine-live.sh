#!/usr/bin/env bash
# Makes, uses, and removes the throwaway engine of a live check.
#
# The engine is one pod in the namespace secrets-check. Its storage is in memory,
# and its unlock key and root token stay in a memory volume of the pod. The script
# never uses another engine, and it removes only the objects that it made.
#
# Usage: VARROA_LIVE_CONTEXT=<context> hack/secrets-engine-live.sh <command>
#
#   up                                       Makes the engine. Prints the chart values.
#   trust                                    Gives the public keys of Varroa to the engine.
#   put <path> <field>                       Stores one value from stdin. The secret then has only this field.
#   role <name> <claim>=<value>... -- <path>...
#                                            Lets the identities with these claims read these paths.
#   lock | unlock                            Seals or unseals the engine.
#   audit                                    Prints the time, operation, path, and result of each request.
#   down                                     Removes each object of the list. Turn the feature off first.
#   proof                                    Fails when an object of a check or a part of the feature remains.
#
# Environment:
#   VARROA_LIVE_CONTEXT   The only kubectl context that the script accepts. Required.
#   VARROA_LIVE_RELEASE   Namespace of the Varroa release. Default: varroa-system.
#   VARROA_LIVE_LIST      File with one line for each object of this run: the kind, the
#                         namespace, the name, and the UID. It holds no value and no token.
set -euo pipefail
# A failed read in a command substitution must end the script.
shopt -s inherit_errexit

ns=secrets-check
pod=bao
address="http://bao.$ns.svc:8200"
label_key=varroa.dev/live-check
label_value=secrets-engine
key_secret=varroa-identity-keys
release="${VARROA_LIVE_RELEASE:-varroa-system}"
list="${VARROA_LIVE_LIST:-${XDG_STATE_HOME:-$HOME/.local/state}/varroa/secrets-engine-live.list}"
root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"

say() { echo "secrets-engine-live: $*" >&2; }
die() { say "$*"; exit 1; }
usage() { sed -n '/^# Usage/,/^# Environment/p' "${BASH_SOURCE[0]}" | sed '$d; s/^# \{0,1\}//' >&2; exit 2; }

k() { kubectl --context "$VARROA_LIVE_CONTEXT" "$@"; }

check_context() {
  local tool current
  for tool in kubectl jq; do
    command -v "$tool" >/dev/null || die "$tool is not on PATH"
  done
  [ -n "${VARROA_LIVE_CONTEXT:-}" ] || die "set VARROA_LIVE_CONTEXT to the kubectl context of the check"
  current="$(kubectl config current-context)"
  [ "$current" = "$VARROA_LIVE_CONTEXT" ] ||
    die "the kubectl context is $current, and VARROA_LIVE_CONTEXT is $VARROA_LIVE_CONTEXT"
}

# --- the list of the run ------------------------------------------------------

list_is_empty() { [ ! -s "$list" ]; }

# add_line <kind> <namespace or -> <name> <uid>
add_line() { printf '%s %s %s %s\n' "$1" "$2" "$3" "$4" >>"$list"; }

remove_line() {
  local rest
  rest="$(grep -vxF -- "$1" "$list" || true)"
  if [ -n "$rest" ]; then printf '%s\n' "$rest" >"$list"; else : >"$list"; fi
}

# create makes one object of the manifest on stdin and adds its line. The call
# fails when the object exists, so the list never holds an object of another person.
create() {
  local made
  made="$(k create -f - -o json)"
  # shellcheck disable=SC2046
  add_line $(jq -r '[.kind, .metadata.namespace // "-", .metadata.name, .metadata.uid] | join(" ")' <<<"$made")
}

# scope prints the namespace argument of kubectl for a line.
scope() { if [ "$1" != - ]; then echo "--namespace=$1"; fi; }

# uid_of <kind> <namespace or -> <name> prints the UID, or nothing for an absent
# object. Another failure is an error.
uid_of() {
  local args=()
  if [ "$2" != - ]; then args=("$(scope "$2")"); fi
  k get "$1" "$3" "${args[@]}" --ignore-not-found -o 'jsonpath={.metadata.uid}'
}

# has_kind <plural.group> tells whether the cluster serves a kind.
has_kind() {
  local kinds
  kinds="$(k api-resources --api-group="${1#*.}" -o name)" || die "the cluster does not list its kinds"
  grep -qx -- "$1" <<<"$kinds"
}

# engine_objects prints a JSON list of the SecretsEngine objects that use the
# engine of this check. The address can end with one "/".
engine_objects() {
  k get secretsengines -o json | jq -c --arg a "$address" \
    '[.items[] | select((.spec.openbao.address // "" | rtrimstr("/")) == ($a | rtrimstr("/")))]'
}

# --- the engine ---------------------------------------------------------------

# in_pod runs a shell script in the pod. Its stdin goes to the script. A value
# must come through stdin, because each argument shows in the list of processes.
in_pod() { k exec -i --namespace="$ns" "$pod" -- sh -c "$1"; }

# login sets the root token for the commands that come after it in the pod.
# shellcheck disable=SC2016
login='BAO_TOKEN=$(sed -n "s/.*\"root_token\": *\"\([^\"]*\)\".*/\1/p" /run/check/init.json); export BAO_TOKEN; '

# shellcheck disable=SC2016
unseal='tr -d " \n" </run/check/init.json | sed "s/.*\"unseal_keys_b64\":\[\"\([^\"]*\)\".*/\1/" | tr -d "\n" |
  bao write sys/unseal key=- >/dev/null'

check_name() {
  [[ "$1" =~ ^[A-Za-z0-9._-]+(/[A-Za-z0-9._-]+)*$ ]] || die "the name or path \"$1\" is not valid"
}

cmd_up() {
  [ "$#" -eq 0 ] || usage
  list_is_empty || die "the list $list still has a line. Run down first."
  local image key_uid
  image="$("$root/hack/test-secrets-engine.sh" --image openbao)"
  mkdir -p "$(dirname "$list")"
  # No other user reads the file.
  (umask 077; : >>"$list")

  create <<YAML
apiVersion: v1
kind: Namespace
metadata:
  name: $ns
  labels: {$label_key: $label_value}
YAML
  # The operator makes this Secret when the feature is on. A Secret that is here
  # before the check gets no line, so down never removes it.
  key_uid="$(uid_of secret "$release" "$key_secret")"
  if [ -z "$key_uid" ]; then
    add_line Secret "$release" "$key_secret" absent-at-up
  fi
  create <<YAML
apiVersion: v1
kind: Service
metadata:
  name: bao
  namespace: $ns
  labels: {$label_key: $label_value}
spec:
  selector: {app: bao}
  ports: [{name: http, port: 8200, targetPort: 8200}]
YAML
  # A sealed engine must stay behind the Service, so its readiness ignores the seal.
  create <<YAML
apiVersion: v1
kind: Pod
metadata:
  name: $pod
  namespace: $ns
  labels: {app: bao, $label_key: $label_value}
spec:
  restartPolicy: Never
  automountServiceAccountToken: false
  securityContext:
    runAsNonRoot: true
    runAsUser: 100
    runAsGroup: 1000
    fsGroup: 1000
    seccompProfile: {type: RuntimeDefault}
  containers:
    - name: engine
      image: $image
      command: ["sh", "-c", 'umask 077; printf %s "\$ENGINE_CONFIG" >/run/check/engine.hcl; exec bao server -config=/run/check/engine.hcl']
      env:
        - {name: BAO_ADDR, value: "http://127.0.0.1:8200"}
        - {name: HOME, value: /run/check}
        - name: ENGINE_CONFIG
          value: |
            storage "inmem" {}
            disable_mlock = true
            listener "tcp" {
              address     = "0.0.0.0:8200"
              tls_disable = true
            }
            audit "file" "check" {
              options {
                file_path = "/run/check/audit.log"
              }
            }
      ports: [{containerPort: 8200}]
      readinessProbe:
        httpGet: {path: "/v1/sys/health?sealedcode=200&uninitcode=200", port: 8200}
        periodSeconds: 2
      resources:
        requests: {cpu: 50m, memory: 128Mi}
        limits: {memory: 256Mi}
      securityContext:
        allowPrivilegeEscalation: false
        readOnlyRootFilesystem: true
        capabilities: {drop: [ALL]}
      volumeMounts: [{name: check, mountPath: /run/check}]
  volumes:
    - name: check
      emptyDir: {medium: Memory, sizeLimit: 64Mi}
YAML
  k wait --namespace="$ns" --for=condition=Ready --timeout=300s "pod/$pod" >&2

  # The keys go to the memory volume of the pod, and never to this machine.
  in_pod "set -e; umask 077; bao operator init -key-shares=1 -key-threshold=1 -format=json >/run/check/init.json
    $unseal
    $login
    bao secrets enable -path=kv -version=2 kv >/dev/null
    bao secrets enable -path=kv1 -version=1 kv >/dev/null
    bao auth enable jwt >/dev/null" </dev/null
  say "the engine is up. Render the chart with these values:"
  cat <<YAML
secretsEngine:
  enabled: true
  openbao:
    address: $address
    kvMounts:
      - {path: kv, version: 2}
      - {path: kv1, version: 1}
YAML
}

cmd_trust() {
  [ "$#" -eq 0 ] || usage
  local engine config
  engine="$(engine_objects | jq -c 'first // {}')"
  [ "$engine" != "{}" ] || die "no SecretsEngine object has the address $address"
  config="$(jq -c '{bound_issuer: (.status.identity.issuer // ""),
    jwt_validation_pubkeys: [.status.identity.keys[]?.publicKeyPEM]}' <<<"$engine")"
  jq -e '.bound_issuer != "" and (.jwt_validation_pubkeys | length > 0)' <<<"$config" >/dev/null ||
    die "status.identity of the SecretsEngine object holds no issuer or no key"
  in_pod "set -e; $login bao write auth/jwt/config - >/dev/null" <<<"$config"
  say "the engine trusts $(jq '.jwt_validation_pubkeys | length' <<<"$config") key(s)"
}

cmd_put() {
  [ "$#" -eq 2 ] || usage
  check_name "$1"
  [[ "$2" =~ ^[A-Za-z0-9._-]+$ ]] || die "the field \"$2\" is not valid"
  [ ! -t 0 ] || die "put reads the value from stdin"
  # The value stays in the memory of this shell. printf is a builtin, so no
  # process has the value as an argument. A final line end is not a part of it.
  local value
  value="$(cat)"
  [ -n "$value" ] || die "stdin holds no value"
  printf '%s' "$value" | in_pod "set -e; $login bao kv put '$1' '$2=-' >/dev/null"
  say "stored the field $2 at $1"
}

cmd_role() {
  [ "$#" -ge 4 ] || usage
  check_name "$1"
  local name="$1" claims='{}' path policy=""
  shift
  while [ "$#" -gt 0 ] && [ "$1" != -- ]; do
    [[ "$1" == ?*=?* ]] || die "\"$1\" is not <claim>=<value>"
    claims="$(jq -c --arg c "${1%%=*}" --arg v "${1#*=}" '. + {($c): $v}' <<<"$claims")"
    shift
  done
  if [ "$#" -lt 2 ] || [ "$claims" = '{}' ]; then usage; fi
  shift
  for path in "$@"; do
    check_name "$path"
    # The policy of a version 2 mount names the path with data after the mount.
    case "$path" in
      kv/*) path="kv/data/${path#kv/}" ;;
      kv1/*) ;;
      *) die "the path $path is not in the mounts kv and kv1" ;;
    esac
    policy+="path \"$path\" { capabilities = [\"read\"] }"$'\n'
  done
  in_pod "set -e; $login bao policy write '$name' - >/dev/null" <<<"$policy"
  jq -n --arg n "$name" --argjson c "$claims" '{role_type: "jwt", user_claim: "sub", bound_audiences: ["varroa"],
    bound_claims: $c, token_policies: [$n], token_ttl: "5m"}' |
    in_pod "set -e; $login bao write 'auth/jwt/role/$name' - >/dev/null"
  say "the role $name reads $# path(s)"
}

cmd_lock() {
  [ "$#" -eq 0 ] || usage
  in_pod "set -e; $login bao operator seal >/dev/null" </dev/null
  say "the engine is locked"
}

cmd_unlock() {
  [ "$#" -eq 0 ] || usage
  in_pod "set -e; $unseal" </dev/null
  say "the engine is unlocked"
}

cmd_audit() {
  [ "$#" -eq 0 ] || usage
  # The engine writes a hash for each token and value. The output has neither.
  in_pod 'cat /run/check/audit.log' </dev/null | jq -r 'select(.type == "response") |
    [.time, .request.operation, .request.path, (if (.error // "") == "" then "ok" else "error" end)] | join(" ")'
}

# --- the end ------------------------------------------------------------------

# delete_line removes the object of one line, and then the line. The caller tests
# its result, which turns off "set -e", so each step names its failure.
delete_line() {
  local line="$1" kind namespace name uid live args=()
  read -r kind namespace name uid <<<"$line"
  live="$(uid_of "$kind" "$namespace" "$name")" || return 1
  if [ "$uid" = absent-at-up ] && [ -n "$live" ]; then
    delete_key_secret "$namespace" "$live" || return 1
  elif [ -n "$live" ] && [ "$live" != "$uid" ]; then
    say "$kind $name has another UID, so it is not an object of this run. It stays."
  elif [ -n "$live" ]; then
    if [ "$namespace" != - ]; then args=("$(scope "$namespace")"); fi
    k delete "$kind" "$name" "${args[@]}" --wait=true --timeout=180s >&2 || return 1
  fi
  remove_line "$line"
}

# delete_key_secret asks a person before it removes the keys of this check.
delete_key_secret() {
  local answer="" now
  echo "The Secret $1/$key_secret did not exist at the start of this check." >&2
  printf 'Delete it? Varroa then makes new keys, and each engine must trust them. [y/N] ' >&2
  read -r answer || { say "no answer, so the Secret and its line stay"; return 1; }
  case "$answer" in
    y | Y | yes)
      now="$(uid_of secret "$1" "$key_secret")" || return 1
      [ "$now" = "$2" ] || { say "the Secret changed. Run down again."; return 1; }
      k delete secret "$key_secret" --namespace="$1" --wait=true --timeout=60s >&2 || return 1
      ;;
    *) say "the Secret stays" ;;
  esac
}

cmd_down() {
  [ "$#" -eq 0 ] || usage
  if list_is_empty; then
    say "the list is empty, so there is nothing to remove"
    return
  fi
  local engines line lines=() i failed=0
  if has_kind secretsengines.varroa.dev; then
    engines="$(engine_objects | jq -r '.[].metadata.name')"
    [ -z "$engines" ] || die "the SecretsEngine object $engines still uses this engine. Turn the feature off first."
  fi
  mapfile -t lines <"$list"
  # The last object goes first. stdin stays free for the answer of a person.
  for ((i = ${#lines[@]} - 1; i >= 0; i--)); do
    line="${lines[$i]}"
    [ -n "$line" ] || continue
    delete_line "$line" || failed=1
  done
  [ "$failed" -eq 0 ] || die "a line stays in $list. Run down again."
  say "each object of this run is gone"
}

# --- the proof ----------------------------------------------------------------

# Each row function prints what is wrong, and prints nothing when the row holds.
# A read that fails ends the script, so it is never a pass.

row_chart() {
  k get deployments,statefulsets --namespace="$release" -o json | jq -r '.items[] |
    select([.spec.template.spec.containers[].env[]? | .name] | index("VARROA_SECRETS_ENGINE")) |
    "\(.kind) \(.metadata.name) has the signal VARROA_SECRETS_ENGINE"'
  if has_kind secretsengines.varroa.dev; then
    k get secretsengines -o json | jq -r '.items[] | "SecretsEngine \(.metadata.name) exists"'
  fi
}

row_recorder() {
  k get deployments,statefulsets --namespace="$release" -o json | jq -r --arg s "$key_secret" '.items[] |
    select([.spec.template.spec.volumes[]?.secret.secretName] | index($s)) |
    "\(.kind) \(.metadata.name) mounts the Secret \($s)"'
}

# The Secret also holds password hashes, so the row prints a count only.
row_nats_grants() {
  k get secrets --namespace="$release" --field-selector=metadata.name=varroa-nats-auth-config -o json | jq -r '
    [.items[].data["auth.conf"] | @base64d | scan("varroa\\.ledger\\.identity")] | length |
    select(. > 0) | "the NATS users have \(.) identity grants"'
}

row_network_policy() {
  k get networkpolicies --namespace="$release" -o json | jq -r '.items[] |
    select(.metadata.name == "varroa-secrets-engine-egress") | "NetworkPolicy \(.metadata.name) exists"'
}

row_operator() {
  local uid
  uid="$(uid_of secret "$release" "$key_secret")"
  if [ -n "$uid" ]; then echo "Secret $release/$key_secret exists"; fi
}

# leftovers prints each object of a check that remains.
leftovers() {
  local kind
  k get namespaces,pods,services --all-namespaces -l "$label_key=$label_value" -o json |
    jq -r '.items[] | "\(.kind) \(.metadata.namespace // "-")/\(.metadata.name) remains"'
  for kind in cellpools.varroa.dev tenants.varroa.dev controllers.varroa.dev; do
    if has_kind "$kind"; then
      k get "$kind" --all-namespaces -o json | jq -r --arg k "$label_key" --arg v "$label_value" --arg p "$ns" '.items[] |
        select(.metadata.labels[$k]? == $v or .metadata.labels["varroa.dev/cell-pool"]? == $p) |
        "\(.kind) \(.metadata.namespace // "-")/\(.metadata.name) remains"'
    fi
  done
}

cmd_proof() {
  [ "$#" -eq 0 ] || usage
  local row out failed=0
  for row in row_chart row_recorder row_nats_grants row_network_policy row_operator leftovers; do
    out="$("$row")"
    if [ -n "$out" ]; then
      failed=1
      echo "FAIL $row"
      printf '%s\n' "$out" | sed 's/^/    /'
    else
      echo "ok   $row"
    fi
  done
  if list_is_empty; then
    echo "ok   list"
  else
    failed=1
    echo "FAIL list"
    sed 's/^/    /' "$list"
  fi
  [ "$failed" -eq 0 ] || die "the proof failed"
  say "nothing of the check remains, and the feature is off"
}

command="${1:-}"
case "$command" in
  up | trust | put | role | lock | unlock | audit | down | proof) ;;
  *) usage ;;
esac
shift
check_context
"cmd_$command" "$@"
