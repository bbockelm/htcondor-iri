# Site login, linked identities, and the account directory

Status: design; nothing here is built. It replaces this note's earlier version, which had htcondor-api issue ID tokens and JWT access tokens and keep the identity links. The golang-htcondor side is two notes: [design_notes/IRI_IDENTITY.md](https://github.com/htcondor/golang-htcondor/blob/main/design_notes/IRI_IDENTITY.md) (htcondor-api's login client and `whoami`) and [design_notes/AP_SCIM.md](https://github.com/htcondor/golang-htcondor/blob/main/design_notes/AP_SCIM.md) (the AP's SCIM directory).

Today every caller reaches an account through a mapfile, a project map or a site's mapping service, each kept by an administrator, and nothing stops a suspended user at this server. This note changes that in five parts:

1. **Login with the site account.** Browsers log in through htcondor-api with plain OAuth2: an authorization code, an opaque access token used once to ask htcondor-api's `whoami` who the user is, and nothing kept. htcondor-api issues no ID token and no token for this server.
2. **Links are kept here.** A logged-in user links external identities (CILogon, AmSC Keycards) to their account; this server stores `(issuer, subject) -> account` and maps bearer tokens with it.
3. **Link after login, with fresh proof.** The site account is the anchor. A link needs a fresh login at the external issuer, or a token from it minted minutes ago.
4. **The account directory.** `IRI_ACCOUNT_DIRECTORY = schedd | scim` says where this server reads whether an account is active, and later its projects.
5. **Suspension.** Every request is checked against the directory; a suspended account's sessions, token mints and event streams end.

Examples use `https://ap.example.org` for htcondor-api, which runs on the AP this server fronts.

## What exists today

Verified in the code at the time of writing.

This server:

- Browser login (`webui/login.go`) is the OIDC authorization code flow with PKCE (S256) and a nonce against one `oidc` provider (`IRI_WEB_PROVIDER`). It needs an ID token from the token endpoint, verifies it with `IRI_WEB_CLIENT_ID` as audience, and maps its `(iss, sub)` through the provider's mapfile and mapping service. A login that maps to no account is refused (`unmapped`).
- Web sessions are kept in a file under `IRI_STATE_DIR`. Each session-token mint (`POST /web/api/token`, 5-minute tokens) and each page request at most every 5 minutes maps the login again (`remapCheck`); a login that no longer maps ends. `htcondor-iri web sessions revoke -user` ends every session of an account (`app.iri.web.sessions.revoke`).
- Bearer tokens: `oidc` providers map `(iss, sub)` through `MAPFILE`, then `MAPPING_URL`; `amsc_keycard` providers map the Keycard's `amsc_project_context` through `PROJECT_MAP` (whose `allowed_sub` can refuse), then `MAPPING_URL`. Keycards are also checked against AmSC's revocation list (`REVOCATION_CHECK`) and optionally its userinfo endpoint.
- Mapping-service answers are refused when they name `root` or `condor`; nothing else is reserved.
- This server writes its own htcondordb tables (`iri_incidents`, `iri_events`, `iri_service`, `iri_allocations`, `iri_allocation_changes`, `iri_usage_ledger`, `iri_usage_running`, `iri_metrics`), owned by `condor@$(UID_DOMAIN)`, through `store.Mirror`, whose writes are transactions on one table that can look a key up before writing it.
- `IRI_ACCOUNT_SOURCE = htcondor` reads each account's projects from `IRI_ACCOUNT_PROJECT_MAP`.
- Nothing reads the schedd's user records.

htcondor-api (golang-htcondor):

- It is an OAuth2 authorization server, not an OpenID provider: `openid` yields no ID token, and its access tokens are opaque.
- `GET /api/v1/whoami` answers `{"authenticated": true, "user": "alice"}` for an opaque access token it issued, from the token's grant; a grant holding only `openid` reaches whoami and is refused by every route that reaches HTCondor data.
- Its admin API creates a confidential client with any redirect URI, grant type and scope set.
- Its revocation oracles do not run at code exchange: a user whose record is disabled can still complete a login there.

## 1. Logging in with the site account

### Settings

```
IRI_AUTH_PROVIDERS = site cilogon amsc

IRI_AUTH_site_TYPE = htcondor_api
IRI_AUTH_site_ISSUER = https://ap.example.org

IRI_WEB_ENABLE = true
IRI_WEB_PROVIDER = site
IRI_WEB_CLIENT_ID = <the client htcondor-api's administrator created>
IRI_WEB_CLIENT_SECRET_FILE = /etc/htcondor-iri/site.secret
IRI_WEB_SCOPES = htcondor:whoami
```

- `htcondor_api` is a new provider type. `ISSUER` is htcondor-api's OAuth2 issuer (`HTTP_API_OAUTH2_ISSUER`); the authorization, token and revocation endpoints come from its `/.well-known/oauth-authorization-server` document. `WHOAMI_URL` defaults to `<ISSUER>/api/v1/whoami`. `CA_FILE` and `HTTP_TIMEOUT` are as for `oidc`.
- It authenticates no bearer token: htcondor-api's tokens are opaque and are never accepted at the API. It is a login provider only, and only `IRI_WEB_PROVIDER` may name it. `AUDIENCE`, `MAPFILE`, `MAPPING_URL` and `PROJECT_MAP` are configuration errors on it.
- With an `htcondor_api` web provider, `IRI_WEB_SCOPES` defaults to `htcondor:whoami` and need not contain `openid`. Until htcondor-api has that scope, set `openid`.
- The client is registered in htcondor-api as its note describes: confidential, `authorization_code` only (no refresh token), redirect URI `https://iri.example.org/login/callback`.

### The login

1. `/login` redirects to htcondor-api's authorization endpoint with `state` and PKCE (S256), as today; no nonce, since no ID token comes back.
2. The callback redeems the code (client secret, verifier) and takes `access_token`. A response with a `refresh_token` is accepted and the refresh token discarded.
3. `GET WHOAMI_URL` with that bearer. The answer must be `200` with `authenticated: true` and a `user`. A `user` with `@` is accepted only when the domain is the schedd's `UID_DOMAIN`, and is stripped.
4. The access token is revoked at htcondor-api's revocation endpoint (RFC 7009), best effort; a failure is logged.
5. The account must be a plain account name (a letter or `_`, then up to 63 letters, digits, `_`, `.` or `-`) and not privileged: `root`, `condor`, `IRI_SERVICE_USER`, or a `QUEUE_SUPER_USERS` entry without its `@domain`. `IRI_ADMINS` are not refused. Otherwise the login fails with `unmapped` and a log line naming the reason.
6. The account must be active in the directory (section 4). A suspended account fails with the new login error `suspended`; a directory that cannot answer, with `unavailable`.
7. The session records `Provider = site`, `Issuer` = the issuer, `Subject` = `LocalUser` = the account.

Nothing from htcondor-api is kept: not the access token, not a refresh token. The periodic re-map of such a session calls nothing at htcondor-api; it repeats steps 5 and 6.

The same name and privileged-account checks apply from now on to every mapping-service answer and to every link (section 2).

### An `oidc` web provider still works

A deployment that logs browsers in through CILogon keeps doing so, with its mapfile. Linking (section 2) works from either kind of login; the anchor is whichever account the login maps to.

## 2. Linked identities

### The table

A link is `(issuer, subject) -> account`. `(issuer, subject)` is unique: one external identity belongs to at most one account. An account may hold several links (one person, several institutional identities through CILogon, and an AmSC identity).

### Where a link is used

A link maps bearer tokens from configured providers. The order inside a provider:

| Provider | Order |
|---|---|
| `oidc` | `MAPFILE`, then links, then `MAPPING_URL` |
| `amsc_keycard` | `PROJECT_MAP` (and its `allowed_sub` refusals), then links, then `MAPPING_URL` |

The administrator's explicit word comes first, as today. For a Keycard, a link maps the person to their own account whatever their active project, for every project the project map does not list; with no `PROJECT_MAP`, for every Keycard. The Keycard's project is still the caller's project for `IRI_ACCOUNT_SOURCE`, so what they may charge is unchanged. The link is looked up only after the token passes every other check (signature, issuer, audience, lifetime, and for a Keycard its revocation and userinfo checks).

A provider takes links only with `IRI_AUTH_<p>_LINKS = true` (default `false`), so a deployment turns linking on per issuer. Turning it off stops that issuer's links mapping at once; the rows stay.

### Rules

- **First link wins.** Linking an identity no account holds creates the link. Linking one already linked to the same account refreshes its `VerifiedAt`. Linking one linked to another account is refused, without naming that account; the owner must unlink it first, or an administrator does.
- **Fresh proof** (below) for every link a user makes.
- **The account linking** must be logged in, with a session no older than `IRI_LINK_SESSION_MAX_AGE` (default 900 seconds; an older one is sent through login again), active in the directory, and not privileged.
- **Users list and remove their own links**; administrators list, filter and remove anyone's, and may create a link for an account (an administrator's link needs no proof and is recorded as such).
- **Every link and unlink is audited**: `app.iri.identity.linked`, `app.iri.identity.unlinked` (`Reason`: `user`, `admin`, `provisioned`), and `app.iri.identity.link_refused` (`Reason`: `taken`, `stale`, `verification`, `privileged`, `suspended`, `disabled_provider`). Each carries the issuer, subject, account, provider, how it was proved (`Via`) and the acting account.

