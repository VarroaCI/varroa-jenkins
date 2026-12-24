# Tenant Pod Templates

A pipelines tenant on a cell gets the operator's `<tenant>-default` pod template. The tenant bundle
can add more pod templates. Read [Cells and pipelines tenants](cells.md) first.

## Where the templates come from

A tenant bundle composes `podtemplate` catalog items, or declares a kubernetes cloud in a `jcasc`
item. The operator reads the `templates` list of every kubernetes cloud in the tenant's
`jenkins.yaml`, in bundle order. It puts each template on the tenant's own cloud, after
`<tenant>-default`. Every member cell of the tenant, active or standby, renders the same templates.
A draining tenant keeps its templates, so a build that still runs can get its agent.

## What the operator writes

The operator writes four keys on each template:

| Key | Value |
|---|---|
| `name` | `<tenant>-<name>` |
| `namespace` | the tenant's `spec.pipelines.agentNamespace` |
| `serviceAccount` | the requested name if `spec.pipelines.serviceAccounts` permits it. An absent, null, or empty value uses `varroa-agent-<tenant>`. An unlisted name or a value that is not a string skips the template. |
| `label` | `varroa-tenant-<tenant>`, then `<tenant>-<token>` for each token of the tenant's `label` |

The operator does not use the tenant's own values of `name`, `namespace`, or `label`. It drops a
label token that starts with `varroa-tenant-`. It also drops a `labels` key and records no warning, because the
plugin attribute is the singular `label`. Every other key, for example `containers`, `volumes`,
`yaml`, or `idleMinutes`, passes through unchanged.

A pipeline selects a template with its prefixed label:

```groovy
pipeline {
  agent { label 'payments-golang' }
  stages { stage('build') { steps { sh 'go build ./...' } } }
}
```

Do not use the label token `default`. It renders `<tenant>-default`, and the operator's own template
then answers that label.

In `inheritFrom`, name a template by the name the bundle gives it. The operator changes that token
to the `<tenant>-<name>` form. It keeps every other token as written. A template does not inherit
a `serviceAccount` through `inheritFrom`. It takes the ServiceAccount of its own entry.

## ServiceAccounts

