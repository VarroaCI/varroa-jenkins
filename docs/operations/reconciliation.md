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

From the command line:

```bash
varroactl describe controller <namespace>/<name>
varroactl approve controller <namespace>/<name>
varroactl reconcile controller <namespace>/<name>
```

Approval applies the pending action when safety checks permit. A running build, rollout wave, or maintenance window can delay it. A busy reconcile can fail an approval after 20 seconds; retry it. An approval refuses content that changed after detection and names the new sections; review them and approve again. If you take a change back before approval, the next check clears the pending change. In `manual` mode, a failed apply also becomes a pending change. An approval sends the same content again. A client that omits `expectedContentHash` approves the current pending change. Then check the status, activity feed, and [Troubleshooting](troubleshooting.md).
