#!/usr/bin/env bash
# Makes, uses, and removes the throwaway engine and the throwaway cell of a live check.
#
# The engine is one pod in the namespace secrets-check. Its storage is in memory,
# and its unlock key and root token stay in a memory volume of the pod. The script
# never uses another engine, and it removes only the objects that it made. The forge of
# the check is one more pod of this kind.
#
# Run one command at a time, with one list. After a failed create, task finds its objects
# by name, so a second run at the same time can put an object of the first in its list.
#
# Usage: VARROA_LIVE_CONTEXT=<context> hack/secrets-engine-live.sh <command>
#
#   up                                       Makes the engine. Prints the chart values.
#   trust                                    Gives the public keys of Varroa to the engine.
#   put <path> <field>                       Stores one value from stdin. The secret then has only this field.
#   role <name> <claim>=<value>... -- <path>...
#                                            Lets the identities with these claims read these paths. A claim
#                                            with several values is there one time for each.
#   cell                                     Makes a pool with one cell, and a Tenant with two jobs.
#   forge [--secret]                         Makes a forge in one pod with one account and one repository, and
#                                            the job that scans it. --secret also makes the Git Secret of the
#                                            Tenant. A second forge --secret makes only that Secret again.
#                                            Prints the chart values, as JSON, that let the operator trust the forge.
#   model [--remove]                         Makes a model server, which prints the SHA-256 of each key that it
#                                            gets, and adds one provider for it to the AssistantConfig.
#                                            --remove takes only this provider out again, and fails when the
#                                            spec then differs from the one before. down does the same.
#   task                                     Makes a server that prints the SHA-256 of each key that it gets, and
#                                            two agent tasks that call it: live-engine with a declaration, and
#                                            live-secret with a Secret. Prints the chart values, as JSON, that
#                                            let a sandbox reach the server.
#   hold | release                           Holds one change of the cell in manual mode, or lets it through.
#   lock | unlock                            Seals or unseals the engine.
#   audit                                    Prints the time, operation, path, and result of each request.
#   search <place>...                        Looks for the value on stdin, and for each identity. The places are
#                                            mite, jenkins, store, blobs, bus, objects, and logs.
#   header <key id>                          Prints the first part of each identity of one key. Needs no cluster.
#   down                                     Removes each object of the list. Turn the feature off first.
#   proof                                    Fails when an object of a check or a part of the feature remains.
#
# Environment:
#   VARROA_LIVE_CONTEXT   The only kubectl context that the script accepts. Required.
#   VARROA_LIVE_RELEASE   Namespace of the Varroa release. Default: varroa-system.
#   VARROA_LIVE_LIST      File with one line for each object of this run: the kind, the
#                         namespace, the name, and the UID. The file holds no value and no token.
#   VARROA_LIVE_PROFILE   JenkinsVersionProfile of the cell. Required for cell.
#   VARROA_LIVE_JOBS      One input of a ComposedBundle, as JSON, that gives the content of
#                         hack/live-jobs. Default: that directory in the public repository.
#   VARROA_LIVE_BLOB_URL  URL of the bucket, when this machine needs another one than the
#                         recorder.
if [[ $- == *x* ]]; then
  # A trace prints each value that a variable gets.
  { set +x; } 2>/dev/null
  echo "secrets-engine-live: the trace of the shell is off, because it prints secrets" >&2
fi
set -euo pipefail
# A failed read in a command substitution must end the script.
shopt -s inherit_errexit

ns=secrets-check
pod=bao
address="http://bao.$ns.svc:8200"
agents=secrets-check-agents
pool=secrets-check
tenant=secrets-check
# The first job of hack/live-jobs. Its name is also the control text of a search.
control=varroa-live-control
# The forge of this check is also a pod in the namespace of the engine. The script never
# uses another forge. The names on it, and the id and the path of its token, follow.
forge_pod=forge
forge_url="http://$forge_pod.$ns.svc:3000"
forge_image=code.forgejo.org/forgejo/forgejo:15.0.9-rootless
# The operator calls a forge only with TLS on port 443, so a proxy in the pod adds it.
forge_tls_image=docker.io/nginxinc/nginx-unprivileged:1.27.5-alpine
forge_trust=/etc/varroa/live-check
forge_policy_name=secrets-check-forge
forge_account=varroa-secrets-check
forge_repo=pipeline
forge_token="live-check"
forge_id="live-forge"
forge_path=kv/live/forge
# The model server of this check, and its provider in the AssistantConfig of the cluster.
model_pod=model
model_image=docker.io/library/python:3.13-alpine
model_provider=lc-model
model_path=kv/live/model
# The server of the agent tasks of this check. The image also runs the tasks. A sandbox
# reaches the Service by its full name.
task_pod=task-host
task_host="$task_pod.$ns.svc.cluster.local"
task_id="live-task"
task_secret="live-task-key"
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

# listed_uid <kind> <namespace or -> <name> prints the UID that the list has.
listed_uid() {
  if [ -e "$list" ]; then awk -v k="$1" -v s="$2" -v n="$3" '$1 == k && $2 == s && $3 == n {print $4}' "$list"; fi
}

