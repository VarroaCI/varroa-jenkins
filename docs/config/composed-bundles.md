# Compose controller bundles

A `ComposedBundle` merges catalog items, Git bundles, and OCI bundles in a
defined order.

## Create a bundle

```yaml
apiVersion: varroa.dev/v1alpha1
kind: ComposedBundle
metadata:
  name: platform-baseline
  namespace: tenants-platform
spec:
  inputs:
    - itemRef:
        name: standard-theme
        variables:
          organization: example
    - gitSource:
        repoURL: https://github.com/example/casc-bundles.git
        path: bundles/tenant-platform
        revision: main
    - ociSource:
        ref: ghcr.io/varroaci/casc-bundles:v1
  variables:
    timezone: UTC
  jcascMergeStrategy: errorOnConflict
```

Each input sets exactly one of `itemRef`, `gitSource`, or `ociSource`. Inputs
merge from top to bottom. Two JCasC maps under one key merge key by key.
`errorOnConflict` rejects a key that two inputs set to different values. An
equal value is not a conflict, and the bundle keeps one copy. A list is one
value: two lists are equal only with the same items in the same order.
`override` lets a later input replace an earlier value, and a later list
replaces an earlier list.

The `update_composed_bundle` MCP tool accepts `inputs` and replaces the whole
list in the order given, the same way a REST `PUT` does. Omit the argument to
leave the stored inputs alone. An empty list is rejected, because a bundle with
no inputs composes to nothing.

Attach the bundle:

```yaml
spec:
  composedBundleRef:
    name: platform-baseline
```

An omitted namespace means the controller namespace. The **Bundle** card of the
controller page offers only the bundles of that namespace. To use a bundle of
another namespace, set `name` and `namespace` of `spec.composedBundleRef` with
`kubectl` or the API. With the MCP tool `update_controller`, put both in
`composedBundleRef` of the `spec` argument, because the short argument
`composedBundleRef` takes only a name. A controller with no reference uses the
built-in `varroa-starter` bundle. An explicit reference replaces that bundle.

## Edit a bundle in the dashboard

**Edit in composer** on the bundle page changes the catalog items. The editor does not show Git inputs, OCI inputs, or variables, and a save keeps them. A save without an item change keeps the input order. If a bundle names one item more than once, a save keeps only the first entry. A new item goes after the other items, but before the Git and OCI inputs at the end of the list. Any other Git or OCI input keeps its position by the number of items before it. A change of the item order can therefore move an item past such an input. To set an exact order, edit `spec.inputs`.

**Validate** and **View bundle.yaml** compose the bundle that a save writes, in the namespace of the bundle, and save nothing. They include the Git inputs, the OCI inputs, and the variables. Each action shows the errors of the bundle. An error does not stop a save. A result shows only while the editor would send the same request again. A space at the end of a text does not change the request. If you undo a change, the earlier result shows again.

## Compose a bundle in the wizard

The new controller wizard composes a bundle when you select **Compose new**. Its catalog picker groups items by namespace, with the platform namespace first. Each row shows the item type, name, namespace, catalog source, and version. Update-center plugin versions sit behind one row at the end of the platform group. A search or a type filter opens that row.

**Preview merged JCasC** composes the bundle with your variables and saves nothing. It shows each error of the bundle, such as a Git input that Varroa cannot read. An error does not stop the create. The new bundle then has the same error until you correct the cause. The preview reports a variable with an empty value as unresolved, but the create sends the empty value. A change of the inputs, the cluster, or the namespace hides the result.

The wizard saves the bundle as `<controller>-bundle` in the namespace of the controller. The annotation `varroa.dev/inline-bundle-controller-uid` on a bundle names the controller that Varroa made it for. The delete of a controller removes its bundle only when the bundle has the annotation of this controller and no other controller or Tenant uses it. An edit of the bundle does not change this rule.

**Download YAML** on the last step gives a file with the same bundle and a controller that refers to it. Apply the file with `kubectl apply -f`. `varroactl create controller` refuses this file, because it reads one controller. A bundle that you apply from this file has no annotation, so it stays when you delete the controller.

A bundle without this annotation stays. A bundle also stays when you delete a controller that you created as stopped and never started, or when you delete a controller in the first seconds after the create. To keep a bundle of the wizard, remove the annotation. To delete a bundle that stays, run `kubectl delete composedbundle <name> -n <namespace>`.

