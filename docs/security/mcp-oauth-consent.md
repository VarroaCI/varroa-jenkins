# OAuth consent and connected apps

An MCP client that signs in with OAuth sends the user to the consent page of the
dashboard. The user allows or denies the client there. Later the user manages the grant
under "Connected apps" on the API keys page. The setup and the protocol are in
[OAuth for MCP clients](mcp-oauth.md).

## Sign-in on the consent page

The consent page needs a session. Without one, it shows the sign-in of the auth mode:

| Auth mode | Sign-in |
|---|---|
| `oidc` | The identity provider sends the browser back to the consent page with its request. |
| `local`, `ldap` | After the sign-in, the consent page loads again with the same request. |
| local accounts beside `oidc` | Either sign-in. |

## Consent page

The consent page, `/oauth/consent?request=<request ID>`, shows each request. It also
shows a request of a client that the user approved before. It shows:

- the name of the client, with one mark:
  - "Verified domain: <host>" for a client with a client ID metadata document;
  - "Configured by your administrator" for a static client;
  - "Unverified: the app named itself" for a client of dynamic registration;
- the account that is signed in;
- the host where Varroa sends the browser back;
- a warning when each redirect URI of the client is a loopback address;
- the access choices.

The page isolates the client name, so a direction control character in the name cannot
reorder the title.

The consent page and the error page do not work inside a frame.

When the page reads a request that holds a decision, it opens the callback. So a
navigation that failed after the decision does not leave the app without an answer.

When the client asks for `mcp:write`, the page offers "Read and change" and "Read only".
"Read only" is selected first. When the client asks for `mcp:read` only, the page
offers "Read only". The roles of the user still limit each call.

The consent page and the error page do not show in a frame. Both send
`Content-Security-Policy: frame-ancestors 'none'` and `X-Frame-Options: DENY`.

## Consent request routes

The consent page calls three routes. Each route needs a session and the binding cookie
of the request. The session comes from the `Authorization` header, or else from the
`varroa_token` cookie. An API key gets 403.

| Method and path | Use |
|---|---|
| `GET /api/v1/oauth/requests/<request ID>` | reads the request |
| `POST /api/v1/oauth/requests/<request ID>/approve` | approves, with `{"nonce","scope"}` |
| `POST /api/v1/oauth/requests/<request ID>/deny` | denies, with `{"nonce"}` |

The first account that reads a request owns it. Another account gets 403 with the code
`wrong_account`. Another browser gets 403 with the code `wrong_browser`. Approve and
deny also need an `Origin` equal to the dashboard origin, and the request must be
pending.

| State | Meaning |
|---|---|
| `pending` | Nobody decided. |
| `approved`, `denied` | The user decided. The callback did not run. |
| `consuming` | The callback runs. |
| `used` | The callback is complete. |
| `expired` | The 10 minutes of the request ended. |

When the store removes an expired request, each route answers 404.

## Approval and the account

Approval follows the rule of API key creation.

- An OIDC session and a local account session need the User object of the account.
  When it does not exist, approve answers 409 with the code `no_user_object`. Sign out
  and sign in again.
- A local account session also needs the UID of its User object. A session of an
  account that was deleted and created again gets 403 with the code `session_stale`.
  Sign out and sign in again.
- An LDAP session approves with no User object. Its grant has the identity of the
  session and no group. The grant stays valid after a change of the auth mode, until it
  expires or is revoked. An LDAP API key follows the same rule.
- In `ldap` mode, a local session from before the mode change gets 401.
- An account with 50 live grants gets 409 with the code `grant_limit`.

## Grants and clients

| Method and path | Use |
|---|---|
| `GET /api/v1/me/oauth/grants` | lists your live grants |
| `DELETE /api/v1/me/oauth/grants/<grant ID>` | revokes one of your grants |
| `GET /api/v1/users/<name>/oauth/grants` | lists the live grants of a user (administrator) |
| `DELETE /api/v1/users/<name>/oauth/grants/<grant ID>` | revokes a grant of a user (administrator) |
| `GET /api/v1/oauth/clients` | lists the clients (administrator) |
| `DELETE /api/v1/oauth/clients/<key>` | deletes a client and revokes its grants (administrator) |

With OAuth off, each route answers 404.

A grant list holds no token and no token hash. A session or an API key reads the
grants of its own user. An LDAP session and an LDAP API key read the LDAP grants of
their user name. For an administrator, `<name>` selects grants as it selects API keys:
the grants of `local:<name>` for a local account beside OIDC, and the LDAP grants of the
bare name in each auth mode. For an IdP user, name the preferred username, in each auth mode. When a local account and an IdP user have the same name, the list holds the grants of both. The client
key is the first 32 hex characters of the SHA-256 of the client ID.

A client delete depends on the kind of client:

- A dynamic client gets a tombstone. Each token of the client stops, and the client
  gets no new grant.
- A client with a client ID metadata document loses its grants. Varroa stores no
  record of it.
- A static client answers 409 with the code `static_client`. Remove the client from
  `auth.mcp.oauth.staticClients`.

## Revocation

Each BFF replica gets each revocation at once on the NATS subject
`bff.oauth.revoked`. A replica that misses the message refuses the token after 60
seconds at most.

A user delete revokes each grant of that user, on each delete path: the dashboard,
`varroactl`, the MCP tool `delete_user`, and `kubectl delete`. An LDAP grant belongs to
no `User` object, so it stays. A client delete revokes each grant of the client.

When the identity provider disables a user, each grant of the user stays valid until it
expires or you revoke it, as an API key does. Delete the `User` object to revoke the
grants at once.

When a revocation loses its write five times, the route answers 503 with
`{"error":"temporarily_unavailable"}`, and the grant does not change. Send the request
again. A user delete then also answers 503. A client delete keeps its tombstone, and a
repeat of the request revokes the other grants.

## Events

The activity feed shows `oauth.grant.created` when a user connects an app, and
`oauth.grant.revoked` when a grant ends. A revoked event names the account that revoked
the grant. When Varroa revoked it, for example after a reuse or a user delete, the event
names Varroa. The reason of the event is `user`, `admin`, `client`, `reuse`,
`code-reuse`, `user-deleted`, or `client-deleted`.