# create makes one object of the manifest on stdin and adds its line. The call
# fails when the object exists, so the list never holds an object of another person.
create() {
  local made
  made="$(k create -f - -o json)"
  # shellcheck disable=SC2046
  add_line $(jq -r '[.kind + (.apiVersion | split("/") | if length > 1 then "." + .[0] else "" end), .metadata.namespace // "-", .metadata.name, .metadata.uid] | join(" ")' < <(printf %s "$made"))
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
    claims="$(jq -c --arg c "${1%%=*}" --arg v "${1#*=}" '.[$c] = (if has($c) then [.[$c]] + [$v] | flatten else $v end)' <<<"$claims")"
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

# --- the cell -----------------------------------------------------------------

# wait_for <seconds> <text> <command>... waits until the command prints nothing. A
# caller tests its result, which turns off "set -e", so a failed read ends the script
# here: it must never count as an empty answer.
wait_for() {
  local end=$((SECONDS + $1)) text="$2" left
  shift 2
  while true; do
    left="$("$@")" || die "$text: the cluster does not answer"
    [ -n "$left" ] || return 0
    if [ "$SECONDS" -ge "$end" ]; then
      say "$text: $left"
      return 1
    fi
    sleep 5
  done
}

# pool_is_own tells whether the pool is an object of this run. A pool that is
# already gone is one too, while its line is in the list.
pool_is_own() {
  local listed live
  listed="$(listed_uid CellPool.varroa.dev - "$pool")"
  [ -n "$listed" ] || return 1
  live="$(uid_of cellpools.varroa.dev - "$pool")" || die "the cluster does not answer"
  [ -z "$live" ] || [ "$live" = "$listed" ]
}

# pool_cells prints a JSON list of the cells with the label of the pool.
pool_cells() {
  k get controllers.varroa.dev --namespace="$release" -l "varroa.dev/cell-pool=$pool" -o json | jq -c '.items'
}

# own_cell prints the name of the one cell of this run.
own_cell() {
  local names
  pool_is_own || die "the CellPool $pool is not an object of this run"
  names="$(pool_cells | jq -r '.[].metadata.name')"
  if [ -z "$names" ] || [ "$(wc -l <<<"$names")" -ne 1 ]; then die "the CellPool $pool does not have one cell"; fi
  echo "$names"
}

# own_pod prints the name of the pod of that cell. The operator adds the start of the
# UID to the name of the Controller (controllerPrefix in internal/controller).
own_pod() {
  local cell
  cell="$(own_cell)"
  k get controllers.varroa.dev "$cell" --namespace="$release" -o json | jq -r '.metadata |
    (if .name | test("^[a-z]") then .name else "c-" + .name end) as $name | .uid[0:8] as $uid |
    "\($name[0:(237 - ($uid | length))])-\($uid)-0"'
}

# cell_not_ready prints what the check still waits for.
cell_not_ready() {
  local placed
  placed="$(k get tenants.varroa.dev "$tenant" -o json |
    jq -r '[.status.conditions[]? | select(.type == "Placed")][0] | if .status == "True" then "" else "the Tenant is not placed (\(.reason // "no reason"))" end')" || return 1
  if [ -n "$placed" ]; then
    echo "$placed"
    return
  fi
  pool_cells | jq -r --arg t "$tenant" 'if any(.[]; .status.phase == "Connected" and (.status.cell.appliedTenants // [] | index($t)))
    then "" else "no cell has the job of the Tenant" end'
}

cmd_cell() {
  [ "$#" -eq 0 ] || usage
  if list_is_empty; then die "the list is empty. Run up first."; fi
  [ -n "${VARROA_LIVE_PROFILE:-}" ] || die "set VARROA_LIVE_PROFILE to the JenkinsVersionProfile of the cell"
  check_name "$VARROA_LIVE_PROFILE"
  local jobs='{"gitSource":{"repoURL":"https://github.com/VarroaCI/varroa-jenkins.git","path":"hack/live-jobs","revision":"main"}}'
  jobs="$(jq -ce 'objects' <<<"${VARROA_LIVE_JOBS:-$jobs}")" || die "VARROA_LIVE_JOBS is not a JSON object"
  create <<YAML
apiVersion: v1
kind: Namespace
metadata:
  name: $agents
  labels: {$label_key: $label_value}
YAML
  create <<YAML
apiVersion: varroa.dev/v1alpha1
kind: CellPool
metadata:
  name: $pool
  labels: {$label_key: $label_value}
spec:
  profileRef: $VARROA_LIVE_PROFILE
  warm: 1
  maxCells: 1
  maxTenantsPerCell: 1
YAML
  create <<YAML
apiVersion: varroa.dev/v1alpha1
kind: ComposedBundle
metadata:
  name: secrets-check
  namespace: $agents
  labels: {$label_key: $label_value}
spec:
  inputs: [$jobs]
YAML
  create <<YAML
apiVersion: varroa.dev/v1alpha1
kind: Tenant
metadata:
  name: $tenant
  labels: {$label_key: $label_value}
spec:
  displayName: Live check of the secrets engine
  namespaces: [$agents]
  # The API refuses each write of a Tenant with no member and no subject. No person is in this group.
  subjects: [{kind: Group, name: secrets-check-none}]
  pipelines:
    profile: $VARROA_LIVE_PROFILE
    cellPool: $pool
    agentNamespace: $agents
    members: 1
    standby: 0
    composedBundleRef: {name: secrets-check, namespace: $agents}
YAML
  wait_for 1200 "the cell is not ready" cell_not_ready || die "look at the Tenant and the cell. down removes them."
  say "the cell $release/$(own_cell) has the Tenant $tenant with the jobs of hack/live-jobs"
}

# --- the forge ----------------------------------------------------------------

# in_forge runs a shell script in the pod of the forge, as in_pod does for the engine.
in_forge() { k exec -i --namespace="$ns" "$forge_pod" -c forge -- sh -c "$1"; }

# forge_call <path> sends the JSON on stdin with POST. The credential is a file in the
# memory volume of the pod, so no process has it as an argument.
forge_call() {
  in_forge "curl -q -sS --fail --max-time 60 -K /run/check/curl -H 'Content-Type: application/json' \
    --data-binary @- -o /dev/null 'http://127.0.0.1:3000/api/v1$1'" || die "the forge refuses POST $1"
}

# forge_file <path> adds the file on stdin to the repository.
forge_file() {
  jq -Rs --arg p "$1" '{branch: "main", message: ("Add " + $p), content: @base64}' |
    forge_call "/repos/$forge_account/$forge_repo/contents/$1"
}

# forge_policy <name> <label> <value> <port> lets the pods with one label reach the forge.
# The rules of the cell and of the operator name no port of a forge in the cluster.
# Kubernetes adds the rules of all policies of a pod. A pod with no policy for its egress
# reaches the forge already, and this policy would then close each other way, so the
# function makes none.
forge_policy() {
  local policies
  policies="$(k get networkpolicies --namespace="$release" -o json)"
  if ! jq -e --arg l "$2" --arg v "$3" 'any(.items[].spec; (.policyTypes // [] | index("Egress")) and
      (.podSelector == {} or .podSelector == {matchLabels: {($l): $v}}))' <<<"$policies" >/dev/null; then
    say "no policy limits the egress of the pods with $2=$3"
    return
  fi
  create <<YAML
apiVersion: networking.k8s.io/v1
kind: NetworkPolicy
metadata:
  name: $1
  namespace: $release
  labels: {$label_key: $label_value}
spec:
  podSelector: {matchLabels: {$2: $3}}
  policyTypes: [Egress]
  egress:
    - to:
        - namespaceSelector: {matchLabels: {kubernetes.io/metadata.name: $ns}}
          podSelector: {matchLabels: {app: $forge_pod}}
      ports: [{protocol: TCP, port: $4}]
YAML
}

# forge_ca makes the ConfigMap with the certificate of the forge. Its key stays in the
# memory volume of the pod.
forge_ca() {
  in_forge 'cat /run/tls/cert.pem' </dev/null |
    jq -Rs --arg n "$forge_policy_name" --arg s "$release" --arg k "$label_key" --arg v "$label_value" '
      select(startswith("-----BEGIN CERTIFICATE-----")) |
      {apiVersion: "v1", kind: "ConfigMap", metadata: {name: $n, namespace: $s, labels: {($k): $v}}, data: {"forge.pem": .}}' |
    create
}

