# Secrets engine

Varroa can connect to a secrets engine: [OpenBao](https://openbao.org) or HashiCorp Vault. The engine keeps the secrets of the builds, and Varroa stores no value.

In this version, the operator checks the engine and shows its state. No part of Varroa reads a secret from the engine yet, and no part logs in to it. Builds continue to use Kubernetes Secrets.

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

## Turn the feature off

Set `secretsEngine.enabled` to `false`. Helm removes the object, and the operator removes its network policy at the next start. Varroa changes nothing in the engine.
