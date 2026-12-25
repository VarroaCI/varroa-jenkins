# Secure executeGroovy

`executeGroovy` runs arbitrary code in the Jenkins script console. A caller who
can create an allowed operation can administer every selected controller.

This page is the canonical security contract for the verb.

## Authorize the operation

Both controls must allow the request:

1. Varroa RBAC permits creation of the `BroodOperation` in its namespace.
2. `ProvisioningDefaults.spec.broodPolicy.executeGroovy` permits that operation
   namespace.

Policy enforcement applies to resources created through the API, `kubectl`, or
GitOps.

## Disable or restrict the verb

Disable it in a cluster:

```yaml
apiVersion: varroa.dev/v1alpha1
kind: ProvisioningDefaults
metadata:
  name: varroa-defaults
spec:
  broodPolicy:
    executeGroovy:
      enabled: false
```

Allow it only from designated operation namespaces:

```yaml
spec:
  broodPolicy:
    executeGroovy:
      enabled: true
      allowedNamespaces:
        - platform-operations
```

| Configuration | Result |
|---|---|
| Policy or `enabled` omitted | Enabled |
| `enabled: false` | Disabled |
| Empty `allowedNamespaces` | Allowed from every operation namespace |
| Non-empty `allowedNamespaces` | Allowed only when the `BroodOperation` itself is in the list |
| Policy read failure | Allowed after RBAC authorization |

Configure every cluster separately. The target controller namespaces do not
control this policy. A denied operation enters `Failed` and records the reason
in `status.reason`.

The API also refuses a denied create with 403 when every target is on the local
cluster. When a run targets a member cluster, the operator of each target
cluster decides.

Policy is checked during reconciliation. Disabling the verb prevents new
dispatches and skips remaining targets. Work already dispatched cannot be
recalled, so up to the operation's `maxParallel` in-flight scripts may finish.

## Choose and retain script source

Set exactly one source:

| Source | Retention behavior |
|---|---|
| `action.groovy.script` | Script is stored in the `BroodOperation` |
| `action.groovy.itemRef` | A `groovy` catalog item is resolved and snapshotted once |

```yaml
spec:
  action:
    verb: executeGroovy
    groovy:
      itemRef:
        name: platform-catalog-scripts-clean-queue.groovy
        pinnedContentHash: <status.contentHash>
```

An unqualified name resolves in the operation namespace, then in the operator
namespace. The script runs as it is in the item, and `itemRef.variables` is
refused. See [catalog item types](../config/casc-catalog.md#choose-an-item-type)
for the rules of a `groovy` item.

Varroa reads the item at the first dispatch. Catalog changes do not alter a
running operation. Each target cluster reads its own catalog, so set
`pinnedContentHash` to run one exact script. Varroa runs nothing when the item
is absent, invalid, of another type, or different from the pin. The target then
fails after five minutes with `groovy script timeout`, and the operator log
names the cause.

A `groovy` item is execution-only and cannot be included in a `ComposedBundle`.
Each reader of catalog items can read the script, so do not put a secret in it.

The catalog snapshot is owned by the operation and is removed when the
operation is deleted after `ttlSecondsAfterFinished`. Keep an approved source
in the catalog when scripts must remain recoverable.

## Protect the privileged path

Execution uses a short-lived operator identity with Jenkins `Administer`
permission because the script console has no narrower permission. Protect the
operator signing key as a fleet-wide privileged credential.

When chart NetworkPolicies are enabled, the operator-to-Jenkins egress rule
targets the namespaces listed in the top-level `managedNamespaces` Helm value.
Scoping that value to your controller namespaces restricts both this egress and
operator/BFF workload access. Jenkins must remain reachable on TCP port 8080.

## Audit execution

Each completed target emits a `broodop.target.finished` activity event
attributed to the operation's `startedBy` identity. Events record source
metadata and a digest, not the script body. For a catalog script, the event
names the item, and `scriptSha256` equals the `status.contentHash` of the item.
If the operator cannot read its copy of the script when the target ends, the event
has no digest, and it names the item as the operation named it. `scriptSnapshotRef`
still names the copy.

Jenkins error text can quote the script, so it is not copied into activity
events. `status.targets[].reason` and `status.targets[].output` of the
operation hold it.

See [Brood operations](../operations/brood-operations.md)
for targeting, parallelism, timeouts, and result handling.
