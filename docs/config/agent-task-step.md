# Agent Tasks in a Pipeline

`varroa.agentTask` runs one [agent task](../agents/agent-tasks.md) from a build and waits for its
end. The build then reads the result. The wait uses no executor and no agent pod.

## Before you start

- The administrator enables agent tasks (`agentTasks.enabled`) and the record store.
- The job runs on a cell of the core cluster.
- The task and the job are in the same Tenant.
- The task has a trigger of the type `pipeline`. Its `jobs` list holds the path of the job
  below the folder of the Tenant. An empty list permits each job of the Tenant.
- The durability level of the job is `MAX_SURVIVABILITY`. This is the default of Jenkins.

```yaml
spec:
  triggers:
    - type: pipeline
      jobs: ["shop/*"]
```

## Call the step

```groovy
def review = varroa.agentTask(task: 'review', inputs: [pr: env.CHANGE_ID])
echo "The verdict is ${review.result?.verdict}"
```

A declarative pipeline calls `varroa.agentTask` in a `script` block:

```groovy
script { echo varroa.agentTask(task: 'review').state }
```

| Argument | Default | Rule |
|---|---|---|
| `task` | none | The required name of a task of the Tenant. |
| `inputs` | empty | At most 16 keys and 4096 bytes of names and values. A value is text, a number, or a boolean. The task gets text. A name or a value with a NUL character fails the step. |
| `wait` | `true` | The step waits for the end. With `false`, it [continues after the start](#continue-while-the-task-runs). |
| `propagate` | `true` | A task run that does not complete [fails the step](#know-the-end-states). |

The step refuses each other argument. It takes no repository, no revision, and no credential.
Varroa takes the revision from the build, and the task names its own credentials. Do not put a
secret value into `inputs`. Each reader of the task run can see them.

Two calls in `parallel` start two task runs. A task runs one time at once by default, and Varroa
skips the other start. Set `spec.limits.concurrency` of the task to permit more. A `retry` block
starts a new task run for each try.

## Continue while the task runs

With `wait: false`, the step returns the handle when the task run starts. `join()` waits for the end
and returns a new handle.

```groovy
def review = varroa.agentTask(task: 'review', wait: false)
// other work
echo "The verdict is ${review.join().result?.verdict}"
```

- A started task run outlives its build, also after an abort, unless a join takes effect.
- An abort or a `timeout` in `join()` cancels the task run only after the join took effect.
- `join()` has no `propagate` argument. It fails when the task run does not complete. A script can wrap
  it in `catchError`.
- One task run takes at most 16 joins.

## Read the handle

| Field | Value |
|---|---|
| `runId` | The id of the task run. |
| `task`, `tenant` | The name of the task and its Tenant. |
| `state` | The state of the task run. |
| `exitCode` | The exit code of the command, or null. |
| `skipReason`, `errorCode` | The cause of a skip or a failure, or null. |
| `result` | The content of `result.json`, or null. |
| `resultOmitted` | `too_large` or `too_deep` when Varroa left the result out, or null. |
| `pullRequestUrl` | The pull request of the task run, or null. |
| `url` | The page of the task run. |
| `startedAt`, `endedAt` | The times of the task run, as text. |

`refresh()` reads the task run again and returns a new handle. A handle stays valid after a
restart of Jenkins.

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

A refused start fails the step for both values of `propagate`. An approval can take hours. A
`timeout` block sets a limit.

An abort of the build, or a `timeout`, cancels a task run that the build waits for. After a restart
of Jenkins, the step continues its wait, also on another cell.

## Watch the task run

On the [build page](../agents/agent-task-runs.md#the-task-runs-of-a-build-on-its-page), the stage of
the step shows the state of its task runs. The state changes with no reload. Select the stage to see
the exit code, the result, and the link **Open the task run**. When a task run waits for approval, a
bar shows **Approve** and **Deny** to a person with write permission on the Tenant. While a task run
is live, **Cancel** first tells you that it cancels the task runs that the build waits for.

## Write a result

The command of the task writes `/varroa/out/result.json`. Varroa gives the content to the build as
data and does not check its form. Agree on the fields with the author of the task, for example:

```json
{"verdict": "changes", "summary": "One defect", "findings": [{"file": "cart.go", "line": 12}]}
```

- **Do not write secret data to `result.json`.** Varroa does not search the result for secrets.
- When a task has access to secret data, list only the jobs that can get its result in `jobs`.
- The result stays with the build record of the build that started the task.
- Treat the result as text from an unknown author. Do not give it to `evaluate` or to a shell command.

## Examples

### A review gate

```groovy
stage('Review') {
    def review = varroa.agentTask(task: 'review', inputs: [pr: env.CHANGE_ID])
    if (review.result?.verdict != 'pass') {
        error "The review asks for changes: ${review.result?.summary}"
    }
}
```

### A fix loop

A task proposes a fix after failed tests.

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

The loop stops when the task opens a pull request, because the fix is then on another branch. A build
of that branch can start the same task again only as a
[follow-up](../agents/agent-task-pull-requests.md).

### A release phase

A task writes the release notes, and a person approves them before the build publishes.

```groovy
def notes = varroa.agentTask(task: 'release-notes', inputs: [version: params.VERSION])
input message: "Publish ${params.VERSION}?\n${notes.result?.summary}"
```

## Correct a refused start

The message in the build log names the cause.

| Cause | What to do |
|---|---|
| Agent tasks are off | Ask the administrator to set `agentTasks.enabled`. |
| No run id | Start the job through Varroa on a cell. |
| Durability | Set the durability level of the job to `MAX_SURVIVABILITY`. |
| `state-dropped` | The build read a value of the secrets engine. Start the task before that read, or in another build. |
| `state-cap` | Make the state of the build smaller. |
| `foreign-run` | Another cell owns the build. Read the build there. |
| `TASK_NOT_AVAILABLE` | Check the name of the task, its state, and its `jobs` list. |
| `FORK` | Start the task from a branch of the repository. A pull request from a fork starts no task. |
| `BUILD_CLASS_UNKNOWN` | Varroa cannot prove the source of the build. See the next section. |
| `FOLLOW_UP_NOT_ALLOWED` | Add the cause `pipeline` to the follow-ups of the task, or use another branch. |
| `NOT_CORE` | Move the Tenant to a cell of the core cluster. |
| `CAPPED` | The build has 200 task runs, or the task run has 16 joins. Use a new build. |
| `NOT_READY` for two minutes | The record store did not get the state of the build. Start the build again. |

### The source of the build

A branch job needs no change. A plain job with its Jenkinsfile in Git starts a task only with this
configuration:

- one remote, with no refspec
- one literal branch, such as `*/main`
- no extension that changes the revision

Otherwise, use a multibranch job. A replay from the Jenkins page starts no task. Use **Replay** on
the Varroa build page.

### The first seconds

Varroa stores the state of the build before it starts the task, so a lost cell loses no task run.
The step fails when this takes two minutes.

## Related pages

- [Build an image for an agent task](../agents/agent-task-images.md)
- [Secrets in a pipeline](pipeline-secrets.md)
