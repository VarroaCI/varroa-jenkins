# Cross-Tenant Pipelines

A cross-tenant call reaches its target only through Varroa. The core `build` step cannot cross
a tenant boundary; it starts a job in the same tenant only. The `varroa` global variable carries
every cross-tenant call, and Varroa checks the target tenant's export grant on each one.

A call inside one tenant needs no export, even when the two jobs sit on different
[slots](../operations/tenant-slots.md). A `build job:` step that waits cannot wait on another
slot's run, so `varroa.build` is the supported waiting call there. Roll the recorder image before
the plugin image: the recorder accepts the forwarded key before the plugin sends it.

## The varroa global variable

`varroa` exposes eight entry points. A cross-tenant call resolves the target tenant's own cell,
on the core or on a member cluster.

| Call | Returns | What it does |
|---|---|---|
| `varroa.build(tenant:, job:, params:, wait:, propagate:)` | a run handle | starts a build and, by default, waits for it |
| `varroa.lastSuccessful(tenant:, job:)` | a run handle, or `null` | reads the last successful run |
| `handle.copyArtifact(path:, target:)` | the copied file's path | copies one artifact from a run the caller already holds a handle for |
| `varroa.lock(name:, tenant:, timeout:) { ... }` | the block's return value | acquires a fleet lock around the block |
| `varroa.summary(text)` | nothing | attaches one line of text to the calling run |
| `varroa.cache(name:, key:, paths:, ...) { ... }` | the block's return value | restores a dependency cache before the block and saves it after; see [Build cache for pipelines](build-cache.md) |
| `varroa.hashFiles(globs...)` | a SHA-256 in hex | hashes the matched files for a cache key; see [Build cache for pipelines](build-cache.md) |
| `varroa.withSecrets(role:, secrets:, engine:) { ... }` | nothing | gives the block values of the secrets engine; see [Secrets in a pipeline](pipeline-secrets.md) |

### Start a build on another tenant

```groovy
def run = varroa.build(
    tenant: 'platform',
    job: 'release',
    params: [version: '1.4.0'],
)
echo "Started ${run.tenant}/${run.job}, result: ${run.result}"
```

`params` takes text, booleans, and numbers. The step sends each value as text, and the target job
reads it with its own parameter definition. Any other value, such as `null`, a list, a map, or a
password parameter, fails the step before a build starts. The message names the parameter.

`wait` defaults to `true`. A waiting call fails when no target run appears within 24 hours, and
logs a warning at 10 minutes. A queued or running target run has no bound. Wrap the call in the
core `timeout` step for a shorter bound:

```groovy
timeout(time: 15, unit: 'MINUTES') {
    varroa.build(tenant: 'platform', job: 'release')
}
```

