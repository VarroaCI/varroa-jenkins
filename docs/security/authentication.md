# Configure authentication

Set `auth.mode` in Helm values.

| Mode | Identity source | Groups |
|---|---|---|
| `oidc` | OIDC issuer, directly or through Dex | Configured token claim |
| `ldap` | LDAP directory | LDAP group search |
| `local` | Varroa `User` resources | Varroa groups |

The chart refuses any other `auth.mode` value. The BFF does not start without the settings of its mode. It then logs one Error line that names the missing setting.

Configure authorization with [Varroa RBAC](varroa-rbac.md).

## Use direct OIDC

```yaml
auth:
  mode: oidc
  cookieDomain: .varroa.example.com
  dashboardUrl: https://app.varroa.example.com
  oidc:
    issuer: https://login.example.com/
    clientId: varroa-dashboard
    clientSecret: <client-secret>
    redirectUrl: https://app.varroa.example.com/api/v1/callback
    scopes: openid,profile,email,groups
    userClaim: preferred_username,sub
    groupClaim: groups
dex:
  enabled: false
```

Register the exact redirect URL with the provider. `dashboardUrl` must be an
absolute HTTPS origin. Check the username and groups in `/api/v1/me`.

Set `oidc.issuer` when `dex.enabled` is `false`. The chart refuses to render a release in `oidc` mode without an issuer.

## Map token claims to users and groups

`oidc.userClaim` and `oidc.groupClaim` name the ID token claims that Varroa reads.
Each setting takes a comma-separated list of claim names.

- Varroa reads each named claim from the ID token. Names match literally.
- A group claim holds a JSON array of strings or one string. Each value is one group name.
- Varroa does not split a string. A value with a comma or a space stays one group name.
- Other claim shapes are ignored.
- Nested claims are not read. `realm_access.roles` does not work. In Keycloak, add a
  protocol mapper that writes the roles to a top-level claim, and name that claim.
- A user claim can be any top-level string claim.
- Keep `preferred_username` or `sub` in `userClaim`. Other credentials do not carry
  custom claims. Each credential type sets these fields:
  - Local and LDAP session tokens set `sub`, `preferred_username`, `email`, `name`,
    and `groups`. A local session token also sets `varroa_uid` and `varroa_pwd_at`.
  - An API key sets the stored `subject`, `preferred_username`, `email`, `name`, and
    the owner's groups.
  - A schedule credential sets all four identity fields to the schedule subject. It
    carries no groups.
- A token whose subject, standard user claim, or configured user claim starts with
  `local:` is refused. The check ignores surrounding space and letter case. The
  prefix is reserved for local accounts.
- Group values from an IdP token are not checked for the prefix. Group subjects use
  a separate key kind, so a group value cannot match a user binding.
- The same claim names apply to the dashboard. On a Jenkins controller, a binding
  on a configured custom claim value reaches the cell too. The operator reads the
  value from the person's `User` object, which stores it at sign-in. Only a string
  claim counts. The `name` claim never names a principal.
