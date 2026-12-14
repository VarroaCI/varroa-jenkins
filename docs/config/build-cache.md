# Build Cache for Pipelines

A cell agent pod starts with an empty disk, so each build downloads its dependencies again.
`varroa.cache` keeps a dependency cache between builds. The cache is an archived artifact of a
run, so it needs no service, no volume claim, and no proxy. The step starts no process, so the
build container needs no `tar` program and no shell.

## Use the cache

Call `varroa.cache` in a `node` block, after `checkout`. A checkout can clean the workspace,
and a clean deletes a restored path. Tell the tool to keep its cache in the workspace. The
step restores the paths before the body and saves them after a body that completes.

```groovy
node('acme-gradle') {
    checkout scm
    container('gradle') {
        withEnv(["GRADLE_USER_HOME=${env.WORKSPACE}/.gradle"]) {
            def lock = varroa.hashFiles('**/*.gradle.kts', 'gradle/libs.versions.toml')
            varroa.cache(name: 'gradle', key: "gradle-${lock}",
                    paths: ['.gradle/caches', '.gradle/wrapper']) {
                sh './gradlew build'
            }
        }
    }
}
```

The body gets a map with `hit`, `key`, and `source`. `source` is `own`, `target`, `fallback`, or
`null`. The call returns the value of the body.

```groovy
withEnv(["npm_config_cache=${env.WORKSPACE}/.npm"]) {
    varroa.cache(name: 'npm', key: "npm-${varroa.hashFiles('package-lock.json')}",
            paths: ['.npm'], fallbackBranches: ['main']) { c ->
        echo "npm cache hit: ${c.hit}, source: ${c.source}"
        sh 'npm ci'
    }
}
```

```groovy
withEnv(["GOMODCACHE=${env.WORKSPACE}/.cache/go-mod",
         "GOCACHE=${env.WORKSPACE}/.cache/go-build"]) {
    varroa.cache(name: 'go', key: "go-${varroa.hashFiles('go.sum')}",
            paths: ['.cache/go-mod', '.cache/go-build'], compression: 'gzip') {
        sh 'go build ./...'
    }
}
```

## Move the tool cache into the workspace

A cache path is relative to the current directory. The current directory must be in the
workspace of the `node` or `ws` block, and not in an `@tmp` directory. The agent process
packs and extracts the files. A container of the pod sees the files only through the workspace
volume, which a Kubernetes agent pod gives each container.

| Tool | Setting | Cache paths |
|---|---|---|
| Gradle | `GRADLE_USER_HOME=$WORKSPACE/.gradle` | `.gradle/caches`, `.gradle/wrapper` |
| npm | `npm_config_cache=$WORKSPACE/.npm` | `.npm` |
| Go | `GOMODCACHE=$WORKSPACE/.cache/go-mod`, `GOCACHE=$WORKSPACE/.cache/go-build` | `.cache/go-mod`, `.cache/go-build` |
| Maven | `-Dmaven.repo.local=$WORKSPACE/.m2/repository` | `.m2/repository` |
| pip | `PIP_CACHE_DIR=$WORKSPACE/.cache/pip` | `.cache/pip` |

## Parameters

| Parameter | Required | Default | Rule |
|---|---|---|---|
| `name` | yes | none | `^[A-Za-z0-9][A-Za-z0-9._-]{0,62}$`. Use each name one time in a run. |
| `key` | yes | none | 1 to 512 characters, no control character. The lookup uses the exact key. |
| `paths` | yes | none | 1 to 20 paths, relative to the current directory. A path has no leading `/`, no `~` first segment, no `.` or `..` segment, no control character, and no backslash. A path is not `.`. |
| `fallbackBranches` | no | empty | 0 to 5 branch names. The lookup reads them after the own job and the change target. |
| `compression` | no | `none` | `none` or `gzip`. `gzip` uses more CPU of the agent container. |
| `maxSizeMb` | no | `4096` | 1 to 65536. A larger tarball is not saved. |

The step refuses an unknown parameter, a value of the wrong type, and a value with a wrong form.
The refusal fails the step before the body. A call from a directory outside the workspace fails
the same way.

`varroa.hashFiles(globs...)` takes 1 to 20 Ant patterns, relative to the current directory. It
returns one SHA-256 of the paths and the contents of the matched files, as 64 hex characters. The
match is case sensitive. It does not go through a symbolic link, and it leaves out each `@tmp`
directory. No match returns the SHA-256 of empty input. More than 20000 files, a read error,
and an argument error fail the step.