# forge_secret makes the Git Secret of the Tenant with the token on stdin.
forge_secret() {
  local token
  token="$(cat)"
  [ -n "$token" ] || die "the engine has no token at $forge_path. Run down first."
  printf %s "$token" | jq -Rs --arg n "$forge_id" --arg s "$agents" --arg u "$forge_account" --arg k "$label_key" --arg v "$label_value" '{
    apiVersion: "v1", kind: "Secret", metadata: {name: $n, namespace: $s,
      labels: {"varroa.dev/tenant-credential": "true", ($k): $v},
      annotations: {"varroa.dev/credential-id": $n, "varroa.dev/credential-kind": "usernamePassword"}},
    stringData: {username: $u, password: .}}' | create
  say "the Secret $agents/$forge_id has the token"
}

cmd_forge() {
  local secret="" clone patch app
  if [ "${1:-}" = --secret ]; then secret=1; shift; fi
  [ "$#" -eq 0 ] || usage
  [ -n "$(listed_uid ComposedBundle.varroa.dev "$agents" secrets-check)" ] || die "the list has no cell. Run cell first."
  if [ -n "$(listed_uid Pod "$ns" "$forge_pod")" ]; then
    [ -n "$secret" ] || die "the list already has a forge. Run down first."
    in_pod "set -e; $login bao kv get -field=password '$forge_path'" </dev/null | forge_secret
    return
  fi

  create <<YAML
apiVersion: v1
kind: Service
metadata:
  name: $forge_pod
  namespace: $ns
  labels: {$label_key: $label_value}
spec:
  selector: {app: $forge_pod}
  ports:
    - {name: http, port: 3000, targetPort: 3000}
    - {name: https, port: 443, targetPort: 8443}
YAML
  create <<YAML
apiVersion: v1
kind: Pod
metadata:
  name: $forge_pod
  namespace: $ns
  labels: {app: $forge_pod, $label_key: $label_value}
spec:
  restartPolicy: Never
  automountServiceAccountToken: false
  securityContext:
    runAsNonRoot: true
    runAsUser: 1000
    runAsGroup: 1000
    fsGroup: 1000
    seccompProfile: {type: RuntimeDefault}
  initContainers:
    - name: cert
      image: $forge_image
      command: ["sh", "-c", 'umask 077; cd /run/tls && forgejo cert --host "$forge_pod.$ns.svc" --ca --duration 48h --ecdsa-curve P256']
      resources:
        requests: {cpu: 50m, memory: 64Mi}
        limits: {memory: 256Mi}
      securityContext:
        allowPrivilegeEscalation: false
        readOnlyRootFilesystem: true
        capabilities: {drop: [ALL]}
      volumeMounts:
        - {name: tls, mountPath: /run/tls}
        - {name: temp, mountPath: /tmp}
  containers:
    - name: tls
      image: $forge_tls_image
      command: ["sh", "-c", 'printf %s "\$PROXY_CONFIG" >/tmp/proxy.conf; exec nginx -c /tmp/proxy.conf']
      env:
        - name: PROXY_CONFIG
          value: |
            daemon off;
            pid /tmp/nginx.pid;
            error_log stderr;
            events {}
            http {
              access_log off;
              client_body_temp_path /tmp/body;
              proxy_temp_path /tmp/proxy;
              fastcgi_temp_path /tmp/fastcgi;
              uwsgi_temp_path /tmp/uwsgi;
              scgi_temp_path /tmp/scgi;
              server {
                listen 8443 ssl;
                ssl_certificate /run/tls/cert.pem;
                ssl_certificate_key /run/tls/key.pem;
                location / { proxy_pass http://127.0.0.1:3000; }
              }
            }
      ports: [{containerPort: 8443}]
      resources:
        requests: {cpu: 10m, memory: 16Mi}
        limits: {memory: 64Mi}
      securityContext:
        allowPrivilegeEscalation: false
        readOnlyRootFilesystem: true
        capabilities: {drop: [ALL]}
      volumeMounts:
        - {name: tls, mountPath: /run/tls, readOnly: true}
        - {name: proxy, mountPath: /tmp}
    - name: forge
      image: $forge_image
      env:
        - {name: ROOT_URL, value: "$forge_url/"}
        - {name: INSTALL_LOCK, value: "true"}
        - {name: DISABLE_REGISTRATION, value: "true"}
        # The operator finds the kind of a forge with no credential. The repository is private.
        - {name: REQUIRE_SIGNIN_VIEW, value: "false"}
        - {name: DISABLE_SSH, value: "true"}
      ports: [{containerPort: 3000}]
      readinessProbe:
        httpGet: {path: /api/healthz, port: 3000}
        periodSeconds: 2
      resources:
        requests: {cpu: 50m, memory: 256Mi}
        limits: {memory: 768Mi}
      securityContext:
        allowPrivilegeEscalation: false
        readOnlyRootFilesystem: true
        capabilities: {drop: [ALL]}
      volumeMounts:
        - {name: state, mountPath: /var/lib/gitea}
        - {name: temp, mountPath: /tmp}
        - {name: check, mountPath: /run/check}
        - {name: tls, mountPath: /run/tls, readOnly: true}
  volumes:
    - name: tls
      emptyDir: {medium: Memory, sizeLimit: 1Mi}
    - name: proxy
      emptyDir: {medium: Memory, sizeLimit: 32Mi}
    - name: state
      emptyDir: {medium: Memory, sizeLimit: 256Mi}
    - name: temp
      emptyDir: {medium: Memory, sizeLimit: 64Mi}
    - name: check
      emptyDir: {medium: Memory, sizeLimit: 1Mi}
YAML
  k wait --namespace="$ns" --for=condition=Ready --timeout=300s "pod/$forge_pod" >&2
  app="$(k get pod "$(own_pod)" --namespace="$release" -o json | jq -er .metadata.labels.app)"
  forge_policy "$forge_policy_name" app "$app" 3000
  forge_policy "$forge_policy_name-operator" app.kubernetes.io/component varroa-operator 8443
  forge_ca

  # The forge has no administrator. The token live-setup makes the repository, and it
  # never leaves the memory volume of the pod. The command line of the forge refuses an
  # account that exists.
  in_forge "set -e; umask 077
    new_token() { forgejo admin user generate-access-token --username '$forge_account' --token-name \"\$1\" --scopes \"\$2\" --raw; }
    forgejo admin user create --username '$forge_account' --email '$forge_account@example.invalid' \
      --random-password --must-change-password=false >/dev/null
    setup=\$(new_token live-setup write:user,write:repository)
    printf 'header = \"Authorization: token %s\"\n' \"\$setup\" >/run/check/curl
    new_token '$forge_token' write:repository >/run/check/token" </dev/null
  jq -n --arg n "$forge_repo" '{name: $n, private: true, auto_init: true, default_branch: "main"}' | forge_call /user/repos

  clone="$forge_url/$forge_account/$forge_repo.git"
  forge_file vars/liveLibrary.groovy <<'GROOVY'
def call() {
  echo 'the library of the live check'
}
GROOVY
  # The Jenkinsfile names the credential in the four ways of a present pipeline.
  forge_file Jenkinsfile <<GROOVY
library identifier: 'live@main', retriever: modernSCM(
  [\$class: 'GitSCMSource', remote: '$clone', credentialsId: '$forge_id'])

pipeline {
  agent { label 'secrets-check-default' }
  options { skipDefaultCheckout() }
  parameters { booleanParam(name: 'WAIT', defaultValue: false) }
  stages {
    stage('read') {
      steps {
        liveLibrary()
        checkout scm
        withCredentials([usernamePassword(credentialsId: '$forge_id', usernameVariable: 'LIVE_USER', passwordVariable: 'LIVE_TOKEN')]) {
          sh 'test -n "\$LIVE_TOKEN"'
          script {
            if (params.WAIT) { input 'Continue the live check' }
          }
          echo "the value is \${env.LIVE_TOKEN}"
        }
      }
    }
  }
}
GROOVY
  in_forge 'cat /run/check/token' </dev/null | cmd_put "$forge_path" password
  if [ -n "$secret" ]; then in_forge 'cat /run/check/token' </dev/null | forge_secret; fi

  # The bundle is an object of this run. Its second input has the job that scans the repository.
  patch="$(k get composedbundles.varroa.dev secrets-check --namespace="$agents" -o json | jq -ce --arg r "$clone" '.spec.inputs[0] as $jobs |
    select($jobs | [paths] | index([["gitSource", "path"]]) or index([["ociSource", "path"]])) |
    {spec: {inputs: [$jobs, ($jobs | (.gitSource, .ociSource | select(.).path) |= sub("live-jobs$"; "live-forge"))],
      variables: {live_forge_remote: $r}}}')" || die "the bundle secrets-check has no input with a path"
  k patch composedbundles.varroa.dev secrets-check --namespace="$agents" --type=merge -p "$patch" >&2
  say "the forge $forge_url has the private repository $forge_account/$forge_repo, and $forge_path has its token"
  say "the forge calls of the operator need the chart values on stdout. Helm replaces a list, so put the"
  say "present items of the release into each list. Before down, set the three lists back: with --reuse-values,"
  say "an upgrade without these values keeps them."
  # SSL_CERT_DIR replaces only the directory of the certificates. The file of the image stays in use.
  jq -n --arg d "$forge_trust" --arg c "$forge_policy_name" '{operator: {env: [{name: "SSL_CERT_DIR", value: $d}],
    extraVolumes: [{name: "live-check", configMap: {name: $c, optional: true}}],
    extraVolumeMounts: [{name: "live-check", mountPath: $d, readOnly: true}]}}'
}

