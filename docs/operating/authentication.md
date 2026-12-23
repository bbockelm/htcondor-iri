# Authentication

Every operation outside the public groups needs a bearer JWT. The server verifies it with one of the providers in `IRI_AUTH_PROVIDERS` and maps it to a local account, through a mapping file or a [mapping service](#mapping-service); a token that maps to no account is refused with `401`. Everything the request does then runs as that account.

```
IRI_AUTH_PROVIDERS = amsc cilogon
```

Each name in the list is a provider, configured by `IRI_AUTH_<name>_*` knobs. A token goes only to the providers whose `ISSUER` equals its `iss`, in the order listed; the first to accept it decides the account. With no provider configured, every operation that needs a token answers `401`.

Every provider checks:

- the signature, against the issuer's keys (its JWKS, found through `<ISSUER>/.well-known/openid-configuration` unless `JWKS_URL` or `DISCOVERY_URL` says otherwise), with an asymmetric algorithm; `none` and HMAC algorithms are refused;
- `iss` equals `ISSUER`;
- `aud` is present and every value in it is one of `AUDIENCE`;
- `exp` is present and not past, and `nbf` and `iat` are not in the future, with 30 seconds of leeway (`LEEWAY`).

## AmSC Keycard (`amsc_keycard`)

```
IRI_AUTH_amsc_TYPE = amsc_keycard
IRI_AUTH_amsc_ISSUER = https://keycard.example.com
IRI_AUTH_amsc_AUDIENCE = https://iri.example.org
IRI_AUTH_amsc_PROJECT_MAP = /etc/htcondor-iri/amsc_projects.json
```

`ISSUER` is the AmSC Keycard issuer your users' tokens carry (`https://keycard.example.com` above is a stand-in), and `AUDIENCE` the audience AmSC registered for this server.

A Keycard must carry `sub` and `amsc_project_context`. The project maps to a local account through the project map, the same format as the IRI reference implementation's `AMSC_PROJECT_MAPPING_FILE` (JSON, or YAML with the same structure):

```json
{"project_mapping": {
  "physics-lab": {"local_user": "alice"},
  "chem-lab":    {"local_user": "bob", "allowed_sub": ["9b3c…", "51d2…"]}
}}
```

- A project not in the map is refused, or, with `MAPPING_URL` set, goes to the mapping service ([Mapping service](#mapping-service)).
- `allowed_sub`, when present, admits only the listed AmSC subjects to the project. A subject it does not list is refused without asking the mapping service.
- Any other key in an entry is an error, so a misspelled `allowed_sub` cannot open a project to everyone.

The server rereads the map when it changes; it must be readable by the server's account (`IRI_SERVICE_USER`: `condor` co-located, `htcondor-iri` off-host). At least one of `PROJECT_MAP` and `MAPPING_URL` is required.

Each Keycard's `(iss, jti)` is looked up in AmSC's revocation list, a DNS zone (`REVOCATION_ZONE`, default `revoked.americansciencecloud.org`), after its signature verifies. A listed token is refused. A token without `jti` is refused while the check is on. When the lookup itself fails (a timeout, no DNS server), the token is accepted with a warning in the log; `REVOCATION_FAIL_OPEN = false` refuses it instead. `REVOCATION_CHECK = false` turns the lookup off.

`USERINFO_CHECK = true` also asks AmSC's userinfo endpoint about every request's token, and refuses the token unless it answers `200`.

## OIDC (`oidc`)

Any OpenID Connect issuer, such as CILogon:

```
IRI_AUTH_cilogon_TYPE = oidc
IRI_AUTH_cilogon_ISSUER = https://cilogon.org
IRI_AUTH_cilogon_AUDIENCE = https://iri.example.org
IRI_AUTH_cilogon_MAPFILE = /etc/htcondor-iri/cilogon.map
```

`AUDIENCE` is the audience the issuer puts in tokens for this server. For CILogon, register a client at [cilogon.org/oauth2/register](https://cilogon.org/oauth2/register) ([CILogon's client registration documentation](https://www.cilogon.org/oidc#h.p_ID_38)); CILogon approves each registration by hand. The form has no audience field: ask CILogon (help@cilogon.org) for JWT access tokens whose `aud` is `https://iri.example.org`.

The token must carry `sub`. The server looks up `<iss>,<sub>` in the HTCondor mapfile `MAPFILE` under the method `SCITOKENS` (`MAPFILE_METHOD`), the form HTCondor uses for SciTokens:

```
SCITOKENS "https://cilogon.org,http://cilogon.org/serverA/users/1234" alice
SCITOKENS /^https:\/\/cilogon\.org,http:\/\/cilogon\.org\/serverA\/users\/(56[0-9]+)$/ user\1
```

The server rereads the mapfile when it changes (an `@include`d file only when the top file changes); it must be readable by the server's account (`IRI_SERVICE_USER`: `condor` co-located, `htcondor-iri` off-host).

Instead of the mapfile, or for the identities it does not map, the server can ask a mapping service ([Mapping service](#mapping-service)). At least one of `MAPFILE` and `MAPPING_URL` is required.

## Mapping service

A provider of either type with `MAPPING_URL` asks a service the site runs for the local account of each verified token:

```
IRI_AUTH_cilogon_MAPPING_URL = https://mapper.example.com/iri/map
IRI_AUTH_cilogon_MAPPING_TOKEN_FILE = /etc/htcondor-iri/idmap.token
IRI_AUTH_cilogon_MAPPING_CLAIMS = email
```

`mapper.example.com` stands for the site's own service.

- With `MAPFILE` (`oidc`) or `PROJECT_MAP` (`amsc_keycard`) also set, the file is looked up first; the service is asked only when it has no match.
- The service is asked only after the token passes every other check: signature, issuer, audience and lifetime, and for a Keycard the project claim, revocation and userinfo checks. The token itself is never sent.
- `MAPPING_TOKEN_FILE` holds a credential the server sends as `Authorization: Bearer <credential>`: one line, no spaces. The file must be readable by the server's account (`IRI_SERVICE_USER`: `condor` co-located, `htcondor-iri` off-host) and not accessible to other users (`chown condor: idmap.token; chmod 0600 idmap.token`). The server rereads it when it changes, so a new credential takes effect without a restart. It is never logged.
- The service's certificate is verified against the system's CAs plus `MAPPING_CA_FILE`. Redirects are not followed.
- Answers are cached per identity: a mapped one for `MAPPING_CACHE_TTL` seconds (default 300), an unmapped one for `MAPPING_NEGATIVE_CACHE_TTL` (default 60). Errors are not cached. Requests for the same identity at the same time share one call.
- An answer naming `root`, `condor`, `IRI_SERVICE_USER`, an account of `QUEUE_SUPER_USERS` (without its `@domain`), or anything but a plain account name (a letter or `_`, then up to 63 letters, digits, `_`, `.` or `-`) refuses the caller. `IRI_ADMINS` are not refused.
- Any failure refuses the caller with `401` and logs a line `mapping service: refusing the caller` with the provider, the identity and the reason: the service unreachable, no answer within `MAPPING_TIMEOUT` seconds (default 5), or an answer outside the contract below. There are no retries.

The service decides the account only. A caller's projects come from `IRI_ACCOUNT_SOURCE` ([Accounts and projects](accounts.md)).

### Request

`POST` to `MAPPING_URL`, with `Content-Type: application/json`, `Accept: application/json`, and the bearer credential when `MAPPING_TOKEN_FILE` is set:

```json
{
  "provider": "cilogon",
  "issuer": "https://cilogon.org",
  "subject": "http://cilogon.org/serverA/users/1234",
  "claims": {"email": "alice@example.edu"}
}
```

| Member | Value |
|---|---|
| `provider` | The provider's name in `IRI_AUTH_PROVIDERS`. |
| `issuer` | The token's `iss`. |
| `subject` | The token's `sub`. |
| `claims` | Each claim listed in `MAPPING_CLAIMS` that the token carries, with its value as in the token (a string, a list, any JSON value). An object, empty when there are none. From an `amsc_keycard` provider it always holds `amsc_project_context`. |

### Response

`200` with a JSON object whose `user` member is the local account, or `null` when the identity maps to no account:

```json
{"user": "alice"}
```

```json
{"user": null}
```

- Other members are ignored.
- `user` must be a plain account name: a letter or `_`, then up to 63 letters, digits, `_`, `.` or `-`. `root` and `condor` are refused.
- The body must be at most 64 KiB.
- Any other status (`404` included), a redirect, a body that is not such an object, or an unusable name is a failure: the caller is refused and nothing is cached.
- A service that refuses the server's credential should answer `401` or `403`; the server's log line then says so.

A minimal service, for testing:

```python
#!/usr/bin/env python3
import json, ssl
from http.server import BaseHTTPRequestHandler, HTTPServer

USERS = {("https://cilogon.org", "http://cilogon.org/serverA/users/1234"): "alice"}
CREDENTIAL = open("/etc/idmap/credential").read().strip()

class Handler(BaseHTTPRequestHandler):
    def do_POST(self):
        if self.headers.get("Authorization") != "Bearer " + CREDENTIAL:
            self.send_response(401)
            self.end_headers()
            return
        req = json.loads(self.rfile.read(int(self.headers["Content-Length"])))
        body = json.dumps({"user": USERS.get((req["issuer"], req["subject"]))}).encode()
        self.send_response(200)
        self.send_header("Content-Type", "application/json")
        self.send_header("Content-Length", str(len(body)))
        self.end_headers()
        self.wfile.write(body)

server = HTTPServer(("", 8444), Handler)
ctx = ssl.SSLContext(ssl.PROTOCOL_TLS_SERVER)
ctx.load_cert_chain("/etc/idmap/cert.pem", "/etc/idmap/key.pem")
server.socket = ctx.wrap_socket(server.socket, server_side=True)
server.serve_forever()
```

## Site login (`htcondor_api`)

Browsers can log in to the [web interface](web-interface.md) with the site account, through htcondor-api on the AP. The server redeems the login's code for an htcondor-api access token, asks htcondor-api's `whoami` once who the user is, and revokes the token. Nothing from htcondor-api is kept, except off-host with `IRI_USER_CREDENTIALS = htcondor-api`, where the login's grant is how the server acts as the user ([Grants through htcondor-api](offhost.md#grants-through-htcondor-api)).

```
IRI_AUTH_PROVIDERS = site cilogon
IRI_AUTH_site_TYPE = htcondor_api
IRI_AUTH_site_ISSUER = https://ap.example.org

IRI_WEB_ENABLE = true
IRI_WEB_PROVIDER = site
IRI_WEB_CLIENT_ID = <the client htcondor-api's administrator created>
IRI_WEB_CLIENT_SECRET_FILE = /etc/htcondor-iri/site.secret
```

- `ISSUER` is htcondor-api's OAuth2 issuer (`HTTP_API_OAUTH2_ISSUER`). The authorization, token and revocation endpoints come from `<ISSUER>/.well-known/oauth-authorization-server`; `whoami` is `<ISSUER>/api/v1/whoami` unless `WHOAMI_URL` says otherwise. `CA_FILE` and `HTTP_TIMEOUT` are as for the other types.
- An `htcondor_api` provider accepts no bearer token, and only `IRI_WEB_PROVIDER` names it. `AUDIENCE`, `MAPFILE`, `MAPPING_URL`, `PROJECT_MAP` and `LINKS` are errors on it.
- `IRI_WEB_SCOPES` defaults to `htcondor:identity`, the scope that makes htcondor-api's token answer `whoami` and nothing else. It may be combined with `openid` and no other scope. htcondor-api releases without that scope (v0.35.0 and earlier) answer `whoami` for an `openid`-only token: set `IRI_WEB_SCOPES = openid` for them.
- htcondor-api's administrator registers the client: confidential, the `authorization_code` grant only, redirect URI `https://iri.example.org/login/callback`, the scope above. The secret goes in `IRI_WEB_CLIENT_SECRET_FILE`.

A login is refused (`unmapped`, with a log line naming the reason) when `whoami` names nobody, names a user of a domain other than the schedd's `UID_DOMAIN`, or names an account no login may use: anything but a plain account name, `root`, `condor`, `IRI_SERVICE_USER`, or a `QUEUE_SUPER_USERS` account. A suspended account is refused with `suspended`, and a login whose account's standing cannot be read with `unavailable` ([Suspended accounts](#suspended-accounts)).

## Linked identities

A user logged in to the web interface can link external identities (CILogon, AmSC Keycards) to their account. A link is `(issuer, subject) -> account`, kept in htcondordb's `iri_identity_links` table, owned by the server's identity (`HTCONDORDB_TABLE_IRI_IDENTITY_LINKS_OWNER`, set by the package's configuration). The server does not start when a provider has `LINKS = true`, or SCIM is enabled, and no htcondordb is configured; `IRI_IDENTITY_STORE = memory` keeps the links in memory instead (lost at a restart; for demos and tests).

A provider maps its tokens through links, and lets users link its identities, only with `LINKS`:

```
IRI_AUTH_cilogon_LINKS = true
IRI_AUTH_cilogon_LINK_CLIENT_ID = cilogon:/client_id/5678
IRI_AUTH_cilogon_LINK_CLIENT_SECRET_FILE = /etc/htcondor-iri/cilogon-link.secret
```

Mapping order, inside the provider that accepted the token:

| Provider | Order |
|---|---|
| `oidc` | `MAPFILE`, then links, then `MAPPING_URL` |
| `amsc_keycard` | `PROJECT_MAP` (and its `allowed_sub` refusals), then links, then `MAPPING_URL` |

A link is looked up only after the token passes every other check. A linked Keycard maps to its owner's account for every project the project map does not list; the Keycard's project is still the caller's project. Turning `LINKS` off stops the provider's links mapping at once; the rows stay. Each server process caches a lookup for `IRI_LINK_CACHE_TTL` seconds. When htcondordb cannot be read and a lookup is not cached, a caller of a provider with `LINKS = true` whose token the mapfile or project map does not map answers `503` with `Retry-After: 30`, not `401`: links come before the mapping service, so this includes callers the mapping service would map. Callers the mapfile or project map maps are unaffected.

The rules:

- First link wins: an identity linked to one account cannot be linked to another until it is unlinked there. The refusal does not name the other account.
- Users link only by a fresh login at the issuer, through the link client `LINK_CLIENT_ID`: the authorization code flow with PKCE (`S256`), `prompt=login`, `max_age` of `LINK_MAX_AGE` seconds, and a nonce, with its state sealed in a cookie bound to the session. The ID token must verify with the link client as its audience, carry the nonce, and show (`auth_time`) a login made after the link began. Only the user's confirmation writes the link. The server never takes a token from a user as proof.
- A provider without `LINK_CLIENT_ID`, or whose issuer has no authorization endpoint (a service that only issues tokens), cannot be linked by users. Its identities are linked by an administrator (below) or by SCIM provisioning ([Provisioning links through SCIM](#provisioning-links-through-scim)).
- The linking user logged in within `IRI_LINK_SESSION_MAX_AGE` seconds (default 900), is active in the account directory, and is not a privileged account.
- The issuer must give the link client the subjects it puts in the tokens that reach the API (a `public` subject type, as CILogon does); a provider whose discovery document lists only `pairwise` subjects gets no browser links.
- The link client is registered with the issuer with redirect URI `https://iri.example.org/link/callback` and the `openid` scope.

An identity provisioned through SCIM stays provisioned: a user's or an administrator's link of it refreshes only when it was last proved, and SCIM keeps control of it.

Users list and remove their own links on the web interface's Identities page. Administrators (`IRI_ADMINS`) list, filter and remove any link, and link an identity to an account without a proof:

| Where | What |
|---|---|
| `GET /api/v2/x-htcondor/admin/identities?user=&issuer=` | List |
| `POST /api/v2/x-htcondor/admin/identities` | Link: `{"user": "alice", "provider": "cilogon", "subject": "http://cilogon.org/serverA/users/1234"}` |
| `DELETE /api/v2/x-htcondor/admin/identities/{link_id}` | Unlink |
| `htcondor-iri identity list [-user U] [-issuer I] [-orphans]`, `identity link -user U -provider P -subject S`, `identity unlink ID` | The same from the command line, as the server's identity; `-orphans` lists links whose account has no record at the schedd |

Every link and unlink is recorded in the audit journal: `app.iri.identity.linked`, `app.iri.identity.unlinked` (`Reason` `user`, `admin` or `provisioned`) and `app.iri.identity.link_refused` (`Reason` `taken`, `stale`, `verification`, `privileged`, `suspended` or `disabled_provider`), with the issuer, subject, account, provider, how the link was made (`Via`: `browser`, `admin`, `provisioned`) and the acting account. A non-administrator's request for the administrators' list is refused with `403` and recorded as `app.iri.identity.list`.

## Suspended accounts

Every request whose credential maps to an account (bearer tokens, session tokens, the web interface's routes, its token mints and event streams, the admin operations) is checked against the account directory after authentication. Public groups are not.

```
IRI_ACCOUNT_DIRECTORY = schedd
```

- `schedd` (the default): the schedd's user records, read with `QUERY_USERREC_ADS` as the server's identity. A record whose `Enabled` is false is a suspended account; an absent record, or one without `Enabled`, is active. `condor_qusers -disable alice -reason "..."` suspends `alice`; `condor_qusers -enable alice` makes it active again.
- `scim`: the AP's SCIM directory, read with an htcondor-api API key holding `scim:read`. A User with `active` false is suspended. An account SCIM does not have, such as a User deleted through SCIM, is answered by the schedd's record: disabled is suspended, as in `schedd` mode. When the SCIM directory cannot be reached, the schedd's records are read instead (`IRI_ACCOUNT_DIRECTORY_FALLBACK = schedd`, the default; `none` does not).

```
IRI_ACCOUNT_DIRECTORY = scim
IRI_ACCOUNT_DIRECTORY_URL = https://ap.example.org/scim/v2
IRI_ACCOUNT_DIRECTORY_TOKEN_FILE = /etc/htcondor-iri/scim.token
```

A suspended account's requests answer `403`:

```json
{
  "type": "https://iri.example.org/problems/account-suspended",
  "title": "Forbidden",
  "status": 403,
  "detail": "The account alice is suspended on ap.example.org: Account review"
}
```

Answers are read again every `IRI_ACCOUNT_DIRECTORY_CACHE_TTL` seconds (default 30). When the server sees an account become suspended it ends the account's web sessions and event streams, refuses its session-token mints and records `app.iri.user.suspended`; refused requests are recorded as `app.iri.auth.refused` with reason `suspended`, at most once a minute per account. An account active again is accepted at once (`app.iri.user.unsuspended`); its ended sessions log in again. Links are kept through a suspension.

When the directory cannot be read for `IRI_ACCOUNT_DIRECTORY_MAX_STALENESS` seconds (default 120), and before its first answer after a start (co-located, the server waits up to 5 seconds for it before serving; off-host, it reads the schedd once it serves its SciTokens issuer), every request the check applies to answers `503` with `Retry-After: 30`. Public groups are still served.

In `scim` mode the schedd's records are read with SCIM's at every refresh. When SCIM answers and the schedd cannot be read for that long, accounts SCIM has are answered from SCIM, one at a time, and the others answer `503`.

In multi-AP mode (SCIM Users carry an entry per AP), `active` means enabled on any AP: the server reads each account's entry for its own schedd (`IRI_SCHEDD_NAME`), one account at a time, so an account disabled on this AP is suspended here even when it is enabled on another.

The schedd's records are `<user>@<UID_DOMAIN>`, and the server recognises only those of its own `UID_DOMAIN`. Off-host, set `UID_DOMAIN` in the server's configuration to the schedd's; otherwise no account is ever seen suspended. The server logs an error at start, and `htcondor-iri self-test` fails `schedd uid-domain`, when they differ. Likewise the reserved accounts come from the server's own `QUEUE_SUPER_USERS`: off-host, copy the schedd's value into the server's configuration (the server warns at start, and the self-test, when the schedd's lists an account the server does not reserve).

The administrators' bearer tokens that read `/metrics` are checked too.

`IRI_ACCOUNT_DIRECTORY_REQUIRED = true` also refuses an account with no record, for APs that create a record for every user ahead of time. `IRI_ACCOUNT_DIRECTORY_CHECK = false` turns the check off. AmSC Keycards keep their own revocation check, before this one.

## Provisioning links through SCIM

A site's provisioning system can push each account's external identities as a SCIM User extension, which the server keeps as links with `Via` `provisioned`:

```
IRI_SCIM_ENABLE = true
IRI_SCIM_CLIENTS_FILE = /etc/htcondor-iri/scim-clients
```

The clients file holds one line per client, `<name> <SHA-256 of its bearer secret, hex>`:

```sh
secret=$(openssl rand -hex 32)
echo "comanage $(printf %s "$secret" | sha256sum | cut -d' ' -f1)" >>/etc/htcondor-iri/scim-clients
```

The server serves `GET /scim/v2/Users/{id}`, `GET /scim/v2/Users?filter=userName eq "alice"`, and `PUT` and `PATCH` of the extension. A User's `id` and `userName` are the account; core attributes are accepted and ignored.

```json
{"schemas": ["urn:ietf:params:scim:schemas:core:2.0:User",
             "urn:htcondor:params:scim:schemas:extension:iri:2.0:User"],
 "userName": "alice",
 "urn:htcondor:params:scim:schemas:extension:iri:2.0:User": {
   "identities": [{"issuer": "https://cilogon.org", "subject": "http://cilogon.org/serverA/users/1234"}]}}
```

- `identities` in a `PUT`, or a `PATCH` `replace`, are the account's provisioned links: links missing from it that were provisioned are removed. `add` and `remove` change single identities; `remove` also takes a value filter, `identities[issuer eq "..." and subject eq "..."]`. Any other path into the extension is `400` (`invalidPath` or `invalidFilter`).
- A request is checked whole before anything is written: one identity linked to another account (`409` `uniqueness`), an issuer no provider takes links of, or a reserved account (`400`) changes nothing. For a suspended account the removals are applied and new identities refused (`403`, naming what was applied and what was not). A write that fails part way answers with what was applied.
- Links users made are listed read-only as `selfLinkedIdentities` and are never removed through SCIM.
- An identity's issuer must be that of a provider with `LINKS = true`. First link wins: an identity linked to another account is `409` with `scimType` `uniqueness`.
- Provisioned links are recorded as the others, with `Reason` `provisioned`.

## Other settings

The [configuration reference](configuration.md#authentication) lists every provider knob: accepted algorithms, key caching, HTTP timeouts, and `CA_FILE` for an issuer whose HTTPS certificate the system does not trust.

## The server's own identity toward the schedd

The provider decides the local account; the server then authenticates to the schedd as that account. Co-located it signs an IDTOKEN with the host's signing key ([Co-located](colocated.md#how-the-server-runs)); off-host it issues a SciToken from its own issuer ([Off-host](offhost.md)). Either way the schedd sees the user, not the server.
