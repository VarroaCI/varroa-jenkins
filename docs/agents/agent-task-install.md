# Install the agent task sandbox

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
`NoWorker` when the pool has no active worker. With or without it, a run that
finds no free worker [waits for one](#size-the-workers).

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

### Size the workers

A task starts only on a worker that has room for its limits. The CPU limit of a
worker must be at least the largest `spec.limits.cpu`. The memory limit of a worker
must be at least the largest `spec.limits.memory` plus 64Mi, because a gVisor worker
of v1.1.0 keeps 64Mi for itself. A worker of 2Gi thus takes a task of at most 1984Mi.

The runs on one worker share its limits. For two runs of 4Gi at the same time on one
worker, set 8256Mi. `agentTasks.limits` sets the largest limits of a task, and Varroa
does not compare them with the workers. A run of a task that is larger than each
worker fails at once with the code `start_failed`.

When no worker has room, the run waits and stays in the state `running`. The run list
shows `waitReason` with the value `no_worker`, and the transcript gets one entry.
Varroa sends the start again about every 10 seconds. One replica of the agent runner
sends at most 16 of these starts in one pass, in a random order. A newer run can thus
start first.

| Rule | A run that waits |
|---|---|
| Longest wait | It fails with `start_failed` 10 minutes after its start check. |
| `spec.limits.timeout` | The wait counts. A timeout below 10 minutes ends the wait earlier, with the code `deadline`. |
| `concurrency` and `runsPerDay` | It counts for its own task. It takes no place of another task or Tenant. |
| End of the wait | A cancel and the policy `Replace` end it at once. The kill switch and a deleted task or Tenant end it at the next check, about 10 seconds later. |

Set a timeout that has room for the wait. When runs wait often, add workers to the pool.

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

Each release has its own shim image. See
[how to read its digest](../install/helm-install.md#agent-tasks). The nodes pull the
shim image and each task image. A task has no pull secret, so the images are
public, or each node of the worker pool has a kubelet credential provider.

The operator needs a memory limit of 1536 MiB to check the commits of the runs. The
chart sets it in place of the default limit. It does not change
[your own limit](../install/helm-install.md#agent-tasks).

`auth.dashboardUrl` must use `https` and the default port 443. A sandbox calls
Varroa on that address.

When you turn on agent tasks, a BFF pod can start before NATS loads its new grants. The
pod tries again, and the log shows
`the agent task start stream is not ready; trying again`. When a try succeeds, the same
pod continues its start. The BFF plans new tries for 90 seconds after the first try
starts. The last try can start a little later, and it can take some seconds more. When
that try fails too, the pod restarts. A later start succeeds when the grants are loaded.
The gateway and the recorder restart when you turn on agent tasks, because the chart
changes their environment.

The operator tells each connected cell that the feature is on or off. After a change, a
cell gets the new value in its first reconcile, also when the cell has a held change. The
time to that reconcile depends on the reconcile interval and on the load of the operator.
No cell restarts for it.

Complete the rollout of the BFF before a build calls the
[pipeline step](../config/agent-task-step.md). A BFF replica of a release before the step
gives the run id of the calling build to each reader of the session, also to a person who
cannot read that build.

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

## Restrict the egress gateway

Agent Substrate refuses only loopback, link-local, and metadata addresses. A person
who controls a public DNS name can point it at an address in your network. A task
with that name in `reach` then connects to it through the egress gateway. Deny the
private addresses to the pods of the gateway before a Tenant writes a task.

### With Calico

The chart renders a Calico `NetworkPolicy` into `agentTasks.substrate.namespace`. It
does not depend on `networkPolicy.enabled`. The cluster must serve the API
`projectcalico.org/v3`, which needs the Calico API server:

```bash
kubectl api-resources --api-group=projectcalico.org
```

```yaml
agentTasks:
  substrate:
    gatewayEgressPolicy:
      calico: true
      allow:
        # The ingress controller in front of the dashboard.
        - namespace: traefik
          podSelector:
            app.kubernetes.io/name: traefik
          ports: [8443]
        # A forge outside the cluster.
        - cidr: 192.0.2.10/32
          ports: [443]
      deny:
        # The node range of this cluster, which is a public range.
        - 203.0.113.0/24
```

| Traffic of the gateway | Rule |
|---|---|
| Cluster DNS: the pods `k8s-app: kube-dns` in `kube-system`, port 53 | Allowed |
| The namespaces `substrate.namespace` and `substrate.telemetryNamespace` | Allowed |
| The token endpoint of the operator, port 8444 | Allowed |
| Each entry of `allow`, TCP only | Allowed |
| `0.0.0.0/8`, `10.0.0.0/8`, `100.64.0.0/10`, `169.254.0.0/16`, `172.16.0.0/12`, `192.0.0.0/24`, `192.168.0.0/16`, `198.18.0.0/15`, `240.0.0.0/4` | Denied |
| `fc00::/7`, `fe80::/10`, and the NAT64 ranges `64:ff9b::/96` and `64:ff9b:1::/48` | Denied |
| Each range of `deny` | Denied |
| Each other address | Allowed |

The render fails when `substrate.namespace` or `substrate.telemetryNamespace` is not a
namespace name.

The first row that matches decides. This policy decides all egress of the gateway
pods. A Kubernetes `NetworkPolicy`, or a Calico policy with a higher `order`, no longer
restricts them. Put each extra restriction in `deny`, or in a Calico policy with an
`order` below 100 that repeats the allow rows.

List each private target that a task needs: the ingress of the dashboard, the forge,
and each host of `agentTasks.reach.allowedInternalHosts`. Without the entry for a
dashboard with a private address, no run can reach Varroa.

- **An entry names the pod port, not the Service port.** Calico matches the address
  and the port after kube-proxy changes the Service address to a pod address. For
  example, a Traefik Service listens on 443 and its pods listen on 8443.
- For a pod on the host network, or a target outside the cluster, use `cidr`. The
  widest prefix is `/8` for IPv4 and `/16` for IPv6.
- An entry opens the target to each task whose host resolves to it.
- Compare the pod range, the Service range, and the node addresses of the cluster with
  the denied ranges. Add each range that is outside them to `deny`. The allow rows
  stay open.
- A cluster DNS with another label, port, or address needs an `allow` entry for TCP
  and a policy of your own for UDP.

### With another CNI

The chart renders no policy for another CNI. Write one for the pods
`app: atenet-egress` that gives the result of the table. A Kubernetes
`NetworkPolicy` can do this with an `ipBlock` that lists the denied ranges in
`except`. Check whether your CNI matches a Service address before or after the
translation to a pod address.

### Restart the gateway

A connection that is open when a policy starts stays open. Restart the gateway one
time after the first apply:

```bash
kubectl rollout restart deployment/atenet-egress -n ate-system
kubectl rollout status deployment/atenet-egress -n ate-system
```

This restart also loads the [trust bundle](#trust-the-token-endpoint).

### Check the restriction

1. Select a private address that `allow` does not list and that serves `https` on
   port 443. Create a public DNS name for it.
2. Set `agentTasks.probe.privateCanaryHost` to that name.
3. Create a task with this `reach` entry. With `passthrough`, a certificate that is
   not valid cannot look like a refusal:

   ```yaml
   reach:
     - host: canary.example.com
       passthrough: true
   ```

4. Set `gatewayEgressPolicy.calico: false`, upgrade the release, and run
   `varroactl agent-tasks probe <tenant> <task>`. The check `private-host` must be
   `failed`. During this step, each task can reach your network, so let no other task
   run. For a policy of your own, delete the policy.
5. Set `gatewayEgressPolicy.calico: true` and upgrade the release.
   [Restart the gateway](#restart-the-gateway), and run the probe again. The check must
   be `ok`.

Only the pair of results proves the policy. An `ok` alone can also come from a wrong DNS
record, or from a target that is down or does not listen on port 443.

The probe sends one request to `https://<canary>/` on port 443. It uses no other port.

| `private-host` | Meaning |
|---|---|
| `ok` | The connection ended with no answer, or the status was 502, 503, or 504. The gateway sends these for a host that it cannot reach, but a host can send them too. |
| `failed` | The probe got another answer, such as a TLS error message or a certificate that is not valid. The gateway can reach the host, except in the 403 case below. |

Use the `reach` entry above, with no change to `passthrough`:

- A status 403 also gives `failed`. The gateway answers 403 for a request that its
  own rules refuse. Correct the entry and run the probe again.
- When no entry covers the host on port 443, the gateway closes the connection. The
  result is then `ok` in both steps.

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

While the feature is off, no component stops a sandbox and no component examines its
deadline. Stop the runs first:

1. Turn on the [kill switch](assistant.md#budgets-and-the-kill-switch). It cancels
   each running task run. It also stops the assistant and each Tenant agent.
2. Wait until no run is `running`. `GET
   /api/v1/assistant/sessions?scope=all&kind=agent_task&state=running` must answer an
   empty list. It needs `assistant:admin`.
3. Wait until the atespace holds no actor:

   ```bash
   kubectl ate get actors -a varroa
   ```

4. Set `agentTasks.enabled: false` and upgrade the release. This also removes the
   Calico policy of the gateway.
5. When the rollout is complete, turn off the kill switch.

A turn-off cancels no task run, so do not omit the kill switch.

A run that waits for an approval stays open, and nobody can approve it while the
feature is off. It expires after the approval time.

### Delete the objects that stay

The operator made these objects, and the chart does not own them. Wait until the
operator rollout is complete, then delete them:

```bash
kubectl delete secret varroa-agent-tasks-ca -n varroa-system
kubectl delete clustertrustbundle atenet-token-exchange-ca
kubectl delete varroarolebindings -l varroa.dev/agent-task=true
```

The Secret holds the private key of the CA. The egress gateway trusts that CA at
each start while the trust bundle exists. Restart `atenet-egress` after the delete,
because a gateway that runs keeps the trust. Do not delete the trust bundle when
another program uses it. Remove only the certificate of Varroa from it.

The role bindings give no access while the feature is off. The operator writes them
again when you turn it on.

When you turned off the feature before step 3 was complete, delete each actor and its
template. The name of both is the run id:

```bash
kubectl ate get actors -a varroa
kubectl ate delete actor <run id> -a varroa
kubectl ate get actor-templates -a varroa
kubectl ate delete actor-template <run id> -a varroa
```

The `AgentTask` objects and the records of the runs also stay.

## Limits of a sandbox

The agent runner stops the sandbox of a run that ends. The operator also examines
each sandbox one time each minute. It stops a sandbox that is more than two
minutes past the deadline of its run.
