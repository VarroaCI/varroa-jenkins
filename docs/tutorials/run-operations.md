# Operate a Run

Hold a fleet lock across tenants, read why a build failed, dismiss a known failure, and attach a
summary line to a run. Cancel a build, answer a paused input, replay a build with an edited script,
and call a job on another tenant.

## Prerequisite

These pages need the [build record store](../operations/build-records.md), the same way the
[Read and run pipelines](pipelines.md) tutorial does. Set `recordStore.enabled: true` in your
Helm values before you start.

## Fleet locks

A job that must not run twice at the same time takes a fleet lock. The `varroa.lock` step holds
the lock, and a second run waits for it. See
[Cross-tenant pipelines](../config/cross-tenant-pipelines.md) for the lock name form, the three
lock states, and the timeout budget.

The **Locks** card on the tenant home lists the locks your tenant holds and the locks its runs wait
on. A row names the lock, the state, the holder, and the time since the wait or the acquisition
started. The card reads the locks again on a `lock` event, at most once every two seconds. It
shows no queue position.

An operator opens `/locks` to list every lock of every cluster and tenant. That page needs
the `fleetlocks:read` verb, which `varroa:operator` and `varroa:admin` hold. The page polls.

A stuck lock frees itself in three ways:

- The holder's block ends.
- The holder's run reaches a terminal state.
- The Varroa operator confirms the holder's pod gone.

Otherwise, force-release a `releasing` lock whose build runs on no cell. Use **Force release** on `/locks`, or:

```bash
varroactl locks release <lock name> --run <run id> --reason "<why>"
```

Both need the `fleetlocks:release` verb. Varroa refuses a held lock or a live pod, and names
its cell. Restart that cell when its Jenkins is down. Each release writes a
`fleetlock.force_released` activity row. A lost reply writes
`fleetlock.force_release_unconfirmed`; read `/locks` before you retry.
A reader of the tenant of the held run reads both rows, with the reason.

## Read a failure digest

A run that fails leads with a **Digest** card, above the tabs.

These runs carry a card: `UNSTABLE`, `FAILURE`, `ABORTED`, `NOT_BUILT`, and a started
`INTERRUPTED`. These runs carry no card: a run with no result yet, a successful run, a refused
trigger, and an interrupted run that never started. A started `INTERRUPTED` run carries a card
only when it names a failed stage or failed tests.

The card shows up to six parts. Each part appears on its own.

| Part | Meaning |
|---|---|
| Stage | The innermost failed stage, or a failed branch with no stage |
| Error | That stage's own stored error text |
| Log tail | The last 50 plain-text log lines of that stage and its nested stages, without the agent pod manifest. An interrupted run has no log tail |
| First error in the log | A link that opens the **Log** tab at the first failure line. It shows when the **First error** jump of that tab shows |
| Failed tests | The failed, skipped, and total counts of the run's tests |
| Failed cases | At most ten failed cases by class and test name. Each links to that case's history |

A stage that did not run reads `NOT_EXECUTED`, labelled **Not executed**. It carries no error, and
the card never names it. The **Slowest stage** of a job's **Last 30 days** card does not count it.
Jenkins does not run a declarative stage in these cases:

- An earlier stage failed.
- An earlier stage is unstable, and the pipeline sets the `skipStagesAfterUnstable` option.
- The `when` condition of the stage is false.
- A restart begins at a later stage.

A stage that catches its own error reads the stage result that the step sets. `catchError` sets
its `stageResult` value, which is `SUCCESS` by default. `warnError` and `unstable` set `UNSTABLE`.
A stage with more than one such result reads the worst one. The stage shows the same status while
the build runs and after it ends. It carries no error text.

A stage that an interrupt stops reads the result of the interrupt:

- A `build` step gives `FAILURE` when the downstream build fails, and `UNSTABLE` when that build is
  unstable.
- A user abort and a `timeout` give `ABORTED`.
- A newer build stops an older build when it passes a `milestone`, or when the job sets
  `disableConcurrentBuilds(abortPrevious: true)`. The stopped stage reads `ABORTED`, not
  `NOT_EXECUTED`, because it ran.

The stage carries the cause as its error text, for example `Superseded by #5`. It shows the same
status while the build runs and after it ends.

The card uses the whole log for the log tail when no stage reports `FAILURE`. It uses the whole
log too when the stored log index names no stage. An aborted run and a run with no stages take this
fallback.

