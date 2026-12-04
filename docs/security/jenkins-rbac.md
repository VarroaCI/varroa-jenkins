# Configure Jenkins RBAC

`JenkinsRole` defines Jenkins permissions. `JenkinsRoleBinding` assigns a role
to users or groups on selected controllers and Jenkins objects.

Varroa owns the role-strategy configuration of managed controllers. It drops
JCasC `authorizationStrategy` entries and manual role edits.

## Grant folder build access

```yaml
apiVersion: varroa.dev/v1alpha1
kind: JenkinsRole
metadata:
  name: payments-builder
spec:
  roleType: Item
  permissions:
    - hudson.model.Item.Read
    - hudson.model.Item.Build
    - hudson.model.Item.Cancel
---
apiVersion: varroa.dev/v1alpha1
kind: JenkinsRoleBinding
metadata:
  name: payments-builders
spec:
  roleRef: payments-builder
  subjects:
    - kind: Group
      name: payments-tenant
  controllerScope:
    namespaces:
      - tenants-payments
  jenkinsScope:
    type: Folder
    folder: payments
    propagate: Subtree
```

```bash
kubectl apply -f jenkins-rbac.yaml
```

Connected controllers get role changes without reprovisioning.

## Select scopes

| Field | Values | Effect |
|---|---|---|
| `roleType` | `Global`, `Item`, `Agent` | Permission category, default `Global` |
| `controllerScope.namespaces` | Namespace names | Limits selected controllers |
| `controllerScope.controllerSelector` | Label selector | Limits selected controllers |
| `jenkinsScope.type` | `Global`, `Folder`, `Pattern` | Limits Jenkins objects |
| `jenkinsScope.propagate` | `None`, `Children`, `Subtree` | Controls folder inheritance |

The API server refuses a `type` or `propagate` value outside the table. The match is case-sensitive.
A `Folder` scope needs `folder`: the full folder name, such as `payments/backend`, with no leading slash.
A `Pattern` scope needs `pattern`.
The API server refuses a scope without the field that its type needs.
It also refuses a field that the type does not use, such as `propagate` on a `Global` scope.
A stored binding that breaks these rules grants nothing.
Without `propagate`, a `Folder` scope covers the folder alone, as `None` does.

A `Pattern` scope takes a Java regular expression that must match the full item name:

```yaml
jenkinsScope:
  type: Pattern
  pattern: "payments/.*-production"
```

A pattern is not a glob. Write `.*` where a glob writes `*`.
The Varroa API refuses a pattern with a syntax error that Java always refuses:

- an unclosed group or class, or an unmatched `)`
- a `*`, `+`, or `?` with nothing to repeat, such as `*-prod`
- a `{` that does not start a count, such as `{a,b}`
- an unknown construct after `(?`, such as `(?P<name>`
- a trailing backslash

A stored binding with such a pattern grants nothing.
The Varroa API does not prove that Java compiles a pattern.
If Jenkins refuses a pattern, each controller that the binding selects shows **Apply failed**.
The `rbac` section of `status.lastApplyResult` carries the Jenkins error, and the controller keeps its last accepted RBAC.
Other configuration changes still apply.
The refusal does not hold back later [rollout waves](../operations/rollout-waves.md) of a bundle.
Varroa sends the refused RBAC again five minutes after each attempt.
A change to a role, a binding, or the bundle sends it at once.
A restart of a selected controller boots with the configuration that Jenkins last accepted.

## Link Varroa and Jenkins access

A `VarroaRole` can set `jenkinsRoleRef` to a Global `JenkinsRole`. Its bindings
grant control-plane permissions and that Jenkins role within the same
controller scope. Use a separate `JenkinsRoleBinding` for Item or Agent roles.

Varroa reconciles the built-in Jenkins roles `varroa-admin`,
`varroa-operator`, `varroa-developer`, `varroa-viewer`,
`varroa-system-mite`, and `varroa-system-operator`. Create custom roles instead
of editing built-ins. See [executeGroovy security](execute-groovy.md) for the
operator role.

The table lists the permissions of the built-in human roles on a classic controller. It omits the system roles:

| Role | Permissions |
| --- | --- |
| `varroa-admin` | All permissions, through `Overall/Administer`. |
| `varroa-operator` | Read, build, cancel, configure, create, delete, workspace, run delete and update, view read and configure. |
| `varroa-developer` | Read, build, cancel, configure, create, workspace, run update, view read. |
| `varroa-viewer` | Read only. |

