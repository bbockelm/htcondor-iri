# Off-host

In the off-host topology (`IRI_TOPOLOGY = REMOTE`) the server runs on its own host and reaches the AP's schedd, on `ap.example.org`, over the network. No signing key leaves the AP. Instead the server is a SciTokens issuer, `https://iri.example.org/issuer`: it signs a short-lived token for each user it acts as, and the AP maps the issuer's tokens to local accounts through one line in its mapfile. Deleting that line revokes the server.

The off-host topology serves an Access Point (`IRI_BACKEND = AP`). An HTCondor-CE runs the server [co-located](ce.md).

What differs from a [co-located](colocated.md) deployment:

- Filesystem tasks still run on the AP, as the user, so `/usr/sbin/htcondor-iri` must be installed on the AP too.
- Job paths (`directory`, `stdout_path`) and filesystem roots name paths on the AP.
- A job must name its `directory`: the server cannot look up users' home directories.
- Filesystem resources' status is not checked; only incidents change it.

## On the IRI host

### Install and configure

[Install](install.md) the RPM or Debian package. This host runs no HTCondor daemons. The package's systemd unit runs the server as `htcondor-iri` with `CONDOR_CONFIG=/etc/htcondor-iri/condor_config`; that file reads `/etc/htcondor-iri/config.d/` and keeps the signing keys in `/etc/htcondor-iri/passwords.d/`. Run the commands on this page the same way:

```sh
iri() { sudo -u htcondor-iri env CONDOR_CONFIG=/etc/htcondor-iri/condor_config htcondor-iri "$@"; }
```

The host needs a signing key of its own. It encrypts the issuer's private keys at rest and is never sent anywhere:

```sh
sudo -u htcondor-iri sh -c 'umask 077; head -c 48 /dev/urandom > /etc/htcondor-iri/passwords.d/POOL'
```

Back it up. Without it the issuer's keys cannot be opened, and the server refuses to start rather than make new ones.

Put this in `/etc/htcondor-iri/config.d/90-htcondor-iri.conf`:

```
# The pool the AP belongs to.
COLLECTOR_HOST = cm.example.org
# Trust the AP's host certificate in the SCITOKENS handshake.
AUTH_SSL_CLIENT_CAFILE = /etc/pki/tls/certs/ca-bundle.crt

IRI_BACKEND = AP
IRI_TOPOLOGY = REMOTE
IRI_SCHEDD_NAME = ap.example.org
IRI_STATE_DIR = /var/lib/htcondor-iri

IRI_LISTEN = :443
IRI_PUBLIC_URL = https://iri.example.org
IRI_TLS_CERTIFICATE_FILE = /etc/htcondor-iri/tls.crt
IRI_TLS_KEY_FILE = /etc/htcondor-iri/tls.key

IRI_FACILITY_NAME = Example Facility
IRI_FACILITY_SHORT_NAME = example
IRI_COMPUTE_RESOURCES = pool
IRI_FILESYSTEMS = home
IRI_FILESYSTEM_home_ROOT = /home

IRI_AUTH_PROVIDERS = cilogon
IRI_AUTH_cilogon_TYPE = oidc
IRI_AUTH_cilogon_ISSUER = https://cilogon.org
IRI_AUTH_cilogon_AUDIENCE = https://iri.example.org
IRI_AUTH_cilogon_MAPFILE = /etc/htcondor-iri/cilogon.map
```

`cm.example.org` stands for the pool's central manager. With no collector to ask, set `IRI_SCHEDD_ADDRESS` to the schedd's address and `IRI_HTCONDORDB_ADDRESS` to htcondordb's.

