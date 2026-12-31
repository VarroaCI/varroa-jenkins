# Secrets engine

Varroa can connect to a secrets engine: [OpenBao](https://openbao.org) or HashiCorp Vault. The engine keeps the secrets of the builds, and Varroa stores no value.

In this version, the operator checks the engine, and Varroa publishes the [public keys](#trust-in-the-engine) of its identities. The recorder signs an [identity](#rules-of-the-engine), and the [mite of a cell](#reads-of-a-cell) reads a secret with it. A pipeline reads through the step [`varroa.withSecrets`](../config/pipeline-secrets.md). A [declared `credentialsId`](../config/pipeline-secrets.md#declare-a-credential) reads the engine too, and so do the [forge calls](#reads-of-the-operator) of the operator. The assistant and the Tenant agents can read the [keys of their model providers](#keys-of-the-model-providers).

## Turn the feature on

The feature is off by default. It needs [build records](build-records.md) (`recordStore.enabled`).

```yaml
recordStore:
  enabled: true
secretsEngine:
  enabled: true
  openbao:
    address: https://bao.example.org:8200
    kvMounts:
      - path: kv
        version: 2
```

The chart renders one cluster-scoped `SecretsEngine` object from these values. On an upgrade, apply the CRDs of the new chart before you upgrade the release. See [Helm install](../install/helm-install.md). Set the same values on each member cluster.

| Value | Default | Purpose |
|---|---|---|
| `secretsEngine.name` | `main` | Name of the object. |
| `secretsEngine.audience` | `varroa` | The `aud` claim of each identity. Use one value in all clusters. |
| `secretsEngine.recorderCpuRequest` | `250m` | [CPU request](#cpu-of-the-recorder) of the recorder. |
| `secretsEngine.identity.issuer` | `<auth.dashboardUrl>/api/v1/identity` | The `iss` claim of the identities. Required when `auth.dashboardUrl` is empty. A member cluster needs none. |
| `secretsEngine.openbao.address` | None | URL of the engine. Required. |
| `secretsEngine.openbao.caBundle` | System roots | PEM certificates that sign the certificate of the engine. |
| `secretsEngine.openbao.namespace` | Root namespace | Namespace of the engine that holds the mounts. |
| `secretsEngine.openbao.authMount` | `jwt` | Path of the JWT auth method. |
| `secretsEngine.openbao.kvMounts` | `[]` | Key-value mounts that Varroa can read. |
| `secretsEngine.egress.cidrs` | `[]` | Address ranges for the [network rules](#network-policy). |

## Address

Use `https` with a host. The address has no user part, no path, and no query.

Plain `http` is possible only for a Service of the cluster, in the form `http://<service>.<namespace>.svc:8200` or `http://<service>.<namespace>.svc.cluster.local:8200`. The API server refuses each other `http` address.

## TLS trust

With an empty `caBundle`, the operator trusts the system roots of its image. For a private certificate authority, set `caBundle` to its certificates:

```bash
helm upgrade varroa oci://ghcr.io/varroaci/charts/varroa -n varroa-system \
  --reuse-values --set-file secretsEngine.openbao.caBundle=ca.pem
```

A `caBundle` replaces the system roots. There is no setting that skips the check of the certificate.

Put certificates only into `caBundle`. With a private key or another block in it, `Ready` is `False` with the reason `SpecInvalid`, and no cell gets the settings. Then remove the block and make a new key, because the object held the old one. A cut block, or a comment that holds the text `-----BEGIN`, gives the same reason: remove it.

## Mounts

List each key-value mount with its path and its version, `1` or `2`. Varroa refuses each path outside the list. When two mounts match a path, the longest one wins.

An empty list refuses each path. The check of the engine does not need a mount, so `Ready` can be `True` with an empty list.

## Network policy

With `networkPolicy.enabled`, the operator maintains the policy `varroa-secrets-engine-egress`. It opens the path from the operator pod to the engine. The operator also adds the same rules to the policy of each cell. It writes no cell policy until it can read the Service of the engine one time. While a model provider has an `engineRef`, the policy `varroa-assistant-egress` has these rules too.

| Address | Rule |
|---|---|
| A Service of the cluster | The operator reads the Service and allows its pods on their target port. |
| Another host | Set `egress.cidrs`. The operator allows these ranges on the port of the address. |

The operator cannot always read the Service, for example with `managedNamespaces`. Set `egress.cidrs` to the addresses of the pods, and give the address the port of the pods.

A Service with no pod selector or with the type `ExternalName` gives no rule. The message of `Ready` names the cause.

## Trust in the engine

The engine accepts an identity when it trusts the issuer and the public keys of Varroa.

The issuer is `<auth.dashboardUrl>/api/v1/identity`. It is not the issuer of a sign-in or of an MCP client. To change it, set `secretsEngine.identity.issuer` to an absolute URL with no query, no fragment, and no `/` at its end. The path of this URL must end with `/api/v1/identity`, because the BFF serves the keys only there.

The operator of the core cluster makes two keys in the Secret `varroa-identity-keys`: `current` and `next`. The object shows the issuer and the public keys:

```bash
kubectl get secretsengine main -o jsonpath='{.status.identity}'
```

Give the keys to the engine in one of two ways.

**The engine reaches the dashboard.** Set only the issuer. The engine then finds the keys itself, also after a rotation:

```bash
bao auth enable jwt
bao write auth/jwt/config \
  oidc_discovery_url=https://varroa.example.org/api/v1/identity \
  bound_issuer=https://varroa.example.org/api/v1/identity
```

The two addresses below the issuer, `/.well-known/openid-configuration` and `/jwks.json`, need no sign-in. A client can keep an answer for 300 seconds.

**The engine does not reach the dashboard.** Set the public keys as static keys:

```bash
kubectl get secretsengine main -o json |
  jq '{bound_issuer: .status.identity.issuer, jwt_validation_pubkeys: [.status.identity.keys[].publicKeyPEM]}' |
  bao write auth/jwt/config -
```

## Rules of the engine

A role of the engine accepts an identity when each of its `bound_claims` matches. The recorder checks the claims against the build records.

| Claim | Value |
|---|---|
| `purpose` | `build`: a run. `replay`: a run with a replaced script. `job`, `project`: a lookup with no known run. `forge`: a forge call of the operator. `assistant`: the key of a model provider. `agent_task`: a call of an agent task. |
| `cluster`, `tenant`, `job` | The cluster, the pipelines tenant, and the path of the job in it, with no branch. |
| `ref_type`, `ref` | `branch`, `tag`, or `change_request`, and its name. |
| `replayed_ref` | The ref of a replay, which has no `ref`. |
| `fork` | `"true"` or `"false"`, as text. |
| `repository` | Its URL. |
| `script` | `repository`, `job` for an inline script, a template, or a `freeStyle` job, or `replaced`. |
| `run_id`, `upstream_tenant` | The run, and the tenant that started it. `~unknown` means that no record shows the tenant. |
| `task`, `model_provider` | The agent task, or the provider of the assistant. |

A claim with no value is absent. **Put `purpose` in each rule.** A rule with no `purpose` can also accept a replay.

This example gives the secrets of the job `app` to its branch `main`, and to no fork. In the policy, a mount of version 2 needs `data` after its name:

```bash
bao policy write acme-app-main - <<'EOF'
path "kv/data/acme/app/*" { capabilities = ["read"] }
EOF
```

The role:

```bash
bao write auth/jwt/role/acme-app-main - <<'EOF'
{
  "role_type": "jwt",
  "user_claim": "sub",
  "bound_audiences": ["varroa"],
  "bound_claims": {
    "purpose": "build",
    "cluster": "core",
    "tenant": "acme",
    "job": "app",
    "ref_type": "branch",
    "ref": "main",
    "fork": "false"
  },
  "token_policies": ["acme-app-main"],
  "token_ttl": "60s"
}
EOF
```

Keep `token_ttl` at 60 seconds. An identity ends after five minutes. Keep the clocks of the recorder and the engine within 30 seconds of each other.

A replay with an edited script, and a restart from a stage of such a run, both sign as `replay`. They get no secret, unless a rule allows replays. This role allows them:

```bash
bao write auth/jwt/role/acme-app-replay - <<'EOF'
{
  "role_type": "jwt",
  "user_claim": "sub",
  "bound_audiences": ["varroa"],
  "bound_claims": {
    "purpose": "replay",
    "cluster": "core",
    "tenant": "acme",
    "job": "app",
    "replayed_ref": "main",
    "fork": "false"
  },
  "token_policies": ["acme-app-main"],
  "token_ttl": "60s"
}
EOF
```

### Keys of the model providers

The BFF and the Tenant agent runner read the key of each provider with an [`engineRef`](../agents/assistant.md#a-key-from-the-secrets-engine). Their identity has the claims `purpose`, `cluster`, and `model_provider`, and no tenant. This example gives one key to the provider `primary`:

```bash
bao policy write varroa-models - <<'EOF'
path "kv/data/varroa/models/primary" { capabilities = ["read"] }
EOF
bao write auth/jwt/role/varroa-models - <<'EOF'
{
  "role_type": "jwt",
  "user_claim": "sub",
  "bound_audiences": ["varroa"],
  "bound_claims": {
    "purpose": "assistant",
    "cluster": "core",
    "model_provider": "primary"
  },
  "token_policies": ["varroa-models"],
  "token_ttl": "60s"
}
EOF
```

A new name of the provider needs a new value in the rule.

### Limits of an identity

- A replay or a restart in the Jenkins page that an earlier version of Varroa handled can sign as `build`.
- A person who takes over a cell can claim each job, branch, and fork of the tenants on that cell.
- A run keeps the cluster of its start. When its tenant moves to another cluster, the recorder refuses that run.
- The gateways of all clusters use one NATS user. A person who takes over the gateway of one cluster can ask for the identity of a run of each cluster. Add a member cluster only when you trust it as much as the core.

## Reads of a cell

A cell reads from the engine for `varroa.withSecrets` and for a declared `credentialsId`. Its mite does each read:

1. It asks the gateway for an identity. The gateway takes the tenant from the placement of the cell and sends the request to the recorder.
2. The recorder checks the request against the build records and signs the identity.
3. The mite logs in to the engine with the identity, reads each path one time, and revokes the login.

The mite keeps the identity, the login, and the values in memory only. It stores no value for the next read.

The operator sends the settings of the engine to each cell. New settings arrive also when the cell holds a change in manual mode or in an idle wait. The message holds no value and no token.

| Limit | Value |
|---|---|
| Reads of one cell at the same time | 16 |
| Reads of one tenant on a cell at the same time | 8 |
| Reads of builds that resume, in one cell and for one tenant | 4 and 2 |
| Paths and fields in one read | 32 and 256 |
| Size of one field and of all fields in one read | 64 KiB and 256 KiB |
| Longest wait for a free place | 3 seconds |
| Longest wait for an identity | 4 seconds |
| Longest time of the calls to the engine | 8 seconds |

A read of 32 paths reaches the limit of 8 seconds at a round trip of about 80 ms, because each call to the engine opens its own connection. A field that a read names two times counts two times.

With 16 reads of 1 MiB at the same time, the mite uses at most about 111 MiB, which is 17 MiB below the memory limit of its container.

A read gives all its values, or no value and one reason. The first reasons to know:

| Reason | Meaning | Action |
|---|---|---|
| `IdentityUnavailable` | No recorder answered, no place was free, or the mite has no settings yet. | Try again. Then check the recorder. |
| `IdentityRefused` | The build records do not agree with the request. | Check that the run is on this cell and still runs. |
| `LoginRefused` | The engine refused the identity. | Check the trust and the claims of the role. |
| `ReadRefused` | The policy does not allow the path. | Correct the policy. |
| `EngineUnreachable` | The engine did not answer in time. | Check the engine and the network rules. |
| `EngineLocked` | The engine is sealed. | Unseal the engine. |
| `InvalidReference` | The path is not in `kvMounts`, the settings are not usable, the read has too many paths or fields, or the cluster has no `SecretsEngine` object. | Correct the path or the settings. |

A restart of one recorder replica fails no read: the replica finishes its requests before it stops, and the gateway repeats a request that no replica received.

The counter `varroa.gateway.identity.requests` of the gateway has the label `result`: `signed`, `refused`, `unavailable`, or `full`.

### Reads of the operator

The operator of the cluster that holds the tenant reads the declared credential of a [forge call](../config/pipeline-secrets.md#forge-calls-of-varroa), with the engine settings of that cluster. It signs in with the purpose `forge` and the claims `cluster` and `tenant`. The value stays in memory for one call.

### Events and the audit log

The [activity feed](observability.md#use-activity-history) gets `secret.read` and `secret.refused` events with the role, the job, and the build. It holds one event for each role and result of a run. A read of the operator names the credential, one time in an hour for each result. A refused key of a model provider gives one `secret.refused` event in an hour, only from the BFF. The runner writes a line in its log. The feed can lose an event when the bus is down. **The audit log of the engine is the complete record.**

### The dashboard

The tab **Secrets** of a tenant page shows the engine state of its cluster and each [declaration](../config/pipeline-secrets.md#see-the-state-on-the-dashboard). It needs read access to the tenant.

| Text | What to do |
|---|---|
| The secrets engine is locked. | Unseal the engine. The page follows in about one minute. |
| The secrets engine is not ready. | Read the conditions of the `SecretsEngine` object. `Ready` and `IdentityReady` must both be `True`. |
| The cluster has no secrets engine. | Turn the feature on in that member cluster, and check that its `SecretsEngine` object exists. |
| The cluster does not answer. | Check the operator of that member cluster and its connection. |

### The state of a build

The stored state of a build holds a reference in place of each value. When a script copies a value into that state, or when Jenkins restarts, Varroa [stores nothing more of the build](../config/pipeline-secrets.md#a-copy-that-stops-the-stored-state).

The Varroa plugin needs the plugins `credentials-binding` and `plain-credentials`. Each default plugin set has both. A custom plugin set without one of them stops the start of Jenkins at the next plugin roll.

## CPU of the recorder

`secretsEngine.recorderCpuRequest` replaces the default request of `100m` in `recorder.resources`. Another request stays.

| Cells for each recorder replica, in all clusters | Request |
|---|---|
| At most 50 | `250m` |
| More | `1`, or more replicas |

## Rotate the keys

Varroa starts no rotation itself.

1. With static keys, run the static keys command again. The engine must hold the present `next` key before you continue.
2. Give the annotation a new value:

   ```bash
   kubectl annotate secretsengine main --overwrite varroa.dev/rotate-identity-key="$(date +%s)"
   ```

3. Wait 30 seconds, and read the status. `next` is now `current`, `current` is `previous`, and `next` is a new key.
4. With static keys, run the static keys command again. Without this step, the engine refuses each identity after the following rotation.

Each new value starts one rotation. A value in the ten minutes after a rotation waits until this time ends.

## State

```bash
kubectl get secretsengines
```

```text
NAME   READY   REASON      LAST CHECK   AGE
main   True    Reachable   12s          3d
```

The operator checks the health of the engine each 30 seconds. The check sends no identity. It shows the view of the operator pod only.

| Reason | Meaning | Action |
|---|---|---|
| `Reachable` | The engine answers, and it is unlocked. | None. |
| `NotChecked` | The object is new. | Wait for the first check. |
| `EngineLocked` | The engine is sealed. | Unseal the engine. |
| `EngineUnreachable` | No usable answer arrives. | Read the message. Then check the address, the network policy, and the engine. |
| `TLSFailed` | The operator does not trust the certificate, or the engine speaks no TLS. | Correct `caBundle` or the address. |
| `SpecInvalid` | No connection can use the settings, for example the port `99999`. | Correct the setting that the message names. |

Read the message with this command:

```bash
kubectl get secretsengine main -o jsonpath='{.status.conditions[?(@.type=="Ready")].message}'
```

The condition `IdentityReady` shows the state of the keys. A member cluster shows the keys of the core cluster.

| Reason | Meaning | Action |
|---|---|---|
| `KeysPublished` | The status holds the issuer and the public keys. | None. |
| `KeySecretInvalid` | A file of the Secret `varroa-identity-keys` is not usable. Varroa does not replace it. | Restore the Secret. |
| `IssuerInvalid` | The issuer is not usable. | Correct the value that the message names. |
| `CoreUnavailable` | A member gets no keys from the core cluster. | Turn the feature on in the core cluster, and check its recorder. |

## Turn the feature off

Set `secretsEngine.enabled` to `false`. Helm removes the object, and the operator removes its network policy at the next start. Varroa changes nothing in the engine.

A provider with an `engineRef` gets no key while the feature is off, and its sessions fail. Remove the reference, and then set a stored key.

A cell learns that the feature is off from its next desired state. A Kubernetes Secret with the id of a declaration then works again. A cell in manual mode keeps the last settings until you approve a change or its pod restarts. The recorder signs no identity in this time, so each read fails.

The Secret `varroa-identity-keys` stays, so the trust still works when you turn the feature on again. To end the feature:

1. Remove the JWT auth method in the engine, because the engine still trusts these keys.
2. Delete the Secret `varroa-identity-keys`.
