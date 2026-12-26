# Tenant webhooks

A git `CatalogSource` takes signed push events too. See [Receive push events](../config/casc-catalog.md#receive-push-events).

A pipelines tenant receives forge webhooks through its own door. The door is served from the
BFF public host. It is outside `/api/v1` and outside login.

## The door URL

```
/hibernation/<token>/tenants/<tenant>/queue/<path>
```

`<token>` addresses the tenant. `<path>` selects the forge and the Jenkins endpoint. Any path
that the door does not serve answers `404`.

Two credentials guard the door. Varroa mints each once, and never regenerates them:

- `status.pipelines.webhookToken` goes in the URL. Only the `Tenant` object holds it:

  ```bash
  kubectl get tenant payments -o jsonpath='{.status.pipelines.webhookToken}'
  ```

- `status.pipelines.webhookSecret` proves that the forge sent the body. Set it as the signing
  secret in the forge.

The Varroa access log shows `***` in place of the token. The BFF makes no trace span for a door
request. An ingress controller or a proxy in front of the dashboard can log the full path, so mask
`/hibernation/` in its log too.

### A tenant on a member cluster

The door of a tenant on a [member cluster](../install/multi-cluster.md#pipelines-tenant-on-a-member)
is on the core host. A member has no door of its own. Read both credentials from the `Tenant` on
the member, then use the URL above with the core host.

The door works after Varroa places the tenant on a cell. For each delivery, the core asks the member
operator to check the token. When the member operator does not answer, the door answers `503` and
stores nothing. Send the delivery again from the forge when the member is healthy.

Do not use one tenant name on two clusters. The door serves the tenant of the core. When only
members hold the name, the door answers `401`.

## Forges and paths

| Forge | Path | Verified by | Job trigger |
|---|---|---|---|
| GitHub | `github-webhook/` | `X-Hub-Signature-256` (HMAC-SHA256) | `githubPush` |
| Gitea or Forgejo | `gitea-webhook/post` | `X-Gitea-Signature` (or `X-Forgejo-Signature`), HMAC-SHA256 over the bare hex digest | Gitea SCM source: a `multibranch` or `organizationFolder` item |
| Gitea or Forgejo | `generic-webhook-trigger/invoke?token=<tenant>:<name>` | `X-Gitea-Signature` (or `X-Forgejo-Signature`), HMAC-SHA256 over the bare hex digest | `genericTrigger` on a `pipeline` item |
| GitLab | `generic-webhook-trigger/invoke?token=<tenant>:<name>` | `X-Gitlab-Token` | `genericTrigger` |
| Generic | `generic-webhook-trigger/invoke?token=<tenant>:<name>` | `X-Varroa-Token` | `genericTrigger` |

The door identifies the forge from the request headers. A request with `X-Gitea-Event` or
`X-Forgejo-Event` is Gitea or Forgejo. A request with `X-GitHub-Event` is GitHub. A request with
`X-Gitlab-Event` is GitLab. Any other request is generic.

GitHub works without extra setup.

## The token fence

The door checks each delivery against the tenant before it publishes the delivery. The
checks run in this order:

1. The door token must match the tenant token. A mismatch answers `401`.
2. The forge signature must verify against the tenant secret. A mismatch answers `400`.
3. The path must match the forge, and the token fence must hold. A failure answers `400`.

The fence has three rules:

- A `github-webhook/` path needs a GitHub delivery. A GitLab or generic delivery on that path
  answers `400`.
- A `gitea-webhook/` path needs a Gitea or Forgejo delivery. Any other delivery on that path
  answers `400`.
- A `generic-webhook-trigger/invoke` path needs a `token` query value that starts with
  `<tenant>:` and has at least one character after the colon. Otherwise the door answers `400`.

The generic path accepts a delivery from any forge, but the forge signature must verify. So a
Gitea or Forgejo delivery can use `gitea-webhook/` or `generic-webhook-trigger/invoke`. It cannot
use `github-webhook/`.

The fence keeps one tenant from starting another tenant's jobs. Many tenants share a cell, and
the generic trigger plugin searches every job on the controller for a matching token. A
Kubernetes name never contains `:`, so a `<tenant>:` prefix names exactly one tenant.

## Set up a GitLab project

1. Open the project. Go to **Settings > Webhooks**.
2. Set **URL** to the door URL. Add the job token as the `token` query value:

   ```text
   https://<host>/hibernation/<token>/tenants/payments/queue/generic-webhook-trigger/invoke?token=payments:deploy
   ```

3. Set **Secret token** to the `webhookSecret` value from the `Tenant` status.
4. Select the events to send, then save the webhook.

GitLab sends the secret in `X-Gitlab-Token`. The door verifies it and does not forward it.

## Set up a Forgejo or Gitea webhook

Select the path from the job trigger:

- For a `multibranch` or `organizationFolder` item, use `gitea-webhook/post`.
- For a `pipeline` item with a `genericTrigger`, use
  `generic-webhook-trigger/invoke?token=<tenant>:<name>`.

| Field | Value |
|---|---|
| Target URL | `https://<host>/hibernation/<token>/tenants/<tenant>/queue/<path>` |
| Content type | `application/json` |
| Secret | The value of `status.pipelines.webhookSecret` |
| Events | Push. For a source job, add the pull request events. For [a run from a comment](#start-a-run-from-a-comment), add the pull request comment event. |

The forge signs the body with the secret. The door verifies the signature.

### One hook for an organization folder

Add the hook to the organization, not to each repository. One organization hook on
`gitea-webhook/post` reaches an `organizationFolder` item for every repository of the
organization. A delivery for a new repository adds its project to the folder.

Select the push event and the pull request events on the organization hook. Include the pull
request synchronized event, because a push to the branch of a pull request sends it. A pull
request event builds a new pull request once, and builds it again when its branch changes. A
push event does not build a pull request. With push events only, a pull request builds only
when you start a run. Varroa does not read the hook settings, so it does not report a missing
event.

### Source setup

A Gitea source also needs these parts. This page does not repeat them:

- A server entry for the forge. On a cell, set `CellPool.spec.giteaServers`. See
  [Commit status](commit-status.md#forgejo-and-gitea).
- A folder credential with an access token. The token needs the `write:repository` and
  `read:organization` scopes. See [Credentials and webhook](commit-status.md#credentials-and-webhook).
- The item. An `organizationFolder` item needs a `giteaNavigator`.
  See [Gitea and Forgejo sources](../config/items.md#gitea-and-forgejo-sources).

## Send a generic delivery

A generic sender signs the body with `X-Varroa-Token`. The value is the `webhookSecret`:

```bash
curl -i -X POST \
  -H "X-Varroa-Token: $SECRET" \
  -H "Content-Type: application/json" \
  --data '{"ref":"refs/heads/main"}' \
  "https://<host>/hibernation/<token>/tenants/payments/queue/generic-webhook-trigger/invoke?token=payments:deploy"
```

Expect `202 Accepted`. Then the `payments` folder starts the job, if its `genericTrigger`
matches the request.

## Start an agent task

An [agent task](../agents/agent-tasks.md) with a `webhook` trigger has its own path.
The path exists only while the agent tasks feature is on.

```
/hibernation/<token>/tenants/<tenant>/tasks/<task>
```

Send the webhook secret of the tenant in `X-Varroa-Token`:

```bash
curl -X POST \
  -H "X-Varroa-Token: $SECRET" \
  -H "X-Varroa-Delivery: alert-4711" \
  -H "Content-Type: application/json" \
  -d '{"alert": "disk full"}' \
  "https://<host>/hibernation/<token>/tenants/payments/tasks/triage"
```

`X-Varroa-Delivery` names the delivery. A second request with the same value starts no second run
for 24 hours. Without the header, the door uses a hash of the body, so two equal bodies are one
delivery.

The run gets the body in its input `body`: the JSON value, or the text of another body. A JSON
number above 2^53 loses precision. Send it as text.

| Answer | Cause |
|---|---|
| `202` | The request is stored. The run can still be skipped. |
| `401` | The token or the secret is wrong. |
| `404` | The tenant has no accepted, enabled task of this name with a `webhook` trigger. |
| `413` | The body is larger than 64 KiB. |
| `429` | The task got 60 requests in the last minute. Each BFF replica counts its own requests. |
| `503` | The request was not stored. Send it again. |

The request wakes no cell. A tenant on a member cluster has no agent tasks, so its path answers `404`.

## Start an agent task from a forge event

An agent task with a [`forge` trigger](../agents/agent-tasks.md#from-a-forge-event) uses the queue
path of the forge: `github-webhook/` or `gitea-webhook/post`. The hook needs these events:

- the pull request events;
- the comment events of issues and pull requests, for the command `/varroa <task name>`;
- the push event, which also starts the cause `conflict` of an automatic follow-up;
- the pull request review event, for the cause `changes_requested`.

Use the content type `application/json`. A form delivery starts no agent task. A delivery that the
door does not [consume itself](#re-run-from-a-forge) also reaches Jenkins. An agent task never
changes the answer of the door.

## Declare a generic trigger in items

A job starts on a generic delivery when its `items.yaml` declares a `genericTrigger`. The
`token` must equal the value that the door call carries in `?token=`. It must also start with
the tenant name and a colon. Varroa rejects a tenant manifest with another prefix:

```yaml
triggers:
  - genericTrigger:
      token: payments:deploy
      regexpFilterText: $ref
      regexpFilterExpression: "^refs/heads/main$"
      genericVariables:
        - key: ref
          value: $.ref
```

The `genericVariables` entries set build variables from the request body. The `expressionType`
is `JSONPath` (the default) or `XPath`. A header value is not extractable from `items.yaml` today.

The job page **Triggers** card shows **Webhook: Yes** for a job that declares a `genericTrigger`.
The card does not show the token.

### Skip ref deletions and self-pushes

Varroa sends the body of each signed generic delivery to the cell without a change. Only the `genericTrigger`
filter selects the deliveries that start a build. Each matching delivery starts one build.
Jenkins does not merge two deliveries into one build.

GitHub sends a push event when you delete a branch or a tag. GitLab sends tag deletions only when
the hook enables the Tag push events subscription. Gitea and Forgejo send a
push event when you delete a tag. In each of these events, `after` is all zeros. Gitea and
Forgejo do not send a `deleted` field. Thus, filter on `after`:

```yaml
triggers:
  - genericTrigger:
      token: payments:release
      regexpFilterText: $ref $after
      regexpFilterExpression: "^refs/(heads/main|tags/v[^ ]+) 0*[1-9a-f]"
      genericVariables:
        - key: ref
          value: $.ref
        - key: after
          value: $.after
```

The expression needs one digit that is not zero in `after`. Thus, a deletion does not match.
The plugin finds the expression at any position in the text, so start it with `^`. Do not
filter on a zero `before`. A zero `before` identifies a new ref.

A Gitea or Forgejo `create` or `delete` event gives the short ref name, for example `v1.2.0`.
An expression that starts with `^refs/` does not match it.

A job that pushes a ref starts again when its filter matches that ref. For example, a release
job pushes the tag `v1.2.0`. The push starts a second build. A job that allows one build at a
time makes the second build wait for the first build. The second build then does the release
steps again. Use one of these fixes:

| Fix | Change |
|---|---|
| Do not match the ref that the job pushes | A job that tags the merge commit matches `refs/heads/main` only. |
| Skip the forge user of the job credential | Add a `pusher` variable. Use `$.sender.login` for GitHub, Gitea, and Forgejo. Use `$.user_username` for GitLab. |

This filter skips deletions and the pushes of the forge user `release-bot`. The example reads
the GitHub, Gitea, and Forgejo sender. For GitLab, set the `pusher` value to `$.user_username`:

```yaml
triggers:
  - genericTrigger:
      token: payments:release
      regexpFilterText: $ref $after $pusher
      regexpFilterExpression: "^refs/(heads/main|tags/v[^ ]+) 0*[1-9a-f][0-9a-f]* (?!release-bot$)"
      genericVariables:
        - key: ref
          value: $.ref
        - key: after
          value: $.after
        - key: pusher
          value: $.sender.login
```

Keep the hook active when you delete tags. The filter skips each deletion.

## Pins for air-gapped installs

The baseline lock pins `generic-webhook-trigger` and `github-checks`. An air-gapped install must
pre-seed both plugins in the update center. See [Update center](update-center.md).

## Re-run from a forge

The door consumes these events itself. It answers `202` after the signature check. It never
buffers them, and it never sends them to Jenkins:

| Event | Forge and path | Starts |
|---|---|---|
| `issue_comment` | GitHub on `github-webhook/`, Gitea and Forgejo on `gitea-webhook/post` | A run from a pull-request comment |
| `check_run` | GitHub on `github-webhook/` | A run when a user selects **Re-run** on a check |
| `check_suite` | GitHub on `github-webhook/` | Runs when a user selects **Re-run all checks** |

Gitea and Forgejo have no **Re-run** control for a commit status, and they send no event for it.
On these forges, use a comment.

The tenant sets the rules. See
[Start a run from a pull-request comment or a check re-run](multi-tenancy.md#start-a-run-from-a-pull-request-comment-or-a-check-re-run).

### Start a run from a comment

A comment starts a run only when all of these hold:

- The comment is new. An edit starts nothing.
- The comment is on a pull request, not on an issue. A review and its line comments start nothing.
- The trimmed comment body matches `commentPattern`.
- On GitHub, the author association is `OWNER`, `MEMBER`, or `COLLABORATOR`.
- The forge reports `write` or `admin` permission for the commenter on the repository.

On Gitea, the hook event is **Pull Request Comment**. On Forgejo, it is **Comments** below **Pull
request events**.

Varroa reads the permission with a credential of the tenant. Use a username and password credential
or a secret-text credential. Its `varroa.dev/allowed-hosts` annotation must name the forge host.

| Forge | The credential needs |
|---|---|
| GitHub | Read access to the repository. A tenant that holds only a `githubApp` Secret refuses every comment. |
| Gitea or Forgejo | A token with the `read:repository` scope. Its account is an administrator of the repository, an owner of the organization, or a site administrator. |

Varroa tries each credential of the tenant that can read the repository. Each pipeline of the tenant
can use this credential too, so give its token no scope other than `read:repository`. The build
credential then needs no administration access.

Do this check with the token before you set `commentPattern`. An answer of `403` means that the
account has too few rights:

```bash
curl -H "Authorization: token $TOKEN" \
  "https://git.example.org/api/v1/repos/<owner>/<repository>/collaborators/<user>/permission"
```

For a member of an organization group, Gitea and Forgejo report the lowest access of the group. A
group with write access to the code and read access to the issues gives `read`, and the comment is
refused. Add such a person as a collaborator with write access.

#### A comment that starts no run

A comment that matches the pattern and starts no run adds a `pipeline.comment_refused` event to the
activity feed. The event names the commenter, the pull request, and the cause. A tenant member with a
pipelines `read` grant that has no `jobs` glob sees it. Each BFF replica adds at most one event in 10
minutes for each cause. The log of the BFF holds each refusal, with the text `tenant re-run refused`.

| Cause | Correction |
|---|---|
| `the commenter's permission is read`, or `none` | Give the person write access to the repository. |
| `permission_unreadable` | No credential of the tenant may read the permission. Add one with the rights above. |
| `no_matching_credential` | No credential of the tenant names the forge host in `varroa.dev/allowed-hosts`, and no declaration names it in `allowedHosts`. |
| `no job of the tenant builds the pull request` | The [branch inventory](build-records.md#multibranch-inventory) holds no such pull request. A new pull request is there within two minutes after its first build starts, or after ten minutes. |
| `repo_url_invalid` | The forge must serve its repositories at `https://<host>/<owner>/<repository>`, on port 443. |
| Another code, or `the permission read failed` | The forge or the operator did not answer. Comment again. |

### Re-run a GitHub check

A check re-run reaches the door only when the GitHub App that created the check sends it. See
[Re-run a check](commit-status.md#re-run-a-check).

### The jobs that a suite re-run starts

**Re-run all checks** starts the job of each pull request that the event names. It also starts each
branch job that holds the commit of the suite. A job holds a commit in two cases:

- The commit is the present head of the job.
- A run of the job built the commit in the last 90 days.

GitHub names no pull request for a fork. The door then starts each pull-request job that holds the
commit. It starts no such job when a branch job of the tenant holds the same commit.

The door reads the jobs from the [branch inventory](build-records.md#multibranch-inventory). A new
branch or pull request is there within two minutes after its first build starts. Until then, its job
does not match. A job also does not match when:

- the job builds a tag, a deleted branch, or a closed pull request;
- the commit is no longer the head, and its runs are older than 90 days;
- the commit is no longer the head, and the [run retention](build-records.md#retention) removed its runs.

When the job still exists, select **Re-run** on one check. That event names its job.

### The commit that a re-run builds

| Event | Commit |
|---|---|
| `check_run`, `check_suite` | The commit of the check or the suite |
| `issue_comment` | The present head of the pull request |

The commit applies to that one build. The build reads the `Jenkinsfile`, or the template marker,
from that commit, and `checkout scm` checks it out. The next build of the job uses the head again.
A pull request that builds its merge result merges that commit into the present target branch.
A fork that the source does not trust still gets its `Jenkinsfile` from the target branch.

The commit must be on the branch or on the pull request. A force push can remove it. The build
then fails, its log names the commit, and it builds no other commit. A source that clones with a
small depth fails in the same way for an older commit. To build the head, start a new run.

A job outside a multibranch project or an organization folder ignores the commit. It builds what
its definition names.

A re-run is a new run of the job. In a tenant whose `concurrency` is `cancelInProgress`, a re-run
of an older commit cancels a build of the head that still runs.

This GitHub delivery sends a comment that matches the pattern `^/retest$`:

```bash
curl -i -X POST \
  -H "X-GitHub-Event: issue_comment" \
  -H "X-Hub-Signature-256: sha256=$(openssl dgst -sha256 -hmac "$SECRET" -hex comment.json | cut -d' ' -f2)" \
  --data-binary @comment.json \
  "https://<host>/hibernation/<token>/tenants/payments/queue/github-webhook/"
```

Here `comment.json` holds an `issue_comment` payload with `action` set to `created`. Expect
`202 Accepted`, then a run of the pull-request job in the `payments` folder.

## Buffering

The door answers `202` when it stores the delivery. It does not wait for the cell. The operator
then sends the delivery to the cell of the tenant. A hibernated cell wakes first. The operator
wakes it when it reads the delivery, and sends the delivery when the cell is `Connected`. A stopped
cell does not wake. The operator sends the deliveries of one cell
in order, one at a time. When a cell does not answer a delivery in 30 seconds, the operator holds
the deliveries of that cell. It sends no other delivery to that cell until the answer arrives. Then
it sends the next delivery at once. Every 5 minutes, while the cell is `Connected`, it sends the
held delivery again. While the cell is not `Connected`, it sends nothing, wakes a hibernated cell,
and waits. A cell that does
not answer delays only its own deliveries. A tenant that moves cells receives the delivery on its
new cell. The operator stops 50 minutes after the door stored the delivery. It then drops the
delivery and records a `webhook.replay.rejected` activity event that names the tenant and the
delivery identifier. The forge does not send the delivery again, because the door answered
`202`. To recover a dropped delivery, redeliver it from the forge, or start the run by hand.

The operator also drops a delivery that Jenkins answers with a 4xx status other than 429. It then
records the same `webhook.replay.rejected` event. For example, the generic webhook trigger answers
404 when no job holds the token. The door already answered `202`, so the forge does not send the
delivery again. Correct the job or the token, then redeliver the event from the forge. A tenant
member with a pipelines `read` grant that has no `jobs` glob sees this event. A caller with
`controllers` `read` in a binding with no scope sees it too.

The operator can resend a delivery that the mite already posted. A resend that reaches the same
mite answers the earlier result and does not post again. The mite keeps the newest 4096 accepted
replays in memory, for up to 24 hours. A mite restart clears them. A resend to another cell, after a tenant move, can
post a second time.

A cell roll keeps a delivery that the door stores during the roll. While the old pod stops, its mite refuses each new delivery, and the operator sends the delivery again later. The new pod receives it. There, a generic trigger delivery waits until the cell applies the tenant's items, and a push delivery waits until the cell applies all items. A push delivery builds the pushed commit once, also when the first scan of the new pod found that commit first. A cell that wakes from hibernation starts a new pod too, so the same rules apply to the deliveries that wake it.

A roll can still lose a build that Jenkins accepted before the old pod started to stop. Jenkins keeps such a build in memory until the build claims its number. For example, a build waits while an earlier build of the same job runs. A pull request can then show a pending status that no build ends. Push again, or start the run from its job page.

## Verify

A `202` response means that the door buffered the delivery. It does not mean that a build
started. A build starts only when the job trigger matches. A delivery can wait several minutes,
for example while the cell reconnects.

This GitHub delivery checks the signature and the path:

```bash
curl -i -X POST \
  -H "X-GitHub-Event: push" \
  -H "X-Hub-Signature-256: sha256=$(openssl dgst -sha256 -hmac "$SECRET" -hex body.json | cut -d' ' -f2)" \
  --data-binary @body.json \
  "https://<host>/hibernation/<token>/tenants/payments/queue/github-webhook/"
```

Expect `202 Accepted`, then a build in the `payments` folder. A push of an already built
revision starts no build. A push to a new repository or branch starts one build. A scan starts
no build; see [Scan the branches](../tutorials/multibranch.md#scan-the-branches).
