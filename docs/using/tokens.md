# Getting a token

Every operation outside the public `facility`, `status` and resource listings needs a bearer token:

```
Authorization: Bearer <token>
```

The token is a JWT from an issuer Example Facility trusts, issued for this server (its `aud` claim). The server checks its signature, issuer, audience and expiry, then maps it to one local account on `ap.example.org`. A token that maps to no account is refused. Which issuers are trusted is the facility's choice; the two kinds below are the ones the server supports.

## AmSC Keycard tokens

The American Science Cloud (AmSC) issues Keycard tokens to its users. Follow AmSC's instructions to get one, with the AmSC project you want to work under as the active project.

- The token's `amsc_project_context` claim is your active AmSC project. The facility maps each AmSC project it serves to a local account, and may admit only named AmSC users (`sub`) to a project.
- The facility checks every token against AmSC's revocation list. A revoked token is refused.
- The same AmSC project is usually the account you charge: pass it as `attributes.account` when you submit a job.

The AmSC toolkit (`amscrot-py`) reads the token from its credentials file; see [Client tools](clients.md).

## OIDC tokens (CILogon)

A facility may also accept tokens from an OpenID Connect issuer such as CILogon. The facility maps your identity at that issuer (issuer and `sub`) to a local account, and tells you which OIDC client to get the token from so that its audience is this server.

## Check the token

`GET /account/whoami` answers with the account your token maps to:

```sh
(umask 077; printf 'Authorization: Bearer %s\n' "$(cat ~/.iri-token)" > ~/.iri-auth)
curl -s -H @$HOME/.iri-auth https://iri.example.org/api/v2/account/whoami
```

```json
{
  "attributes": {
    "issuer": "https://cilogon.org",
    "provider": "cilogon",
    "subject": "http://cilogon.org/serverA/users/1234"
  },
  "username": "alice"
}
```

The first line writes the header to a file only you can read; `curl -H @file` reads it from there, so the token stays out of the process list ([Client tools](clients.md#curl)).

A refused token gets `401 Unauthorized` with a `WWW-Authenticate: Bearer` header. The answer is the same whatever the reason: no token, an expired or revoked token, an issuer or audience the server does not accept, or an identity or AmSC project with no local account. The facility's administrators can find the reason in the server's log.

Keep the token in a file only you can read.
