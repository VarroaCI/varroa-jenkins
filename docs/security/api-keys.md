# Manage API keys

Varroa API keys authenticate CLI, MCP, CI, and other non-browser clients. A key
acts as its owner and uses that owner's current permissions.

## Create a key

Create a key from the dashboard or API:

```bash
curl -sf -X POST https://app.example.com/api/v1/me/apikeys \
  -H "Authorization: Bearer $CURRENT_TOKEN" \
  -H "Content-Type: application/json" \
  -d '{"name":"deployment-automation","expiresIn":"720h"}'
```

The response contains `vk_<prefix>.<secret>`. Copy it immediately. The full
token is returned once. The prefix is safe to use when listing or revoking the
key.

Verify it:

```bash
curl -sf https://app.example.com/api/v1/me \
  -H "Authorization: Bearer $VARROA_API_KEY"
```

## Rotate or revoke

```bash
curl -sf https://app.example.com/api/v1/me/apikeys \
  -H "Authorization: Bearer $VARROA_API_KEY"

curl -sf -X POST \
  https://app.example.com/api/v1/me/apikeys/<prefix>/rotate \
  -H "Authorization: Bearer $VARROA_API_KEY" \
  -H "Content-Type: application/json" \
  -d '{"expiresIn":"720h"}'

curl -sf -X DELETE \
  https://app.example.com/api/v1/me/apikeys/<prefix> \
  -H "Authorization: Bearer $VARROA_API_KEY"
```

Rotation returns a new token and revokes the old prefix. Administrators can
list or revoke another user's keys under `/api/v1/users/<name>/apikeys`.

Previously accepted credentials can remain valid in a validation cache for up
to about 60 seconds. Remove the owner's role grants as well when access must be
withdrawn across all keys immediately.

## Connected apps

When MCP OAuth is on, the API keys page also lists the MCP clients that you allowed.
Each row shows the app, its access ("Read and change" or "Read only"), the date that you
connected it, its last use, and the end of its grant.

- Select **Revoke** to end the access of an app. The app loses access within one
  minute, and it must ask you again to connect.
- An MCP client that you point at the MCP URL asks you to sign in. After you allow it,
  it shows in the list.
- An administrator can list and revoke the apps of a user under
  `/api/v1/users/<name>/oauth/grants`.
- A user delete revokes the apps of that user, as it revokes the keys.

See [OAuth consent and connected apps](mcp-oauth-consent.md) for the rules of a grant.

## Open event streams

An event stream checks its key every 15 seconds. This applies to a key in the
`Authorization` header and to a stream ticket that the key made. The stream
closes when the check refuses the key:

- After a revoke, the stream closes within 15 seconds on the BFF replica that
  revoked the key. On another replica, it closes within 75 seconds, because
  the validation cache keeps the key for up to 60 seconds.
- After the key expires, the stream closes within 15 seconds.
- After a delete of the owner, the stream closes within about 15 seconds.
- After a change to the groups of the owner, the stream closes within 75 seconds.

A client such as `varroactl` then connects again and gets `401`. When the BFF
cannot read the Kubernetes API, the check keeps the stream open. The next
check reads the key again.

## Delete the owner

Outside `ldap` mode, a key belongs to one `User` object. The key stores the
name and the UID of that object, and each check compares them.

- A user delete from the dashboard, `varroactl delete user`, or the MCP tool
  `delete_user` revokes the keys of that user.
- A `kubectl delete` of a `User` object also revokes its keys. The BFF sees
  the delete and removes them.
- A key of a deleted `User` object stays refused. A new account with the same
  name does not get it.
- An identity provider user gets a new `User` object at the next sign-in after
  a delete. That object has a new UID, so create new keys.
- A key needs the `User` object of its owner. Without one, a create answers
  `409`.
- A key from an earlier Varroa version holds no UID. It works only while the
  `User` object of its owner is older than the key.

The Varroa API refuses the key of a deleted user within 60 seconds, usually
within one second. A Jenkins controller can accept it for 60 seconds.

In `ldap` mode, Varroa keeps no `User` objects. A key that an `ldap` sign-in
creates acts as its stored user name and holds no group.

- A request with such a key can create or rotate a key. The new key is again
  an `ldap` key with the same identity.
- A user delete does not touch such a key. Revoke the key of a person who left
  the directory under `/api/v1/users/<name>/apikeys`. A key that an `ldap` session made stays valid after the deployment changes to another auth mode. It holds no group. Revoke these keys when you change the auth mode.
- A key that an `ldap` fleet made before this version is refused, so rotate it
  or create a new key.

## Use a key with Jenkins

Managed controllers accept a Varroa key as a bearer token and apply the owner's
Jenkins roles:

```bash
curl -sf https://jenkins.example.com/api/json \
  -H "Authorization: Bearer $VARROA_API_KEY"
```

Validated bearer requests do not require a Jenkins CSRF crumb.

## Protect keys

- Create one key per client and purpose.
- Set an expiry for unattended automation.
- Store the full token in a secret manager.
- Log only the prefix.
- Rotate instead of sharing.
- Grant the owner only the required Varroa and Jenkins roles.

For MCP setup, use the canonical procedure in
[Connect an MCP client](../agents/connecting.md).

## Troubleshoot

| Symptom | Check |
|---|---|
| `401` | Complete token value, expiry, rotation, and revocation |
| `401` after the owner account was made again | Create a new key: the key belongs to the earlier `User` object |
| `409` on create | Sign in again, so Varroa makes your `User` object |
| `403` | Owner's Varroa or Jenkins role |
| Group grant is absent | Owner's resolved groups from `/api/v1/me` |
| Revoked key briefly succeeds | Allow for the validation cache interval |
