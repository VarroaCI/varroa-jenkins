# Work with multibranch jobs

A multibranch job builds each branch and each pull request of a repository. A cell
discovers the heads and lists them on the job page.

## Read the inventory

1. Open the tenant in the dashboard. Click the name of a multibranch job.
2. The **Branches and pull requests** card has a **Branches** section and a
   **Pull requests** section. A section appears only when it has a head.
3. Each row names a head. Click the name to open the head's job page.
4. The **Latest run** column shows the result of the newest build of the head. Click the
   result to open that build. A run appears there when its build starts. A [duplicate run](../operations/build-records.md#a-duplicate-run) never appears there.
5. A head marked **orphaned** no longer exists in the repository, or Jenkins no longer
   discovers it as buildable.

The Run control does not appear on a multibranch job. Run a head from its own job page.

## Know how fresh the list is

- The cell exports the list. The list can be up to ten minutes old. A new head is there
  within two minutes after its first build starts. The page shows the time of the last export.
- A cell that is down or hibernated keeps its last list. The page shows that list.
- A job with no export yet shows "The cell has not exported this job yet." An empty card reads "No branches or pull requests discovered." This is normal.
- The list is capped. A note says so when the cell omits heads.

## Scan the branches

Select **Scan now** in the card header on the job page to start a scan. An organization folder
has the same button, in the **Repositories** card header. It scans the folder's repositories. The
button appears only when you may write the job.

A scan creates a job for each new head and starts no build. A cell's Jenkins home does not
survive a pod roll, so each new pod scans every job again. A build on discovery would build
every head of every repository after each roll. A webhook delivery builds a new head: a push
builds a branch, and a pull request event builds a pull request. A change to a pull request title, body, or draft state builds nothing. See
[Tenant webhooks](../operations/webhooks.md). To build a head that only a scan found, run it
from its own job page, or push a commit to it.

- The scan runs on the cell that holds the job's home slot.
- The page checks for the result every five seconds. The checks stop when the result
  arrives, or after ten minutes.
- A completed scan shows the counts of new, changed, and orphaned heads. Select a count to
  see the names. The list shows only the heads that you may read, including a head that the
  scan deleted.
- A scan that does not complete shows its state and reason:
  - `failed`: Jenkins did not finish the index.
  - `timeout`: the scan ran for more than 30 minutes.
  - `refused`: the cell did not run the scan. You need write access to the tenant's pipelines on the job.
- For 15 minutes after a scan starts, the cell exports the list at its shortest interval.
  The result then reaches the list within about one minute.

The MCP tool `scan_multibranch` starts the same scan. Read its result with
`list_job_branches`, in the `lastScan` value. The tool and the route accept a multibranch
job or an organization folder. A job that is neither answers `409`, and no scan starts.

An organization folder's page shows a **Repositories** card, and never the branch card. Each repository links to its
own page, which lists its branches and pull requests. A folder with no repository yet shows "No repositories discovered."

## Find the Jenkinsfile

The **Defined by** card of a multibranch job shows the repository in its **Jenkinsfile** row.
The commit and the script path come from the newest build of the default branch. When the
default branch has no build, they come from the newest build of any other branch that you may
read. A pull request, a tag, and an orphaned branch never count. With no build, the row shows
the repository and no link.

The branch source names the default branch. A source that names none gives the newest build of
any branch.

A repository of an organization folder shows the same row. Its repository URL comes from that
build, so the row appears only after a branch builds.

The page of a branch, a pull request, or a tag names its multibranch job, or its organization
folder, in a **Declared item** row. Its **Jenkinsfile** row uses the newest build of that job.

## Read the inventory from the command line or an agent

The MCP tool `list_job_branches` returns the same lists as the page. It takes the `tenant`
and `job` arguments. The HTTP route is `GET /api/v1/pipelines/{tenant}/jobs/{job}/branches`.
The scan route is `POST /api/v1/pipelines/{tenant}/jobs/{job}/scan`.

A head you may not read does not appear in the response.

## See also

- [Read and run pipelines](pipelines.md)
- [Build records](../operations/build-records.md)
