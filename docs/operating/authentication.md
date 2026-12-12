# Authentication

Every operation outside the public groups needs a bearer JWT. The server verifies it with one of the providers in `IRI_AUTH_PROVIDERS` and maps it to a local account; a token that maps to no account is refused with `401`. Everything the request does then runs as that account.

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

- A project not in the map is refused.
- `allowed_sub`, when present, admits only the listed AmSC subjects to the project.
- Any other key in an entry is an error, so a misspelled `allowed_sub` cannot open a project to everyone.

The server rereads the map when it changes; it must be readable by `htcondor-iri`.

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

The server rereads the mapfile when it changes (an `@include`d file only when the top file changes); it must be readable by `htcondor-iri`.

## Other settings

The [configuration reference](configuration.md#authentication) lists every provider knob: accepted algorithms, key caching, HTTP timeouts, and `CA_FILE` for an issuer whose HTTPS certificate the system does not trust.

## The server's own identity toward the schedd

The provider decides the local account; the server then authenticates to the schedd as that account. Co-located it signs an IDTOKEN with the host's signing key ([Co-located](colocated.md#how-the-server-runs)); off-host it issues a SciToken from its own issuer ([Off-host](offhost.md)). Either way the schedd sees the user, not the server.
