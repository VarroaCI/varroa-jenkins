# Multi-Tenancy

Use a Kubernetes namespace for each tenant or workload boundary. A cluster-scoped `Tenant` grants Varroa access to its namespaces and can create those namespaces.

## Onboard a tenant

```yaml
apiVersion: varroa.dev/v1alpha1
kind: Tenant
metadata:
  name: payments
spec:
  displayName: Payments
  subjects:
    - kind: Group
      name: payments-tenant
  namespaces:
    - tenant-payments
  roleRef: developer
  provisionNamespaces: true
```

Apply the resource, then inspect its status:

```bash
kubectl apply -f tenant.yaml
kubectl get tenant payments -o yaml
```

`namespaces` must name at least one namespace. The API server refuses an empty list. `roleRef` defaults to `developer`. `members` names local users; `subjects` names identities from the configured provider.

`members` and `subjects` are optional. A `Tenant` with neither gives access to nobody. Give access with a separate role binding. See [Varroa RBAC](../security/varroa-rbac.md).

The names `runs` and `overview` are reserved. The pipelines API uses them as routes.

## Control namespace access

Only configured deployable namespaces accept controller creation. Configure them through the installation values or a `Tenant`; then use [Varroa RBAC](../security/varroa-rbac.md) to grant API access and [Jenkins RBAC](../security/jenkins-rbac.md) to grant Jenkins permissions.

Tenants own their namespace membership and bindings. Do not manually edit generated access objects. If a user gets `403`, verify their identity, Tenant membership, namespace scope, and role binding. If creation is rejected, verify that the namespace is deployable.

## Change a tenant through the API

Change a tenant with `PUT /api/v1/tenants/{name}`. Read the tenant first. Send the `metadata.resourceVersion` of that read in the body. The write then changes only that version of the `Tenant`. It keeps the labels, annotations, owner references, and finalizers of the stored `Tenant`. It removes explicit empty lists such as `members: []`, so a GitOps tool can show a difference that has no effect.

A stale version answers `409` and writes nothing. A body without `metadata.resourceVersion` only creates a tenant, and only an administrator can create one. When the tenant exists, that body answers `409`. On a `409`, read the tenant again and repeat the change.

The dashboard tenant form and `varroactl edit tenant` send the version of their read. When another writer changed the tenant, the save stops with a conflict note. Reload the page or run the edit again.

## Onboard a pipelines tenant

A `Tenant` can also become a pipelines tenant: it shares a cell controller with other tenants instead
of running its own controller.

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
    serviceAccounts: [deployer]
    composedBundleRef:
      name: payments-pipelines
      namespace: tenant-payments
