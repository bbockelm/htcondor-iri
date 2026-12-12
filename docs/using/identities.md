# Linking identities

A token from CILogon or an AmSC Keycard acts as your account on Example Facility when the facility's administrators map it, or when you link that identity to your account yourself. A linked identity maps every token of that issuer and subject to your account.

Linking is offered for the issuers the facility enables; the web interface's **Linked identities** page lists them. It is not shown when the facility enables none.

You link an identity by signing in at its issuer, through the web interface. The facility never asks you for a token.

## Link an identity

Log in to the web interface at `https://iri.example.org` and open **Linked identities**. A login older than 15 minutes is asked to log in again first.

Press **Log in at** the issuer. Its login page asks you to sign in again, and sends you back. The page then shows the identity you signed in as and your account: "Link this CILogon identity to `alice`?". **Link it** makes the link; **Cancel** drops it.

Some issuers offer no login page for linking (a service that only issues tokens). The page says so for them: ask the facility's administrators to link the identity to your account, or your site's provisioning system links it.

From then on, a token of that identity reaches the API as your account; `GET /account/whoami` shows it ([Getting a token](tokens.md#check-the-token)):

```sh
(umask 077; printf 'Authorization: Bearer %s\n' "$(cat ~/.iri-token)" > ~/.iri-auth)
curl -s -H @$HOME/.iri-auth https://iri.example.org/api/v2/account/whoami
```

## Refusals

| Shown | Why |
|---|---|
| Linked to another account | The identity is linked to another account. It must be unlinked there first, by that account or an administrator. |
| Too old | The login at the issuer is older than the facility accepts. Start the link again and sign in at the issuer. |
| Not verified | The issuer's answer to the login could not be verified. |
| Privileged account | Privileged accounts cannot link identities. |
| Suspended | Your account is suspended on ap.example.org. |

## Remove a link

Press **Unlink** beside it. Tokens of that identity stop acting as your account within 30 seconds.

## Suspended accounts

An account suspended on ap.example.org (`condor_qusers -disable`) is refused with `403` on every request, whatever the token:

```json
{
  "type": "https://iri.example.org/problems/account-suspended",
  "title": "Forbidden",
  "status": 403,
  "detail": "The account alice is suspended on ap.example.org: Account review"
}
```

Its web interface logins end, and it cannot log in again until the facility makes it active. Links are kept.
