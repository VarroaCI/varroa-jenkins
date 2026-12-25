# Reconciliation

Reconciliation compares a controller's desired configuration with its running Jenkins instance. The policy controls when disruptive changes apply.

## Choose a mode

| Mode | Behavior |
|---|---|
| `automatic` | Apply desired state when drift is detected. |
| `idle` | Defer an apply while builds run, up to the configured maximum. |
| `manual` | Hold content changes until approval; placement and rehydration data apply. |

Configure the policy in `ProvisioningDefaults` or the controller specification. `interval` sets the check interval, `drainTimeoutSeconds` limits the drain before a restart, and `maxDeferSeconds` limits idle-mode delay.

In `idle` mode, each running build at any folder depth defers an apply. A Pipeline that waits for an input is a running build. A [cell](cells.md) never defers an apply, because a build of one tenant must not delay another tenant. The drain waits for fewer builds than `idle` mode does. See [Mite](../architecture/mite.md).

## Approve or investigate a change

In `manual` mode, the controller page shows a banner while a change waits for approval:

- **Reload configuration** applies the change at once, without a restart.
- **Safe restart** applies the change and restarts the pod.

Without a pending change there is nothing to approve, so the page shows neither button. Start a stopped or hibernated controller before you approve its change. **Reconcile** checks the controller at once, in each mode.

A [plugin roll](../config/plugin-pinning.md#apply-a-plugin-roll) that waits has its own banner.

From the command line:

```bash
varroactl describe controller <namespace>/<name>
varroactl approve controller <namespace>/<name>
varroactl reconcile controller <namespace>/<name>
```

Approval applies the pending action when safety checks permit. A running build, rollout wave, or maintenance window can delay it. A busy reconcile can fail an approval after 20 seconds; retry it. An approval refuses content that changed after detection and names the new sections; review them and approve again. If you take a change back before approval, the next check clears the pending change. In `manual` mode, a failed apply also becomes a pending change. An approval sends the same content again. A client that omits `expectedContentHash` approves the current pending change. Then check the status, activity feed, and [Troubleshooting](troubleshooting.md).

## Pod starts while a change waits

A pod start does not approve a change. This is true for a wake, a start, and a pod roll for another cause, such as new resources. Jenkins starts with the content that you approved last:

- In `manual` mode, the JCasC, the RBAC, the items, and the plugins stay as approved.
- In `idle` mode, only a plugin roll needs an approval, so only the plugins stay as approved.

A rollout pause and an earlier [wave](rollout-waves.md#what-a-held-controller-keeps) hold a pod start in each mode. The JCasC, the RBAC, the items, and the plugins then stay as they were.

After the start, the controller shows the same waiting change. A right that a waiting RBAC change removes stays in force until you approve the change.

Webhooks and runs that Varroa sends start their builds on the content that Jenkins keeps. A webhook or a run for a job that only the waiting change adds fails, as it does on a running controller.

A new pod of a connected controller also builds on that content while its bundle does not resolve. The condition `BundleFailed` names the cause. A sleeping or stopped controller does not start until its bundle resolves.

These starts use the current JCasC, RBAC, and plugins without an approval:

- **Another Jenkins image.** The approved plugins and configuration are not tested on the new image. This is also true for an upgrade of an awake controller.
- **The first start.** No approved content exists yet.
- **A missing ConfigMap.** Varroa keeps the approved content in the ConfigMaps of the controller whose names end in `-casc` and `-plugins`. If one of them does not exist, the start uses the current content for it, and the operator logs an error.
- **A reprovision request on a sleeping or stopped controller.** The next start applies the current content. Use it when the approved content does not start.
- **A cell.** A cell keeps no items on its disk. While a change waits in `manual` mode, or while a rollout holds a change, a new cell pod has no tenant jobs. Approve the change or end the hold to restore them. A bundle that does not resolve has the same effect.

The items are not part of these starts. In `manual` mode, a waiting change stays pending until you approve it.

The plugins and the JCasC have separate approvals. When you approve only the plugin roll, Jenkins starts with the new plugins and the approved JCasC. If a plugin that you remove still has approved JCasC, approve the JCasC change first. On a cell, approve the JCasC change first, because the new pod has no tenant jobs while that change waits. If Jenkins refuses the change for a missing plugin, approve the plugin roll next. Then approve the change again if it still waits.
