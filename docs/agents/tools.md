# Understand MCP tool behavior

Inspect each tool's schema and annotations before calling it. Tool discovery is
the authoritative reference for available names and arguments.

Each tool schema sets `additionalProperties` to `false`. The server checks each
call against the schema before the tool runs. A refused call changes nothing.
The error names each argument that caused it:

- `input schema validation failed: <root>: additional properties 'scope' not allowed` names an argument that the schema does not declare.
- `input schema validation failed: <root>: missing property 'name'` names a required argument that the call does not send.

An assistant or Tenant agent session checks a write call against the same schema before it asks for approval. A call that the schema refuses gets this error as its tool result at once. The session creates no approval for it, and the model can send the call again.

## Interpret annotations

| Annotation | Meaning |
|---|---|
| `readOnlyHint` | The tool does not change state |
| `destructiveHint` | The tool may create, replace, or delete state |
| `idempotentHint` | Repeating the same call does not add another effect |
| `openWorldHint` | The effect depends on a system outside Varroa's resource model |

An OAuth grant without `mcp:write` lists and calls only the tools with `readOnlyHint`.

Varroa create and update tools are declarative. The create tools for controllers, groups, roles,
role bindings, Jenkins roles, Jenkins role bindings, catalog sources, composed bundles, and users refuse a name that
already exists. An identical create for an existing controller returns that controller. Use the update tool to change an existing object. When another writer changes the object during the call, an update tool reads the object again and merges again, up to three times. This applies to the update tools for composed bundles, catalog sources, roles, role bindings, Jenkins roles, Jenkins role bindings, Jenkins version profiles, and provisioning defaults. Updates for most
resources replace omitted fields. Three tools are sparse instead.
`update_controller` is a sparse patch with separate ownership rules. Read
[Writing through MCP](writing.md) before using it. `update_cell_pool` writes
only the dials the call names, which is why it alone among the write tools
reports `destructiveHint: false`.

`update_assistant_config` applies its `object` argument as a JSON merge patch over the `AssistantConfig` object. It keeps the version that it read, so a change by another writer makes the tool read again and merge again, up to three times. `get_assistant_config` reads the same object. Both tools need `assistant:admin`. Neither tool takes or returns a provider key.

`update_jenkins_version_profile` applies its `object` argument as a JSON merge patch. A key that `object` leaves out keeps its stored value, and a `null` value removes the key. A call that names no object, or an empty object, changes nothing and writes nothing.

Every tool for composed bundles, catalog items, catalog sources, Jenkins roles, and Jenkins role bindings takes an optional `cluster`. Without `cluster`, the tool acts on the local cluster. One call acts on one cluster. A create, update, or delete tool sends its write to the operator of the target cluster. This includes the local cluster. A get or list tool reads the local cluster directly. It reads a member cluster through the operator of that member. A list tool reads one cluster only, and its filters apply on that cluster. The compose tools, `validate_composed_bundle` and `preview_composed_bundle`, compose on the operator of the target cluster, so items and Secrets resolve there. The `sync_catalog_source` tool asks the operator of the target cluster to sync the source. An object with the same name on another cluster does not change. Before you change an object, read it with the get tool on the same cluster. A write conflict gives a new read and merge on each cluster. On a member, a create for an existing name gives an error that names the cluster. The error tells you to call the update tool with the same `cluster`. An unknown cluster gives the tool error `unknown cluster: <name>`, and the call changes nothing. When a member does not answer a read, the tool writes nothing. When the operator of the target cluster does not answer a write, the write can still occur. Read the object on the same cluster before you repeat the call. The Varroa role and Varroa role binding tools take no `cluster`. They write the local cluster directly, because no operator route exists for Varroa roles.

The provisioning defaults tools and the Jenkins version profile tools also take an optional `cluster`. Without `cluster`, they act on the local cluster. An unknown cluster gives the tool error `unknown cluster: <name>`, and the call changes nothing.

The controller tools `get_controller`, `get_controller_logs`, `create_controller`, `update_controller`, `delete_controller`, `reconcile_controller`, `restart_controller`, `approve_plugin_roll`, `hibernate_controller`, and `wake_controller` also take an optional `cluster`. Without `cluster`, they act on the local cluster. An unknown cluster gives the tool error `unknown cluster: <name>`, and the call changes nothing. `get_controller_logs` reads a member controller through the operator of that member. Its `previous` argument reads the previous instance of the `jenkins` container, as the REST route does.