On a classic controller, `varroa-operator` and `varroa-developer` can stop a build (`Job/Cancel`). `varroa-viewer` cannot.

## Federate roles to hive clusters

Varroa copies each core `VarroaRoleBinding` that grants a Global Jenkins role
to every hive as a `varroa-fed-*` `JenkinsRoleBinding` and `JenkinsRole`. It
skips a binding with no subjects or a reserved `system-*` role, and deletes its
earlier copy. The BFF logs a failed copy as `rbac federation warning`.

A binding with a `tenants` scope whose role grants pipelines `write` gets one
`varroa-fed-tenant-*` `JenkinsRoleBinding` for each tenant on each hive. A
member cell that hosts the tenant reads that copy for its tenant member role
only. A binding with a `tenants` scope and no pipelines `write` stays on the
core cluster.

A binding with no `scope` whose role grants pipelines `write` also gets one
`varroa-fed-tenant-all-*` `JenkinsRoleBinding` on each hive. Its annotation
`varroa.dev/federated-tenant` is `"*"`. A member cell gives its subjects the
member role of every tenant that it hosts. A role with pipelines `write` and no
Jenkins projection federates only this copy.

### A federated copy is read-only

A copy carries the label `varroa.dev/federated-from`. Federation rewrites each copy on each pass. A change to a copy does not last.

- The dashboard opens a copy read-only. A note names the source objects. The Jenkins role and binding lists mark a copy `Federated`, and its row action reads View.
- The `PUT` routes for `jenkinsroles` and `jenkinsrolebindings` answer `409` with the code `federated_copy`. The write changes nothing. A retry does not succeed.
- The MCP tools `update_jenkins_role` and `update_jenkins_role_binding` refuse a copy too, on each cluster that their `cluster` argument names.
- Only federation sets the label. A `POST` or `PUT` body that sets `varroa.dev/federated-from` on another object answers `400` with the code `federated_label`. The write changes nothing.
- `DELETE` still works. Delete a stale copy on the hive as described below.

To change a copy, change its source on the core cluster:

- A role copy takes its permissions from each `VarroaRole` that `varroa.dev/federated-roles` names. The `VarroaRole` supplies `jenkinsPermissions`, or the core `JenkinsRole` that its `jenkinsRoleRef` names.
- A binding copy takes its subjects and scope from each `VarroaRoleBinding` that `varroa.dev/federated-bindings` names.

### Read the federation status

Each core `VarroaRoleBinding` reports its result on each hive in
`status.federation`. The BFF writes one entry per hive cluster. The core
cluster has no entry. A hive that leaves the fleet loses its entry on the next
pass.

```bash
kubectl get varroarolebinding tenant-admins -o jsonpath='{.status.federation}'
```

| `state` | `reason` | Meaning |
|---|---|---|
| `federated` | `Federated` | The hive holds the `JenkinsRole` and the `JenkinsRoleBinding`. For a tenant grant or a cluster-wide pipelines `write` grant, the hive holds the tenant copies. |
| `skipped` | `NoSubjects` | The binding has no subjects. |
| `skipped` | `NoTenantWrite` | The scope names `tenants`, and the role grants no pipelines `write`. The grant stays on the core cluster. |
| `skipped` | `NoTenantJobs` | The scope names `tenants`, and no tenant entry names a job or a whole folder. |
| `skipped` | `RoleNotFound` | The `roleRef` names no `VarroaRole`. |
| `skipped` | `NoJenkinsProjection` | The role sets no `jenkinsRoleRef` and no `jenkinsPermissions`, and the binding gets no tenant copy. |
| `skipped` | `JenkinsRoleNotFound` | The role's `jenkinsRoleRef` names no core `JenkinsRole`. |
| `skipped` | `NonGlobalJenkinsRole` | The referenced `JenkinsRole` is not Global. |
| `skipped` | `ReservedRole` | The role projects onto a reserved `system-*` role. |
| `failed` | `HiveUnavailable` | The BFF cannot list the RBAC objects on the hive. |
| `failed` | `JenkinsRoleCollision` | A `JenkinsRole` that Varroa does not own has the same name. |
| `failed` | `JenkinsRoleWriteFailed` | The hive refused the `JenkinsRole` write. |
| `failed` | `JenkinsRoleBindingCollision` | A `JenkinsRoleBinding` that Varroa does not own has the same name. |
| `failed` | `JenkinsRoleBindingWriteFailed` | The hive refused the `JenkinsRoleBinding` write. |
| `failed` | `StaleJenkinsRoleBindingDeleteFailed` | The hive refused the delete of an earlier `JenkinsRoleBinding` copy. The earlier copy still grants its subjects. |