# --- the model ----------------------------------------------------------------

assistant_config() { k get assistantconfigs.varroa.dev varroa-assistant -o json; }

# model_not_ready prints what the operator still has to do for the provider. The
# message of the condition names each provider with no egress rule.
model_not_ready() {
  assistant_config | jq -r --arg p "$model_provider" '
    ([.status.conditions[]? | select(.type == "EgressReady")][0].message // "") as $egress |
    if .status.observedGeneration != .metadata.generation then "the operator did not read the object"
    elif any(.status.providers[]?; .name == $p) | not then "the status does not name the provider"
    elif $egress | contains($p) then $egress
    else "" end'
}

# model_patch_failed ends the script after a failed patch. The server can apply a patch
# whose answer is lost, so only the object tells whether the provider is there. The saved
# copy goes only when the object proves that the provider is absent.
model_patch_failed() {
  local live there
  if live="$(assistant_config)" &&
    there="$(jq --arg p "$model_provider" 'any(.spec.providers[]; .name == $p)' <<<"$live")"; then
    if [ "$there" = false ]; then
      rm -f "$list.model"
      die "the patch failed, and the AssistantConfig does not have the provider $model_provider"
    fi
    die "the patch failed, but the AssistantConfig has the provider $model_provider. Run model --remove."
  fi
  die "the patch failed, and the AssistantConfig does not answer. The provider $model_provider can be there. Run model --remove."
}

cmd_model() {
  if [ "${1:-}" = --remove ]; then
    [ "$#" -eq 1 ] || usage
    [ -s "$list.model" ] || die "no provider of this check is in the AssistantConfig"
    remove_model_provider || die "the AssistantConfig still needs a look"
    return
  fi
  [ "$#" -eq 0 ] || usage
  if list_is_empty; then die "the list is empty. Run up first."; fi
  [ ! -e "$list.model" ] || die "the provider is already there. Run model --remove first."
  local engine live patch
  engine="$(engine_objects | jq -r '.[0].metadata.name // ""')"
  [ -n "$engine" ] || die "no SecretsEngine object has the address $address"
  live="$(assistant_config)"
  jq -e --arg p "$model_provider" '(.spec.providers | length > 0) and all(.spec.providers[]; .name != $p)' <<<"$live" >/dev/null ||
    die "the AssistantConfig has no provider, or it already has $model_provider"

  if [ -z "$(listed_uid Pod "$ns" "$model_pod")" ]; then key_server "$model_pod"; fi
  k wait --namespace="$ns" --for=condition=Ready --timeout=300s "pod/$model_pod" >&2

  # The object is not an object of this run, so the script saves its spec, which holds
  # no key. The version in the patch refuses a change between the read and the write.
  (umask 077; jq '{uid: .metadata.uid, spec: .spec}' <<<"$live" >"$list.model")
  patch="$(jq -c --arg p "$model_provider" --arg u "http://$model_pod.$ns.svc/v1" --arg e "$engine" --arg path "$model_path" '[
    {op: "test", path: "/metadata/resourceVersion", value: .metadata.resourceVersion},
    {op: "add", path: "/spec/providers/-", value: {name: $p, kind: "openai-compatible", baseURL: $u,
      models: ["live-check"], trust: "internal", auth: "apiKey",
      engineRef: {engine: $e, role: "live-model", path: $path, field: "key"}}}]' <<<"$live")"
  k patch assistantconfigs.varroa.dev varroa-assistant --type=json -p "$patch" >&2 || model_patch_failed
  wait_for 120 "the provider is not ready" model_not_ready || die "look at the status of the AssistantConfig. Then run model --remove."
  say "the AssistantConfig has the provider $model_provider, which reads the field key at $model_path with the role live-model"
}

