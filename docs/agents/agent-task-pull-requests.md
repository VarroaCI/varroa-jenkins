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
3. For a change, a person approves the pull request, or the grant approves it. A clean
   update needs neither.
4. The operator pushes the branch and opens the draft.

| Item | Value |
|---|---|
| Branch | `varroa/<task>/<last 12 characters of the run id>` |
| Base | `outputs.pullRequest.base`, or the default branch of the repository |
| Title and body | `title` and `body` of the [result file](agent-task-images.md#what-varroa-reads). The default title names the task and the run. |

A branch whose name starts with `varroa/` is a branch of a task. A person who makes
such a branch gets the same rule: a failed build of it starts no task that opens a
pull request. A task with automatic follow-ups is the exception. It continues its own
pull request. See [from a platform event](agent-tasks.md#from-a-platform-event) and
[automatic follow-ups](#automatic-follow-ups).

The operator creates the branch and never moves or deletes one. It pushes no tag.
The credential is the first Tenant credential for the forge host whose token can push.
The token must also be able to write pull requests. See
[Workspace credential](agent-tasks.md#workspace-credential).

## Ask for changes

A person can ask a task for changes of a pull request that the task opened. The run
starts at the head of the pull request. Its commits go to the same branch after an
approval.

In the dashboard, open the run of the pull request. The card **Pull request #N** lists
its runs. Select **Ask for changes**, type the request, and select **Ask**. The buttons
are off when the task is disabled or not accepted, when it opens no pull request, or when
a run works on the pull request. A text under the buttons names the reason.

There are two ways to ask.

- A comment on the pull request. The first line is `/varroa <task>`. The text below
  it is the prompt of the run. The task needs a `forge` trigger for
  `issue_comment.created` on the repository of its workspace.

  ```text
  /varroa fix-tests
  Fix the failing unit tests. Keep the public API.
  ```

- The run route, or `varroactl agent-tasks run` with `--pull-request`, or the MCP tool
  `run_agent_task` with `pullRequest`. The task needs no trigger.

  ```sh
  varroactl agent-tasks run acme review --pull-request 58
  ```

Each push of a change waits for an approval. A present grant `pull_request` removes the
approval, also for a change that a person asks for. A clean update is not a change. See
[update from the target branch](#update-from-the-target-branch). Varroa never forces a
push, never merges the pull request, and never pushes to another branch.
The title and the text of the pull request do not change.

Who can ask: a person with write permission on the repository, and a user with write
on the Tenant. A bot login with write permission counts as a person.

The right to push belongs to the credential of the Tenant. It can push to each branch
where the forge permits it. Varroa limits each push to the recorded branch. To protect
another branch, add a branch rule in the forge.

A request or a comment ends in one of these refusals.

| Refusal | Cause |
|---|---|
| `not_own_pull_request` | Varroa holds no record of the pull request for this task. The pull request is from a fork, another repository, or the branch of another task. |
| `pull_request_closed` | The pull request is closed or merged. |
| `pull_request_busy` | A run works on the pull request, or a run waits for an approval on it. |

The route answers `409` when a run works on the pull request, and it names the run. It
answers `422` when the number is not 1 or more, when the run is a probe, when an update names no number, or when Varroa
holds no record of the pull request. It answers `409` when the task has no pull request
output.

For a change, Varroa refuses a push that no repeat can change. It then decides the approval
and ends the run as `failed` with the code.

| Code | Cause | Next step |
|---|---|---|
| `branch_moved` | Another person pushed to the branch. | Ask for the changes again. |
| `base_changed` | The pull request has another target branch. | Ask for the changes again. |
| `branch_gone` | The branch is gone. | Start a new run of the task. |
| `pull_request_closed` | The pull request is closed or merged. | None. |

When another person changed the branch first, the commits of the run stay in its
transcript. A person asks again to retry.

## Update from the target branch

A person can merge the present target branch into a pull request that the task opened.
In the dashboard, select **Update from `<base>`** on the card of the pull request. Confirm
the merge. A clean update needs no approval.

Three doors start an update.

- A comment on the pull request. The first line is `/varroa <task> update`.

  ```text
  /varroa fix-tests update
  ```

- The run route, with `update` set to `true` and `pullRequest` set to the number.

  ```json
  {"pullRequest": 58, "update": true}
  ```

- `varroactl agent-tasks run acme review --pull-request 58 --update`, or the MCP tool
  `run_agent_task` with `update`.

The same people can ask as for changes. An update without `pullRequest` answers `422`.

A clean merge needs no approval, no grant, no sandbox, and no model. Varroa makes the
merge commit from two commits of the forge. The request of the person is the approval.
The commit has no signature. A forge rule that requires signed commits refuses it.

A conflict starts the agent in the same run. The agent resolves the conflict in its
sandbox. Its commits need the approval, or the grant `pull_request`, as for each other
change of an agent.

The merge follows the `.gitattributes` of the branch. A file with the merge driver
`-merge` that both sides changed is a conflict. Two merge bases are a conflict too.

Each update ends in one of these results.

| Result | Run state | Meaning |
|---|---|---|
| Merge commit pushed | `completed` | The branch has the merge commit, and the record holds its head. Varroa publishes `agent_task.pull_request_updated`. |
| Up to date | `completed` | The branch already holds the target branch. Varroa pushes nothing. |
| Conflict | continues | The sandbox starts in the same run. |
| `branch_moved`, `base_changed`, `branch_gone`, `pull_request_closed` | `failed` | The same code as for a change. |
| `no_matching_credential`, `forge_unsupported`, `not_found`, `repository_too_large`, `forge_write_denied` | `failed` with `forge_failed` | The message names the forge code. |
| `bundle_gone`, `fork_run`, `invalid_request`, `repo_url_invalid` | `failed` with `finish_failed` | The message names the code. |
| `tenant_changed` | `cancelled` | The Tenant object changed. |
| No answer | `failed` with `forge_failed` | Varroa could not confirm the update in 10 minutes. Look at the pull request. |

A busy pull request, or a forge that does not answer, is repeated. The run keeps running
until an answer comes, or until the 10 minute limit ends it.

## Automatic follow-ups

Automatic follow-ups start a run for an open pull request with no person. They are
off by default. Add the block `followUps` to `outputs.pullRequest` to turn them on:

```yaml
outputs:
  pullRequest:
    followUps:
      causes: [build_failed]
```

Without the block, only a person starts a follow-up. To use more than one automatic cause,
list each one: `causes: [build_failed, changes_requested, conflict]`.

### The cause build_failed

A build that fails or ends unstable starts a round. An aborted build starts no round.
The build must run at the last commit that Varroa pushed to the pull request. The job can
be a branch job, a change request job, or a plain job.

### The cause changes_requested

A review that requests changes starts a round. A review that only comments, and an
approval, start no run. The reviewer needs write permission on the repository. Varroa
checks the permission when the run starts.

The text of the review and its line comments are data for the program. They are not an
instruction of Varroa. Varroa sends at most 50 line comments, and the text and the
comments hold at most 16 KiB together. The task file holds the review as `followUp.review`,
without the replies in a thread.

### The cause conflict

A push to the target branch starts a round for each open pull request of the task that
git cannot merge with the new target head. A clean merge starts no run and changes no
branch, so the pull request can stay behind its target.

The check runs when the push arrives. It pushes nothing. The run has the cause `conflict`,
and its workspace holds the target branch as `varroa-target`. Run `git merge varroa-target`
to see the conflict. The approval then marks each file in conflict.

The forge must send the push event to Varroa. See [the webhook page](../operations/webhooks.md).
A push of Varroa to the branch of the pull request starts no check.

### The cause pipeline

This cause has no effect until the pipeline step exists. A build of the branch of the pull
request can then start a round. The task also needs a trigger of the type `pipeline`.

- The build must run at the last commit that Varroa pushed. The pull request must be open
  at that commit.
- When a check of the branch fails, the run is skipped with `not_own_pull_request`.
- Without the cause in the list, the start is refused, and it leaves no run.
- A task without `outputs.pullRequest` starts an ordinary run, also on such a branch.

### Rounds and the stop

A round starts one run. Its trigger is `follow_up`, and the run page shows
**Automatic follow-up**.

Varroa starts up to three rounds with no person. The card of the pull request shows
**Automatic rounds** with the count, for example **2 of 3**. After the third round, the
next event starts no run. The card then shows **Waits for a person**.

A request of a person, as [listed above](#ask-for-changes), starts the count again. A
review that requests changes counts as an automatic round, and it does not start the
count again. A login that comments after each failure sets the count to 0 each time.
`limits.runsPerDay` bounds the runs that such a login causes.

### Approval

An automatic push waits for an approval, unless the grant `pull_request` applies. A
change of the block ends a grant that is in effect. An administrator grants it again on
`/agents`.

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

A follow-up merges only the target head that its record holds. A bundle that holds
another target commit is refused as an invalid bundle.

## The approval

The approval of a follow-up has the tool `update_pull_request`. It names the pull request
and its files in conflict. Each file in conflict is marked "was in conflict" in the
dashboard. The approval has no title and no text.

The approval shows the commits, the changed files, the number of changed lines,
the title, and the body. The file list is the end result of the commits. A file that
the run adds and then removes is in the history and not in the list.

The approval lists the commits of the run. The draft pull request shows everything
that the branch holds against its target. A run that starts at another
`workspace.ref` or at the head of a pull request thus also shows the commits of that
ref.

You need write on the Tenant to approve it. Approve or deny it with `POST /api/v1/assistant/approvals/{id}/approve` and
`.../deny`.

When the forge refuses the push of a first run, the approval stays open. The answer gives only the
class of the fault, and the operator log gives the cause. Correct it and approve
again. A repeated approval finds the open pull request and opens no second one. When
a person closed or merged the first one, a repeated approval can open another. An answer
503 means that Varroa cannot check your access or store the decision now. Try again.
For a follow-up, a refusal with one of the codes in [Ask for changes](#ask-for-changes)
decides the approval and ends the run as `failed`. After each other fault, the approval stays open.

A [grant](agent-tasks.md#grant-unattended-writes) of `pull_request` opens the draft of a
change with no approval. When that push fails, the run waits for a person. A follow-up that
Varroa refuses with a final code ends as `failed` and does not wait.

A cancel stops each push that did not start. A push in progress goes on, and its
pull request can open. The policy `Replace` cancels a run in the same way. The same is
true for an update: a cancel during its push waits for the answer of the forge. With
`Replace`, the older run ends as `cancelled` at once. Its commits, or the merge commit of
its update, can still arrive on the branch.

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

## Limits

### The record

- A pull request that the task opened before this version has no record. Varroa refuses each
  follow-up of it.
- A new address in `spec.workspace.repository` ends the record of each older pull request, also
  when the forge only renamed the repository. The end of the retention also ends a record.
- A request waits for the forge for up to 1 hour. Then Varroa drops it, and no row appears.
- During an upgrade of Varroa, a comment can get lost. Write it again.

### The push

- Another person can push to the branch during a run. The push of the run then ends with
  `branch_moved`.
- Another person can close the pull request, or change its target branch, between the last
  read and the push. The commits of the run are then on the branch, and the pull request
  stays as the person left it.
- The answer of the forge to a push can get lost. The commits can then be on the branch
  while the run says `failed`, `cancelled`, or `expired`. A denial does not remove them.
- After a lost answer, a person can move the branch back. Varroa can then push the commits
  again.

### The merge of the target branch

- A run can merge only the commit that `varroa-target` holds. A newer commit of the target
  branch ends the run with `bundle_refused`.
- When the target branch already holds the head of the pull request, the pull request has no
  commit of its own. A run that adds a commit then ends with `bundle_refused`.
- With more than one merge base, the agent makes the merge. The approval then lists the changed
  files of both sides, and it cannot mark the files in conflict.
- A repository above about 600,000 commits gets no update and no conflict check. A follow-up
  with no merge works.
- Some forges send all files of the history for a merge. A repository above 128 MiB on such a
  forge ends an update with `forge_failed`. GitHub and Forgejo do not have this limit.
- `limits.timeout` does not end an update. The 10 minute limit does.
- A conflict that Varroa finds only at the end of the 10 minutes starts no sandbox. The run
  ends as `failed` with `start_failed`. Ask again.
- Varroa reads the head of the pull request at the start of the run. When a person moves the
  branch back in the seconds after it, an update can end as `completed` with no commit. Ask
  again.

### Automatic rounds

- Varroa starts one round for each head and each cause in 24 hours, also when the first try
  was skipped. A review that requests changes starts one round for each review instead.
- An event that arrives while a run works on the pull request starts no round.
- A build that ends before Varroa records the push starts no round. A build of a downstream
  job, and a build whose commit Varroa does not know, start no round.
- On Gitea and Forgejo, a pull request with more than 200 reviews can give the text of an
  older review of the same person.
- One push checks the newest 20 pull requests of the task with that target branch. Closed
  pull requests count. Update an older pull request by hand.
- A conflict check that waits longer than 1 hour is dropped. The next push makes a new one.
