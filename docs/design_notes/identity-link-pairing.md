# Linking an identity by pairing a command-line client

Status: design; nothing here is built. It adds a second way to prove an external identity to [Site login, linked identities, and the account directory](identity-linking.md), for issuers that offer this server no client for a browser login.

A user logged in to the web interface links their AmSC identity in four steps:

1. The Identities page shows a short-lived pairing code, bound to the web session, the account and the provider.
2. On any machine, `htcondor-iri pair <code>` sends the code to this server with the user's Keycard as `Authorization: Bearer`, the way every API call carries it. The server verifies the Keycard as it verifies API calls, checks that it is fresh, and answers the account the code belongs to.
3. The command shows that account and the server, and asks the user to type the account name. The server then answers a six-digit confirmation number.
4. The user types that number on the Identities page and confirms the identity shown there. Only that confirmation writes the link.

The server does not keep the Keycard. No page, form, upload or request body takes a token.

Examples use `https://iri.example.org` for this server, `alice` for the account and `https://keycard.example.com` for the AmSC Keycard issuer.

## The rule this changes

[identity-linking.md](identity-linking.md#rules) and [Authentication](../operating/authentication.md#linked-identities) say a link needs a fresh login at the issuer and nothing else, and that the server never takes a token from a user as proof. Pairing replaces that rule with:

- A token reaches the server only as a bearer credential (`Authorization: Bearer`), sent to the audience the token names, which is this server. That is how every API call already presents it.
- No page, form, query parameter, request body or file upload takes a token. The web interface has no field for one; its only input in pairing is the six-digit number the server generated.
- A user-made link is proved either by a fresh login at the issuer (the browser link) or by a pairing that meets every requirement below.

Whether this replacement is accepted is the first open question. Until it is answered, the rule in [identity-linking.md](identity-linking.md#rules) stands and nothing here is built.

What does not change:

- The browser link stays the preferred way. When a provider has both a link client and pairing, the Identities page offers the browser login first and pairing beneath it.
- The table (`iri_identity_links`), first link wins, the mapping order, unlinking, administrators' links, SCIM provisioning and the suspension check are as in [identity-linking.md](identity-linking.md).
- The API's authentication. Pairing adds no way for a token to be accepted at `/api/v2`.

## What exists today

Verified in the code at `4cb06ef`.

- Browser linking: `POST /web/api/identities/link`, `/link/callback`, `GET`/`DELETE /web/api/identities/pending`, `POST /web/api/identities/confirm` (`webui/identities.go:99-107`). Every link request needs the session's CSRF token, same origin, and a login no older than `IRI_LINK_SESSION_MAX_AGE` (`webui/identities.go:176-191`, `webui/apicall.go:20-22`). A proof waits for confirmation for at most 10 minutes (`linkPendingLifetime`, `webui/identities.go:59`), sealed in a cookie bound to the session.
- Freshness of a browser proof: the ID token's `auth_time`, or `iat` with `LINK_REQUIRE_AUTH_TIME = false`, must be no earlier than the link's start less the leeway and no older than `LINK_MAX_AGE` (`webui/identities.go:354-363`, `loginTime` at `:374-385`). A proof signed by a temporary (test) key is refused (`webui/identities.go:331-333`).
- The rules: `Linker.Check` refuses a proof without issuer or subject, a provider without `LINKS`, a reserved account and a suspended one (`identity/linker.go:157-183`); `Store.Put` writes in one transaction, refusing an identity linked to another account (`identity/store.go:193-254`). A relink to the same account keeps `LinkId` and `LinkedAt` and takes the new `Via` and `VerifiedAt` (`identity/store.go:218-231`).
- `Via` is `browser`, `admin` or `provisioned` (`identity/link.go:18-23`; the admin API's schema lists the same at `internal/admin/schema.go:143`). Refusal reasons are `taken`, `stale`, `verification`, `privileged`, `suspended`, `disabled_provider` (`identity/linker.go:22-30`).
- Keycards: `amsc.Authenticator.Authenticate` verifies the signature, `iss`, `aud`, `exp`, then requires `sub` and `amsc_project_context`, then the revocation list and the optional userinfo check, then maps (`auth/amsc/amsc.go:204-250`). Mapping is the project map, then links, then the mapping service (`auth/amsc/amsc.go:315-356`). An unlinked Keycard of an unlisted project maps to no account and is refused.
- The verifier requires `exp`; `iat` is optional and refused only when in the future (`auth/jwtauth/verify.go:218-230`). Every `aud` value must be one of `AUDIENCE` (`auth/jwtauth/verify.go:253-263`). A token signed by a temporary key carries `Claims.TemporaryKey` (`auth/jwtauth/verify.go:243-248`).
- Extension operations under `/api/v2/x-htcondor` authenticate and map their caller like secured API operations (`iri/extension.go:24-28`).
- Web sessions are kept in memory by the server process, saved to a file under `IRI_STATE_DIR` (`webui/session.go:52-66`).
- `/login` and `/login/callback` are limited per address as login requests (`cmd/htcondor-iri/limits.go:22`).
- The `htcondor-iri` binary is built for Linux and macOS, amd64 and arm64, and published as tarballs (`Makefile:131-145`).

## The flow

### 1. Start (web)

`POST /web/api/identities/pairing` with `{"provider": "amsc"}`, from the Identities page.

- Needs what every link request needs: the CSRF token, same origin, a login within `IRI_LINK_SESSION_MAX_AGE`, an active account (the suspension check applies to `/web/api/*`).
- The provider must have `LINKS = true` and `LINK_PAIRING = true`; otherwise `422` `disabled_provider`, as the browser link answers.
- The account must not be reserved (`Linker.Check`) and must not be one of `IRI_ADMINS` (`403` `privileged`). Administrators link their own identities by a browser login or with `htcondor-iri identity link`.
- The server creates a pairing: a random 8-character code from the Crockford base32 alphabet (40 bits), shown as `K7QX-M2PD`; a pairing id (random, never shown as a code, used in logs and audit); the account; the provider; the session's `sid`; the start time; and an expiry 10 minutes later.
- One pairing per session: a new one replaces the session's previous pairing.
- It answers `{"code": "K7QX-M2PD", "expires_at": ..., "command": "htcondor-iri pair K7QX-M2PD"}`. Only this answer carries the code; the status route below does not.

The page shows the code, the command, a link to the curl recipe in the user documentation, and the time left.

`GET /web/api/identities/pairing` answers the session's pairing state (`waiting`, `claimed`, `ready`, `linked`, `refused`, `expired`); the page polls it every 2 seconds while the pairing lives. `DELETE /web/api/identities/pairing` cancels it.

### 2. Claim (command line)

`POST https://iri.example.org/link/pair` with `Authorization: Bearer <Keycard>` and `{"code": "K7QX-M2PD"}`.

In order:

1. The Keycard is verified by the pairing's provider as described under [Validating the Keycard](#validating-the-keycard). A Keycard that fails answers `401` with `WWW-Authenticate: Bearer` and `{"error": "token"}`, or `{"error": "stale"}` when only freshness failed. The code is not looked up before the Keycard verifies.
2. The code is normalized (upper case, hyphen and spaces removed, `I`/`L` read as `1`, `O` as `0`) and looked up by its SHA-256. Unknown, expired, cancelled or already claimed: `404` `{"error": "code"}`, the same answer for each.
3. The pairing's session must still exist and the pairing must have started no more than the code's lifetime ago.
4. The Keycard's `iat` (and `auth_time`, see below) must be no earlier than the pairing's start less the provider's leeway.
5. The identity `(iss, sub)`:
   - linked to another account: `409` `taken`, the pairing is refused, the account is not named;
   - linked to this account: `200` `{"status": "already_linked"}`, the pairing ends, nothing is written;
   - not linked: the pairing is claimed, recording the subject, the Keycard's `jti`, its `amsc_project_context` and display claims (`name`, `email`, when the Keycard carries them).
6. Answer:

```json
{
  "pairing": "p_3f9a1c",
  "server": "https://iri.example.org",
  "facility": "Example Facility",
  "account": "alice",
  "provider": "amsc",
  "identity": {"issuer": "https://keycard.example.com", "subject": "9b3c...", "project": "physics-lab"},
  "expires_at": "2026-12-23T18:10:00Z"
}
```

A claimed pairing accepts no other claim: a second claim, with any Keycard, is `404` `code`, and the page shows the claimed identity.

### 3. Confirm at the command line

The command shows the answer and asks for the account name:

```
Link the AmSC identity 9b3c... (project physics-lab)
to the account alice on Example Facility (https://iri.example.org)?
Every token of this identity will then act as alice.
Type the account name to link it:
```

`POST https://iri.example.org/link/pair/confirm` with the same Keycard as bearer and `{"code": "K7QX-M2PD", "account": "alice"}`.

- The Keycard is verified again, and its `(iss, sub)` and `jti` must be the claim's.
- `account` must equal the pairing's account; otherwise the pairing is refused (`409` `mismatch`) and must be started again. The command compares before it sends, so a mismatch reaches the server only from another client.
- The server generates a six-digit number, keeps its hash, and answers `{"number": "482913", "expires_at": ...}`. The pairing is `ready`.

The command prints:

```
Enter 482 913 on the Linked identities page at https://iri.example.org/identities to finish.
```

### 4. Confirm on the web page

When the pairing is `ready`, the page shows the identity (issuer, subject, project, name and email when present), the time it was claimed, the address it was claimed from, and a field for the number:

```
An AmSC identity asks to be linked to alice:
  9b3c... (project physics-lab), from 192.0.2.10 at 18:03.
Enter the number your terminal shows. If you did not run htcondor-iri pair, press Cancel.
```

`POST /web/api/identities/pairing/confirm` with `{"number": "482913"}`:

- Needs the CSRF token, same origin, the session that started the pairing, a login within `IRI_LINK_SESSION_MAX_AGE`.
- A wrong number counts; the third wrong number refuses the pairing (`mismatch`).
- The right number calls `Linker.Link` with `Via = pairing`, `VerifiedAt` = the Keycard's login time (below), `Email` and `Name` from the Keycard. `Linker.Link` applies every rule again (provider enabled, reserved account, standing, first link wins).
- The pairing ends whatever the outcome.

### State and lifetimes

| State | Next | Lifetime |
|---|---|---|
| `waiting` | `claimed` (step 2), `expired`, cancelled | 10 minutes from the start |
| `claimed` | `ready` (step 3), refused | the same 10 minutes |
| `ready` | `linked`, refused | the same 10 minutes |

- Pairings are kept in memory by the server process that holds the session, beside the sessions, keyed by the code's hash. A restart drops them; the user starts again. They are not written to htcondordb or to the session file.
- A pairing ends with its session: a logout, `htcondor-iri web sessions revoke`, or the session ending on suspension.
- A server keeps at most 1000 pairings; beyond that a start answers `503` with `Retry-After: 30`.
- Web sessions already need every request of one browser to reach the process that holds its session. Pairing adds the same need for the command's two requests. A deployment with several server processes behind one name needs the pairing table in htcondordb instead (Open questions, 6).

## Validating the Keycard

The pairing's provider verifies the Keycard as `Authenticate` does, without mapping it:

- signature, `iss`, `aud` (every value one of `AUDIENCE`), `exp`, `nbf`, `iat` not in the future;
- `sub` and `amsc_project_context` present;
- the revocation list (`REVOCATION_CHECK`, `REVOCATION_FAIL_OPEN` as configured) and, with `USERINFO_CHECK`, the userinfo endpoint.

Pairing adds:

- **One audience, this server.** `aud` must hold exactly one value, equal to `LINK_PAIRING_AUDIENCE` (default `IRI_PUBLIC_URL`). A Keycard also valid at another audience is refused.
- **No temporary key.** A Keycard signed by a key `htcondor-iri test-token` installed is refused, as in the browser link.
- **`jti` present**, whatever `REVOCATION_CHECK` says.
- **Fresh.** The login time is `auth_time` when the Keycard carries it; otherwise, with `LINK_REQUIRE_AUTH_TIME = false`, `iat`. `iat` must be present in either case. The login time must be no earlier than the pairing's start less the leeway, and no older than `LINK_MAX_AGE` seconds (default 300) at the claim. With `LINK_REQUIRE_AUTH_TIME = true` (the default) a Keycard without `auth_time` is refused `stale`, as a browser proof is.
- **Once.** A Keycard (`iss`, `jti`) claims at most one pairing. The server remembers each `jti` it has seen at `/link/pair`, successful or not, until the Keycard's `exp`; a `jti` that has claimed a pairing, or has sent five unknown codes, is refused `401` `{"error": "replay"}`.

The server does not store the Keycard, log it, or send it anywhere but the provider's own userinfo endpoint when `USERINFO_CHECK` is on.

## The client

### `htcondor-iri pair`

A subcommand of the existing binary, which is published for Linux and macOS. It reads no HTCondor configuration and needs no server package: a user on a laptop unpacks the tarball. `pair` and not `link`, so it is not confused with the administrators' `htcondor-iri identity link`.

```
htcondor-iri pair [-token-file PATH] CODE
```

- **The token.** With `-token-file`, that file only. Otherwise WLCG bearer token discovery, in order: `BEARER_TOKEN`, the file `BEARER_TOKEN_FILE` names, `$XDG_RUNTIME_DIR/bt_u$UID`, `/tmp/bt_u$UID`. The first that exists is used; the command says which (the source, never the token). It never takes a token as an argument or reads one from standard input.
- **The server is the token's audience.** The command decodes the token's payload without verifying it and requires `aud` to be one `https://` URL (`http://` only for `localhost`, `127.0.0.1` or `::1`). It sends the token only to that URL's `/link/pair` and `/link/pair/confirm`. There is no option to name another server. A token whose `aud` is not such a URL is refused before anything is sent.
- **Before sending**, it refuses a token whose `exp` has passed or that has no `iat`. The server judges freshness; a `stale` answer is shown with the advice to get a new Keycard from AmSC and run the command again.
- **TLS** against the system's roots (`SSL_CERT_FILE` and `SSL_CERT_DIR` as Go reads them). No redirect is followed.
- **The confirmation** is read from the terminal (`/dev/tty`). Without a terminal the command stops before step 3. There is no option to skip it.
- **Output**: the identity it presents (issuer, subject, project, from the token's payload), the account and the server from step 2, then the number. Never the token, never the code's hash.
- **Exit status**: 0 when the number is printed, or the identity is already linked to this account; 1 for a refusal, printed with its reason; 2 for usage.

### With curl

For users without the binary, the user documentation gives the same two requests. The token reaches curl from a header file, as on the other pages ([Client tools](../using/clients.md#curl)):

```sh
(umask 077; printf 'Authorization: Bearer %s\n' "$(cat ~/.iri-token)" > ~/.iri-auth)
curl -s -H @$HOME/.iri-auth -H 'Content-Type: application/json' \
  -d '{"code": "K7QX-M2PD"}' https://iri.example.org/link/pair
```

Read `account` and `server` in the answer. If the account is yours and the server is the one you meant:

```sh
curl -s -H @$HOME/.iri-auth -H 'Content-Type: application/json' \
  -d '{"code": "K7QX-M2PD", "account": "alice"}' https://iri.example.org/link/pair/confirm
```

The second request is the confirmation: the server takes it only with the account name, so a curl user also states the account before a number is issued. The curl user chooses the URL; the documentation says to send the token only to the URL in its `aud`.

## Endpoints

| Route | Caller | What |
|---|---|---|
| `POST /web/api/identities/pairing` | The session | Start; answers the code |
| `GET /web/api/identities/pairing` | The session | The pairing's state, without the code |
| `DELETE /web/api/identities/pairing` | The session | Cancel |
| `POST /web/api/identities/pairing/confirm` | The session | The number; writes the link |
| `POST /link/pair` | A Keycard bearer | Claim |
| `POST /link/pair/confirm` | The same Keycard | Confirm the account; answers the number |

- `/link/pair` sits beside `/link/callback`, outside `/api/v2`: it is not an IRI Facility API operation, it is not in the served OpenAPI document, and it does not go through the API's authentication, which would refuse an unlinked Keycard. An `x-htcondor` extension is not used for the same reason.
- `/link/pair` and `/link/pair/confirm` exist only when the web interface is enabled and some provider has `LINK_PAIRING = true`; otherwise `404`.
- Bodies are JSON, at most 1 KiB, unknown members refused. A request with a `token`, `access_token` or `id_token` member, or any query string, is refused `400` before anything else.
- `/link/pair` and `/link/pair/confirm` are added to the login paths (`webLoginPaths`), limited per address. A refused Keycard is charged to the address's authentication-failure limit, as a refused API token is.

## Threat model

Requirements, and the mitigation that meets each.

### A Keycard someone else holds

Someone who holds a copy of a user's Keycard (from the user's files, a shared machine, or a service the request passed through on its way here) and has an account here pairs it to their own account. The user's later API calls then run in that account.

- Freshness: the Keycard's login time is after the pairing started and within `LINK_MAX_AGE`. A Keycard copied before the pairing began is refused.
- `aud` is this server alone, so a Keycard issued for another facility is refused.
- Each Keycard pairs at most once.
- First link wins: an identity already linked here cannot be paired to another account. Users who link their identity close this for themselves.
- The project map comes before links: a Keycard whose project the map lists keeps mapping there whatever its links.
- The user sees the account in `GET /account/whoami` and in every job's owner. An administrator finds the link with `htcondor-iri identity list -via pairing` and in the audit journal (`Peer`, `jti`), and removes it.

### Code interception

Someone who sees a user's pairing code (over a shoulder, a shared screen) claims it with their own Keycard. If confirmed, their identity acts as the user's account.

- The code lives 10 minutes and is claimed once; the user's own command, run afterwards, answers `code`.
- The link is written only from the session that started the pairing, after the number the claiming terminal printed is typed there. The interceptor's number is on the interceptor's terminal.
- The page shows the claimed identity, the address it was claimed from and when, and says to cancel if the user did not run the command.
- `IRI_ADMINS` accounts cannot pair.

### Code phishing

Someone starts a pairing in their own session and persuades a user to run `htcondor-iri pair <their code>`. The user's identity would act as the other person's account.

- The command shows the account and the server and requires the account name typed; the server requires it in the confirm request.
- The number is printed on the user's terminal; the other person must also obtain it from the user to finish.
- First link wins: a user whose identity is already linked is refused `taken` at the claim.

### The Keycard sent somewhere else

A command that sends the Keycard to a server an attacker names.

- The command sends the token only to its own `aud`; there is no server option. A pairing code carries no server.

### Guessing codes

- Codes are 40 bits and live 10 minutes; at most one per session and 1000 per server.
- The code is looked up only after a Keycard verifies, so guessing needs fresh Keycards; each Keycard gets five unknown codes.
- `/link/pair` is limited per address as a login, and refused Keycards are charged to the address's authentication-failure limit.
- Unknown codes are recorded in the audit journal at most once a minute per address.

### Forged starts

- A pairing starts only from `POST` with the session's CSRF token and same origin, as a browser link does.
- The code is in the start's answer only; the status route does not carry it.

### The browser link, compared

| | Browser link | Pairing |
|---|---|---|
| The proof | An ID token issued to this server's link client, from a code redeemed with PKCE at this server's callback | A Keycard for this server's audience, presented as a bearer |
| Who can hold the proof | Only this server | Every place the Keycard was stored or passed through |
| Freshness | A login at the issuer after the link began (`prompt=login`, `max_age`, `auth_time`) | Issued, or logged in with `auth_time`, after the pairing began, within `LINK_MAX_AGE` |
| Binding to the session | The sealed state cookie and the nonce | The code, and the number typed in the session |
| Confirmation | One, on the page | Two: the account at the terminal, the number on the page |
| Needs from the issuer | A registered client, `public` subjects | Keycards users can obtain on demand, with `iat` (and ideally `auth_time`) and `jti`, for this server's audience alone |

The browser link proves a login; pairing proves possession of a recent Keycard. A pairing proof is therefore weaker, and it is offered only where an administrator turns it on for a provider.

## Suspension, unlinking, administrators

- A suspended account cannot start a pairing (the `/web/api/*` check), its sessions end and their pairings with them, and `Linker.Link` refuses it at the last step. The claim checks the account's standing too and answers `403` `suspended`.
- A link made by pairing is a link like any other: it maps through the provider while `LINKS = true`, maps to an account the suspension check then refuses while that account is suspended, and is removed by the user on the Identities page, by an administrator, or with `htcondor-iri identity unlink`.
- `Via` gains `pairing`, in the link, the admin API's schema, the Identities page and `htcondor-iri identity list`, which gains `-via`.
- A Keycard revoked at AmSC after a pairing does not remove the link; the link maps later Keycards of the same subject.
- Turning `LINK_PAIRING` off ends pending pairings for that provider at their next step; links made by pairing stay.

## Settings

| Knob | Default | Meaning |
|---|---|---|
| `IRI_AUTH_<p>_LINK_PAIRING` | `false` | Users may link this provider's identities by pairing. Needs `LINKS = true`, `TYPE = amsc_keycard`, `IRI_WEB_ENABLE` and `IRI_PUBLIC_URL`; otherwise a configuration error |
| `IRI_AUTH_<p>_LINK_PAIRING_AUDIENCE` | `IRI_PUBLIC_URL` | The one `aud` a pairing Keycard must carry. Must be one of `AUDIENCE` |
| `IRI_AUTH_<p>_LINK_MAX_AGE` | `300` | As for a browser link; for pairing, the age of the Keycard's login time at the claim |
| `IRI_AUTH_<p>_LINK_REQUIRE_AUTH_TIME` | `true` | As for a browser link; `false` lets `iat` stand in for `auth_time` |

The pairing lifetime (10 minutes), the code length, the number's length and tries, and the per-Keycard limit are constants, as `linkPendingLifetime` is.

`oidc` providers are refused `LINK_PAIRING` until one needs it; an OIDC issuer that serves this server's tokens usually registers a link client too.

## Audit and metrics

Audit events (the journal of [Admin actions](admin-actions.md)):

| Event | When | Details |
|---|---|---|
| `app.iri.identity.pairing` | Each step: `Step` `started`, `claimed`, `confirmed`, `cancelled`, `expired` | `Pairing` (the id), `Provider`, `Issuer`, `IdentitySubject`, `Project`, `KeycardId` (`jti`), `Peer`, `Surface` |
| `app.iri.identity.linked` | The link is written | As today, `Via` `pairing`, plus `Pairing` |
| `app.iri.identity.link_refused` | Any refusal | As today, `Via` `pairing`, `Step`, and the reason: today's, plus `code`, `mismatch`, `replay` |

- `Surface` is `web` for the session's steps and `pairing` for `/link/pair` and `/link/pair/confirm`; `Actor` there is `<provider>:<sub>`, as SCIM clients are `scim:<client>`.
- Neither the code, its hash, the number nor the Keycard is recorded or logged.
- `code` refusals are recorded at most once a minute per address.

Metric: `iri_identity_pairings_total{provider, step, outcome}`, `step` one of `start`, `claim`, `confirm`, `link`, `outcome` `ok` or a refusal reason. Every label value comes from a fixed list.

## Failure modes

| Failure | Behaviour |
|---|---|
| The server restarts mid-pairing | The pairing is gone; claim answers `code`; the page, reloaded, shows none. The user starts again. |
| htcondordb down | The claim reads the links table (`taken`, `already_linked`) and the last step writes it: either answers `503` with `Retry-After: 30`, as other link writes do. |
| AmSC JWKS or revocation list unreachable | As on an API call: a key not cached refuses the Keycard; the revocation lookup follows `REVOCATION_FAIL_OPEN`. |
| The account directory cannot answer | `503`, as `Linker.Check` answers today. |
| The two command requests reach different server processes | The second answers `code`. See Open questions, 6. |

## Implementation plan

1. `auth/amsc`: `Identify(ctx, bearer) (Identity, error)`, the checks of `Authenticate` without `mapUser`, refusing temporary keys and a missing `jti`; `Identity` carries `iss`, `sub`, `jti`, `iat`, `auth_time`, `exp`, the project, `name`, `email`, `aud`.
2. `auth/config.go`: `LINK_PAIRING` and `LINK_PAIRING_AUDIENCE` in `LinkSettings`, their validation, and a `Pairer` interface beside `LinkProver`. `docs/operating/configuration.md` lists the knobs (`TestKnobs`).
3. `identity`: `ViaPairing`; reasons `code`, `mismatch`, `replay`; `AuditPairing`; `Pairings`, the in-memory table and its state machine (code generation and normalization, hashing, lifetimes, one per session, the cap, the `jti` memory and its limits, the number and its tries), with an injected clock.
4. `webui/pairing.go`: the four session routes and `/link/pair`, `/link/pair/confirm`; ending a session's pairing with the session; `providerView` gains `pairing`.
5. `web/app/identities`: the pairing panel (code, command, countdown, the claimed identity, the number field, cancel), below the browser login.
6. `cmd/htcondor-iri/pair.go` and the command table; `webLoginPaths` gains the two routes; `identity list -via`; `internal/admin/schema.go` gains `pairing`.
7. `internal/metrics`: the counter.
8. Documentation: `docs/using/identities.md` (Link from the command line, with the curl recipe, and the refusals), `docs/operating/authentication.md` (Linked identities: pairing, its requirements, the changed rule), `docs/design_notes/identity-linking.md` (the rule, `Via`, reasons).

## Test plan

Each test counts its checks or cases.

- `identity` unit tests over `Pairings` with a fake clock: expiry at 10 minutes in each state; a second claim refused; a new start replaces the old; the cap; normalization (`k7qx m2pd`, `K7QXM2PD`, `I`/`L`/`O`); the `jti` once and five-unknown-codes limits; three wrong numbers; a pairing of an ended session refused.
- `auth/amsc`: `Identify` refuses a bad signature, another issuer, a second `aud` value, a missing `jti`, a temporary key, a revoked `jti`; accepts a Keycard with no account mapping.
- `webui` handler tests with `test/tokenissuer` minting Keycard-shaped tokens: the whole flow writes one link with `Via` `pairing`; `iat` before the start and `iat` older than `LINK_MAX_AGE` are `stale`; `auth_time` missing with `LINK_REQUIRE_AUTH_TIME = true` is `stale`; interception (a second subject's claim after the first) is `code`; a confirm with another `jti` or account is refused; `taken` and `already_linked`; a suspended account at each step; `LINK_PAIRING` turned off mid-pairing; CSRF and same origin on the session routes; an `IRI_ADMINS` account refused; a body with a `token` member, and any query string, refused at `/link/pair`; no log line or audit event contains the token, the code or the number (the test searches the captured log and journal for them).
- `cmd/htcondor-iri`: the client against an `httptest` TLS server: WLCG discovery order; `-token-file`; `aud` not a URL, `http://` to a non-loopback host, an expired or old token refused before any request; no redirect followed (the test server redirects and counts requests at the second host: zero); the confirmation read from an injected terminal, a wrong account name sending nothing; the token absent from standard output and standard error.
- Tier 1 (`test/integration/identity`): an `amsc_keycard` provider over `test/tokenissuer` with `LINKS` and `LINK_PAIRING`; a session of `alice` starts, the client pairs, the session confirms; then `GET /account/whoami` with a new Keycard of that subject answers `alice`; `htcondor-iri identity list -via pairing` lists it; unlinking stops it within `IRI_LINK_CACHE_TTL`.
- `go test ./docs` for the documentation changes.

## Open questions

For the maintainers:

1. Is the rule in [The rule this changes](#the-rule-this-changes) acceptable: a token presented only as a bearer to its own audience, from a command-line client, with no page or form taking one? Nothing is built until this is answered.
2. Administrators excluded from pairing (proposed), or allowed with the same checks?
3. `LINK_REQUIRE_AUTH_TIME = true` makes pairing need `auth_time` in the Keycard. If AmSC's Keycards do not carry it, should pairing accept `iat` by default, or stay off until they do?
4. The six-digit number typed on the page (proposed), or a button that confirms the identity shown? The number is what stops an intercepted code; the button is one step less.
5. Is a curl recipe in the user documentation wanted, or only the command?
6. Pairings in memory (proposed, like the sessions), or an htcondordb table so several server processes can serve one name?

For AmSC:

1. What `aud` do Keycards carry: one value per facility, equal to the facility's registered URL? Pairing needs exactly one audience naming this server.
2. How do users obtain copies of their Keycards (a download page, a command, a personal access token), and can they get a new one on demand? Pairing needs one issued after the pairing starts.
3. Do Keycards carry `iat`, `auth_time` and `jti`, and do user-obtained copies differ from those the toolkit uses?
4. What is a Keycard's lifetime, and that of a personal access token?
5. Do Keycards, or the userinfo endpoint, carry a name or email the confirmation page can show?
6. Is a public client for the browser link possible? With one, the browser link replaces pairing for AmSC.
