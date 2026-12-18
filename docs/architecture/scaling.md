# Scaling and Capacity

Scale the Varroa control plane independently from Jenkins workloads. Each `Controller` remains one stateful Jenkins replica with its own persistent volume and mite sidecar.

## Default Control-Plane Capacity

| Component | Default | Scaling control |
|---|---:|---|
| Operator | 3 replicas | `operator.replicas`, `operator.maxConcurrentReconciles` |
| Gateway | 2 to 10 replicas | CPU HPA through `gateway.hpa.*` |
| BFF | 2 to 10 replicas | CPU HPA through `bff.hpa.*` |
| Dashboard | 1 replica | `frontend.replicas` |
| Dex | 1 replica | `dex.replicas` |
| NATS | 3 servers | `nats.config.cluster.*` |
| Update center | Storage-dependent | `updateCenter.replicas`, storage type, upload mode |

The BFF reads the mite state of a controllers list with at most 16 concurrent NATS requests. A member operator answers its controllers list in pages of at most 900 KB, and the BFF reads every page. The member operator reads each page from its informer cache. A page sends no list request to the Kubernetes API server. The cache can lag a recent change by about one second. The config lists (bundles, catalog sources and items, roles, bindings, version profiles, and cell pools), the brood-operation list, and the brood-schedule list page the same way.

Gateway and BFF HPAs target 70 percent CPU. They need the Kubernetes metrics API and resource requests.

One operator replica holds the leader lease. That replica serves the operator command subjects and the ledger actions, writes the cluster heartbeat, and runs the periodic reconcilers. It renews the lease every 2 seconds. It keeps the lease through a Kubernetes API outage of up to 30 seconds. The shard leases below use their own timings. A replica that loses the lease exits, and Kubernetes restarts it. After a crash, another replica takes the lease within about 50 seconds. A clean shutdown releases the lease, so a rolling update moves it within about 5 seconds. The BFF RBAC federation loop and the Tenant agent status writer use the same lease timings.

Operator replicas divide controllers through virtual shards. A replica that loses a shard stops listening to its mites. A replica gives up a shard after its work ends. It waits at most 5 seconds, or 12 seconds at shutdown. A shard lease lasts 60 seconds, and a replica renews it about every 20 seconds. A replica drops its shards after 55 seconds without a renewal. It keeps them through a Kubernetes API outage of about 35 seconds. After a crash, other replicas take its shards within about 70 seconds. A long rebalance pass renews the due shards between its claims, oldest first. Each lease call times out after 30 seconds. A replica deletes its presence lease when it shuts down. A rebalance pass deletes a presence lease that expired more than 10 minutes before. That removes the lease of a pod that stopped without a clean shutdown. Tick writes are conditional, so a stalled replica cannot overwrite newer status. Increase `operator.maxConcurrentReconciles` only when the Kubernetes API and NATS can absorb more work. `operator.shardCount` must match across every replica. Changing it requires restarting all replicas together.

## Node Spread

The operator, gateway, BFF, recorder, and Tenant agent runner pods prefer a node that runs no other pod of the same component. Each of these components has one preferred pod anti-affinity term on `kubernetes.io/hostname` in its `affinity` value. The term is a preference, so a one-node cluster still schedules every replica. The scheduler reads the term only when it places a pod, and it does not move a running pod. Dex, the dashboard, and the update center have no default term.

The spread sets the cost of a node loss:

| Placement | Effect of one node loss |
|---|---|
| All operator replicas on the lost node | No operator runs until Kubernetes evicts the pods and starts new ones. With the default eviction timings of Kubernetes, that takes about 6 minutes. |
| Operator replicas on two or more nodes | The other replicas take the shards of the lost replica within about 70 seconds, and the leader lease within about 50 seconds. The other shards continue. |
| Gateway or BFF replicas on two or more nodes | The Service stops sending traffic to the lost pods when Kubernetes marks them not ready. Mites and clients connect again to the other replicas. |

Helm merges your `affinity` map into the default. Use these values to change the default of one component:

| Value | Result |
|---|---|
| `operator.affinity.nodeAffinity: {...}` | The node affinity and the default term both apply. |
| `operator.affinity.podAntiAffinity.preferredDuringSchedulingIgnoredDuringExecution: [...]` | Your list replaces the default term. |
| `operator.affinity.podAntiAffinity: null` | The pod has no pod anti-affinity. Other affinity keys stay. |
| `operator.affinity: null` | The pod has no affinity. |
| `operator.affinity: {}` | No change. The default term stays. |

Use `gateway`, `bff`, `recorder`, or `agentRunner` in place of `operator` for another component.

An upgrade with `--reuse-values` keeps the values of the earlier chart and adds no term. Upgrade with `--reset-then-reuse-values` to get the default.

## Jenkins Capacity

Plan per controller for:

- one Jenkins pod and mite sidecar;
- one persistent `$JENKINS_HOME` volume;
- temporary plugin installation and bundle materialization work;
- agent pods created by Jenkins builds.

No CPU or memory request is applied to Jenkins unless set on the `Controller` or its `ControllerClass`. The default persistent volume is 20 GiB. Treat these as installation floors, not production sizing. Configure controller resources and persistence from observed queue depth, heap pressure, plugin load, build concurrency, and retention needs.

Jenkins controllers do not scale horizontally. Add controllers to isolate tenants or workloads, increase a controller's resources for vertical capacity, and use hibernation for idle controllers. Kubernetes agents scale separately according to the pod templates and Jenkins cloud limits in the applied bundle.

## NATS and Activity Storage

The chart defaults to a three-server NATS cluster. `jetStreamReplicas` derives from the NATS cluster size and is capped at three unless explicitly set. The chart rejects a JetStream replica count larger than the NATS server count.

Size NATS persistent storage for control-plane state and the fixed activity transport buffer. That buffer is the `varroa_activity` JetStream stream. It holds at most 72 hours or 1 GiB, whichever it reaches first. The limit is fixed in code: the buffer only hands events to the recorder and serves no history.

Durable activity history lives in Postgres, sized by `recordStore.retention.activity` (default `30d`), not by NATS. See [Build records](../operations/build-records.md#activity-history) for the retention arithmetic. If NATS loses quorum, shared-state API reads and controller convergence can stall, even when Jenkins stays available.

## Update-Center Availability

Local update-center storage uses one replica because the PVC is a single-writer store. OCI storage can use multiple replicas, but enabling uploads forces one writer. When the update center is unavailable, plugin downloads fail or provisioning waits, depending on whether online fallback is allowed.

## Capacity Checks

```bash
kubectl top pods -n varroa-system
kubectl get hpa -n varroa-system
kubectl get pvc -A
kubectl get controller -A
```

Watch reconcile latency, gateway connections, API latency, NATS storage and quorum, Jenkins heap use, and agent scheduling. See [Observability](../operations/observability.md) and [Lifecycle operations](../operations/lifecycle.md#stop-start-hibernate-and-wake).
