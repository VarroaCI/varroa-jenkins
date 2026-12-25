# Adding a Member Cluster

Use full mode for the core cluster. A member cluster uses hive mode: it runs the operator and gateway, and connects to the core NATS service. It does not run a local BFF, frontend, Dex, or NATS.

## Prepare the core

Expose a TLS-protected NATS endpoint reachable from every member cluster. Set its DNS name when installing the core:

```bash
helm upgrade --install varroa charts/varroa \
  --set nats.external.enabled=true \
  --set nats.external.host=nats.example.com \
  --set nats.external.serviceType=LoadBalancer
```

Protect the endpoint with firewall rules and NATS credentials. If network policies are enabled, a member must set `networkPolicy.coreNatsEgress.cidrs` to this endpoint's address. The render fails without it.

On the core, with network policies enabled, set `nats.external.allowedCIDRs` to the source addresses of each member. The render fails while the list is empty. A member address behind a NodePort or LoadBalancer can change. See [Network Policies](network-policies.md#external-nats-clients).

With `nats.external.externalTrafficPolicy: Local`, each node sends NATS traffic only to a NATS pod on that node. A load balancer checks each node and skips a node without a NATS pod. A NodePort drops the connection on a node without a NATS pod. For a NodePort, set the member `bus.url` to a comma-separated list of node addresses that run NATS pods. A member with one node address stays on the NATS pod of that node. It stays there also when that pod loses its cluster peers. Add each address to `nats.external.ipSANs` on the core and to `networkPolicy.coreNatsEgress.cidrs` on the member. Pin the NATS pods to those nodes with `nats.podTemplate.merge.spec.nodeSelector`.

The NATS server certificate holds `nats.external.host`, `extraSANs`, and `ipSANs`. When one of these values changes, `helm upgrade` signs a new server certificate with the stored CA. The CA and the passwords stay the same, so each member keeps its copy of the Secret. The NATS pods load the new certificate without a restart. The certificate holds only the names in the values. Keep each address that a member `bus.url` names in `ipSANs`. An IP address in `host` becomes a DNS name in the certificate, so also add it to `ipSANs`. `helm upgrade` also renews the CA certificate with the same key before it expires. After a CA renewal, copy the new `ca.crt` to each member before the member copy expires. See [NATS certificates](../operations/nats-upgrades.md#certificates).

Each member operator and gateway sends a NATS ping every 20 seconds. The pings add less than 1 MB a day for each connection. The member reconnects when two pings in a row get no answer. A NATS write that waits more than 10 seconds fails, and the blocked ping does not reach the server.

Each member operator and gateway also checks JetStream every 10 seconds. After two failed checks in a row, it reconnects when another core NATS server answers. With more than one `bus.url` address, the probe dials each other address in the listed order. It does not dial the address of the current connection. A core NATS pod without contact to the JetStream meta leader is not ready. A load balancer with `externalTrafficPolicy: Local` then skips its node.

The core NATS server sends a ping on a connection that sends nothing for 20 seconds. When two pings in a row get no answer, the server closes the connection and removes its subscriptions. A stopped member link thus loses its core connection within 80 seconds. This bound holds only with the chart default values of `nats.config.merge.ping_interval` and `ping_max`. The member leaves a stopped link in the same time, so a healthy link gets no additional reconnects. The member pings every 20 seconds, so the server seldom sends its own ping.

## Install the member

Create in the member namespace a `varroa-nats-creds` Secret containing only `operator-password`, `gateway-password`, and `ca.crt`, copied securely from the core deployment. Do not copy private keys or BFF credentials.

```bash
helm upgrade --install varroa charts/varroa \
  -f charts/varroa/values-hive.yaml \
  --set cluster.name=<member-name> \
  --set bus.url=tls://nats.example.com:4222
```

Helm `--set` splits a value at each comma. For a list of addresses, use `--set-literal` or a values file:

```bash
  --set-literal bus.url=tls://192.0.2.10:30422,tls://192.0.2.11:30422
```

`cluster.name` must be a DNS-1123 label and unique across the deployment. Configure the member with the same authentication issuer and settings used by controllers that connect to the core identity provider.

## Record store

A member runs no recorder and no record-store database. The core [recorder](../operations/build-records.md) serves every cluster. It reads build events and claims from the bus, and it sends each run action, such as a cell wake, to the target cluster's operator over NATS.

A member that hosts [cells](../operations/cells.md) must also write to the core record store. Its gateway writes console logs, and its cells write archived artifacts, straight to the core object store. Enable the record store in hive mode with these values:

| Value | Member setting |
|---|---|
| `recordStore.enabled` | `true` |
| `recordStore.postgres.mode` | `external`. A member renders no database. |
| `recordStore.blobs.mode` | `s3`. A cell needs the s3 tier. |
| `recordStore.blobs.s3.url` | The core bucket URL, with an `endpoint` that the member can reach |
| `recordStore.blobs.s3.existingSecret` | The Secret that holds the object store credential |
| `recordStore.blobs.s3.artifactSecret` or `artifactSTS` | The member's [artifact credentials](../operations/artifact-credentials.md) |
| `networkPolicy.coreNatsEgress.cidrs` | **Required** when network policies are enabled: the core NATS endpoint address |
| `networkPolicy.recordStoreBlobEgress.cidrs` | **Required** when network policies are enabled: the object store address. The port comes from `ports` |

The hive render adds the blob settings to the gateway and the operator. It renders no recorder, no CloudNativePG cluster, and no retention settings. The core keeps the retention rules for every cluster.

Copy these Secrets into the member release namespace before the install:

| Secret | Keys | Source |
|---|---|---|
| `recordStore.blobs.s3.existingSecret` | `access-key-id`, `secret-access-key`, optional `session-token` | The core Secret of the same name |
| `<artifactSecret>-<pool>`, or the STS issuer Secret | `access-key-id`, `secret-access-key` | A credential scoped to that member pool's artifact prefix, or the issuing identity |

A member in s3 blob mode needs no database credential. The gateway reads a DSN only in `postgres` blob mode, where it writes log chunks to the core database. That mode cannot host cells. For it, expose the core database and set the member DSN:

```bash
helm upgrade varroa charts/varroa -n varroa-system -f values.yaml \
  --set recordStore.postgres.memberEndpoint.enabled=true \
  --set recordStore.postgres.memberEndpoint.host=pg.example.com \
  --set recordStore.postgres.memberEndpoint.serviceType=LoadBalancer \
  --set 'recordStore.postgres.memberEndpoint.allowedCIDRs={203.0.113.0/24}'
```

The endpoint Service selects the CloudNativePG primary on port 5432. Put the core `varroa-recordstore-gateway` DSN into the member Secret named by `recordStore.postgres.external.existingSecret`, with the host replaced by the endpoint address. With network policies enabled, set `networkPolicy.recordStorePostgresEgress.cidrs` on the member. The core then requires `recordStore.postgres.memberEndpoint.allowedCIDRs`. With `externalTrafficPolicy: Cluster`, kube-proxy replaces the member source address with a core node address. Then `allowedCIDRs` must include the core node range and the pod range.
Set `recordStore.postgres.memberEndpoint.externalTrafficPolicy: Local` to keep the member source address. Then list only the member egress addresses.
Set `0.0.0.0/0` only when the endpoint is not reachable from outside your network.

With `Local`, only the node that runs the CloudNativePG primary answers.
A load balancer health check sends traffic only to that node.
A NodePort answers only on that node address. Set the member DSN host to that address, and the DSN port to the NodePort (`30543` in the example above).
With `cnpg.instances: 1`, the address changes only when the pod moves to another node.
With more instances, a failover moves the primary to another node. A NodePort DSN must then list every node that can host an instance.
libpq accepts a comma-separated host list with `target_session_attrs=read-write`. Add each node address to `networkPolicy.recordStorePostgresEgress.cidrs` on the member.

### Secrets engine

For the [secrets engine](../operations/secrets-engine.md), turn the feature on in the core first. Then set the same `secretsEngine` values on the member. The member needs no `secretsEngine.identity.issuer`.

Only the core holds private keys. The `SecretsEngine` object of the member shows the public keys. Its condition `IdentityReady` has the reason `CoreUnavailable` when the core gives none, and a warning when `secretsEngine.audience` differs from the core.

### Pipelines tenant on a member

1. Enable the record store on the member as shown above, and confirm the gateway logs `gateway log writer enabled`.
2. Make the object store reachable from the member network. The bucket URL `endpoint` must resolve and route from the member cells and gateway.
3. With `networkPolicy.cellIsolation` enabled, add `cellIsolation.extraEgress` entries for the object store and for the update center that the member cells use.
4. Create the pool's artifact Secret (STS mode: no Secret per pool), then a `CellPool` on the member. The core `/cells` page then shows a block for the member pool, and you can scale it from the core with `varroactl scale cellpool <name> --cluster <member-name>`.
5. Create the `Tenant` with `spec.pipelines` on the member. The member operator places it, and the core record store holds its placement.
6. Grant access on the core with a `VarroaRoleBinding` scoped to the tenant. The core does not read the member Tenant's own subjects. The core copies the tenant grant to the member, so acting-user routes work on the member cell. A cluster-wide binding with pipelines write also reaches every member cell.

7. For forge webhooks, use the door on the core host with the token and the secret of the member `Tenant`. See [A tenant on a member cluster](../operations/webhooks.md#a-tenant-on-a-member-cluster).

The core dashboard, including the `/pipelines` list, `varroactl`, and the MCP tools then read and trigger the tenant through the core. Other tenants can call it with [cross-tenant steps](../config/cross-tenant-pipelines.md). The core does not read the member Tenant's composed bundle, so a job's kind shows as unknown.

## Prepare controller namespaces

Each member provisions controllers using its own cluster resources. Before creating controllers, provide the required storage class, ingress setup, image pull Secrets, deployable namespaces, and `ProvisioningDefaults`. For private bundle sources, also provide the required credentials in the member cluster.

Use [Network policies](network-policies.md) to permit the gateway and core NATS traffic. For air-gapped plugin delivery, follow [Air-gapped installation](air-gapped.md) and [Update Center](../operations/update-center.md). A member that downloads plugins from the core update center sets `pluginUpdateCenterDownloadURL` to `https://<core-update-center-host>/download/plugins`.

## Verify and operate

```bash
varroactl get clusters
varroactl get controllers --cluster <member-name>
```

If the member is absent or unreachable, check its operator and gateway Pods, the NATS endpoint and credentials, TLS trust, and egress policy. Do not create controllers until the member appears healthy.

## Cluster view

The dashboard **Clusters** page lists every registered cluster with its name (a **core** tag marks the core cluster), health, heartbeat age, operator and Kubernetes versions, and connected controller count. The core cluster sorts first.

When two or more clusters are registered, the **Overview** page lists each member cluster that stopped reporting under **Needs attention**, and the Controllers page adds a **Cluster** column plus per-cluster filter chips. The controller creation wizard offers a cluster picker that lists only healthy clusters and defaults to the core.

If a member's controller list does not arrive, the **Overview** page and the Controllers page name that cluster and give the reason. `varroactl get controllers` prints a warning on stderr for that cluster. The Brood Operations page and `varroactl broodop list` name a member whose list did not arrive, in the same way. The Schedules page and `varroactl broodschedule get` name a member whose list did not arrive, in the same way. The MCP `list_controllers` result names that cluster in `clusters` with `ok: false`. A member that returns a controller row that the core cannot read shows **invalid controller row**, and the core shows no rows for that member.

Global search and `varroactl search` name each cluster whose results are incomplete.

Controllers on member clusters have these constraints:

| Surface | Behavior |
|---|---|
| Overview, YAML, and version tabs | Fully functional |
| Logs | Served through the operator of the member. The stream reads the log every 10 seconds. |
| Embedded Jenkins | Not offered; open Jenkins through the member's own ingress |
| Brood operations | Cross-cluster, with `cluster/namespace/name` selection |
| Bundle deploy targets | Core only |
| Jenkinsfile lint | Served for cells on every cluster |

During an upgrade, a member operator that runs an older version does not serve member logs. The BFF then answers `503 operator_unavailable` until that operator restarts. Upgrade the members before the core to keep this window short.

## Drain or remove a member

Draining deletes controller resources in the target cluster. Back up Jenkins data first and confirm the StorageClass reclaim policy.

```bash
varroactl drain cluster <member-name>
varroactl drain cluster <member-name> --cancel
```

After all controllers are removed, uninstall the member release and remove only credentials that are no longer needed. A drain does not migrate Jenkins data.