The card carries no log tail when the server cannot read the log. The **Log** tab then shows what
the store holds.

A run with none of the parts carries no card.

## Dismiss a known failure

A failing job stays in the **Needs attention** panel of the Overview until a later run of the job
passes. To clear a failure that you know, select **Dismiss** on its row. The control shows only
when you can write the job.

The dismiss applies to every reader. It names the failed run that the row shows. When a newer run
of the job fails, the job shows again. The failed count of the attention strip leaves out the
dismissed run too. The run feed and the job page still list the run.

The build page of the dismissed run names the person and the time. Select **Undo** to show the job
again. Each dismiss and each undo writes one activity event: `pipeline.failure_dismissed` or
`pipeline.failure_restored`. An agent calls `dismiss_run_failure` and `restore_run_failure` with the
run identifier.

## Dismiss a note

The Notes card of a build lists every note on the build. A long note folds. Select **Show more** to open it, and **Show less** to close it.

To hide a note that you no longer need, select **Dismiss** on the note. The control shows only when you can write the job. The dismiss applies to every reader. The note leaves the list, and the header shows **Show dismissed (N)**. Select the toggle to show the hidden notes. A dismissed note shows its person and its time. Select **Restore** to show the note again for every reader.

The job page leaves out a dismissed note. Each dismiss and each restore writes one activity event: `pipeline.note_dismissed` or `pipeline.note_restored`. An agent calls `dismiss_run_note` and `restore_run_note` with the run identifier and the note identifier.

When you select **Ask again** on a failed build, the new answer replaces your earlier answers on that build. The earlier answers become dismissed notes. A Tenant agent works the same way: a new note from a session dismisses the earlier notes of that agent on the run.

## Attach a summary line

A pipeline attaches one line of text to its own run. Call `varroa.summary` with the text:

```groovy
varroa.summary('deployed canary to 10%, holding for 1h')
```

The build page shows the line in its header. The line shows the latest call's text, so a second
call replaces the first. A run that never calls `varroa.summary` shows no line. An empty text
attaches nothing: the run keeps the last text that was not empty.

The call cuts the text at 512 bytes of UTF-8. The cut stops at the largest whole character at or
under that limit, so the stored text stays valid UTF-8. Text under the limit stays unchanged.

The call needs no network round trip. Call it early to show the line during the run.

## Cancel a run

Select **Cancel** on the build page, or in a row menu of the pipelines feed, to stop a queued or
running build. An MCP client calls the `cancel_run` tool with `run`. Both apply the tenant write
check on the run's job path. In an assistant or Tenant agent session, each call waits for approval.

Jenkins stops a running build, and the run ends with the result `ABORTED`. A build that waits at an
`input` step stops too. A `varroa.lock` block releases its lock when the block ends. Both surfaces
answer that the request was sent, so read the run again for the outcome. A run that already ended
does not change, and the build page shows the refused cancel.

A queued run leaves the Jenkins queue, and the run ends at once with the result `ABORTED`. It has no
build number, no duration, no stages, and no build log. The build page heading reads
`Build cancelled before it started` in place of a build number. The record marks the empty log as
complete, so the **Log** tab shows no notice. `varroactl logs -f` and `varroactl run --follow` stop
within ten seconds and report the result `ABORTED`. A concurrency limit gives its place to the next
waiting run at once. The run never starts later, and the job health does not count it. A queued run
that started just before the cancel arrived stops as a running build.

The build log of a stopped build reads `Aborted by <name> through Varroa`. The build page shows
`Cancelled by <name>`, and `GET /runs/{run}` and the `get_run` tool carry the name in `cancelledBy`.
The name is the person, the API key owner, or the Tenant agent that sent the cancel. The name
`varroa-recorder` marks a cancel that the record store decided. The `pipeline.run_cancel_requested`
and `command.succeeded` activity rows name the person too. A cancelled queued run names its
canceller in the same way.

## Answer a paused input

A pipeline that calls `input` stops and waits for a person. The run reports a running status
while the step waits.

```groovy
input message: 'Deploy to production?',
      ok: 'Deploy',
      submitter: 'varroa-payments',
      parameters: [choice(name: 'ENV', choices: ['staging', 'prod'])]
```

The card appears a few seconds after the step pauses. It holds the message, the `ok` label, a
form built from the step's parameters, and an abort control. A parameter with a choices list
becomes a select. A boolean parameter becomes a checkbox. A password parameter becomes a password
field. Every other parameter becomes a text field. The card names the `submitter` when the step
declares one. A caller without the tenant write grant sees the card and no control.

