# Connect an MCP client

Varroa serves stateless Streamable HTTP MCP at
`https://<dashboard-host>/api/v1/mcp`. A client that supports OAuth needs only
this URL: it opens the dashboard, and you approve it there. Another client sends
a Varroa API key that belongs to the person or service account the client
represents.

## Create a credential

An OAuth client needs no key. It signs in when it first connects, and you
choose "Read and change" or "Read only" on the consent page. See
[OAuth for MCP clients](../security/mcp-oauth.md).

For another client, create a key as described in [API keys](../security/api-keys.md).
The key uses its owner's current Varroa and Jenkins permissions. Do not create
it from an administrator account unless the client requires administrator
access.

## Credentials and origins

`/api/v1/mcp` accepts an API key, a Tenant agent token, the token of a running
agent task, and an OAuth access token. It reads them from the `Authorization`
header only. It refuses the session cookie, a session token, and a schedule
token, and it answers 401 for each of them.

A request with an `Origin` header must name the dashboard origin or an entry of
`auth.mcp.oauth.allowedOrigins`. Any other origin gets 403.

## Configure a client

Replace `<dashboard-host>` with your dashboard address. No block holds a key.

### URL only

A client that supports OAuth reads this shape. It needs MCP OAuth, which is on
by default. The client opens the dashboard sign-in and the consent page.

```json
{
  "mcpServers": {
    "varroa": {
      "url": "https://<dashboard-host>/api/v1/mcp"
    }
  }
}
```

### Cursor

Cursor reads this shape from `.cursor/mcp.json`. It reads `VARROA_API_KEY`
from the environment.

```json
{
  "mcpServers": {
    "varroa": {
      "url": "https://<dashboard-host>/api/v1/mcp",
      "headers": {
        "Authorization": "Bearer ${env:VARROA_API_KEY}"
      }
    }
  }
}
```

### GitHub Copilot

GitHub Copilot in VS Code reads this shape from `.vscode/mcp.json`. VS Code
asks for the key when the server first starts.

```json
{
  "inputs": [
    {
      "type": "promptString",
      "id": "varroa-api-key",
      "description": "Varroa API key",
      "password": true
    }
  ],
  "servers": {
    "varroa": {
      "type": "http",
      "url": "https://<dashboard-host>/api/v1/mcp",
      "headers": {
        "Authorization": "Bearer ${input:varroa-api-key}"
      }
    }
  }
}
```

### Stdio bridge

Any MCP client that starts a local command can use this shape. The
`varroactl` context holds the key, so the client file holds no credential.

```json
{
  "mcpServers": {
    "varroa": {
      "command": "varroactl",
      "args": ["mcp"]
    }
  }
}
```

## More clients

These clients also connect over HTTP and send the key in the `Authorization`
header. Each block reads `VARROA_API_KEY` from the environment, and no block
holds a key.

### Claude Code

Claude Code reads this shape from `.mcp.json` in the project root.

```json
{
  "mcpServers": {
    "varroa": {
      "type": "http",
      "url": "https://<dashboard-host>/api/v1/mcp",
      "headers": {
        "Authorization": "Bearer ${VARROA_API_KEY}"
      }
    }
  }
}
```

### Codex CLI

Codex CLI reads this shape from `~/.codex/config.toml`. It sends the value of
`VARROA_API_KEY` as a bearer token.

```toml
[mcp_servers.varroa]
url = "https://<dashboard-host>/api/v1/mcp"
bearer_token_env_var = "VARROA_API_KEY"
```

### Gemini CLI

Gemini CLI reads this shape from `~/.gemini/settings.json` or from
`.gemini/settings.json` in the project. Use `httpUrl`, because `url` selects
the SSE transport.

```json
{
  "mcpServers": {
    "varroa": {
      "httpUrl": "https://<dashboard-host>/api/v1/mcp",
      "headers": {
        "Authorization": "Bearer ${VARROA_API_KEY}"
      }
    }
  }
}
```

