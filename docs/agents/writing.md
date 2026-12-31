# Write resources through MCP

MCP write tools change live cluster state. Read the current resource before an
update and review the returned object after it.

## Patch a controller

`update_controller` applies only the fields supplied. Common fields have named
arguments. Other mutable controller fields belong in `spec`:

```json
{
  "namespace": "tenants-platform",
  "name": "demo",
  "version": "2.580",
  "hibernation": {
    "enabled": true,
    "gracePeriodMinutes": 60
  },
  "spec": {
    "resources": {
      "limits": {"cpu": "4", "memory": "8Gi"}
    },
    "probes": {
      "startup": {"periodSeconds": 20}
    }
  }
}
```

Nested objects merge by key. Omitted fields remain unchanged. A named argument
wins when `spec` contains the same field. Unrecognized top-level arguments are
rejected.

Named arguments do not clear values. Put an empty value or `null` in `spec` to
clear a field. For example, `{"spec": {"hibernation": null}}` removes the
hibernation configuration. The named form `{"hibernation": null}` does not: a
named argument is read only when it carries an object, so a null is dropped and
the request silently changes nothing.

Create tools and updates for other resources may apply a complete object. Read
the discovered tool description before relying on omission behavior.

## Hibernate or wake a controller

Use `hibernate_controller` and `wake_controller`. Hibernation is reported in
`status.hibernated`; it is not a `spec.powerState` value. Both actions are
rejected while `powerState` is `Stopped` and require `controllers:manage`.

## Restart a controller

`restart_controller` restarts the Jenkins pod, as the **Restart** action of the
controller page does. It needs `controllers:manage`. Jenkins starts no new
builds and waits for running builds, up to `drainTimeoutSeconds`. Then the pod
starts again. A `Stopped` or `Hibernated` controller has no pod, so the call
changes nothing.

When `status.pendingRestart` is set, the tool approves that pending change
instead, as the **Safe restart** action does. The approval applies the held
configuration and restarts the pod. It needs `controllers:approve-restart`.
Read the controller with `get_controller` first, and say which change applies.
The operator refuses the approval when the pending change differs from the
change that the tool read. Read the controller again before you call again.

## Approve a plugin roll

`list_controllers` names each change that waits for an approval in
`pendingApprovals`: `configuration`, `plugins`, or both. A change is in the list
only when an approval acts on it now. A rollout pause holds a plugin roll, but
not an approved configuration change.

`approve_plugin_roll` approves the plugin roll in `status.pendingPluginRoll`, as
the **Approve plugin roll** action does. It needs `controllers:approve-restart`.
Read the controller with `get_controller` first, and say which plugins change.
Then pass the `targetChecksum` of that roll. The operator refuses the approval
when another roll is pending.

The approval restarts the pod. On a cell, the new pod also gets a waiting configuration change without an approval. When a rollout pause or a fault also holds the
roll, the approval stays, and the roll starts later. The result names that hold. To approve a configuration
change, use `restart_controller`.

## Start an agent task

`run_agent_task` starts a task at once. To start it from a build, give the task a trigger of the type
`pipeline`, and call the [pipeline step](../config/agent-task-step.md) in the Jenkinsfile.

## Manage field ownership

Controller spec writes use Kubernetes server-side apply with field manager
`varroa-ui`. If another manager owns a changed field, Varroa returns `409` and
lists the field path and owning manager. No requested changes are applied.

Resolve the conflict in this order:

1. Read the resource and identify the competing manager.
2. Decide which system should own the field.
3. Stop the other writer or remove the field from this request when it should
   keep ownership.
4. Retry `update_controller` with `force: true` only when Varroa should take
   ownership.

```json
{
  "namespace": "tenants-platform",
  "name": "demo",
  "version": "2.580",
  "force": true
}
```

`force` changes ownership handling only. It does not change the patch content.
It is accepted only by `update_controller`. Hibernate and wake actions update
status, so they do not participate in spec ownership.

The REST equivalent is `PATCH .../controllers/<namespace>/<name>?force=true`.
The `varroactl` equivalent is `--force` on supported controller update or edit
commands.

## Related pages

- [Tool behavior](tools.md)
- [Controller lifecycle](../operations/lifecycle.md)
- [Pod customization](../config/pod-customization.md)
