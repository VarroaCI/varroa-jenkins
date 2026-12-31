# Secrets in a pipeline

A pipeline reads values from the [secrets engine](../operations/secrets-engine.md) in two ways:

- **`credentialsId`:** [declare the credential](#declare-a-credential) one time. Scans, checkouts, libraries, and `withCredentials` then read the engine, and no Jenkinsfile changes.
- **`varroa.withSecrets`:** name the paths in the pipeline.

The build signs in to the engine as itself, and the engine decides each read. Varroa stores no value. Both ways work on a cell, with the secrets engine turned on.

## Use the step

```groovy
varroa.withSecrets(role: 'acme-app-main', secrets: [
    [path: 'kv/acme/app/deploy', field: 'token', env: 'DEPLOY_TOKEN'],
    [path: 'kv/acme/app/signing', field: 'key', env: 'SIGNING_KEY'],
]) {
    sh './deploy.sh'
}
```

| Key | Value |
|---|---|
| `role` | A role of the JWT auth method of the engine. Your administrator gives you the name. The activity feed shows it, so the step refuses a role that is equal to a value of the build. A role that already gave a value still works, until another role gives the same value. |
| `secrets` | A list with one entry or more. |
| `path` | The path of the secret. It starts with the mount. A mount of version 2 needs no `data` here. |
| `field` | The field of the secret. |
| `env` | The environment variable that gets the value in the block. |
| `engine` | The name of the engine. The default is `main`. |

All entries are one read, so the block gets all its values or does not start. The step returns nothing. Read the value in the block from its variable, and use single quotes in `sh '...'`. The shell then reads the variable, and Groovy never holds the value.

One step can name at most 32 different paths, 256 fields, and 64 KiB of names. A path counts one time for each of its fields. A larger step fails before it reads.

## Declare a credential

A declaration connects a credential id with a secret of the engine. It holds a reference and no value. It gives no right: the engine decides each read. Each role of the engine must thus have a [rule](../operations/secrets-engine.md#rules-of-the-engine) on `tenant`.

A Varroa administrator or a pipelines administrator of the tenant writes the declarations, in `spec.pipelines.secrets` of the `Tenant`. The tenant form has no field for them, and it keeps them on save. Use `PUT /api/v1/tenants/{name}`. A tenant can have 64 declarations.

### When a declaration takes effect

- A declaration takes effect in seconds, with no restart, also when the cell holds other changes.
- It wins over a Kubernetes Secret with the same id. A refused read never uses the Secret, so declare only an id that the engine can already serve.
- Only items in the folder of the tenant find it. Jenkins shows it on the credentials page of the folder, with no value.
- The [forge calls of Varroa](#forge-calls-of-varroa) read it too. An [agent task](#a-declaration-for-an-agent-task) reads only a declaration with `use: agentTask`.

A branch scan keeps a value for at most 60 seconds, so a changed value in the engine reaches it after this time.

While the engine is off, a write that changes the declarations gets `400`. The present declarations stay in the `Tenant`, nothing reads them, and a Kubernetes Secret with the same id works again.

### Move a credential to the engine

1. Store the value in the engine, and write a role with a [rule](../operations/secrets-engine.md#rules-of-the-engine) for the builds that need it. A scan and a commit status sign with the purpose `project`, and a poll with `job`. A library signs with `build`, or with `job` when Varroa cannot find its build. The role of a Git credential thus needs `"purpose": ["build", "job", "project"]`. When Varroa uses the credential for its own [forge calls](#forge-calls-of-varroa), the engine must permit the purpose `forge` too.
2. For a library or a scan, change a remote `git@host:path` to `ssh://git@host/path`. Write the host into [`allowedHosts`](#allowed-hosts).
3. Declare the credential with the id of the Kubernetes Secret.
4. Run a scan and a build. The [activity feed](../operations/observability.md#use-activity-history) shows `secret.read` with the id.
5. Delete the Kubernetes Secret after this event, and not before. A cell with an older image still needs it.

To go back before step 5, delete the declaration.

### Forge calls of Varroa

Varroa itself calls the forge, for example to open a pull request or to end the status of an interrupted build. These calls read a declaration when it has all of these:

- The kind `usernamePassword`, `secretText`, or `githubApp`.
- The `use` `pipeline`.
- The host of the repository in [`allowedHosts`](#allowed-hosts). For GitHub, this is `github.com`.

The role needs the purpose `forge`. Such a read has the claims `cluster` and `tenant`, and no `job` or `ref`, so a rule on one of them refuses it. To keep the forge token away from builds, use another id with a role of its own.

Varroa tries the declarations and the Secrets of the tenant in the order of their ids. After a refused read, it tries the next id, and never the Secret with the same id. This is also true when the feature is on and the cluster has no `SecretsEngine` object. When no credential remains, the answer gives the reason.

For a `githubApp`, Varroa gets an installation token for the one repository. The App needs write access to contents, pull requests, and commit statuses. An `apiUri` other than `https://api.github.com` is refused.

### A declaration for an agent task

An [agent task](../agents/agent-tasks.md#reach) can send a value of the engine to a host. The egress gateway adds it to the request, and the sandbox never holds it. In the `Tenant`, declare a `secretText` with `use: agentTask` and the host:

```yaml
- id: model-key
  kind: secretText
  use: agentTask
  allowedHosts: [api.example.com]
  from: {role: acme-tasks, path: kv/acme/tasks/model, fields: {secret: key}}
```

In the `AgentTask`, name the id:

```yaml
reach:
  - host: api.example.com
    env: MODEL_KEY
    credential: {engineCredential: model-key}
```

The role needs a rule on the purpose `agent_task` and on `tenant`. The claim `task` is the name of the task, and `fork` is `"true"` for a run of a fork. Such a read has no `job` and no `ref`.

A wildcard host cannot use a declaration. A new value has effect in at most five minutes. The task sees only that its call failed. The activity feed gives the reason, and `ReachResolved` shows a missing declaration. `InvalidReference` also means that a header cannot hold the value: select a field with one line of text.

### A cell with an older image

The plugin of the cell reads the declarations. The `Tenant` shows this warning when the plugin is too old:

```text
The plugin of this cell cannot read the secrets engine. These declarations have no effect here: registry. Use a newer image for the cell.
```

The cell continues to use the Kubernetes Secret. With an older mite and a new plugin, the warning also shows, but the declarations can take effect. Remove the pin of the image from the class, the controller, or its `resourceOverlay`, and let the cell restart.

After a restart, Varroa waits until the plugin proves its version. A change of the cell can thus wait for about one minute, also after a restart of the mite alone. After two minutes, the cell shows [`CellPluginUnknown`](../operations/troubleshooting.md).

### Details of the kinds

- `sshPrivateKey` needs the Jenkins plugin `ssh-credentials`, and `githubApp` needs `github-branch-source`. Without the plugin, Jenkins does not find the id, and the Jenkins log names the plugin.
- A `githubApp` reads the key from the engine, and GitHub gives an installation token. The token ends after one hour, so do not hold a block open longer. Its host is the host of the API, `api.github.com`.
- A build of a `freeStyle` job has no claim `ref`, `ref_type`, `fork`, or `repository`, also with a Git checkout. A role with a rule on one of them refuses it.
- One lookup reads the engine one time. A build that uses an id in three steps makes three reads.

### One example for each kind

```yaml
spec:
  pipelines:
    secrets:
      credentials:
        - id: registry
          kind: usernamePassword
          username: deploy          # or from.fields.username
          from:
            role: acme-app-main
            path: kv/acme/app/registry
            fields: {password: token}
        - id: chat-token
          kind: secretText
          from:
            role: acme-app-main
            path: kv/acme/app/chat
            fields: {secret: token}
        - id: git-ssh
          kind: sshPrivateKey
          username: git
          allowedHosts: [git.example.org]
          from:
            role: acme-git
            path: kv/acme/git
            fields: {privateKey: key, passphrase: phrase}
        - id: kubeconfig
          kind: secretFile
          filename: config.yaml
          from:
            role: acme-app-main
            path: kv/acme/app/cluster
            fields: {file: kubeconfig}
        - id: signing
          kind: certificate
          encoding: base64
          from:
            role: acme-app-main
            path: kv/acme/app/signing
            fields: {keystore: p12, password: phrase}
        - id: forge-app
          kind: githubApp
          allowedHosts: [github.com, api.github.com]
          from:
            role: acme-git
            path: kv/acme/forge-app
            fields: {appID: id, privateKey: key, owner: owner}
```

| Key | Value |
|---|---|
| `id` | The `credentialsId`. It has at most 128 letters, digits, `.`, `_`, and `-`. |
| `kind` | The kind of the credential. It decides the keys of `from.fields`. |
| `from.engine` | The name of the engine. The default is `main`. |
| `from.role`, `from.path` | The role and the path, as in the step. A path has no empty segment, no `.` or `..` segment, and none of `?`, `#`, and `%`. Varroa does not compare the path with the mounts when you save it. A mount name alone, such as `kv`, or a mount that Varroa has no setting for gives `InvalidReference` at each read. |
| `from.fields` | A field of the credential, then the field of the secret that holds it. |
| `username` | A literal username. `usernamePassword` and `sshPrivateKey` need this key or `from.fields.username`, and not both. |
| `encoding` | `text` or `base64`. With `base64`, the main field holds Base64 text: the password, the secret text, the private key, the file, or the keystore. A `certificate` needs `base64`. |
| `filename` | The file name of a `secretFile`. The default is the id. |
| `description` | The text that Jenkins shows. |
| `use` | `pipeline`, the default, or `agentTask`. No build gets an `agentTask` declaration. |
| `allowedHosts` | The hosts that can get the credential. |

`passphrase`, the `password` of a certificate, and `owner` and `apiUri` of a `githubApp` are optional.

### Allowed hosts

`allowedHosts` stops a script that sends a credential to its own host. Write each host in lower case, with no port and no wildcard. A tenant can name 16 hosts for each declaration.

| Use of the credential | Rule |
|---|---|
| `withCredentials` | No check, because it names no host. |
| `checkout` in a running build | With a list, the host must be in it. |
| A library, a branch scan, a Jenkinsfile, a commit status, a poll, or an agent task | The list is necessary, and the host must be in it. |

A remote such as `git@git.example.org:acme/lib.git` names no host for this check. Write `ssh://git@git.example.org/acme/lib.git`.

## When a read fails

The build log gives one line, for example:

```text
The role acme-app-main got no secret. The engine refuses the role for this build. The rule on ref does not match. (LoginRefused)
```

A read through `credentialsId` names the credential in place of the role. A read of a scan gives its line in the scan log.

| Reason | Text | What to do |
|---|---|---|
| `LoginRefused` | The engine refuses the role for this build. | Compare the named claim with the [rules of the engine](../operations/secrets-engine.md#rules-of-the-engine). |
| `ReadRefused` | The engine refuses the path for this role. | Ask for the path in the policy of the role. |
| `NotFound` | The engine holds no secret at this path. | Correct the path. |
| `FieldMissing` | The secret has no field with this name. | Correct the field. |
| `InvalidReference` | The engine or the path is not in the configuration. | Correct the path or the engine name. The text also says when the engine is off for this controller. |
| `HostRefused` | The credential is not for this host. | Add the host to [`allowedHosts`](#allowed-hosts), or use an `ssh://` remote. |
| `TooLarge` | The secret is larger than 64 KiB. | Divide the secret. |
| `LeaseUnsupported` | The secret has a lease. | Use a stored value. |
| `EngineLocked` | The secrets engine is locked. | Ask an administrator to unlock it. |
| `EngineUnreachable` | The secrets engine does not answer. | Try again. Then tell an administrator. |
| `IdentityUnavailable` | Varroa cannot sign the identity now, or the mite does not answer. | Try again. Then tell an administrator. |
| `IdentityRefused` | Varroa refuses the identity. | Start a new build. |

A new block fails at once, also when the engine is locked. It does not wait.

The identity of a build names the repository and the branch from the start of the build. A later change of the job does not change it. When the job changes while Jenkins loads the script, the build gets `IdentityRefused`.

## Replays and restarts

A replay with an edited script, and a build that you restart from a stage in the Jenkins page, both sign with the purpose `replay` and get no secret. The engine refuses the role with the reason `LoginRefused`. Only a rule of the engine that permits `replay` changes this. Start a new build to use the secrets.

## A Jenkins restart in the block

When Jenkins restarts while a block is open, the build resumes and reads the engine again. The block then has the present values. A value that changed in the engine is therefore new after the restart.

While the engine is locked or does not answer, the resumed build waits and tries again. The build log gives the reason. You can stop the build in this time. A refusal, such as `ReadRefused`, ends the build.

A restart during the read itself fails the step.

## The mask in the log

| Value | `withCredentials` | `varroa.withSecrets` |
|---|---|---|
| One line, 3 characters or more | Masked, also in Base64 and in shell quotes | The same |
| Several lines | Not masked | The whole value, and each line of 8 characters or more |
| 3 to 7 characters | Masked in each word that holds it | The same |
| 1 or 2 characters | Not masked | Not masked |

For a value of several lines, such as a private key, use `varroa.withSecrets`.

A value with fewer than 8 characters gives one line in the build log: "The value of `PIN` is short. Varroa cannot protect it well." Use a longer secret.

## A copy that stops the stored state

Varroa stores the state of a running build outside its cell, so another cell can [continue the build](../operations/pipeline-mesh.md). The state holds a reference in place of each value.

A script can put a value into its own state, for example with `def t = env.DEPLOY_TOKEN`, or in the build description. Varroa searches each file for the values before it stores the file. When it finds one, it stores nothing, and it deletes the state that it stored before. The build log says:

```text
Varroa does not store the state of this build. The build ends with its cell.
```

The build continues. When its cell stops, the build ends as `INTERRUPTED`, and it has no restart from a stage in Varroa.

The same line appears after a Jenkins restart or a move of a build that read a secret. A build that read a secret can thus move to another cell at most one time.

The search has two limits:

- It ignores a value with fewer than 8 characters.
- It does not find a copy that the script encoded, cut, or changed.

In these two cases, the stored state can hold the copy. Use the variable only in `sh '...'`, and Groovy makes no copy.

## What the script writes itself

Varroa stores what a script gives it. Do not put a value into one of these places:

| Place | Example |
|---|---|
| An archive | `archiveArtifacts` with a file that holds the value |
| A stash | `stash` of a workspace with such a file |
| A build cache | `varroa.cache` with a path that holds it |
| A test report | `junit` with the value in the output of a test |
| A parameter | `build` or `varroa.build` with the value in `params` |
| The log, in another form | `echo` of a reversed or cut value |

## See the state on the dashboard

The tab **Secrets** of the tenant page lists each declaration, its last use, and its last refusal. The tab of a job page shows the uses of that job and of the jobs below it. A link opens the build while Varroa keeps its record.

The problems come first:

| Mark | Meaning |
|---|---|
| Refused | The newest read failed. The text gives the cause. The mark goes away at the next good read. |
| Reference not valid | The engine settings do not accept the reference, also before the first build. The mark shows only while the engine is ready. Correct the engine name, the role, or the path. |
| Engine locked, Engine not ready, or No answer | Tell an administrator. |

**No use on record** means that the activity feed holds no read that you may see. The tab shows no role and no path. It lists no role that a `varroa.withSecrets` block names, because such a role has no declaration.

## Who read a secret

The activity feed shows `secret.read` and `secret.refused` with the name of the role or the id of the credential, the job, and the build. One build gives one event for each role and result, also in a loop, and at most 128 events while the mite holds its count. A restart of the mite, or thousands of events of other builds, can remove the count. The build can then give 128 more events. A read for a forge call names no job and no build. A read for an agent task names the task. The feed holds no path and no value. The audit log of the engine is the complete record.
