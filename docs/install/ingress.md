# Configure Ingress

Helm creates the dashboard Ingress. The operator creates one Ingress for each controller that resolves an external host. The mite gateway remains cluster-internal.

## Choose a Controller Route

| Mode | Route | Use when |
|---|---|---|
| `subdomain` | `https://<controller>.<root-domain>/` | Wildcard DNS and certificates are available. |
| `path` | `https://<dashboard-host>/jenkins/<namespace>/<controller>/` | One hostname and shared ingress are preferred. |

`subdomain` is the default. `spec.ingressSpec.mode` is immutable after controller creation. The dashboard Spec Editor shows the mode as read-only. A missing `ingressSpec` block or a missing `mode` counts as `subdomain`. A patch cannot remove the block or add it with another mode. The API server refuses it with `ingressSpec.mode is immutable`.

Path mode uses the dashboard host and its TLS configuration. Do not set `tlsSecretName` on a path-mode controller. Varroa configures the Jenkins URL prefix automatically.

## Expose the Dashboard

```yaml
global:
  domain: example.com
frontend:
  host: app.example.com
ingress:
  enabled: true
  className: nginx
  annotations:
    cert-manager.io/cluster-issuer: letsencrypt-prod
  tls:
    - hosts: [app.example.com]
      secretName: varroa-dashboard-tls
auth:
  dashboardUrl: https://app.example.com
  cookieDomain: .example.com
```

Use HTTPS. Set `auth.cookieDomain` to the shared parent domain when dashboard authentication and the dashboard theme must work on controller subdomains.

### Body limit for agent tasks

An [agent task](../agents/agent-task-pull-requests.md) sends its commits through
the dashboard host in one request. The body limit of the ingress controller must be
at least `agentTasks.maxBundleBytes`, 32 MiB by default. ingress-nginx has a limit of
1 MiB. Set its annotation in `ingress.annotations`:

```yaml
nginx.ingress.kubernetes.io/proxy-body-size: 33m
```

With a smaller limit, the run ends without its pull request, and the transcript
names the HTTP status 413.

### Door tokens in the access log

Three public paths of the dashboard host hold a credential:

| Path | Credential |
|---|---|
| `/hibernation/<token>/` | A wake token or a [webhook token](../operations/webhooks.md) |
| `/runners/<token>/` | A [runner token](../security/runner-tokens.md) |
| `/badges/<tenant>/<token>/` | A [badge token](../operations/multi-tenancy.md#anonymous-build-badges) |

The Varroa access log shows `***` in place of the token. An ingress controller or a proxy in front
of the dashboard can log the full path. Mask these paths in its log.

## Set Controller Defaults

The cluster-scoped object must be named `varroa-defaults`:

```yaml
apiVersion: varroa.dev/v1alpha1
kind: ProvisioningDefaults
metadata:
  name: varroa-defaults
spec:
  rootDomain: example.com
  ingressClassName: nginx
  ingressAnnotations:
    cert-manager.io/cluster-issuer: letsencrypt-prod
```

```bash
kubectl apply -f defaults.yaml
```

When the object does not exist, the Settings ▸ Provisioning tab shows an empty form, and Save creates the object.

Save stops with a conflict note when another writer created or changed the object after the tab read it. Select **Reload**, then make the change again. Reload discards your unsaved edits.

An API client writes the object with `PUT /api/v1/clusters/{cluster}/provisioningdefaults/varroa-defaults`. Send the `metadata.resourceVersion` of your read. A stale version answers `409`. A body without `metadata.resourceVersion` only creates the object, and answers `409` when the object exists. On a `409`, read the object again and repeat the change.

A subdomain controller without an explicit host then uses `<name>.example.com`.

## Override One Controller

```yaml
apiVersion: varroa.dev/v1alpha1
kind: Controller
metadata:
  name: build
  namespace: jenkins-platform
spec:
  ingressSpec:
    host: build.example.com
    ingressClassName: nginx
    tlsSecretName: build-tls
    annotations:
      nginx.ingress.kubernetes.io/proxy-body-size: 512m
```

Controller annotations merge over `ProvisioningDefaults.spec.ingressAnnotations`. Controller values win on conflicts. You can also edit host, class, TLS secret, and annotations in the Spec Editor Form tab.

For path routing:

```yaml
spec:
  ingressSpec:
    mode: path
    host: app.example.com
```

If no host can be resolved, Varroa creates no controller Ingress and sets the informational `NoExternalURL` condition. The in-cluster Service and port forwarding remain available.

A [headless](../security/headless-controllers.md) controller receives no Ingress at all, whatever host would resolve. Use `spec.headless: true` for a one-tenant controller. A cell is always headless.

## Verify

```bash
kubectl get ingress -A
kubectl get controller build -n jenkins-platform \
  -o jsonpath='{.status.endpoint}{"\n"}'
```

The operator writes the external URL to `status.endpoint`. The value is empty for a headless controller and when no host resolves. For a controller on a member cluster, the dashboard shows the URL that the member's operator wrote. The core's `rootDomain` does not apply to it.

Ingress host, class, annotations, and TLS changes converge without restarting Jenkins. The operator removes an annotation that you remove from its source. An annotation that cert-manager or the ingress controller adds stays.

| Symptom | Check |
|---|---|
| 404 response | Host rule, ingress class, and ingress-controller events. |
| Login loop | HTTPS, OIDC callback URL, and cookie domain. |
| No controller Ingress | `rootDomain`, controller host, and `NoExternalURL`. |
| Path route redirects incorrectly | Dashboard host and immutable path mode. |

See [Network policies](network-policies.md) and [Authentication](../security/authentication.md).
