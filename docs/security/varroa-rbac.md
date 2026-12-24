# Configure Varroa RBAC

Varroa RBAC controls the dashboard, REST API, CLI, and MCP. Configure Jenkins
permissions separately with [Jenkins RBAC](jenkins-rbac.md).

## Use a built-in role

| Role | Intended access |
|---|---|
| `admin` | All Varroa resources and actions |
| `operator` | Controller lifecycle, configuration, approvals, and update-center upload |
| `developer` | Controller and configuration work within the binding scope |
| `viewer` | Read-only access |

The `assistant` resource has two verbs. `use` opens the assistant and sends it messages: `admin`, `operator`, `developer`, and `viewer` hold it. `admin` changes the kill switch, the defaults, and tenant levels, and reads every session: `admin` only.

Built-in roles are reconciled. Create a custom role when their rules do not fit.

Bind a user or group:

```yaml
apiVersion: varroa.dev/v1alpha1
kind: VarroaRoleBinding
metadata:
  name: platform-operators
spec:
  roleRef: operator
  subjects:
    - kind: Group
      name: platform-tenant
    - kind: User
      name: release-user
```

Subject names match authenticated claims exactly and case-sensitively. A local account beside OIDC is
`local:<name>`. A group binding also matches the Varroa `Group` of that name.
That is the break-glass path.

## Restrict the binding

```yaml
apiVersion: varroa.dev/v1alpha1
kind: VarroaRoleBinding
metadata:
  name: payments-developers
spec:
  roleRef: developer
  subjects:
    - kind: Group
      name: payments-tenant
  scope:
    namespaces:
      - tenants-payments
    controllerSelector:
      matchLabels:
        environment: nonproduction
```

When both scope fields are set, a controller must match both. Namespace scope
does not narrow cluster-scoped resources.

A `controllerSelector` matches the labels of the controller on its own
cluster. For a controller of a member cluster, Varroa reads the labels from
that cluster. If that read fails, the selector does not match. A
selector-scoped binding does not grant `create`, because a new controller
has no labels yet. The activity feed shows no event of a member-cluster
controller through a selector-scoped binding. An activity event stored for a
reconcile, a restart approval, a deletion approval, or a re-provision of a
member controller can carry the core cluster. A selector binding is judged by
core labels for such an event until retention deletes it.

A scope names at least one namespace, label, expression, or tenant. The API server refuses `scope: {}` and `scope: {controllerSelector: {}}`. To make a cluster-wide binding, omit `scope`. If a stored scope names none of them, the dashboard refuses a save until you name one.

## Read catalog and bundle objects

A caller reads a `CatalogItem`, `CatalogSource`, or `ComposedBundle` in a
namespace where its binding grants `read`. A caller with `read` in any scope
also reads the operator namespace, because an unqualified `itemRef` resolves
there. A cluster-wide binding reads every namespace. A list leaves out the
objects that the caller cannot read. A single read outside that set answers
`403`. MCP and search apply the same rule. A binding scoped only by
`controllerSelector` reads the operator namespace only.

Each cluster uses its own operator namespace. A member cluster reports that
namespace in its heartbeat. The BFF applies the value of the target cluster.
A member that reports no namespace grants no operator-namespace read.

The webhook address of a `CatalogSource` needs `update` in its namespace, not `read`, because the address holds the door token. A caller with `read` only gets `403`.

## Grant pipelines access

The `pipelines` resource controls Jenkins job and run access through Varroa.
It has three verbs.

| Verb | Grants |
|---|---|
| `read` | Read a tenant's jobs, runs, stages, logs, artifacts, tests, changes, and tenant activity events |
| `write` | Start, cancel, and rerun a tenant's builds |
| `admin` | Write a tenant's `Tenant.spec.pipelines.exports` |

A verb does not imply another verb. `write` does not grant `read`. List
every verb a role needs.

Built-in roles carry this `pipelines` matrix:

| Role | `pipelines` verbs |
|---|---|
| `admin` | All verbs, through the wildcard rule |
| `operator` | `read`, `write`, `admin` |
| `developer` | `read`, `write` |
| `viewer` | `read` |

The **Controllers** row and the **Plugins** row need `controllers` `read` in a binding that has
no tenant scope. A tenant-scoped binding grants no `controllers` verb. A caller with only
`pipelines` verbs therefore sees neither row, and on a phone sees no **Controllers** tab.

## Grant the writes of an agent task

The `agenttasks` resource has one verb.

