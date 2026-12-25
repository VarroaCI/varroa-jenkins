# Rollout Waves

Use rollout waves to apply a bundle change in stages. Set an integer `rolloutWave` in each controller's reconciliation policy. Lower values apply first; `0` is the first wave.

```yaml
spec:
  reconciliationPolicy:
    rolloutWave: 1
```

Each controller waits until earlier-wave controllers using the same bundle run the whole target version, its plugins included. A Connected earlier-wave controller gates later waves. So does one whose plugin roll runs or failed. Any other controller is skipped, for example a stopped or hibernated one.

An earlier-wave controller clears the gate only when all four conditions hold.

| Condition | Cleared when |
|---|---|
| Bundle hash | Applied hash matches the target. |
| Plugins | The ready pod runs the plugins of the target, and no pin conflicts. |
| Apply result | Last apply succeeded, or only its `rbac` section failed. |
| Mite heartbeat | Mite connected, heartbeat newer than the stale threshold. |

Jenkins RBAC comes from `JenkinsRole` and `JenkinsRoleBinding` objects, not from the bundle. A refused `rbac` section therefore does not hold back later waves. The controller still shows **Apply failed** until Jenkins accepts the RBAC.

A controller whose apply succeeded but whose mite has gone quiet still blocks the wave, so check heartbeat freshness before assuming a stalled rollout is an apply failure.

In `manual` and `idle` mode, the plugin roll of a canary waits for your approval, and the later waves wait too. `RolloutBlocked` on a later controller names the canary. On the canary, `PluginInstallRequired`, `PluginRollFailed`, or `PluginConflict` gives the reason. To release the later waves without a broken canary, stop it.

## What a held controller keeps

A controller that waits for an earlier wave, or whose bundle is paused, applies nothing of the new bundle version. It keeps its JCasC, RBAC, items, and plugins. This is also true when the controller wakes, starts, or gets a new pod for another cause. When the wave starts or the pause ends, the whole version applies in the way of the [reconciliation mode](reconciliation.md).

The controller shows one reason: `RolloutBlocked` for a wave or `RolloutPaused` for a pause. If the version also changes a plugin, `PluginInstallRequired` names the plugins. In `manual` and `idle` mode, you can approve the plugin roll before the hold, or during it with `varroactl`. The roll starts after the hold.

A controller that already runs the whole version is not held for that version. If the content applied and only the plugin roll waits, a pause still holds the roll.

A plugin change from another source, such as a version profile, also waits while a version is held.

Webhooks and runs that Varroa sends still start builds on the items that the controller keeps, also after a wake or a new pod.

Two starts still use content of the new version. A start on another Jenkins image uses the new JCasC, RBAC, and plugins. A new pod of a [cell](cells.md) gets the new JCasC, RBAC, and items. Its plugin roll still waits, unless Varroa provisions the cell again during the wait. A cell of a later wave can thus run the version before its wave, also after a failed canary. See [A new pod of a cell](reconciliation.md#a-new-pod-of-a-cell). To apply the version before the hold ends, reprovision the controller. In `manual` mode, a change that waits for your approval still waits. The annotation `varroa.dev/rollout-override: "true"` passes a wave but not a pause.

## Operate a rollout

Inspect the controller and rollout status. Fix the failed controller, then approve or reconcile it as required by the configured reconciliation policy. To halt a rollout, pause the affected composed bundle; resume only after validating the corrected configuration.

Use [Composed bundles](../config/composed-bundles.md) for bundle lifecycle and [Reconciliation](reconciliation.md) for approval behavior.