# remove_model_provider takes the provider of this check out of the AssistantConfig, and
# compares the spec with the saved one. It changes nothing else, also on a difference.
# The caller tests its result, which turns off "set -e", so each step names its failure.
remove_model_provider() {
  local live patch
  live="$(assistant_config)" || return 1
  if [ "$(jq -r .metadata.uid <<<"$live")" != "$(jq -r .uid "$list.model")" ]; then
    say "the AssistantConfig is another object now. Look at it, and remove the file $list.model."
    return 1
  fi
  patch="$(jq -c --arg p "$model_provider" '[.spec.providers[].name] | index($p) // empty' <<<"$live")" || return 1
  if [ -n "$patch" ]; then
    patch="$(jq -c --arg i "$patch" --arg p "$model_provider" '[
      {op: "test", path: "/metadata/resourceVersion", value: .metadata.resourceVersion},
      {op: "test", path: "/spec/providers/\($i)/name", value: $p},
      {op: "remove", path: "/spec/providers/\($i)"}]' <<<"$live")" || return 1
    k patch assistantconfigs.varroa.dev varroa-assistant --type=json -p "$patch" >&2 || return 1
    live="$(assistant_config)" || return 1
  fi
  if ! diff <(jq -S .spec "$list.model") <(jq -S .spec <<<"$live") >&2; then
    say "the spec of the AssistantConfig differs from the saved one. Another person can have changed it."
    say "Look at the difference, and then remove the file $list.model."
    return 1
  fi
  rm -f "$list.model"
  say "the provider $model_provider is gone, and the spec equals the saved one"
}

# key_server <name> makes one pod with a Service. It prints the SHA-256 of each key that
# it gets.
key_server() {
  jq -Rs --arg n "$1" --arg s "$ns" --arg k "$label_key" --arg v "$label_value" '
    {apiVersion: "v1", kind: "ConfigMap", metadata: {name: $n, namespace: $s, labels: {($k): $v}}, data: {"server.py": .}}' \
    "$root/hack/live-model/server.py" | create
  create <<YAML
apiVersion: v1
kind: Service
metadata:
  name: $1
  namespace: $ns
  labels: {$label_key: $label_value}
spec:
  selector: {app: $1}
  ports: [{name: http, port: 80, targetPort: 8080}]
YAML
  create <<YAML
apiVersion: v1
kind: Pod
metadata:
  name: $1
  namespace: $ns
  labels: {app: $1, $label_key: $label_value}
spec:
  restartPolicy: Never
  automountServiceAccountToken: false
  securityContext:
    runAsNonRoot: true
    runAsUser: 1000
    runAsGroup: 1000
    seccompProfile: {type: RuntimeDefault}
  containers:
    - name: $1
      image: $model_image
      command: [python3, /run/program/server.py]
      ports: [{containerPort: 8080}]
      readinessProbe:
        httpGet: {path: /, port: 8080}
        periodSeconds: 2
      resources:
        requests: {cpu: 10m, memory: 32Mi}
        limits: {memory: 128Mi}
      securityContext:
        allowPrivilegeEscalation: false
        readOnlyRootFilesystem: true
        capabilities: {drop: [ALL]}
      volumeMounts: [{name: program, mountPath: /run/program}]
  volumes:
    - name: program
      configMap: {name: $1}
YAML
}

# --- the agent tasks ----------------------------------------------------------

# live_task <name> <image> makes one agent task. stdin has the source of its key, as JSON.
live_task() {
  jq --arg n "$1" --arg i "$2" --arg s "$agents" --arg t "$tenant" --arg h "$task_host" --arg k "$label_key" --arg v "$label_value" \
    --rawfile p "$root/hack/live-task/call.py" '{
      apiVersion: "varroa.dev/v1alpha1", kind: "AgentTask", metadata: {name: $n, namespace: $s, labels: {($k): $v}},
      spec: {tenantRef: {name: $t}, image: $i, command: ["python3", "-c", $p, "http://\($h)/"], limits: {timeout: "5m"},
        reach: [{host: $h, port: 80, scheme: "http", env: "LIVE_KEY", credential: .}]}}' | create
}

# task_objects prints the kind, the namespace, and the name of each object that task makes.
task_objects() {
  printf '%s\n' "ConfigMap $ns $task_pod" "Service $ns $task_pod" "Pod $ns $task_pod" "Secret $agents $task_secret" \
    "AgentTask.varroa.dev $agents live-engine" "AgentTask.varroa.dev $agents live-secret"
}

# task_failed runs when task ends early. The server can make an object whose answer is
# lost, so only a new read tells what is there. No object of these names was there before,
# so each one goes into the list.
task_failed() {
  local kind namespace name uid
  while read -r kind namespace name; do
    [ -z "$(listed_uid "$kind" "$namespace" "$name")" ] || continue
    if ! uid="$(uid_of "$kind" "$namespace" "$name" </dev/null)"; then
      say "the cluster does not answer, so $kind $namespace/$name can be there. down and proof look for its label."
    elif [ -n "$uid" ]; then
      add_line "$kind" "$namespace" "$name" "$uid"
      say "$kind $namespace/$name is there, although its create failed"
    fi
  done < <(task_objects)
  say "task did not end. Run down."
}

cmd_task() {
  [ "$#" -eq 0 ] || usage
  [ -n "$(listed_uid Tenant.varroa.dev - "$tenant")" ] || die "the list has no cell. Run cell first."
  [ -z "$(listed_uid Pod "$ns" "$task_pod")" ] || die "the list already has the agent tasks. Run down first."
  has_kind agenttasks.varroa.dev || die "the cluster does not serve the kind AgentTask"
  local image key kind namespace name uid
  while read -r kind namespace name; do
    uid="$(uid_of "$kind" "$namespace" "$name" </dev/null)"
    [ -z "$uid" ] || die "$kind $namespace/$name is already there"
  done < <(task_objects)
  trap task_failed EXIT
  key_server "$task_pod"
  k wait --namespace="$ns" --for=condition=Ready --timeout=300s "pod/$task_pod" >&2
  # A task needs a digest. The node gives the one of the image that it pulled.
  image="$(k get pod "$task_pod" --namespace="$ns" -o json | jq -r '.status.containerStatuses[0].imageID | sub("^[a-z-]+://"; "")')"
  [[ "$image" =~ ^[^@\ ]+@sha256:[a-f0-9]{64}$ ]] || die "the node gives no digest of the image $model_image"

  key="$(head -c 24 /dev/urandom | base64)"
  printf %s "$key" | jq -Rs --arg n "$task_secret" --arg s "$agents" --arg h "$task_host" --arg k "$label_key" --arg v "$label_value" '{
    apiVersion: "v1", kind: "Secret", metadata: {name: $n, namespace: $s, labels: {($k): $v},
      annotations: {"varroa.dev/allowed-hosts": $h}}, stringData: {key: .}}' | create
  say "the SHA-256 of the key in the Secret $agents/$task_secret is $(printf %s "$key" | sha256sum | cut -d' ' -f1)"
  jq -n --arg i "$task_id" '{engineCredential: $i}' | live_task live-engine "$image"
  jq -n --arg n "$task_secret" '{secretRef: {name: $n, key: "key"}}' | live_task live-secret "$image"
  say "the tasks run the image $image. The Tenant $tenant must declare $task_id."
  say "a sandbox reaches $task_host with the chart values on stdout. Helm replaces a list, so put the"
  say "present items of the release into each list. Before down, set the two lists back."
  jq -n --arg h "$task_host" --arg s "$ns" --arg p "$task_pod" '{agentTasks: {reach: {allowedInternalHosts: [$h]},
    substrate: {gatewayEgressPolicy: {allow: [{namespace: $s, podSelector: {app: $p}, ports: [8080]}]}}}}'
  trap - EXIT
}

