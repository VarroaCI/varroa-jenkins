# Cells and Pipelines Tenants

A cell is a shared Jenkins controller that runs many tenants' pipelines.

## What a cell is

A cell is a `Controller` with `spec.cell.enabled: true`. Its Jenkins home is an `emptyDir`, so a
pod roll loses local state and mite identity. [Rehydration](#rehydration) restores build
history, and the new instance [deletes the old agent pods](tenant-pod-templates.md#agent-pod-lifetime).
`spec.cell.enabled` cannot change after creation; patches fail with `cell.enabled is immutable`.

A cell has no ingress host. Tenants use the
[tenant webhook door](webhooks.md).

Six limitations apply:

- A cell never auto-hibernates.
- `powerState: Stopped` on a cell destroys each build that still runs when the pod exits, unless the
  [pipeline mesh](pipeline-mesh.md) resumes it elsewhere. See [Stop a cell](#stop-a-cell).
- Every branch source on a cell sees each webhook; only the job whose SCM matches reacts.
- A rehydrated run shows no stage view, culprits, or test detail.
- The role-strategy screen shows an unknown service identity until the first build.
- An ad-hoc job does not survive a pod roll. Only a job in
  the tenant's [`items.yaml`](../config/items.md) bundle does.

## Prerequisites

A cell needs:

- The [build record store](build-records.md) enabled (`recordStore.enabled: true`).
- The `s3` blob tier (`recordStore.blobs.mode: s3`). A cell refuses the `postgres` tier.
- External artifact storage. Pin `artifact-manager-s3` in the cell's `JenkinsVersionProfile` and
  configure [Artifact credentials](artifact-credentials.md).

`CellReady` stays `False` until all three hold.

## Enable a cell

```yaml
apiVersion: varroa.dev/v1alpha1
kind: Controller
metadata:
  name: cell-jenkins-lts
  namespace: varroa-system
spec:
  version: "2.479.1"
  cell:
    enabled: true
    maxTenants: 10
```

`maxTenants` is an integer from 0 to 64; the CRD refuses a value outside that range. Zero
resolves through the cell's pool `maxTenantsPerCell`, then the chart's `cells.maxTenantsPerCell`.

**Verify:**

```bash
kubectl get controller cell-jenkins-lts -n varroa-system \
  -o jsonpath='{.status.conditions[?(@.type=="CellReady")]}'
```

Expect `"status":"True","reason":"Connected"`.

## Pools

A `CellPool` sizes its cells. `maxRunsPerTenant` caps a tenant's builds per cell. An auto-created pool
takes its template from `cells.cellTemplate`. See [Cell pools](cell-pools.md),
[Cell views](cell-views.md).

## Make a Tenant a pipelines tenant

```yaml
apiVersion: varroa.dev/v1alpha1
kind: Tenant
metadata:
  name: payments
spec:
  namespaces: ["tenant-payments"]
  pipelines:
    profile: jenkins-lts
    agentNamespace: tenant-payments
    composedBundleRef:
      name: payments-pipelines
      namespace: tenant-payments
```

`pipelines.agentNamespace` must be one of `spec.namespaces`, and Varroa must manage it.
A `pipelines` block requires `profile` and `agentNamespace`.
`pipelines.profile` must name an existing `JenkinsVersionProfile`. An unset
`pipelines.composedBundleRef` places the tenant with an empty folder. An `items: []` item also places an empty folder. An unset
`pipelines.cellPool` resolves to the profile's own pool. For a dedicated cell, name a
pool whose `maxTenantsPerCell` is 1.

**Verify:**

```bash
kubectl get tenant payments -o jsonpath='{.status.conditions[?(@.type=="Placed")]}'
```

Expect `"status":"True","reason":"TenantPlaced"`.

## What composes a tenant

- **Folder.** The tenant's `items.yaml` goes under one top-level folder named for the `Tenant`.
  The operator ignores `plugins.yaml`, `rbac.yaml`, and `jenkins.yaml` except its
  [pod templates](tenant-pod-templates.md). A job that the bundle drops leaves the
  folder; its next trigger fails with `JOB_NOT_FOUND`. An empty `items` list drops every job in the folder. See
  [Build records](build-records.md).
- **Held folder.** Tenant items resolve only their own variables. The operator
  keeps the folder and jobs on these faults:
  - an item still holds `${`, a `${varroa_*}` name too;
  - the items do not parse, hold an unknown key, set `root`, or fail a lint rule;
  - an item needs a plugin the cell does not pin;
  - a pipeline template does not load, or its body fails a lint rule. Only a failing template
    leaves the fragment; the tenant's other templates stay;
  - the bundle is missing or not built.

  The `Tenant` reports `TenantWarnings=True`, reason `ItemsHeld`. A new held tenant has no
  folder until fixed. A folder held on any member cell shows no job.
- **Tenant warnings.** `TenantWarnings` folds all member cells; several-cell lines name cells. A failed write of the tenant's cloud identity adds the reason `CloudIdentityFailed`, and that reason ranks first. An agent namespace that is the release namespace adds `AgentNamespaceReserved`, which ranks second. See [Tenant pod identity](tenant-pod-identity.md). When Jenkins refuses a tenant item, the Tenant reports `TenantWarnings=True` with the reason `ItemsApplyFailed`. Other tenants still apply. The cell reports those other tenants as applied. The message names each refused item and its error. A successful items apply clears it.
  A new cell pod drops a refused tenant from the applied list. The tenant returns when all its items apply.
- **Branch scan warnings.** A failed or aborted branch scan keeps the branch jobs deferred until a scan succeeds or `rehydrateDeadline` passes. The Tenant reports `TenantWarnings=True`, reason `BranchScanFailed`. Gitea/Forgejo: owner 404 with private-repo proof releases them. GitHub keeps.
- **Item role.** The operator grants the service identity build, read, and replay permissions
  on the folder's subtree.
- **Member role.** The operator grants read, discover, build, cancel, and replay on the folder's
  subtree to each subject with pipelines write on the tenant. A narrowed grant gets only its job
  globs. Cells stay headless, so this grant has no effect in the Jenkins web UI. Scans, restarts,
  replays, and input answers check this grant. A `User` subject names a configured user claim
  value, such as the subject of a person. The operator also grants the principal that person has
  on the cell: the preferred username, then the email, then the subject. The operator reads that
  principal from the person's `User` object. When a later sign-in omits the preferred username, the
  principal changes to the email, then the subject. A person gets the grant after the first sign-in, and
  the operator applies it on the next reconcile tick. A configured custom user claim also counts.
  The operator reads that claim value from the person's `User` object, which stores it at sign-in.
  Only a string claim counts.
  The Cell tab Permissions panel lists the member roles of each tenant.
  A cell on a member cluster also grants this role to the subjects of core bindings with pipelines write:
  a tenant-scoped binding for its tenants, and a cluster-wide binding for every tenant.
  The Cell tab Permissions panel shows the member roles that the member's own operator renders.
- **Service identity.** Builds in the folder run as `svc-<tenant>`, a synthesized identity
  with no user record. A scan of a multibranch project or an organization folder runs as the system identity, so it can read the folder credentials.
- **Cloud and agent namespace.** The tenant gets one restricted Kubernetes cloud pointed at
  `spec.pipelines.agentNamespace`. A pipeline selects it with `agent { label '<tenant>-default' }` or `cloud: '<tenant>'`;
  `agent any` lands on the default cloud, which the agent fence refuses. See [Tenant pod identity](tenant-pod-identity.md).
- **Projected credentials.** A `Secret` labelled `varroa.dev/tenant-credential: "true"` in the
  agent namespace becomes a folder-scoped Jenkins credential:

  ```yaml
  apiVersion: v1
  kind: Secret
  metadata:
    name: payments-github-token
    namespace: tenant-payments
    labels:
      varroa.dev/tenant-credential: "true"
    annotations:
      varroa.dev/credential-id: github-token
      varroa.dev/credential-kind: secretText
      varroa.dev/credential-description: "GitHub deploy token"
      varroa.dev/allowed-hosts: github.com
  stringData:
    secret: <token>
  ```

  Jenkins does not read `varroa.dev/allowed-hosts`. The operator uses a `usernamePassword` or
  `secretText` credential for its own forge calls only when this annotation lists the forge host.
  The end of a [commit status](commit-status.md#interrupted-builds) is such a call. A
  [declaration](../config/pipeline-secrets.md#forge-calls-of-varroa) serves these calls too.

  `varroa.dev/credential-kind` selects one of these kinds:

  | Kind | Data keys | Notes |
  |---|---|---|
  | `usernamePassword` | `username`, `password` | |
  | `secretText` | `secret` | |
  | `sshPrivateKey` | `privateKey`, `username`, optional `passphrase` | |
  | `secretFile` | `file` | Annotation `varroa.dev/credential-filename`, default the Secret name |
  | `certificate` | `keystore` (binary PKCS#12), optional `password` | |
  | `githubApp` | `appID`, `privateKey` (PKCS#8 PEM), optional `owner`, `apiUri` | Convert with `openssl pkcs8 -topk8 -nocrypt` |

  Varroa skips a `Secret` with a missing key, an unknown kind, or a duplicate id, and records
  it in `TenantWarnings`. It also skips `secretFile`, `certificate`, or `githubApp`
  values over 64 KiB, and a keystore that is not binary PKCS#12. A namespace whose Secrets the operator may not read gives one such entry. Projected credentials share a 512 KiB budget per cell; a credential that does not fit is skipped with a `TenantWarnings` entry. A library that names a skipped credential holds the folder (`ItemsHeld`). When a read of a `Secret` fails, for example during a restart of the API server, Varroa skips nothing. The cell keeps its last configuration, and its controller shows `BundleFailed` until a read works again. An approval, a rollout pause, or an earlier wave can still hold the change after that. A change of another tenant on that cell waits too. A value reaches Jenkins as written, `${`
  included. The controller diff drops comments and shows each credential as
  `<redacted>`, so a rotation shows no change. A GitHub deploy key:

  ```yaml
  apiVersion: v1
  kind: Secret
  metadata:
    name: payments-deploy-key
    namespace: tenant-payments
    labels:
      varroa.dev/tenant-credential: "true"
    annotations:
      varroa.dev/credential-id: github-deploy-key
      varroa.dev/credential-kind: sshPrivateKey
  stringData:
    username: git
    privateKey: |
      <OpenSSH private key>
  ```

  Example with `kubectl`:

  ```bash
  kubectl -n tenant-payments create secret generic payments-kubeconfig --from-file=file=./kubeconfig
  kubectl -n tenant-payments label secret payments-kubeconfig varroa.dev/tenant-credential=true
  kubectl -n tenant-payments annotate secret payments-kubeconfig \
    varroa.dev/credential-id=payments-kubeconfig varroa.dev/credential-kind=secretFile
  kubectl -n tenant-payments create secret generic payments-signing \
    --from-file=keystore=./signing.p12 --from-literal=password=<password>
  kubectl -n tenant-payments label secret payments-signing varroa.dev/tenant-credential=true
  kubectl -n tenant-payments annotate secret payments-signing \
    varroa.dev/credential-id=payments-signing varroa.dev/credential-kind=certificate
  ```

  A [runner](runners.md) credential uses the same data keys as `sshPrivateKey` in its own labelled `Secret`. A cell trusts a git host key on the first connection, because an agent
  pod has no `known_hosts` file. To pin host keys, set
  `security.gitHostKeyVerificationConfiguration.sshHostKeyVerificationStrategy` in the cell's own
  bundle.
- **Declared credentials.** A tenant can [declare an id](../config/pipeline-secrets.md#declare-a-credential)
  that Jenkins reads from the secrets engine. Varroa then skips the `Secret` with the same id.
- **Folder libraries.** A tenant folder can load shared libraries. See [Tenant shared libraries](tenant-libraries.md).

## Isolation controls

Five controls confine a tenant:

1. **Network policy.** `networkPolicy.cellIsolation.enabled` renders one `NetworkPolicy` per cell.
   See [Isolate cells](../install/network-policies.md#isolate-cells).
2. **Cloud restriction.** Each tenant's Kubernetes cloud serves its own folder only. A tenant item
   that sets the `kubernetes` folder property holds the tenant folder. The operator also restricts
   each Kubernetes cloud of the cell's own bundle, so no tenant build can use one. A `podTemplate`
   step must name the tenant cloud, or it fails with `Not authorized to use Kubernetes cloud`.
   A tenant that already set this property is held, and its present folders stay on the cell
   until the cell pod is replaced. Replace the cell after the upgrade when a tenant shows this hold.
   The admission policy refuses a pod whose ServiceAccount is not listed. See [Tenant pod identity](tenant-pod-identity.md).
3. **Agent fence.** The plugin refuses a build on a node labelled for another tenant or on an
   unlabelled node.
4. **Build identity.** The plugin authenticates every build, including a Pipeline `node` block, as
   `svc-<tenant>`. That identity reads only its own folder's credentials and items. A scan of a multibranch project or an organization folder runs as the system identity instead.
5. **Script sandbox.** Tenant code is sandboxed. See [Script approvals](script-approvals.md).

## The tenant webhook door

The door paths, the forge rules, and the token fence are in [Tenant webhooks](webhooks.md).

## Placement lifecycle

The placement pass binds one `Tenant` to one cell, and records it in `Tenant.status.placement`
(`cluster`, `cell`, `cellNamespace`, `generation`). `generation` rises only when the bound cell
changes.

**Move.** An involuntary move happens when the bound cell reports `evacuate` or is gone. The pass
writes the new placement first, then both cells' tenant lists. A claim carrying an older
generation is refused, so a lost cell never grants a build after the move.

A voluntary move (a rebalance, a profile change, or a pool change) waits. It starts only when an applied standby can take slot 0, or a ready cell of the new profile or pool has a free tenant slot. Until then, the tenant keeps building on its old cells and reports `MembersStale`. The reconciler then drops the
tenant's folder from slot 0's old cell and from each member cell on the old profile or pool
(`Placed=False`, reason `TenantMoving`). Every other member keeps the folder and keeps building,
so a standby that takes slot 0 starts warm. It waits until those cells confirm the folder is
idle. Any of those cells that runs no pod counts as idle at once. It then does the same two-step move. When no such cell is left at that point, the tenant returns to `MembersStale` and the old cells get the folder back. [Tenant Slots](tenant-slots.md#a-profile-or-pool-change-moves-every-member)
describes how the other members move.

**Roll.** A cell that reports `CellReady=False` past `cells.unreadyGracePeriod`, for a reason
other than the three configuration gates, gets its pod deleted once and the reason `CellRolled`.
The roll waits up to 30 minutes from the pod start while an init container runs without a
restart. It also waits while kubelet pulls the image of the first init container. The pull
runs from the `Pulling` event of that container until its `Pulled` event. The `CellReady`
message then names the image. The grace
counts from the init finish. A pod that has not started Jenkins gets a
30-second delete grace.

A `MiteUnreachable` roll needs a second fact, because a missing presence record can come from
the message bus. While the pod is `Ready`, or the pod read fails, the roll and the eviction wait.
They also wait while the gateway holds the mite stream open with no heartbeat, because the stall
can be in the gateway. The `CellReady` message then starts with `roll held:` and names each fact.
When that gateway stops, its presence record expires after 90 seconds, and the wait for the open
stream ends. A failed presence read of the cell starts
the grace count again. These waits end 30 minutes after `unreadySince`, or at the grace when the
grace is longer. After such a roll, the eviction waits one more grace period, so the new pod can
connect. The operator logs each pod delete at WARN with the cause, and the `cell.rolled` activity
event carries it. The cause names the age of the last mite heartbeat that the operator saw. The
event also names the deleted pod in its `instance` field.

**Teardown** frees the placement record and the name at once.

A failed delete of the cloud identity holds the finalizer after the placement is gone. The condition `CloudIdentityReady` and the tenant warning `CloudIdentityFailed` name the object. The remedy is to give the operator the right that the error names. See [The identity of a tenant cloud](tenant-pod-identity.md#delete-a-tenant).

**Eviction.** Past twice that grace period, the operator sets `status.cell.evacuate`, and every
tenant moves off on its next placement tick. The init wait and the `MiteUnreachable` wait apply here too. Only recovery clears
`evacuate`, `unreadySince`, and `rolledAt`.

### Stop a cell

- The cell reports `CellReady=False` with the reason `NotProvisioned`.
- A build that ends before the pod exits keeps its result.
- Each tenant stays for twice the grace period (default 10 minutes). Then it moves to an applied
  and ready standby, or another ready cell. With none, slot 0 stays bound, and a
  [higher slot](tenant-slots.md#a-standby-takes-a-slot-whose-holder-dies) becomes empty.
- The command of a new run waits for the stopped cell, and starts only if you power it on before
  the move. A granted build can [start on the new cell](cell-loss.md#the-re-fire).
- After a power-on before the eviction, the tenants stay if the cell is ready within twice a new
  grace period.

A pool does not replace a stopped cell. To remove it, delete its `Controller`. A hibernated cell
keeps its tenants: new work wakes it.

## Troubleshoot placement

Every `Placed` reason on a `Tenant`:

| Reason | Status | Meaning | Action |
|---|---|---|---|
| `TenantPlaced` | True | The tenant is bound to a cell and ready. | None. |
| `TenantMoved` | True | An involuntary move landed on a new cell. | None. The old cell's schedule purge retries in the background. |
| `MembersApplied` | True | Every slot and standby holds a cell, and every member's cell reports the tenant applied. | None. |
| `MembersStale` | True | Every slot and standby holds a cell, and one member is stale. The tenant still builds. | Wait for a free cell in the pool, or raise the pool's `maxCells`. See [a profile or pool change](tenant-slots.md#a-profile-or-pool-change-moves-every-member). |
| `RecordStoreUnsupported` | False | `recordStore.enabled` is false. | Enable the record store. |
| `BlobTierUnsupported` | False | `recordStore.blobs.mode` is not `s3`. | Set the blob tier to `s3`. |
| `ProfileNotFound` | False | `spec.pipelines.profile` names no `JenkinsVersionProfile`. | Create the profile, or fix the name. |
| `CellPoolNotFound` | False | `spec.pipelines.cellPool` names no pool, or names one serving another profile. The message names the profile the pool serves. | Create the pool, or fix the name. |
| `AgentNamespaceUnmanaged` | False | `agentNamespace` is missing from `spec.namespaces`, or Varroa does not manage it. | Add it to `spec.namespaces` as a managed namespace. |
| `AgentNamespaceReserved` | False | `agentNamespace` is the namespace of the Varroa release. A new Tenant gets no cell. | Set `agentNamespace` to another namespace. See [Tenant pod identity](tenant-pod-identity.md#an-agent-namespace-that-is-the-release-namespace). |
| `AwaitingCell` | False | No cell of the tenant's pool is enabled, ready, not evacuating, and under its resolved capacity. | Wait for the pool to create a cell, or raise its `warm` or `maxTenantsPerCell`. |
| `CellCapReached` | False | The tenant's pool sits at its `maxCells` and no cell is free. | Raise `maxCells`, or move the tenant to another pool. |
| `SlotPending` | False | At least one active slot holds no cell. | Raise the pool's `maxCells`. |
| `StandbyPending` | False | Every active slot holds a cell, and at least one standby does not. | Raise the pool's `maxCells`. |
| `TenantMoving` | False | A voluntary move is waiting for the old cell to finish draining the tenant's folder. | Wait. Check `status.pendingItemDeletions` for a stuck delete on the old cell. |
| `CellNotReady` | False | The tenant stays on its cell, which reports `CellReady=False` without an `evacuate` signal. | Diagnose the cell's own `CellReady` reason below. |
| `AgentServiceFailed` | False | An agent Service write or delete failed. The placement is kept. | See [Agent Services](agents.md). |
| `TenantTeardownPending` | False | Teardown waits for the schedule purge or the old cell's drain to confirm. | Wait. The pass retries up to ten times, or waits ten minutes when the cell is unreachable. |

Every `CellReady` reason on a cell `Controller`:

| Reason | Status | Meaning | Action |
|---|---|---|---|
| `Connected` | True | The cell is provisioned and accepts tenants. | None. |
| `RecordStoreUnsupported` | False | `recordStore.enabled` is false. | Enable the record store. |
| `BlobTierUnsupported` | False | `recordStore.blobs.mode` is not `s3`. | Set the blob tier to `s3`. |
| `ArtifactStorageLocal` | False | The `ArtifactStorage` condition is not `External`. | Pin `artifact-manager-s3` and fix the credential that the condition names. |
| `NotProvisioned` | False | The cell's phase has not reached `Connected` yet. | Wait, or check pod status. |
| `MiteUnreachable` | False | The mite stream is lost or silent. The roll applies after the pod stops being `Ready` and the gateway closes the stream, or after 30 minutes. | Check the gateway and the mite container log. |
| `CellRolled` | False | The operator already deleted the pod once to recover. The condition message names the original fault. | Diagnose the reason in the message. If it recurs, that condition is not self-healing. |

## Rehydration

The operator seeds each job's build history onto a fresh cell pod after a move or a roll,
keeping `currentBuild.previousBuild` and the build-number sequence correct.

Each seed carries the job's next build number, its newest successful build, and up to
`rehydrateBuilds` further builds, newest first, with parameters and changesets. A multibranch
child seeds only after branch indexing creates it; the operator retries until then or until
`rehydrateDeadline` passes. The mite seeds a job that the same push creates, so a roll needs no second push. The mite drops the records of a deleted job. After a branch scan of the folder finishes with `SUCCESS` and does not list a branch, the next desired-state apply drops that branch's records.

`Tenant.spec.pipelines` settings for rehydration and the ledger:

| Setting | Default | Range |
|---|---|---|
| `rehydrateBuilds` | `10` | `0` to `100` |
| `rehydrateDeadline` | `30m` | `1m` to `24h` |
| `interruptedRetry` | `manual` | `manual` or `automatic` |
| `concurrency` | `allow` | `allow` or `cancelInProgress` |
| `cronBackstop` | `true` | `true` or `false` |
| `cronCatchUp` | `one` | `one` or `none` |
| `cronGrace` | `5m` | `1m` to `60m` |

**Troubleshoot rehydration.** Every `Rehydrated` reason:

| Reason | Status | Meaning | Action |
|---|---|---|---|
| `TenantRehydrated` | True | Every selected seed reached the cell. | None. |
| `RehydrationPending` | False | A bundle is outstanding, or a job is deferred. Only deferred jobs and jobs with no number seed wait. Above 256 jobs of either kind for a tenant, or past a cell-wide size limit, the largest tenants wait whole. | Wait; the operator resends after a result or a timeout. |
| `RehydrationTruncated` | False | Seeds exceed one bundle. Only jobs with no build number wait. Above 256 such jobs, the whole tenant waits. | Wait; number-only bundles cover every job before full records resume. |
| `RehydrationFailed` | False | The mite rejected the bundle, could not reload a job, or `rehydrateDeadline` passed. Past the deadline, the deferred jobs build with no seeded history. A bundle that never applied holds every build of the tenant on that cell. | Read the message. The operator sends such a bundle again, and the builds start when it applies. If the hold stays, run `varroactl restart controller <namespace>/<cell>`. See `BranchScanFailed`. |

A build can still wait on the claim reason `NOT_READY` while `Rehydrated` is `True`; the
claimer retries. The operator applies a rehydration result and announces the seed within
seconds, so the first build after a cell roll waits about one claim retry.

While a seed is outstanding, the queued run and its commit status show no reason. Read the
`Rehydrated` condition of the `Tenant` instead. A build that waits one hour leaves the queue.

## Interrupted runs

The recorder marks a `RUNNING` run interrupted only when its cell process is gone.
[Cell loss](cell-loss.md) describes the signals, the windows, and the reasons. The same marks
apply to a single-tenant controller whose pod is replaced.

Set `interruptedRetry: automatic` to retry an interrupted run once on the job's home slot; the
default, `manual`, leaves the retry to a user. The retry sends the same parameter values, also to a
new cell pod that did not build the job yet. A run with a password parameter gets no automatic
retry, because Varroa does not store the value. See
[Re-run a build with a password parameter](../tutorials/run-operations.md#re-run-a-build-with-a-password-parameter).
A run with a [very long parameter value](../tutorials/run-operations.md#re-run-a-build-with-a-long-parameter-value)
gets none too.

## Backstop scheduler

Each cell exports each job's next three cron occurrences, and the store keeps recent passed ones.
The recorder checks them against its ledger every minute. After a cell restart, a
[Jenkinsfile cron trigger](../config/items.md#schedule-a-job) is not exported until the job
builds again.

An occurrence becomes a candidate once older than `cronGrace` with no matching ledger entry. The recorder triggers the build, keyed by the job path and
the occurrence's minute, so a late cell fire and a backstop fire never both run.

`cronCatchUp` decides what several misses of one job fire: `one` (default) fires the newest and
counts the rest; `none` fires nothing and counts every miss. A long hibernation can exhaust the
three-occurrence horizon. A fire wakes a hibernated controller, which then exports a fresh
horizon. A trigger for a controller that never wakes expires after 24 hours. A cell roll loses no
occurrence; see [Cell loss](cell-loss.md#a-backstop-fire-during-a-cell-roll).
