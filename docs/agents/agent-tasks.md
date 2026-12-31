# Agent tasks

An agent task runs a command of your own container image in a sandbox for a
pipelines Tenant. Varroa gives the run a goal, a work directory,
and the tools of the Tenant. Varroa calls no model for a task. The program in the
image calls the model with a key from a Secret of the Tenant. Varroa counts no
model tokens of a task. [Build an image for an agent task](agent-task-images.md)
describes the image and the probe run that checks it.

A task is an `AgentTask` object in a namespace of the Tenant. The feature is off
until the administrator sets `agentTasks.enabled`. See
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
| `spec.image` | Required. It names a digest (`@sha256:`). A task has no pull secret, so a private image needs its pull credential on the worker node. |
| `spec.command` | Required. From 1 to 62 items. |
| `spec.env` | At most 24 literal variables. The prefix `VARROA_` is reserved. Do not put a credential here. |
| `spec.goal` | At most 16 KiB. |
| `spec.model` | At most 256 characters. The run reads it. Varroa does not use it. |
| `spec.dataSharing` | `none`, `metadata`, or `logs`. Default `metadata`. |
| `spec.triggers` | At most 8. The type is `manual`, `cron`, `webhook`, `forge`, `platform`, or `pipeline`. |
| `spec.workspace` | Optional. `repository` is an `https://` URL. The [Reach](#reach) rules for an IP address, one label, and a public suffix also apply to its host. `ref` is a branch, a tag, or a commit. The default is the default branch. |
| `spec.reach` | At most 32 hosts that the run may connect to. See [Reach](#reach). |
| `spec.outputs` | `notes`, `issues`, `webhook`, `review`, and `pullRequest`. Each is off by default. See [Outputs](#outputs). A pull request needs `workspace`. `pullRequest.followUps` starts [follow-ups](agent-task-pull-requests.md#automatic-follow-ups) for `build_failed`, `changes_requested`, `conflict`, or `pipeline`. |
| `spec.limits.timeout` | Default 30 minutes. The maximum is `agentTasks.maxTimeout`, 4 hours by default. |
| `spec.limits.cpu`, `spec.limits.memory` | Default 1 CPU and 1 GiB. The maximum is `agentTasks.limits`, 2 CPU and 4 GiB by default. |
| `spec.limits.concurrency` | From 1 to 3. Default 1. |
| `spec.limits.concurrencyPolicy` | `Skip` or `Replace`. Default `Skip`. |
| `spec.limits.runsPerDay` | At least 1. Default 50. |
| `spec.unattended` | Writes that need no approval after a grant: `pull_request`, `run_pipeline`, `restart_run`, `scan_multibranch`. |

A run of a task with a value above a maximum uses the maximum.

### Triggers

| Type | Fields |
|---|---|
| `cron` | `schedule` has five fields. `timeZone` is an IANA name. The default is `UTC`. |
| `forge` | `repository` and `events`: `pull_request.opened`, `pull_request.synchronize`, `pull_request.reopened`, `issue_comment.created`, `push`. |
| `platform` | `events` and `debounce`, from 1 minute to 24 hours. The default is 10 minutes. |
| `pipeline` | `jobs`: at most 32 job paths of the Tenant. `app/*` matches each job below `app`. An empty list matches each job. At most one for each task. |

A person starts each accepted task by hand, also without a `manual` trigger. See [Start a run](#start-a-run).

A cron schedule with no fire time in the next five years, such as 30 February, is not valid.

### Reach

| Field | Rule |
|---|---|
| `host` | Required. One DNS name. A leading `*.` matches one label. |
| `port` | Default 443, also with `scheme: http`. |
| `scheme` | `https` or `http`. Default `https`. |
| `passthrough` | Default `false`. With `true`, the gateway does not open the TLS connection, and the entry has no `credential`. |
| `env` | A variable that gets the text `placeholder`. |
| `credential` | `secretRef.name` and `secretRef.key`, `header` (default `Authorization`), and `prefix` (default `Bearer` and one space). |
| `credential.engineCredential` | In place of `secretRef`: a [declaration for tasks](../config/pipeline-secrets.md#a-declaration-for-an-agent-task). |
| `allowForks` | Default `false`. `true` keeps the credential in a run of a fork. |

- An IP address, a bare `*`, and a name with one label are refused.
- The dashboard host, and a wildcard that covers it, are refused. Each run already reaches it.
- A host with no public suffix is refused, for example a Service in the cluster.
  The administrator can allow it in `agentTasks.reach.allowedInternalHosts`.
- To allow a wildcard, put the same wildcard in that list.
- Two entries with one host and one port are refused.
- An entry for the forge host of `spec.workspace` on port 443, or a wildcard that covers it, is refused. The workspace already opens that host.
- `scheme: http` needs a host in that list.

### Workspace credential

A run with a `workspace` needs a tenant credential that reads the files of the
repository and can write no file of any repository. The token counts, not the role of
its account, so one account can hold both tokens. Varroa tests a token with a write
request that changes nothing.

| Token | GitHub, fine-grained | Gitea and Forgejo |
|---|---|---|
| Read | **Contents** and **Pull requests**: read-only | `read:repository` |
| Push, for a [pull request](agent-task-pull-requests.md) | **Contents** and **Pull requests**: read and write | `write:repository` |

- Varroa takes the first token that fits, in the order of `varroa.dev/credential-id`.
  It reads a pull request with the first token that can read the repository.
- For the output `issues`, one token also needs **Issues**: read and write, or `write:issue`.
- A push that changes a file in `.github/workflows` also needs **Workflows**: read and write.
- A fine-grained read token must select the repository, also a public one. The installation
  token of a GitHub App has the same rule. The user token of an app does not fit.
- A classic GitHub token fits only without `repo`, `public_repo`, `workflow`, and
  `delete_repo`. It then reads each public repository.

When no token fits, the run fails with `start_failed`. An expired token does not fit. See
[Agent task credentials](safety.md#an-agent-task-holds-no-credential).

### Reach credential

The Secret of a `reach` credential is in `spec.pipelines.agentNamespace` of the
Tenant. It must name the host of the entry in an annotation. The match is exact,
and a comma separates two hosts. For a wildcard entry, write the same wildcard.

```yaml
metadata:
  annotations:
    varroa.dev/allowed-hosts: api.example.com
```

Without the annotation, a request to the host fails. A tenant credential needs a
separate Secret.

A new value of the Secret has effect in at most five minutes. A deleted Secret
stops new requests in the same time.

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
| `GET /api/v1/pipelines/{tenant}/tasks/{task}/runs/{run}` | Read on the Tenant |
| `GET /api/v1/agents/tasks` | `agentsessions:read` |

The Tenant routes also show a task that is not accepted, with its reason. Only
`GET /api/v1/agents/tasks` shows a task with the reason `NamespaceNotOwned`.

When two namespaces of the Tenant hold the same task name, set the query
parameter `namespace`. A request for one task without it answers 409.

Each route answers 404 while the feature is off. A Tenant route answers 503
without the build record store.

### Read in the dashboard

The home page of a Tenant has the tab **Agent tasks**, which opens
the task list. A task page has the tabs **Runs**, **Approvals**, and **Settings**. No
page edits a task. A run shows its inputs and its transcript as plain text. A run of a pull request
also shows the card of that pull request, with its buttons. See [the pull request of a task](agent-task-pull-requests.md).

[**Run now**](#by-hand), **Cancel**, and
[**Approve**](agent-task-pull-requests.md#approve-in-the-dashboard) need write on the Tenant.

### Read with MCP tools

| Tool | Arguments | Answer |
|---|---|---|
| `list_agent_tasks` | `tenant`, optional `namespace` | Each task: acceptance, triggers, conditions, last run, and next cron time. |
| `get_agent_task` | `tenant`, `task`, optional `namespace` | The spec, the status, the acceptance, and the grant state. |
| `list_agent_task_runs` | `tenant`, `task`, optional `namespace`, `limit`, `cursor` | One page of the runs, newest first: `requestId`, trigger, state, reasons, exit code, times, and `pullRequestUrl`. |
| `get_agent_task_run` | `tenant`, `task`, `run`, optional `namespace`, `fromLine`, `lines` | [One run](agent-task-images.md#read-a-run) and its transcript. |

Each tool needs read on the Tenant and applies the rules of the routes.

## Start a run

Each trigger except `pipeline` sends a start request. The start check then writes one run. The
check starts at most one run for each request, also when a request comes twice.
A request waits for at most one hour while the agent runner is down.
After a turn-off and a turn-on of the feature in that hour, it can still start a run.

### By hand

On the task page, select **Run now**. **Request** is the
[input `prompt`](agent-task-images.md#the-request-of-a-person). Or send
`POST /api/v1/pipelines/{tenant}/tasks/{task}/run`, or use the MCP tool
`run_agent_task` with `tenant`, `task`, and the optional `inputs`, `probe`, `pullRequest`,
and `update`. You need write on the Tenant.

```json
{"inputs": {"prompt": "Fix the rounding of the cart total.", "path": "docs"}, "probe": false}
```

To change a pull request that the task opened, send its number. The run adds commits to
it after an approval. See [ask for changes](agent-task-pull-requests.md#ask-for-changes).

```json
{"pullRequest": 58, "inputs": {"prompt": "Also fix the tests."}}
```

To merge the present target branch into that pull request, send `"update": true` with
`pullRequest`. See [update from the target branch](agent-task-pull-requests.md#update-from-the-target-branch).

```json
{"pullRequest": 58, "update": true}
```

The body is optional. `inputs` is an object with at most 16 keys and 4 KiB. The
answer is 202 with a `requestId`. Some seconds later, find the
run in the list by its `requestId`, which is null for each other trigger. An agent session needs an approval for the tool.

| Answer | Cause |
|---|---|
| 409 | The task is not accepted, is disabled, or has its limit of running runs with the policy `Skip`. |
| 422 | `inputs` is too large. |
| 503 | The request was not stored. Send it again. |

### On a schedule

A `cron` trigger starts one run for each fire time. A new agent runner looks back
10 minutes at most, and starts only the newest fire time of that window. A fire
time during a longer outage is lost. The input `fire_time` holds the time.

### From a webhook

A task with a `webhook` trigger has its own path on the
[tenant door](../operations/webhooks.md#start-an-agent-task). The input `body`
holds the JSON value or the text of the request.

### From a forge event

A `forge` trigger starts a run for an event of one repository on GitHub, Gitea, or
Forgejo. Point the webhook of the repository to the
[tenant door](../operations/webhooks.md#start-an-agent-task-from-a-forge-event). The delivery also
starts the Jenkins jobs.

| Event | Start |
|---|---|
| `pull_request.opened`, `pull_request.synchronize`, `pull_request.reopened` | At the event. The run does not wait for a build. |
| `issue_comment.created` | A comment on a pull request whose first line is `/varroa <task name>`. |
| `push` | A push of a branch or a tag. A deleted one starts no run. |

The inputs are `forge`, `repository`, `event`, `number`, `head_sha`, `head_ref`,
`base_sha`, `base_ref`, `sender`, `fork`, `prompt` (the text below the first line of a
comment, at most 4 KiB), and `delivery`.
When `spec.workspace` is the repository of the pull request, the run starts at the
head commit of the pull request.

- A comment starts a run only when its author has write permission on the
  repository. Varroa then reads the pull request, so the run gets the head commit
  of that moment. A comment on a closed pull request also starts a run. A comment
  on an open pull request of the task starts a follow-up that adds commits to it.
  See [ask for changes](agent-task-pull-requests.md#ask-for-changes). The first line
  `/varroa <task> update` merges the present target branch instead. A task named
  `update` still starts with `/varroa update`.
- A pull request from a fork starts no run by itself. Read its changes, and then
  comment `/varroa <task name>`. The run gets only the `reach` credentials whose
  entry sets `allowForks`, and no [granted](#grant-unattended-writes) write tool.
- A push to a `varroa/` branch starts no run. A pull request event of such a branch
  starts no task that declares `outputs.pullRequest`.

On Gitea and Forgejo, only a credential with administration of the repository can
read the permission of another user. For a start by comment, the Tenant needs such
a credential. Without it, Varroa skips each start by comment with `not_permitted`.

### From a platform event

A `platform` trigger names one or more of these events: `run.failed`,
`run.interrupted`, `cron.missed`, `signature.refused`, `scan.failed`, `lock.held`,
and `placement.moved`. See [the source of each event](tenant-agents.md#triggers).

A task and a Tenant agent that name one event both start. The debounce holds back a new run of the
same trigger for the same job. The default is 10 minutes. The inputs are `event`,
`message`, `cell`, and `item_key`, and for a job or a run also `job`, `build`, and `run`.

A failed build of a `varroa/` branch starts no task that opens a pull request. A task with [automatic follow-ups](agent-task-pull-requests.md#automatic-follow-ups) continues its own pull request.
A task with only a note still starts. The rule reads the source branch of the
run, then the branch of the run, then the branch of the job. Two limits apply:

- A job that a downstream trigger starts can have no branch in the record store.
  A failed build of that job can then start the task.
- The branch read looks at the newest 20 runs of a job. An older run with the branch
  is not read.

`debounce` and `spec.limits.runsPerDay` bound both cases.

### From a pipeline build

Call the step [`varroa.agentTask`](../config/agent-task-step.md). These limits apply:

- One step of a build starts one run. For a busy task, the step makes at most 10 attempts.
- The task is in the Tenant of the job, or its Tenant
  [exports it](../config/cross-tenant-pipelines.md#export-an-agent-task).
- The concurrency policy `Replace` acts as `Skip`.
- A run gets the commit of the build only from the `workspace` repository.

### Limits and skipped runs

A start that a limit stops is a run in the state `skipped`. The
[runs of an agent task](agent-task-runs.md#limits-and-skipped-runs) give each reason.

## How a run ends

The states and the error codes of a run are in
[the runs of an agent task](agent-task-runs.md#how-a-run-ends).

## What a run can call

A run calls the MCP endpoint of Varroa as the principal of its task. The egress
gateway adds a session token to each call. The program in the image adds none.

| Tool | Condition |
|---|---|
| Read tools, except `get_agent_task_run` | `spec.dataSharing` shows the data. At `none`, the run gets none. |
| `read_repo_file` | The task has a `workspace`. The tool reads that repository at the commit of the run. |
| `post_note`, `open_issue`, `send_webhook`, `post_review` | `spec.outputs` declares the output. |
| `run_pipeline`, `restart_run`, `scan_multibranch` | An administrator [granted](#grant-unattended-writes) the tool, and the run is not for a fork. |

Each other tool is absent from the list, and a call of it answers an error. No
approval changes that. A probe run gets the read tools only.

The run keeps the rules of its start. A later edit of the task does not change
them. The session token stops with the run. It also stops when the task or its
`Tenant` object is deleted or replaced, or when the task is not accepted.

### Outputs

`spec.outputs` of the task decides. The settings of a Tenant agent have no effect.

| Output | Tool | Result |
|---|---|---|
| `notes` | `post_note` | One note on a run or a job of the Tenant. |
| `issues` | `open_issue` | An issue in `outputs.issues.repo`, with each label of `outputs.issues.labels` (at most 16). `outputs.issues.forge` is `github` or `gitea`. |
| `webhook` | `send_webhook` | One signed message to the [completion webhook](../operations/notifications.md) of the Tenant, with the event `agent_task.message`. |
| `review` | `post_review` | One comment review on the pull request that started the run. |

`post_review` takes `body` (at most 16 KiB) and `comments` (at most 30). Each
comment has `path`, `line`, and `body` (at most 4 KiB). The task cannot select
the pull request. The review never approves and never requests changes. When the
forge refuses a line comment, the review holds the comments as text. A run posts
one review. After `operator_timeout` or `outcome_unknown`, the review can exist, and the run cannot post again.

A run can open 10 issues, send 50 webhook messages, and write one note. A call above
the limit of `open_issue` or `send_webhook` answers `output_limit` and sends
nothing. A repeated `post_note` returns the first note. A failed call counts only
when its result is not known.

Each output adds an event to the activity feed: `agent_task.note_posted`,
`agent_task.issue_opened`, `agent_task.webhook_sent`, or `agent_task.review_posted`.

With `outputs.pullRequest`, the commits of a run can become one draft pull request.
A person approves it. See [The pull request of an agent task](agent-task-pull-requests.md).

## Cancel a run

Send `POST /api/v1/pipelines/{tenant}/tasks/{task}/runs/{run}/cancel`, or use the
MCP tool `cancel_agent_task_run` with `tenant`, `task`, `run`, and the optional
`namespace`. You need write on the Tenant. The route also cancels a run of a task
that is not accepted. It answers 409 for a run that ended.

Only a person or an API key can cancel a run. No agent session can use the tool,
also with an approval.

A cancel of a run that waits for an approval denies the approval. While an approver
opens the pull request, the cancel answers 409. While a granted run opens its pull
request, the run ends as `completed` when the forge accepts it.

Each start by hand and each cancel adds one `agent_task.run_requested` event to
the activity feed. The other triggers add none.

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

Both writes answer 422 for a reach entry with a forge credential of the Tenant.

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
grants it, on the tab **Tasks** of `/agents` or with the API.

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
  workspace, the triggers (also a new one), the reach, the outputs, `dataSharing`, or `unattended`.
- A new task or a new Tenant with the same name.

The grant state is then `SpecChanged`. Review the task and grant it again. A
change of `limits` or `enabled` keeps the grant.