# --- the held change ----------------------------------------------------------

# not_held and not_released print the state of the cell that the check waits for.
not_held() {
  k get controllers.varroa.dev "$1" --namespace="$release" -o json |
    jq -r 'if .status.pendingRestart then "" else "no change waits" end'
}
not_released() {
  k get controllers.varroa.dev "$1" --namespace="$release" -o json | jq -r '.status |
    if .pendingRestart then "the change still waits"
    elif .lastApplyResult.succeeded == true and .lastApplyResult.hash == .desiredStateHash then ""
    else "the cell did not apply the change" end'
}

cmd_hold() {
  [ "$#" -eq 0 ] || usage
  local cell live policy
  cell="$(own_cell)"
  [ ! -s "$list.hold" ] || die "a change is already on hold. Run release first."
  live="$(k get controllers.varroa.dev "$cell" --namespace="$release" -o json)"
  policy="$(jq -c '.spec.reconciliationPolicy // null' <<<"$live")"
  jq -n --argjson p "$policy" --arg u "$(jq -r .metadata.uid <<<"$live")" '{uid: $u, policy: $p}' >"$list.hold"
  k patch controllers.varroa.dev "$cell" --namespace="$release" --type=merge \
    -p '{"spec":{"reconciliationPolicy":{"mode":"manual"}}}' >&2
  # The pool is an object of this run, and its signatures are in the content of the cell.
  k patch cellpools.varroa.dev "$pool" --type=merge \
    -p '{"spec":{"approvedSignatures":["staticMethod java.lang.Math abs int"]}}' >&2
  wait_for 300 "the cell holds no change" not_held "$cell" || die "run release, and then hold again"
  say "the cell $release/$cell is in manual mode, and one change waits"
}

cmd_release() {
  [ "$#" -eq 0 ] || usage
  local cell patch
  cell="$(own_cell)"
  [ -s "$list.hold" ] || die "no change is on hold"
  [ "$(uid_of controllers.varroa.dev "$release" "$cell")" = "$(jq -r .uid "$list.hold")" ] ||
    die "the cell of hold is gone. Remove the file $list.hold."
  # The earlier mode lets the change through, because the cell of a pool is not manual.
  patch="$(jq -c 'if .policy then [{op: "add", path: "/spec/reconciliationPolicy", value: .policy}]
    else [{op: "remove", path: "/spec/reconciliationPolicy"}] end' "$list.hold")"
  k patch controllers.varroa.dev "$cell" --namespace="$release" --type=json -p "$patch" >&2
  rm -f "$list.hold"
  wait_for 600 "the change is not on the cell" not_released "$cell" || die "look at the cell $release/$cell"
  say "the cell $release/$cell has the change and its earlier mode"
}

# --- the search ---------------------------------------------------------------

# header prints the encoded header that starts each identity of one key.
cmd_header() {
  [ "$#" -eq 1 ] || usage
  [[ "$1" =~ ^[A-Za-z0-9_-]+$ ]] || die "the key id is not valid"
  printf '{"alg":"RS256","kid":"%s","typ":"JWT"}' "$1" | base64 | tr -d '\n=' | tr '+/' '-_'
  echo
}

# scan <format> <name>... reads the data on stdin. The texts go through a pipe, so
# no process has one of them as an argument.
scan() { "$work/livesearch" -needles <(printf '%s\0' "${needles[@]}") "$@"; }

# Each search_ function reads one place and prints the lines of livesearch. A read
# that fails ends the search with an error.

search_mite() {
  k exec --namespace="$release" "$(own_pod)" -c mite -- tar -C /var/run/varroa -chf - . | scan tar mite
}

search_jenkins() {
  # tar ends with 1 when a file changes during the read.
  k exec --namespace="$release" "$(own_pod)" -c jenkins -- \
    sh -c 'tar -C /var/jenkins_home -cf - . 2>/dev/null || [ $? -eq 1 ]' | scan tar jenkins
}

search_store() {
  local primary
  primary="$(k get pods --namespace="$release" -l cnpg.io/cluster=varroa-recordstore,cnpg.io/instanceRole=primary -o name)"
  [ -n "$primary" ] || die "store: the release has no database pod, and the search reads no other database"
  k exec --namespace="$release" "$primary" -c postgres -- pg_dump --data-only varroa | scan raw store
}

search_blobs() {
  local recorder url secret since
  recorder="$(k get deployments --namespace="$release" -l app.kubernetes.io/component=varroa-recorder -o json | jq -c '.items[0].spec.template.spec.containers[0].env // []')"
  url="${VARROA_LIVE_BLOB_URL:-$(jq -r '.[] | select(.name == "VARROA_BLOBSTORE_URL") | .value // ""' <<<"$recorder")}"
  case "$url" in
    "") die "blobs: the recorder names no bucket" ;;
    pgblob:*) die "blobs: the blobs are in the record store. Search the place store." ;;
  esac
  since="$(k get namespace "$ns" -o 'jsonpath={.metadata.creationTimestamp}')"
  secret="$(jq -r '.[] | select(.name == "AWS_ACCESS_KEY_ID") | .valueFrom.secretKeyRef.name // ""' <<<"$recorder")"
  (
    if [ -n "$secret" ]; then
      # A pipe and no here-string: bash can write a here-string to a file.
      secret="$(k get secret "$secret" --namespace="$release" -o json)"
      AWS_ACCESS_KEY_ID="$(jq -r '.data["access-key-id"] // "" | @base64d' < <(printf %s "$secret"))"
      AWS_SECRET_ACCESS_KEY="$(jq -r '.data["secret-access-key"] // "" | @base64d' < <(printf %s "$secret"))"
      AWS_SESSION_TOKEN="$(jq -r '.data["session-token"] // "" | @base64d' < <(printf %s "$secret"))"
      export AWS_ACCESS_KEY_ID AWS_SECRET_ACCESS_KEY AWS_SESSION_TOKEN
    fi
    export LIVESEARCH_BLOB_URL="$url"
    scan blobs "$since" </dev/null
  )
}