A skip applies to every hive. `message` gives the detail, such as the hive
error text. `lastTransitionTime` changes only when the state, reason, or message
changes. `status.observedGeneration` names the spec generation the entries
describe. The BFF retries a failed hive on each pass, and the entry returns to
`federated` when the fault clears. To clear a collision, rename or delete the
object on the hive that Varroa does not own.

A change to the subjects or the scope of a binding gives its copy a new name.
The BFF creates the new copy and deletes the earlier copy. Each copy carries
the annotation `varroa.dev/federated-bindings`, which names the core bindings
that own it. When the hive refuses the delete, each owner reports `failed` with
reason `StaleJenkinsRoleBindingDeleteFailed` on that hive. This state replaces
a skip, because the earlier copy still grants access. A binding that loses its
last subject is an example. A copy with no annotation reports on every projected
core binding whose `roleRef` equals the copy's `varroa.dev/federated-from` label. The
BFF retries the delete on each pass. The entry changes when the delete
succeeds.

When no owner of the earlier copy exists on the core, no status changes. The
BFF log shows `rbac federation warning` with the text
`cluster <name>: delete orphaned JenkinsRoleBinding <copy>`.

The dashboard Varroa Role Bindings page shows a count of hives per state. The edit
page of a binding shows one row per hive. The MCP `get_varroa_role_binding`
tool returns the status, and `list_varroa_role_bindings` returns the
`hivesFederated`, `hivesSkipped`, and `hivesFailed` counts.

### Read a stale role copy status

The BFF deletes a federated `JenkinsRole` copy on a hive when no binding needs
it. A role copy becomes stale in three cases:

- The `jenkinsRoleRef` of a `VarroaRole` changes.
- The `VarroaRole` is deleted.
- Every binding of the role goes away, loses its last subject, or gets a
  `tenants` scope.

Each role copy carries the annotation `varroa.dev/federated-roles`. It names
each core `VarroaRole` that projects onto the copy through a projected
binding. When the hive refuses the delete, each owner reports the fault in its
own `status.federation`. `status.observedGeneration` is set only when the BFF
writes the role status, so it is not a health signal:

```bash
kubectl get varroarole tenant-admin -o jsonpath='{.status.federation}'
```

| `state` | `reason` | Meaning |
|---|---|---|
| `failed` | `StaleJenkinsRoleDeleteFailed` | The hive refused the delete of an earlier `JenkinsRole` copy. |

A role status holds an entry only for a hive with a fault. A healthy role has
no entries. The message names the copy and the hive error. A copy with no
annotation reports on the `VarroaRole` that its `varroa.dev/federated-from`
label names. The BFF retries the delete on each pass. The BFF removes the entry
when the delete succeeds. A hive that the BFF cannot list keeps its entry. A
hive that leaves the fleet loses its entry.

A stale role copy grants nothing while no `JenkinsRoleBinding` names it. But a
later binding that names the same role gets the earlier permission set. When
the fault remains, delete the copy on the hive.

When the `VarroaRole` is deleted, no status changes. The BFF log shows
`rbac federation warning` with the text
`cluster <name>: delete orphaned JenkinsRole <copy>`.

The dashboard Varroa Roles page shows a count of failed hives next to a role with
entries.

## Change a Jenkins role or binding through the API

Change a Jenkins role with `PUT /api/v1/clusters/{cluster}/jenkinsroles/{name}`. Change a Jenkins role binding with `PUT /api/v1/clusters/{cluster}/jenkinsrolebindings/{name}`. The body replaces the stored object. Start from your read, and send its `metadata.resourceVersion`. The [API reference](../api-reference.md#update-a-configuration-object) gives the `409` and `403` rules.

The dashboard Jenkins role and binding editors send the version of their read. Save stops with a conflict note when another writer changed the object after the editor read it. Reload the page, then make the change again.

The binding editor edits `controllerSelector.matchLabels` only. It lists stored `controllerSelector.matchExpressions` entries read-only, and a save keeps them. Use the API or `kubectl` to change them.
A federated copy answers `409` with the code `federated_copy`. The dashboard editors show a copy read-only. Change the source object instead.

## Troubleshoot

| Symptom | Check |
|---|---|
| Jenkins returns `403` | Subject, scope, role, and permission |
