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

The list holds candidates only, because another Jenkins controller in the same namespace can use the label `jenkins=slave`. Before you delete a pod by name, make sure that it belongs to a cell of this Tenant and that its build ended.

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

## Clean up after the upgrade

The cleanup is a required step of an upgrade. Do it once for each cluster.

Until the cleanup, a build pod of an upgraded Tenant keeps its old rights on the Kubernetes API. A new Tenant gives no right to its build pods at once.

The cleanup deletes the old objects of `varroa-agent-<tenant>`. Do it when each cell uses its cloud identity.

**Step 1.** Find the start time of the upgrade. The column `UPDATED` shows it:

```bash
helm history varroa -n varroa-system
```

Then wait for the complete rollout:

```bash
kubectl -n varroa-system rollout status deployment/varroa-varroa-operator
```

**Step 2.** Check each Tenant and each cell:

```bash
kubectl get tenants -o custom-columns='TENANT:.metadata.name,NAMESPACE:.spec.pipelines.agentNamespace,CLOUD_IDENTITY:.status.conditions[?(@.type=="CloudIdentityReady")].status,SINCE:.status.conditions[?(@.type=="CloudIdentityReady")].lastTransitionTime'
kubectl get controllers -A -o custom-columns='NAMESPACE:.metadata.namespace,NAME:.metadata.name,CELL:.spec.cell.enabled,TENANTS:.status.cell.tenants,PHASE:.status.phase,PUSHED:.status.desiredStateHash,APPLIED:.status.lastApplyResult.hash,OK:.status.lastApplyResult.succeeded,AT:.status.lastApplyResult.timestamp'
```

Each Tenant must show `CLOUD_IDENTITY` as `True`. Read only the cells with `CELL` set to `true` and at least one tenant in `TENANTS`. A `Connected` cell uses its cloud identity when `OK` is `true` and `PUSHED` equals `APPLIED`. Its `AT` must be later than the start time of the upgrade and later than each `SINCE` of its Tenants. `SINCE` alone is not sufficient, because a Tenant can have its cloud identity from an earlier version. A hibernated cell needs no check.

When a cell does not pass, find the cause. A change that waits for approval, or the condition `BundleFailed` on the controller, names the cause. Repair the cause, and then do step 2 again.

**Step 3.** Wait 40 minutes after the last `AT`. In that time, each pod start that began with the old token ends. The default connection limit of a template is 1000 seconds, and one start can use it two times.

**Step 4.** For each Tenant, delete the old objects in its agent namespace:

```bash
kubectl -n tenant-payments delete rolebinding,role varroa-agent-payments
kubectl -n tenant-payments delete secret varroa-agent-payments-token
```

The delete of the Secret makes each copy of the old token invalid. The operator does not see the old agent pods, because they have no tenant label. This command lists candidates only, because another Jenkins controller in the same namespace can use the label `jenkins=slave`:

```bash
kubectl -n tenant-payments get pods -l 'jenkins=slave,!varroa.dev/tenant-name'
```

Before you delete a pod by name, make sure that it belongs to a cell of this Tenant and that its build ended.

When the agent namespace changed after the upgrade, do step 4 in the old namespace too.

## Roll back the chart

A `helm rollback` removes the policy, its binding, and the new rights of the operator. The old operator uses `varroa-agent-<tenant>` again.

- **Before the cleanup**, the old token still exists. Each cell uses it again with the next push. No pod start fails. A Tenant that was created after the upgrade has no old token. Its pod starts can fail until the old operator creates the token.
- **After the cleanup**, the first Tenant pass of the old operator creates the Role, the RoleBinding, and the token Secret again. A pod start before the Secret holds its token can fail, and the step is tried again. The new Secret holds the same token as before, so a copy of the old token works again.
- **After the cleanup, with `managedNamespaces` set**, the target version must be able to create the agent Role. When it cannot, its operator log shows `failed to create tenant agent RBAC`, and each pod start of the Tenant fails. Then select a later version, or create the Role and the RoleBinding by hand.
- **A new upgrade after a rollback** needs the cleanup again.

To remove the cloud identity objects at once, run these commands:

```bash
kubectl delete rolebinding,role -A -l varroa.dev/managed-by=tenant
kubectl -n varroa-system delete secret,serviceaccount -l varroa.dev/managed-by=tenant
```

## Rotate the token

To rotate the token of a cloud identity, delete its ServiceAccount:

```bash
kubectl -n varroa-system delete serviceaccount varroa-cloud-payments
```

The next pass creates the ServiceAccount again with a new token. This takes at most 30 seconds. The next pod start uses the new token. Until the new token exists, the Tenant has no cloud identity token, and its builds wait in the queue.

Deleting only the token Secret gives the same token again. It does not rotate the token.

A `podTemplate` step that names the cloud and runs in that time ends with an error. Start that build again.

## Let a build manage pods

A build step that manages pods needs a ServiceAccount that the Tenant lists in `spec.pipelines.serviceAccounts`. Create the ServiceAccount, a Role with the pod rights, and a RoleBinding in the agent namespace. The administrator owns each of these objects.

Bind no Role to `varroa-agent-<tenant>` or to `default`. An identity that can create pods in a namespace can use each ServiceAccount in that namespace. Give this right in a separate namespace, not in the agent namespace.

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

