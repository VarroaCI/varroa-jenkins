# The pull request of an agent task

With `spec.outputs.pullRequest`, the commits of a run can become one draft pull
request. The command commits its work in `/workspace` and ends with the exit code 0.
A run opens at most one pull request. Without a new commit, it opens none.

**A run for a fork opens no pull request.** Its commits start at the head of the
fork. A branch with them would put the commits of the fork into the repository, and
CI trusts the branches of a repository. The run completes, and its transcript says
that a run for a fork opens no pull request.

## The steps

1. The shim sends the commits as one git bundle to Varroa.
2. The operator checks the bundle. It runs no code of the bundle.
3. A person approves the pull request, or the grant approves it.
4. The operator pushes the branch and opens the draft.

| Item | Value |
|---|---|
| Branch | `varroa/<task>/<last 12 characters of the run id>` |
| Base | `outputs.pullRequest.base`, or the default branch of the repository |
| Title and body | `title` and `body` of the [result file](agent-task-images.md#what-varroa-reads). The default title names the task and the run. |

A branch whose name starts with `varroa/` is a branch of a task. A person who makes
such a branch gets the same rule: a failed build of it starts no task that opens a
pull request. See [from a platform event](agent-tasks.md#from-a-platform-event).

The operator creates the branch and never moves or deletes one. It pushes no tag.
The credential is the Tenant credential for the forge host. It must be able to push.

## The rules for a bundle

The size of a bundle is at most `agentTasks.maxBundleBytes`, 32 MiB by default
and 64 MiB at most. Varroa does not store a larger bundle. The run then ends as
`completed` without a pull request, and the transcript names the HTTP status 413.

The run fails with `bundle_refused` when the bundle breaks one of these rules:

| Rule | Value |
|---|---|
| Commits | At most 100 |
| Changed files | At most 500 |
| History | One branch. Each commit descends from the commit at the start of the run. A merge of a commit that does not descend from it breaks the rule. |
| Work of `git` | `git` can check the bundle with 128 MiB of memory, files of 256 MiB, and 25 seconds. |

Other faults have their own [error code](agent-task-runs.md#how-a-run-ends):

- `forge_failed`: the forge did not answer, no credential of the Tenant works, or
  the repository is too large. One commit of the repository must fit in a pack of
  512 MiB.
- `finish_failed`: Varroa has a fault. The operator log gives the cause.

Varroa tries again for 15 minutes when a later try can succeed.

## The approval

The approval shows the commits, the changed files, the number of changed lines,
the title, and the body. The file list is the end result of the commits. A file that
the run adds and then removes is in the history and not in the list.

The approval lists the commits of the run. The draft pull request shows everything
that the branch holds against its target. A run that starts at another
`workspace.ref` or at the head of a pull request thus also shows the commits of that
ref.

You need write on the Tenant to approve it. Approve or deny it with `POST /api/v1/assistant/approvals/{id}/approve` and
`.../deny`.

When the forge refuses the push, the approval stays open. The answer gives only the
class of the fault, and the operator log gives the cause. Correct it and approve
again. A repeated approval finds the open pull request and opens no second one. When
a person closed or merged the first one, a repeated approval can open another. An answer
503 means that Varroa cannot check your access or store the decision now. Try again.

A [grant](agent-tasks.md#grant-unattended-writes) of `pull_request` opens the draft
with no approval. When that push fails, the run waits for a person.

A cancel stops each push that did not start. A push in progress goes on, and its
pull request can open. The policy `Replace` cancels a run in the same way.

### Approve in the dashboard

1. Open the tab **Approvals** of the task page.
2. Read the repository, the branches, the commits, and the changed files.
3. Select **Approve** or **Deny**. The push can take more than one minute.

The page shows a refusal next to the approval. While another person approves the
run, it tells you so. The tab reads the newest 1000 runs of the task.

## The result

An open pull request adds the event `agent_task.pull_request_opened`. The run list
shows its address in `pullRequestUrl`.

When the answer of the forge is lost, the draft can be open while the approval
waits. If you then deny the approval, or if it expires, the draft stays open. Close
it on the forge.

A forge that has no draft pull requests for the repository refuses the request.
The forge needs a TLS certificate from a public CA.