### Proving a fresh identity

Two ways, per provider.

**A fresh browser login at the issuer** (`oidc`, and an `amsc_keycard` issuer that offers an authorization-code client):

```
IRI_AUTH_cilogon_LINKS = true
IRI_AUTH_cilogon_LINK_CLIENT_ID = cilogon:/client_id/...
IRI_AUTH_cilogon_LINK_CLIENT_SECRET_FILE = /etc/htcondor-iri/cilogon-link.secret
IRI_AUTH_cilogon_LINK_MAX_AGE = 300
```

1. On the Identities page the user picks the provider. `POST /web/api/identities/link` (CSRF token, same origin) answers the issuer's authorization URL with `scope=openid`, `state`, `nonce`, PKCE S256, `prompt=login` and `max_age=<LINK_MAX_AGE>`. The pending link travels sealed in a cookie bound to the session, as a login does.
2. The callback, `/link/callback` (registered with the issuer), redeems the code and verifies the ID token as a web login does, with `LINK_CLIENT_ID` as audience, plus: `auth_time` present and no earlier than the link's start less the provider's leeway. An issuer that omits `auth_time` is refused unless `LINK_REQUIRE_AUTH_TIME = false`, in which case `iat` stands in.
3. A confirmation page names the provider, the identity (its `sub`, and `email` or `name` when present) and the account: "Link this CILogon identity to `alice`?". Only the confirmation writes the link.

