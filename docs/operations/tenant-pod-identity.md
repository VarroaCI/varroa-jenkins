# Tenant Pod Identity

Varroa finds the agent pods of a pipelines Tenant by the label `varroa.dev/tenant-name`. Some agent pods from an earlier version of Varroa carry no such label.

## Agent pods from an earlier version

Varroa finds an agent pod of a Tenant by the label `varroa.dev/tenant-name`. Each tenant cloud writes this label on its pods.

An agent pod that started before the upgrade has no such label. The operator never deletes such a pod. This applies to the reaper, to a run release, to the release of a lost cell, and to the teardown of a Tenant.

The cell that started the pod deletes it at the end of its build.

List these pods in an agent namespace with this command:

```bash
kubectl -n tenant-payments get pods -l 'jenkins=slave,!varroa.dev/tenant-name'
```

Delete each listed pod after its build ends.
