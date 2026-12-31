# Observability

Varroa exposes component metrics and a controller activity feed for your own Prometheus-compatible scraper and log platform.

## Scrape metrics

Metrics cover the operator, gateway, BFF, recorder (when `recordStore.enabled`), and the enabled update center. Set `telemetry.metricsToken` first, then allow the scraper through [Network policies](../install/network-policies.md).

The operator, gateway, BFF, and recorder export `varroa.bus.connected`, tagged with a `component`
attribute: 1 with a NATS connection, 0 without. Alert on a sustained 0. A brief 0 after a credential
rotation clears itself; see [Troubleshooting](troubleshooting.md). `varroa.bus.permission_violations`,
with the same attribute, counts the publishes and subscribes NATS denied. A denied publish returns no
error, so alert on any increase. The recorder also exports `recorder_fence_veto_total`,
`recorder_claims_vetoed_total`, `recorder_claim_veto_marked_total`, and
`recorder_job_home_changed_total`, and logs each refused
claim; see [Build claims](build-claims.md).

With `agentTasks.enabled`, the recorder also exports two ages in seconds. Each is 0 when nothing waits:

- `recorder_agent_task_oldest_ask_seconds`: the oldest start of a pipeline step with no answer.
- `recorder_agent_task_oldest_cancel_seconds`: the oldest cancel of a build whose task run has not
  ended.

Alert when the first stays above 60 or the second above 300. Then check that `varroa-agent` runs,
that its version is the version of the recorder, and that `varroa.bus.permission_violations` does not
increase. The recorder logs a warning for each request with no answer. A start with no answer ends
after its deadline, and its step fails.

The operator exports `varroa.imperative_command.results`, tagged with `kind` (for example
`cancel_build`) and `outcome` (`success`, `failure`, or `deferred`; a deferred restart waits for
running builds). The mite logs each result with the kind, the job path, the run, and the reason:
info on success, warning on failure. A refusal reason is the plugin's plain text or the Jenkins
page title, cut at 300 characters. The gateway logs a warning for a refused cancel, input answer,
or replay.

## Export traces, metrics, and logs

Set `telemetry.endpoint` to the address of your OpenTelemetry collector:

```yaml
telemetry:
  endpoint: otel-collector.observability.svc:4317
```

The value is `host:port` with no scheme. The components use OTLP over gRPC with no TLS. While the value is empty, no component exports. When an export fails, the component writes the error to its own log.

| Component | Switches | Traces | Metrics | Logs |
|---|---|---|---|---|
| Operator, gateway, BFF, recorder | `telemetry.services.<name>` | Yes | On `/metrics` | Yes |
| Update center | `telemetry.services.operator` | None | On `/metrics` | Yes |
| Tenant agent runner | `telemetry.services.agentRunner` | None | On `/metrics` | Yes |
| Mite | `telemetry.services.mite` | Off by default | Yes | Yes |
| Dashboard | `telemetry.services.frontend` | Yes | None | None |

`telemetry.traces.enabled`, `telemetry.metrics.enabled`, and `telemetry.logs.enabled` turn off a signal for every component. `telemetry.logs.level` is the lowest log level that a component exports, by default `info`. It does not change the container logs. Jenkins itself exports nothing through these values.

**The mite.** The operator writes the values into the pod of each controller. A running controller gets a change at its next provisioning pass, because the change restarts Jenkins. To apply it at once, [reprovision](lifecycle.md) the controller. The attribute `varroa.controller` names the controller of each record. A member cluster uses the `telemetry` values of its own release.

**The dashboard.** The browser of a signed-in user sends its spans to the BFF, and the BFF sends them to the collector with the service name `varroa-frontend`. The BFF removes the query and the fragment of each address, and it keeps only a fixed set of attributes. While the collector is slow, the BFF refuses a batch. The browser tries it again for 10 seconds and then drops it. With browser tracing off, the browser loads no tracing library and the BFF has no route for the spans.

## Use activity history

Activity history needs the [build record store](build-records.md). Set `recordStore.enabled: true` and size `recordStore.retention.activity` (default `30d`) in chart values.

```bash
varroactl activity --controller <name>
varroactl activity --controller <name> --follow
varroactl activity --cluster <cluster> --controller <name>
```

