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

## The identity of a tenant cloud

Each pipelines tenant has its own cloud identity. The operator writes four objects for it:

| Object | Namespace | Name |
|---|---|---|
| ServiceAccount | The release namespace | `varroa-cloud-<tenant>` |
| Token Secret of the ServiceAccount | The release namespace | `varroa-cloud-<tenant>-token` |
| Role | The agent namespace | `varroa-cloud-<tenant>` |
| RoleBinding | The agent namespace | `varroa-cloud-<tenant>` |

The RoleBinding binds the Role to the ServiceAccount in the release namespace.

Each object has one owner reference to the Tenant. The owner reference is not a controller reference. Kubernetes deletes the objects with the Tenant.

The Role grants these rights in the agent namespace:

- `get`, `list`, `watch`, `create`, `delete`, `patch`, and `update` on `pods`, `pods/log`, and `pods/exec`.
- The right `use` on `serviceaccounts`, for each permitted name.

The permitted names are `default`, `varroa-agent-<tenant>`, and each name that the tenant lists. The operator grants the right `use` only on these names.

The operator does not give the right `use` to any other component.

**Present limit.** A cell still starts its agent pods with the token of `varroa-agent-<tenant>`. The cloud identity exists, and the cell does not use it yet.

## The condition CloudIdentityReady

The Tenant has the condition `CloudIdentityReady`. The operator writes it on each pass for a placed pipelines tenant.

| Status | Reason | Message | Remedy |
|---|---|---|---|
| `True` | `CloudIdentityCreated` | None. | None. |
| `False` | `CloudIdentityFailed` | `<kind> "<name>" in namespace "<namespace>": <error>` | Read the error. Give the operator the right that the error names, or repair the object. |
| `False` | `CloudIdentityFailed` | `<kind> "<name>" in namespace "<namespace>" is not owned by this Tenant` | An object of the same name has another owner. The operator does not change it. Rename or delete the object. The operator then writes its own. |
| `False` | `CloudIdentityFailed` | `agent pods in namespace "<namespace>": <error>` | The operator cannot list or delete the pods of a namespace that the tenant left. Give the operator the right, or delete the namespace. |
| `False` | `CloudIdentityFailed` | `Secret "<name>" in namespace "<namespace>": the token is still empty` | The token controller has not filled the token yet. Wait for one minute. If the message stays, check the token controller of the cluster. |

A failed write also adds the tenant warning `CloudIdentityFailed` to `TenantWarnings`. The builds of the tenant continue while the condition is `False`.

When more than one step fails, the message names the first step. The release namespace comes first, and then the agent namespaces in the order of the list.

An object of another owner stays in every case. The operator logs a warning when it leaves such an object during a cleanup or a teardown.

## List the ServiceAccounts of a tenant

`spec.pipelines.serviceAccounts` lists the ServiceAccounts of the agent namespace that the agent pods
of the tenant can use. Each pipeline of the tenant can select each listed name. A tenant pipelines
administrator cannot change the list. An administrator sets it in the Tenant form, through the API,
or with `varroactl`.

The operator grants the right `use` on each listed name. Every 30 seconds, the operator reads each
listed name in the agent namespace. A name that has no object gives the tenant warning
`ServiceAccountMissing`. The warning ends when the object exists.

The operator never creates, changes, or deletes a listed ServiceAccount or its bindings. The
administrator owns each listed object and each binding of it. A name that the list no longer holds
keeps its object. A running pod keeps the ServiceAccount that it started with. A pod that starts
after the name leaves the list cannot use that ServiceAccount.

**Present limit.** The list limits the ServiceAccount of a bundle template. It does not limit an
inline pod template yet.

## Give no right to default

Each pipeline of a tenant can use each right that an administrator gives to the ServiceAccount `default` of the agent namespace. The operator cannot limit that right. A pod that names no ServiceAccount runs as `default`.

Give no right to `default`. An image pull secret is not such a right, and it can stay.

Check the bindings of `default` in the agent namespace with this command:

```bash
kubectl get rolebindings,clusterrolebindings -A -o go-template='{{range $b := .items}}{{range .subjects}}{{if and (eq .kind "ServiceAccount") (eq .name "default") (eq (or .namespace $b.metadata.namespace) "tenant-payments")}}{{$b.kind}} {{$b.metadata.name}} -> {{$b.roleRef.name}}{{"\n"}}{{end}}{{end}}{{end}}'
```

No output is the correct result. The command prints each binding that names `default` itself, in each namespace. It does not print a binding of a group, such as `system:serviceaccounts`. A group binding reaches each ServiceAccount of the cluster.

Replace `tenant-payments` with the agent namespace of the tenant.

## Change the agent namespace

When the agent namespace of a tenant changes, the operator keeps the old namespace on `status.staleAgentNamespaces`. The list names each namespace that still holds a cloud identity or an agent pod of the tenant.

The change has these effects:

- The running builds keep their agent pods.
- New agent pods start in the new namespace.
- A build that asks for a pod in the first minute after the change can fail. The operator writes the new cloud identity about one minute after the change.
- The operator removes the old namespace from the list when its last agent pod ends.
- The Role of the old namespace drops the right `use` when the tenant leaves that namespace.

Keep the old namespace in `managedNamespaces` until it leaves the list. The operator cannot clean a namespace that it does not manage. An entry for that namespace stays on the list.

The remedy for a missing right is one of these actions:

- Add the namespace to `managedNamespaces` again, and the operator gets its rights back.
- Delete the namespace. The operator then removes the entry from the list.

The Role, the RoleBinding, and the token Secret of `varroa-agent-<tenant>` stay in the old namespace. The operator does not delete them. Delete them with these commands when the namespace leaves the list:

```bash
kubectl -n tenant-payments delete rolebinding,role varroa-agent-payments
kubectl -n tenant-payments delete secret varroa-agent-payments-token
```

## Delete a tenant

When a pipelines tenant is deleted, or its `spec.pipelines` is removed, the operator tears down the cloud identity:

- The ServiceAccount `varroa-cloud-<tenant>` and its token Secret in the release namespace.
- In each agent namespace of the tenant, the RoleBinding and the Role of `varroa-cloud-<tenant>`.
- In each agent namespace of the tenant, the ServiceAccount `varroa-agent-<tenant>`, its token Secret, its RoleBinding, and its Role.

The operator deletes the agent pods of the tenant first. The teardown then waits until no agent pod of the tenant remains.

A failed delete holds the finalizer. The condition `CloudIdentityReady` names the object, and the tenant warning `CloudIdentityFailed` stays. The remedy is to give the operator the right that the error names.

A namespace that no longer exists does not hold the teardown.

A missing right in an agent namespace can leave objects behind. The teardown does not hold the finalizer for those objects. The operator logs each object that it leaves. Delete each logged object with the command for its kind:

```bash
kubectl -n tenant-payments delete rolebinding varroa-cloud-payments
kubectl -n tenant-payments delete role varroa-cloud-payments
kubectl -n varroa-system delete serviceaccount varroa-cloud-payments
kubectl -n varroa-system delete secret varroa-cloud-payments-token
```

Replace `tenant-payments` with the agent namespace of the tenant. Run only the commands for the objects that the log names. A foreign object that another owner holds stays in place.

A RoleBinding `varroa-cloud-<tenant>` that stays in an agent namespace still grants its Role to the ServiceAccount in the release namespace. A tenant with the same name that gets a cloud identity later receives that right again, so delete the RoleBinding by hand:

```bash
kubectl -n tenant-payments delete rolebinding varroa-cloud-payments
```
