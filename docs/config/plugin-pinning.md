# Pin Jenkins plugins

Varroa combines the selected Jenkins core lock with one non-core plugin source.

## Understand precedence

1. The selected [version profile](jenkins-versions.md), or embedded baseline,
   supplies core plugin pins.
2. A non-empty `Controller.spec.pluginSpec.entries` supplies the complete
   non-core list.
3. Otherwise, the composed bundle's `plugins.yaml` supplies the non-core list.

The controller list replaces the bundle list. It does not merge with it. Core
pins always win. A conflicting non-core pin sets `PluginConflict=True` and
blocks provisioning. A controller that a rollout pause or a wave holds still starts, with its installed plugins. On a cell, a pin on a plugin that the cell never installs (`job-dsl`) is not compared and sets neither condition.

## Preflight bundle pins before they block anything

`PluginPinConflict` is a separate advisory check. It compares the bundle's own
`plugins.yaml` with the resolved plugin set. It reports the result as a
condition on the controller and the bundle, and never blocks provisioning. It
runs at the same points as `PluginConflict`, but the two checks are
independent.

A conflict means the bundle pins a non-core artifact to a version that
differs from the resolved set. A missing entry means the bundle pins an
artifact the resolved set does not carry. It is reported the same way, but it
is not a conflict. `PluginPinConflict` does not change what gets installed.

## Add bundle plugins

```yaml
plugins:
  - artifactId: sonar
    version: "2.17.3"
  - artifactId: ansicolor
    version: "542.v03d235fee02d"
```

Commit the file that the bundle manifest names, then wait for reconciliation.

## Replace the list for one controller

```yaml
apiVersion: varroa.dev/v1alpha1
kind: Controller
metadata:
  name: demo
  namespace: tenants-platform
spec:
  pluginSpec:
    policy: pinned
    entries:
      - artifactId: sonar
        version: "2.17.3"
      - artifactId: ansicolor
        version: "542.v03d235fee02d"
```

Include every required non-core plugin: these entries replace the bundle
entries.

## Apply a plugin roll

Adds, removals, and version changes require a controller roll. Automatic mode
rolls during reconciliation. Manual and idle mode record
`status.pendingPluginRoll` until an authorized user approves the roll.

The Controllers page marks a controller whose roll waits for an approval. The
controller page shows a banner with the changed plugins and the cause of the
wait. When an approval starts the roll, select **Approve plugin roll** and
confirm. You can also use the command line:

```bash
varroactl approve controller <namespace>/<name> --action plugin-roll
```

An agent can use the [`approve_plugin_roll`](../agents/writing.md#approve-a-plugin-roll) tool.

A wake or a pod roll for another cause keeps the installed plugins until then.
See [Pod starts while a change waits](../operations/reconciliation.md#pod-starts-while-a-change-waits)
for the exceptions. A rollout pause or an earlier
[wave](../operations/rollout-waves.md#what-a-held-controller-keeps) holds a roll in each mode.

Check the pending change before approval:

```bash
kubectl get controller demo -n tenants-platform \
  -o jsonpath='{.status.pendingPluginRoll}{"\n"}'
```

The dashboard and the agent tool approve only the roll that you reviewed. The
operator refuses the approval when another roll is pending. Check again and
approve again. `varroactl` approves the roll that is pending at that time. To
approve one roll only through the API, send its `targetChecksum` as
`expectedContentHash`. An approval with no pending roll
gets a conflict and changes nothing.

## Troubleshoot

| Symptom | Check |
|---|---|
| Bundle plugin is missing | Controller entries replacing the bundle list |
| `PluginConflict=True` | Pin conflicts with the core lock |
| `PluginPinConflict=True` | Bundle pin vs. resolved plugin set; advisory, provisioning proceeds |
| Roll is pending | Reconciliation mode, approval, rollout pause, and waves |
| Prerequisite failure | Dependency closure and Jenkins core |
