# Agent tasks

This feature is in development. A release before the run engine accepts a task and starts no run.

An agent task runs a command of your own container image for a pipelines Tenant.
The command runs in a sandbox. Varroa gives the run a goal, a work directory,
and the tools of the Tenant. Varroa calls no model for a task. The program in the
image calls the model.

A task is an `AgentTask` object in a namespace of the Tenant. The feature is off
by default. The administrator turns it on with `agentTasks.enabled`. See
[Install the agent task sandbox](agent-task-install.md).

## Example

```yaml
apiVersion: varroa.dev/v1alpha1
kind: AgentTask
metadata:
  name: nightly-review
  namespace: payments
spec:
  tenantRef:
    name: payments
  image: registry.example.com/review-agent@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
  command: ["/usr/local/bin/review"]
  goal: Read the failed runs of the last day and write one note.
  triggers:
    - type: cron
      schedule: "0 6 * * *"
      timeZone: Europe/Amsterdam
  reach:
    - host: api.example.com
  outputs:
    notes: true
```

## Fields

The object name is a DNS label of at most 40 characters.

| Field | Rule |
|---|---|
| `spec.tenantRef.name` | Required. The pipelines Tenant that the task works for. It cannot change. |
| `spec.enabled` | Default `true`. `false` starts no new run. |
| `spec.image` | Required. It names a digest (`@sha256:`). |
| `spec.command` | Required. From 1 to 62 items. |
| `spec.env` | At most 24 literal variables. The prefix `VARROA_` is reserved. Do not put a credential here. |
| `spec.goal` | At most 16 KiB. |
| `spec.model` | Optional. The run reads it. Varroa does not use it. |
| `spec.dataSharing` | `none`, `metadata`, or `logs`. Default `metadata`. |
| `spec.triggers` | At most 8. The type is `manual`, `cron`, `webhook`, `forge`, or `platform`. |
| `spec.workspace` | Optional. `repository` is an `https://` URL. The [Reach](#reach) rules for an IP address, one label, and a public suffix also apply to its host. `ref` is a branch, a tag, or a commit. |
| `spec.reach` | At most 32 hosts that the run may connect to. |
| `spec.outputs` | `notes`, `issues`, `webhook`, `review`, and `pullRequest`. A pull request needs `workspace`. |
| `spec.limits.timeout` | Default 30 minutes. |
| `spec.limits.cpu`, `spec.limits.memory` | Default 1 CPU and 1 GiB. |
| `spec.limits.concurrency` | Default 1. |
| `spec.limits.concurrencyPolicy` | `Skip` or `Replace`. Default `Skip`. |
| `spec.limits.runsPerDay` | Default 50. |
| `spec.unattended` | Writes that need no approval after a grant: `pull_request`, `run_pipeline`, `restart_run`, `scan_multibranch`. |

The chart sets a maximum for the timeout, the CPU, and the memory. A run of a
task with a higher value uses the maximum.

### Triggers

| Type | Fields |
|---|---|
| `cron` | `schedule` has five fields. `timeZone` is an IANA name. The default is `UTC`. |
| `forge` | `repository` and `events`: `pull_request.opened`, `pull_request.synchronize`, `pull_request.reopened`, `issue_comment.created`, `push`. |
| `platform` | `events` and `debounce`. The default debounce is 10 minutes. |

A cron schedule with no fire time in the next five years, such as 30 February, is not valid.

### Reach

Each `reach` entry names one DNS name. A leading `*.` matches one label.

- An IP address, a bare `*`, and a name with one label are refused.
- The dashboard host, and a wildcard that covers it, are refused. Each run already reaches it.
- A host with no public suffix is refused, for example a Service in the cluster.
  The administrator can allow it in `agentTasks.reach.allowedInternalHosts`.
- To allow a wildcard, put the same wildcard in that list.
- Two entries with one host and one port are refused. The default port is 443.
- An entry for the forge host of `spec.workspace` on port 443, or a wildcard that covers it, is refused. The workspace already opens that host.
- `scheme: http` needs a host in that list.

### Workspace credential

A run with a `workspace` needs a read-only forge credential. Varroa selects a
tenant credential that reads the repository and cannot push to it. When each
credential of the Tenant can push, or the read-only one is expired, the run fails
with `start_failed`. The message says that no read-only credential works for the host.

Varroa reads the role of the account from the forge. It cannot read the scope of
the token. The token of a read account with a wide scope can still open an issue
or a comment on some forges. Use an account with the read role, and give its token
only the read scope.

A `reach` credential cannot be a tenant credential. Create a separate Secret for it.

A run keeps the commit that `spec.workspace.ref` named at its start. A later push
to the branch does not change the run.

## Acceptance

Varroa checks each task in this order. The first check that fails gives the reason.

| Reason | Cause | Fix |
|---|---|---|
| `TenantDeleted` | The Tenant does not exist, or it is not a pipelines Tenant. | Create the Tenant, or delete the task. |
| `NamespaceNotOwned` | `Tenant.spec.namespaces` does not list the namespace of the task. | Add the namespace, or delete the task with `kubectl`. |
| `NameConflict` | An older task of the Tenant in another namespace has the same name. | Use another name. |
| `OverLimit` | The Tenant has `agentTasks.maxTasksPerTenant` older tasks. | Delete a task, or raise the limit. |

A new Tenant with the name of a deleted Tenant accepts the task when it lists the
namespace. A grant of unattended writes from the old Tenant has no effect, so
grant them again. `status.boundTenant` names the present `Tenant` object.

A disabled task stays accepted. A task that loses on its name uses no slot of the limit.

An accepted task acts as the principal `agent:<namespace>/<tenant>/tasks/<name>`.
The operator gives this principal the role `developer` on the Tenant. It removes
the binding when the task is deleted or not accepted. See
[Read a role binding that the operator writes](../security/varroa-rbac.md#read-a-role-binding-that-the-operator-writes).

## Status

| Condition | `True` means | Reasons when not `True` |
|---|---|---|
| `Accepted` | The task can start runs. | The reasons of the acceptance table. |
| `SpecValid` | Each field passes the content checks. A task with a problem stays accepted. | `Invalid`. The message names the first field and its problem. |
| `SandboxReady` | A sandbox can start. | The reason of the sandbox runtime. See [Check the install](agent-task-install.md#check-the-install). |
| `ReachResolved` | Each `reach` entry and each `env` value is valid. | `InvalidEntry`. The message names the entry. |
| `UnattendedAllowed` | Each requested unattended write is granted, or the task requests none. | `NotGranted`, `PartiallyGranted`, `SpecChanged`. |
| `Paused` | The task starts no run. The reason is `Disabled` or `KillSwitch`. | `Active`. |

`SpecChanged` means that the task or its `Tenant` object changed after the grant. The grant then has no effect.

`status.lastRun` names the newest run since the creation of the `Tenant` object. `status.nextFire` is the next time of the
cron triggers. It is absent for a task that is disabled or not accepted.

## Read the tasks

| Route | Permission |
|---|---|
| `GET /api/v1/pipelines/{tenant}/tasks` | Read on the Tenant |
| `GET /api/v1/pipelines/{tenant}/tasks/{task}` | Read on the Tenant |
| `GET /api/v1/pipelines/{tenant}/tasks/{task}/runs` | Read on the Tenant |
| `GET /api/v1/agents/tasks` | `agentsessions:read` |

The Tenant routes also show a task that is not accepted, with its reason. They do
not show a task with the reason `NamespaceNotOwned`. `GET /api/v1/agents/tasks`
shows it.

When two namespaces of the Tenant hold the same task name, set the query
parameter `namespace`. A request for one task without it answers 409.

Each route answers 404 while the feature is off. A Tenant route answers 503
without the build record store.

### Read with MCP tools

| Tool | Arguments | Answer |
|---|---|---|
| `list_agent_tasks` | `tenant`, optional `namespace` | A summary of each task: acceptance, triggers, conditions, last run, and next cron time. |
| `get_agent_task` | `tenant`, `task`, optional `namespace` | The spec, the status, the acceptance, and the grant state. |

Both tools need read on the Tenant and apply the rules of the routes.

## Write a task

A person or an API key with write on the Tenant can define a task. You can also
apply the object with `kubectl` or a GitOps tool.

| Route | Result |
|---|---|
| `POST /api/v1/pipelines/{tenant}/tasks` | Creates a task. Body: `name`, `spec`, and an optional `namespace`. |
| `PUT /api/v1/pipelines/{tenant}/tasks/{task}` | Replaces the whole `spec`. Body: `spec`. |
| `DELETE /api/v1/pipelines/{tenant}/tasks/{task}` | Deletes the task. |

Leave `tenantRef` out of `spec`. The route sets it to the Tenant of the path. A
create without `namespace` uses `spec.pipelines.agentNamespace` of the Tenant. An
update and a delete take the query parameter `namespace`, as the read routes do.
They also change a task that is not accepted.

A read can show the change some seconds after the write.

| Answer | Cause |
|---|---|
| 400 | The body is not valid JSON, or it holds an unknown field. |
| 403 | You can read the Tenant but not write it, or an agent session sent the request. |
| 404 | No task of the Tenant has the name. |
| 409 | On a create, the name is in use. On a change, two namespaces hold the name and the request names none. |
| 413 | The body is larger than 256 KiB. |
| 422 | A field or the namespace is not valid, or the Tenant is at its task limit. For a refused field, `problems` lists each `field` and `message`. |
| 503 | No operator received the request. Nothing changed. |
| 504 | The operator did not answer in time. Read the task before you try again. |

A reach entry cannot use a forge credential of the Tenant. The create and the
update answer 422 for one.

Each write adds one `agent_task.run_requested` event to the activity feed.

### Write with MCP tools

| Tool | Arguments |
|---|---|
| `create_agent_task` | `tenant`, `name`, `spec`, optional `namespace` |
| `update_agent_task` | `tenant`, `task`, `spec`, optional `namespace` |
| `delete_agent_task` | `tenant`, `task`, optional `namespace` |

The tools apply the rules of the routes. No assistant session, Tenant agent, or
agent task can use them, and an approval does not change that.

## Grant unattended writes

A task requests writes without an approval in `spec.unattended`. A request alone
has no effect. An administrator with `agenttasks:unattended` on the cluster
grants it.

1. Read the task and its `specHash`.
2. Review the image, the command, the triggers, and the other fields.
3. Send `PUT /api/v1/agents/tasks/{namespace}/{name}/unattended`.

```json
{"tools": ["pull_request"], "specHash": "<specHash from the read>"}
```

The list replaces the earlier grant. An empty list removes the grant. The route
answers 409 when the task or its Tenant changed after the read. It answers 422 for
a value that the task does not request.

The grant is for the task that you reviewed. It has no effect after one of these
changes:

- A change of the image, the command, the env values, the goal, the model, the
  workspace, the triggers, the reach, the outputs, `dataSharing`, or `unattended`.
- A new task or a new Tenant with the same name.

The grant state is then `SpecChanged`. Review the task and grant it again. A
change of `limits` or `enabled` keeps the grant.