A template runs its pods as the ServiceAccount of its `serviceAccount` key. The name must appear in
`spec.pipelines.serviceAccounts` of the `Tenant`. The names `default` and `varroa-agent-<tenant>`
need no entry. See [Tenant pod identity](tenant-pod-identity.md#list-the-serviceaccounts-of-a-tenant).

A name in the pod `yaml` of a template has no effect on the ServiceAccount. The operator writes the
template's `serviceAccount` key, and it keeps the template. It adds a `BundleKeysIgnored` entry that
names the template.

## Variables and skipped templates

The operator resolves the tenant bundle's own variables in each template first, in one pass. A
variable value that names another variable is not resolved again. Then the operator skips a
template, and applies the others, when:

1. the entry is not a map;
2. a value or a key still holds `${`, an escaped `^${` included;
3. `name` is missing, is not a string, or is empty;
4. `name` is `default`;
5. `label` is present and is not a string;
6. `serviceAccount` is set, is not null, and is not a string;
7. `serviceAccount` names a ServiceAccount that is neither `default`, `varroa-agent-<tenant>`, nor
   listed in `spec.pipelines.serviceAccounts`. A null or empty `serviceAccount` keeps the template,
   and the operator uses `varroa-agent-<tenant>`;
8. an earlier template of the tenant has the same `name`.

Each skip adds a `PodTemplateSkipped` entry to the `Tenant`'s `TenantWarnings` condition. In a pod
`yaml`, write a shell variable as `$VAR`, not `${VAR}`.

The operator ignores all other content of `jenkins.yaml`. It records one `BundleKeysIgnored`
entry that names each ignored key path. A `jenkins.yaml` that does not parse gives one
`BundleKeysIgnored` entry and no template.

### Upgrade from an earlier release

Read each item. Some need a change from the administrator or the author.

- A bundle template that names `default` now runs its pods as `default`. Before this release, the
  operator replaced that name with `varroa-agent-<tenant>`. To keep `varroa-agent-<tenant>`, remove
  the `serviceAccount` key.
- A bundle template that names an unlisted ServiceAccount, or a value that is not a string, is now
  skipped. Add the name to `spec.pipelines.serviceAccounts`, or remove the key. The tenant warning
  `PodTemplateSkipped` names each skipped template.
- An inline pod template with a ServiceAccount. The name must be in `spec.pipelines.serviceAccounts`. The names `default` and `varroa-agent-<tenant>` need no entry. This applies to the `serviceAccount` option and to a name in the pod `yaml`. The cluster refuses the pod in each other case, and the build log shows the reason.
- An inline pod template that names no ServiceAccount and has no `inheritFrom` runs as `default`. With `inheritFrom`, it uses the ServiceAccount of that template. Nothing changes.
- The agent ServiceAccount `varroa-agent-<tenant>` has no right on the Kubernetes API. A build step
  that manages pods needs a listed ServiceAccount with a Role. An author finds the remedy in
  [Let a build manage pods](tenant-pod-identity.md#let-a-build-manage-pods). The upgrade is complete
  after the [one-time cleanup](tenant-pod-identity.md#clean-up-after-the-upgrade).

## Agent pod lifetime

An agent pod can outlive the cell instance that launched it. The new instance holds no node for
it until a resume adopts it. These mechanisms delete such a pod:

| Mechanism | Covers | Deletes a stale pod within |
| --- | --- | --- |
| The operator, for a pod that is not Running | Every case | About 4 minutes |
| Kubernetes plugin garbage collection on the tenant cloud | A cell roll, a slot move, a standby promotion | About 41 minutes |
| The operator, for a Running pod | An unschedulable slot holder, a removed slot, a plugin fault | About 46 minutes |
| The operator, during teardown | A dropped `spec.pipelines` or a deleted `Tenant` | At once |
| The operator, for the agent pods of a run that the mark ends | A run with replicated state | About 1 minute after the mark |
| The operator, after it confirms a cell instance gone | A hard kill of a cell pod | About 1 to 4 minutes after the operator confirms the instance gone |
| Graceful cell stop | Idle pod kept by `idleMinutes` | At stop |

The release after a confirmed cell instance keeps every pod whose node a running or `heartbeat-lost`
build stores, because a resume can adopt it.

A pod that is not Running never ran a build step, so no resume adopts it. A Running pod can hold
a node that a late resume adopts, so it outlives the longest resume window.
Every live cell instance refreshes the `kubernetes.jenkins.io/last-refresh` annotation on its own
agent pods once a minute. The operator deletes only a pod that carries the `varroa.dev/tenant-name`
label, carries the `kubernetes.jenkins.io/controller` label, and carries a valid refresh annotation.
See [Tenant pod identity](tenant-pod-identity.md).
Teardown keeps the `Tenant` finalizer until the tenant's agent pods are gone, or for ten minutes at
most. Each check runs once a minute, and no timeout is configurable.

## Agent loss after a Jenkins restart

A cell's Jenkins can stop while a build runs on an agent pod. A restart in the same pod keeps the
Jenkins home, so Jenkins resumes the build and waits for the agent to reconnect. The agent pod keeps
its processes and connects to the restarted Jenkins process.

A cell roll is different. The new pod starts with an empty Jenkins home. A tenant that runs
[Pipeline mesh](pipeline-mesh.md) continues the build on the new pod, and that replays the work since
the last push. Without the mesh, the run ends as `INTERRUPTED` with the reason `cell-rolled`. See
[Cell loss](cell-loss.md).

For each open `node` block, the resumed build log shows this line:

```text
Waiting for reconnection of <agent> before proceeding with build
```

This line is not an error. Jenkins writes no second line when the agent connects. A long step can
then stay silent until it writes its next output. A line `Timeout set to expire in <time>` comes from
the `timeout` option of the pipeline. It shows the time that remains of that option.

The agent pods run in the namespace that `spec.pipelines.agentNamespace` of the `Tenant` names. The
cell namespace holds no agent pod.

When the agent does not connect within 5 minutes, Jenkins ends the `node` block with this line:

```text
<agent> has been removed for 5 min 0 sec; assuming it is not coming back, and terminating node step
```

The step fails, and the build continues as for any other failed step. Varroa keeps the Jenkins
default of 5 minutes.

To run the stage again on a new agent pod, add a `retry` option with the `kubernetesAgent()`
condition:

```groovy
stage('Test') {
  agent { label '<pod-template-label>' }
  options {
    retry(count: 2, conditions: [kubernetesAgent()])
  }
  steps {
    sh 'make test'
  }
}
```

The Kubernetes plugin supplies `kubernetesAgent()`. It matches the loss of a Kubernetes agent, such
as a deleted or evicted pod. It does not match a container that ran out of memory. Without
`conditions`, `retry` repeats the stage after any error. The condition limits the retry to agent
loss. Jenkins reruns the stage from its first step, up to `count` times. Make sure that the stage
is safe to run again.

## Agent loss on a running cell

A node failure can disconnect an agent pod from a cell that continues to run. The agent connects
again when its node recovers, and the build continues. Until then, a running step waits for the
agent. When the agent stays offline for 5 minutes, Jenkins ends the step with this line:

```text
<agent> has been removed or offline for 5 min 0 sec; assuming it is not coming back, and terminating shell step
```

A step that starts while the agent is offline fails at once. The stage fails, and the build
continues as for any other failed step. The `retry` option with the `kubernetesAgent()` condition
in the previous section runs the stage again on a new agent pod.

An offline agent does not stop Jenkins from creating a pod for another request with the same
label. A pod template `instanceCap` counts the offline agent until Jenkins removes it.

An agent that disconnects and connects again many times starts the 5-minute wait again each time.
Add a `timeout` option to the stage to limit its duration.

## Build a container image

An agent pod has no Docker daemon. A `docker.build` step or an `agent { docker … }` block does
not run on a cell. Build the image with kaniko in a pod template instead. Kaniko needs no
daemon, no privileged container, and no security context. Varroa tests this recipe on a cell
with kaniko `v1.23.2`.

Kaniko runs as root. The agent namespace must allow the Pod Security `baseline` level, because
the `restricted` level refuses the pod. BuildKit rootless needs an unconfined seccomp profile,
and `baseline` refuses that profile. The operator renders no NetworkPolicy in the agent
namespace, so the cluster's own egress rules decide which registries the pod reaches.

1. Add a `podtemplate` item to the tenant bundle:

   ```yaml
   # clouds.kubernetes.templates[]
   - name: kaniko
     label: kaniko
     idleMinutes: 0
     podRetention: "never"
     containers:
       - name: kaniko
         image: gcr.io/kaniko-project/executor:v1.23.2-debug
         command: /busybox/cat
         ttyEnabled: true
         resourceRequestCpu: "2"
         resourceRequestMemory: "4Gi"
         resourceLimitCpu: "2"
         resourceLimitMemory: "4Gi"
   ```

   Equal requests and limits stop two build pods from taking more memory than their node has.

2. Write a Docker `config.json` for the push registry. The `auth` value is `user:token` in
   base64:

   ```json
   {"auths": {"registry.example.com": {"auth": "<base64 of user:token>"}}}
   ```

3. Store the file as a projected `secretFile` credential in the agent namespace:

   ```bash
   kubectl -n tenant-payments create secret generic payments-registry --from-file=file=config.json
   kubectl -n tenant-payments label secret payments-registry varroa.dev/tenant-credential=true
   kubectl -n tenant-payments annotate secret payments-registry \
     varroa.dev/credential-id=registry-push varroa.dev/credential-kind=secretFile \
     varroa.dev/credential-filename=config.json
   ```

4. Run kaniko in the `kaniko` container. A step outside `container('kaniko')` runs in the
   `jnlp` container, which has no kaniko. The debug image has no `/bin/sh`, so name the busybox
   shell:

   ```groovy
   pipeline {
     agent { label 'payments-kaniko' }
     stages {
       stage('image') {
         steps {
           withCredentials([file(credentialsId: 'registry-push', variable: 'DOCKER_CFG')]) {
             container(name: 'kaniko', shell: '/busybox/sh') {
               sh '''#!/busybox/sh
                 mkdir -p /kaniko/.docker
                 cp "$DOCKER_CFG" /kaniko/.docker/config.json
                 /kaniko/executor --context "$WORKSPACE" --dockerfile Dockerfile \
                   --destination registry.example.com/payments/app:$BUILD_NUMBER
               '''
             }
           }
         }
       }
     }
   }
   ```

`withCredentials` writes the file in the workspace temporary directory. Every container of the
pod mounts the workspace, so the kaniko container can read the file. Add one `--destination` for
each tag. To keep layers in the registry between builds, add `--cache=true` and `--cache-repo`.

## Keep a dependency cache

A tool cache on an `emptyDir` volume is empty in each new agent pod, so each build downloads all of
its dependencies again. Public repositories limit the requests from one address. Maven Central
answers `429` and blocks the cluster's egress address for a period. Each repeat makes the block
longer. Until the block expires, each build that downloads a dependency fails.

Use one of these patterns to keep the cache:

| Pattern | Use it for | Limits |
| --- | --- | --- |
| A claim at the tool cache directory | Builds of one template that run one at a time | Node binding, one writer for Gradle and Maven, manual clean-up |
| A caching proxy in the agent namespace | Parallel builds, several active slots, several tools | One more service to operate |
| The `varroa.cache` step | Parallel builds with no extra service | The cache must be in the workspace. See [Build cache for pipelines](../config/build-cache.md). |

The agent ServiceAccount has no right on the Kubernetes API, so a user with write access to the agent
namespace creates the claim or the proxy. Give each tenant its own cache. With a shared cache, the builds of
one tenant can change the dependencies of another.

### Mount a claim at the cache directory

1. Create the claim in the agent namespace:

   ```yaml
   apiVersion: v1
   kind: PersistentVolumeClaim
   metadata:
     name: gradle-cache
     namespace: tenant-payments
   spec:
     accessModes: ["ReadWriteOnce"]
     resources:
       requests:
         storage: 20Gi
   ```

2. Mount the claim in a `podtemplate` item, and set the tool's cache directory on it:

   ```yaml
   # clouds.kubernetes.templates[]
   - name: gradle
     label: gradle
     instanceCap: 1
     idleMinutes: 0
     envVars:
       - envVar:
           key: GRADLE_USER_HOME
           value: /cache/gradle
     containers:
       - name: gradle
         image: gradle:8.14-jdk21
         command: sleep
         args: 99d
         ttyEnabled: true
     volumes:
       - persistentVolumeClaim:
           claimName: gradle-cache
           mountPath: /cache
           readOnly: false
   ```

Each `volumes` entry and each `envVars` entry applies to every container of the pod.

| Tool | Cache directory | Pods on one node can write at the same time |
| --- | --- | --- |
| Gradle | `GRADLE_USER_HOME`, default `~/.gradle` | No |
| Maven | `~/.m2/repository` | Not guaranteed. Run one pod at a time, or use a proxy |
| Go | `GOMODCACHE`, default `$GOPATH/pkg/mod` | Yes |
| npm | The `cache` setting, default `~/.npm` | Yes |

Mount each cache directory that the build fills. For example, Robolectric downloads its Android
jars to `~/.m2/repository`, also in a Gradle build.

Gradle shares a cache only between processes that can communicate, and processes in two pods
usually cannot. A claim has these limits:

- `instanceCap: 1` allows one pod of the template at a time in the tenant cloud. A tenant has one
  cloud on each cell. A tenant with more than one active slot can run one pod on each slot. Give
  such a tenant a proxy for Gradle and Maven.
- `idleMinutes: 0` deletes the pod when its build ends. With a higher value, a cell roll can leave
  an idle pod behind. That pod holds the volume until a mechanism in
  [Agent pod lifetime](#agent-pod-lifetime) deletes it.
- A `ReadWriteOnce` claim mounts on one node at a time. Local storage binds the claim to the node of
  its first pod, so each later pod runs on that node and stays `Pending` while the node is down or
  full. On storage that attaches to one node, a pod on another node waits until the volume detaches.
- A `ReadWriteOncePod` claim mounts in one pod only, and a second pod stays `Pending`. Only CSI
  storage supports this mode.
- The operator never deletes a claim, also at tenant teardown. Delete the claim to empty the cache.
- A `dynamicPVC` or `genericEphemeralVolume` volume ends with its pod, like an `emptyDir`.
- Do not use a `hostPathVolume`. A pod of any tenant on that node can mount the same path.

### Run a caching proxy

A repository manager in the agent namespace downloads each artifact once and serves it to every
build of the tenant, on any node and slot. Sonatype recommends a repository manager to stay under
the Maven Central limits. Examples are Reposilite for Maven, Verdaccio for npm, and Athens for Go.
Reposilite keeps a proxied artifact only when the mirror has its `store` option on. If the cluster
limits egress, let the proxy reach the public repositories and the agent pods reach the proxy.

Point each tool at the proxy. Mirror every public repository that the build uses, for example
Google's Maven repository for an Android build.

| Tool | Setting |
| --- | --- |
| Maven | A `<mirror>` entry in `settings.xml` |
| Gradle | A `maven` repository with the proxy URL, in `settings.gradle` or an init script |
| Go | The `GOPROXY` environment variable |
| npm | The `registry` setting, or the `npm_config_registry` environment variable |

Set an environment variable in the pod template:

```yaml
# clouds.kubernetes.templates[]
- name: golang
  label: golang
  envVars:
    - envVar:
        key: GOPROXY
        value: http://athens.tenant-payments.svc:3000
  containers:
    - name: golang
      image: golang:1.27-bookworm
      command: sleep
      args: 99d
      ttyEnabled: true
```

## Security

Varroa does not filter pod specs. A tenant's `yaml` or `volumes` can name a `hostPath`. Pod
Security Admission in the agent namespace is the cluster administrator's control. A tenant
variable value that a pod template uses goes into the cell's configuration. Do not put a secret
in a bundle variable. Use a projected credential.