## Supply variables

Each variable applies to the whole bundle, but a `pipeline-template` input adds no variable. When two sources set one name, the later source in this list wins:

1. The default of a catalog item. The first input with a default for the name wins.
2. The variable file of a Git or OCI input. The last such input wins.
3. `spec.variables`.
4. The `variables` of an `itemRef`. The last such input wins.
5. The variables that Varroa supplies, in the table below.

The position of an input matters only within one step. An empty value in step 2, 3, or 4 also wins.

A value is one line. Varroa accepts and removes a line break at its end, and the space at its start and end. A name has no colon, no line break,
no space at its start or end, and no `#` at its start. A bundle with another name or value is `Invalid`
and keeps its last content. `errors` never shows a value. It names the variable, but not a name that
has a colon or a line break, because such a name can hold a part of a value.
For a line of a variable file, it gives the line number and no text of the line. Put a text of more than one line,
such as a certificate, directly in the JCasC or item content.

A value cannot name another variable, itself, or a variable of the table below. With `a: ${b}`, the bundle is
`Invalid` when it also has the variable `b`. Write the full text in the value, or put both names in the content.
In JCasC content, Jenkins reads the value `^${b}` as the literal text `${b}`.

Varroa also supplies:

| Variable | Value |
|---|---|
| `varroa_controller_name` | Controller name |
| `varroa_controller_namespace` | Controller namespace |
| `varroa_controller_endpoint` | In-cluster Jenkins URL |
| `varroa_controller_external_url` | External Jenkins URL |
| `varroa_controller_path_prefix` | Path ingress prefix or empty string |
| `varroa_frontend_url` | Dashboard URL |
| `varroa_oidc_issuer` | Configured OIDC issuer |
| `varroa_oidc_client_id` | Configured OIDC client ID |
| `varroa_login_url` | Configured login URL |
| `varroa_jenkins_agent_image` | Jnlp agent image, from `jenkins.agentImage` |

Unresolved required variables prevent a controller from applying the new
content. The last valid configuration remains active.

The validate and preview responses list in `unresolvedVariables` each name that stays after Varroa puts the values of steps 1 to 4 in the content.
The list leaves out the variables that Varroa supplies, also when a controller has no value for one, such as `varroa_oidc_issuer`. It does not
cover the JCasC content of a version profile. An empty list therefore does not show that each controller can apply the bundle.
A Jenkins secret-source reference, such as `${readFile:/run/secrets/key}`, is in the list only when plugin or item content holds it.

A `pipeline-template` input composes into its own content key,
`pipeline-templates.yaml`, never into `jenkins.yaml`. Catalog variables never reach a template
body: a template takes its input from its own parameter schema and a marker's `values`, not from
`${var}` substitution. See [Pipeline templates](pipeline-templates.md).

## Pin catalog content

```yaml
- itemRef:
    name: standard-theme
    pinnedContentHash: <sha256>
```

When the catalog item changes, the composed bundle enters `Drifted` until the
pin is updated. Unpinned items track current catalog content. A pin does not cover a variable default in
`catalog.yaml`. If an input also has an error, the bundle is `Invalid` and keeps its last content.
`warnings` names the drifted item too, except after a merge error or for content that is too large.

## Inspect and control rollout

| Status field | Use |
|---|---|
| `phase` | `Pending`, `Ready`, `Drifted`, or `Invalid` |
| `resolvedHash` | Digest of merged unresolved content |
| `contentRef` | ConfigMap containing that content |
| `observedRevisions` | Resolved item hashes, Git commits, and OCI digests. `<index>/fields` is a hash of the item type and variable defaults |
| `missingItems`, `driftedItems` | Catalog item inputs that do not exist, or that differ from their pin |
| `errors`, `warnings` | Resolution and validation findings |