| Verb | Grants |
|---|---|
| `unattended` | Grant or remove the unattended writes of an [agent task](../agents/agent-tasks.md#grant-unattended-writes) |

The built-in roles `admin` and `operator` hold it. The binding must have no scope. A binding with a
namespace scope or a tenant scope does not grant it. To define a task, a caller needs `pipelines`
`write` on its Tenant.

An update of a pull request from its target branch needs write on the Tenant, or write permission on the repository for a comment. A clean update needs
no grant. A conflict asks for the approval of its commits, unless the grant `pull_request` applies.

## Read and scale a cell pool

`cellpools` carries two verbs. `read` lists and gets a [cell pool](../operations/cells.md);
`update` scales one. There is no create verb and no delete verb: an operator creates and deletes a
pool with `kubectl` or through GitOps.

| Role | `cellpools` verbs |
|---|---|
| `admin` | Both verbs, through the wildcard rule |
| `operator` | `read`, `update` |
| `developer` | None |
| `viewer` | None |

A pool's `status.tenants` lists every tenant on the pool, and the Tenants API is admin-only. A read
verb for a developer or a viewer would therefore disclose the tenant list to a caller who may not
list Tenants. `CellPool` is cluster-scoped, so a namespace-scoped binding satisfies neither verb.

## Read the fleet locks

`fleetlocks` carries two verbs. `read` lists every fleet lock on the `/locks` page and through
`GET /locks`. `release` force-releases a `releasing` lock through `POST /locks/release`. See
[Fleet locks](../tutorials/run-operations.md#fleet-locks).

| Role | `fleetlocks` verbs |
|---|---|
| `admin` | Both, through the wildcard rule |
| `operator` | `read`, `release` |
| `developer` | None |
| `viewer` | None |

A fleet-wide lock list names every tenant's lock names and job paths at once. Both verbs
therefore stay with the operator role, as `cellpools` does. A tenant sees its own locks on the
tenant home with no verb.

## Grant break-glass access

`break-glass` is a `controllers` verb. It lets a caller request a temporary admin session on a
[headless controller](headless-controllers.md).

Only the built-in `admin` role holds `break-glass`, through its wildcard rule. No other
built-in role holds it. Grant it to a custom role the same way as any other verb:

```yaml
apiVersion: varroa.dev/v1alpha1
kind: VarroaRole
metadata:
  name: incident-responder
spec:
  apiRules:
    - resources: [controllers]
      verbs: [break-glass]
```

Holding `break-glass` grants a token. It does not grant Jenkins access on its own. The caller
also needs the Jenkins permission `hudson.model.Hudson.Administer` on the target controller.
Otherwise Jenkins denies the session. See [Headless controllers](headless-controllers.md) for
the full runbook.

## Scope a binding to a pipelines tenant

A pipelines tenant is a `Tenant`. Scope a `VarroaRoleBinding` to one or more
tenants:

```yaml
apiVersion: varroa.dev/v1alpha1
kind: VarroaRoleBinding
metadata:
  name: checkout-developers
spec:
  roleRef: developer
  subjects:
    - kind: Group
      name: checkout-tenant
  scope:
    tenants:
      - name: checkout-tenant
        jobs:
          - "release/*"
```

`tenants[].name` names a `Tenant`. `tenants[].jobs` is an optional list of
folder-relative glob patterns. An absent `jobs` list covers every job of the
tenant. A pattern uses `*` for one path segment, `**` to cross a `/`, and
`?` for one character.

A scope names one dimension. The API server rejects a scope that sets
`tenants` together with `namespaces` or `controllerSelector`. A
`controllerSelector`-scoped binding grants no `pipelines` access. Scope the
binding to `tenants` to grant `pipelines` access.

### Author the same scope in the dashboard

Open **Access**, then **Varroa Role Bindings**, then the binding. Expand **Scope**
and use the **Pipelines tenants** editor.

1. Select **+ Add tenant** and name the `Tenant`. The list offers the tenants you
   can read. A tenant that does not exist yet is accepted.
2. Select **+ Narrow to job patterns** to add a `jobs` list. Leave the list
   off to cover every job of the tenant.
3. Select **+ Add pattern** and enter a folder-relative pattern. The editor
   shows the grammar beside the list, and refuses an empty pattern, a
   pattern starting with `/`, and an empty list.

The editor shows a live count in the form `matches 3 of 10 jobs you can see`.
The count reads the tenant's job list with **your** grants, not the subject's,
so a narrower view of your own produces a smaller count. When the job list
cannot be read the editor states so, and still accepts every pattern.

The editor disables the **Namespaces** and **Controller selector labels**
controls while a tenant entry exists. It disables the tenant controls while
either of those holds a value, or while the binding holds stored selector
expressions. Each disabled control states the reason.

### A jobs glob is a Varroa rule

A `jobs` glob is a Varroa rule. It narrows what Varroa shows and what Varroa
starts. It changes nothing inside Jenkins. Jenkins keeps one item role per
tenant, which covers the tenant's whole folder. Varroa defines no
folder-level Jenkins role.

## Reach a tenant through Tenant membership

A `Tenant` member reaches the tenant's pipelines tenant through the `Tenant`. The
member needs no separate `VarroaRoleBinding` for that tenant.

## Use a tenant name again

A grant names a tenant by its name only. The record store keeps the runs of a
deleted `Tenant` until retention deletes them. When a new `Tenant` gets the
same name, a `Tenant` member and a binding with a `tenants` scope read no run
created before the end of the creation second of the new object. Such a run
answers `404` on each run read and each run write. This covers the run page,
the run lists, the job pages, search, the run stream, the badge, and the MCP
tools. A binding with no scope covers every tenant, so it reads every run.
The rule also applies to the Tenant agent sessions of the tenant and to their approvals. An assistant admin still reads every session.
A `TenantAgent` of the deleted object does not act for the new object. It reads
`TenantDeleted`. See [Tenant agents](../agents/tenant-agents.md#fields).
When no `Tenant` of the name exists, the other grants read the old runs.

A `Tenant` that a member cluster places has no object on the core cluster.
The rule then uses the creation time that the member operator sends with each
placement announce. The rule applies to a new object about 30 seconds after
the record store keeps its first announce. A placement row with no creation
time gets no rule. An older member operator sends no creation time. The member
operator announces each `Tenant` again when it starts and every 10 minutes.

The same rule applies to the pipeline reads: `varroa.lastSuccessful`,
`varroa.copyArtifact`, the status read of `varroa.build`, and the build cache.
The rule uses the `Tenant` that owns the run, not the `Tenant` of the
pipeline. A pipeline of the new `Tenant` and a pipeline that reads its exports
get no run of the old object. A run id of the old object answers `NOT_FOUND`.

## Read the activity of a tenant

An activity event that holds data of one tenant carries `tenant`. Its
`itemPath` is a job path in the tenant folder. A caller who can read that job
reads the event, with no `controllers` verb. The tenant scope, a `Tenant`
membership, and a binding with no scope all apply, and a `jobs` glob applies
to `itemPath`.

| Event | Tenant reader |
|---|---|
| `build.failed`, `build.interrupted`, `build.claim_vetoed`, `build.claim_expired`, `build.claim_abandoned`, `build.scheduled.backstop` | Reads it for a job it can read |
| `command.failed` and `command.succeeded` of a run command on a cell | Reads it for a job it can read |
| `pipeline.branch_scan_failed`, `fleetlock.wait_exceeded`, `tenant.webhook_failed`, `cell.signature_refused` | Reads it for a job it can read |
| `pipeline.failure_dismissed`, `pipeline.failure_restored`, `pipeline.note_dismissed`, `pipeline.note_restored` | Reads it for a job it can read |
| `pipeline.run_requested`, `pipeline.run_replay_requested`, `pipeline.run_restart_requested`, `pipeline.run_cancel_requested`, `pipeline.run_input_proceeded`, `pipeline.run_input_aborted`, `pipeline.branch_scan_requested` | Reads it for a job it can read |
| `tenant_agent.note_posted`, `fleetlock.force_released`, `fleetlock.force_release_unconfirmed` | Reads it for a job it can read |
| `tenantagent.run_requested` | Reads it for the job that the request names. A request with no job is a tenant folder event. |
| `tenant.placement_moved`, `tenant.placed`, `tenant.moved`, `pipeline.proposal.opened`, `agent_task.run_requested`, `agent_task.note_posted`, `agent_task.issue_opened`, `agent_task.webhook_sent`, `agent_task.review_posted`, `agent_task.pull_request_opened`, `agent_task.pull_request_updated`, `tenant_agent.issue_opened`, `tenant_agent.webhook_sent`, `webhook.replay.rejected`, `pipeline.comment_refused` | Reads it with a grant that has no `jobs` glob. A `*` or `**` glob does not count. |
| `tenant.purge_failed` | Does not read it |
| `tenant.created`, `tenant.updated`, `tenant.deleted`, `runner.created`, `runner.updated`, `runner.deleted` | Does not read it |
| An event of the cell that names no tenant, such as `connected` or `phase` | Does not read it |
| An event whose `itemPath` is in another tenant folder | Does not read it |

A `tenant.webhook_failed` event names the HTTP status of the last attempt, or
`no HTTP response`. It never holds the receiver answer or the transport error.
An event without a run has no `itemPath`, so only a reader of the cell reads
it. A `fleetlock.wait_exceeded` event names the lock that the waiting step
named, also a lock that another tenant exports. It names no holder of the lock.
A force release event names the tenant and the job of the run that held the
lock. The tenant that exports the lock does not read it.

Each request on a run or a job writes one `pipeline.*` request event. The
dashboard, `varroactl`, an MCP tool, the assistant, and a Tenant agent all
write it. A **Rerun** writes `pipeline.run_requested`. The event names the cell
that got the command, so a reader of that cell reads it too. The run shows who
started or cancelled it. Varroa takes the tenant of a request event from the
tenant or the run that it resolved, never from the text of the request.
`tenant.purge_failed` names no tenant, because Varroa writes it when it
deletes the `Tenant`.

A write to a `Tenant` or a `Runner` writes a global event that names no
tenant, as a group or a role write does. A reader with the `controllers`
`read` verb in a binding with no scope reads it.

A tenant reader reads no event from before the end of the creation second of
the present `Tenant` object. Kubernetes stores that time in whole seconds, so
a tenant reader also does not read an event of the first second of the
object. So when you delete a `Tenant` and create a new one with the same
name, a reader of the new `Tenant` does not read the events of the old one. The core cluster holds no object of a `Tenant` that a member cluster
places. For such a `Tenant`, Varroa removes the tenant from the old events
when it tears the old `Tenant` down, or when the new `Tenant` first reports
its cell. An event about a run of the deleted `Tenant` that Varroa writes
later keeps the tenant. Such an event names a run that the new `Tenant` can
already read by its run ID.

An event stored before the upgrade that added `tenant` has no tenant. Only a
reader of the cell reads it, until retention deletes it.

## Jenkins role bindings carry no tenant scope

A `JenkinsRoleBinding` accepts no tenant scope. Its `controllerScope` field
rejects a `tenants` list. A `pipelines` verb produces no Jenkins
role-strategy entry.

## Create a custom role

```yaml
apiVersion: varroa.dev/v1alpha1
kind: VarroaRole
metadata:
  name: release-manager
spec:
  apiRules:
    - resources: [controllers]
      verbs: [read, approve-restart, manage]
    - resources: [composedbundles]
      verbs: [read, update]
  jenkinsRoleRef: varroa-operator
```

`apiRules` contain resource and verb lists. Use the exact resource and verb
names exposed by the API. `jenkinsRoleRef` may name only a Global Jenkins role.

For one controller and a built-in role, use `Controller.spec.rbacSpec`:

```yaml
spec:
  rbacSpec:
    groups:
      - name: payments-tenant
        role: developer
```

The shorthand accepts `admin`, `operator`, `developer`, and `viewer`. Use role
bindings for custom or cross-controller scope.

The operator writes one Jenkins role binding for each role in the shorthand. The binding name is `ctrl-<hash>-<role>`. The hash is the first 16 hexadecimal characters of the SHA-256 of `<namespace>/<controller>`. Each controller has its own hash, so two controllers never write the same binding.

To list the bindings of one controller, run `kubectl get jenkinsrolebindings -l varroa.dev/controller-namespace=<namespace>,varroa.dev/controller-name=<controller>`.

The **Jenkins Role Bindings** page shows a `Controller: <namespace>/<controller>` badge on each such binding. The badge links to the controller. The filter matches the binding name or the controller. The row action reads View, and the form opens read-only. The operator replaces each change on its next pass, so change `spec.rbacSpec` on the controller instead. Delete stays on the row. While the controller still holds the role, the operator writes the binding again.

`varroactl get jenkinsrolebindings` shows `<namespace>/<controller>` of each such binding in the `CONTROLLER` column. The column shows `-` for every other binding.

The operator removes a binding only when both conditions are true:

- The name is `ctrl-<hash>-<role>` for this controller and one of the four roles.
- The labels `varroa.dev/managed-by: varroa-operator`, `varroa.dev/controller-namespace`, and `varroa.dev/controller-name` name this controller.

The operator does not remove a binding with the earlier `ctrl-<namespace>-<controller>-<role>` name. To remove one, run `kubectl delete jenkinsrolebinding <name>`.

A binding with another name stays, also when it carries these labels. Do not give your own binding a `ctrl-` name. The operator replaces that binding when the shorthand contains its role.

## Read a role binding that the operator writes

The operator writes three kinds of VarroaRoleBinding. Do not edit them.

| Owner | Binding name | Role | Scope |
|---|---|---|---|
| `TenantAgent` | `tenantagent-<hash>` | `developer` | The Tenant of the agent |
| `AgentTask` | `agenttask-<hash>` | `developer` | The Tenant of the task |
| `BroodSchedule` | `broodschedule-<hash>` | `operator` | The schedule namespace. In the operator namespace: `admin`, no scope. |

The hash is the start of the SHA-256 of `<namespace>/<name>`. The labels `varroa.dev/tenant-agent-*` name a Tenant agent. The labels `varroa.dev/agent-task-*` name an agent task. The annotations `varroa.dev/broodschedule-*` name a schedule.

The operator removes a Tenant agent binding when the agent is gone or not accepted. It removes only a binding whose name is the `tenantagent-<hash>` name of the agent that its labels name. A copy under another name stays, also when it carries these labels. The same rules apply to the binding of an [agent task](../agents/agent-tasks.md).

The dashboard shows a `Tenant agent: <ns>/<name>`, an `Agent task: <ns>/<name>`, or a `Brood schedule: <ns>/<name>` badge that links to the owner. The filter matches the binding name or the owner. The row action reads View, and the form is read-only. The operator replaces each change on its next pass. Delete stays.

`varroactl get rolebindings` shows `OWNER` as `<kind>/<namespace>/<name>`, or `-`. `list_varroa_role_bindings` returns `owner`.

## Change a role or a binding through the API

Change a role with `PUT /api/v1/roles/{name}`. Change a binding with `PUT /api/v1/rolebindings/{name}`. The body replaces the stored object. Start from your read.

Send the `metadata.resourceVersion` of your read. A stale version answers `409`. A body without `metadata.resourceVersion` only creates the object. It answers `409` when the object exists. That body also needs the `create` verb on `roles` or `rolebindings`. Without that verb, the route answers `403`. On a `409`, read the object again and repeat the change. If that read answers `404`, the object was deleted. Repeat the change with a body that has no `metadata.resourceVersion`. That body creates the object.

The dashboard role and binding editors send the version of their read. Save stops with a conflict note when another writer changed the object after the editor read it. Reload the page, then make the change again.

The binding editor edits `controllerSelector.matchLabels` only. It lists stored `controllerSelector.matchExpressions` entries read-only, and a save keeps them. Use the API or `kubectl` to change them.

## Open event streams after a grant change

An open event stream checks the grant of its reader every 15 seconds. A role edit, a binding change, a Tenant membership change, and a controller label change all apply.

- A controller stream, a log stream, a brood operation stream, or an assistant transcript closes within 20 seconds after the BFF sees that the reader lost the grant. After that, the stream sends no frame, except a frame that it was writing at that moment.
- The dashboard then asks for a new stream ticket. A `403` or `404` answer can come from an object that is new, so the dashboard asks up to five times, with a longer wait each time. Then it stops and shows the error.
- A run stream of a pipelines tenant stays open. Within 20 seconds, it stops sending the runs that the reader can no longer read.
- The activity stream checks each event.

When the BFF cannot read a source of the grant, the stream stays open, and the next check tries again. An example is the labels of a controller on a member cluster whose operator does not answer. A new stream ticket for such a stream gets `503`, and the dashboard tries again until the source answers.

The groups of an IdP session do not change until the next sign-in. A group change of a local account closes its streams, as [Authentication](authentication.md) describes.

## Verify access

```bash
curl -sf https://app.example.com/api/v1/me/permissions \
  -H "Authorization: Bearer $VARROA_API_KEY"
```

| Symptom | Check |
|---|---|
| API returns `403` | Effective permissions, subject spelling, and scope |
| Group grant is absent | Resolved groups from `/api/v1/me` |
| Built-in edits disappear | Create a custom role |
| Varroa succeeds but Jenkins denies | Add a Jenkins role assignment |