```

Each pipelines tenant has its own cloud identity. Give no right to the ServiceAccount `default` of the agent namespace. Each pipeline of the tenant can use each right of `default`. See [Give no right to default](tenant-pod-identity.md#give-no-right-to-default).

Keep no ServiceAccount token Secret in an agent namespace. A pod can mount each Secret of its namespace.

The policy limits the ServiceAccount of a pod. It does not limit other pod content. Pod Security Admission of the agent namespace limits that content. An identity that can create pods in a namespace can use each ServiceAccount there, so give this right in a separate namespace only. A webhook authorizer of the cluster takes part in the check, and it can grant `use` itself. Give no Controller a name that starts with `varroa-cloud-`. See [Tenant pod identity](tenant-pod-identity.md#limits).

`spec.pipelines.serviceAccounts` names each ServiceAccount of the agent namespace that the pipelines
of the tenant can use. The administrator creates each listed ServiceAccount and its bindings. The
list applies to each pipeline of the tenant, a pull request build included. A strict separation
needs a second Tenant. The names `default` and `varroa-agent-<tenant>` need no entry. A tenant
pipelines administrator cannot change the list. See [List the ServiceAccounts of a tenant](tenant-pod-identity.md#list-the-serviceaccounts-of-a-tenant).

The namespace of the Varroa release is refused as an agent namespace. The API answers `400`. A placed tenant that uses it keeps its cell, and its new agent pods are refused. See [An agent namespace that is the release namespace](tenant-pod-identity.md#an-agent-namespace-that-is-the-release-namespace).

`pipelines.agentNamespace` must be one of `spec.namespaces`. A `pipelines` block requires `profile` and `agentNamespace`. The API refuses a block without either field with `400`, and the error names the field. A placement reconciler binds the
`Tenant` to a cell that matches `pipelines.profile`, and the `Tenant`'s `Placed` condition reports
the result. See [Cells and pipelines tenants](cells.md) for the cell prerequisites, what a tenant
gets, and how to troubleshoot a placement or a cell that will not accept it.

A pipelines tenant can also register machines it owns as [external runners](runners.md), agents
that connect over SSH or WebSocket instead of running as Kubernetes pods.

`spec.pipelines` also carries seven settings for build-history rehydration, interrupted runs,
job concurrency, and the backstop scheduler:

| Setting | Default | Range |
|---|---|---|
| `rehydrateBuilds` | `10` | `0` to `100` |
| `rehydrateDeadline` | `30m` | `1m` to `24h` |
| `interruptedRetry` | `manual` | `manual` or `automatic` |
| `concurrency` | `allow` | `allow` or `cancelInProgress` |
| `cronBackstop` | `true` | `true` or `false` |
| `cronCatchUp` | `one` | `one` or `none` |
| `cronGrace` | `5m` | `1m` to `60m` |

See [Cells and pipelines tenants](cells.md#rehydration) for what each setting controls.

A tenant can also keep its runs for a shorter time than the store. The section below describes the rules.

## Tenant and job retention windows

A pipelines tenant can keep its runs for less time than the store-wide `runs` window. An operator
sets the window on the `Tenant`:

```yaml
spec:
  pipelines:
    retention:
      runs: 30d
      jobs:
        - job: "pr-*"
          runs: 7d
        - job: "release/**"
          runs: 365d
```

The effective window of one run follows these rules:

- A job rule whose glob matches the job path sets the window. The first matching rule wins.
- Without a matching rule, the tenant `runs` window applies.
- Without a tenant window, the store-wide `runs` window applies.
- The store-wide `runs` window caps every result. A longer window never keeps a run past the store
  limit.

Job globs use the export grammar. `*` matches within one folder level, `**` crosses folders, and
`?` matches one character. The glob names the job without its tenant folder.

The tenant and job windows delete single runs. A deleted run takes its stages, tests, test cases,
artifacts, log, and run state with it. Logs and artifacts never outlive their run. The hourly
retention round deletes at most 1000 runs for each job and 10000 runs in total. A large backlog
drains over several rounds. The build-number watermark and the claim ledger stay, so no build
number is reused.

The tenant home page shows the effective window for the tenant and for each job rule. Only an
operator can change `retention`. A pipelines administrator of the tenant cannot.

On a cell, `buildDiscarder` on a job does not change the record store. Use `retention` instead.


## Cap concurrent builds across jobs

A pipelines tenant can limit how many builds of a set of jobs run at one time. A pipelines
administrator of the tenant sets the limits in `concurrencyLimits`:

```yaml
spec:
  pipelines:
    concurrencyLimits:
      - name: deploys
        jobs: ["deploy/*", "release/**"]
        max: 1
      - name: tests
        jobs: ["test/*"]
        max: 4