A `warnings` entry also names each top-level item manifest key other than `items`, which the bundle drops. See [Top-level keys](items.md#top-level-keys).

The **Composition** section of the bundle page shows one state for each input:

| State | Meaning |
|---|---|
| `Resolved` | The row shows the revision of the last check that read the input |
| `Missing` | The catalog item does not exist |
| `Drifted` | The catalog item differs from its pin |
| `Unknown` | No check has read this input since the last change of the bundle spec |

After a change of the spec, each row is `Unknown` until the operator reconciles the bundle, in about 15 seconds.
The row of a changed input stays `Unknown` while the input does not resolve. If the pass fails, all rows stay `Unknown` until a later pass succeeds.

Pause dependent controller rollout during review:

```bash
kubectl annotate composedbundle platform-baseline -n tenants-platform \
  varroa.dev/rollout-paused=true
```

Remove the annotation to resume. See [rollout waves](../operations/rollout-waves.md)
for staged application.

### When a bundle composes

A bundle composes again when its spec or an input changes. A Git input with no `revision` tracks the
default branch. An operator that finds no recorded revision for an input composes the bundle one time, for
example after an upgrade. Equal content keeps `resolvedHash`, and no controller gets a change.

After an upgrade that changes the merge rules, each `Ready` or `Drifted` bundle also composes until one compose succeeds.
An `Invalid` bundle that keeps its last content does not compose for this reason.
Other bundle changes and catalog syncs can wait until all these composes end, with at most two minutes of remote fetches for each bundle.

### Failed passes

The operator checks each bundle every 15 seconds. A pass can fail to read an input or to store the
content. The bundle then keeps its phase and its last good content, and the next pass tries again. If the
failure stays, the operator waits longer between two tries, up to about 4 minutes. A new version of the
bundle or of an input ends the wait. A `warnings` entry that starts with `compose pass failed` names the
cause. It goes away after a good pass.
A bundle that has no content yet shows `Invalid` instead.

`Invalid` means that the bundle itself needs a change. An `errors` entry that starts with
`input credential` names a Secret. Repair the Secret, and the next pass composes the bundle.

### Content size limit

The operator stores merged bundle content only when it is 900 KiB or less. That is 921,600 bytes. The desired state reaches Jenkins in one NATS message of at most 1 MiB. A larger bundle cannot reach the controller. Such a bundle moves to `Invalid`. Its `errors` entry starts with `content too large`. It names the total size, the limit, and the largest key. The last valid content stays active. `contentRef` keeps pointing at that content. Reduce the bundle, or move its controllers to a separate bundle.

## Trace a job back to its bundle input

The pipelines dashboard's job page shows a `Defined by` card. Its `Bundle` row links to this
bundle's own page. Its `Source input` row names the input that declared the job:

- A git input shows the repository and the resolved revision, linked to the repository at that
  revision when the repository matches a recognized host.
- An OCI input shows the reference and the resolved digest as text. No OCI registry has a
  browsable web shape this feature addresses.
- A catalog item input shows the item's name and namespace as text.

The `Jenkinsfile` row links to the file at the job's last checked-out commit under the same
recognized hosts, when the job's last run recorded the script's path within its own repository.
A multibranch job reads the run of its default branch. See
[Find the Jenkinsfile](../tutorials/multibranch.md#find-the-jenkinsfile). A branch job names its
multibranch job in a `Declared item` row.

A repository is recognized when, after stripping one trailing `.git`, it takes one of three
forms: `https://<host>/<owner>/<repo>`, `ssh://git@<host>/<owner>/<repo>`, or the scp-like
`git@<host>:<owner>/<repo>`. In every form, `<host>` is exactly `github.com` or `gitlab.com`.
Every other host, and every URL that does not fit one of the three forms, shows as plain text:
the URL and the revision, with no link.

## Preflight plugin pins

The validate and preview responses also include `pinPreflight`, computed
against the same resolved plugin set a controller would apply. `conflicts`
names any non-core artifact whose bundle-pinned version differs from that
set; `missing` names any pinned artifact the set doesn't carry at all. Both
arrays come back empty, never `null`, when nothing is amiss.

`pinPreflight` is advisory: it exists so a conflict shows up while the bundle
is still being authored, before it's ever attached to a controller. See
[pin Jenkins plugins](plugin-pinning.md) for how the equivalent
`PluginPinConflict` condition behaves once a bundle is in use.

## Troubleshoot

| Symptom | Check |
|---|---|
| Merge conflict | Input order or deliberate `override` strategy |
| `errors` names a variable | Give the variable a one-line value that names no variable. See [Supply variables](#supply-variables) |
| Missing item | `status.missingItems` and namespace resolution |
| Ready bundle is not applied | Variables, rollout pause, waves, and reconciliation mode |
| Authorization content disappears | Configure [Jenkins RBAC](../security/jenkins-rbac.md) |
