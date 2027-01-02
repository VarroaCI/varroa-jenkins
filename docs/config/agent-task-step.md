# Agent Tasks in a Pipeline

`varroa.agentTask` runs one [agent task](../agents/agent-tasks.md) from a build and waits for its
result. The wait uses no executor or agent pod.

## Before you start

- The administrator enables agent tasks (`agentTasks.enabled`) and the record store.
- The job runs on a core cluster cell.
- The task is in the Tenant of the job, or its Tenant
  [exports it](cross-tenant-pipelines.md#export-an-agent-task) to that Tenant.
- The task has a trigger of the type `pipeline`. Its `jobs` list holds the path of the job
  below the folder of its own Tenant. An empty list permits each job of that Tenant.
- The durability level of the job is `MAX_SURVIVABILITY`, the default of Jenkins.

```yaml
spec:
  triggers:
    - type: pipeline
      jobs: ["shop/*"]
```

## Call the step

```groovy
def review = varroa.agentTask(task: 'review', inputs: [pr: env.CHANGE_ID])
echo "Verdict: ${review.result?.verdict}"
```

A declarative pipeline needs a `script` block:

```groovy
script { echo varroa.agentTask(task: 'review').state }
```

| Argument | Default | Rule |
|---|---|---|
| `task` | none | Required. The name of a task of the Tenant, or `<tenant>/<task>` for an exported task. |
| `inputs` | empty | At most 16 keys and 4096 bytes, with no NUL in a name or value. A value is text, a number, or a boolean. The task gets text. |
| `wait` | `true` | The step waits for the end. With `false`, it [continues after the start](#continue-while-the-task-runs). |
| `propagate` | `true` | A task run that does not complete [fails the step](#know-the-end-states). |

Varroa takes the revision from the build, and the task names
its credentials. Put no secret value into `inputs`: each reader of the task run sees it.

Each call in `parallel` and each try of `retry` starts its own task run.

## Wait for a busy task

`spec.limits.concurrency` limits the runs of a task at one time, by default one. When the task
is busy, the step waits:

- 60 seconds after a skip for `concurrency` or `sandbox_unavailable`, it makes a new attempt. The build
  log shows each one.
- After 10 attempts of one step call, the start is `skipped`.
- A build has at most 200 attempts. The next one fails with `CAPPED`.
- Builds that wait have no order.
- `wait: false` and each other skip reason give no new attempt.

## Continue while the task runs

With `wait: false`, the step returns the handle when the task run starts. `join()` waits for the end
and returns a new handle.

```groovy
def review = varroa.agentTask(task: 'review', wait: false)
// other work
echo "Verdict: ${review.join().result?.verdict}"
```

- A started task run outlives its build, also after an abort, unless a join takes effect. The ended
  build page shows it below its stage or in **Tasks outside a stage**, and counts the live ones.
- An abort or a `timeout` in `join()` cancels the task run only after the join took effect.
- `join()` has no `propagate` argument. A script can wrap it in `catchError`.

## Read the handle

| Field | Value |
|---|---|
| `runId` | The task run id. |
| `task`, `tenant` | The task name and its Tenant. |
| `state` | The task run state. |
| `exitCode` | The exit code of the command, or null. |
| `skipReason`, `errorCode` | The cause of a skip or a failure, or null. |
| `result` | The content of `result.json`, or null. |
| `resultOmitted` | `too_large` or `too_deep` when `result` is absent, or null. |
| `pullRequestUrl` | The pull request of the task run, or null. |
| `url` | The task run page, or empty. |
| `startedAt`, `endedAt` | The task run times, as text, or null. |

`refresh()` returns a new handle with the present values. A handle survives a Jenkins restart.

## Know the end states

With `propagate: false`, a step that waits returns the handle in each state. With `propagate: true`,
and for `join()`:

- `completed`: the step returns the handle.
- `failed`: the step fails with its exit code and error code.
- `skipped`: the step fails with the skip reason.
- `expired`: the step fails, because no person approved in time.
- `cancelled`: the step is aborted, and the build gets `ABORTED`.

With `wait: false`, the step also returns the handle of an ended task run. Only `skipped` follows
`propagate`.

A refused start fails the step for both values of `propagate`. A person approves, which can
take hours. Set a `timeout`.

An abort or a `timeout` cancels a task run that the build waits for. After a Jenkins restart, the
wait continues, also on another cell.

## Watch the task run

On the [build page](../agents/agent-task-runs.md#the-task-runs-of-a-build-on-its-page), the stage of
the step shows the live state of its task runs. With read access to a task run, select
the stage for the exit code, the result, and **Open the task run**. For an approval, a bar shows
**Approve** and **Deny** to a person with write permission on the task Tenant. When the page
shows a live task run, **Cancel** asks first and requests the cancel of the waited task runs.

## Write a result

The command of the task writes `/varroa/out/result.json`. Varroa does not check its form. Agree on it
with the task author:

```json
{"verdict": "changes", "summary": "One defect", "findings": [{"file": "cart.go", "line": 12}]}
```

- **Do not write secret data to `result.json`.** Varroa does not search it.
- When a task has access to secret data, list only the jobs that can get its result in `jobs`. The
  list does not limit an export.
- The result stays with the build record.
- Treat the result as text from an unknown author. Never give it to `evaluate` or a shell command.

## Examples

### A review gate

```groovy
stage('Review') {
    def review = varroa.agentTask(task: 'review', inputs: [pr: env.CHANGE_ID])
    if (review.result?.verdict != 'pass') {
        error "Changes: ${review.result?.summary}"
    }
}
```

### A fix loop after failed tests

```groovy
def failed = true
for (int round = 1; failed && round <= 3; round++) {
    node('go') {
        checkout scm
        failed = sh(script: 'go test ./...', returnStatus: true) != 0
    }
    if (failed) {
        def fix = varroa.agentTask(task: 'fix', inputs: [round: round], propagate: false)
        if (fix.state != 'completed' || fix.pullRequestUrl) {
            break
        }
    }
}
if (failed) {
    error 'The tests fail'
}
```

The loop stops when the task opens a pull request, because the fix is on another branch. A build
of that branch starts the task only as a [follow-up](../agents/agent-task-pull-requests.md).

### A release phase

```groovy
def notes = varroa.agentTask(task: 'release-notes', inputs: [version: params.VERSION])
input message: "Publish ${params.VERSION}?\n${notes.result?.summary}"
```

### A fan-out across repositories

Each service is a Tenant that exports `update`.

```groovy
def updates = ['cart', 'search'].collectEntries { service ->
    [service, { varroa.agentTask(task: "${service}/update", inputs: [version: params.VERSION]) }]
}
parallel updates
```

## Correct a refused start

| Cause in the build log | What to do |
|---|---|
| Agent tasks are off | The administrator sets `agentTasks.enabled`. |
| No run id | Start the job through Varroa on a cell. |
| Durability | Set it to `MAX_SURVIVABILITY`. |
| `state-dropped` | The build read a secrets engine value. Start the task earlier, or in another build. |
| `state-cap` | Make the build state smaller. |
| `foreign-run` | Another cell owns the build. Read it there. |
| `TASK_NOT_AVAILABLE` | Check the name, the state, and the `jobs` list of the task. Ask the owner of a task in another Tenant for an export. |
| `FORK` | Start the task from a branch of the repository. |
| `BUILD_CLASS_UNKNOWN` | Varroa cannot prove the [source of the build](#the-source-of-the-build). |
| `FOLLOW_UP_NOT_ALLOWED` | Add the cause `pipeline` to the task follow-ups, or use another branch. |
| `NOT_CORE` | Move the Tenant to a core cluster cell. |
| `CAPPED` | The build has 200 attempts, or the task run has 16 joins. Use a new build. |
| `NOT_READY` or `UNAVAILABLE` for two minutes | The limit covers a whole start or first `join()`, also a slow save or checkpoint on the cell. Start the build again. `NOT_READY`: the recorder cannot serve the step yet: the build state is not stored, or another cell instance owns the build. `UNAVAILABLE`: the recorder is away, or the gateway is at its limit. While the step polls, only a continuous `NOT_READY` has this limit, and `UNAVAILABLE` keeps it polling. The task run end or a permanent refusal still ends the wait. |

### The source of the build

A branch job needs no change. A plain job with its Jenkinsfile in Git needs:

- one remote, with no refspec
- one literal branch, such as `*/main`
- no extension that changes the revision

Otherwise, use a multibranch job. A replay from the Jenkins page starts no task. Use **Replay** on
the build page.

## Related pages

- [Agent task images](../agents/agent-task-images.md)
- [Secrets in a pipeline](pipeline-secrets.md)