`update_varroa_role_binding` keeps the stored `scope` when the call omits it. A `scope` argument replaces the stored scope as a whole. The tool never removes a stored scope; to make a binding cluster-wide, use the Kubernetes API or kubectl. To change one scope field, read the binding with `get_varroa_role_binding`. Send its `spec.scope` with that field changed. In `create_varroa_role_binding` and `update_varroa_role_binding`, `controllerSelector` is a Kubernetes label selector with `matchLabels` and `matchExpressions`. Both tools refuse a scope with an unknown key, a scope that names no dimension, a `namespaces` value that is not a non-empty list of strings, a `null` dimension, a `controllerSelector` with no label and no expression, and a selector that Kubernetes cannot evaluate. A refused call writes nothing.

`create_jenkins_role_binding` and `update_jenkins_role_binding` take `controllerScope` and `jenkinsScope`. `controllerScope` takes `namespaces` and `controllerSelector` under the rules of `scope` above. It refuses `tenants`, because a Jenkins role binding has no tenant meaning. `jenkinsScope` takes `type`, which is `Global`, `Folder`, or `Pattern`. A `Folder` scope needs `folder`, the full folder name with no leading slash, and takes an optional `propagate`: `None`, `Children`, or `Subtree`. A `Pattern` scope needs `pattern`. Both tools refuse an empty `jenkinsScope`, an unknown key, and a value that is not a string. They also refuse an unknown type and a field that the type does not use. They also refuse a `pattern` with a syntax error that Java always refuses, such as an unclosed group or a glob `*`. A create that omits both arguments binds on every controller at Global scope. The update tool keeps a stored scope that the call omits. A scope argument replaces the stored scope as a whole. The tool never removes a stored `controllerScope`; use the Kubernetes API or kubectl. Send `{"type": "Global"}` to remove an item limit. A refused call writes nothing.

`list_varroa_role_bindings` shows `owner` on a binding that the operator writes for a `TenantAgent` or a `BroodSchedule`: the `kind`, `namespace`, and `name` of that object. `get_varroa_role_binding` returns the binding unchanged.

`list_jenkins_role_bindings` shows `controllerScope` with `namespaces` and `selector`. `selector` is true when the binding sets a label selector; the label keys and values are not shown. A row without `controllerScope` binds on every controller. A binding from the `spec.rbacSpec` of a controller also shows `controller`: the `namespace` and `name` of that controller. `get_jenkins_role_binding` returns the selector terms. Each row also shows `scopeType`, which is `Global` when the binding has no `jenkinsScope`. A `Folder` row adds `scopeFolder` and `scopePropagate`. A `Folder` scope with no `propagate` shows `None`. A `Pattern` row adds `scopePattern`.

The eight read tools for RBAC objects need a read grant. `list_jenkins_roles` and `get_jenkins_role` need `jenkinsroles:read`. `list_jenkins_role_bindings` and `get_jenkins_role_binding` need `jenkinsrolebindings:read`. `list_varroa_roles` and `get_varroa_role` need `roles:read`. `list_varroa_role_bindings` and `get_varroa_role_binding` need `rolebindings:read`. These are the grants that the REST routes check. Only a cluster-wide binding gives them. A namespace-scoped binding does not. The built-in roles `varroa:admin`, `varroa:operator`, `varroa:developer`, and `varroa:viewer` hold these grants. The gate runs before any read, and before the `cluster` argument of a list or get tool. A caller without the grant gets the tool error `access denied: missing <grant> permission` on every cluster. The tool reads nothing for that caller.

`call_jenkins_tool` is open-world because the target Jenkins plugin defines the
remote tool's effect. Review its discovered schema for every controller.

## Read results

Collection tools return an object:

```json
{"items": [], "count": 0}
```

`list_controllers` and `list_cell_pools` read every cluster of the brood. Their
result also carries `clusters`, one read status for each cluster: `name`, `ok`,
and `error`. A cluster with `ok: false` did not answer, and its rows are absent.
When `cluster` names one member that does not answer, the result has no items
and one `ok: false` row. An unknown `cluster` gives the tool error `unknown cluster: <name>`.

Single-resource tools return the resource directly. List tools usually return
compact summaries. Pass `verbose: true` where supported, or call the matching
`get_*` tool for full detail.

`list_activity` returns complete events and accepts `limit`. The default is 50
and the maximum is 200. It returns an empty list when the record store is not
wired. It returns a tool error when the record store does not answer. Set
`excludeRoutineSignIns` to `true` to leave out routine local sign-ins.
Break-glass and failed sign-ins stay.
A `controller` value matches that controller on every cluster. Set `cluster` as well to read one controller.

