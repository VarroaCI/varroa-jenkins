# Install the agent task sandbox

This feature is in development. A release before the run engine starts no run.

A run of an [agent task](agent-tasks.md) needs a sandbox. Varroa starts each
sandbox on [Agent Substrate](https://github.com/agent-substrate/substrate). The
Varroa chart does not install Agent Substrate. Install it first, then turn on
agent tasks. The examples use the release name `varroa` and the release namespace
`varroa-system`.

## Prepare the cluster

Agent Substrate issues its certificates with pod certificates. The operator reads
its trust bundle from a projected volume. The API server and each kubelet need:

- The feature gates `ClusterTrustBundle`, `ClusterTrustBundleProjection`, and
  `PodCertificateRequest`.
- The API `certificates.k8s.io/v1beta1`.

Turn these on before you set `agentTasks.enabled: true`. Without them, the
operator pod gets no trust bundle.

Install Agent Substrate with its own installer. Varroa is tested with the release
v1.1.0. The default namespace is `ate-system`.

## Create the atespace

An atespace holds the sandboxes. Create one for Varroa:

```bash
kubectl ate create atespace varroa
```

Give the ServiceAccount of the operator the role `editor` in that atespace. Write
the access policy to `policy.yaml`:

```yaml
metadata:
  name: default
bindings:
  - role: editor
    members:
      - user:system:serviceaccount:varroa-system:varroa-varroa-operator
```

```bash
kubectl ate create access-policy -a varroa -f policy.yaml
```

Give the operator no global role that can write. The global role `viewer` is
optional. With it, the operator can list the workers, and the task status shows
`NoWorker` when the pool has no active worker. With or without it, a start that
finds no free worker fails with the code `start_failed`.

## Open the network path

Agent Substrate accepts API calls only from a namespace with a label. Set it on
the release namespace:

```bash
kubectl label namespace varroa-system ate.dev/api-access=true
```

With `networkPolicy.enabled: true`, the chart renders the egress rule of the
operator. See [network policies](../install/network-policies.md).

## Create the worker pool

A sandbox runs in a worker pod of a `WorkerPool`. A worker pod runs as root in its
pod, with the capability `SYS_ADMIN` and no seccomp profile. The boundary of a run
is the gVisor sandbox inside that pod. Use a dedicated node pool, so a worker
shares no node with other workloads.

```yaml
apiVersion: v1
kind: Namespace
metadata:
  name: varroa-sandboxes
---
apiVersion: ate.dev/v1
kind: WorkerPool
metadata:
  name: varroa
  namespace: varroa-sandboxes
  labels:
    pool: varroa
spec:
  replicas: 2
  workerImage: ghcr.io/agent-substrate/substrate/ateworker-gvisor:v1.1.0
  sandboxClasses:
    - name: gvisor
  template:
    nodeSelector:
      example.com/pool: sandboxes
    resources:
      limits:
        cpu: "4"
        memory: 8Gi
```

`agentTasks.substrate.workerSelector` selects the pool by the labels of the
`WorkerPool`. An empty selector takes any pool of the install.

### Allow the port 443 bind

A worker listens on port 443. Some container runtimes refuse this bind, and the
worker then does not become active. A `WorkerPool` has no field for the pod
sysctl. Set it with an admission policy on the namespace of the pool:

```yaml
apiVersion: admissionregistration.k8s.io/v1
kind: MutatingAdmissionPolicy
metadata:
  name: varroa-sandbox-ports
spec:
  matchConstraints:
    resourceRules:
      - apiGroups: [""]
        apiVersions: ["v1"]
        operations: ["CREATE"]
        resources: ["pods"]
  failurePolicy: Fail
  reinvocationPolicy: Never
  mutations:
    - patchType: JSONPatch
      jsonPatch:
        expression: >
          [JSONPatch{op: "add", path: "/spec/securityContext/sysctls",
            value: [Object.spec.securityContext.sysctls{name: "net.ipv4.ip_unprivileged_port_start", value: "0"}]}]
---
apiVersion: admissionregistration.k8s.io/v1
kind: MutatingAdmissionPolicyBinding
metadata:
  name: varroa-sandbox-ports
spec:
  policyName: varroa-sandbox-ports
  matchResources:
    namespaceSelector:
      matchLabels:
        kubernetes.io/metadata.name: varroa-sandboxes
```

The pod `ate-api-server` can need the same sysctl.

## Set the chart values

```yaml
agentRunner:
  enabled: true
agentTasks:
  enabled: true
  shim:
    image: registry.example.com/varroa-task-shim@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
  substrate:
    namespace: ate-system
    atespace: varroa
    workerSelector:
      pool: varroa
```

`auth.dashboardUrl` must use `https` and the default port 443. A sandbox calls
Varroa on that address.

### Allow an internal host

A task can reach a public host. `agentTasks.reach.allowedInternalHosts` lists the
internal hosts that a task can also reach.

Only a host of this list can have `scheme: http`. The connection between the egress
gateway and that host then has no TLS. When the reach entry has a credential, the
gateway sends the credential on that connection. Add only a host whose network
path you trust.

## Check the install

Read the condition `SandboxReady` of a task:

```bash
kubectl get agenttask nightly-review -n payments -o jsonpath='{.status.conditions[?(@.type=="SandboxReady")]}'
```

| Reason | Fix |
|---|---|
| `SubstrateNotInstalled` | Install Agent Substrate. Check the feature gates and `agentTasks.substrate.namespace`. |
| `SubstrateUnreachable` | Check the namespace label, the network policies, and the operator log. |
| `AtespaceMissing` | Create the atespace, or give the operator the role `editor` in it. |
| `NoWorker` | Check the `WorkerPool` and `agentTasks.substrate.workerSelector`. |
| `DashboardNotHTTPS` | Set `auth.dashboardUrl` to an `https` address. |

The agent runner keeps each answer for 30 seconds.

## Limits of a sandbox

The agent runner stops the sandbox of a run that ends. The operator also examines
each sandbox one time each minute. It stops a sandbox that is more than two
minutes past the deadline of its run.
