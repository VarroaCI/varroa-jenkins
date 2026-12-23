# Install the agent task sandbox

This feature is in development. A release without the task shim image completes no run.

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
- The API `certificates.k8s.io/v1` or `certificates.k8s.io/v1beta1`. The operator
  uses `v1` when the cluster serves it, and `v1beta1` when it does not. A cluster
  that serves `v1` needs no extra API setting.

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

When you turn on agent tasks, a BFF pod can restart, usually one time. The pod can
start before NATS loads its new grants. The log then shows
`failed to ensure the agent task start stream`.

## Trust the token endpoint

The egress gateway of Agent Substrate asks the operator for each credential of a
sandbox request. The operator serves this endpoint on the Service
`varroa-operator-tasks`, port 8444, with a certificate of its own CA. The CA is in
the Secret `varroa-agent-tasks-ca`.

The gateway reads the CA from the `ClusterTrustBundle` with the name
`atenet-token-exchange-ca`. The operator writes this object, and it writes it
again within 10 minutes after a change.

The gateway reads the object only at its start. Restart it one time after you turn
on agent tasks:

```bash
kubectl rollout restart deployment/atenet-egress -n ate-system
```

### Replace the CA

The operator reads the CA only at its start. Do the steps in this order:

1. Delete the Secret, then restart each operator replica. The first replica that
   starts creates a new CA, and the other replicas read it.

   ```bash
   kubectl delete secret varroa-agent-tasks-ca -n varroa-system
   kubectl rollout restart deployment/varroa-varroa-operator -n varroa-system
   kubectl rollout status deployment/varroa-varroa-operator -n varroa-system
   ```

2. Wait until the trust bundle holds the new CA. When the operator writes the
   object, this command prints nothing when the two are equal:

   ```bash
   diff <(kubectl get clustertrustbundle atenet-token-exchange-ca -o jsonpath='{.spec.trustBundle}') \
     <(kubectl get secret varroa-agent-tasks-ca -n varroa-system -o jsonpath='{.data.tls\.crt}' | base64 -d)
   ```

   With `agentTasks.substrate.manageTrustBundle: false`, the operator does not
   write the object, and the command always prints a difference. Replace the old
   certificate of Varroa in `spec.trustBundle` with the new `tls.crt` value
   yourself, and keep the other certificates.

3. Restart `atenet-egress` with the command above.

A replica that still runs serves the old certificate, and the gateway accepts it.
A credential request can fail from the time that the first operator replica starts
with the new CA until step 3 is complete.

### Share the trust bundle

One cluster has one object of this name. When another program also needs it, set
`agentTasks.substrate.manageTrustBundle: false` and write the object yourself. Put
the `tls.crt` value of the Secret in `spec.trustBundle`, next to the other
certificates.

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

## Turn off agent tasks

Set `agentTasks.enabled: false` and upgrade the release. Two objects stay, because
the operator made them and the chart does not own them. Wait until the operator
rollout is complete, then delete them:

```bash
kubectl delete secret varroa-agent-tasks-ca -n varroa-system
kubectl delete clustertrustbundle atenet-token-exchange-ca
```

The Secret holds the private key of the CA. The egress gateway trusts that CA at
each start while the trust bundle exists. Restart `atenet-egress` after the delete,
because a gateway that runs keeps the trust. Do not delete the trust bundle when
another program uses it. Remove only the certificate of Varroa from it.

## Limits of a sandbox

The agent runner stops the sandbox of a run that ends. The operator also examines
each sandbox one time each minute. It stops a sandbox that is more than two
minutes past the deadline of its run.
