# Cell Loss

A cell that dies takes its running builds with it. Varroa detects the loss, marks the lost builds,
and re-fires a build that was granted but never started.

Cell loss detection needs the [build record store](build-records.md). An install with the store
disabled marks nothing. A tenant that runs the
[pipeline mesh](pipeline-mesh.md) resumes a running Pipeline build instead, after that page's own
windows.

## Two signals make one fact

A stream loss alone is never proof: a network partition leaves a live Jenkins process running
builds. A dead stream only makes the operator reconcile sooner.

A pod read is proof. The operator writes the pod's unique identifier into
`Controller.status.cell.instance`. A pod that is absent, `Failed`, or `Succeeded` counts as no
pod; a `Running` or `Pending` pod does not. A [stopped cell](cells.md#stop-a-cell) keeps its pod
during the termination drain, and a build that ends in that time keeps its result. A build that still
runs when the pod exits is lost, unless the [pipeline mesh](pipeline-mesh.md) resumes it on another
cell. A failed read clears nothing, so an API outage never
reports a live cell as gone. The placement announcement names each confirmed instance and the
time its read proved it.

The operator ignores an items apply result from a replaced pod. A result that arrives while a pod read fails waits for the next successful read.

A confirmed loss reaches a mark in about 70 to 130 seconds. Without a confirmation the recorder
falls back to two fixed windows: five minutes for a run whose owning instance changed, and fifteen
minutes for a silent run on the current instance.

The operator keeps the replaced instance of each cell in `status.cell.previousInstance`, and
reports it in every announcement. A pod that rolls while the operator restarts, or while the
recorder is down, is still confirmed. The 70 to 130 seconds start at the next
accepted announcement.

The recorder also compares each announcement with the members it stored. A replaced or removed
member pod becomes an unconfirmed dead instance with the five-minute window. This covers two
rolls during one recorder outage, and a cell deleted while the operator restarts. The operator
reads a left cell until its old pod is gone. A pod that a later announcement names again leaves
the list.

The recorder refuses a late announcement from an old operator replica: a lower generation, a
pod it knows replaced, or an object that a new one of the same name replaced.

The recorder measures each window on its own clock, so a drifting cell clock moves none. A
heartbeat from an instance that no longer owns the run moves no window.

## The grace

```yaml
recordStore:
  cellLoss:
    confirmedGoneGrace: 30s
```

The grace is how long a confirmation waits before the recorder counts the instance gone. An empty,
unparsable, or non-positive value falls back to `30s`. The operator can clear its stored cell
instance on the tick a replacement pod appears. A zero grace would then interrupt a run the new
pod is about to adopt.

## What a user sees

A marked build reads `INTERRUPTED` on the build page and writes one `build.interrupted` row in the
activity feed. The reason names the signal that decided. A completion webhook also sends one `synthetic` delivery.

| Reason | Meaning |
|---|---|
| `cell-lost` | the operator read the cell pod and found none |
| `cell-rolled` | the cell's pod changed and the old instance stopped reporting |
| `tenant-moved` | the tenant moved and the old instance stopped reporting |
| `no-heartbeat` | the run was silent for fifteen minutes on a cell reported not alive |
| `resume-timeout` | the mesh claimed the run and the run did not come back |
| `resume-failed` | the mesh sent the resume and the only target pod failed it |
| `start-lost` | no start event arrived 75 minutes after the start mark |
| `heartbeat-lost` | the running build was silent for 60 minutes |

A `cell-lost` or `cell-rolled` mark can also name the cause of the pod change. Each pod delete
that the operator makes writes an activity row that names the deleted pod:

| Activity row | Written when | Cause |
|---|---|---|
| `cell.rolled` | the cell readiness rule deletes the pod | `MiteUnreachable` or `NotProvisioned` |
| `pod.replaced` | the operator deletes a boot-failed pod that lags the StatefulSet revision | `JenkinsBootFailed` |
| `pod.replaced` | a restart from the controller page, `POST /controllers/{namespace}/{name}/restart`, or `restart_controller` with no pending restart | `RestartRequested` |
| `pod.replaced` | a `restart` approval, also from `restart_controller` with a pending restart | `RestartApproved` |
| `pod.replaced` | a `force-restart` approval | `ForceRestartApproved` |
| `pod.replaced` | a brood operation with the verb `restart` | `BroodRestart` |

A restart can end its build as `cell-lost` or as `cell-rolled`, so both marks read the cause. At
the mark, the recorder reads the row of the pod that held the build. A delete of another pod of
the cell names nothing, also inside the same window. The recorder keeps the row's cause word, and
never the row's message. The build page,
`GET /runs/{run}`, and the `get_run` tool show it as `interruptedDetail`. A row that reaches the
record store after the mark adds nothing. A read that fails or takes more than two seconds adds
nothing, and the mark still ends the build.

The operator writes no row when it does not delete the pod itself. A plugin roll, a version roll,
and each other pod template change name no cause: the StatefulSet controller deletes the pod. A
node loss, an eviction, and a manual delete name no cause either. A node loss names
`MiteUnreachable` only when the cell readiness rule deletes the pod before Kubernetes does.

A `cell-lost` mark sends no cancel command: the pod is gone. A
fleet lock the lost run held is released on the same schedule. A pod read that proved its owner
gone ends the five-minute wait.

A mark that ends a running build also sets each stage that is still open to `ABORTED`, at the time
of the mark. A `start-lost` or `heartbeat-lost` mark does this too, so no stage of an ended build
shows as running. A later stage event from the build replaces that end. A late start event of a
`start-lost` build opens those stages again. When the build
completes, each stage that it did not end takes the build's end time. The stage reads `SUCCESS`
when the build succeeded, and `ABORTED` for every other result.

A `start-lost` mark sends no cancel and no retry: the build can still start and replace it.
A `heartbeat-lost` mark sends neither, and the build's own completion replaces it. A Jenkins restart
in the same pod sends it at boot. The mark also
ends a run on a dead cell when a stopped operator reports no liveness.

The other synthetic ends also set the build's pending commit status to `error`. A
`start-lost` or `heartbeat-lost` mark keeps the status pending. See
[Interrupted builds](commit-status.md#interrupted-builds).

The lost instance's agent pods keep running. A resume adopts a pod that ran a build step, so a
Running pod stays for about 41 minutes, or about 46 when no running cell holds the slot. A pod that is not Running goes within about four minutes. See
[Agent pod lifetime](tenant-pod-templates.md#agent-pod-lifetime).
After a mark that ends the run, its agent pods go within about one minute. The operator deletes
only the pods that the run's own state names. A `heartbeat-lost` mark releases no pods, because the
owner can still resume. Other pods keep the bounds above.

When the operator confirms the lost pod gone, it also deletes the instance's idle agent pods within a
few minutes. A pod that a stored build can still adopt stays.

## A controller with no cell role

A controller with no cell role keeps its Jenkins home on a volume. When its pod is replaced, Jenkins
on the new pod resumes each running Pipeline build from that volume. The build keeps its run identifier and
sends no new claim.

The recorder gives the run to the new pod when the placement announcement names that pod as the
controller's current pod. The first heartbeat, stage, or completion from the new pod moves the run.
The move also gives the run's fleet locks to the new pod. The gateway accepts the new pod's log and
completion facts at once. Before that announcement, the gateway and the recorder hold the new pod's
log and completion for at most one minute. An event from the replaced pod changes nothing after the move.
The announcement can come later, for example after an operator outage. The build record can then lack part of the log, the stages, the tests, and the artifacts.

A pod read of the replaced pod does not end such a build. Only `no-heartbeat`, after fifteen
minutes with no live pod, and `heartbeat-lost` end it. The same read does not finalize its log.

A build that marked its start can still sit in the queue that the new pod loads from the volume.
The new pod then claims it again. When the job's next build number on the volume is not above the
granted number, the build did not start. The claim then gives the run to the new pod with the same
number, and the build runs once. Any other build that marked its start and sent no start event
ends `start-lost` after 75 minutes, with no automatic retry. A queued build keeps every reason. A
cell build never moves this way, because a cell keeps its Jenkins home on ephemeral storage.

## The re-fire

A build can be granted and never start, because its cell dies first. Such a build writes no run
record, so no sweep can see it.

The recorder re-fires it on the tenant's current cell, with the same run identifier and intent key,
so the rebuilt run keeps its identity and its build number. Five rules gate it.

| Rule | Behavior when it fails |
|---|---|
| The owning cell instance is confirmed gone | no re-fire; a stream loss alone is never enough |
| The build carries no parameters | no re-fire; a person runs the build again |
| The tenant holds a live cell and cell instance | the re-fire retries every 60 seconds |
| The recorder has not re-fired this build | no second re-fire, ever |
| The build holds no start mark | no re-fire; the run ends `cell-rolled` or `start-lost` |

The second rule is permanent: Varroa stores no parameters for a build that never started, so a
re-fire would run the job with each declared default.

## A backstop fire during a cell roll

A backstop fire can reach a cell pod that still boots. The mite then waits up to five minutes for
its Jenkins before it sends the trigger. A trigger that still reaches no Jenkins fails with
`TRIGGER_UNREACHABLE`, and the backstop fires the occurrence again on a later round.

A re-fire waits until every earlier fire of the occurrence has failed, or until ten minutes have
passed since the last fire. It also waits until `cronGrace` has passed since the last fire. It goes to the job's home slot. The backstop re-fires one occurrence
at most three times. Any other failure code is permanent, so no round fires that occurrence again.

## Metrics

| Metric | Labels | Meaning |
|---|---|---|
| `recorder_cell_loss_confirmed_total` | `path` | runs marked from a confirmed loss |
| `recorder_intent_refired_total` | `outcome`, `reason` | re-fire outcomes |
| `recorder_cron_refired_total` | none | backstop re-fires of an unreachable trigger |
| `recorder_interrupted_marked_total` | `path`, `status` | every interrupted mark |
| `recorder_retry_skipped_total` | `reason` | automatic retries not published |
| `recorder_run_resume_total` | `outcome`, `reason` | mesh resume outcomes |
| `recorder_run_resume_timeout_total` | none | runs marked on a resume window |
