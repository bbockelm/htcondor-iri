# Linking identities

A token from CILogon or an AmSC Keycard acts as your account on Example Facility when the facility's administrators map it, or when you link that identity to your account yourself. A linked identity maps every token of that issuer and subject to your account.

Linking is offered for the issuers the facility enables; the web interface's **Linked identities** page lists them. It is not shown when the facility enables none.

## Link an identity

Log in to the web interface at `https://iri.example.org` and open **Linked identities**. A login older than 15 minutes is asked to log in again first.

Prove the identity one of two ways:

- **Log in at the issuer.** Press the issuer's button; its login page asks you to sign in again, and sends you back.
- **Paste a token.** Mint a token from the issuer, paste it within 5 minutes, and press **Check token**. The page names the audience the token must carry when the facility requires one.

Either way the page then shows the identity and your account: "Link this CILogon identity to `alice`?". **Confirm** makes the link; **Cancel** drops it.

From then on, a token of that identity reaches the API as your account; `GET /account/whoami` shows it ([Getting a token](tokens.md#check-the-token)):

```sh
(umask 077; printf 'Authorization: Bearer %s\n' "$(cat ~/.iri-token)" > ~/.iri-auth)
curl -s -H @$HOME/.iri-auth https://iri.example.org/api/v2/account/whoami
```

## Refusals

| Shown | Why |
|---|---|
| Linked to another account | The identity is linked to another account. It must be unlinked there first, by that account or an administrator. |
| Too old | The login at the issuer, or the token, is older than the facility accepts. Prove it again. |
| Not verified | The token's signature, issuer, audience or lifetime is refused, or the token was already used to link. |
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