`varroactl activity` prints a backfill table, then, with `--follow`, streams new events live. Without the record store the table is empty and `--follow` shows only new events. The feed records lifecycle and audit events; `varroactl logs <namespace>/<name> --follow` gives controller logs. A `--controller` value matches that controller on every cluster. Add `--cluster <cluster>` to read one controller.

**Read the activity page.** The `/activity` page folds consecutive repeats of one event into one row that shows `× N`. Select the row to show each event. The **Controller** filter selects one controller on one cluster. It writes the `cluster` and `controller` URL parameters. The page sends both to `GET /activity` and `GET /activity/stream`. An event that carries `tenant` links to the job page of the tenant, or to the tenant home when it names no job of the tenant. Any other event links to its controller. A routine sign-in is an `auth.local.login` event below warning severity. Break-glass and failed sign-ins always stay. Set `excludeRoutineSignIns=true` on `GET /activity` or `GET /activity/stream` to get the same filter. Set `excludeBuildEvents=true` to leave out the events that only repeat a run: `build.started`, `build.completed`, `build.failed`, and the three run requests. These are `pipeline.run_requested`, `pipeline.run_replay_requested`, and `pipeline.run_restart_requested`. Set `excludeRoutineEvents=true` to leave out connects, disconnects, phase changes, and provisioning and item changes made by machines. A build that reads the [secrets engine](secrets-engine.md) gives `secret.read` or `secret.refused`, one time for each role and result. `/activity`, `varroactl activity`, and the MCP `list_activity` tool list every sign-in by default. When the record store does not answer, the Activity page says that activity is not available and offer Retry. `GET /activity` answers `503` with the code `record_store_unreachable`. A range read on `GET /activity` gives the same answer. `GET /activity/stream` does not read the record store, so the live feed stays open. A preset range, such as `1h`, sends only `start`, so the page shows new events as they arrive. A custom range shows live events until its `end`. When `end` has passed, the page opens no live stream. `GET /activity/stream` closes the stream at `end`. When `end` has already passed, it closes the stream after the headers and sends no event. On both paths, `start` and `end` are each optional, and `start` must be before `end`. Each history page lists the newest events first, also for a range. Select **Load more history** to read older events. When the next page is past the retention window, or the server rejects the cursor, the page shows a note and removes the button. When any other read fails, the page shows a note and keeps the button. A range start before the retention window reads from the window edge.

Each write to a `Tenant`, a `Runner`, a `JenkinsVersionProfile`, or the `ProvisioningDefaults` writes one event.
The dashboard and `varroactl` write it with source `user`.
The MCP tools for version profiles and provisioning defaults write the same type and message.
The types are `tenant.created`, `tenant.updated`, `tenant.deleted`, `runner.created`, `runner.updated`, `runner.deleted`, `versionprofile.created`, `versionprofile.updated`, `versionprofile.deleted`, and `provisioningdefaults.updated`.
The message names the kind and the object only. It holds no field of the object, so it holds no credential.
A refused write and a delete of a missing name write no event. An update that changes no field still writes an event.
A runner patch with no `spec` key writes nothing, so it writes no event.
Composed bundle, catalog source, cell pool, assistant, and plugin upload writes through the dashboard or `varroactl` also carry source `user`.

The recorder publishes each [cell](cells.md) pipelines event after it stores it, so the live feed shows the event at once. The event type `build.interrupted` marks an interrupted run, and `build.scheduled.backstop` marks a missed cron build that the backstop fires. The types `build.claim_expired`, `build.claim_abandoned`, and `build.claim_vetoed` mark an accepted run with no claimed build number, a granted claim with no build, and a refused claim.

The operator publishes one `command.failed` event for each imperative command that fails on a
controller, with the sender in `actor`, the kind in `reason`, the job path, the run, the HTTP
status, and the error text. A person's successful cancel, input answer, or replay publishes
`command.succeeded` with the same fields; other successes and a deferred restart publish no event.

## Follow controller logs