`propagate` defaults to `true` and fails the caller's build when the target run does not
succeed. A run the record store refuses ends `TRIGGER_FAILED`, and the failure names the
refusal code, such as `(FENCED: <text>)`. The target job also refuses
[a wrong parameter](../tutorials/run-operations.md#start-a-build-with-a-wrong-parameter).
Set `wait: false` to fire and move on: the handle starts in state `pending`. `handle.refresh()`
reads the current state into a new handle and does not change the old one. Assign the result to
read it:

```groovy
def run = varroa.build(tenant: 'platform', job: 'release', wait: false)
run = run.refresh()
echo "Platform release state: ${run.state}"
```

A build cannot start while the slot of the target job has no cell. It also cannot start for about
30 seconds after the caller's own tenant moves or changes its size. The step then writes `did not
start yet` and the reason to the build log, and it tries again. It fails after 24 hours. With
`wait: false`, the step returns only after Varroa accepts the build. Each call starts at most one
build.

A target job can move to another cell before its build starts, for example when its cell is lost. A
waiting step then sends the trigger to the new cell. With `wait: false`, no step waits, so that
build does not start, and `handle.refresh()` fails with `NOT_READY`. When the lost cell already
queued the build, the run ends `INTERRUPTED`, and a waiting step fails.

### Read the last successful run

```groovy
def last = varroa.lastSuccessful(tenant: 'platform', job: 'release')
if (last != null) {
    echo "Platform's last release: ${last.buildNumber}, result ${last.result}"
}
```

`lastSuccessful` returns `null` when the job has never succeeded. A refused grant fails the step.
When an operator deletes a `Tenant` and creates it again, `lastSuccessful` skips each run of the
deleted object.

### Copy an artifact from another tenant

```groovy
def run = varroa.build(tenant: 'platform', job: 'release')
run.copyArtifact(path: 'dist/app.tar.gz', target: 'artifacts/app.tar.gz')
```

A cross-tenant artifact read needs the S3 blob tier. Set `recordStore.blobs.mode` to an S3
driver, and give the agent egress to the blob endpoint. A Postgres blob tier answers with an error
naming the setting to change.

### Acquire a fleet lock

```groovy
varroa.lock(name: 'deploy-prod', timeout: 300) {
    sh 'deploy.sh'
}
```

The block runs only after the lock is held. The lock releases when the block ends, on success,
on failure, or on abort. Add `tenant:` to take a lock that another tenant owns:

```groovy
varroa.lock(name: 'deploy-prod', tenant: 'platform') {
    sh 'deploy.sh'
}
```

A declarative pipeline calls the `varroaLock` step. It takes the same `name`, `tenant`, and `timeout` arguments. In `options`, it holds the lock for the whole pipeline:

```groovy
pipeline {
    agent any
    options {
        varroaLock(name: 'deploy-prod', timeout: 300)
    }
    stages {
        stage('Deploy') {
            steps {
                sh 'deploy.sh'
            }
        }
    }
}
```

A cell has no `lock` step. The `label`, `quantity`, and `inverse` arguments have no fleet lock equivalent.

See [The fleet lock](#the-fleet-lock) for the full contract.

## The run handle

`varroa.build` and `varroa.lastSuccessful` return a run handle. It carries `runId`, `tenant`,
`job`, `buildNumber`, `state`, `result`, `startedAt`, `endedAt`, `url`, and `artifacts`.

| `state` | Meaning |
|---|---|
| `pending` | Varroa accepted the request; the target build has not started |
| `queued` | the target build is queued |
| `running` | the target build is running |
| `completed` | the target build finished |
| `interrupted` | the target build was marked interrupted |
| `duplicate` | the target build is a [duplicate run](../operations/build-records.md#a-duplicate-run); another run of the same job gives the outcome |

A waiting `varroa.build` call fails on `interrupted` and on `duplicate`, whatever `propagate` is.
The record store never marks a `varroa.build` run as a duplicate of another run of the same
revision. Two calls on one job and one revision both build, whatever their parameters.

## Declare an upstream trigger

A job can start automatically after another tenant's job finishes. Declare a `varroaUpstream`
trigger in the job's items YAML entry:

```yaml
- kind: pipeline
  name: integration
  triggers:
    - varroaUpstream:
        tenant: platform
        job: release
        result: SUCCESS
  definition:
    script: echo integration
```

A `Jenkinsfile` `triggers {}` block also works, but only the items form
[survives a cell restart](items.md#schedule-a-job).

`result` is a threshold: `SUCCESS`, `UNSTABLE`, or `FAILURE`. The default is `SUCCESS`, meaning
this result or better. A job declares one `varroaUpstream` trigger. A job that needs
two producers calls `varroa.build` from each producer's pipeline instead.

The trigger reaches the subscriber job's home slot. When that slot has no cell, or when the job
moves to another cell before the build starts, Varroa sends the trigger again. It stops 24 hours
after the producer run completed. Each producer run starts at most one build of the job. When a lost
cell already queued the build, the run ends `INTERRUPTED`. Run it again from its build page.

A new trigger goes live only after the subscriber's cell exports its schedules, within ten
minutes. A producer run that completes before that export starts no subscriber build. A
[duplicate run](../operations/build-records.md#a-duplicate-run) of the producer starts no
subscriber build.

## The export grant

A tenant exports nothing by default. Grant another tenant access on the producing tenant's
`Tenant`:

```yaml
apiVersion: varroa.dev/v1alpha1
kind: Tenant
metadata:
  name: platform
spec:
  namespaces: ["tenant-platform"]
  pipelines:
    profile: jenkins-lts
    agentNamespace: tenant-platform
    exports:
      - job: "release/*"
        callers: ["payments", "search"]
      - locks: ["deploy-prod", "staging-*"]
        callers: ["payments"]
```

Each entry names exactly one of three kinds, a `job` glob, a `locks` glob, or a list of `tasks`, plus
`callers`, the Tenant names allowed to use it. `callers` is required and holds at least one Tenant name. A `job` glob matches the tenant's own job paths. A `locks` glob matches
the bare names of the tenant's own locks. Three metacharacters apply: `*` matches any characters
except `/`, `**` crosses `/`, and `?` matches one character.

An `exports` edit reaches the enforcing record store within one reconcile tick.

An ungranted call fails with a message that starts "cross-tenant triggers go through Varroa."

### Export an agent task

With [agent tasks](../agents/agent-tasks.md) on, a tenant can export a task to other tenants:

```yaml
    exports:
      - tasks: ["review"]
        callers: ["payments"]
```

- Each name in `tasks` is the exact name of a task. A pattern grants nothing.
- The export gives the state and the result of the task run to each job of each named tenant. The
  `jobs` list of the task does not limit the jobs of another tenant.
- The task still needs a trigger of the type `pipeline`.
- When a task has access to secret data, export it only to the tenants that can get its result.
- The end of an export stops new starts. A task run that already started continues, and its build gets
  the result.
- The exporting tenant must be on the core cluster.

A build that names a task with no export to its tenant gets `TASK_NOT_AVAILABLE`. That build gets the
same answer for a task that does not exist. The step takes the task as
[`varroa.agentTask(task: 'platform/review')`](agent-task-step.md).

With agent tasks off, the dashboard and the API do not show the task exports of a `Tenant`, and they
refuse a change of them. A save of another field keeps them. The API also refuses the removal of
`pipelines` while they exist.

During an upgrade, store no task export before each BFF replica runs the new version. An older replica
shows the entry with no task, and a save without that entry removes the export.

## The dependency edge

A job's page shows its declared upstream and downstream cross-tenant relationships on the
**Triggers** card, as an **Upstream** row and a **Downstream** row. Each row names the other
tenant, the other job, and the result threshold, and marks a row **grant missing** when the
producer has not exported the job.

The API carries the same data:

```json
"dependencies": {
  "upstream":   [{"tenant": "platform", "job": "release", "jobPath": "platform/release", "result": "SUCCESS", "granted": true, "lastRun": {"tenant": "platform", "jobPath": "platform/release", "runId": "0196f6b2-0000-7000-8000-000000000001", "buildNumber": 12}}],
  "downstream": [{"tenant": "search", "job": "rebuild", "jobPath": "search/rebuild", "result": "SUCCESS", "granted": false}]
}
```

`job` is the name in the other tenant's folder. `jobPath` is the full job path, and each row
links to it. `lastRun` is the newest history run on the edge within 30 days. A [duplicate run](../operations/build-records.md#a-duplicate-run) is never the `lastRun`. It is absent when no such
run exists.

## Run links

A run that another run started names that run as its **Triggered by** link. The build page
shows the link in the **Run links** card. A build that the run started appears under
**Downstream**, newest first. The first 20 downstream runs come with the run. Read the rest
with `GET /runs/{run}/downstream`, which takes `limit` and `cursor`.

The recorder links a run only to an upstream run that the recorder itself triggered, or to a run of the same tenant. A build that names another upstream run gets no **Triggered by** link.

A link to a run that the reader may not read keeps the tenant name alone. It has no job path,
run id, or status. `get_run` carries the same `upstream` and `downstream` fields.

## The fleet lock

Each tenant owns a lock namespace. `varroa.lock` names a lock with two arguments:

| Argument | Meaning |
|---|---|
| `name` | the bare lock name, with no `/` |
| `tenant` | the tenant that owns the lock. Omit it for the caller's own tenant. |

A caller takes another tenant's lock only when that tenant
exports the name under `locks`.

The lock list shows each lock as the owner tenant, a `/`, and the bare name. A controller tenant
is `<namespace>/<controller>`, so its lock `deploy-prod` shows as `tenant-pay/ci/deploy-prod`.

Inside the block, `varroa.lock.name` reads the bare name, and `varroa.lock.tenant` reads the owner
tenant. Both read `null` outside a block.

The step handles each recorder refusal as follows.

| Reason | Step behavior |
|---|---|
| `FENCED`, `CROSS_TENANT`, `NOT_HOME`, `INVALID_NAME`, `RUN_ENDED` | fails the build with the recorder's message, on an acquire or a renew. A renew failure also stops the block. `RUN_ENDED` answers an acquire for a run that already ended. |
| `NOT_READY`, `THROTTLED` | keeps polling, because the refusal is temporary |

A lock moves through three states.

| State | Meaning |
|---|---|
| `held` | one run holds the lock |
| `waiting` | runs wait for the holder; a row leaves when its run ends |
| `releasing` | the holder's run was marked interrupted (the move takes at most one minute); the lock is not yet free |

A lock leaves `releasing` when the holder's run reaches a terminal state, when the operator
confirms the holder's cell instance gone, or on a
[force release](../tutorials/run-operations.md#fleet-locks). After a move, the old pod is confirmed once gone. A
`releasing` lock blocks every other caller. A Jenkins restart inside its pod fires neither event.
Restart that cell to release the lock.

### Fencing tokens

Each acquire mints a fencing token, a number that increases fleet-wide. The block reads it as
`varroa.lock.token` or `$VARROA_LOCK_TOKEN`.

Use the token to protect a resource the lock guards, such as a deployment target:

```groovy
varroa.lock(name: 'deploy-prod', timeout: 300) {
    sh 'deploy.sh --fence-token "$VARROA_LOCK_TOKEN"'
}
```

`deploy.sh` stores the highest token it accepted and refuses a lower one. A holder can lose its
lock without knowing it, after a network partition. Its late write carries the old, lower token,
so the target refuses it.

After a Jenkins restart, the block waits up to 5 minutes for the recorder to confirm the lock. A
lost or unconfirmed lock stops it. An agent process the block started runs until its step stops.

## Step failures

A failed call fails its step with `<step>: <code>: <text>`.

| Code | Cause |
|---|---|
| `UNAVAILABLE` | a hop did not answer |
| `NOT_FOUND` | unknown run or artifact path, or a run of a deleted `Tenant` object with the same name |
| `INTERNAL` | any other recorder fault |
| `INVALID_KEY` | the record store holds a run for this call that the call did not start. Run the pipeline again. |
| a veto reason, for example `CROSS_TENANT` | a refusal; the text is the veto message |

## Timeout budgets

Each of four hops carries its own timeout. Each hop's budget is shorter than the one outside it.

| Hop | Variable | Default |
|---|---|---|
| the plugin's connect | `VARROA_CROSSTENANT_CONNECT_TIMEOUT_MS` | 1000 ms |
| the plugin's read | `VARROA_CROSSTENANT_READ_TIMEOUT_MS` | 10000 ms |
| the mite's wait for a response | `VARROA_CROSSTENANT_MITE_TIMEOUT_MS` | 9000 ms |
| the gateway's wait for the record store | `VARROA_CROSSTENANT_GATEWAY_TIMEOUT_MS` | 8500 ms |

Raise the outer budget before an inner one. Varroa logs a warning when a budget is not shorter
than the budget inside it.

The mite waits at most 9000 ms. The mite's loopback listener stops each reply after 10 seconds,
so a longer wait loses the reply. A larger value logs one warning, and the mite uses 9000 ms. The mite counts the wait from the moment it receives the request.

## Placement requirement

Every cross-tenant call needs a cell role: the calling controller must carry a placement record
naming its tenant. A controller with no placement record is refused before Varroa checks any
grant.