search_bus() {
  local pods name try dirs=() key
  pods="$(k get pods --namespace="$release" -l app.kubernetes.io/name=nats,app.kubernetes.io/component=nats -o json | jq -r '.items[].metadata.name')"
  [ -n "$pods" ] || die "bus: the release has no NATS pod"
  # The copy on this machine keeps the encryption of the store.
  for name in $pods; do
    mkdir "$work/$name"
    # A file can end early in a copy of a live store, so the copy has three attempts.
    # shellcheck disable=SC2016
    for try in 1 2 3 failed; do
      [ "$try" != failed ] || die "bus: the store of $name does not copy"
      if k exec --namespace="$release" "$name" -c nats -- sh -c 'tar -C /data -cf - "jetstream/\$G"' |
        tar -C "$work/$name" --no-same-permissions -xf -; then break; fi
    done
    dirs+=("$work/$name")
  done
  key="$(k get secret varroa-nats-js-key --namespace="$release" -o json | jq -r '.data.key | @base64d')"
  [ -n "$key" ] || die "bus: the Secret varroa-nats-js-key holds no key"
  needles+=("js-key=$key")
  scan bus "${dirs[@]}" </dev/null
}

search_objects() {
  local kinds own kind space
  kinds="$(k api-resources --namespaced --verbs=list -o name)" || die "objects: the cluster does not list its kinds"
  own="$(k api-resources --namespaced=false --api-group=varroa.dev --verbs=list -o name)"
  for kind in $kinds; do
    # The numbers of the metrics API hold no text.
    [[ "$kind" != *.metrics.k8s.io ]] || continue
    # The namespace of the engine holds the values, so it is not a place.
    for space in "$release" "$agents"; do
      k get "$kind" --namespace="$space" -o json | scan json objects
    done
  done
  for kind in $own; do
    k get "$kind" -o json | scan json objects
  done
}

search_logs() {
  local space rows name container restarts
  for space in "$release" "$agents"; do
    rows="$(k get pods --namespace="$space" -o json | jq -r '.items[] | .metadata.name as $p |
      (.status.initContainerStatuses // []) + (.status.containerStatuses // []) | .[] |
      select(.state.waiting | not) | "\($p) \(.name) \(.restartCount)"')"
    while read -r name container restarts; do
      [ -n "$name" ] || continue
      k logs --namespace="$space" "$name" -c "$container" --tail=-1 </dev/null | scan raw "logs/$name/$container"
      if [ "$restarts" -gt 0 ]; then
        # The log of the container before the restart can be gone.
        { k logs --namespace="$space" "$name" -c "$container" --previous --tail=-1 </dev/null 2>/dev/null || true; } |
          scan raw "logs/$name/$container/before"
      fi
    done <<<"$rows"
  done
}

# make_work makes the directory of the search. It holds the program and the copies of
# the bus, and no other user can read it. Each end of the script removes it, also an
# error, a hangup, an interrupt, and a stop. Bash runs a trap after the present
# command ends. Only SIGKILL leaves the directory.
make_work() {
  work=""
  trap 'rm -rf "$work"' EXIT
  trap 'exit 129' HUP
  trap 'exit 130' INT
  trap 'exit 143' TERM
  umask 077
  work="$(mktemp -d)"
}

cmd_search() {
  [ "$#" -ge 1 ] || usage
  local place value kid kids out hits parts failed=0
  for place in "$@"; do
    case "$place" in
      mite | jenkins | store | blobs | bus | objects | logs) ;;
      *) die "there is no place $place" ;;
    esac
  done
  command -v go >/dev/null || die "go is not on PATH"
  own_cell >/dev/null
  [ ! -t 0 ] || die "search reads the value from stdin"
  value="$(cat)"
  [ "${#value}" -ge 12 ] || die "the value on stdin has less than 12 characters"
  needles=("value=$value" "control=$control")
  kids="$(engine_objects | jq -r '.[].status.identity.keys[]?.kid')"
  [ -n "$kids" ] || die "status.identity holds no key, so the search cannot find an identity"
  for kid in $kids; do needles+=("identity=$(cmd_header "$kid")"); done

  make_work
  (cd "$root" && go build -o "$work/livesearch" ./hack/livesearch)
  for place in "$@"; do
    # A shell of its own keeps "set -e" for the steps of the place.
    set +e
    out="$(set -e; "search_$place")"
    parts=$?
    set -e
    if [ "$parts" -ne 0 ]; then
      failed=1
      echo "FAIL $place: the read did not end"
      continue
    fi
    hits="$(grep -E '^hit (value|identity) ' <<<"$out" | sort -u || true)"
    parts="$(awk '$1 == "done" {n += $2} END {print n + 0}' <<<"$out")"
    if [ -n "$hits" ]; then
      failed=1
      echo "FAIL $place"
      printf '%s\n' "$hits" | sed 's/^hit /    /'
    elif [ "$parts" -eq 0 ]; then
      failed=1
      echo "FAIL $place: there was nothing to read"
    elif [[ "$place" != mite && "$place" != logs ]] && ! grep -q '^hit control ' <<<"$out"; then
      failed=1
      echo "FAIL $place: the search does not find its control text. Run the job $control first."
    else
      echo "ok   $place: read $parts part(s)"
    fi
  done
  [ "$failed" -eq 0 ] || die "the search failed"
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

