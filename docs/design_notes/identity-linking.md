# Identity without mapfiles, and suspended users

Status: design; nothing here is built. The htcondor-api side (its OpenID provider, identity connectors, the mapping endpoint and its own suspension handling) is [design_notes/IRI_IDENTITY.md](https://github.com/htcondor/golang-htcondor/blob/main/design_notes/IRI_IDENTITY.md) in golang-htcondor.

Today every caller reaches an account through a mapfile, a project map or a site's mapping service, each maintained by an administrator. This note adds two ways that need no per-user administration, and one check that keeps a suspended user out:

1. htcondor-api as a provider whose `sub` is the local account (`SUBJECT_IS_LOCAL_USER`): browser login through htcondor-api, and API tokens it issues for this server's audience.
2. htcondor-api as the mapping service for external issuers (CILogon, AmSC Keycard): users link their external identity to their account themselves, and the existing `MAPPING_URL` contract asks htcondor-api.
3. A check of every authenticated request against the schedd's user record (`condor_qusers -disable`).

## 1. A provider whose subject is the local account

```
IRI_AUTH_PROVIDERS = site cilogon amsc

IRI_AUTH_site_TYPE = oidc
IRI_AUTH_site_ISSUER = https://ap.example.org
IRI_AUTH_site_AUDIENCE = https://iri.example.org
IRI_AUTH_site_SUBJECT_IS_LOCAL_USER = true

IRI_WEB_ENABLE = true
IRI_WEB_PROVIDER = site
IRI_WEB_CLIENT_ID = <the client htcondor-api's administrator created>
IRI_WEB_CLIENT_SECRET_FILE = /etc/htcondor-iri/site.secret
```

`https://ap.example.org` is htcondor-api's issuer (`HTTP_API_OAUTH2_ISSUER`), on the AP this server fronts.

- `SUBJECT_IS_LOCAL_USER` (oidc providers only, default `false`) takes a verified token's `sub` as the local account. The provider must not also set `MAPFILE` or `MAPPING_URL` (a configuration error), and no other provider may name the same `ISSUER` (a configuration error: the chain tries providers in order, and a mapfile provider for the same issuer would give the same `sub` a second meaning).
- The `sub` must be a plain account name (a letter or `_`, then up to 63 letters, digits, `_`, `.` or `-`), and not a privileged account: `root`, `condor`, `IRI_SERVICE_USER`, or a `QUEUE_SUPER_USERS` entry without its `@domain`. Anything else refuses the token with `401` and a log line naming the reason. `IRI_ADMINS` are not refused: administrators log in the same way.
- The server does not look the account up in the password database: the issuer is trusted for the name, and the user record check (below) decides whether it may act.
- Browser login is unchanged (`/login`, PKCE, nonce, ID token with `IRI_WEB_CLIENT_ID` as audience). A session's periodic re-map with this provider repeats the name and privileged-account checks only; it needs no call to htcondor-api.
- `AUDIENCE` must not contain `IRI_WEB_CLIENT_ID` (a configuration error), so an ID token is never accepted as an API bearer.

API clients get a token with this server's audience from htcondor-api:

```bash
htcondor-api token fetch https://ap.example.org --audience https://iri.example.org --output ~/.iri-token
```

It is a 10-minute RS256 JWT, verified like any oidc provider's token against htcondor-api's JWKS. Running the command again refreshes it without a browser.

The same check applies to every mapping-service answer, which today refuses only `root` and `condor`: a mapping service, htcondor-api included, can no longer map to the server's own account or a queue super-user.

## 2. htcondor-api as the mapping service

Users link an external identity to their account on htcondor-api's Connections page, after a fresh login at the external issuer; htcondor-api keeps `(issuer, subject) -> account`. This server asks it through the existing [mapping service](../operating/authentication.md#mapping-service) contract:

```
IRI_AUTH_cilogon_TYPE = oidc
IRI_AUTH_cilogon_ISSUER = https://cilogon.org
IRI_AUTH_cilogon_AUDIENCE = https://iri.example.org
IRI_AUTH_cilogon_MAPPING_URL = https://ap.example.org/api/v1/identity/map
IRI_AUTH_cilogon_MAPPING_TOKEN_FILE = /etc/htcondor-iri/idmap.token
IRI_AUTH_cilogon_MAPPING_CACHE_TTL = 60
```

- The token file holds an htcondor-api service API key with the scope `identity:map`.
- A `MAPFILE` may stay; it is looked up first, as now.
- htcondor-api answers `null` for an unlinked identity, a link whose issuer it no longer lists, a reserved account, and a disabled user record; it answers an error (which refuses the caller and is not cached) when it cannot read the record.
- `MAPPING_CACHE_TTL` bounds how long an unlinked or removed link keeps mapping here. 60 seconds is recommended with htcondor-api; the default 300 is for services whose answers change rarely.
- The issuer must give the same `sub` to htcondor-api's client as to the client that issues this server's tokens (a `public` subject type). CILogon does.

**AmSC Keycard.** A Keycard is mapped by its project first: `PROJECT_MAP`, and an `allowed_sub` that does not list the subject refuses it there. Only a project the map does not list goes to the mapping service, which answers by `(issuer, subject)` alone. So a Keycard link maps the person to their own account, whatever their active project, for every project the map does not list; with no `PROJECT_MAP`, for every Keycard. The token's project is still the caller's project for `IRI_ACCOUNT_SOURCE`, so what they may charge is unchanged.

**A mapping table (optional, later).** When htcondor-api and this server share htcondordb, htcondor-api can also write the links to a table, `identity_links` (`Issuer`, `Subject`, `User`, `Connector`, `LinkedAt`, `VerifiedAt`; key `<issuer> <subject>`). `IRI_AUTH_<p>_MAPPING_TABLE = identity_links` would read it as a mapping source after the mapfile and before `MAPPING_URL`, with the same name and privileged-account checks. It keeps link-mapped callers working while htcondor-api is down. The recommendation is the endpoint first: no new code here, one copy of the links, removals effective at once.

## 3. Suspended users

The source of truth is the schedd's user record: `condor_qusers -disable alice -reason "..."`, or htcondor-api's suspend action, which sets the same record.

### What the schedd already refuses

The schedd checks the record only when a job is submitted (`NewCluster` answers "User alice is disabled"). Through this server that refuses:

- job submission, test jobs included;
- every filesystem operation, reads included, since each runs as a local-universe job.

It does not refuse job and task reads, `account` reads, `updateJob` (qedit) or `cancelJob` (rm), and the user's existing jobs keep running. The server's own check covers those.

### The check

- A background poll asks the schedd (`QUERY_USERREC_ADS`, as the service, constraint `Enabled == false`, projection `User`, `Enabled`, `DisableReason`) every `IRI_USER_RECORD_INTERVAL` seconds (default 30). One query, whatever the number of users. Accounts are compared as `<account>@UID_DOMAIN`.
- Every request whose credential maps to an account is checked against the latest answer, after authentication and before the service mode: the API (bearer tokens and web session tokens), `/web/api/*`, `POST /web/api/token`, the event stream, and the admin operations. Public groups are not.
- A disabled account gets `403`:

```json
{
  "type": "https://iri.example.org/problems/account-suspended",
  "title": "Forbidden",
  "status": 403,
  "detail": "The account alice is suspended on ap.example.org: <DisableReason>"
}
```

- `IRI_USER_RECORD_REQUIRED = true` also refuses an account with no record at all, for APs that create a record for every user ahead of time (`condor_qusers -add`). It polls every record instead of the disabled ones. Default `false`: the schedd creates a record at a user's first submit, so absence usually means a new user.
- `IRI_USER_RECORD_CHECK = false` turns the check off.

### When an account is suspended

When a poll first sees an account disabled, each server process:

- ends every web session of the account (as `htcondor-iri web sessions revoke -user`), and its event streams;
- refuses its session-token mints (`POST /web/api/token` answers `403`), and every other request, as above; the off-host issuer mints no token for a refused request;
- with `IRI_SUSPEND_HOLD_JOBS = true` (default `false`), holds the account's idle IRI jobs (`IriJob`), acting as the user, with the hold reason `htcondor-iri: account suspended`; running jobs and jobs not submitted through the API are not touched. The schedd lets a disabled user hold and release;
- records `app.iri.user.suspended` (`Via` `system`, reason the record's `DisableReason`). Refused requests are recorded as `app.iri.auth.refused`, reason `suspended`, at most once per account a minute.

When a poll sees it enabled again: requests are accepted; sessions ended stay ended (the user logs in again); with `IRI_SUSPEND_HOLD_JOBS`, the jobs held with that reason are released; `app.iri.user.unsuspended` is recorded.

### Failure: fail closed, after a grace period

A poll that fails keeps the last answer for `IRI_USER_RECORD_MAX_STALENESS` seconds (default 120). Past that, and before the first successful poll after start (the server waits up to 5 seconds for it before serving), every request the check applies to answers `503` with `Retry-After: 30` and a detail saying the account's standing cannot be confirmed. Public groups are still served.

Recommendation: fail closed. A schedd the server cannot query also refuses submissions and most changes, so little is lost; failing open would let a suspended user read through htcondordb during exactly that outage.

### Lag

| Path | How long a suspended user can still act |
|---|---|
| Any request to this server | One poll: `IRI_USER_RECORD_INTERVAL` (30 s) after the record changes |
| Web sessions, event streams | Ended at that poll |
| Session tokens (5 min), htcondor-api tokens (10 min) | Refused at each use by the same check; they expire on their own |
| Link-mapped identities | The same check applies to the account they map to |

This bound does not depend on htcondor-api: the server reads the record from the schedd itself. htcondor-api's own bounds (its grants, sessions and mapping answers) are in its note.

### Renamed and removed accounts

- With `SUBJECT_IS_LOCAL_USER`, the account is whatever htcondor-api asserts: after a rename, tokens carry the new name; tokens with the old one expire within 10 minutes.
- A removed account whose record remains: submissions fail at the schedd (no such user), reads find nothing of theirs. With `IRI_USER_RECORD_REQUIRED`, `condor_qusers -delete` refuses it outright.
- Links to a renamed or removed account are htcondor-api's to remove; its note describes how.

## Trust

| Party | Trusted for | Bounded by |
|---|---|---|
| htcondor-api's issuer (with `SUBJECT_IS_LOCAL_USER`) | The local account of its signed-in user | Name and privileged-account checks; the user record |
| htcondor-api's mapping endpoint | Which account a linked external identity is | The same checks; `MAPPING_CACHE_TTL` |
| CILogon, AmSC | `iss` and `sub`, and for a Keycard its project | Only the configured issuers; the token's own checks |
| The schedd's user record | Whether an account may act | Strict mode decides what absence means |

- Configure `SUBJECT_IS_LOCAL_USER` only for an htcondor-api serving the same accounts as this server's schedd: it can act as any account that is not privileged.
- Replay: ID tokens are bound to `IRI_WEB_CLIENT_ID`, the login's nonce and state; API tokens to this server's audience and a 10-minute lifetime.
- Mixing issuers: a token goes only to the providers whose `ISSUER` equals its `iss`; `(iss, sub)` is what is mapped and what htcondor-api's links are keyed on; an htcondor-api ID token is not an API bearer here, and its access tokens for its own API are opaque and refused.

### When htcondor-api is unavailable

| Mechanism | Behaviour |
|---|---|
| Its tokens (`SUBJECT_IS_LOCAL_USER`) | Tokens already issued verify against the cached JWKS until they expire. No new logins: `/login` shows the provider error. Web sessions already open continue for their lifetime. |
| Its mapping endpoint | Cached answers hold for `MAPPING_CACHE_TTL`; then link-mapped callers get `401`. Mapfile and project-map callers are unaffected. |
| The suspension check | Unaffected: it reads the schedd. |

When the schedd cannot be queried, the suspension check fails closed after `IRI_USER_RECORD_MAX_STALENESS`, as above.

## Settings

| Knob | Default | Meaning |
|---|---|---|
| `IRI_AUTH_<p>_SUBJECT_IS_LOCAL_USER` | `false` | oidc only: `sub` is the local account; excludes `MAPFILE` and `MAPPING_URL` |
| `IRI_AUTH_<p>_MAPPING_TABLE` | empty | Later, optional: an htcondordb table of links |
| `IRI_USER_RECORD_CHECK` | `true` | Check each request against the schedd's user records |
| `IRI_USER_RECORD_INTERVAL` | `30` | Seconds between polls |
| `IRI_USER_RECORD_MAX_STALENESS` | `120` | Seconds the last good poll is used before requests answer `503` |
| `IRI_USER_RECORD_REQUIRED` | `false` | An account with no record is refused |
| `IRI_SUSPEND_HOLD_JOBS` | `false` | Hold a suspended account's idle IRI jobs; release them when it is enabled |

## Implementation plan

1. The suspension check: the poll (`Schedd.QueryUserRecords`), the request check and its `403`/`503` Problems, ending sessions and streams, the mint refusal, audit events, the knobs, `docs/operating/authentication.md` and `configuration.md`. A tier-1 test: disable a demo user with `condor_qusers`, see `403` within one interval on the API, a session token mint and the event stream; enable, see it accepted. Needs nothing from htcondor-api.
2. `SUBJECT_IS_LOCAL_USER`, its configuration errors, and the privileged-account check on mapping-service answers.
3. `IRI_SUSPEND_HOLD_JOBS`, on the allocation hold enforcer's `Holder`.
4. Documentation of htcondor-api as a provider and as a mapping service, and an integration test against htcondor-api once its OIDC and mapping endpoint exist.
5. Optional: `MAPPING_TABLE`.

## Open questions

1. Fail closed after 120 seconds without a good poll (proposed), or fail open with a warning, as the Keycard revocation lookup does by default?
2. Should `SUBJECT_IS_LOCAL_USER` refuse `IRI_ADMINS` as test tokens do? Proposed: no, administrators log in through htcondor-api too.
3. `IRI_SUSPEND_HOLD_JOBS` off by default and idle jobs only (proposed), or also running jobs?
4. Show the record's `DisableReason` in the `403` detail (proposed), or a fixed message?
5. For a Keycard, the project map first and links only for unlisted projects (proposed, today's order), or links first so a linked person always acts as their own account?
6. Is the mapping table wanted at all, given the endpoint?
