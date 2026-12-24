# Customize controller pods

Use `spec.podOverrides` for supported pod settings. Use
`spec.resourceOverlay` only when no typed field can express the required
StatefulSet, Service, or Ingress patch.

## Apply typed overrides

```yaml
apiVersion: varroa.dev/v1alpha1
kind: Controller
metadata:
  name: demo
  namespace: tenants-platform
spec:
  podOverrides:
    jvmOpts: -XX:MaxRAMPercentage=75 -Duser.timezone=UTC
    env:
      - name: HTTP_PROXY
        value: http://proxy.example.com:3128
    volumes:
      - name: ca-bundle
        configMap:
          name: organization-ca
    volumeMounts:
      - name: ca-bundle
        mountPath: /etc/organization-ca
        readOnly: true
    nodeSelector:
      workload: jenkins
```

| Field | Target |
|---|---|
| `env`, `envFrom` | Jenkins container |
| `volumes` | Pod |
| `volumeMounts` | Jenkins container |
| `podLabels`, `podAnnotations` | Pod template metadata |
| `labels`, `annotations` | StatefulSet metadata |
| `jvmOpts` | Jenkins Java options |
| `nodeSelector`, `tolerations`, `affinity` | Scheduling |
| `securityContext` | Pod security context |

Environment variables, volumes, and mounts merge by name. Prefer controller
fields such as `resources`, `persistence`, `ingressSpec`, and `probes` when
available.

## Edit in the dashboard

Open the controller, then select Configuration, then Spec Editor. The Form tab
edits the typed fields: controller class, resources, persistence, RBAC, plugins,
backups, cell, headless, ingress, and the mite sidecar. Map fields, such as
resource limits and ingress annotations, accept any key. The Pod overrides tab
and the Resource overlay tab edit YAML. The ingress routing mode and the cell role are read-only.
When the server refuses a save or a merge preview, the card shows the server message and keeps
your edits. When a preflight check refuses the save, the card also lists each failed check and each warning check. Every other dashboard control that changes a controller lists them in the same way. Only a user who can update the controller sees the merge preview.

## Tune health probes

`spec.probes` controls startup, readiness, and liveness timing. Set
`disabled: true` to omit one probe.

| Probe | Initial delay | Period | Timeout | Failure threshold |
|---|---:|---:|---:|---:|
| Startup | 10s | 10s | 5s | 30 |
| Readiness | 0s | 10s | 5s | 3 |
| Liveness | 0s | 10s | 5s | 6 |

Timing fields have CRD bounds. Kubernetes requires `successThreshold: 1` for
startup and liveness probes.

## Apply a raw overlay

Each value is strategic-merge-patch YAML:

```yaml
spec:
  resourceOverlay:
    statefulSet: |
      spec:
        template:
          spec:
            containers:
              - name: jenkins
                resources:
                  limits:
                    ephemeral-storage: 4Gi
    service: |
      metadata:
        annotations:
          service.example.com/internal: "true"
```

Overlays apply last and can replace managed fields. Conflicts appear in
`status.overlayWarnings`; `OverlayActive` reports that an overlay is present.
Changes to immutable StatefulSet fields require recreation.

The operator applies a changed Service or Ingress overlay to the live object of a
running controller without a restart. When you remove a value from the overlay,
the operator removes it from the object. A label, annotation, or field that
another client sets stays, unless the operator writes the same key.

When Kubernetes refuses the change, the live object stays as it is, and the
controller continues to run. The condition `ServiceUpdateRefused` or
`IngressUpdateRefused` shows the text of the API server. Correct the overlay, or
delete the object to apply an immutable field. The operator creates it again.

## Apply a change to a connected controller

An edit of `podOverrides`, `probes`, or `resourceOverlay.statefulSet` does not
restart a `Connected` controller. The change waits, and the condition
`PodChangePending` is `True`. Its message names the changed fields.

To apply the change now, [reprovision the controller](../operations/lifecycle.md#restart-reconcile-or-reprovision).
The next pod roll or wake also applies it. A restart does not apply it.

These cases differ:

- An overlay that changes a container image or container resources starts a roll.
- A cell without tenants and builds rolls at once.
- After an operator upgrade, the condition covers a controller only after its next provisioning.

## Preview and troubleshoot

Preview an overlay before you save it, in the Spec Editor or with
`varroactl preview controller`. The operator of the cluster builds the
StatefulSet, the Service, and the Ingress for the draft, and writes nothing.
Preview requires controller update permission, or create permission for a new
controller. It works for each cluster.

The draft replaces the saved `podOverrides` and `resourceOverlay`. When a draft
leaves one of them out, the diff shows its values as removed.

Each object shows one state:

| State | The diff compares with |
|---|---|
| `live` | The object in the cluster |
| `base` | The object without `podOverrides` and `resourceOverlay`, because no live object exists or the request asks for `base` |
| `unreadable` | The object without overlays, because the operator cannot read the live object. The operator log gives the cause |
| `notBuilt` | Nothing. The controller has no such object, or the overlay does not merge. The message gives the cause |

`baselineUsed` is `live` only when each compared object has the state `live`.
A live diff also shows each saved change that the operator has not written yet.
Some StatefulSet defaults, and each value that Kubernetes allocates, such as a
node port, show only after the write.

| Symptom | Check |
|---|---|
| Override does not persist | `status.overlayWarnings` and typed alternatives |
| Override does not reach the pod | The condition `PodChangePending` |
| Pod is unschedulable | Pod events and effective scheduling fields |
| Overlay is rejected | YAML syntax and immutable fields |
| Service or Ingress overlay has no effect | The conditions `ServiceUpdateRefused` and `IngressUpdateRefused` |
| Write reports an ownership conflict | [Canonical field ownership procedure](../agents/writing.md#manage-field-ownership) |
