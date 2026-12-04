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

## Preview and troubleshoot

Use the controller preview endpoint before saving an overlay. It returns merged
YAML, diffs, warnings, and the selected baseline. Preview requires controller
update permission, or create permission for a new controller, and is available
only for the local cluster.

| Symptom | Check |
|---|---|
| Override does not persist | `status.overlayWarnings` and typed alternatives |
| Pod is unschedulable | Pod events and effective scheduling fields |
| Overlay is rejected | YAML syntax and immutable fields |
| Write reports an ownership conflict | [Canonical field ownership procedure](../agents/writing.md#manage-field-ownership) |