`search` returns a kind-tagged envelope across seven result kinds:
controller, namespace, group, catalogitem, job, run, and activity. Each kind
is capped at five results, and unused kind slots do not go to another kind.
Authorization runs before a result enters the list, so a hidden controller,
job, or run never appears. The last three kinds need the record store; when
it is not wired, `search` still returns the first four.
The result also carries `clusters`, one read status for each cluster with `name`, `ok`, and `error`.
A cluster with `ok: false` returned incomplete results.

The MCP server also exposes twenty-one pipeline tools: `run_pipeline`, `list_runs`, `get_pipelines_overview`,
`get_run`, `get_run_log`, `list_job_branches`, `get_job_health`, `list_fleet_locks`, `release_fleet_lock`,
`proceed_run_input`, `abort_run_input`, `cancel_run`, `dismiss_run_failure`, `restore_run_failure`, `dismiss_run_note`, `restore_run_note`, `replay_run`, `restart_run`, `scan_multibranch`, `get_tenant_cell`, and `lint_jenkinsfile`. They operate on the
build record store. With `tenant`, a `job` argument takes the full path, `<tenant>/<job>`, or the path below the tenant folder. For a tenant with a folder, both forms name the same job. The `lint_jenkinsfile` tool takes `tenant` and `jenkinsfile` and lints the Jenkinsfile on the tenant's cell. It checks declarative pipelines only, so a scripted Jenkinsfile answers one error that says so. It returns `valid` and the `errors` list, and it writes nothing. The propose-pipeline session calls it before it opens a pull request. It contacts the tenant's cell and does not read the build record store. The `scan_multibranch` tool starts a scan of a multibranch job or an organization folder and returns
a `scanId` and the state `requested`. A job that is neither answers an error. Read the result with `list_job_branches`, in `lastScan`. A scan creates the jobs of new heads and starts no build. The `run_pipeline` tool starts a build and returns a
`runId`, an `intentKey`, and the state `requested`. A refused trigger ends the run with status `COMPLETED`
and result `TRIGGER_FAILED`; `get_run` shows the `triggerReasonCode` and `triggerError`.
The `list_runs` tool takes `limit` with the same default of 50 and the same
maximum of 200 as `list_activity`. Without `tenant`, the `list_runs` tool lists the runs of every tenant you can read, newest first. It takes `job`, `branch`, `result`, `actor`, `trigger`, and `since` as filters. With `tenant`, it lists the runs of one job and needs `job`. Each run is a fleet row in both modes. A fleet row carries `tenantFolder`, the tenant's Jenkins folder prefix of `jobPath`. A fleet row also carries `changeSummary`, the subject of the run's newest commit, when the run records one. The `get_pipelines_overview` tool takes no argument. It answers the 24-hour counters, the hourly run counts, and the attention counts. It also answers the runs that wait for input, the failing jobs, the running runs, and the next cron run. The failing jobs and the failed counts leave out a dismissed failure. It answers the tenant rail of every tenant you can read. Its `passRate` divides the passed runs by the counted runs. An INTERRUPTED or NOT_BUILT run is not counted. The `get_run` tool returns one run's
detail, with the run's `upstream` link and the first page of its `downstream` links. It also carries
`quality`, the run's coverage and warnings summaries, and `dismissal` when a person dismissed the failure. The
`dismiss_run_failure` tool takes `run` and hides that failed run's job from **Needs attention** for every reader,
until a newer run of the job fails. The `restore_run_failure` tool takes `run` and shows the job again. Both need
write access to the job. The `dismiss_run_note` tool takes `run` and `note` and hides that note for every reader. The `restore_run_note` tool takes `run` and `note` and shows the note again. Both need write access to the job. The `get_run_log` tool returns a bounded tail of the run's console
`list_fleet_locks` tool takes `tenant` and answers the locks that tenant's
tenants own, hold, or wait on, with the same rows
`GET /pipelines/{tenant}/locks` answers.

`proceed_run_input` answers a paused input step of a run. It takes
`run`, `input`, and an optional `parameters` object of name to string value.
`abort_run_input` rejects that step, and takes `run` and `input`. An
agent reads the run's `inputs` array with `get_run` first. Both tools answer
before the outcome, so the agent reads the run again.