- `IRI_SCHEDD_NAME` names the schedd; its host part, `ap.example.org`, is the `aud` of the issuer's tokens (`IRI_ISSUER_AUDIENCE`).
- The TLS key pair must be readable by `htcondor-iri`.
- The issuer's URL is `IRI_PUBLIC_URL` followed by `/issuer` unless `IRI_ISSUER_URL` says otherwise. It must be `https`, and the AP must trust its certificate: the AP's SciTokens library fetches the issuer's keys over HTTPS only. Serve TLS from the server itself, as above, or from a proxy in front of it ([Behind a reverse proxy](configuration.md#behind-a-reverse-proxy)).
- The package's systemd unit grants the server `CAP_NET_BIND_SERVICE` and no other capability, so it can listen on port 443 as `htcondor-iri`. The server gives the capability up once its sockets are bound, so the commands it runs do not inherit it.
- The server keeps its audit journal in `$(LOG)/iri/IriAuditLog` (by default `/var/lib/htcondor-iri/log/iri/`) and records the tokens it issues there ([Co-located: audit journal](colocated.md#audit-journal)). `systemctl reload htcondor-iri` rereads the configuration as `condor_reconfig` does co-located.

### Create the issuer

```sh
iri config check
iri issuer init
```

`init` creates the keystore, `$(IRI_STATE_DIR)/issuer.json`, with a key for each configured algorithm, sealed with the host's signing key, and prints the AP's configuration. `serve` also creates any key that is missing.

### Start

```sh
sudo systemctl enable --now htcondor-iri
sudo journalctl -u htcondor-iri
```

The issuer's discovery document and keys are then at:

```sh
curl -s https://iri.example.org/issuer/.well-known/openid-configuration
curl -s https://iri.example.org/issuer/jwks
```

## On the AP

Run on the IRI host:

```sh
iri issuer schedd-config
```

It prints what the AP's administrator adds:

1. `CERTIFICATE_MAPFILE`, if the AP does not set one already, and the issuer's audience in `SCITOKENS_SERVER_AUDIENCE`.
2. The mapfile line. It maps a token from the issuer to the local account its subject names, and only for subjects that are valid account names:

   ```
   SCITOKENS ^<issuer URL, as a regular expression>,([A-Za-z_][A-Za-z0-9_.-]*)$ \1
   ```

   `iri issuer schedd-config -mapfile-line` prints the exact line alone.
3. The schedd accepts `SCITOKENS` for `READ` and `WRITE` (the default with `use security:recommended`) and has a host certificate (`AUTH_SSL_SERVER_CERTFILE`, `AUTH_SSL_SERVER_KEYFILE`) that the IRI host trusts.
4. The AP's system trust store trusts the IRI host's HTTPS certificate.

Apply it and run `condor_reconfig` on the AP. Also give htcondordb's incident and event tables to the server's identity and shorten the job queue log's flush delay, as for a co-located AP ([htcondordb](htcondordb.md)).

## Check

From a client:

```sh
curl -s -H "Authorization: Bearer $(cat ~/.iri-token)" https://iri.example.org/api/v2/account/whoami
```

Submit a job with a client tool ([Client tools](../using/clients.md)). On the AP, `condor_q` shows it owned by the mapped user, and the schedd's log (`SCHEDD_DEBUG = D_COMMAND`) shows the user authenticated with `SCITOKENS`. With the mapfile line removed, every request that reaches the schedd fails and nothing is submitted.

## Issuer keys and algorithms

The issuer's keys are in `$(IRI_STATE_DIR)/issuer.json`, sealed with the signing keys in the IRI host's own `SEC_PASSWORD_DIRECTORY`. A writer holds `issuer.json.lock` and renames a complete new file into place. A server started as root gives the keystore to `IRI_SERVICE_USER` before it gives up root.

| Knob | Default | Meaning |
|---|---|---|
| `IRI_ISSUER_ALGORITHM` | `RS256` | The algorithm that signs tokens. |
| `IRI_ISSUER_STANDBY_ALGORITHMS` | `RS256, ML-DSA-44` | Algorithms whose keys are kept and published in the JWKS but never sign. The signing algorithm is dropped from the list. |

Supported algorithms: `RS256` (RSA-3072 keys), `ES256` (P-256), and `ML-DSA-44`, `ML-DSA-65`, `ML-DSA-87` (RFC 9964). Keys of an algorithm in neither knob are not published and never sign.

The server refuses to sign with an algorithm its HTCondor client library cannot present to a schedd; this build presents `RS256` and `ES256` only. ML-DSA keys can be standby keys: a verifier reads only the key whose `kid` a token names, so publishing them does not affect schedds that cannot use them. A schedd verifies ML-DSA tokens only with a scitokens-cpp that supports ML-DSA (not yet in a release; it needs OpenSSL 3.5 or later).

### Sign with P-256

```
IRI_ISSUER_ALGORITHM = ES256
```

`RS256` stays published as a standby key.

### Stop using an algorithm

Remove `IRI_ISSUER_ALGORITHM`, or set it to a standby algorithm, then restart the server (`systemctl restart htcondor-iri`). It signs at once with the already-published standby key, and the old algorithm's keys leave the JWKS.

### Switch to an algorithm that was not standby

Set `IRI_ISSUER_ALGORITHM` to it and restart. The server makes a key that signs at once and logs a warning. Schedds refuse its tokens until they refetch the JWKS, for up to 10 minutes. List the next algorithm in `IRI_ISSUER_STANDBY_ALGORITHMS` a restart ahead of the switch.

### Rotation

`htcondor-iri issuer rotate` adds a key for every configured algorithm (`-algorithm X` for one). A new key is published at once and signs after `IRI_ISSUER_KEY_LEAD` (900 seconds); `-now` signs with it at once. A replaced key stays published for the token lifetime plus 5 minutes, so tokens it signed stay verifiable until they expire.

`htcondor-iri issuer list` shows the signing and standby algorithms and each key's state: `pending`, `active`, `retiring`, `standby`, or `unpublished (algorithm not configured)`. `htcondor-iri issuer jwks` prints the published key set.

## Commands

```
htcondor-iri issuer init            create a key for each configured algorithm; print the AP's configuration
htcondor-iri issuer list            the algorithms, and each key and its state
htcondor-iri issuer rotate [-now] [-algorithm X]   add a key for each configured algorithm, or for X
htcondor-iri issuer jwks            the published key set
htcondor-iri issuer schedd-config   the AP's configuration; -mapfile-line for the mapfile line alone
```

Run them on the IRI host as `htcondor-iri` with `CONDOR_CONFIG=/etc/htcondor-iri/condor_config`, as the `iri` function above does.
