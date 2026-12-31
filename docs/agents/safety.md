# Tenant agent safety

Each limit on a Tenant agent is enforced by the system. No limit depends on the
wording of the prompt.

## The boundary

- **Tools.** A Tenant agent sees only the tools that its data level allows. A tool
  that is hidden from the tool list cannot run.
- **Identity.** The agent acts as `agent:<namespace>/<tenant>/<name>`. Its grants
  come from the bindings of its Tenant. A human subject never starts with `agent:`,
  and an agent subject never decides an approval.
- **Budget.** The session limit and the day limit stop a run when the tokens are
  spent. A kill switch stops every running session before its next model call.
- **Egress.** The runner renders no egress rule to a git host. A forge read or
  write goes through the operator.
- **Approval.** A write waits for a person, unless the grant names the tool.
- **Task definition.** No agent session can create, change, or delete an
  [agent task](agent-tasks.md#write-with-mcp-tools), also with an approval. No
  agent session can cancel a run of a task.

## Never without an approval

Some write tools of a Tenant agent always need an approval. A grant cannot name them. This list
includes `release_fleet_lock` and `open_pull_request`. The rule is in the policy
package, and the capabilities tab shows the list for each Tenant agent.

Every other write tool needs an approval, unless it is in the eligible list
(`run_pipeline`, `restart_run`, `scan_multibranch`) and the object grants it.

## The credential

Each Tenant agent session holds a short-lived token. The token has a fixed
audience, a fixed issuer, and a lifetime of 15 minutes. The token reaches the
MCP endpoint of the BFF only.

The runner mints the token with the signing key that the chart mounts. The BFF
verifies the token with the same key.

A session never holds the key of its model provider. The runner adds the key to
the model call. A key from the [secrets engine](assistant.md#a-key-from-the-secrets-engine)
stays in memory for at most 300 seconds.

## No forge token leaves the operator

The instructions read and the issue creation both run in the operator of the
core cluster. The operator chooses the credential of the Tenant. The BFF, the
runner, and the model never receive a forge token. The read uses the first
credential, in the order of the ids, that can read the repository.

## An agent task holds no credential

The sandbox of an [agent task](agent-tasks.md) holds no credential of Varroa, of a
forge, or of a `reach` host. The egress gateway outside the sandbox adds each
credential to the request. It asks the operator for one audience at a time:

| Audience | Credential | Use |
|---|---|---|
| `varroa` | The session token of the run | The MCP endpoint and the routes of this run |
| `workspace` | A forge credential of the Tenant that can write no file | The repository of `spec.workspace` |
| `reach/<n>` | The value of one Secret, or of one [declaration](../config/pipeline-secrets.md#a-declaration-for-an-agent-task) of the secrets engine | The host of one `spec.reach` entry |

The operator gives a credential only to a running run whose `Tenant` object is
the same as at the start. A run for a fork gets a `reach` credential only when the
entry sets `allowForks`. The operator refuses a `reach` Secret that is a tenant
credential, or that does not name the host in its annotation
`varroa.dev/allowed-hosts`. It refuses a declaration that is for pipelines, or that
does not name the host in `allowedHosts`.

The gateway keeps a forge or `reach` credential for at most five minutes. A
session token lives for 15 minutes and stops with its run. No person approves a
write of a running task, so the [grant](agent-tasks.md#grant-unattended-writes)
is the control.

The gateway adds the workspace token to each request to the forge host, not only to
requests for one repository. Varroa thus uses only a token that the forge proves to
write no file of any repository. The role of the account is no proof. Varroa asks for
the proof again for each new answer to the gateway. Without it, the token stays outside
the sandbox. See [Workspace credential](agent-tasks.md#workspace-credential).

The proof covers files only. Varroa does not find another write permission. A run can,
for example, open an issue when the token can write issues. Give the token of a
workspace no write permission.

GitHub does not show each write permission. A fine-grained token with write access
to another repository can pass when its account can only read the workspace
repository. Give the workspace a token that holds only read permissions.

### The commits of a run

A run cannot push. It sends its commits to Varroa as a git bundle, and Varroa does
not trust the bundle. The operator reads it with `git` in a new directory. It
checks out no file and runs no hook, no filter, and no program of the repository.

The operator then uses a credential that can push. It creates one new branch and
one draft pull request. It cannot move an existing branch. `git` connects only to
the address that the operator checked, and it follows no redirect. Each `git`
process has a bound for its memory and for its files.

A person approves the pull request. With the grant `pull_request`, a run opens it
alone. A run for a fork opens none, because CI trusts the branches of a repository.

### A build of another tenant

An [export of a task](../config/cross-tenant-pipelines.md#export-an-agent-task) is the consent of its
Tenant. Each job of the named tenant can then start the task and read its result. The run keeps the
credentials, the grants, and the limits of the Tenant that owns the task. The build gets
the handle of the run, not its log. Do not export a task whose result can hold secret data.

### A prompt in a pull request

The text of a pull request, a comment, and a file is input from its author. It can
hold instructions for the model of a task. Varroa cannot find them. These rules
limit the result:

- A fork starts a run only after a person with write permission asks for it.
- A run of a fork gets no `reach` credential without `allowForks`.
- A run of a fork never opens a pull request.
- A review never approves a pull request.
- A run of a fork gets the read tools and the declared outputs. It gets no granted
  write tool.
- A run has a [limit for each output](agent-tasks.md#outputs).

Read the changes of a fork before you comment. Do not set `allowForks` for a
credential that can write or that costs money.

The webhook secret of the Tenant is the root of trust for a start by a forge event,
so use it only for repositories whose administrators you trust.

### A public name with a private address

A task reaches only the hosts of its `reach` list. A host needs a public suffix,
unless the administrator lists it in `agentTasks.reach.allowedInternalHosts`. A person can still point a public DNS name at an address in your network.
Agent Substrate refuses only loopback, link-local, and metadata addresses. The
control is a network policy on the egress gateway. The chart renders one for
Calico. With another CNI, you write it. See
[Restrict the egress gateway](agent-task-install.md#restrict-the-egress-gateway).

An administrator allows a private target for all tasks at one time. Allow only a
target that authenticates its callers.

## Shared namespaces

A namespace that two Tenants both list in `spec.namespaces` is a shared
boundary. Treat every Tenant in that namespace as one trust domain.

The acceptance rule admits an object only in a namespace that its Tenant lists in
`spec.namespaces`, or in the release namespace.

## Trigger loss

A trigger is best effort. A producer can fail during an outage, and a dropped
event is never replayed. The runner ignores an event older than one hour, so an
old event cannot start a session after a long outage. An operator can start a
run by hand with the `manual` trigger.

## Data levels

The data level of a session is the lowest of four values: the object's
`dataSharing`, the Tenant's tenant level, the provider's trust, and the chart
ceiling. A read tool above the level is hidden. Result fields above the level are
removed before the model reads them.

## Related pages

- [Tenant agents](tenant-agents.md)
- [Tool reference](tools.md)
- [Identity and auditing](identity.md)