`cancel_run` takes `run` and cancels a queued or running build, as
`POST /runs/{run}/cancel` does. It needs write access to the job, and it
answers that the request was sent. An ended run gives no tool error, and
`get_run` shows the refused cancel in `commandRefusal`. When the cancel stops
the build, `get_run` names the caller in `cancelledBy`. A queued run ends at
once with the result `ABORTED` and no build number. `agentTasks` of `get_run`
holds [the task runs of the build](agent-task-runs.md#a-run-that-a-build-starts).

`get_job_health` takes `tenant` and `job`. It returns the job's `health`, which is the
same object the job page shows, and its `trend`, the job's finished runs newest first. Health counts
the last ten finished runs: SUCCESS passes, and FAILURE, UNSTABLE, and ABORTED fail. INTERRUPTED and
NOT_BUILT do not count. The `trend` carries each run's duration and suite counters when it recorded
them. The tool gives the same answer as the job detail. Its `qualityTrend` lists one coverage or
warnings series per report, over the same runs as `trend`.

Nine opt-in [agent task](agent-tasks.md#read-with-mcp-tools) tools include `post_review`.

The `get_tenant_cell` tool takes `tenant` and returns the cell that hosts the tenant, with its warning. It answers as `GET /api/v1/pipelines/{tenant}/cell`.

The opt-in `list_tenant_secrets` lists [secret uses](../api-reference.md#read-the-secrets-of-a-tenant).

The server also exposes one cell read tool, `get_cell_usage`. It takes
`namespace`, `name`, and an optional `cluster` that defaults to the local
cluster. It returns the same value the REST path
`GET /api/v1/cells/{namespace}/{name}/usage` returns: each tenant's four
load counts, the totals, the tenant cap, the free slots, and the Jenkins
queue length. The tool checks the `controllers:read` grant on the cell. A
name that is not a cell, and a cell the caller may not read, both give a
not-found error. An unknown cluster gives the tool error
`unknown cluster: <name>`. Without the record store the tool gives an error
that names it. See [Cell usage](../operations/cell-usage.md) for the count rules.

The server exposes three cell-pool tools. A
[cell pool](../operations/cell-pools.md) sizes the cells of one version
profile.

| Tool | Arguments | Verb |
|---|---|---|
| `list_cell_pools` | `cluster`, `verbose` (both optional) | `cellpools:read` |
| `get_cell_pool` | `name`, `cluster` (optional) | `cellpools:read` |
| `update_cell_pool` | `name`, `cluster` (optional), and at least one of `warm`, `maxCells`, `maxTenantsPerCell`, `unreadyGracePeriod` | `cellpools:update` |

Each cluster of the brood holds its own pools. `list_cell_pools` lists every
cluster, or the one `cluster` names. It returns a compact summary of each pool,
with the local cluster first, then by cluster and name. Each summary names its
`cluster` and carries every spec dial and every status count. The result also
carries `clusters`, one read status for each cluster. A cluster with
`ok: false` did not answer, and its pools are absent. Pass `verbose: true`
for the full resources, which add the cell template and the condition list.
`get_cell_pool` returns one pool's full resource with a `cluster` key. Without
`cluster`, `get_cell_pool` and `update_cell_pool` act on the local cluster. An
unknown cluster gives the tool error `unknown cluster: <name>`. A member that
does not answer gives a tool error.

`update_cell_pool` scales a pool. It writes only the dials the call names and
removes nothing, so it is annotated `destructiveHint: false` and
`idempotentHint: true`. `warm`, `maxCells`, and `maxTenantsPerCell` are whole
numbers. A fractional value and a value outside the 32-bit signed range are
both refused before the write. `unreadyGracePeriod` is a duration such as
`5m`. The tool refuses a call that names no dial.

`profileRef` and `cellTemplate` are not tool arguments. Edit those with
`kubectl` or through GitOps. There is no tool to create a pool and none to
delete one.

`CellPool` is cluster-scoped, so both verbs read the caller's cluster-wide
bindings only. A namespace-scoped binding satisfies neither. The built-in
`varroa:operator` role holds both verbs, and `varroa:admin` holds them through
its wildcard. `varroa:developer` and `varroa:viewer` hold neither, because a
pool's status lists every tenant on it.

Each tool applies the same authorization as its REST counterpart. Triggering
a run checks the write grant on the resolved tenant and job. Listing runs
checks the read grant on the same pair. Reading a run or its log checks the
read grant on the run's own tenant and job path. Answering a run input checks
the write grant on the run's own tenant and job path. A caller who may not
read a run gets a not-found error, not a forbidden error.

### MCP Apps views

Four read tools also advertise a view for a host that supports MCP Apps. The host renders a read-only card from the result. The text result does not change. The result `_meta` carries an "Open in dashboard" link, and it is absent when the server has no dashboard address. The run card shows one quality
line when the run carries `quality`. It names the run state with the word and the colour of the dashboard.

| Tool | Card | Link opens |
|---|---|---|
| `get_run` | Run summary | Build page |
| `get_cell_usage` | Cell load | Controller page, Cell tab |
| `get_controller` | Controller status | Controller page |
| `list_fleet_locks` | Fleet locks | Tenant home |

## Open a pull request

`open_pull_request` creates one pull request from a new branch. In a session,
each call waits for approval. Your own MCP client acts at once, with your grants.

| Argument | Rule |
|---|---|
| `tenant` | A pipelines tenant that the caller may write. |
| `repo` | An `https` repository URL. In a session, the session repository. |
| `branch` | A new branch name, at most 200 characters. |
| `title` | One line, 1 to 200 characters. Also the commit message. |
| `body` | At most 8192 bytes. The BFF appends a line that names the actor. |
| `files` | 1 to 10 files with `path` and `content`. At most 64 KiB each, 256 KiB in total. |

The operator tries each tenant credential that may push. On a forge 403, it deletes the new branch and tries the next credential. When the delete fails, the call stops and names the branch for manual removal. When every credential answers 403, the call answers `forge_write_denied` and names each credential. A forge rate limit is not a 403. The call deletes the branch, stops, and answers `forge_unreachable`, with the retry time when the forge states one.

A session call adds a `Varroa-Session` trailer to the commit. An error text starts with a code. On `proposal_base_moved`, start over. No pull request opened on `request_expired`, `pull_request_busy`, or `operator_unavailable`. On `request_expired`, call again. On `pull_request_busy`, call again after the other pull request for the Tenant ends. On `operator_unavailable`, no operator received the call. Call again later. On `operator_timeout`, the branch or the pull request can exist. Look in the repository before you call again. Any other relay error answers `forge_unreachable`. A success logs a
`pipeline.proposal.opened` event.

## Account for redaction

MCP results omit credentials and noisy Kubernetes metadata. Removed
fields include:

- controller wake tokens
- password hashes and write-only user passwords
- `metadata.managedFields`
- `resourceVersion`, `uid`, and `generation`

Do not build workflows that expect these fields from MCP.

## Handle errors

| Error | Response |
|---|---|
| Authentication failure | Follow [the connection procedure](connecting.md) |
| Authorization failure | Check Varroa and Jenkins roles |
| Field conflict | Follow [field ownership](writing.md#manage-field-ownership) |
| Object changed during each attempt | Call the same update tool again |
| Oversized list | Use filters or `get_*` |
| Jenkins tool failure | Re-discover the controller tools |

## Tenant agent tools

A Tenant agent calls four tools. A person can call them too, with the same grants
that the tool checks. See [Tenant agents](tenant-agents.md).

| Tool | Kind | Arguments | Effect |
|---|---|---|---|
| `read_repo_file` | read | `tenant`, `path`, optional `repo` | Reads a file from the instructions repository at the tracked revision. With `repo`, it reads that repository's default branch. A file is at most 256 KiB. A directory answers its entry names. |
| `post_note` | create | `run` or `tenant` with `job`, and `body` | Writes one note on a run or a job. A session writes one note only. A new run note dismisses the earlier session notes that you wrote on that run. |
| `open_issue` | create | `tenant`, `title`, `body`, `labels` | Opens one issue in the repository of `spec.outputs.issues`. Each label must be in `spec.outputs.issues.labels`. The operator chooses the credential. |
| `send_webhook` | action | `tenant`, `body` | Sends one signed message to the Tenant's completion webhook. |

An output tool answers `disabled` when the object does not enable its output.

`open_issue` answers `request_expired` when too little time is left. No issue opened. Call again.
It answers `operator_unavailable` when no operator receives the request. No issue opened. Call again. It answers `operator_timeout` when the operator does not answer in time. The issue can exist. Look in the repository before you call again. Any other relay error answers `forge_unreachable`.
On a member-placed Tenant, the instructions read and `open_issue` answer
`no_matching_credential` on the core cluster.

## Related pages

- [Connect an MCP client](connecting.md)
- [Writing through MCP](writing.md)
- [Jenkins controller tools](jenkins-tools.md)
