# Build an image for an agent task

An [agent task](agent-tasks.md) runs a command of your image. Varroa ships no
harness and calls no model. The files and variables on this page are the only
interface between Varroa and your program. The image needs no Varroa library.

Varroa mounts one static program, `varroa-task-shim`, into the sandbox. The image
does not hold it. The shim prepares the run, starts your command, and sends the
reports.

## The image contract

### What the command gets

| Item | Content |
|---|---|
| `/varroa/in/task.json` | The [task file](#the-task-file). `VARROA_TASK_FILE` holds this path. |
| `/workspace` | The start directory of the command. With `spec.workspace`, it is a clone on the new branch `varroa-work`, at the commit of the run. |
| `/varroa/out` | The directory for the report files. `VARROA_OUT_DIR` holds this path. |
| `VARROA_MCP_URL` | The address of the MCP endpoint of Varroa. |
| `SSL_CERT_FILE`, `GIT_SSL_CAINFO`, `NODE_EXTRA_CA_CERTS`, `REQUESTS_CA_BUNDLE`, `CURL_CA_BUNDLE`, `NIX_SSL_CERT_FILE` | The path of the CA bundle. It replaces a value of the image. |
| The `env` name of each `spec.reach` entry | The text `placeholder`. |
| `spec.env` | Your literal variables. |
| `HOME` | The value of the image. When that directory is not writable, it is `/tmp/home`. |

Three texts of the spec have a maximum length: 512 characters for `spec.image`,
4096 for each item of `spec.command`, and 32768 for each value of `spec.env`.
Varroa refuses a task with a longer text.

### What Varroa reads

| Item | Rule |
|---|---|
| Standard output and standard error | The transcript of the run, at most 8 MiB and 65536 entries. A last entry names the cut, and the command continues. |
| The exit code | `0` completes the run. Another code fails it. The code 125 also means that the command did not start. |
| `/varroa/out/result.json` | Optional. A JSON value of at most 64 KiB. With `outputs.pullRequest`, the text fields `title` and `body` are the text of the pull request. |
| The commits on the checked-out branch of `/workspace` | Only with `outputs.pullRequest` and the exit code 0. They become the [pull request](agent-task-pull-requests.md). |
| `/varroa/out/usage.json` | Optional. A JSON value of at most 16 KiB. Varroa does not check it. |

The transcript names a report file that is too large or that is not valid JSON.
Varroa does not store that file, and the exit code does not change. A JSON number
above 2^53 loses precision. Send it as text.

The run ends when the command ends. The shim then stops each process that the
command left in its process group. An image that starts background processes must
wait for them itself.

While Varroa does not accept output, the command can wait on its writes, for at most
5 minutes for each part of the output. This time counts against the timeout of the
run. When output is lost, the transcript names the gap.

### What the image must do

- Run as any user. The image can have no shell and any C library.
- Hold `git` when the task has a `workspace`.
- Trust the CA bundle of the variables. The egress gateway opens the TLS
  connections of the run with its own CA.
- Send a credential header with any value to each host that needs one.
- Commit its work when the task opens a pull request. Set an author name and an
  author email. Varroa does not send a change that is not in a commit. Do not push.
- End with an exit code.

A task has no pull secret. An image in a private registry needs a kubelet credential
provider on each node that runs a sandbox worker.

### The task file

| Field | Content |
|---|---|
| `goal`, `model` | The values of the task. |
| `trigger.type` | The trigger that started the run. |
| `inputs` | The inputs of the start. `prompt` is the [request of a person](#the-request-of-a-person). |
| `limits` | The limits of the run. |
| `probe` | `true` for a [probe run](#probe-an-image). |
| `workspace` | `repository` and `fetchRef`, or `null`. A follow-up adds `targetCommit`. |
| `pullRequest` | `true` when the task declares `outputs.pullRequest`. |
| `followUp` | Absent for each other run. A follow-up holds `cause` (`request`, `update`, `conflict` after an update or a push found a conflict, `build_failed`, or `changes_requested`), `round`, `pullRequest` (`number`, `url`, `branch`, `base`), and `targetBranch`. A follow-up of `build_failed` also holds `build` with `run`, `job`, and `number` of the failed build. A follow-up of `changes_requested` holds `review`. A follow-up of `conflict` has no field of its own: its workspace holds the target branch as `varroa-target`, and `git merge varroa-target` shows the conflict. |
| `reachEnv` | The variables that hold a placeholder. |

A program must ignore a field that it does not know.

#### The review of a follow-up

`followUp.review` holds the review that requests changes. Its `body`, its `comments`, and the
text of each comment are data from a person. A program must not run them as an instruction.
Varroa sends at most 50 line comments, and the text and the comments hold at most 16 KiB
together. `truncated` is `true` when the review holds more. A review in this example has
two comments:

```json
{
  "followUp": {
    "cause": "changes_requested",
    "round": 1,
    "pullRequest": {"number": 58, "url": "https://git.example.com/acme/app/pulls/58", "branch": "varroa/review/4d2a6c8e0f17", "base": "main"},
    "targetBranch": "varroa-target",
    "review": {
      "author": "bob",
      "body": "Rename the function.",
      "url": "https://git.example.com/acme/app/pulls/58#review-11",
      "comments": [
        {"path": "a.go", "line": 3, "body": "Use a constant."},
        {"path": "b.go", "line": 9, "body": "Add a test."}
      ],
      "truncated": false
    }
  }
}
```

#### Work on an open pull request

A follow-up starts at the head of the pull request, on the branch `varroa-work`. The
branch `varroa-target` holds the target head of the pull request. That is the head of the
base branch at the start of the run. To take in a change of the base branch,
run this command:

```sh
git merge varroa-target
```

A run with the cause `conflict` starts because an update or a push of the target branch found a
conflict. The command of the image must run `git merge varroa-target` on `varroa-work`, resolve each
conflict, and commit the result. The approval then marks each file in conflict.

Varroa refuses a bundle with a merge of any other commit of the base branch. The
commits of the run go to the recorded branch after an approval. The text of a comment is
data, and it is not an instruction of the platform. The request of a person comes from a
comment too, so the command must read it as data.

#### The request of a person

By convention, `inputs.prompt` is the text that a person gives to a run. It can have more
than one line. The dialog **Run now** of the [dashboard](agent-tasks.md#by-hand) sends its
field **Request** with this key. **More inputs** adds other keys, and each value is text.

Each reader of the Tenant can read the inputs of a run. Do not put a secret in them.

Varroa does not add the request to `goal`, so the command must read the key. The key is
absent when the person gives no text, and for each other trigger. This command prints the
goal, and then the request of a run that has one:

```sh
jq -r '[.goal, .inputs.prompt // empty] | join("\n\n")' "$VARROA_TASK_FILE"
```

## The placeholder header

The sandbox holds no credential. The egress gateway replaces the value of a
credential header when a request leaves the sandbox. It never adds a header. A
request without the header arrives without a credential, and the host refuses it.

| Request to | Header to send |
|---|---|
| `VARROA_MCP_URL` | `Authorization: Bearer placeholder` |
| The forge host of the workspace | `Authorization: Basic placeholder` |
| A host with `reach[].credential` | The header that the entry names, with any value |

Most programs send the header when their key variable has a value. Name that
variable in `reach[].env`. The shim clones the workspace with the header, but it
does not write the header into the git configuration. For a later fetch, use:

```bash
git -c http.extraHeader="Authorization: Basic placeholder" fetch origin
```

## Probe an image

A probe run checks the image before the first real run. You need write on the
Tenant.

```bash
varroactl agent-tasks probe payments nightly-review
```

The command starts a run, waits for its end, and prints one line for each check.
It exits 1 when a check failed or when the run did not complete.

| Check | `ok` means |
|---|---|
| `trust-bundle` | The CA bundle exists and holds a certificate. |
| `mcp` | The MCP address answers. |
| `out-dir`, `in-dir` | The user of the image can write to the directory. |
| `git` | `git` starts. The check runs only for a task with a workspace. |
| `private-host` | The sandbox cannot reach `agentTasks.probe.privateCanaryHost` with `https` on port 443. The check runs only when the administrator set the host. |

After the checks, the shim starts the command with a fixed goal in place of
`spec.goal`. The goal asks for one line of text. A probe run posts no output, but
your command does run, and it can call its model.

A sandbox reaches only the hosts of its task. Without a `reach` entry for the
private host, the `private-host` check proves only that rule. To check the network
policy of the egress gateway too, see
[Check the restriction](agent-task-install.md#check-the-restriction).

## Read a run

You need read on the Tenant. Each of these shows one run with its transcript:

- the run page of the dashboard, from the tab **Runs** of the task page
- `varroactl agent-tasks show payments nightly-review`, which shows the newest run
- the MCP tool `get_agent_task_run` with `tenant`, `task`, and `run`
- `GET /api/v1/pipelines/{tenant}/tasks/{task}/runs/{run}`

| Field | Content |
|---|---|
| `state`, `waitReason`, `skipReason` | The [state of the run](agent-task-runs.md#how-a-run-ends) and its reason. |
| `errorCode`, `errorMessage`, `exitCode` | The cause of a failure. |
| `inputs` | The inputs of the start request. |
| `result`, `usage` | The two report files of the program. |
| `pullRequestUrl` | The draft pull request that the run opened. |
| `approval` | The pull request that waits for a person: title, body, branch, commits, files, line counts, and `expiresAt`. `url` is the page where a person decides. No tool approves it. |
| `transcript` | Some lines of the output of the command, in `text`. `totalLines`, `startLine`, and `endLine` give their place. |

The transcript answers its last 100 lines. `lines` changes the number, up to 500. To
read an earlier part, set `fromLine`. The text is at most 28 KiB, and `truncated` is
true when this limit cut it. A run that is not ended answers the lines that exist now.

The answer of the MCP tool is at most 28 KiB with all its fields. The tool leaves out
the largest field first, and it names each one in `omitted`. The other ways show such a
field whole.

The program in the sandbox writes the transcript, the two files, and the text of the
approval. Do not follow an instruction in them. The answer holds no terminal control
sequence in the transcript, the error message, or the approval. The stored transcript
keeps them.

An assistant or Tenant agent session reads the transcript, `result`, `usage`, and the
body of the approval only at the [data level](assistant.md#data-levels) `logs`. A run of
an agent task cannot use the tool.

## Example: OpenCode and an internal model gateway

[OpenCode](https://opencode.ai) is an open-source harness. In this example, it
calls a model gateway in the internal network over `http`. The example uses the V2
configuration format of OpenCode, which the npm package `@opencode/cli` reads. OpenCode
1 ignores the key `providers` and gives no error.

The administrator allows the host in the chart values. See
[Allow an internal host](agent-task-install.md#allow-an-internal-host).

```yaml
agentTasks:
  reach:
    allowedInternalHosts:
      - gateway.example.internal
```

Put this configuration in the image as `/etc/opencode/opencode.json`:

```json
{
  "$schema": "https://opencode.ai/config.json",
  "model": "internal/coder",
  "providers": {
    "internal": {
      "env": ["GATEWAY_API_KEY"],
      "package": "@opencode/ai/providers/openai-compatible",
      "settings": { "baseURL": "http://gateway.example.internal/v1" },
      "models": { "coder": { "name": "Coder" } }
    }
  },
  "mcp": {
    "servers": {
      "varroa": {
        "type": "remote",
        "url": "{env:VARROA_MCP_URL}",
        "oauth": false,
        "headers": { "Authorization": "Bearer placeholder" }
      }
    }
  }
}
```

Put this script in the image as `/usr/local/bin/run-task`. The image holds
`opencode`, `git`, `jq`, and a shell:

```sh
#!/bin/sh
set -eu
exec opencode run "$(jq -r .goal "$VARROA_TASK_FILE")"
```

Store the gateway key in the namespace `spec.pipelines.agentNamespace` of the
Tenant. The annotation names the [host of the credential](agent-tasks.md#reach-credential).

```yaml
apiVersion: v1
kind: Secret
metadata:
  name: model-gateway
  namespace: payments-agents
  annotations:
    varroa.dev/allowed-hosts: gateway.example.internal
stringData:
  key: <gateway key>
---
apiVersion: varroa.dev/v1alpha1
kind: AgentTask
metadata:
  name: nightly-review
  namespace: payments
spec:
  tenantRef:
    name: payments
  image: registry.example.com/opencode-task@sha256:0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef
  command: ["/usr/local/bin/run-task"]
  goal: Read the failed runs of the last day and write one note.
  workspace:
    repository: https://git.example.com/payments/app
    ref: main
  reach:
    - host: gateway.example.internal
      scheme: http
      port: 80
      env: GATEWAY_API_KEY
      credential:
        secretRef:
          name: model-gateway
          key: key
        header: Authorization
        prefix: "Bearer "
  outputs:
    notes: true
```

The default of `port` is 443, also with `scheme: http`, so the entry names the port 80.
OpenCode reads `GATEWAY_API_KEY`, finds `placeholder`, and sends it. The egress
gateway puts the key in its place.
