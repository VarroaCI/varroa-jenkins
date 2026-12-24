# Install with Helm

The OCI chart installs the operator, gateway, BFF, dashboard, NATS JetStream, and CRDs. The operator seeds default Jenkins version profiles on start. See [Jenkins Versions](../config/jenkins-versions.md#default-profiles). Dex is enabled by default. Network policies and the in-cluster update center are opt-in.

Complete [Prerequisites](prerequisites.md) first.

## Prepare Values

This example uses a direct OIDC provider and nginx ingress:

```yaml
global:
  domain: example.com

managedNamespaces:
  - jenkins-platform

auth:
  mode: oidc
  dashboardUrl: https://app.example.com
  cookieDomain: .example.com
  oidc:
    issuer: https://login.example.com/
    clientId: varroa
    clientSecret: "<client-secret>"
    redirectUrl: https://app.example.com/api/v1/callback

dex:
  enabled: false

ingress:
  enabled: true
  className: nginx
  annotations:
    cert-manager.io/cluster-issuer: letsencrypt-prod
  tls:
    - hosts: [app.example.com]
      secretName: varroa-dashboard-tls
```

Create every namespace in `managedNamespaces` before creating controllers. An empty list allows the operator and BFF to manage workloads in any namespace. Register the exact redirect URL with the identity provider and protect the values file because it contains credentials.

Set `auth.oidc.issuer` when `dex.enabled` is `false`. The render fails without it, and the error names the value.

See [Ingress](ingress.md) and [Authentication](../security/authentication.md) for other routing and identity modes.

## Install

```bash
kubectl create namespace jenkins-platform
helm install varroa oci://ghcr.io/varroaci/charts/varroa \
  --version <version> \
  -n varroa-system --create-namespace \
  -f values.yaml
```

Pin a released chart version.

## Verify

```bash
helm status varroa -n varroa-system
kubectl get pods,pvc -n varroa-system
kubectl get crd -o name | grep 'varroa.dev'
kubectl get jenkinsversionprofile
```

Wait for all control-plane pods to become `Ready`. NATS cannot start until its volumes bind. The dashboard denies actions until the signed-in identity has a [Varroa role binding](../security/varroa-rbac.md).

## Important Values

| Area | Values |
|---|---|
| Namespace scope | `managedNamespaces` |
| Components | `operator.enabled`, `gateway.enabled`, `bff.enabled`, `frontend.enabled`, `dex.enabled`, `nats.enabled` |
| Authentication | `auth.*`, `dex.*` |
| Dashboard routing | `global.domain`, `frontend.host`, `ingress.*` |
| Control-plane capacity | `operator.*`, `gateway.hpa.*`, `bff.hpa.*` |
| Control-plane node spread | `operator.affinity`, `gateway.affinity`, `bff.affinity`, `recorder.affinity`, `agentRunner.affinity` |
| NATS server and storage | `nats.container.image`, `nats.config.cluster.*`, `nats.config.jetstream.fileStore.pvc.*`, `nats.config.merge.ping_interval`, `nats.config.merge.ping_max`, `jetStreamReplicas` |
| NATS bus address | `bus.url` |
| Activity retention | `recordStore.retention.activity` |
| Restart copy retention | `recordStore.retention.restartSource` |
| Network isolation | `networkPolicy.*` |
| MCP OAuth | `auth.mcp.oauth.*`, `networkPolicy.clientMetadataEgress.*` |
| Plugin service | `updateCenter.*` |
| Build record store | `recordStore.*` |
| Build recorder component | `recorder.*` |
| Build record store network isolation | `networkPolicy.recordStore*` |
| Cell pools | `cells.*` |
| Agent tasks | `agentTasks.*` |
| Telemetry | `telemetry.*` |

Gateway and BFF HPAs require the Kubernetes metrics API. Telemetry export remains inactive until `telemetry.endpoint` is set.

The operator, gateway, BFF, recorder, and Tenant agent runner pods prefer separate nodes by default. See [Node Spread](../architecture/scaling.md#node-spread).

Every bus client reads `bus.url`. An empty value uses the in-cluster NATS Service. No component has its own bus address value. Helm refuses `operator.busURL`, `gateway.busURL`, and `bff.busURL` at render time. With `nats.enabled: false`, set `bus.url` to your external NATS. Helm refuses an empty `bus.url` in this configuration, because the release has no NATS Service. With network policies on, also set `networkPolicy.coreNatsEgress.cidrs`. See [External NATS bus](network-policies.md#external-nats-bus).

The BFF and the gateway need the operator in the same release. The BFF reads the `varroa-mite-signing-key` Secret at start, and the gateway reads the `varroa-ca` Secret. Only the operator creates them. Helm refuses `bff.enabled: true` or `gateway.enabled: true` with `operator.enabled: false` at render time. A hive install renders no BFF, so the BFF check does not apply there.

Each `cells.*` value seeds a `CellPool` the operator creates. None of them configures a live pool,
and an upgrade never rewrites the spec of a pool that already exists. Scale a live pool by editing
the `CellPool` object. See [Cells and pipelines tenants](../operations/cells.md). Helm refuses a
`cells.maxTenantsPerCell` below 1 or above 64 and a `cells.warmPool.perProfile` below 1 at render time. Each
of the two must be a whole number that fits a 32-bit integer.

`cells.cellTemplate` seeds the resources and node spread of the cells in a new pool. See
[Default template](../operations/cell-pools.md#default-template).

### Agent Tasks

Agent tasks are off by default. `agentTasks.enabled: true` needs `agentRunner.enabled: true` and an
`agentTasks.shim.image` with a digest (`@sha256:`). Helm refuses the render without them. Helm also
refuses `agentTasks.enabled: true` in hive mode. The sandbox needs
[Agent Substrate](../agents/agent-task-install.md). These values set the limits and the sandbox:

| Value | Default | Meaning |
|---|---|---|
| `agentTasks.shim.image` | | Image of the program that starts the command in the sandbox. |
| `agentTasks.maxTasksPerTenant` | `20` | Accepted `AgentTask` objects of one Tenant. |
| `agentTasks.maxTimeout` | `4h` | Maximum of `spec.limits.timeout`. |
| `agentTasks.limits.cpu`, `agentTasks.limits.memory` | `2`, `4Gi` | Maximum of the task limits. |
| `agentTasks.maxBundleBytes` | `33554432` | Maximum size of the git bundle of one run. At most `67108864`. |
| `agentTasks.bundles.operatorMemoryLimit` | `1536Mi` | Memory limit of the operator with agent tasks on. It replaces only the default `operator.resources.limits.memory` (`512Mi`), or an absent limit with no own memory request. Your own limit stays. Agent tasks need `1536Mi`. A lower limit can end the operator during a check of a bundle. |
| `agentTasks.bundles.maxBytes` | `1073741824` | Maximum size of the bucket that holds the git bundles. |
| `agentTasks.substrate.*` | | Namespaces, atespace, worker selection, and trust bundle of the Agent Substrate install. |
| `agentTasks.substrate.gatewayEgressPolicy.*` | Off | Calico policy that [restricts the egress gateway](../agents/agent-task-install.md#restrict-the-egress-gateway), its allowed targets, and more denied ranges. |
| `agentTasks.reach.allowedInternalHosts` | `[]` | Internal host names that a task may reach. |
| `agentTasks.probe.privateCanaryHost` | | Private host name that a [probe run](../agents/agent-task-images.md#probe-an-image) must not reach. |

Each release publishes the shim image for `linux/amd64` and `linux/arm64`. Read the digest of the
release that you install:

```bash
docker buildx imagetools inspect ghcr.io/varroaci/varroa-jenkins-task-shim:<version> \
  --format '{{.Manifest.Digest}}'
```

Set `agentTasks.shim.image` to `ghcr.io/varroaci/varroa-jenkins-task-shim@<digest>`. Set the digest of
the new release on each upgrade. An older shim does not make the branch `varroa-target`, so a run that must solve a conflict fails.

### BFF ConfigMap Access

The BFF is the internet-facing component. Its ClusterRole grants no `configmaps` rule in any mode,
so the BFF cannot read every ConfigMap in the cluster. It reaches a ConfigMap through two channels
only.

The first channel is a Role in the release namespace. It covers the plugin sets that version
profiles materialize.

The second channel is a per-bundle grant. The operator writes a `Role` and a `RoleBinding` named
`<bundle>-content-reader` beside each composed bundle's content ConfigMap, in that bundle's own
namespace. The Role grants `get` on that one ConfigMap by name. It grants no `list` and no `watch`.
Both objects carry the bundle's owner reference, so Kubernetes removes them with the bundle.

The operator learns the subject from the `VARROA_BFF_SERVICE_ACCOUNT` variable, which the chart
sets on the operator deployment. A hive install deploys no BFF. The chart leaves the variable
unset there, and the operator writes no grant.

The operator needs `configmaps` `get` and `roles` write in each namespace where it reconciles a
bundle. Kubernetes escalation prevention permits a Role write only for permissions the writer
already holds. Scoped mode keeps both grants in the release namespace and in every listed
namespace, so the grant still works.

The build record store defaults to off (`recordStore.enabled: false`). When enabled,
`recordStore.postgres.mode` defaults to `cnpg` and needs the CloudNativePG operator installed
first; `recordStore.blobs.mode` defaults to `postgres`; and `recordStore.retention` defaults to
`runs: 365d`, `logs: 90d`, `artifacts: 30d`, `activity: 30d`, `restartSource: 7d`. Each retention
value takes the form `<n>d`, a whole number of days from `1` to `3650`. `restartSource` must not
be longer than `runs`. `recorder.replicas` defaults to `1`.
`networkPolicy.recordStorePostgresEgress` and `networkPolicy.recordStoreBlobEgress` both default
to `enabled: true`, on ports `5432` and `443`. `recordStoreBlobEgress.cidrs` has no default. See [Build records](../operations/build-records.md)
for the CloudNativePG prerequisite and the full value tree.
`recordStore.postgres.memberEndpoint` exposes the CloudNativePG primary to member clusters. It
defaults to off. A member cluster sets `recordStore.enabled: true` with
`recordStore.postgres.mode: external` and renders no database. See
[Record store](multi-cluster.md#record-store) for the member values.

Set `recordStore.blobs.mode: s3` to store console logs and archived artifacts in an
S3-compatible bucket instead of Postgres. Artifact storage needs this mode. Postgres mode keeps
logs but leaves artifacts on the controller's local disk.

Set `recordStore.blobs.s3.artifactSecret` for static artifact credentials, or
`recordStore.blobs.s3.artifactSTS` for credentials the operator issues per cell. See
[Artifact credentials](../operations/artifact-credentials.md).

## Use an Image Mirror

Mirror the component images and configure pull secrets as described in
[Configure Internal Images](air-gapped.md#configure-internal-images). Also mirror
enabled dependencies, Jenkins images, agent images, and plugin artifacts.

## Upgrade

Helm does not upgrade CRDs from a chart's `crds/` directory. Pull the new chart, apply its CRDs, then upgrade the release:

```bash
CHART_DIR=$(mktemp -d)
helm pull oci://ghcr.io/varroaci/charts/varroa \
  --version <version> --untar --untardir "$CHART_DIR"
kubectl apply --server-side -f "$CHART_DIR/varroa/crds/"
helm upgrade varroa oci://ghcr.io/varroaci/charts/varroa \
  --version <version> -n varroa-system -f values.yaml
```

Verify the Helm revision, control-plane pods, and existing controllers. Upgrading the control plane does not change `Controller.spec.version`.

To keep earlier values, use `--reset-then-reuse-values`. The chart refuses `--reuse-values`, which drops the encryption defaults.

When agent tasks are on, upgrade one release at a time. Before the upgrade to a release with follow-up runs, install the release before it. Wait until each Deployment is ready.

### MCP OAuth

OAuth for MCP clients is on by default. An upgrade from a release with OAuth off needs
these checks:

- With `networkPolicy.enabled: true`, set `networkPolicy.clientMetadataEgress.cidrs`, or
  set `auth.mcp.oauth.clientMetadataDocuments.enabled: false`. Else the render fails.
- With `nats.enabled: false`, add the OAuth grants to the `bff` user of your NATS server
  first. Else the new BFF pods do not start.
- The four OAuth buckets reserve 1,600 MiB of JetStream file storage on each NATS
  server. With less free storage, the new BFF pods do not start.
- To keep OAuth off, set `auth.mcp.oauth.enabled: false`.

See [OAuth for MCP clients](../security/mcp-oauth.md#on-by-default).

### Bus credentials and GitOps renders

The chart mints the NATS passwords, the TLS material, and the JetStream
encryption key once and re-reads them on `helm upgrade`. Renderers that cannot
read the cluster (`helm template`, ArgoCD, Flux) mint fresh values on each render.
`helm upgrade` also renews the NATS certificates before they expire. See
[NATS certificates](../operations/nats-upgrades.md#certificates).
Fresh passwords are safe: the components recover in about a minute. A fresh key
is not: NATS encrypts JetStream with the key in `varroa-nats-js-key`, and a
changed or lost key loses all JetStream state. Back up the key after the first
install:

```bash
kubectl get secret varroa-nats-js-key -n varroa-system -o jsonpath='{.data.key}' | base64 -d
```

For a GitOps render, set `nats.encryption.createSecret: false` and create the
Secret yourself (a letter first, then letters and digits only):

```bash
kubectl create secret generic varroa-nats-js-key -n varroa-system --from-literal=key=<key>
```

Uninstall keeps the Secret. Without it `helm upgrade` fails; restore it from the backup.

## Uninstall

Delete controllers before removing the operator so finalizers can clean up managed resources:

```bash
kubectl delete controller --all -A
helm uninstall varroa -n varroa-system
```

Inspect retained PVCs before deleting them. Deleting a CRD also deletes all custom resources of that kind.

Continue with [Your first controller](../tutorials/first-controller.md).
