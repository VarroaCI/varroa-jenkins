# Publish a CasC catalog

A `CatalogSource` turns reusable Git or OCI content into read-only
`CatalogItem` resources.

## Choose an item type

| Type | Content |
|---|---|
| `jcasc` | JCasC fragment |
| `plugin` | Plugin entries |
| `item` | Jobs and folders |
| `rbac` | Jenkins role definitions |
| `podtemplate` | Jenkins agent pod templates |
| `pipeline-template` | A `PipelineTemplate` document: a parameterized pipeline body, its schema, and its version |
| `groovy` | Script for `executeGroovy` only |

A `groovy` item is one UTF-8 script file of at most 49149 bytes. It declares no `variables`, and `${name}` in it is
Groovy text. A bundle that names it reports an error. [executeGroovy security](../security/execute-groovy.md) shows how to run it.

An `item` item can hold an empty list, `items: []`. It adds no job.

On a cell, the `podtemplate` items of a tenant bundle go on the tenant's own
cloud, with the tenant's name, namespace, service account, and label written on
each template. See [Tenant pod templates](../operations/tenant-pod-templates.md).

## Describe catalog content

Use conventional directories for simple catalogs, or add `catalog.yaml` for
metadata and variables. With no `catalog.yaml`, a source scans its root for these directory
names:

| Directory | Type |
|---|---|
| `jcasc/` | `jcasc` |
| `plugins/` | `plugin` |
| `items/` | `item` |
| `rbac/` | `rbac` |
| `pod-templates/` | `podtemplate` |
| `pipeline-templates/` | `pipeline-template` |

No directory holds `groovy` items: declare each one in `catalog.yaml`. Use a lowercase file name, such as
`scripts/clean-queue.groovy`.

A `pipeline-templates/` file is a `PipelineTemplate` document, not items YAML. See
[Pipeline templates](pipeline-templates.md) for the document's fields, its parameter schema, and
the marker file that selects it.

```yaml
apiVersion: "1"
name: platform-catalog
items:
  - type: jcasc
    name: standard-theme
    displayName: Standard theme
    path: jcasc/standard-theme.yaml
    version: "1"
    tags: [baseline]
    variables:
      - name: organization
        required: true
      - name: accent_color
        type: string
        default: "#336699"
```

These are all the keys of `catalog.yaml`:

- The file: `apiVersion`, `name`, `description`, and `items`.
- An entry: `type`, `name`, `displayName`, `description`, `path`, `version`, `tags`, `variables`, and `requires`.
- A variable: `name`, `type`, `default`, `description`, `required`, and `allowedValues`.

Variable types are `string`, `number`, `boolean`, and `credentials`.
`allowedValues` is valid for string and number variables.

A new `default` or `type` reaches each bundle that uses the item, also when the item file stays the same. The
bundle composes within 15 seconds after the source sync. A new description or version composes nothing.

### Errors in a catalog

- **An entry with an unknown `type`, or with a file that Varroa cannot read, stops the sync of the whole source.** The
  source shows `Error`, and `status.message` names the entry. Each item keeps the content of the last good sync.
  Varroa cannot read a file that is absent, is a directory, or is outside the catalog, also through a symbolic link.
- **A file that breaks a rule of its type makes only that item invalid.** The `status.message` of the item names the
  rule. The other items sync, and the source stays `Ready`. A file of more than 1.5 MiB breaks a rule of each type.
- **A `catalog.yaml` that is gone stops the sync of a source that used one.** The source shows `Error`, and each item
  stays. A new `spec.path` with no `catalog.yaml` has the same result.
  Put the file back, or correct `spec.path`. To use the directory names instead, delete the source and make it again with the same name.
  The delete removes its items. A bundle becomes `Invalid` when one of its item references no longer resolves.
- **An unknown key in `catalog.yaml` stops the sync of the whole source.** One example is `item` in place of `items`. The
  source shows `Error`, and `status.message` names the key and its line. Each item stays. Correct or remove the key.
  An extra top-level key that you add to define a YAML anchor is unknown too. An anchor on a known key is valid.
- **A second YAML document with content in `catalog.yaml` stops the sync of the whole source.** The source shows `Error`,
  and each item stays. Keep only one document in the file. A last `---` with nothing or only comments after it is valid.
- **A `catalog.yaml` with no entry stops the sync of a source that has items.** The source shows `Error`, and each item
  stays. Put the entries back. To remove all the items, delete the source. A new source can start with no entry.

These layouts also set the source to `Error`:

- A type directory is a link to a directory outside `spec.path` that holds YAML files.
- A type directory or `catalog.yaml` is a link with no target or a link to itself.
- A `*.yaml` file in a type directory is a link to a directory, or a link with no target.
- The `catalog.yaml` file is larger than 1.5 MiB, or the files that Varroa holds have more than 64 MiB in total. Varroa holds each file of at most 1.5 MiB, and it counts a file one time.

One link with no target is not found. When a plain file replaces a directory in the target path of a linked type directory, Varroa reads that type directory as absent and deletes its items.

## Publish from Git

```yaml
apiVersion: varroa.dev/v1alpha1
kind: CatalogSource
metadata:
  name: platform-catalog
  namespace: varroa-system
spec:
  repoURL: https://github.com/example/platform-catalog.git
  revision: main
  path: catalog
  syncIntervalSeconds: 300
```

`status.observedRevision` holds the commit SHA. An annotated tag resolves to its commit. A short name in `revision` selects a branch before a tag, as for a [bundle source](bundle-sources.md#reference-git).

A change to `spec` starts a sync at the next controller tick. The sync does not wait for `syncIntervalSeconds`.

`syncIntervalSeconds` defaults to 300. A set value must be between 30 and 31536000 (one year); 0 or an omitted field means the default. The API, the MCP tools, and kubectl all reject any other value. Private Git uses
a same-namespace `secretRef`; see [bundle source authentication](bundle-sources.md#reference-git). The catalog copies files the same way as a bundle source; see [Reference Git](bundle-sources.md#reference-git) for `.gitattributes` handling.

## Receive push events

A git source can receive a push event from a forge. Set `spec.webhook.enabled` to `true`. The source needs `repoURL`. An OCI source refuses the switch.

```yaml
spec:
  repoURL: https://github.com/example/platform-catalog.git
  webhook:
    enabled: true
```

The operator creates the Secret `<name>-catalog-webhook` in the namespace of the source. The Secret has two keys:

- `token`: 32 hex characters. The webhook address contains it.
- `secret`: 64 hex characters. It signs the body of each push event.

The condition `WebhookReady` shows the state of the Secret:

| Status | Reason | Meaning |
|---|---|---|
| `True` | `WebhookReady` | The Secret holds both keys. |
| `False` | `SecretConflict` | The Secret has another owner. The operator does not change it. |
| `False` | `SecretWriteFailed` | A read or a write failed. The operator tries again at the next sync tick. |
| `False` | `WebhookDisabled` | The switch is off. The operator deletes the Secret. |

To rotate the values, delete the Secret. The next tick creates new values. Copy the new values to the forge.

To read the signing secret, use `kubectl`:

```bash
kubectl get secret -n varroa-system platform-catalog-catalog-webhook -o jsonpath='{.data.secret}' | base64 -d
```

The forge sends each push event to the webhook address of the source:

```
https://<dashboard host>/hibernation/<token>/clusters/<cluster>/ns/<namespace>/catalogsources/<name>
```

Replace `<token>` with the `token` key of the Secret. Replace `<cluster>`, `<namespace>`, and `<name>` with the cluster, the namespace, and the name of the source. The address needs no login. Keep it private.

To read the address, use `varroactl webhook catalogsource <namespace>/<name>`, the API route `GET /api/v1/clusters/{cluster}/catalogsources/{ns}/{name}/webhook`, or the MCP tool `get_catalog_source_webhook`. The caller needs `update` on catalog sources in the namespace, because the address holds the token. The answer names the Secret. It never holds the signing secret. Through MCP, set `webhookEnabled` to `true` on `create_catalog_source` or `update_catalog_source` to open the endpoint.

To set up the webhook in your forge:

- **GitHub:** open the repository settings, then **Webhooks**, then **Add webhook**. Set the payload URL, the content type `application/json`, and the secret (the `secret` key of the Secret). Select the push event only.
- **Gitea and Forgejo:** open the repository settings, then **Webhooks**. Add a Gitea or Forgejo webhook. Set the target URL, the content type `application/json`, and the secret. Select the push event only.

A push starts a sync only when it moves the ref that the source tracks:

- An empty `revision` tracks the default branch of the repository.
- A branch name or a tag name tracks that ref.
- A full `refs/...` name tracks that ref.
- A commit SHA tracks no ref. A push never starts a sync for it.

The poll still syncs the source every `syncIntervalSeconds`. A push that Varroa does not accept is not lost: the next poll syncs the source.

The forge gets one of these answers:

| Status | Body | Meaning |
|---|---|---|
| `202` | `{"status":"accepted"}` | The push starts a sync at the next controller tick. |
| `200` | `{"status":"ignored"}` | The event is not a push, or the push does not move the tracked ref. |
| `400` | Plain text | The body of a push is not JSON. |
| `401` | `{"error":"unauthorized"}` | The token, the source, the forge, or the signature is wrong. Each cause gives this answer. |
| `405` | Plain text | The method is not `POST`. |
| `413` | Plain text | The body is larger than 1 MiB. |
| `429` | Plain text | The source got more than 60 accepted pushes in one minute. |
| `503` | Plain text | Varroa cannot check the request now. The poll still syncs the source. |

Symptoms and their causes:

- `401` for each delivery: the token in the address, the `secret` value, or the forge is wrong. Check the Secret and the webhook settings of the forge.
- `200` with `ignored`: the push moved another ref, or the source tracks a commit SHA.
- `429`: more pushes arrive than the limit allows. The poll still syncs the source.
- `503`: the cluster list or the operator of the source cluster does not answer. Check the cluster.

## Publish from OCI

```yaml
apiVersion: varroa.dev/v1alpha1
kind: CatalogSource
metadata:
  name: platform-catalog
  namespace: varroa-system
spec:
  ociRef: ghcr.io/varroaci/platform-catalog:v1
  path: catalog
  secretRef: catalog-pull
```

User-created sources set exactly one of `repoURL` and `ociRef`. OCI credentials
use `.dockerconfigjson` or `username` and `password` in a same-namespace Secret;
see [bundle source authentication](bundle-sources.md#reference-oci) for the
one-registry-per-secret constraint.

The `create_catalog_source` and `update_catalog_source` MCP tools accept
`ociRef`, `trusted` and `syncIntervalSeconds` alongside the git fields, so an
agent can manage either source kind. On update, a field is changed only when
the argument is present: omit it to keep the stored value, pass an empty string
to clear it. Setting `ociRef` clears `repoURL` and `revision`, and setting
`repoURL` clears `ociRef`, keeping the exactly-one rule satisfied.

### Manage sources in the dashboard

The Catalog Sources page lists the location of each source. The location is
the repository URL, the OCI reference, or the label "Update center" for the
reserved `varroa-update-center` source. The **+ New source** form has a **Source type**
select. The OCI type has no revision field. For an OCI source, the Revision
column shows the resolved digest. The operator manages the reserved source, so
the page has no Edit or Delete action for it. The API, the MCP tools, and
`varroactl` refuse a create, an edit, or a delete of `varroa-update-center`
with HTTP 409. A sync of the reserved source is permitted.

A row also shows the cause of a sync error, or the warnings of the last sync.
The text comes from `status.message` of the source.

The git form has a **Webhook** checkbox. Turn it on to start a sync from a
signed push event of the forge. The OCI form has no checkbox. A row with the
webhook on shows a **Webhook** action for a user with `update`. The action
shows the URL, a **Copy URL** button, and a `kubectl` command. The command
reads the signing secret. The page never shows the secret.

## Consume an item

```yaml
spec:
  inputs:
    - itemRef:
        name: standard-theme
        variables:
          organization: example
```

An unqualified item resolves in the bundle namespace, then the operator
namespace. Set `itemRef.namespace` for an exact namespace. Pin reviewed content
with `pinnedContentHash: <status.contentHash>`. A pin covers the item file, not the fields in `catalog.yaml`.
To fix a variable value, set it on the bundle.

The Catalog Items page disables **+ Add to bundle** for an invalid item and shows the item's `status.message` as the hint. It also disables the button for a `groovy` item.

## Verify synchronization

```bash
kubectl get catalogsource platform-catalog -n varroa-system
kubectl get catalogitems -n varroa-system
```

The `REPOSITORY` column shows a git source. The `OCI-REF` column shows an OCI source. The `varroa-update-center` source shows neither.

`status.lastSyncTrigger` names the cause of the last sync attempt:

- `webhook`: a push event asked for the sync.
- `request`: a user asked for the sync, with **Sync** or the API.
- `spec`: the spec changed.
- `poll`: the sync interval elapsed.

| Symptom | Check |
|---|---|
| Source is `Error` | `status.message`, URL, credentials, path, and network access |
| Item is invalid | Item `status.message` and source format |
| Bundle cannot find item | Item namespace and local-first resolution |
| Update is absent | Sync interval and `status.observedRevision` |
| Sync request is not cleared | `status.phase` is `Error`. The controller tries again on each tick until the sync succeeds. Read `status.message`. |
