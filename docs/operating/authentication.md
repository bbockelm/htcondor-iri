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

## Other settings

The [configuration reference](configuration.md#authentication) lists every provider knob: accepted algorithms, key caching, HTTP timeouts, and `CA_FILE` for an issuer whose HTTPS certificate the system does not trust.

## The server's own identity toward the schedd

The provider decides the local account; the server then authenticates to the schedd as that account. Co-located it signs an IDTOKEN with the host's signing key ([Co-located](colocated.md#how-the-server-runs)); off-host it issues a SciToken from its own issuer ([Off-host](offhost.md)). Either way the schedd sees the user, not the server.
