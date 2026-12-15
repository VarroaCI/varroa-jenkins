# OAuth for MCP clients

An MCP client can sign in to Varroa with OAuth. The user approves the client in the
dashboard. The client then gets an access token for the MCP endpoint, `/api/v1/mcp`.
The token acts with the identity and the roles of the user who approved it.

## On by default

OAuth is on by default: `auth.mcp.oauth.enabled` is `true`. Dynamic client registration
and client ID metadata documents are on too. OAuth takes effect only under the
conditions of [When OAuth takes effect](#when-oauth-takes-effect).

An upgrade from a release with OAuth off has these effects:

- With `networkPolicy.enabled: true`, the render fails until you set
  `networkPolicy.clientMetadataEgress.cidrs`, or turn off client ID metadata documents.
  See [network policies](../install/network-policies.md#client-id-metadata-documents).
- With an external NATS server, the `bff` user needs the grants of [NATS](#nats) before
  the upgrade. Without them, a new BFF pod cannot open the OAuth store and does not
  start. The old pods keep serving.
- With the NATS server of the chart, the NATS pods load the new `bff` grants some
  seconds after the upgrade. A BFF pod that starts before that tries again for up to
  90 seconds. During this time, it logs `nats permission violation` at level Error and
  `the MCP OAuth store is not ready; trying again` at level Warn.

To keep OAuth off, set `auth.mcp.oauth.enabled: false`. See
[Turn OAuth off](#turn-oauth-off).

## When OAuth takes effect

OAuth takes effect only when all of these conditions are true:

- `auth.mcp.oauth.enabled` is `true`.
- The full value of `auth.dashboardUrl` is an `https` origin, or an `http` origin on a
  loopback host.
- The BFF has an authentication provider. In `oidc` mode, this needs an OIDC issuer.

An `https` origin is `https://`, a DNS host name, an optional port from 1 to 65535, and
an optional final `/`. An `http` origin on a loopback host uses `localhost`,
`127.0.0.1`, or `[::1]`, with the same optional port and final `/`. The compare ignores
the case of the letters.

| `auth.dashboardUrl` | OAuth |
|---|---|
| `https://app.example.com`, `https://app.example.com/`, `https://APP.example.com:8443` | on |
| `http://localhost:3000`, `http://127.0.0.1`, `http://[::1]:8080/` | on |
| `https://app.example.com/path`, `https://app.example.com?x`, `https://user@app.example.com` | off |
| `https://app_x.example.com`, `https://a.example:0`, `https://a.example:080` | off |
| `http://app.example.com`, `http://127.0.0.2`, `ftp://app.example.com`, empty | off |

When `enabled` is `true` and a condition is false, OAuth stays off. The BFF writes the
line `MCP OAuth is off` one time at start, at level Warn. Its `reason` names the
condition:

- `auth.dashboardUrl must be an https origin, or an http origin on a loopback host`
- `the BFF has no authentication provider`

The release notes of `helm install` and `helm upgrade` show the dashboard URL case:

```text
MCP OAuth is off: auth.dashboardUrl must be an https origin, or an http origin on a loopback host. The OAuth issuer is the dashboard origin.
```

The chart cannot see the provider case, so the release notes do not show it. With
`enabled: true`, the BFF NATS user gets the OAuth grants also when OAuth stays off. An
unused grant does no harm.

## Issuer and resource

The OAuth issuer is the dashboard URL without its final `/`. The MCP endpoint is the
one protected resource. Its name is `<issuer>/api/v1/mcp`.

A client can send the resource with an upper-case host or with a final `/`. Varroa
accepts these forms. Another path, host, or port, a query, and a fragment are refused
with `invalid_target`.

## Metadata documents

`GET /.well-known/oauth-protected-resource/api/v1/mcp` and
`GET /.well-known/oauth-protected-resource` give the same document:

```json
{"resource":"<issuer>/api/v1/mcp","authorization_servers":["<issuer>"],
 "scopes_supported":["mcp:read","mcp:write"],"bearer_methods_supported":["header"],
 "resource_name":"Varroa"}
```

`GET /.well-known/oauth-authorization-server` gives this document:

```json
{"issuer":"<issuer>","authorization_endpoint":"<issuer>/api/v1/oauth/authorize",
 "token_endpoint":"<issuer>/api/v1/oauth/token",
 "registration_endpoint":"<issuer>/api/v1/oauth/register",
 "revocation_endpoint":"<issuer>/api/v1/oauth/revoke",
 "response_types_supported":["code"],"response_modes_supported":["query"],
 "grant_types_supported":["authorization_code","refresh_token"],
 "token_endpoint_auth_methods_supported":["none"],
 "revocation_endpoint_auth_methods_supported":["none"],
 "code_challenge_methods_supported":["S256"],
 "scopes_supported":["mcp:read","mcp:write","offline_access"],
 "authorization_response_iss_parameter_supported":true,
 "client_id_metadata_document_supported":true}
```

With `dynamicRegistration.enabled: false`, the document has no `registration_endpoint`.
With `clientMetadataDocuments.enabled: false`, it has no
`client_id_metadata_document_supported`.

Both documents send `Access-Control-Allow-Origin: *` and `Cache-Control: no-store`.
With OAuth off, both documents answer 404.

## Routes

| Method and path | Use |
|---|---|
| `GET /api/v1/oauth/authorize` | starts a sign-in in the browser |
| `GET /api/v1/oauth/authorize/<request ID>` | the callback after the decision |
| `POST /api/v1/oauth/token` | redeems a code, or rotates a refresh token |
| `POST /api/v1/oauth/revoke` | revokes the grant of a token |
| `POST /api/v1/oauth/register` | registers a client (dynamic client registration) |

Each other method on these paths answers 405. With OAuth off, each path answers 404.

The token, revoke, and registration routes accept a browser call only from the dashboard
origin or from an origin in `auth.mcp.oauth.allowedOrigins`. Another `Origin` gets 403. A CORS
preflight with the method `POST` gets 204. No answer allows credentials.

## Sign-in flow

1. The client opens `<issuer>/api/v1/oauth/authorize` in the browser of the user. The
   request uses PKCE with the method `S256`.
2. Varroa checks the request. A failed check opens the dashboard error page,
   `/oauth/error`, and makes no sign-in request.
3. Varroa sets the binding cookie `varroa_oauth_<request ID>` and opens the consent page,
   `/oauth/consent`. The request and the cookie expire after 10 minutes.
4. The user signs in when necessary. Then the user allows or denies the client on the
   consent page. See [OAuth consent and connected apps](mcp-oauth-consent.md).
5. The browser opens the callback. The callback accepts only the browser that started
   the request and the account that made the decision.
6. Varroa sends the browser back to the client. After an approval, the redirect holds
   `code`, `state`, and `iss`. After a denial, it holds `error=access_denied` and `iss`.

The authorize route makes these checks, in this order:

- The query is at most 4 KiB.
- One BFF replica starts at most 60 new requests in one minute.
- The OAuth store has space for a new request.
- `response_mode` is absent or `query`.
- Varroa knows the client.
- The redirect URI matches a registered redirect URI of the client.

Before Varroa sends the code, it reads the User object of the approver again. When the
object is gone or has a new UID, Varroa revokes the new grant. The client gets no code.

One user can have at most 50 live grants. The callback refuses a new grant above this
limit.

## Error page codes

A failed sign-in sends the browser to `/oauth/error?code=<code>`. No text from the
request reaches this page.

| Code | Cause | Text on the page |
|---|---|---|
| `invalid_client` | Varroa does not know the client. | "This app's registration is gone. Remove the Varroa server from the app and add it again." |
| `invalid_redirect_uri` | The redirect URI does not match a registered redirect URI. | "The app asked to return to an address that it did not register. Varroa stopped the sign-in." |
| `invalid_request` | The query is too long, or `response_mode` is not `query`. | "The sign-in request from the app is not valid. Start the sign-in again in the app." |
| `request_expired` | The sign-in request is gone or expired. | "This sign-in request expired. Start the sign-in again in the app." |
| `request_used` | The sign-in request is complete. | "This sign-in request is already complete. Return to the app." |
| `wrong_browser` | The callback came from another browser. | "This sign-in request started in another browser. Start the sign-in again in the app, in this browser." |
| `wrong_account` | The callback came from another account. | "Another account approved this sign-in request. Start the sign-in again in the app." |
| `temporarily_unavailable` | The rate limit, a full store, or a store fault stopped the request. | "Varroa cannot complete the sign-in now. Try again in a minute." |
| `account_removed` | The User object of the approver is gone. | "Your account no longer exists. Ask an administrator." |
| `grant_limit` | The user has 50 live grants. | "You have 50 connected apps. Revoke one on the API keys page, then try again." |
| `server_error` | Each other error, and an unknown code. | "The sign-in failed. Start the sign-in again in the app." |

## Tokens

| Item | Form | Life |
|---|---|---|
| Code | 43 base64url characters | 60 seconds, one use |
| Access token | `vma_<grant ID>_<43 characters>` | `accessTokenLifetime`, default 1 hour |
| Refresh token | `vmr_<grant ID>_<43 characters>` | rotates at each use; idle `refreshIdleLifetime`, default 30 days |
| Grant | | at most `refreshMaxLifetime`, default 90 days |

Only a client that declares the `refresh_token` grant type gets a refresh token. A
grant without a refresh token ends when its access token expires. Varroa stores no
token in clear text.

**Code redemption.** The token route writes the change of the grant one time, after
the check of the code. The tokens leave the BFF only after that write. When the store
does not answer, the route answers 503 with `{"error":"temporarily_unavailable"}`. The
client can then send the same code again in its 60 seconds. A second use of a code
revokes the grant. A code of an account that is gone gets `invalid_grant`.

**Refresh rotation.** Each refresh gives a new refresh token and replaces the old one.
When the answer of a refresh is lost, the client can send the old token again. For 10
seconds after the rotation, Varroa sends the same answer again. The client must send
the same client ID, scope, and resource; another value gets `invalid_request`. The
checking BFF replica allows 13 seconds by its own clock. With a clock difference of 1
second between replicas, the limit is 14 seconds of real time.

After this window, a second use of a replaced refresh token revokes the grant. Varroa
keeps the last 200 replaced tokens of a grant. An older token gets `invalid_grant` and
revokes nothing.

## Revoke route

`POST /api/v1/oauth/revoke` with `token` and `client_id` revokes the grant of an
access token or of a refresh token of that client:

- A token of another client gets 403.
- An unknown token gets 200 and changes nothing.
- When the store cannot complete the revocation, the route answers 503 with
  `{"error":"temporarily_unavailable"}` and the grant does not change. Send the request
  again.

## MCP endpoint

`/api/v1/mcp` accepts an OAuth access token in the `Authorization: Bearer` header. The
call acts as the user who approved the client, with the roles of that user.

**Token check.** A BFF replica reads the grant of a token from NATS. It refuses a
revoked or expired grant, an expired access token, and a token for another resource.
It refuses a grant of a deleted dynamic client. It refuses a grant whose User object
is gone or has another UID. A role change reaches the token within 60 seconds. When
NATS does not answer, the endpoint answers 503 with `Retry-After: 2`. The token stays
valid, so send the request again. A token check that takes more than 30 seconds answers 503.

**Cache.** A replica keeps a checked token for at most 60 seconds after its read of
the grant. The entry never lives past the expiry of the token or of the grant. A
revocation sends a message to each replica, and each replica drops its cached tokens of the grant at once. A replica that misses the message refuses the token at most 60 seconds after its last read of the grant.

**Challenge.** With OAuth on, each 401 of `/api/v1/mcp` holds a `WWW-Authenticate`
header. An MCP client reads it and starts the sign-in. `<R>` is
`<issuer>/.well-known/oauth-protected-resource/api/v1/mcp`.

| Request | `WWW-Authenticate` |
|---|---|
| No bearer token | `Bearer resource_metadata="<R>", scope="mcp:write"` |
| A refused token | `Bearer error="invalid_token", error_description="The access token is not valid.", resource_metadata="<R>", scope="mcp:write"` |
| A session JWT or a schedule token | `Bearer error="invalid_token", error_description="Use an OAuth access token or an API key.", resource_metadata="<R>", scope="mcp:write"` |

With OAuth off, no answer holds the header. A 503 and an `Origin` refusal never hold it.

**Read-only grant.** A grant without `mcp:write` lists only the read tools. The list
holds no write tool and no Jenkins proxy tool (`call_jenkins_tool`). On protocol
2026-07-28 or later, a call to a write tool gets 403 with
`{"error":"insufficient scope"}` and this header:
`Bearer error="insufficient_scope", scope="mcp:write", resource_metadata="<R>", error_description="This grant holds mcp:read."`
On an earlier protocol, the call gets the tool error "insufficient scope: this grant
holds mcp:read". Varroa sends no request to Jenkins for such a call.

## Static clients

An administrator can configure a client in `auth.mcp.oauth.staticClients`:

```yaml
auth:
  mcp:
    oauth:
      staticClients:
        - clientId: ops-cli
          clientName: Ops CLI
          redirectUris:
            - http://127.0.0.1/callback
          grantTypes: [authorization_code, refresh_token]
```

`grantTypes` is optional. When it is absent, the client gets `authorization_code` and
`refresh_token`.

The BFF checks each static client at start. An empty or repeated `clientId`, an unknown
grant type, and a redirect URI that fails the rules below stop the BFF. The log names the
client.

When an administrator removes a static client, each access token of that client stays valid
until it expires, at most the access token lifetime. A refresh fails at once. Revoke the
grants of the client to stop them sooner.

## Dynamic client registration

A client can register itself with `POST /api/v1/oauth/register` (RFC 7591). The request
needs no credential. Registration is on by default while OAuth is on.

```json
{"client_name":"My tool","redirect_uris":["http://127.0.0.1/callback"],
 "grant_types":["authorization_code","refresh_token"]}
```

The answer is 201 with `client_id`, `client_id_issued_at`, `client_name`,
`redirect_uris`, `grant_types`, `response_types`, and `token_endpoint_auth_method`. The
client ID is `dcr_` and 26 characters. The client is public: it gets no secret and no
registration access token. Varroa ignores each other field and does not store it.
Without `grant_types`, the client gets `authorization_code` only, so it gets no refresh
token.

| Check | Answer |
|---|---|
| More than `perMinute` registrations on one BFF replica | 429 with `Retry-After: 2` |
| `maxPending` pending clients, or a full store | 503, `registration capacity reached` |
| A body over 32 KiB, or not a JSON object | 400 `invalid_client_metadata` |
| `token_endpoint_auth_method` other than `none` | 400 `invalid_client_metadata` |
| `grant_types` other than `authorization_code` and `refresh_token`, no `authorization_code`, or `response_types` other than `["code"]` | 400 `invalid_client_metadata` |
| No `redirect_uris`, more than 10, or one that fails the redirect rules | 400 `invalid_redirect_uri` |
| No `client_name`, more than 100 characters, or a control or format character | 400 `invalid_client_metadata` |
| A client record of more than 22 KiB | 400 `invalid_client_metadata` |

A new client is pending. A pending client that no user approves expires 24 hours after
its registration. The first approval makes the client active. An active client expires
30 days after its last recorded use. Varroa records a use at most once a day. The consent
page shows a dynamic client as "Unverified: the app named itself", because the client chose its own
name. A format character is a character of Unicode category Cf, such as U+202E, which
changes the order of the text.

The routes of RFC 7592 below `/api/v1/oauth/register/` do not exist.

To turn off registration, set `auth.mcp.oauth.dynamicRegistration.enabled: false`. The
route then answers 404, and the metadata document has no `registration_endpoint`. A
client that registered before keeps working.

## Client ID metadata documents

A client can use an `https` URL as its client ID. Varroa fetches the JSON document at
that URL and reads the client from it. The consent page shows the host of the URL as the
verified domain of the client. This method is on by default while OAuth is on.

```json
{"client_id":"https://tool.example.com/oauth/client.json","client_name":"My tool",
 "redirect_uris":["http://127.0.0.1/callback"],
 "grant_types":["authorization_code","refresh_token"]}
```

**The URL.** The URL uses `https`, a DNS host name, and port 443 or no port. It has a
path other than `/`. It has no fragment, no userinfo, no `.` or `..` segment, and at most
2048 bytes. An IP address is not a DNS host name. When `allowedHosts` is not empty, the
host must be in that list.

**The document.** `client_id` equals the URL exactly. `client_name` holds 1 to 100
characters, no control character, and no format character. `redirect_uris` holds 1 to
10 URIs that pass the redirect rules. `response_types` is absent or `["code"]`.
Varroa reads `authorization_code` and `refresh_token` from `grant_types` and ignores each
other value. A list with no `authorization_code` is refused. Without `grant_types`, the
client gets `authorization_code` only.
`token_endpoint_auth_method` is absent or `none`. Varroa ignores each other field.

**The fetch.** Varroa sends `GET` with `Accept: application/json`. It uses no proxy and
follows no redirect. It accepts only status 200, the content type `application/json`,
and a body of at most 16 KiB. The fetch ends after 5 seconds in total. One BFF replica
starts at most 60 new fetches a minute. It runs at most 8 fetches at once and holds at
most 32 more in a queue. A sign-in above these limits gets `temporarily_unavailable`.
A document from the cache counts toward no limit. A failed fetch makes the client
unknown, and the sign-in gets `invalid_client`.

**The cache.** Each BFF replica keeps at most 1000 documents. The life of a document
comes from `Cache-Control: max-age`, from 5 minutes to 24 hours. `no-store` and
`no-cache` give 5 minutes. No header gives 1 hour. A failed fetch is kept for 60
seconds. A change to a document takes effect when its cache life ends.

**The addresses.** The fetch dials only port 443. It resolves the host as an absolute DNS
name, so the search domains of the pod do not apply. It checks each address that it
dials, after DNS, and refuses these addresses:

- IPv4: 0.0.0.0/8, 10.0.0.0/8, 100.64.0.0/10, 127.0.0.0/8, 169.254.0.0/16 (this holds
  the cloud metadata address 169.254.169.254), 172.16.0.0/12, 192.0.0.0/24, 192.0.2.0/24,
  192.31.196.0/24, 192.52.193.0/24, 192.88.99.0/24, 192.168.0.0/16, 192.175.48.0/24,
  198.18.0.0/15, 198.51.100.0/24, 203.0.113.0/24, 224.0.0.0/4, and 240.0.0.0/4.
- IPv6: each address outside 2000::/3, and 2001::/23, 2001:db8::/32, 2002::/16, and
  3fff::/20. An IPv4-mapped IPv6 address gets the IPv4 rules.
- Each CIDR in `deniedCidrs`.

When the pod or service ranges of your cluster are public addresses, add them to
`deniedCidrs`. Any caller can make a BFF replica fetch a public URL, at most 60 new URLs
a minute. When a service trusts the egress address of the BFF, set `allowedHosts` or turn
off this method.

With `networkPolicy.enabled: true`, the BFF also needs an egress rule for the fetch. See
[network policies](../install/network-policies.md#client-id-metadata-documents).

To turn off this method, set `auth.mcp.oauth.clientMetadataDocuments.enabled: false`. A
client ID that is an `https` URL is then unknown. Static clients and dynamic clients
still sign in.

## Redirect URI rules

One rule applies to each kind of client.

| Redirect URI | Accepted | Match at sign-in |
|---|---|---|
| `https://` with a host | yes | exact |
| `http://127.0.0.1`, `http://[::1]`, or `http://localhost` | yes | same scheme, host, path, and query; any port |
| `http://` to another host | no | |
| a scheme in `auth.mcp.oauth.extraRedirectSchemes` | yes | exact |
| another scheme, a fragment, userinfo, or more than 2048 bytes | no | |

`extraRedirectSchemes` holds scheme names with no `://`, such as `com.example.app`.

The host holds only ASCII letters, digits, hyphens, and dots, or is an IP address with no zone.

## Values

| Value below `auth.mcp.oauth` | Default | BFF environment variable |
|---|---|---|
| `enabled` | `true` | `VARROA_MCP_OAUTH_ENABLED` |
| `allowedOrigins` | `[]` | `VARROA_MCP_ALLOWED_ORIGINS` (comma list) |
| `clientMetadataDocuments.enabled` | `true` | `VARROA_MCP_OAUTH_CIMD_ENABLED` |
| `clientMetadataDocuments.allowedHosts` | `[]` | `VARROA_MCP_OAUTH_CIMD_ALLOWED_HOSTS` (comma list) |
| `clientMetadataDocuments.deniedCidrs` | `[]` | `VARROA_MCP_OAUTH_CIMD_DENIED_CIDRS` (comma list) |
| `dynamicRegistration.enabled` | `true` | `VARROA_MCP_OAUTH_DCR_ENABLED` |
| `dynamicRegistration.perMinute` | `30` | `VARROA_MCP_OAUTH_DCR_RATE` |
| `dynamicRegistration.maxPending` | `500` | `VARROA_MCP_OAUTH_DCR_MAX_PENDING` |
| `staticClients` | `[]` | `VARROA_MCP_OAUTH_STATIC_CLIENTS` (JSON) |
| `extraRedirectSchemes` | `[]` | `VARROA_MCP_OAUTH_REDIRECT_SCHEMES` (comma list) |
| `accessTokenLifetime` | `1h` | `VARROA_MCP_OAUTH_ACCESS_TTL` |
| `refreshIdleLifetime` | `720h` | `VARROA_MCP_OAUTH_REFRESH_IDLE_TTL` |
| `refreshMaxLifetime` | `2160h` | `VARROA_MCP_OAUTH_REFRESH_MAX_TTL` |

Set each lifetime to more than 1 minute, because an authorization code lasts 60 seconds.

A lifetime is a Go duration, such as `30m` or `240h`. A value that does not parse stops
the BFF, and the log names the variable. `refreshIdleLifetime` is also the time that
the OAuth store keeps an unused grant.

`perMinute` and `maxPending` are whole numbers of at least 1. A `deniedCidrs` entry is a
CIDR, such as `198.51.99.0/24`.

## NATS

The BFF keeps the OAuth records in four NATS KV buckets: `varroa_oauth_flows`,
`varroa_oauth_grants`, `varroa_oauth_clients`, and `varroa_oauth_pending_clients`. It
creates them at start when OAuth is on.

With `enabled: true`, the default, the chart gives the `bff` NATS user the grants of
the OAuth store. An install with an external NATS server must add the same grants. The
four buckets reserve 1,600 MiB of JetStream file storage on each NATS server. A server
with less free storage refuses them, and the BFF does not start. For each
bucket `<B>`, the user can publish to these subjects:

```text
$KV.<B>.>
$JS.API.STREAM.CREATE.KV_<B>
$JS.API.STREAM.UPDATE.KV_<B>
$JS.API.STREAM.INFO.KV_<B>
$JS.API.STREAM.MSG.GET.KV_<B>
$JS.API.DIRECT.GET.KV_<B>
$JS.API.DIRECT.GET.KV_<B>.>
$JS.API.CONSUMER.CREATE.KV_<B>
$JS.API.CONSUMER.CREATE.KV_<B>.>
$JS.API.CONSUMER.DELETE.KV_<B>.>
$JS.FC.KV_<B>.>
```

The user can also publish to and subscribe to `bff.oauth.revoked`. Replies arrive on
the `_INBOX_bff.>` grant that the BFF has already. No grant permits a stream delete, a
stream purge, or a message delete.

Without the grant on `bff.oauth.revoked`, the BFF starts and logs a permission error of NATS. A revocation then reaches only the replica that made it, and each other replica refuses the token within 60 seconds.

## Loss of the NATS state

A loss of the JetStream state never makes a revoked token valid again, because each
token needs its grant record. The BFF creates the four buckets again at its next start.
Nothing restores the old records.

| Client or user | Sees | Recovery |
|---|---|---|
| Static client, client with a metadata document | 401 `invalid_token`, then `invalid_grant` | The client signs in again, and the user approves it again. |
| Dynamic client | `/oauth/error?code=invalid_client` | Remove the Varroa server from the app and add it again. |
| User on the consent page | 404 | Start the sign-in again in the app. |
| API key, Tenant agent token, dashboard session | No change | None. |

When the NATS volume is lost and the BFF keeps running, each OAuth request gets 503
until the BFF restarts. Restart the BFF pods.

## Turn OAuth off

Set `auth.mcp.oauth.enabled: false` and upgrade the release. Each route and each
metadata document then answers 404. The buckets stay until their records expire. API
keys keep working.
