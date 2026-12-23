# Install the Varroa skill

The skill `varroa` teaches a coding agent the work with Varroa: how to write an
[agent task](agent-tasks.md), start a run, find the cause of a failure, and restart a
pipeline run. It is one Markdown file in the open
[Agent Skills](https://agentskills.io) format, so each program that reads this format
can use it.

The skill holds the order of the work, not the fields. The [MCP tools](tools.md) hold the
fields: the schema of `spec` in `create_agent_task` and `update_agent_task` shows each
field of a task with its meaning, limits, and default. So
[connect the client](connecting.md) first. The skill gives no permission: each call has
the grants of its caller.

## Install it for a person

This command writes the skill to `~/.claude/skills`:

```sh
curl -fsSL --create-dirs -o ~/.claude/skills/varroa/SKILL.md \
  https://raw.githubusercontent.com/VarroaCI/varroa-jenkins/main/skills/varroa/SKILL.md
```

To get the skill of a release, use its tag in place of `main`. Run the command again
after an upgrade of Varroa.

| Program | Directories that it reads |
|---|---|
| Claude Code | `~/.claude/skills`, and `.claude/skills` of a project |
| OpenCode | The same two, and `~/.config/opencode/skills` and `.opencode/skills` |

To share the skill with each person who works in a repository, commit it to
`.claude/skills/varroa/SKILL.md`.

Start a new session after the install. Then ask for an agent task, such as "write an
agent task that reviews the failed runs each morning". The program loads the skill by
its description. In Claude Code, `/varroa` loads it too.

## Get the file from your Varroa server

The server also offers the file as the MCP resource `skill://varroa/SKILL.md`. This copy
has the version of the server and needs no access to the internet. The command needs an
[API key](../security/api-keys.md) in `VARROA_API_KEY`:

```sh
curl -fsS "https://<dashboard-host>/api/v1/mcp" \
  -H "Authorization: Bearer $VARROA_API_KEY" \
  -H "Content-Type: application/json" \
  -H "Accept: application/json, text/event-stream" \
  -d '{"jsonrpc":"2.0","id":1,"method":"resources/read","params":{"uri":"skill://varroa/SKILL.md"}}' \
  | jq -j '.result.contents[0].text' > SKILL.md
```

Put the file in a directory with the name `varroa`. The format requires that name.

## Put it in a task image

A program in a [task image](agent-task-images.md) can use the skill to read pipeline runs
and to write its outputs. A run cannot create or start a task.

Add the file to the image:

```dockerfile
ADD --chmod=755 https://raw.githubusercontent.com/VarroaCI/varroa-jenkins/main/skills/varroa/SKILL.md /opt/skills/varroa/SKILL.md
```

Keep the mode 755. Docker also gives it to the new directories, and the user of a run
must open them.

For OpenCode, add the directory to `/etc/opencode/opencode.json`:

```json
{
  "skills": ["/opt/skills"]
}
```

Another program can read skills only from the home directory. `HOME` can change to
`/tmp/home` in a run, so copy `/opt/skills/varroa` in the start script of the image.

## Related pages

- [Agent tasks](agent-tasks.md)
- [Build an image for an agent task](agent-task-images.md)
- [Connect a client](connecting.md)
- [Tool behavior](tools.md)