- When you delete a user from the dashboard, from `varroactl delete user`, or with the MCP tool `delete_user`, Varroa removes the identifiers from every role binding. It removes the subject, the current and former preferred usernames, the current and former emails, and the current and former custom claim values. A value that another signed-in person now holds stays in the bindings. The delete also revokes the API keys of the user. See [Manage API keys](api-keys.md#delete-the-owner).

For AWS Cognito groups, set the group claim to the Cognito claim name:

```yaml
auth:
  oidc:
    userClaim: preferred_username,sub
    groupClaim: cognito:groups
```

For a provider that writes groups to a `roles` claim:

```yaml
auth:
  oidc:
    userClaim: preferred_username,sub
    groupClaim: roles
```

When a user signs in with no groups, the BFF logs
`user has zero groups in ID token`. Check the group claim name when you see this message.

The BFF sign-in log line holds the user name and the group count, never an email address or a token.

## Use Dex as an OIDC broker

Use Dex when a provider needs a Dex connector.

```yaml
auth:
  mode: oidc
  cookieDomain: .varroa.example.com
  dashboardUrl: https://app.varroa.example.com
  oidc:
    clientId: varroa
    clientSecret: <shared-client-secret>
    redirectUrl: https://app.varroa.example.com/api/v1/callback
dex:
  enabled: true
  config:
    issuer: https://dex.varroa.example.com
    staticClients:
      - id: varroa
        secret: <shared-client-secret>
        redirectURIs:
          - https://app.varroa.example.com/api/v1/callback
```

Add the connector under `dex.config`.

### Connect a Forgejo or Gitea host

Use the Dex `gitea` connector for a Forgejo or Gitea host.
Create an OAuth2 application on the forge.
Set its redirect URI to the Dex callback, `<dex issuer>/callback`.

```yaml
dex:
  config:
    connectors:
      - type: gitea
        id: forgejo
        name: Forgejo
        config:
          baseURL: https://forge.example.com
          clientID: <forge-oauth-client-id>
          clientSecret: <forge-oauth-client-secret>
          redirectURI: https://dex.varroa.example.com/callback
          loadAllGroups: true
          useLoginAsID: true
```

Dex sends one group for each organization, `<org>`, and one for each team, `<org>:<team>`.
A user on no team of an organization gets no group for it.
A `Tenant` or a `VarroaRoleBinding` can bind either string, for example `acme` or `acme:Owners`.
With `useLoginAsID`, the forge login is the user identity.
If the forge does not listen on port 443, add its port to `networkPolicy.dexConnectorEgress.ports`. Pin its addresses in `networkPolicy.dexConnectorEgress.cidrs`.
A forge behind the in-cluster ingress needs [`networkPolicy.ingressControllerEgress`](../install/network-policies.md#hosts-behind-an-in-cluster-ingress).

## Use LDAP

```yaml
auth:
  mode: ldap
  bffUrl: "http://<release>-varroa-bff.<namespace>.svc.cluster.local:8080"
  cookieDomain: .varroa.example.com
  dashboardUrl: https://app.varroa.example.com
dex:
  enabled: false
```

The BFF signs LDAP sessions, so the chart requires `auth.bffUrl`.
Controllers verify the sessions with the BFF keys at that URL.
A change to `ldap` mode ends each session of a local account.
The dashboard refuses such a session at once, and each controller refuses it within 30 seconds.

Set these BFF environment variables:

| Setting | Variable |
|---|---|
| Server | `VARROA_LDAP_URL` |
| Direct bind | `VARROA_LDAP_BIND_DN_TEMPLATE` |
| User search base | `VARROA_LDAP_USER_SEARCH_BASE` |
| User search filter | `VARROA_LDAP_USER_SEARCH_FILTER`, default `(uid=%s)` |
| Email attribute | `VARROA_LDAP_USER_EMAIL_ATTR`, default `mail` |
| Display name | `VARROA_LDAP_USER_NAME_ATTR`, default `cn` |
| Service account DN | `VARROA_LDAP_SERVICE_ACCOUNT_DN` |
| Service account password | `VARROA_LDAP_SERVICE_ACCOUNT_PASSWORD` |

| Group setting | Variable |
|---|---|
| Group search base | `VARROA_LDAP_GROUP_SEARCH_BASE` |
| Group search filter | `VARROA_LDAP_GROUP_SEARCH_FILTER`, default `(member=%s)` |
| Group name attribute | `VARROA_LDAP_GROUP_NAME_ATTR`, default `cn` |
| CA bundle path | `VARROA_LDAP_CA_CERT_FILE` |

Store bind credentials in a Secret and prefer LDAPS.

## Use local authentication

```yaml
auth:
  mode: local
  bffUrl: "http://<release>-varroa-bff.<namespace>.svc.cluster.local:8080"
  cookieDomain: .varroa.example.com
  dashboardUrl: https://app.varroa.example.com
dex:
  enabled: false
```

The chart requires `auth.bffUrl` in this mode.
Create users through the dashboard or users API.
The API refuses a name that already exists with 409. Use an update to change an existing user.
The MCP tool `create_user` also needs a password. It does not set group membership. Change group membership with the group update tool, in the dashboard, or through the groups API.
The MCP tool `update_user` acts only on a local account in the operator namespace. The MCP tool `delete_user` acts only in the operator namespace.

The operator creates the first admin from the Secret `varroa-admin-credentials`.
A new Secret adds its user to the `varroa-admins` group and to the `varroa-admin-bootstrap` role binding.
Other members and subjects of both objects stay.

## Add local accounts beside OIDC

Keep `auth.mode: oidc` and declare the accounts:

```yaml
auth:
  mode: oidc
  bffUrl: "http://<release>-varroa-bff.<namespace>.svc.cluster.local:8080"
  localAccounts:
    enabled: true
---
apiVersion: varroa.dev/v1alpha1
kind: User
metadata:
  name: rescue
  namespace: varroa-system
  labels:
    varroa.dev/managed-by: local
spec:
  purpose: break-glass   # or service
  password: <initial-password>
```

An account needs `purpose` and signs in as `local:<name>`. The profile page shows such a session as `via local account`.
Each sign-in writes an `auth.local.login` event. A failed attempt on a declared
account writes `auth.local.login_failed`. An unknown name writes no event.
A password set on a local account writes a `user.password_set` event. An admin set and a self-service change both write it. The event does not carry the password.
A REST or MCP create or delete of a group writes a `group.created` or `group.deleted` event.

## Change or delete a local account

The BFF checks the `User` object and the groups of a local session on each request.
It reads them from its watch cache, so a change applies in about one second.

- A deleted account loses its sessions. The session holds the UID of the `User` object, so an account created again with the same name does not get the old sessions.
- A group change applies to the next request. An open event stream closes within 15 seconds, and the dashboard opens it again.
- Beside OIDC, an account without `purpose` loses its sessions.
- A password change ends every session of the earlier password. Open event streams of those sessions close within 15 seconds.
- A self-service change keeps the session that made it. The response carries a new session token for that session, and the dashboard stores it. The token keeps the sign-in time and the expiry.
- An admin set, a `spec.password` change, and a new bootstrap password end every session of the account. When admins set their own password, they keep the session that made the change.
- A session from an earlier Varroa version holds no UID. Sign in again after the upgrade.

Each password write moves `status.credentials.lastChanged` at least one second past the earlier value. A session holds the `lastChanged` second of the password that opened it, in the `varroa_pwd_at` claim. The BFF refuses a session whose second is earlier than the stored second. The rule does not compare clocks, so a clock difference between the BFF and the operator does not change it.

A Jenkins controller asks the BFF about each local session at `/api/v1/auth/session` on `auth.bffUrl`.
The BFF applies every rule of this section there.
The controller keeps each answer for at most 30 seconds. So a deleted account, a group change, and a password change apply in Jenkins within about 30 seconds.
While the BFF does not answer, a controller refuses a local session after its last answer expires. The browser then goes to the sign-in page.
The controller keeps a failed check for 5 seconds, so it does not ask a BFF that does not answer on each request.
The controller sends the session token to `auth.bffUrl`. The operator gives each controller that value as `VARROA_LOCAL_ISSUER`. With an `http` URL, the token crosses the cluster network as clear text, so use `https` when that network is not trusted.
This applies in `local` mode and to local accounts beside OIDC.

Limits: a break-glass grant is a separate token that the controller does not check with the BFF. It stays valid for at most 1 hour.
An OIDC session keeps its offline check on the controller.
In `ldap` mode, a session keeps the directory groups of its sign-in for 8 hours.

## Configure controller SSO safely

The `varroa_token` browser cookie is shared with controller hosts through
`auth.cookieDomain`. Choose the narrowest parent domain containing only Varroa
and managed Jenkins hosts. Use TLS on every host. Host no untrusted applications
under that domain.

A controller checks the cookie on each request.
It writes the Jenkins user record and logs one sign-in line after each Jenkins start.
It writes them again only when the name, the email, or the groups change.
The controller can also repeat both after it clears its profile cache at 4096 users.
The line holds the user name and the group count only.
In the controller log, a user name with an `@` appears as `[redacted]`.
The log names the Jenkins user id, which is the `sub` claim when the identity provider sends no user name.
A full name edited in Jenkins stays until the next cookie request that rewrites the record: after a profile change, a profile cache clear at 4096 users, or a Jenkins restart.

Helm creates and keeps the shared OIDC state secret unless
`auth.oidc.stateSecret` is set.

The dashboard also writes the `varroa-theme` and `varroa-accent` cookies to this domain. They hold only a theme name and an accent name. The wake page of a hibernated controller reads them. The Varroa theme for Jenkins reads the `varroa-theme` cookie.

Controllers must reach the discovery and JWKS endpoints of each issuer.
With local accounts, they must also reach `/api/v1/auth/session` on `auth.bffUrl`.
A member cluster has no BFF, so set its `auth.bffUrl` to the public dashboard origin.

## Return to a page after the sign-in

A dashboard page that needs a session shows the sign-in in place.

- In OIDC mode, the sign-in sends the path and the query of the page to the BFF. After the identity provider sign-in, the browser opens that page with its query.
- In local and LDAP mode, and for a local account beside OIDC, the page loads again after the sign-in.
- A sign-in on `/login` opens the dashboard root, `/`.
- The dashboard does not go to an address that it reads from the URL. A path that starts with `//` or `/\` returns to `/`.

When you cancel the sign-in at the identity provider, or the provider refuses it, the browser opens `/login`. The page shows the reason as a fixed message. It never shows text from the provider.

- When the sign-in started on a dashboard page, `/login` keeps the path and the query of that page. The next SSO sign-in opens that page again.
- A local account sign-in on `/login` opens `/`.
- A Jenkins URL on another host is not kept. The next sign-in opens `/`.
- A sign-in that takes more than five minutes at the identity provider also opens `/login`. That page shows no reason and keeps no return page.

## End of a session

A dashboard session ends at the expiry of its session token.

- An OIDC session uses the `exp` claim of the ID token from the identity provider. The browser drops the `varroa_token` cookie after 24 hours, and that also ends the session. The session ends at the earlier of the two times. An identity provider that gives a short ID token lifetime, for example 5 minutes, gives a session of that length.
- A local or LDAP session expires 8 hours after the sign-in.

The dashboard does not renew a session. After the expiry, each request gets `401`, and the dashboard shows the sign-in page.

An open event stream closes at the `exp` time of the session token that opened it. The dashboard then asks for a new stream ticket. That request gets `401`, and the dashboard shows the sign-in page.

## Open a Jenkins URL without a session

A Jenkins controller sends a browser without a valid session to the dashboard path `/api/v1/login`.
The `state` query parameter holds the Jenkins URL.

- In OIDC mode, the dashboard starts the identity provider sign-in. After the sign-in, the browser opens the Jenkins URL.
- In local and LDAP mode, the browser opens the dashboard sign-in page.
- The browser returns only to the dashboard host or to a host under `auth.cookieDomain`. Any other URL returns it to the dashboard.
- To open a controller with a local account beside OIDC, sign in on the dashboard first.
- When the dashboard accepts the session but the controller refuses it, the dashboard shows a page that says so.

A controller on a member cluster refuses a local account by default.
It accepts one when the member release sets `auth.localAccounts.enabled` and the same `auth.bffUrl` as the core.

## Credentials of the MCP endpoint

`/api/v1/mcp` refuses each session credential. It refuses the session cookie,
a session token in the `Authorization` header, and a schedule token. Use an
OAuth access token, an API key, or a Tenant agent token. An MCP client gets an
OAuth access token after you approve it on the consent page. See
[Credentials and origins](../agents/connecting.md#credentials-and-origins) and
[OAuth for MCP clients](mcp-oauth.md).

## Troubleshoot

| Symptom | Check |
|---|---|
| Login loop | Redirect URL, dashboard URL, TLS, and cookie domain |
| Jenkins is anonymous | Cookie coverage and TLS |
| Group binding fails | Resolved claims or LDAP groups in `/api/v1/me` |
| One replica fails callback | Shared state secret |
| Jenkins shows "Jenkins did not accept your session" | Local accounts on the member release, cookie domain, and controller issuer |
| The BFF pod restarts, and its log holds `invalid auth configuration` | The setting that the log line names |
