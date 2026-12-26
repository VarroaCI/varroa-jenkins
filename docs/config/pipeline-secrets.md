# Secrets in a pipeline

`varroa.withSecrets` reads values from the [secrets engine](../operations/secrets-engine.md) for one block of a pipeline. The build signs in to the engine as itself, and the engine decides each read. Varroa stores no value.

The step works on a cell, with the secrets engine turned on.

`credentialsId` does not read the engine yet. `withCredentials`, `checkout`, and each other step that takes a `credentialsId` continue to use Kubernetes Secrets.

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

## When a read fails

The build log gives one line, for example:

```text
The role acme-app-main got no secret. The engine refuses the role for this build. The rule on ref does not match. (LoginRefused)
```

| Reason | Text | What to do |
|---|---|---|
| `LoginRefused` | The engine refuses the role for this build. | Compare the named claim with the [rules of the engine](../operations/secrets-engine.md#rules-of-the-engine). |
| `ReadRefused` | The engine refuses the path for this role. | Ask for the path in the policy of the role. |
| `NotFound` | The engine holds no secret at this path. | Correct the path. |
| `FieldMissing` | The secret has no field with this name. | Correct the field. |
| `InvalidReference` | The engine or the path is not in the configuration. | Correct the path or the engine name. The text also says when the engine is off for this controller. |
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

## Who read a secret

The activity feed shows `secret.read` and `secret.refused` with the name of the role, the job, and the build. One build gives one event for each role and result, also in a loop, and at most 128 events while the mite holds its count. A restart of the mite, or thousands of events of other builds, can remove the count. The build can then give 128 more events. The feed holds no path and no value. The audit log of the engine is the complete record.
