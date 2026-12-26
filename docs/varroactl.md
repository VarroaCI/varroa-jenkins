# varroactl CLI

`varroactl` manages Varroa from a terminal. Command help is exhaustive:

```bash
varroactl --help
varroactl <command> --help
```

## Install and connect

Every release publishes `varroactl` binaries for Linux and macOS on amd64 and
arm64, and for Windows on amd64. Download the archive for your platform from the
[latest release](https://github.com/VarroaCI/varroa-jenkins/releases/latest),
verify it, and put it on your path:

```bash
# Resolve the newest release, or set VERSION explicitly to pin one.
VERSION=$(curl -fsSL https://api.github.com/repos/VarroaCI/varroa-jenkins/releases/latest \
  | grep -m1 '"tag_name"' | cut -d'"' -f4)
VERSION=${VERSION#v}
OS=linux   # or darwin
ARCH=amd64 # or arm64

curl -fsSLO "https://github.com/VarroaCI/varroa-jenkins/releases/download/v${VERSION}/varroactl_${VERSION}_${OS}_${ARCH}.tar.gz"
curl -fsSLO "https://github.com/VarroaCI/varroa-jenkins/releases/download/v${VERSION}/SHA256SUMS"

# macOS ships shasum rather than GNU sha256sum.
if command -v sha256sum >/dev/null; then
  sha256sum --ignore-missing -c SHA256SUMS
else
  grep " ./varroactl_${VERSION}_${OS}_${ARCH}.tar.gz$" SHA256SUMS | shasum -a 256 -c -
fi

tar -xzf "varroactl_${VERSION}_${OS}_${ARCH}.tar.gz"
sudo install -m 0755 varroactl /usr/local/bin/varroactl
varroactl version --client
```

The commands above do not apply on Windows. On Windows, download `varroactl_<version>_windows_amd64.zip` from the same release. In PowerShell, compare its hash with the matching line in `SHA256SUMS`:

```powershell
$VERSION = "<release version without the leading v>"
$archive = "varroactl_$($VERSION)_windows_amd64.zip"
(Get-FileHash ".\$archive" -Algorithm SHA256).Hash
```

Unzip the archive and put `varroactl.exe` on your `PATH`.

Or build it from a source checkout:

```bash
make build-cli
./bin/varroactl version --client
```

Sign in with the browser flow:

```bash
varroactl login --server https://varroa.example.com
```

varroactl prints the login URL before it starts the browser. If no browser window opens, paste the URL into a browser on the same computer.

The login waits for the browser callback or the timeout, not for the browser launcher.

The login page names the loopback port, the key name, and your account. Select **Approve** to send a new API key to varroactl. Select **Deny** to stop the login. With no dashboard session, the page asks you to sign in first. After the sign-in, the browser comes back to the same page.

The wait stops after `--timeout` (default `5m`). After the timeout, the login URL does not work. Run `varroactl login` again.

A `--server` value without a scheme gets `https://`, so `--server varroa.example.com` also works. Write `http://` in full for a server without TLS.

For automation, pass an API key through standard input:

```bash
printf '%s\n' "$VARROA_API_KEY" | varroactl login \
  --server https://varroa.example.com --api-key -
```

Password accounts use `--username` and `--password-stdin`. OIDC users use the browser flow. See [API keys](security/api-keys.md) for key lifecycle and handling.

## Use contexts

A context stores the server, API key, default namespace, and default cluster. It lets one workstation safely target multiple installations.

```bash
varroactl config set-context production \
  --server https://varroa.example.com --namespace tenant-a --cluster core
varroactl config use-context production
varroactl config get-contexts
varroactl config current-context
```

Use `--context`, `--server`, `--namespace`, or `--cluster` for one command without changing the saved context. Flag values override environment variables, which override the config file. `VARROACTL_SERVER`, `VARROACTL_API_KEY`, `VARROACTL_CONTEXT`, and `VARROACTL_CONFIG` provide environment-based configuration.

## Common workflows

```bash
# Inspect controllers.
varroactl get controllers -n tenant-a
varroactl describe controller tenant-a/controller-a

# Show each change that waits for an approval, in the column APPROVALS.
varroactl get controllers -o wide

# Apply a controller definition and observe it.
varroactl create controller -f controller.yaml
varroactl watch -n tenant-a

# Perform lifecycle work.
varroactl restart controller tenant-a/controller-a
varroactl power controller tenant-a/controller-a stopped

# Preview a fleet operation before creating it.
varroactl broodop run restart --selector tier=canary --dry-run

# Trigger a pipeline run and list its builds.
varroactl run tenant-a/checkout-api --param ENVIRONMENT=staging
varroactl builds tenant-a/checkout-api

# Check a pipeline template marker before it is committed.
varroactl lint marker --tenant tenant-a --marker .varroa/pipeline.yaml

# Lint a declarative Jenkinsfile on the tenant's cell before it is committed.
varroactl lint jenkinsfile --tenant tenant-a --file Jenkinsfile

# List the fleet locks, then force-release a releasing lock that no live pod holds.
varroactl locks list --tenant tenant-a -o wide
varroactl locks release tenant-a/deploy-prod --run <run id> --reason "<why>"

# List the agent tasks of a tenant, then check the image of one task.
varroactl agent-tasks list tenant-a
varroactl agent-tasks probe tenant-a nightly-review

# Start a run, wait for its end, and print the end of its transcript.
varroactl agent-tasks run tenant-a nightly-review --wait

# List the Jenkins role bindings and the controller of each rbacSpec binding.
varroactl get jenkinsrolebindings

# List the Varroa role bindings and the owner of each operator-made binding.
varroactl get rolebindings

# Show the webhook address of a git catalog source.
varroactl webhook catalogsource tenant-a/platform-catalog
```

Use [Controller lifecycle operations](operations/lifecycle.md) for state changes, [Brood operations](operations/brood-operations.md) for fleet actions, [Brood schedules](operations/brood-schedules.md) for recurring work, and the [pipelines tutorial](tutorials/pipelines.md) to trigger a run, read a log, and download an artifact.

`run` and `builds` split `<tenant>/<job>` on the first slash. `<job>` may omit or repeat the tenant's folder segment; both forms reach the same job. Both percent-encode the job path, so slashes reach the server intact. `--param` is repeatable and takes `key=value`. A repeated key is a usage error. `run` mints one client token per invocation, so a retried request runs one build. It prints the run identifier on success. Add `--follow` to wait for the run record and stream its log until the run ends. The record appears when the controller answers the trigger. A connected controller answers within 7 minutes 30 seconds. That time includes five minutes for a Jenkins that is not ready and 90 seconds for a job that the controller does not hold yet. A run wakes a hibernated controller first, and the pod start adds to that time. After ten seconds with no record, the command prints one line on stderr. When the wait ends with no record, the command prints the command that follows the run later, and exits 1. The run can still start, for example after the controller pod starts again. The command exits non-zero when the run's result is not a success. A refused trigger ends the run with the result `TRIGGER_FAILED`. The follow then stops within ten seconds, prints the reason code and the error text, and exits 1. A job that does not exist gives the reason code `JOB_NOT_FOUND` after about 90 seconds. An interrupt stops the follow and exits 0.

`lint marker` reads a [pipeline template](config/pipeline-templates.md) marker file, resolves it against the named tenant's delivered templates, and prints each finding's severity, path, and message. `--marker` defaults to `.varroa/pipeline.yaml`. The command exits zero when the marker is valid and non-zero otherwise, so a pre-commit hook or a pipeline step can gate on it.

`lint jenkinsfile` reads a Jenkinsfile and sends it to the tenant's cell. The cell runs the Jenkins declarative linter, and a cell-hosted tenant also runs the Varroa cell rules. It prints each error's source, line, column, and message. `--file` defaults to `Jenkinsfile`. The lint writes nothing and never wakes a hibernated cell, so a hibernated or stopped cell answers a refusal. The command exits non-zero when the file has any error or the server refuses the request.

`preview bundle -n NS -f FILE` composes a [bundle](config/composed-bundles.md) and stores nothing. It prints the composed files, then the lists `Missing`, `Drifted`, `Plugin Pin Conflicts`, `Plugins Not in the Plugin Set`, `Errors`, `Warnings`, and `Unresolved Variables`. It omits an empty list. The two plugin lists show the [pin preflight](config/composed-bundles.md#preflight-plugin-pins). Only `-o json` and `-o yaml` show the pipeline templates. The command exits 1 when the preview has errors, also with `-o json` and `-o yaml`. A missing item is also an error. The other lists do not change the exit code.

`get jenkinsrolebindings` prints `NAME`, `ROLE`, `SUBJECTS`, `JENKINS-SCOPE`, `CONTROLLER-SCOPE`, and `CONTROLLER`. The two scope columns use the words of the dashboard Jenkins Role Bindings page. `JENKINS-SCOPE` shows `Global`, `Folder: <folder>`, or `Pattern: <pattern>`. A `Folder` scope adds `(Children)` or `(Subtree)` when it covers more than the folder. A binding with no Jenkins scope shows `Global`. `CONTROLLER-SCOPE` shows `ns:<a>,<b>` for the namespaces and `sel:<key>=<value>` for the controller labels. `Selector` shows a selector with only match expressions. A binding with no controller scope shows `Cluster-wide`. A scope that varroactl cannot read shows `-`. The operator writes one binding for each role in the `spec.rbacSpec` of a controller. `CONTROLLER` shows that controller as `<namespace>/<name>`. It shows `-` for every other binding. See [Configure Varroa RBAC](security/varroa-rbac.md#create-a-custom-role).

`get rolebindings` prints `NAME`, `ROLE`, `SUBJECTS`, `SCOPE`, and `OWNER`. `SCOPE` uses the words of the dashboard Varroa Role Bindings page. `ns:<a>,<b>` shows the namespaces. `sel:<key>=<value>` shows the controller labels. A label with an empty value shows as `<key>=`. `Selector` shows a selector with only match expressions. `tenant:<name>` shows a tenant, followed by `jobs:<glob>` when the grant names jobs. A binding with no scope shows `Cluster-wide`. A scope that names no namespace, label, expression, or tenant shows `All controllers`. See [Restrict the binding](security/varroa-rbac.md#restrict-the-binding). `OWNER` shows the `TenantAgent` or `BroodSchedule` that writes the binding, as `<kind>/<namespace>/<name>`. It shows `-` for every other binding. See [Read a role binding that the operator writes](security/varroa-rbac.md#read-a-role-binding-that-the-operator-writes).

The body of `varroactl create tenant -f` and `varroactl edit tenant` is the REST body. It takes `serviceAccounts` under `pipelines`, not under `spec.pipelines`. See [List the ServiceAccounts of a tenant](operations/tenant-pod-identity.md#list-the-serviceaccounts-of-a-tenant).

## Serve MCP over HTTP

`varroactl mcp` is a stdio bridge. `varroactl mcp serve` starts an HTTP proxy on a loopback address. Both send the API key of the context to `/api/v1/mcp`. The proxy accepts a request with no `Origin` header. It also accepts one `Origin` of the form `http://127.0.0.1:<port>`, `http://[::1]:<port>`, or `http://localhost:<port>`. It answers HTTP 403 for any other `Origin` and for two or more `Origin` headers. It removes the `Origin` header before it forwards a request. A `--listen` value with no host, such as `:8811`, binds `127.0.0.1`.

The endpoint refuses a session token, so store an API key with `varroactl login --api-key` or `varroactl set-context --api-key`, or set `VARROACTL_API_KEY`.

## Work across clusters

Set a context default with `varroactl config set-cluster <name>`, or pass `--cluster <name>` to commands that target a cluster. List membership with:

```bash
varroactl get clusters
```

Selector-based brood operations can include `--clusters <names>` or `--clusters all`. Explicit multi-cluster names use `cluster/namespace/name`. See [Adding a member cluster](install/multi-cluster.md).

`varroactl activity --cluster <name>` reads the activity of one cluster. Without `--cluster`, it reads every cluster. The context default cluster does not apply to `activity`. A `--controller` value matches that controller on every cluster, so set `--cluster` to read one controller.

## Work with agent tasks

`agent-tasks` reads and starts the [agent tasks](agents/agent-tasks.md) of a tenant.

| Command | Result |
|---|---|
| `agent-tasks list TENANT` | Lists the tasks. `ACCEPTED` shows `yes` or the reason of the refusal. |
| `agent-tasks get TENANT TASK` | Shows one task. `-o yaml` shows the whole task. |
| `agent-tasks run TENANT TASK` | Starts a run and prints the id of the start request. `--input key=value` is repeatable. `--pull-request N` names a pull request that the task opened, and the run adds commits to it after an approval. `--update` merges the present target branch into that pull request and needs `--pull-request`. `--wait` waits for the end of the run and then prints the run as `show` does. |
| `agent-tasks runs TENANT TASK` | Lists the newest runs. `--limit` takes 1 to 200. The default is 50. `REASON` shows `no_worker` while a run [waits for a worker](agents/agent-task-install.md#size-the-workers). |
| `agent-tasks show TENANT TASK [RUN]` | Shows [one run](agents/agent-task-images.md#read-a-run) and the last lines of its transcript. Without `RUN`, it shows the newest run. `--lines` takes 1 to 500. The default is 100. `--from-line` starts at an earlier line. |
| `agent-tasks probe TENANT TASK` | Starts a [probe run](agents/agent-task-images.md#probe-an-image), waits for its end, and prints each check. |

`list`, `get`, `runs`, and `show` need read on the Tenant. `run` and `probe` need write.
When two namespaces hold the task name, add `--namespace`. The default namespace of
the context has no effect here.

`run --wait` exits 0 when the run completed. It also exits 0 at once when the run waits
for an approval, and it prints the address where a person decides. It exits 1 when the
run failed, was cancelled, or was skipped.

`show` prints long inputs and a long result file only with `-o json` or `-o yaml`. The
text of a run comes from the program in the sandbox. The table form drops each control
character of that text.

`probe` exits 1 when a check failed or when the run did not complete. An interrupt
stops the wait of `probe` and of `run --wait`, and the command exits 1. The run continues. The check lines come from a run of the
image of the tenant. They help the author of the image, and they are no proof for
another person.

## Output, streams, and safety

Use `-o table`, `wide`, `json`, `yaml`, or `name`. Follow controller state with `watch`, `logs`, `events controller`, `mite`, or `activity`.

`logs` also reads a pipeline run's log. Pass a controller argument (`NS/NAME`) or a run identifier (a UUIDv7). A run identifier holds no `/`, so the two forms never collide. Without `-f` the command prints the log once and exits. With `-f` it streams the log until the run ends. When the run has no record yet, `-f` first waits for it, as `run --follow` does. A `DUPLICATE` run that never built has no result. For such a run, the command prints `finished with no result` and exits 1. A `TRIGGER_FAILED` run has no build and no log. The command prints `run <id> was not started (<reason code>): <error>` and exits 1. A `CLAIM_EXPIRED` or `CLAIM_ABANDONED` run can still build later. Follow it again to read that build. After a reconnect, it continues after the last line it printed:

```bash
varroactl logs 0192f0a1-1c2d-7abc-9def-0123456789ab -f
```

`edit`, `patch`, and `power` can encounter field-ownership conflicts. Use `--force` only after reviewing [field conflict recovery](operations/lifecycle.md#resolve-field-conflicts). For plugin-pack and air-gap workflows, use [Plugin packs](config/plugin-packs.md) and [Air-gapped installation](install/air-gapped.md). Use `varroactl logout --revoke` when a stored key must be revoked.

`create controller`, `preflight`, and `render` read a file with one controller. They refuse a file with more objects, such as the **Download YAML** file of a composed bundle. Apply such a file with `kubectl apply -f`.

The operator runs its preflight checks on each controller create, update, and preflight request. When a check fails, the operator refuses the request. `create`, `preflight`, `edit`, `patch`, and `power` then print a `CHECK`, `STATUS`, and `MESSAGE` table on stderr and exit 1. Any other refusal prints the status and the server message.

When the server returns a `resourceVersion` for the object, `edit` sends the version it read. If another writer changes the object during your edit, the edit stops with the message `the object changed while you edited it; run the edit again` and exits 1.

A `delete` of a name that does not exist prints `error from server (404)` and the server message, then exits 1.
A refusal with a machine code, such as `federated_copy`, prints the server message instead.

## Scale a cell pool

`cellpool` is a cluster-scoped noun (alias `cellpools`) serving `get` and `describe`, plus the
top-level verb `scale`:

```bash
varroactl get cellpools
varroactl describe cellpool jenkins-lts
varroactl scale cellpool jenkins-lts --warm 3 --max-cells 8
varroactl scale cellpool lts-2-588 --cluster east --warm 2
```

`get cellpools` prints `CLUSTER`, `NAME`, `PROFILE`, `WARM`, `PLACED`, `FREE`, and `READY` for
every cluster. `--cluster` narrows the list. A warning names a cluster that does not answer.
`describe` adds the cluster, the tenant list, and the `PoolReady` condition. A command on one pool
uses the core cluster when you give no `--cluster`. Every cell-pool command refuses `--namespace` and
`--all-namespaces`, because `CellPool` is cluster-scoped.

`scale` sends only the flags you pass, so an unnamed dial keeps its stored value. A call with
neither `--warm` nor `--max-cells` is a usage error, and so is a negative value; both are reported
before any request.

There is no `create cellpool` and no `delete cellpool`. Create and delete a pool with `kubectl` or
through GitOps. See [Cells and pipelines tenants](operations/cells.md).

## Export a catalog

`export catalog` copies a CatalogSource to a destination. It reads the source from git or OCI. It accepts a directory-convention catalog or a catalog with `catalog.yaml`. An [error in the index](config/casc-catalog.md#errors-in-a-catalog) stops the export. The export leaves out symbolic links. Thus an entry of `catalog.yaml` that names a link is an error. In a catalog with no `catalog.yaml`, a linked file is left out with no error.

```bash
varroactl export catalog --namespace varroa-system --name platform-catalog \
  --to tar:///transfer/platform-catalog.tar.gz
```

`--to` accepts `oci://`, `dir://`, and `tar://`. The command refuses `uc://`, because the update center serves plugin packs only.

If the CatalogSource sets `spec.secretRef`, pass the Secret as a file. The command applies the same allowed-hosts check as the controller:

```bash
(umask 077; kubectl get secret git-creds -n varroa-system -o yaml > secret.yaml)
varroactl export catalog --namespace varroa-system --name platform-catalog \
  --secret-file secret.yaml --to tar:///transfer/platform-catalog.tar.gz
rm -f secret.yaml
```

A username and password Secret needs the `varroa.dev/allowed-hosts` annotation. See [Reference Git](config/bundle-sources.md#reference-git). Delete the file after use.

`varroactl import` copies the result to a registry. Set a `CatalogSource.spec.ociRef` to that reference to serve the catalog from it. The source keeps its `spec.path`.

## Transfer a release bundle

`export release` writes one air-gap bundle: the chart, every image the chart uses, the plugin packs of the profiles you name, and a manifest. `import release` checks the bundle and then pushes it to an internal registry.

```bash
varroactl export release --version 3.0.0 --values values-prod.yaml \
  --profile jenkins-version-2-588 --to tar:///transfer/varroa-3.0.0.tar.gz

varroactl import release --from tar:///transfer/varroa-3.0.0.tar.gz \
  --to oci://registry.example.com/varroa --manifest-digest sha256:<digest>
```

The export needs a connected Varroa of the same version and `helm` on the path, or the `--helm` flag. The import needs neither. Pass `--bundle-dir` for JCasC pod templates that name images, and `--image` for any other image. The export refuses an image with the tag `latest` and an image that no chart value names. The export does not read images in pipeline scripts or in user-created pod templates. The manifest lists those sources under `unseen`.

`import release` checks the manifest digest, every blob, and every artifact tag before any push. It prints the values that point the chart at the internal registry. Add `--uc uc://<host>[:<port>]` to upload the plugin packs to an update center. That needs `VARROACTL_UC_TOKEN`. A tar archive is extracted under the system temp directory. `--work-dir <dir>` names another directory with room for the bundle. The import accepts only the release layout files, and it refuses any other archive entry. The first entry must be `release-manifest.json`, and the import checks its digest before it reads anything else. A hand-built archive must put the manifest first, and each blob that the manifest lists must have its recorded size. See [Air-gapped installation](install/air-gapped.md#transfer-one-bundle).

The commands read registry credentials from the Docker config. `--registry-config <file>` names a plain config file instead. A credential helper that fails makes a registry fetch fail with `exit status 1`.

## Register an external runner

`runners` is an ordinary cluster-scoped noun (alias `rnr`): `get`, `describe`, `create`,
`delete`, `edit`, and `patch` all work. `edit` and `patch` send a JSON merge patch, not a
full-replace `PUT`.

```bash
varroactl get runners
varroactl get runners win-1 -o yaml
varroactl patch runners win-1 -p '{"spec":{"numExecutors":2}}'
```

The `runner` command group adds the registration workflow: `runner register` creates a
`Runner`, waits for the operator to fill its status, and prints the next step; `runner list`
and `runner delete` are thin aliases over the noun verbs.

```bash
varroactl runner register win-1 --tenant tenant-a --remote-fs /var/j
varroactl runner list --tenant tenant-a
varroactl runner delete win-1
```

See [External runners](operations/runners.md) for the full field reference, both launcher
classes, and platform walkthroughs.

## Reach a headless controller

A [headless controller](security/headless-controllers.md) has no Ingress and no external URL.
`break-glass` grants a short-lived admin session through a local proxy.

```bash
varroactl break-glass <namespace>/<name> --reason "<why>"
```

| Flag | Default | Meaning |
|---|---|---|
| `--reason` | none, required | Why you need the session. Recorded on the audit event. At most 256 characters. |
| `--ttl` | `15m` | How long the token stays valid. |
| `--target` | `http://127.0.0.1:8080` | The local end of your `kubectl port-forward`. |
| `--listen` | `127.0.0.1:0` | Where the proxy listens. Must be a loopback address. |
| `--cluster` | the context default | The cluster the controller runs on. Break-glass reaches only the core cluster. |
| `-n`, `--namespace` | the context default | The controller's namespace. |

Run the command. In another terminal, run the `kubectl port-forward` command it prints. Open
the proxy URL it prints in a browser. The session ends when the token expires or you press
Ctrl-C.