The issuer must give the same `sub` to `LINK_CLIENT_ID` as to the clients whose tokens reach the API (a `public` subject type). CILogon does. A provider whose discovery document lists only `pairwise` is refused at start.

**A token minted minutes ago** (every provider; the only way for an AmSC issuer without a browser client):

1. The user pastes a token on the Identities page; it is sent in the body of `POST /web/api/identities/link-token` (never a URL).
2. The provider verifies it exactly as it verifies a bearer token: signature, issuer, audience, lifetime, and for a Keycard the revocation and userinfo checks. Mapping is not consulted.
3. Freshness: `iat` within `IRI_AUTH_<p>_LINK_TOKEN_MAX_AGE` seconds (default 300), and `auth_time`, when present, no older than the same bound.
4. Audience: one of the provider's `AUDIENCE` values, or, when `IRI_AUTH_<p>_LINK_AUDIENCE` is set, exactly that value. Recommended where the issuer can mint a token for a separate audience (for example `https://iri.example.org/link`): a token minted for the API is then not a link proof, and one minted for linking is refused at the API.
5. Its `jti`, when present, is kept with the link; a `jti` already used for a link is refused.
6. The same confirmation page, then the link.

### Endpoints and commands

| Where | What |
|---|---|
| `GET /web/api/identities` | The session's own links: id, provider, issuer, subject, display claims, `LinkedAt`, `VerifiedAt`, `Via` |
| `POST /web/api/identities/link`, `POST /web/api/identities/link-token`, `/link/callback` | The two proofs |
| `DELETE /web/api/identities/{id}` | Unlink one of the session's own |
| `GET /api/v2/x-htcondor/admin/identities?user=&issuer=` | Administrators (`IRI_ADMINS`): list and filter |
| `POST /api/v2/x-htcondor/admin/identities`, `DELETE /api/v2/x-htcondor/admin/identities/{id}` | Administrators: link for an account, unlink |
| `htcondor-iri identity list`, `link`, `unlink` | The same, from the command line |
| The web interface | An Identities page for users; a column of links on the admin user view |