The controller **Diagnostics** tab and `varroactl logs <namespace>/<name> --follow` stream the `jenkins` and `mite` container logs. Each stream starts with the last 50 lines of each container. The `tail` query parameter sets that count, from 1 to 500. The Diagnostics stream of a controller with a failed Jenkins boot starts with the last 500 lines, so the failure line stays in view. The Diagnostics tab also shows the **Last failed boot** block. It holds the previous Jenkins container log, which is the log of the boot that failed. The `stream` query parameter selects the chip of the Diagnostics tab, for example `?tab=diagnostics&stream=logs`. For a controller on a member cluster, the BFF asks the operator of that cluster for the log. A member stream reads the log again every 10 seconds. One read holds at most the newest 500 lines and 600 KiB of one container. A burst that writes more between two reads loses its older lines. While the operator of a member does not answer, the Logs view shows the failure text and retries every 10 seconds. It shows nothing else until a read succeeds. A one-shot read of more than 2 MiB in 500 lines shows the oldest part of that tail, because the kubelet applies the tail before the byte limit. Each line carries the time that the container runtime wrote it. `kubectl logs --timestamps` shows the same time. When a pod log read stops, the BFF reads the log again after 10 seconds. The new read starts after the last line that the stream sent, so each line shows one time. The BFF cuts each log line that is longer than 128 KiB. The line shows its first 128 KiB and a note with its full size. A browser or CLI reconnect opens a new stream, which starts with the last 50 lines again. The Diagnostics tab asks for 500 lines while the controller is boot-failed. The dashboard and the CLI do not show a line again when it has the same container, time, and text.

## Read the Overview

The **Needs attention** panel lists the items that need a person. Runs that wait for approval come first, then controllers that wait for an approval, and then failing jobs. Clusters that stopped reporting, controllers that need a look, and the update center follow. One row counts the controllers that wait for an approval, and **Open** shows them on the Controllers page. The panel shows eight rows. **Show all** lists the rest. The panel is hidden when no item needs attention.

A person who can write a job can dismiss its failed run. The job then leaves the panel for every reader until a newer run of the job fails. The routes are `POST` and `DELETE /api/v1/runs/{run}/dismiss`, and the MCP tools are `dismiss_run_failure` and `restore_run_failure`. The failed count of the attention strip leaves out a dismissed run. The totals and the hourly bars keep it.

The **Jenkins** row in **Last 24 hours** counts the controllers, cells included. Its bar shows the phase of each controller. Every value is a reported fact.

**Earlier today** lists runs and events since local midnight. Runs of one job fold into one row. A job's newest failed run appears in the attention panel instead, unless a person dismissed it. Routine events and the run requests stay on the Activity page.

A trigger that starts no build has no run row. The feed shows its activity event instead: `command.failed`, or a `build.claim_*` event. A reader of the cell controller sees it. A reader who can read the job sees it too, also with only a tenant grant. See [Read the activity of a tenant](../security/varroa-rbac.md#read-the-activity-of-a-tenant).

## Read a controller page

The controller page opens on **Overview**. The lane reads in the life order of a controller: **Jenkins** first, with its pod, boot, and mite state. **Apply** follows. The Apply step shows the attached bundle, and its name links to the bundle page. A bundle badge appears only when the bundle is not Ready.

**Configuration** holds the bundle card, where you attach, change, or detach a bundle. **Diagnostics** holds the conditions, the log stream, and the ten newest resolved approvals. Only a pending assistant approval appears above the tabs.

## Diagnose gaps

| Symptom | Check |
|---|---|
| Metrics return `401` | Scraper bearer token and chart value. |
| Metrics cannot connect | NetworkPolicy and ServiceMonitor or scrape target. |
| The collector receives nothing | `telemetry.endpoint`, `networkPolicy.telemetryEgress.cidrs`, and the log of the component. |
| The collector receives nothing from one mite | [Reprovision](lifecycle.md) the controller. |
| Activity history is missing | `recordStore.enabled` and `VARROA_RECORDSTORE_DSN` on the BFF. |
| Plugin inventory is incomplete | [Update Center](update-center.md) readiness and version profiles. |
| `varroa.bus.connected` is 0 | NATS availability, then [Troubleshooting](troubleshooting.md) for credential rotation. |
| `varroa.bus.permission_violations` increases | The component's NATS grants, in [Troubleshooting](troubleshooting.md). |
| A controller reads `never seen` | Mite registration and gateway connectivity for that controller. |
