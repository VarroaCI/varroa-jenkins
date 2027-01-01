# The runs of an agent task

A run is one start of an agent task. The run list of a task shows each run, and each
run has a state. A skipped start is also a run.

## Limits and skipped runs

A start that a limit stops is a run in the state `skipped`. Its `skipReason`
gives the cause.

| Reason | Cause |
|---|---|
| `kill_switch` | The [kill switch](assistant.md#budgets-and-the-kill-switch) of the assistant is on. |
| `runs_day` | The task has `runsPerDay` runs in this UTC day. A skipped run does not count. |
| `sandbox_unavailable` | No sandbox can start for the Tenant. |
| `fork` | The event is of a pull request from a fork. |
| `not_permitted` | The author of the comment has no write permission on the repository, or no credential of the Tenant can read that permission. |
| `concurrency` | The task has `concurrency` running runs, and the policy is `Skip`. |
| `not_own_pull_request` | A follow-up names a pull request that the task cannot change. See [ask for changes](agent-task-pull-requests.md#ask-for-changes). |
| `pull_request_closed` | A follow-up names a pull request that is closed or merged. |
| `pull_request_busy` | A run works on the pull request, or a run waits for an approval on it. |
| `follow_up_limit` | The task used its three automatic rounds on the pull request. A person must ask for the next change. See [automatic follow-ups](agent-task-pull-requests.md#automatic-follow-ups). |

With the policy `Replace`, the new run cancels the oldest running run. A run that
waits for an approval does not count as a running run.

A task that is disabled or not accepted at the check gets no run and no skipped run.

## How a run ends

The agent runner starts the sandbox, watches the run, and stops the sandbox at the
end. When the agent runner restarts, a replica continues the run in less than one minute.

| State | Cause |
|---|---|
| `completed` | The command ended with the exit code 0. |
| `failed` | The `errorCode` of the run gives the cause. |
| `cancelled` | A person cancelled the run, a new run replaced it, or the kill switch is on. A denied pull request and a deleted or replaced task or Tenant also cancel the run. A cancel that arrives while an update pushes does not stop the merge. The run then ends as `completed`, or as `cancelled` when the answer is a conflict. |
| `waiting_approval` | The command ended, and a person must approve the [pull request](agent-task-pull-requests.md). The sandbox is stopped. |
| `expired` | No person approved the pull request before `approvalExpiry`. |

| `errorCode` | Cause |
|---|---|
| `start_failed` | The sandbox did not start in 10 minutes, or [no worker was free](agent-task-install.md#size-the-workers) in that time, or a new try cannot repair the error. Examples are an image that the worker cannot pull, a sandbox that crashes, and a task larger than each worker. The message gives the error. |
| `exit_nonzero` | The command ended with another exit code. `exitCode` holds it. |
| `deadline` | The run reached `spec.limits.timeout`. The time counts from the start check, so it includes the wait for a worker. |
| `bundle_refused` | Varroa refused the commits of the run. The message starts with the code. See [the rules](agent-task-pull-requests.md#the-rules-for-a-bundle). |
| `branch_moved` | Another person pushed to the branch of the pull request. The commits of the run are not on it. |
| `base_changed` | The pull request has another target branch. The commits of the run are not on it. |
| `branch_gone` | The branch of the pull request is gone. The commits of the run are not on it. |
| `pull_request_closed` | The pull request is closed or merged. The commits of the run are not on it. |
| `forge_failed` | The forge, its credential, or the size of the repository stopped the pull request. |
| `finish_failed` | A fault of Varroa stopped the pull request. |
| `sandbox_lost` | The sandbox sends no reports. |
| `lease_lost` | An administrator turned off agent tasks during the run. |

The sandbox reports to Varroa during the run. After 90 seconds without a report,
Varroa examines the sandbox. A sandbox that is gone or crashed ends the run. After
5 minutes without a report, the run ends in each case.

The [kill switch](assistant.md#budgets-and-the-kill-switch) cancels each running
run in some seconds. A disabled task keeps its running run.

The run list shows the [usage file](agent-task-images.md#what-varroa-reads) of the
image. No budget uses its values.

## The runs of one pull request

A run that opens a pull request keeps the number of the pull request. The run list
of a task takes the query `pullRequest` with the number. It returns only the runs of
that pull request, and it includes the skipped runs of that number. A value that is
not a number of 1 or more answers `400`.

Each run in the list has the field `pullRequestNumber`. The field is absent when the
run opened no pull request.

A run that changes an open pull request has the field `followUp`. It holds `cause`
(`request`, `update`, `conflict`, or `build_failed`), `round`, and `head` after a push.
The field `round` is absent for a skipped run. The field `head` is absent when the run
pushed nothing.

A request or a run with a part that this version does not know starts no run and gets
no sandbox. Upgrade the release in the order that [the install page](../install/helm-install.md)
gives.

## A run that a build starts

The [pipeline step](../config/agent-task-step.md) starts a run from a build. Such a
run has the field `startedBy`. The field is in the run list, in the run detail, and in
the session of the run. Your right on the build decides its content.

| Your right | `startedBy` |
|---|---|
| You can read the build. | `tenant`, `job`, `runId`, `buildNumber`, and `url`. It also holds `ref` and `commit` when the run checks out the commit of the build. |
| You cannot read the build. | `tenant` |

A person or a build can cancel a run or deny its pull request. The fields
`cancelledBy` and `resolvedBy` hold the name of the person. For a build, they hold
the same object as `startedBy`, or `run:<tenant>` when you cannot read the build. The
field `url` is absent when the installation has no dashboard address.

`GET /runs/{run}` and the tool `get_run` give the task runs of a build in
`agentTasks`. The field is absent when there is nothing to show. Each entry has one
of two levels:

- **Full.** You can read the tenant of the task. The entry also holds the address of
  the task run when the installation has a dashboard address. The exit code, the result file, the pull request, the end time, the
  canceller, and the reason of a skip or a failure are present only when the task run
  has them.
- **Short.** You cannot read the tenant of the task. The entry holds `stepId`,
  `attempt`, `stageId`, `task`, and `state`. Each reader also gets this entry for a
  start that has no task run. Its state is then `pending` or `start_lost`.

A task run gives no entry when it is older than the present Tenant object of its name,
or when Varroa cannot check your right now. The answer does not tell you that an entry
is absent.

An entry gives no right on the task run. The program in the sandbox writes `result`,
so handle it as data. An assistant session below the data level `logs` gets no
`result`. The session of another task gets `task` and `state` alone.

## The task runs of a build on its page

The build page shows the entries of `agentTasks`. A build with no entry shows no task run.
A step can make new attempts, and each attempt is an entry. No part of the page shows a skipped
attempt when its step has a later attempt. Each other attempt counts as a task run of the page,
also an earlier one that failed or was cancelled.

- **The stage.** The **Pipeline** card marks a stage that has a task run, and it shows the
  state of each run below the state of the stage. A stage shows at most three states and
  the count of the others. After the build ends, a task run with the start mode `started` has a
  box below the stage. The box and the details show its state, and the stage node or the list
  row does not. The limit of three states and the count then apply to the task runs with no box.
- **The details.** Select the stage to see its task runs below the graph: the state, the
  duration, the exit code, the pull request, and the result. An attempt after the first one shows
  its number, for example `4, after 3 earlier attempts`. The page cuts a long result.
  It shows a number as the browser reads it, so give an exact large number as text.
  The link **Open the task run** shows the full run. To close the details, use the close
  button, or press `Escape` while the focus is in the details.
- **Tasks outside a stage.** This block shows each task run that no stage of the build holds.
- **A short entry** shows the name of the task and its state alone.

When a task run waits for approval, a bar at the top of the page shows the change and
its branch. The bar has no row for a short entry, or while the page cannot read the
approval. **Show the change** opens the commits and the changed files. You can approve or
deny on this page when you have write permission on the tenant of the task. Write
permission on the tenant of the build gives no right to answer.

While a task run is running or waits for approval, **Cancel** first asks you. It shows how
many task runs end and how many continue, and it gives no number for a short entry. For a
build with a task run, **Re-run**, **Replay**, and **Restart from stage** tell you that the
new build starts new task runs.

The page of a task run names the build in **Started by**, and in **Cancelled by** when a
build cancelled the run. The name is a link when you can read the build. If you cannot, the
line shows only the tenant of the build.