## Lookup order

The lookup reads the last successful run of each candidate job, in this order. It stops at the
first hit.

1. The own job.
2. The target branch job, when the build is a change request.
3. Each `fallbackBranches` entry, in the order of the list.

A branch name selects a sibling job of the own job. The name `release/1.2` selects the branch job
of that branch. For a job with no branch, the name is the job name. A name with no job is ignored.

A candidate wins only when its cache has the same key, the same path list, and the same
compression as the call. The restore always writes to the paths of the call.

## What a run saves

| Restore result | Save after a body that completes |
|---|---|
| A miss | A new tarball, then a pointer to it |
| A hit from the own job | The pointer of the hit again |
| A hit from another job | Nothing |
| A partial restore, or the cache is off | Nothing |

A body that fails saves nothing, and its error stays the same. The run holds the cache as
artifacts below `.varroa-cache/`, so the artifact list of the run shows them.

## Trust

A run writes only its own artifacts. A change request build therefore cannot change the cache of
its target branch. A pointer names the run that holds the tarball. The restore asks the recorder
for that run and uses the tarball only when the run belongs to the candidate job. Each copy goes
through the same grant check as `handle.copyArtifact`. The lookup reads no run of an earlier
`Tenant` object with the same name.

The restore writes only below the current directory. It writes no file through a symbolic link.
It accepts only directories, regular files, and symbolic links. It keeps a symbolic link as it is
and does not check its target.

## Log lines

Each line starts with `varroa.cache[<name>]:`. The key is never in the log. Jenkins stores the
arguments of each step with the run, so do not put a secret into the key.

| Line | Meaning |
|---|---|
| `hit from <source> job <job> build #<n> (<size> MiB, <seconds> s)` | The restore used this tarball. |
| `miss` | No candidate holds a cache for the call. |
| `saved (<size> MiB, <seconds> s)` | The run archived a new tarball and its pointer. |
| `kept` | The run archived the pointer of an own hit. |
| `not saved: <reason>` | The save stopped. The build result does not change. |
| `off: <reason>` | The lookup is not available. The body runs, and the run saves nothing. |
| `skipped <source> job <job>: <reason>` | A check refused a candidate. The lookup goes on. |
| `restore failed, the paths can hold a partial restore; nothing will be saved` | The extract failed. |

## Faults

A cache fault does not fail the build. The body runs with `hit: false`. Only an argument error, a
call from outside the workspace, and an abort stop the build.

A Jenkins restart while the restore or the save runs ends that step with an error. `checkout`
and `archiveArtifacts` end the same way. The error fails the build unless the pipeline handles it.
Retry the block to continue:

```groovy
retry(count: 2, conditions: [nonresumable()]) {
    varroa.cache(name: 'npm', key: npmKey, paths: ['.npm']) {
        sh 'npm ci'
    }
}
```

## Retention

Two windows delete cache data. The store-wide `recordStore.retention.artifacts` window deletes the
tarball blob and keeps the run. A tenant or job window in `spec.pipelines.retention` deletes the
run with its artifacts. See [Build records](../operations/build-records.md) and
[Tenant and job retention windows](../operations/multi-tenancy.md#tenant-and-job-retention-windows).
After a delete, the lookup skips the candidate, and the next save makes a new tarball.

## Limits

- A cache path is in the workspace. A tool that cannot move its cache there gets no cache.
- The agent user must read each cache path. Each restored file belongs to the agent user.
- A restore keeps the content, the permission bits, and the modification time of each file, and
  each symbolic link. It keeps no owner, no directory mode, and no directory time. A hard link
  becomes a second file.
- A directory whose name ends with `@tmp`, in any letter case, is never in a cache.
- A job that stays red with a new key finds no cache in its own job until one run succeeds.
- A successful run that does not call the cache for a name archives no pointer. The next run then
  finds no cache in its own job.
- A second save with one name in one run keeps the last pointer. The other tarball stays until
  retention deletes it, and so does the tarball of a run that fails after its save.
- The largest tested tarball is 3 GiB. A restore needs free disk for the tarball and its files.
- The step does not limit the size of a `gzip` cache after decompression. The storage of the agent
  pod is the bound. Give the agent pod an ephemeral-storage limit, as for each build that writes
  much data.
- Do not change a cache path from a parallel branch while the cache step runs. The step does not
  defend against a change of the files during its work.
