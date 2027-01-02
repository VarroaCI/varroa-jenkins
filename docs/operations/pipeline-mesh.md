# Pipeline Mesh

A cell backs its Jenkins home with ephemeral storage, so a cell that dies takes every running
Pipeline build with it. The mesh replicates each build's state files off the cell, and the next cell
continues the build.

The mesh needs the [build record store](build-records.md) and the [cell loss](cell-loss.md) signal.
It resumes a Pipeline build only.

## What survives, and what repeats

The plugin pushes the build's state files every two seconds while it moves. A long step gets one
push every 30 seconds. A resumed build starts again from its last push, so **the work since then
repeats**. The resumed build replicates from its own process, so a second loss repeats only the work
since the resume.

A planned stop of a cell pauses each Pipeline and waits for its last push, so no finished step
repeats. A failed push does not hold the pod, and the build then resumes from the push before it.

A step that is not safe to repeat should hold a fleet lock, whose token survives the resume:

```groovy
varroa.lock(name: 'deploy-production') {
  sh './deploy.sh'
}
```

## The durability requirement

Jenkins writes a build's flow program at a frequency its durability setting decides. A lower setting
writes only at a checkpoint, so a copy can be stale by whole stages. Varroa therefore sets
`MAX_SURVIVABILITY` in every cell, and the plugin pushes nothing below that level. A job with its own
durability property has no mesh.

## The two windows

Each wait is a constant. The **arm window** is 15 minutes from the time when Varroa arms the lost
run, and bounds the wait for a replacement cell. Varroa arms the run when the confirmed loss of its
pod is 30 seconds old, by default. The **resume deadline** is 6 minutes from the dispatch, and bounds the resume.
Past either window the run reads `INTERRUPTED` with the reason `resume-timeout`.

A cell that gets no new pod, such as a [stopped cell](cells.md#stop-a-cell), can lose its
slot only after twice the pool's `unreadyGracePeriod`, 10 minutes by default. That clock starts when
the cell stops being ready. The arm window starts later, when Varroa arms the run. A long grace, or a pool with no ready cell, can use up the arm window.

**The arm window delays the mark.** Without the mesh, a lost run is marked 30 seconds after the
confirmation. With the mesh it waits up to 15 minutes. That wait has two costs: the pipelines page
shows a run whose cell is gone, and the run's fleet lock stays held.

**A failed resume is tried again on a new pod.** A pod that cannot fetch the files, or that rolls
first, reports it. Varroa sends the resume again inside the same arm window, never to a pod
that already failed. Once a pod loads the build no other may take it.

**A failed resume on the only home pod ends the arm.** The job's home slot holds one pod. When that
pod fails the resume, the arm holds no candidate, so it ends at once. The run then reads
`INTERRUPTED` with the reason `resume-failed` about one minute later. A pod that rolls after that
point does not adopt the run. A resume that the home pod refuses ends the arm; a later roll does not resume the run. The build is gone from that pod, and a new pod starts with the same empty state.

## The size bound

A run's replicated state stays at or below 64 MiB. Over that bound Varroa deletes it, and the run
takes the ordinary path. A gateway restart lets one run overshoot, because that counter lives in
memory. The next push reclaims it.

**An active resume holds that delete.** Varroa keeps the state until the target reports or its
deadline passes.

**A run's state is deleted when the run ends.** An hourly round removes the state of any run
terminal for more than an hour, so a stopped recorder leaves nothing.

## A build that read a secret

Varroa stores no value of the [secrets engine](secrets-engine.md). When a script copies a value into the state of its build, Varroa deletes the stored state and stores nothing more. It does the same when Jenkins loads a running build that read a secret, after a restart or a move. The build continues, and it ends when its cell stops. Thus such a build moves at most one time. See [Secrets in a pipeline](../config/pipeline-secrets.md#a-copy-that-stops-the-stored-state).

## The stored copy

Varroa stores each state file under its own push: the Jenkins process and its push count. A resume
reads the push the recorder recorded. A late push cannot overwrite a newer one, whichever gateway
pod writes it. After a resume, only the new cell changes the stored copy.

The plugin keeps each file until the gateway stores it and records it. A failed record holds the file, and the plugin sends it again.

When the gateway cannot find the tenant of a run, it answers busy with the reason `tenant-unresolved`, and the plugin sends the file again after the pause. After 60 seconds it refuses the run as `foreign-run`. A mite reconnect to the same gateway replica keeps that replica's clock while the clock is retained. Gateway replicas do not share clocks, so another replica may start a new clock. The run then stops replicating its state, and a later resume takes the ordinary path. The same rule applies to the restart copy.