# busy_cells prints the cells of the pool that name a tenant or can still run its build.
busy_cells() {
  pool_cells | jq -r '[.[] | select((.status.cell.tenants // []) + (.status.cell.appliedTenants // []) +
    (.status.pendingItemDeletions // []) | length > 0) | .metadata.name] | join(" ")' || return 1
  k get pods --namespace="$agents" -l jenkins=slave -o json | jq -r '.items[] | "agent pod \(.metadata.name)"'
}

cell_names() { pool_cells | jq -r '[.[].metadata.name] | join(" ")'; }

# delete_cells removes the Tenant, the pool, and the cells of the pool. The operator
# deletes a cell with its pool only when the cell has no tenant, so the Tenant goes
# first. The line of the pool stays until the cells are gone: without it, a second
# down would not know that the cells are from this run.
delete_cells() {
  local uid live names name
  uid="$(listed_uid Tenant.varroa.dev - "$tenant")"
  if [ -n "$uid" ]; then
    delete_line "Tenant.varroa.dev - $tenant $uid" || return 1
  fi
  wait_for 1200 "a cell is not free" busy_cells || return 1
  pool_is_own || { foreign_pool; return 1; }
  live="$(uid_of cellpools.varroa.dev - "$pool")" || return 1
  if [ -n "$live" ]; then
    k delete cellpools.varroa.dev "$pool" --wait=true --timeout=600s >&2 || say "the CellPool $pool still waits for its cells"
  fi
  names="$(cell_names)" || return 1
  if [ -n "$names" ]; then
    say "these cells remain, and down deletes them: $names"
    pool_is_own || { foreign_pool; return 1; }
    for name in $names; do
      k delete controllers.varroa.dev "$name" --namespace="$release" --wait=true --timeout=600s >&2 || return 1
    done
  fi
  k wait --for=delete "cellpools.varroa.dev/$pool" --timeout=300s >&2 || return 1
  uid="$(listed_uid CellPool.varroa.dev - "$pool")"
  remove_line "CellPool.varroa.dev - $pool $uid"
  rm -f "$list.hold"
}

foreign_pool() { say "the CellPool $pool is not an object of this run. It stays, and its cells stay."; }

cmd_down() {
  [ "$#" -eq 0 ] || usage
  local foreign=0 live=""
  if has_kind cellpools.varroa.dev; then live="$(uid_of cellpools.varroa.dev - "$pool")"; fi
  if [ -n "$live" ] && ! pool_is_own; then
    foreign_pool
    foreign=1
  fi
  if list_is_empty && [ "$foreign" -eq 1 ]; then die "the list is empty, and the pool $pool is from another person"; fi
  local left
  if list_is_empty; then
    left="$(leftovers)"
    [ -z "$left" ] || die "the list is empty, but an object of a check is there. Remove it by hand: $left"
    say "the list is empty, so there is nothing to remove"
    return
  fi
  local engines line lines=() i failed=0
  if has_kind secretsengines.varroa.dev; then
    engines="$(engine_objects | jq -r '.[].metadata.name')"
    [ -z "$engines" ] || die "the SecretsEngine object $engines still uses this engine. Turn the feature off first."
  fi
  # The provider goes before its server. The model server goes with the list.
  if [ -s "$list.model" ]; then
    remove_model_provider || die "the provider $model_provider needs a look. Run down again."
  else
    left="$(row_assistant)"
    [[ "$left" != *" of a check"* ]] ||
      die "the AssistantConfig has a provider of a check, and there is no saved copy. Remove it by hand, and run down again: $left"
  fi
  # An agent task goes before its Tenant.
  while read -r line; do
    [ -z "$line" ] || delete_line "$line" || die "an agent task is not gone. Run down again."
  done < <(grep '^AgentTask[.]' "$list" || true)
  if [ "$foreign" -eq 0 ] && [ -n "$(listed_uid CellPool.varroa.dev - "$pool")" ]; then
    delete_cells || die "the cells of the CellPool $pool are not gone. Run down again."
  fi
  mapfile -t lines <"$list"
  # The last object goes first. stdin stays free for the answer of a person.
  for ((i = ${#lines[@]} - 1; i >= 0; i--)); do
    line="${lines[$i]}"
    [ -n "$line" ] || continue
    delete_line "$line" || failed=1
  done
  [ "$failed" -eq 0 ] || die "a line stays in $list. Run down again."
  [ "$foreign" -eq 0 ] || die "each object of this run is gone, but the pool $pool is from another person"
  # An object whose create gave no answer has no line. Its label shows it.
  left="$(leftovers)"
  [ -z "$left" ] || die "an object of a check is there, and the list has no line for it. Remove it by hand: $left"
  say "each object of this run is gone"
}

# --- the proof ----------------------------------------------------------------

# Each row function prints what is wrong, and prints nothing when the row holds.
# A read that fails ends the script, so it is never a pass.

row_chart() {
  k get deployments,statefulsets --namespace="$release" -o json | jq -r '.items[] |
    select([.spec.template.spec.containers[].env[]? | .name] | index("VARROA_SECRETS_ENGINE")) |
    "\(.kind) \(.metadata.name) has the signal VARROA_SECRETS_ENGINE"'
  k get deployments --namespace="$release" -o json | jq -r --arg c "$forge_policy_name" --arg d "$forge_trust" '.items[] |
    select(any(.spec.template.spec.volumes[]?; .configMap.name == $c) or
      any(.spec.template.spec.containers[].env[]?; .name == "SSL_CERT_DIR" and .value == $d)) |
    "Deployment \(.metadata.name) has the chart values of the forge"'
  k get deployments --namespace="$release" -o json | jq -r --arg h "$task_host" '.items[] |
    select(any(.spec.template.spec.containers[].env[]?; .name == "VARROA_AGENT_TASKS_ALLOWED_INTERNAL_HOSTS" and (.value // "" | split(",") | index($h)))) |
    "Deployment \(.metadata.name) has the chart values of the agent tasks"'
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
  k get namespaces,pods,services,configmaps,networkpolicies --all-namespaces -l "$label_key=$label_value" -o json |
    jq -r '.items[] | "\(.kind) \(.metadata.namespace // "-")/\(.metadata.name) remains"'
  # The output has the names of the Secrets only.
  k get secrets --all-namespaces -l "$label_key=$label_value" \
    -o 'jsonpath={range .items[*]}Secret {.metadata.namespace}/{.metadata.name} remains{"\n"}{end}'
  for kind in cellpools.varroa.dev tenants.varroa.dev controllers.varroa.dev agenttasks.varroa.dev; do
    if has_kind "$kind"; then
      k get "$kind" --all-namespaces -o json | jq -r --arg k "$label_key" --arg v "$label_value" --arg p "$ns" '.items[] |
        select(.metadata.labels[$k]? == $v or .metadata.labels["varroa.dev/cell-pool"]? == $p) |
        "\(.kind) \(.metadata.namespace // "-")/\(.metadata.name) remains"'
    fi
  done
}

row_assistant() {
  if has_kind assistantconfigs.varroa.dev; then
    k get assistantconfigs.varroa.dev -o json | jq -r '.items[] | .metadata.name as $n | .spec.providers[]? |
      (select(.name | startswith("lc-")) | "AssistantConfig \($n) has the provider \(.name) of a check"),
      (select(.engineRef) | "the provider \(.name) of the AssistantConfig \($n) has an engineRef")'
  fi
}

cmd_proof() {
  [ "$#" -eq 0 ] || usage
  local row out failed=0
  for row in row_chart row_recorder row_nats_grants row_network_policy row_operator row_assistant leftovers; do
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
  up | trust | put | role | cell | forge | model | task | hold | release | search | header | lock | unlock | audit | down | proof) ;;
  *) usage ;;
esac
shift
# header needs no cluster.
[ "$command" = header ] || check_context
"cmd_$command" "$@"
