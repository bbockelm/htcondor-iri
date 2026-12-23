# Off-host

In the off-host topology (`IRI_TOPOLOGY = REMOTE`) the server runs on its own host and reaches the AP's schedd, on `ap.example.org`, over the network. No signing key leaves the AP. Instead the server is a SciTokens issuer, `https://iri.example.org/issuer`: it signs a short-lived token for each user it acts as, and the AP maps the issuer's tokens to local accounts through one line in its mapfile. Deleting that line revokes the server. On an AP that runs htcondor-api, the server can instead act with each user's own grant ([Grants through htcondor-api](#grants-through-htcondor-api)).

The off-host topology serves an Access Point (`IRI_BACKEND = AP`) or an HTCondor-CE (`IRI_BACKEND = CE`, [In front of an HTCondor-CE](#in-front-of-an-htcondor-ce)).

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

Put this in `/etc/htcondor-iri/config.d/90-htcondor-iri.conf`; the package's `condor_config` already sets `IRI_TOPOLOGY = REMOTE`:

```
# The pool the AP belongs to.
COLLECTOR_HOST = cm.example.org
IRI_SCHEDD_NAME = ap.example.org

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

- The package's `condor_config` uses `security:recommended`, which requires authentication on every connection. When the pool's collector answers queries without authentication, as the OSPool's does, set `SEC_CLIENT_AUTHENTICATION = OPTIONAL`: the server then queries the collector anonymously and still authenticates to the schedd and htcondordb, which require it. Without it, every collector query (locating the schedd and htcondordb, the compute status's slot check) fails with `no compatible authentication methods found`. Set `IRI_ADVERTISE = false` when the collector does not take the server's ad.
- `IRI_SCHEDD_NAME` names the schedd; its host part, `ap.example.org`, is the `aud` of the issuer's tokens (`IRI_ISSUER_AUDIENCE`).
- The TLS key pair must be readable by `htcondor-iri`. Without `IRI_TLS_CERTIFICATE_FILE` and `IRI_TLS_KEY_FILE` the server uses this host's HTCondor certificate (`AUTH_SSL_SERVER_CERTFILE`, `AUTH_SSL_SERVER_KEYFILE`), and refuses to start when `htcondor-iri` cannot read it.
- The server trusts the AP's host certificate in the `SCITOKENS` handshake through the system trust store; `AUTH_SSL_CLIENT_CAFILE` or `AUTH_SSL_CLIENT_CADIR` add a private CA.
- The issuer's URL is `IRI_PUBLIC_URL` followed by `/issuer` unless `IRI_ISSUER_URL` says otherwise. It must be `https`, and the AP must trust its certificate: the AP's SciTokens library fetches the issuer's keys over HTTPS only. Serve TLS from the server itself, as above, or from a proxy in front of it ([Behind a reverse proxy](configuration.md#behind-a-reverse-proxy)).
- The package's systemd unit grants the server `CAP_NET_BIND_SERVICE` and no other capability, so it can listen on port 443 as `htcondor-iri`. The server gives the capability up once its sockets are bound, so the commands it runs do not inherit it.
- The server keeps its audit journal in `$(LOG)/IriAuditLog` (by default in `/var/lib/htcondor-iri/log/`) and records the tokens it issues there ([Co-located: audit journal](colocated.md#audit-journal)). `systemctl reload htcondor-iri` rereads the configuration as `condor_reconfig` does co-located.

### Create the issuer

```sh
iri config check
iri issuer init
```

`init` creates the host's signing key, `/etc/htcondor-iri/passwords.d/POOL`, if the directory holds none; then the keystore, `$(IRI_STATE_DIR)/issuer.json`, with a key for each configured algorithm, sealed with the signing key; and prints the AP's configuration. `serve` creates whichever of them is missing.

The signing key encrypts the issuer's private keys at rest and is never sent anywhere. Back it up. Once the keystore exists, neither command makes a new signing key: without the old one the server refuses to start.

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

Apply it and run `condor_reconfig` on the AP. The package's `60-htcondor-iri.conf` on the AP already gives htcondordb's `iri_*` tables to the server's identity ([htcondordb](htcondordb.md)).

## Check

From a client, with the token in a header file as in [Client tools](../using/clients.md#curl):

```sh
(umask 077; printf 'Authorization: Bearer %s\n' "$(cat ~/.iri-token)" > ~/.iri-auth)
curl -s -H @$HOME/.iri-auth https://iri.example.org/api/v2/account/whoami
```

Submit a job with a client tool ([Client tools](../using/clients.md)). On the AP, `condor_q` shows it owned by the mapped user, and the schedd's log (`SCHEDD_DEBUG = D_COMMAND`) shows the user authenticated with `SCITOKENS`. With the mapfile line removed, every request that reaches the schedd fails and nothing is submitted.

## Grants through htcondor-api

With `IRI_USER_CREDENTIALS = htcondor-api` the server runs no issuer. Each user connects their account by logging in to the [web interface](web-interface.md) through htcondor-api on the AP. The login gives the server a grant whose access tokens are IDTOKENs for that user, and the server acts as the user with them. For its own reads and writes the server uses an IDTOKEN for `htcondor-iri@<UID_DOMAIN>` that the AP's administrator issues. The AP needs no mapfile line and no `SCITOKENS` settings. This mode serves an AP only (`IRI_BACKEND = AP`).

### On the IRI host

In place of the issuer, site login ([Site login](authentication.md#site-login-htcondor_api)) is the web interface's provider:

```
IRI_USER_CREDENTIALS = htcondor-api

IRI_AUTH_PROVIDERS = site cilogon
IRI_AUTH_site_TYPE = htcondor_api
IRI_AUTH_site_ISSUER = https://ap.example.org

IRI_WEB_ENABLE = true
IRI_WEB_PROVIDER = site
IRI_WEB_CLIENT_ID = <the client htcondor-api's administrator created>
IRI_WEB_CLIENT_SECRET_FILE = /etc/htcondor-iri/site.secret
```

- `IRI_WEB_SCOPES` defaults to `openid offline_access htcondor:idtoken condor:/READ condor:/WRITE`. `htcondor:identity` is an error in this mode. Without `offline_access` or `htcondor:idtoken` the server warns, and logins give no grant.
- The grants are kept in htcondordb's `iri_identity_links` table, sealed with a key from the keystore, `$(IRI_STATE_DIR)/issuer.json`. The server's first start creates the keystore, and `/etc/htcondor-iri/passwords.d/POOL` when the directory holds none. Back up `POOL`: without it the stored grants cannot be read and every user logs in again. With `IRI_IDENTITY_STORE = memory` the grants are lost at a restart.
- The server's token goes in `/etc/htcondor-iri/tokens.d/` (`SEC_TOKEN_SYSTEM_DIRECTORY` in the package's `condor_config`; `SEC_TOKEN_DIRECTORY` overrides it), readable by `htcondor-iri`. The server uses the unexpired token whose subject is `IRI_SERVICE_USER@$(UID_DOMAIN)`, and rereads the directory when it changes, every minute, and when the token expires.
- Run one server per AP. A refresh token is good for one refresh; two servers using the same grants end them.

### On htcondor-api

htcondor-api's administrator registers the client: confidential, the `authorization_code` and `refresh_token` grant types, redirect URI `https://iri.example.org/login/callback`, and the scopes `openid`, `offline_access`, `htcondor:idtoken`, `condor:/READ` and `condor:/WRITE`. The secret goes in `IRI_WEB_CLIENT_SECRET_FILE`.

A grant lasts as long as htcondor-api keeps it. htcondor-api ends a grant that goes without a refresh for longer than `HTTP_API_OAUTH2_MAX_GRANT_LIFETIME` or `HTTP_API_OAUTH2_REFRESH_TOKEN_LIFESPAN` (30 days each by default). The server refreshes a grant only when it acts for the user and the access token has less than a fifth of its lifetime (`HTTP_API_OAUTH2_ACCESS_TOKEN_LIFESPAN`) left. Once a grant has ended, the user logs in again and consents again.

### On the AP

Run on the IRI host:

```sh
iri issuer schedd-config
```

With `IRI_USER_CREDENTIALS = htcondor-api` it prints what the AP's administrator adds:

1. The owners of htcondordb's `iri_*` tables. The package's `60-htcondor-iri.conf` gives them to `condor@$(UID_DOMAIN)` and `htcondor-iri@$(UID_DOMAIN)`, so with the default `IRI_SERVICE_USER` there is nothing to add. With another `IRI_SERVICE_USER` it prints every `HTCONDORDB_TABLE_IRI_*_OWNER` set to that account, for a file that sorts after the package's, such as `/etc/condor/config.d/61-htcondor-iri-offhost.conf`; `condor_reconfig` applies them.
2. The command that creates the server's token, run on the AP:

   ```sh
   condor_token_create -identity htcondor-iri@<UID_DOMAIN> -authz READ -authz WRITE > htcondor-iri.token
   ```

   `<UID_DOMAIN>` is the AP's (`condor_config_val UID_DOMAIN`). Copy the file to `/etc/htcondor-iri/tokens.d/` on the IRI host.
3. The schedd and htcondordb accept `IDTOKENS` for `READ` and `WRITE` (the default with `use security:recommended`).

`htcondor-iri@<UID_DOMAIN>` is not a queue superuser. Everything the server does to a user's jobs, the allocation enforcer's holds and releases included, uses that user's grant; for a user with no live grant it fails, is logged and counted, and the enforcer tries again on its next pass. The `issuer` subcommands other than `schedd-config` refuse to run.

### Users

A request that reaches the schedd for a user who has not logged in through the web interface fails with `403` and the problem type `account-not-connected`. When htcondor-api ends the grant (`invalid_grant`), the server drops it and requests fail with `account-connection-ended`; both tell the user to sign in to the web interface. Logging out of the web interface keeps the grant. A new login replaces the stored grant and revokes the one it replaces.

## In front of an HTCondor-CE

The server can front an HTCondor-CE from a host of its own. Everything above applies, with the CE in place of the AP; this section lists what differs. The CE's schedd, its collector and htcondordb all answer on the CE's port, 9619.

### On the IRI host

In `/etc/htcondor-iri/config.d/90-htcondor-iri.conf`, in place of the AP's settings:

```
# The CE's collector.
COLLECTOR_HOST = ap.example.org:9619
# The CE's UID_DOMAIN (condor_ce_config_val UID_DOMAIN on the CE).
UID_DOMAIN = users.htcondor.org
# Trust the CE's host certificate in the SCITOKENS handshake.
AUTH_SSL_CLIENT_CADIR = /etc/grid-security/certificates

IRI_BACKEND = CE
IRI_SCHEDD_NAME = ap.example.org

# One compute resource per batch queue, as on a co-located CE.
IRI_COMPUTE_RESOURCES = debug
IRI_COMPUTE_debug_QUEUE = debug
```

The listener, TLS, facility, filesystem and authentication settings are those of the AP example above. Queues, routes and batch requests work as on a co-located CE ([HTCondor-CE](ce.md#queues-and-routes)), except:

- The route check before each submit runs as a local-universe job on the CE, as the user: `htcondor-iri ce-route match`, and `ce-route route` for a multi-node job. It adds about a second to each submit. `IRI_CE_JOB_ROUTER_INFO` is not read; the job runs `/usr/bin/condor_ce_job_router_info`.
- `IRI_ACCOUNT_SOURCE = slurm` runs `sacctmgr` and `sshare` on the IRI host, so it needs Slurm's client commands there, set up for the cluster.

### On the CE

Install the package on the CE too: task and route-check jobs run `/usr/sbin/htcondor-iri` there. Then run on the IRI host:

```sh
iri issuer schedd-config
```

With `IRI_BACKEND = CE` it prints what the CE's administrator adds:

1. Configuration for `/etc/condor-ce/config.d/62-htcondor-iri-offhost.conf`. The package installs that file with every line commented out; the printed lines carry this server's values:

   ```
   SCITOKENS_SERVER_AUDIENCE = $(SCITOKENS_SERVER_AUDIENCE) ap.example.org
   HTCONDORDB.SEC_DEFAULT_AUTHENTICATION_METHODS = $(SEC_DEFAULT_AUTHENTICATION_METHODS), SCITOKENS
   START_LOCAL_UNIVERSE = TARGET.Cmd =?= "/usr/sbin/htcondor-iri" && TARGET.TransferExecutable =?= false && TARGET.Arguments =?= undefined && ((TARGET.IriTask =?= true && regexp("^fsop [a-z]+$", TARGET.Args ?: "")) || (TARGET.IriRouteCheck =?= true && regexp("^ce-route (match|route)$", TARGET.Args ?: "")))
   ```

   `START_LOCAL_UNIVERSE` admits the server's filesystem task jobs and route-check jobs, each running the installed binary with fixed arguments, and nothing else. It replaces the co-located expression ([HTCondor-CE](ce.md#let-task-jobs-run-in-the-local-universe)); a later file in `config.d` that sets it again wins. The package's `60-htcondor-iri.conf` gives htcondordb's `iri_*` tables to `condor` and `htcondor-iri`; with another `IRI_SERVICE_USER`, the printed lines also set their `HTCONDORDB_TABLE_IRI_*_OWNER` knobs. A commented `SCHEDD_JOB_QUEUE_LOG_FLUSH_DELAY = 1` is optional ([htcondordb](htcondordb.md)).
2. The mapfile line, for a file of its own in `/etc/condor-ce/mapfiles.d/`, such as `50-htcondor-iri.conf`. The CE reads its mapfile with `CERTIFICATE_MAPFILE_ASSUME_HASH_KEYS = True`, so the regular expression is written between slashes:

   ```
   SCITOKENS /^<issuer URL, as a regular expression>,([A-Za-z_][A-Za-z0-9_.-]*)$/ \1
   ```

   `iri issuer schedd-config -mapfile-line` prints the exact line alone. A token maps to `<user>@$(UID_DOMAIN)`, which the CE's `ALLOW_WRITE` admits.
3. The CE's host certificate is one the IRI host trusts.
4. The CE's system trust store trusts the IRI host's HTTPS certificate: the schedd's SciTokens library and htcondordb fetch the issuer's keys with it.

The CE's schedd accepts `SCITOKENS` for `READ` and `WRITE` by default; the IDTOKENS drop-in, `61-htcondor-iri-idtokens.conf`, is for a co-located server only. Apply the lines, run `condor_ce_reconfig`, and restart htcondordb, which reads its security settings only at start:

```sh
sudo condor_ce_reconfig
sudo condor_ce_off -daemon HTCONDORDB
sudo condor_ce_on -daemon HTCONDORDB
```

### Check the CE

As in [Check](#check), with `condor_ce_q` in place of `condor_q`. The CE's `SchedLog`, with `SCHEDD_DEBUG = D_COMMAND D_SECURITY`, shows each user authenticated by `SCITOKENS` with the issuer's URL. With the mapfile line removed, the schedd logs `Failed to map SCITOKENS authenticated identity` and refuses every request.

## Issuer keys and algorithms

The issuer's keys are in `$(IRI_STATE_DIR)/issuer.json`, sealed with the signing keys in the IRI host's own `SEC_PASSWORD_DIRECTORY`. A writer holds `issuer.json.lock` and renames a complete new file into place. A server started as root gives the keystore to `IRI_SERVICE_USER` before it switches to that account.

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
htcondor-iri issuer init            create a key for each configured algorithm; print the AP's or CE's configuration
htcondor-iri issuer list            the algorithms, and each key and its state
htcondor-iri issuer rotate [-now] [-algorithm X]   add a key for each configured algorithm, or for X
htcondor-iri issuer jwks            the published key set
htcondor-iri issuer schedd-config   the AP's or CE's configuration; -mapfile-line for the mapfile line alone
```

With `IRI_USER_CREDENTIALS = htcondor-api` only `schedd-config` runs.

Run them on the IRI host as `htcondor-iri` with `CONDOR_CONFIG=/etc/htcondor-iri/condor_config`, as the `iri` function above does.