Answer the step from the card, or from an MCP client.

| Tool | Arguments |
|---|---|
| `proceed_run_input` | `run`, `input`, and an optional `parameters` map |
| `abort_run_input` | `run` and `input` |

Both tools apply the tenant write check on the run's job path.

Fill the form and select **Deploy**. The page reports that the request was sent. The card leaves
when the run record no longer carries the input. A refused answer or cancel shows a notice on the
build page with the sender, the HTTP status, and the error.

Jenkins writes the approving user to the build log, which the **Log** tab shows. Varroa keeps no separate record of the approval.

A step's `submitter` accepts a user name or a Varroa group name. A `submitter` that names a
Varroa group admits any caller who holds that group. A Jenkins administrator on the controller can answer
every input, whatever the `submitter` names.

## Parameters in the Run drawer

The [**Run** drawer](pipelines.md#run-a-job-with-parameters) shows the parameters of the job item and
of the Jenkinsfile. Each field shows its default value. The build receives the values that you
change. Jenkins applies the default of each other parameter.

The drawer reads the parameters of a Jenkinsfile from the record of the last builds, so it wakes no
cell. This has three effects:

- A job or a branch that never completed a build shows no parameter of its Jenkinsfile.
- The drawer shows a new parameter when the next build completes. It shows a removed parameter until
  the next build passes.
- The drawer shows none when the retention period deletes the last builds.
- A parameter keeps the type of the last completed build. After a change to a password, let one build with the new Jenkinsfile complete before you supply it. Until then, the record holds the value as text.

A password field starts empty, because Varroa never records its default. An empty field uses the default. Varroa sends the typed value to Jenkins, not to the record. While the Jenkins pod sleeps or restarts, the start command with its values waits in the message store of Varroa, for up to 24 hours. The command leaves the store when the pod takes it. A file parameter takes no value in the drawer.

## Re-run a build with a password parameter

**Re-run** repeats the stored parameter values of a build. Varroa does not store the value of a
password parameter, so **Re-run** is disabled for a build that used one. The page gives the reason.
An automatic retry skips such a build too. A text parameter with the value `<masked>` has the same
effect.

Start the job again and give the value. On the pipeline page, select **Run** and fill in the
password field. Or use the CLI:

```bash
read -rs VALUE
varroactl run <tenant>/<job> --param <NAME>="$VALUE"
```

The value stays out of the shell history. Other users of this computer can still see it in the process list while the command runs.

## Start a build with a wrong parameter

Jenkins refuses a start that names a parameter the job does not declare. It also refuses an illegal
value, such as an unknown choice. A `file` parameter and a Jenkins `run` parameter take no value,
because Varroa sends text only. The build page then shows **Build not started**, and its text names
the parameter. The rule covers the dashboard, the API, MCP, `varroactl run`, and `varroa.build`.

Jenkins reads the parameters of a Jenkinsfile in the first build of the job. Varroa records them when
a build completes, and it gives the record to each new cell pod. A job with no completed build has no
record, so Jenkins refuses each start with parameters. Start the job once without parameters, or declare
the parameters [in the items file](../config/items.md#set-build-parameters).

A re-run, a replay, and an automatic retry copy the parameters of the old run. They start without a
parameter that the job does not declare, and the build log names that parameter.

## Re-run a build with a long parameter value

Varroa stores each parameter value of 512 characters or fewer whole. It stores a longer value whole
while the UTF-8 bytes of all parameter values fit in 32 KiB. When they do not fit, it stores only the
first 512 characters of that longer value. **Re-run**, **Replay**, and the automatic retry then
refuse the build, because the new build would get a cut value. Start the job again and give the full
value.

A text value of exactly 512 characters has the same effect. The record cannot show that such a value
is whole.

The build page shows at most the first 512 characters of a value, and an ellipsis for the rest.

## Replay a build with an edited script

The **Replay** control on the build page starts a new build of the job with a script you edit. The
control needs the tenant's `pipelines` write grant.

Select **Replay**. The editor opens with the build's own script. Edit the script, then submit it.
The editor also shows the library scripts that the build loaded. These scripts are read only. The
new build loads them again from their library, so a library change reaches the replay.

A build shows the control only when it meets all six conditions:

| Condition | Meaning |
|---|---|
| It ended | The build reached a terminal state |
| It ran on a cell | The cell kept the build record that holds the script |
| It used the Groovy sandbox | The build ran its script in the sandbox |
| It declared no template | No pipeline template or marker file defined the job |
| It used no masked parameter | The build took no password or other masked parameter value |
| Its record holds each parameter value | Varroa cut no [long parameter value](#re-run-a-build-with-a-long-parameter-value) |

The new build takes its own build number from the ledger. The run record names the source run in
`replayOf`. A refused replay shows **Build not started** on the new build's page.

A headless tenant sees the same control, because the dashboard is the only surface of that tenant.

## Restart a build from a stage

The **Restart from stage** control on the build page starts a new build of the same job. The new
build begins at the stage that you choose. Stages before that stage do not run again. The new build
keeps the parameter values of the source build. The control needs the tenant's `pipelines` write grant.

Select **Restart from stage**, choose a stage, and select **Restart**. The new build opens. A
refused restart shows the reason on the drawer.

A build shows the control only when it meets all of these conditions:

| Condition | Meaning |
|---|---|
| It ended | The build reached a terminal state |
| It is declarative | The build used a `pipeline { }` definition. Jenkins does not restart a scripted pipeline from a stage. |
| It has a restartable stage | At least one stage of the build can restart. A stage skipped for a failure in an earlier stage cannot restart. |
| It is not template defined | No pipeline template or marker file defined the job |
| It ran on the job's current cell, or keeps a restart copy | The cell that ran the build is still the job's home cell, or the run has a complete restart copy |

Varroa keeps a restart copy of a declarative cell run. The copy holds the build's `build.xml`, its
`workflow-completed` files, and its `libs` files. Varroa writes the copy to the blob store after the
run ends. The copy stays for 7 days by default, set by `recordStore.retention.restartSource`. It
never lasts longer than the run record. After the copy expires, a restart needs the source build on
the job's current cell.

A restart of a build whose job moved, or whose cell pod rolled, restores the copy before it runs.
A restart after a pod roll replaces the rehydrated build record with the kept copy.
When no complete copy exists, and the job moved, the restart is refused with `home-moved`.
The plugin counts a copy in `varroa_plugin_restart_source_kept` only after the gateway stores every file and publishes its record.
A refused copy counts in `varroa_plugin_restart_source_dropped`.

A restarted stage can use `unstash` only when the job keeps its stashes. A preserved stash survives
a pod roll of the same cell, but not a move of the job to another cell. Add this option to the
job:

```groovy
options {
    preserveStashes(buildCount: 5)
}
```

A job that sets `disableRestartFromStage()` in its `options` block cannot restart from a stage.

The new run names the source run in `restartOf`, and the stage in `restartStage`. The build page
shows the link, and the run detail carries the same two fields. The restart answer is in the `restart`
object of the run detail. It lists the stages that a restart can use.

An MCP client uses the `restart_run` tool with `run` and `stage`. The `get_run` tool returns the
`restart` object, which names the stages. The tool applies the tenant write check on the run's job path.

## Call a job on another tenant

Two pipelines tenants, a producer and a caller, connect through a grant and a trigger.

On the producer tenant's `Tenant`, export the job to the caller:

```yaml
spec:
  pipelines:
    profile: jenkins-lts
    agentNamespace: tenant-platform
    exports:
      - job: "release"
        callers: ["payments"]
```

Apply the `Tenant` and wait about one reconcile tick for the grant to reach the record store.

On the caller tenant's job item, declare a `varroaUpstream` trigger naming the producer:

```yaml
triggers:
  - varroaUpstream:
      tenant: platform
      job: release
      result: SUCCESS
```

Wait up to ten minutes for the caller's cell to export its schedules. A producer run that
completes before that export starts nothing. Then run the producer's job to success. The trigger
starts the caller's job.

Open either job's page and check the **Triggers** card. The caller's job shows an **Upstream**
row naming the producer job; the producer's job shows a **Downstream** row naming the caller.
Neither row carries **grant missing**, because the export covers the call. Select an edge to
open that job's page.

A pipeline can also call another tenant's job directly, without a declared trigger, using
`varroa.build`. A direct call runs once, on demand, and does not add a row to either job's
**Triggers** card. See [Cross-tenant pipelines](../config/cross-tenant-pipelines.md) for the
full grant syntax, the direct call, the fleet lock, and the timeout budgets.
