# Controller Lifecycle Operations

Use the dashboard or `varroactl` for lifecycle actions. Controller phases are described in the [architecture overview](../architecture/overview.md).

## Stop, start, hibernate, and wake

```bash
varroactl power controller <namespace>/<name> stopped
varroactl power controller <namespace>/<name> running
varroactl hibernate controller <namespace>/<name>
varroactl wake controller <namespace>/<name>
```

`Stopped` scales Jenkins to zero while keeping its storage and configuration. It does not wake for traffic or webhooks. Starting returns it through provisioning. A cell keeps no storage. Its tenants stay until the cell evicts them, after 10 minutes by default, and then move if another cell can take them. See [Stop a cell](cells.md#stop-a-cell).

Hibernation is separate from `spec.powerState`. Enable automatic hibernation with:

```yaml
spec:
  hibernation:
    enabled: true
    gracePeriodMinutes: 60
```

The grace period defaults to 60 minutes and cannot be below 5. Automatic hibernation needs a connected controller with no build, queue, or recent activity. On-demand hibernation can interrupt a build. Hibernate and wake fail while the controller is stopped.

Automatic hibernation works in each [reconciliation mode](reconciliation.md). In `manual` mode, the controller stays awake while a change waits for your approval. In `idle` mode, a pending plugin roll does the same. In each mode, it stays awake while a rollout holds a change, while a change has no apply result, or while a [Jenkins upgrade](jenkins-upgrades.md#controlling-the-rollout-upgradepolicy) is held. A failed read of the installed version or plugins can also keep it awake.

A wake or a start keeps a change that waits for your approval. Jenkins starts with the content that you approved last, and the change still waits. When a webhook or a build trigger wakes the controller, its build starts on that content. See [Pod starts while a change waits](reconciliation.md#pod-starts-while-a-change-waits) for the exceptions. A wake or a start also keeps a change that a rollout pause or an earlier wave holds. Another change that needs no approval in your mode applies at the wake.

Use Varroa's queue URL for supported SCM webhooks. Direct requests to sleeping Jenkins can be lost. A hibernated controller cannot run timer-triggered jobs.

A pipeline request that starts new work wakes the hibernated controller or cell that holds the job. These requests are a run, a re-run, a replay, a restart from a stage, a branch scan, and a GitHub re-run event. A delivery to the [tenant webhook door](webhooks.md) wakes the hibernated cell of its tenant. A cell never hibernates on its own, but you can hibernate it on demand. The run record appears after the controller starts and answers the trigger. A cancel and an input answer wake nothing. A stopped controller does not wake. Varroa keeps the command of such a run for 24 hours. After that time, the run does not start.

On a dedicated controller, a GitLab delivery to the queue URL's `generic-webhook-trigger/invoke` path can carry the job token in the GitLab **Secret token** field (`X-Gitlab-Token`) or as `?token=`. The query value wins when both are present. A delivery with no token starts only jobs whose `genericTrigger` has no token. The tenant door requires `?token=<tenant>:<name>` and strips `X-Gitlab-Token`, so a tenant replay carries no GitLab token header.

After a wake, a webhook delivery waits until the controller applies its items.

A wake or a start also works when Varroa refuses the Jenkins version. Jenkins starts with the version that ran before. See [Supported floor](../config/jenkins-versions.md#supported-floor).

A browser request to a hibernated controller shows a wait page. The page shows the wake progress. The page waits a short time after the controller is ready, then it opens Jenkins. It uses the theme and the accent that you chose in the dashboard. A controller host outside `auth.cookieDomain` does not receive them. The page then follows the light or dark setting of the browser.

A [headless](../security/headless-controllers.md) controller hibernates the same way. Webhooks still queue and replay once it wakes. The human wake redirect page is not served for it. It answers `404` instead. A headless controller has no URL to redirect the browser to.

Varroa usually wakes a controller within about 1 second of a wake request. Occasionally the operator drops the wake request because its event queue is full. The controller then wakes on the next periodic check. With the default 30-second reconciliation interval, that is up to about 36 seconds later. A configured `reconciliationPolicy.interval` raises the bound to about 120% of that interval. This delay is expected behavior, not a fault.

## Restart, reconcile, or reprovision

```bash
varroactl restart controller <namespace>/<name>
varroactl reconcile controller <namespace>/<name>
varroactl reprovision controller <namespace>/<name>
```

| Action | Use |
|---|---|
| Restart | Recreate the Jenkins pod from the current StatefulSet. A [waiting pod change](../config/pod-customization.md#apply-a-change-to-a-connected-controller) keeps waiting. |
| Reconcile | Check desired state now. |
| Reprovision | Write the operator-managed resources again from the spec. Jenkins restarts when its pod changes. On a connected controller, a change that waits for approval keeps waiting. On a sleeping or stopped controller, the next start [applies it](reconciliation.md). |

A reprovision also writes the JCasC, the Jenkins RBAC, and each declared item again, also when nothing in the bundle changed. Use it to undo a manual change in Jenkins. A reconcile does not do this.

- **One write for each request.** Jenkins home keeps a record of the last request. A home with no record, or a restored home with an earlier one, gets the write again.
- **Jobs.** A job that the bundle does not declare and that Varroa did not make stays as it is, unless its folder goes away. The write is also a normal items apply. A job that Varroa made and that the bundle no longer declares can thus go away, as the remove strategy of the bundle sets. A folder goes away with each job in it, also a job that a person made.
- **Running builds.** In `idle` and `manual` mode, the write waits for running builds, up to `maxDeferSeconds`. On a cell it starts at once. An approval with the action `reload` or `force` also starts it at once.
- **Approval.** While a JCasC, RBAC, or items change waits for approval, or a failed apply does, this write waits too. The approval starts it. Until then, `status.pendingRestart` shows the change, and the annotation `varroa.dev/reprovision-request` holds the time of the request. A [new pod of a cell](reconciliation.md#a-new-pod-of-a-cell) does not wait: it gets the current content and the write.
- **Rollout.** In `automatic` and `idle` mode, a reprovision also applies a bundle version that a rollout pause or an earlier wave holds. In `idle` mode, a version that also changes plugins can still wait for the approval of its plugin roll.
- **Result.** `status.lastApplyResult` shows the result of the last apply that the operator received. In `manual` mode, a part that failed waits for your approval. If the mite cannot read its files in Jenkins home, it applies nothing until you repair the volume.

Reconcile and reprovision answer `202` when the operator of the cluster records the request. The work continues after the answer. The API answers `404` when the controller does not exist. It answers `500` with the error text when the operator cannot record the request. A refused request publishes no activity event. When no operator receives the request, the API answers `503` with the code `operator_unavailable`, and nothing changes. See [API reference](../api-reference.md#requests-that-an-operator-serves).

For approval and drain behavior, see [Reconciliation](reconciliation.md).

A CASC configuration change (JCasC content, the security realm, or Jenkins
RBAC) made while a controller is still provisioning rolls the Jenkins pod
automatically, even if the controller is crash-looping and never reaches
`Running`. Manual `Restart` is not needed to pick up the change during
provisioning.

This automatic roll assumes the StatefulSet's default `RollingUpdate`
strategy. A `resourceOverlay` that sets `spec.updateStrategy` to `OnDelete`
takes ownership of pod recycling. This is the same limitation as the
plugin-checksum roll. After such an overlay, deleting the Jenkins pod by hand
is required to pick up a CASC or plugin change.

## Resolve field conflicts

A conflicting field manager, such as a GitOps controller, can block a change. See [Manage field ownership](../agents/writing.md#manage-field-ownership) for the full procedure.

```bash
varroactl patch controller <namespace>/<name> \
  -p '{"spec":{"version":"<version>"}}' --force
```

`--force` transfers ownership. Use it as a recovery action, not routine workflow.

## Delete and verify

```bash
varroactl delete controller <namespace>/<name>
varroactl describe controller <namespace>/<name>
varroactl activity --controller <name> --follow
```

Deletion removes operator-owned workload resources. An externally supplied TLS Secret is kept. A `ComposedBundle` is deleted only when it has the mark of this controller and no other user. A bundle with no mark stays. See [Compose a bundle in the wizard](../config/composed-bundles.md#compose-a-bundle-in-the-wizard). Storage follows the StorageClass reclaim policy, so back up required Jenkins data first. If progress stops, use [Troubleshooting](troubleshooting.md).