```

Each limit names a set of jobs and a maximum. A build over the maximum waits in the queue. The
job globs use the same grammar as the retention rules. The name must be a DNS label, unique in
the list.

A build that waits holds no build number. When a running build ends, the oldest waiting build
of that limit starts first. A build from source control or from a cron schedule waits in the
queue with no run record. It shows only in the **Waiting** list of its job page. The **Waiting** list updates live.

The cell pool can cap the builds of one tenant on one cell. See [Cell pools](cell-pools.md).

## Narrow a tenant grant to some of its jobs

A `VarroaRoleBinding` scoped to a tenant accepts an optional `jobs` list of
folder-relative globs. See
[Varroa RBAC](../security/varroa-rbac.md#scope-a-binding-to-a-pipelines-tenant) for the grammar
and the dashboard editor.

A `jobs` glob is a Varroa rule. It narrows what Varroa shows and what Varroa starts. It changes
nothing inside Jenkins. Jenkins keeps one item role per tenant, which covers the tenant's whole
folder. Varroa defines no folder-level Jenkins role.

## Pipeline templates on a shared cell

A cell delivers each placed tenant's [pipeline templates](../config/pipeline-templates.md) with
that tenant's folder name attached. A job in one tenant's folder resolves only that tenant's
templates and the operator's own fleet-wide templates, whose folder is empty. A job cannot resolve
another tenant's template.

A tenant's template naming a `spec.scmDefinition.credentialsId` resolves that credential in the
tenant's own folder credential store only. A fleet-wide template, whose folder is empty, may
resolve a system-store credential. This keeps a shared cell's per-tenant isolation: no tenant's
template can reach another tenant's build, and no tenant's template can reach a credential the
tenant does not own.

## Export a job, a lock, or an agent task to another tenant

A pipelines tenant grants another tenant access to its jobs, its fleet locks, or its agent tasks on its own
`Tenant`, under `spec.pipelines.exports`:

```yaml
spec:
  pipelines:
    profile: jenkins-lts
    agentNamespace: tenant-platform
    exports:
      - job: "release/*"
        callers: ["payments", "search"]
      - locks: ["deploy-prod"]
        callers: ["payments"]
```

Each entry sets exactly one of `job`, `locks`, or [`tasks`](../config/cross-tenant-pipelines.md#export-an-agent-task),
plus `callers`, the list of Tenant names allowed to use it. An edit to `exports` takes one reconcile tick to reach the record store that enforces
the grant. See [Cross-tenant pipelines](../config/cross-tenant-pipelines.md) for the caller-side
`varroa` steps and the fleet lock.

## Credentials of the secrets engine

A pipelines administrator of the tenant writes `spec.pipelines.secrets`. Each entry connects a
credential id with a secret of the [secrets engine](secrets-engine.md). It holds no value, and the
engine decides each read. No other tenant finds the id, and the rule on `tenant` stops a declaration
that names a path of another tenant. See [Declare a credential](../config/pipeline-secrets.md#declare-a-credential).

## Anonymous build badges

A pipelines tenant can serve a status badge for each of its jobs without a session. The badge is
off by default. Turn it on under `spec.pipelines.badge`:

```yaml
spec:
  pipelines:
    badge:
      enabled: true
```

The badge URL holds the tenant's badge token in its path, so the URL is the credential. A caller
with the URL reads the job name and its last result. The operator mints the token once. To rotate
it, clear the token. The next reconcile tick mints a new one, and the old URLs answer 404. A tenant on a member cluster
takes the new token on the next operator tick after the clear, so its old URLs answer 404 a little
later:

```sh
kubectl patch tenant payments --subresource=status --type=json \
  -p '[{"op":"remove","path":"/status/pipelines/badgeToken"}]'
```

The Varroa access log shows `***` in place of the badge token. An ingress controller or a proxy can
log the full URL. See
[Door tokens in the access log](../install/ingress.md#door-tokens-in-the-access-log).

## Start a run from a pull-request comment or a check re-run

A pipelines tenant can start a run from a forge event. A pipelines administrator of the tenant
sets the rules in `triggers`:

```yaml
spec:
  pipelines:
    triggers:
      commentPattern: "^/retest$"
      checksRerun: true
```

- `commentPattern` is an RE2 pattern of at most 256 characters. A new pull-request comment on
  GitHub, Gitea, or Forgejo that matches it starts a run of the pull-request job. The pattern is
  matched against the trimmed comment body. An empty pattern turns comment triggers off. The
  default is off.
- `checksRerun` lets a GitHub check re-run request start a run. The default is on. Gitea and
  Forgejo send no such request.

A run that a comment starts names the commenter as its actor. The run shows the comment as its
cause. Only a writer of the repository starts a run. The webhook page lists
[the checks that the door applies](webhooks.md#start-a-run-from-a-comment) and the credential
that they need.
One event starts at most eight jobs.