Web routes need the session's CSRF token and same origin, as logout does. The admin operations go through the shared operation layer ([Admin actions](admin-actions.md)).

### Why this direction

The user logs in with the site account first and then links external identities, not the reverse:

- The site account is what the AP knows: its records, its quotas, its suspension. Anchoring on it means the account is never in question at link time; only the external identity is.
- Users without AmSC or CILogon still log in and use the web interface.
- AmSC may not offer an authorization-code client for browser login; with this direction it never needs one, since a fresh Keycard proves the AmSC identity.

Cost if this is wrong: low. Either order stores the same row, `(issuer, subject) -> account`, so a later change to log in with the external identity and then prove the site account touches only the login and link pages.

## 3. Where links are stored

Recommendation: an htcondordb table, `iri_identity_links`, beside this server's other tables.

| Key | Ad |
|---|---|
| `<issuer> <subject>` | `MyType = "IriIdentityLink"`, `LinkId` (random, shown to users), `Issuer`, `Subject`, `User`, `Provider`, `Via` (`browser`, `token`, `admin`, `provisioned`), `LinkedAt`, `VerifiedAt` (the proof's `auth_time` or `iat`), `ProofJti`, `LinkedBy` (the acting account), `Display` (the proof's `email` and `name`, shown only to the account and administrators) |

- Owned like the others: `HTCONDORDB_TABLE_IRI_IDENTITY_LINKS_OWNER = condor@$(UID_DOMAIN)`. The packaged configuration sets it.
- A link is written in one transaction that looks the key up first: present for another account is `taken`, present for the same account refreshes it. That is what makes "first link wins" hold between server processes.
- Each server process caches lookups for `IRI_LINK_CACHE_TTL` seconds (default 30) and drops its own entries on its own writes. An unlink through another process takes effect here within that time.
- `IRI_STATUS_STORE = memory` keeps links in memory as well, for development.

The alternative is a file under `IRI_STATE_DIR`, as the web sessions are. It needs no htcondordb, but it is per host: two replicas, or a container rescheduled without its volume, would each hold different links, and "first link wins" could not hold between them. Every deployment already writes htcondordb.

## 4. The account directory

```
IRI_ACCOUNT_DIRECTORY = schedd
```

- `schedd` (the default, and the fallback): the schedd's user records, read directly with `QUERY_USERREC_ADS` as the service. It needs nothing from htcondor-api.
- `scim`: the AP's SCIM directory (golang-htcondor `AP_SCIM.md`), read with an htcondor-api API key holding `scim:read`.

```
IRI_ACCOUNT_DIRECTORY = scim
IRI_ACCOUNT_DIRECTORY_URL = https://ap.example.org/scim/v2
IRI_ACCOUNT_DIRECTORY_TOKEN_FILE = /etc/htcondor-iri/scim.token
```

The SCIM Users give `active`, and in multi-AP mode the extension's per-AP state, of which this server reads its own schedd's entry (`IRI_SCHEDD_NAME`). Groups give project membership (section 7).

Both give the same answers about `active`, because the SCIM directory is a façade over the same records: `condor_qusers -disable alice` is `active: false` in both. A differential test holds this (Implementation plan, step 5).

Questions the directory answers, and how each mode answers them:

