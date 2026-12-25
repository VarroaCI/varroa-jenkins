# Secrets engine

Varroa can connect to a secrets engine: [OpenBao](https://openbao.org) or HashiCorp Vault. The engine keeps the secrets of the builds, and Varroa stores no value.

In this version, the operator checks the engine, and Varroa publishes the [public keys](#trust-in-the-engine) of its identities. No process signs an identity yet, so no part of Varroa logs in to the engine or reads a secret from it. Builds continue to use Kubernetes Secrets.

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
| `secretsEngine.audience` | `varroa` | The `aud` claim of the identities that Varroa will show to the engine. |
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

## Mounts

List each key-value mount with its path and its version, `1` or `2`. Varroa refuses each path outside the list. When two mounts match a path, the longest one wins.

An empty list refuses each path. The check of the engine does not need a mount, so `Ready` can be `True` with an empty list.

## Network policy

With `networkPolicy.enabled`, the operator maintains the policy `varroa-secrets-engine-egress`. It opens the path from the operator pod to the engine.

| Address | Rule |
|---|---|
| A Service of the cluster | The operator reads the Service and allows its pods on their target port. |
| Another host | Set `egress.cidrs`. The operator allows these ranges on the port of the address. |

The operator cannot always read the Service, for example with `managedNamespaces`. Set `egress.cidrs` to the addresses of the pods, and give the address the port of the pods.

A Service with no pod selector or with the type `ExternalName` gives no rule. The message of `Ready` names the cause.

## Trust in the engine

Varroa will show a signed identity to the engine for each read. The engine accepts it when it trusts the issuer and the public keys of Varroa. You can prepare this trust now.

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

The condition `IdentityReady` shows the state of the keys. A member cluster has no such condition.

| Reason | Meaning | Action |
|---|---|---|
| `KeysPublished` | The status holds the issuer and the public keys. | None. |
| `KeySecretInvalid` | A file of the Secret `varroa-identity-keys` is not usable. Varroa does not replace it. | Restore the Secret. |
| `IssuerInvalid` | The issuer is not usable. | Correct the value that the message names. |

## Turn the feature off

Set `secretsEngine.enabled` to `false`. Helm removes the object, and the operator removes its network policy at the next start. Varroa changes nothing in the engine.

The Secret `varroa-identity-keys` stays, so the trust still works when you turn the feature on again. To end the feature:

1. Remove the JWT auth method in the engine, because the engine still trusts these keys.
2. Delete the Secret `varroa-identity-keys`.