### OpenCode

OpenCode reads this shape from `opencode.json` in the project root or from
`~/.config/opencode/opencode.json`. The shape is the V2 configuration format,
which puts each server below `mcp.servers`. Set `oauth` to `false`, because the
endpoint reads the key from the header.

```json
{
  "$schema": "https://opencode.ai/config.json",
  "mcp": {
    "servers": {
      "varroa": {
        "type": "remote",
        "url": "https://<dashboard-host>/api/v1/mcp",
        "oauth": false,
        "headers": {
          "Authorization": "Bearer {env:VARROA_API_KEY}"
        }
      }
    }
  }
}
```

A client that cannot send a header from the environment or from a prompt can
use the [stdio bridge](#use-the-stdio-bridge).

## Use the stdio bridge

`varroactl mcp` reads MCP messages on standard input and forwards them with the
credential from the active context. This keeps the key out of the MCP client
configuration.

```bash
claude mcp add varroa -- varroactl mcp
```

Select a named context when needed:

```bash
claude mcp add varroa -- varroactl mcp --context production
```

Equivalent JSON configuration:

```json
{
  "mcpServers": {
    "varroa": {
      "command": "varroactl",
      "args": ["mcp", "--context", "production"]
    }
  }
}
```

## Use HTTP

For a local HTTP client, start an authenticated proxy:

```bash
varroactl mcp serve --listen 127.0.0.1:8811 --context production
```

Connect the client to `http://127.0.0.1:8811/`. Keep the listener on loopback
unless you provide separate transport security and access controls.

`varroactl mcp serve` refuses an `Origin` that is not a loopback origin. See
[Credentials and origins](#credentials-and-origins).

A client can also connect directly:

```http
POST /api/v1/mcp HTTP/1.1
Host: app.example.com
Authorization: Bearer vk_<prefix>.<secret>
Content-Type: application/json
```

Inject the key from a secret store. Do not save it in a shared client
configuration file.

## Protocol versions

The endpoint serves MCP protocol versions `2024-11-05` through `2026-07-28`. A
client that uses `2026-07-28` sends no `initialize` request. It reads the server
with `server/discover` and puts the version in each request. A client that uses
an earlier version starts with `initialize`. The stdio bridge adds the
`Mcp-Protocol-Version`, `Mcp-Method`, and `Mcp-Name` headers that a
`2026-07-28` request needs. The endpoint refuses a request body larger than
4 MiB with HTTP 413.

## Verify access

Call `get_me` to confirm the resolved identity, then call
`get_my_permissions` with an optional namespace and controller name. An empty
permission result means authentication succeeded but the owner has no matching
role grant.

Use [Varroa RBAC](../security/varroa-rbac.md) for control-plane access and
[Jenkins RBAC](../security/jenkins-rbac.md) for controller operations.

## From the Overview page

The **Overview** page shows a card named "Connect an MCP client" below its panels. It shows the card to a user who has no API key and has not turned on the assistant. The card shows the MCP address with a copy button and a link to the API keys page. It shows the blocks of [Configure a client](#configure-a-client), with your dashboard address in place of `<dashboard-host>`. It shows the "URL only" block first, and only when MCP OAuth is in effect. The card never shows or holds a key.

## Hosts that render views

A host that supports MCP Apps renders the views of four read tools as cards.

Claude Desktop and claude.ai render the views. Claude Code shows the text result only.

## Operator guide

The server sends the [operator guide](guide.md) as the instructions of its `initialize` and `server/discover` results. It also serves the guide as the resource `varroa://guide`.

## Varroa skill

The [Varroa skill](skill.md) teaches a coding agent to write agent tasks and to work with pipeline runs. The server offers it as the resource `skill://varroa/SKILL.md`.

## Related pages

- [API keys](../security/api-keys.md)
- [Identity and auditing](identity.md)
- [Tool behavior](tools.md)
- [varroactl CLI](../varroactl.md)