The list holds for a bundle template, an inline pod template, and a pod `yaml`. A pod that names an
unlisted ServiceAccount is refused. A bundle template that names one is skipped, and the tenant
warning `PodTemplateSkipped` names it. See [Refusal texts](#refusal-texts-and-their-remedies).

## Check the policy

The chart installs a `ValidatingAdmissionPolicy` and its binding, both named `varroa-tenant-pod-identity`
in the default release. The API server runs the policy on each pod create by a cloud identity. A
server dry run checks that the policy acts. A dry run creates no pod.

Create the ServiceAccount `not-listed` in the agent namespace. It has no binding and no right. It is not in the list of the Tenant `payments`:

```bash
kubectl -n tenant-payments create serviceaccount not-listed
```

Save this manifest as `pod.yaml`:

```yaml
apiVersion: v1
kind: Pod
metadata:
  name: policy-check
  namespace: tenant-payments
spec:
  serviceAccountName: not-listed
  containers:
    - name: check
      image: busybox
      command: ["true"]
```

Run the dry run as the cloud identity of the Tenant:

```bash
kubectl create --dry-run=server -f pod.yaml \
  --as=system:serviceaccount:varroa-system:varroa-cloud-payments
```

The API server refuses the pod with this text:

```text
pods "policy-check" is forbidden: ValidatingAdmissionPolicy 'varroa-tenant-pod-identity' with binding 'varroa-tenant-pod-identity' denied request: the ServiceAccount "not-listed" is not in spec.pipelines.serviceAccounts of the Tenant "payments".
```

Only this text shows that the policy acts. The answer `serviceaccount "not-listed" not found` means that the object is absent, and it says nothing about the policy.

If the dry run answers `created`, the policy does not act. Check that the admission plugin `ValidatingAdmissionPolicy` is on. See [Prerequisites](../install/prerequisites.md#cluster-requirements).

Delete the ServiceAccount when the check ends:

```bash
kubectl -n tenant-payments delete serviceaccount not-listed
```

## Refusal texts and their remedies

The policy refuses a pod with one of these texts. The build log shows the text for an inline pod template. The build then ends with the result `ABORTED`.

A build can also try again without end. This occurs when the label of the inline template has more than one word and the `node` step names only a part of it. The log shows the text at each try. Cancel the build, and then do the remedy.

| Text | Remedy |
|---|---|
| `the ServiceAccount "<name>" is not in spec.pipelines.serviceAccounts of the Tenant "<tenant>".` | Add the name to `spec.pipelines.serviceAccounts`, or change the pod to a listed name. The operator grants `use` at most 30 seconds after the change. |
| `the agent namespace of the Tenant "<tenant>" is the namespace of the Varroa release. Set spec.pipelines.agentNamespace to a different namespace.` | Set `spec.pipelines.agentNamespace` to another namespace. See [the release namespace](#an-agent-namespace-that-is-the-release-namespace). |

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
- A build that asks for a pod in the first minute after the change can fail. The operator writes the new cloud identity about one minute after the change. The refusal can name the ServiceAccount `default`. Start the build again.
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

## An agent namespace that is the release namespace

A pipelines tenant must not use the namespace of the Varroa release as its agent namespace. The
operator gives no right `use` in that namespace, and the policy refuses each new pod there. The
Tenant keeps its cell and its running builds. Its tenant warning is `AgentNamespaceReserved`.

Before you upgrade the chart, make two changes:

1. Change each Tenant that uses the release namespace, as described below.
2. Rename each Controller of the release namespace that is not a cell and whose name starts with
   `varroa-cloud-`. The policy refuses the pods of such a Controller.

Find each Tenant that uses the release namespace. Run this command on each cluster with a release
namespace. This example uses `varroa-system`:

```bash
kubectl get tenants -o jsonpath='{range .items[?(@.spec.pipelines.agentNamespace=="varroa-system")]}{.metadata.name}{"\n"}{end}'
```

For each Tenant, an administrator does these steps:

1. Create a namespace, or select one that no Varroa release uses. In scoped mode, add it to `managedNamespaces`. The policy of a release knows only the namespace of that release. Do not use the namespace of another Varroa release as an agent namespace: no policy refuses it.
2. Copy the labelled credential Secrets, the image pull secrets, and the ServiceAccounts of the Tenant to the new namespace.
3. Add the new namespace to `spec.namespaces`, and set `spec.pipelines.agentNamespace` to it.
4. Delete the ServiceAccount, the Role, the RoleBinding, and the token Secret of `varroa-agent-<tenant>` in the release namespace.

Run steps 3 and 4 when no build of the Tenant runs. A running build keeps its rights until its last
pod ends, so step 4 can wait for that pod.

Before you upgrade the chart, start one build of the Tenant and make sure that its pod starts in the new namespace. Helm writes the policy before the operator and the BFF are ready.

The upgrade rolls the operator and the BFF, and it writes the policy and its binding. Each cell rolls because the release has a new image, as on each upgrade. A Tenant that still uses the release namespace after the upgrade shows the
reason `AgentNamespaceReserved`. This command prints each such Tenant:

```bash
kubectl get tenants -o custom-columns='TENANT:.metadata.name,PLACED:.status.conditions[?(@.type=="Placed")].reason'
```

After its cell rolls, a new build of such a Tenant waits in the queue, and its log shows no refusal. Do the steps above. The first builds can then wait for up to ten minutes more.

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

## Limits

- A pod can mount each Secret of its namespace. Keep no ServiceAccount token Secret in an agent namespace.
- An identity that can create pods in a namespace can use each ServiceAccount of that namespace. Give this right in a separate namespace only, where no other ServiceAccount holds a right.
- A cell that waits for the cloud identity token has no cloud of the new Tenant. The builds of the Tenant wait in the queue.
- The policy limits the ServiceAccount of a pod only. It does not limit other pod content. Pod Security Admission limits that content.
- A webhook authorizer of the cluster takes part in the check. A slow call can delay a tenant pod start, and a failed call can refuse it. Such an authorizer can also grant `use` itself, and the policy then permits that ServiceAccount.
- Give no Controller a name that starts with `varroa-cloud-`.