| Question | `schedd` | `scim` |
|---|---|---|
| Is `alice` active? | Record `User == "alice@<UID_DOMAIN>"`: absent or no `Enabled` is active | `GET /Users?filter=userName eq "alice"`: absent is active; else `active` (multi-AP: this AP's entry) |
| Why not? | `DisableReason` | the extension's `disableReason` |
| Which projects? | not answered; the project map stays | the User's `groups` (section 7) |

`IRI_ACCOUNT_DIRECTORY_REQUIRED = true` also refuses an account with no record at all, for APs that create a record for every user ahead of time. Default `false`: the schedd creates a record at a user's first submit, so absence usually means a new user.

## 5. Suspension

### The check

- Every request whose credential maps to an account is checked, after authentication and before the service mode: API bearer tokens (link-mapped, mapfile-mapped and project-mapped alike), session tokens, `/web/api/*`, `POST /web/api/token`, the event stream, and the admin operations. Public groups are not.
- Answers are cached per account for `IRI_ACCOUNT_DIRECTORY_CACHE_TTL` seconds (default 30). In `schedd` mode one query for every disabled record (`Enabled == false`) refreshes the cache for all accounts at once; in `scim` mode `GET /Users?filter=active eq false` does the same for one AP, and in multi-AP mode, where `active` means enabled on any AP, a per-account lookup (`userName eq`) reads this AP's entry. An account not seen yet is looked up on its first request.
- A suspended account gets `403`:

```json
{
  "type": "https://iri.example.org/problems/account-suspended",
  "title": "Forbidden",
  "status": 403,
  "detail": "The account alice is suspended on ap.example.org: <DisableReason>"
}
```

- Keycards keep their own revocation check, before this one; a revoked Keycard is refused whatever the account's standing.
- `IRI_ACCOUNT_DIRECTORY_CHECK = false` turns the check off.

### When an account becomes suspended

When the cache first sees an account suspended, each server process:

- ends every web session of the account (as `htcondor-iri web sessions revoke -user`);
- closes its open event streams; a stream also re-checks its account every cache interval while open;
- refuses its session-token mints (`POST /web/api/token` answers `403`), and every other request, as above;
- records `app.iri.user.suspended` (`Via` `system`, reason the `DisableReason`). Refused requests are recorded as `app.iri.auth.refused`, reason `suspended`, at most once per account a minute.

Back to active: requests are accepted; ended sessions stay ended (the user logs in again); `app.iri.user.unsuspended` is recorded. Links are kept through a suspension; they map to an account that is refused.

### Failure: fail closed, after a grace period

An answer older than `IRI_ACCOUNT_DIRECTORY_MAX_STALENESS` seconds (default 120), because the directory could not be reached, is not used. Then, and before the first good answer after start (the server waits up to 5 seconds for it before serving), every request the check applies to answers `503` with `Retry-After: 30` and a detail saying the account's standing cannot be confirmed. Public groups are still served.

Fail closed because a schedd this server cannot query also refuses submissions and most changes, so little is lost, while failing open would let a suspended user read through htcondordb during exactly that outage. In `scim` mode, `IRI_ACCOUNT_DIRECTORY_FALLBACK = schedd` (the default) reads the schedd directly when the SCIM directory cannot be reached, so an htcondor-api outage does not become a `503`; `none` turns that off.

### Lag

| Path | How long a suspended account can still act |
|---|---|
| Any request to this server | One cache interval (30 s) after the record changes |
| Web sessions, event streams | Ended at that interval |
| Session tokens (5 min), Keycards, CILogon tokens | Refused at each use by the same check |
| Logins | Refused at login (section 1, step 6) |

## 6. Provisioning links through SCIM

A site's provisioning system may already know each person's CILogon and AmSC identities. It can push them as a SCIM User extension:

```json
"urn:htcondor:params:scim:schemas:extension:iri:2.0:User": {
  "identities": [{"issuer": "https://cilogon.org", "subject": "http://cilogon.org/serverA/users/1234"}]
}
```

Two places could serve it:

- **This server serves it** (recommended): `/scim/v2/Users` here, a subset with `GET` by id and by `userName eq`, and `PUT` and `PATCH` of this extension only. `userName` is the account; core attributes are accepted and ignored, since the AP's SCIM directory owns them. Clients authenticate with a bearer secret whose SHA-256 is in `IRI_SCIM_CLIENTS_FILE`. A provisioning system pushes to two SCIM targets, the AP's and this one, which COmanage-style provisioners support.
- **The AP's SCIM component passes it through**, forwarding the extension to this server. One target for the provisioning system, but htcondor-api then carries IRI-specific forwarding, which is the churn the API side should avoid if this server is retired.

Recommendation: this server serves it, after links by users (Implementation plan, step 6). Provisioned links follow the same table and rules: `Via = provisioned`, no freshness proof (the client is trusted as an administrator), "first link wins" (a conflicting identity is `409 uniqueness`), audited with `Reason` `provisioned`. `identities` in a `PUT` replaces only the account's provisioned links; links users made themselves are listed read-only in a second attribute, `selfLinkedIdentities`, and SCIM does not remove them.

## 7. Projects from the directory

With `IRI_ACCOUNT_SOURCE = htcondor`, projects come from `IRI_ACCOUNT_PROJECT_MAP`. The SCIM directory's Groups are the AP's projects with their members, so they can replace the map. Phased:

1. Now: the map, unchanged.
2. `IRI_ACCOUNT_PROJECTS = map | directory` (default `map`). `directory` needs `IRI_ACCOUNT_DIRECTORY = scim` with Groups served (a placementd at API version 2): a caller's projects are their User's `groups`, plus the token's AmSC project as today, cached like `active`.
3. Once sites have moved, `directory` becomes the default where Groups are served, and the map stays for sites without a placementd.

The schedd's own enforcement of `ProjectName` ([Accounts and projects](../operating/accounts.md#holding-projectname-to-a-users-projects)) reads a `CLASSAD_USER_MAPFILE`, not the directory; a site moving to `directory` keeps that file in step, or drops the submit requirement.

## Failure modes

| Failure | Behaviour |
|---|---|
| htcondor-api down | No new logins with the site account (`/login` shows `unavailable`). Open sessions continue. Bearer tokens are unaffected. In `scim` mode the directory falls back to the schedd. |
| htcondor-api answers `authenticated: false` | Login fails (`unmapped`): a placement-only session or a token it no longer honours. |
| External issuer down | No new browser links for it. Existing links keep mapping that issuer's tokens, which verify against the cached key set until it expires. |
| htcondordb down | Link writes fail with `503`. Link lookups are served from the cache for `IRI_LINK_CACHE_TTL`; then link-mapped callers get `503`, not `401`, and nothing is cached. Mapfile and project-map callers are unaffected. |
| Schedd down (`schedd` mode) | The suspension check fails closed after 120 s. |
| SCIM directory down (`scim` mode) | Falls back to the schedd, or with `FALLBACK = none` fails closed after 120 s. |
| Link to a removed or renamed account | The account no longer exists at the schedd; requests through the link fail there. Administrators remove such links; `htcondor-iri identity list -orphans` lists links whose account has no record. |

## Trust

| Party | Trusted for | Bounded by |
|---|---|---|
| htcondor-api (`whoami`) | The site account of the person who just logged in there | Name and privileged-account checks; the directory |
| External issuers (CILogon, AmSC) | `iss`, `sub`, and the login's or token's freshness; for a Keycard its project | Only configured providers with `LINKS = true`; the token's own checks |
| The linking user | That the external identity is theirs, while logged in here within 15 minutes and fresh at the issuer | First link wins; audit; removable by them and by administrators |
| A SCIM provisioning client | Links for any account | Its secret; first link wins; audit |
| The account directory | Whether an account may act | `REQUIRED` decides what absence means |

- Replay: a login's code needs the sealed state and the PKCE verifier; the access token is used once and revoked. A browser link needs the sealed state bound to the session and the nonce. A token proof must be minutes old, and its `jti` is single-use for linking.
- Mixing issuers: `(issuer, subject)` is always a pair and compared exactly; a token goes only to the providers whose `ISSUER` equals its `iss`.

## Settings

| Knob | Default | Meaning |
|---|---|---|
| `IRI_AUTH_<p>_TYPE = htcondor_api` | | Login through htcondor-api; web login only |
| `IRI_AUTH_<p>_WHOAMI_URL` | `<ISSUER>/api/v1/whoami` | `htcondor_api`: who the login is |
| `IRI_AUTH_<p>_LINKS` | `false` | Map this provider's tokens through links, and let users link it |
| `IRI_AUTH_<p>_LINK_CLIENT_ID`, `_LINK_CLIENT_SECRET_FILE` | | The client for browser links; without it, token proof only |
| `IRI_AUTH_<p>_LINK_MAX_AGE` | `300` | Seconds since the issuer login, for a browser link |
| `IRI_AUTH_<p>_LINK_REQUIRE_AUTH_TIME` | `true` | Refuse a browser link whose ID token has no `auth_time` |
| `IRI_AUTH_<p>_LINK_TOKEN_MAX_AGE` | `300` | Seconds since `iat`, for a token proof |
| `IRI_AUTH_<p>_LINK_AUDIENCE` | | The one audience a token proof must carry; default any of `AUDIENCE` |
| `IRI_LINK_SESSION_MAX_AGE` | `900` | Session age allowed to link |
| `IRI_LINK_CACHE_TTL` | `30` | Seconds a link lookup is cached |
| `IRI_ACCOUNT_DIRECTORY` | `schedd` | `schedd` or `scim` |
| `IRI_ACCOUNT_DIRECTORY_URL`, `_TOKEN_FILE`, `_CA_FILE` | | `scim`: the SCIM base URL, an API key with `scim:read`, extra CAs |
| `IRI_ACCOUNT_DIRECTORY_FALLBACK` | `schedd` | `scim`: read the schedd when SCIM cannot be reached; `none` |
| `IRI_ACCOUNT_DIRECTORY_CHECK` | `true` | Check each request's account |
| `IRI_ACCOUNT_DIRECTORY_CACHE_TTL` | `30` | Seconds an answer is used |
| `IRI_ACCOUNT_DIRECTORY_MAX_STALENESS` | `120` | Seconds an answer may be used when the directory cannot be reached; then `503` |
| `IRI_ACCOUNT_DIRECTORY_REQUIRED` | `false` | An account with no record is refused |
| `IRI_ACCOUNT_PROJECTS` | `map` | Later: `directory` reads projects from SCIM Groups |
| `IRI_SCIM_ENABLE`, `IRI_SCIM_CLIENTS_FILE` | `false` | Later: serve the identities extension |

## Implementation plan

1. The directory and the suspension check, `schedd` mode: the cache and its refresh, the request check and its `403`/`503` Problems, ending sessions and streams, the mint refusal, audit events, the knobs, `docs/operating/authentication.md` and `configuration.md`. A tier-1 test: disable a demo user with `condor_qusers`, see `403` within one interval on the API, a session-token mint and the event stream; enable, see it accepted. Needs nothing from htcondor-api.
2. The privileged-account check on mapping-service answers.
3. The `htcondor_api` provider and its login, with `openid` until htcondor-api has `htcondor:whoami`. An integration test against htcondor-api's test server.
4. Links: the table, the token proof, the browser proof, the Identities page, the admin operations and commands, audit, and the mapping order. Tests: first link wins between two server processes; a relink is refused until unlinked; a stale token and a stale login are refused; a link proof with the wrong audience is refused; a Keycard link maps for an unlisted project and not over `PROJECT_MAP`.
5. `scim` mode, with golang-htcondor's `scimclient`. A differential test: one schedd, the same records read through `schedd` and through the SCIM directory, the same answers for active, disabled with reason, absent, re-enabled and (multi-AP) disabled on this AP only; it runs in CI against golang-htcondor's SCIM test server.
6. Later: `IRI_ACCOUNT_PROJECTS = directory`; the SCIM identities extension.

## Open questions

1. Mapping order: the mapfile or project map first and links after (proposed, so the administrator's word wins), or links first so a linked person always acts as their own account, even under a Keycard project the map lists?
2. API access for users with neither CILogon nor AmSC: the web interface's session tokens only (today), or should this server mint longer-lived tokens for its own API to a site-account login?
3. Should a linked identity also log in to the web interface (a second `IRI_WEB_PROVIDER`), or is login always through the site account?
4. Links: live until removed (proposed), or expire after a period without use?
5. The `jti` single-use rule for token proofs: keep, or rely on freshness alone?
6. Fail closed after 120 seconds without an answer (proposed), or fail open with a warning, as the Keycard revocation lookup does by default?
7. Show the record's `DisableReason` in the `403` and at login (proposed), or a fixed message?
8. SCIM identities: served here (proposed) or passed through by the AP's SCIM component? And may a provisioning client remove links users made?
9. AmSC: does it offer an authorization-code client, so Keycard identities can be linked by a browser login, and can it mint a token for a separate link audience?
10. With `IRI_ACCOUNT_DIRECTORY = scim` in multi-AP mode, this server reads its own AP's entry: should a user disabled on another AP, but not this one, be refused here too?
