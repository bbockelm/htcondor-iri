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

[Install](install.md) htcondor-iri, and HTCondor's packages for their configuration and tools. Do not start the `condor` service: this host runs no HTCondor daemons.

The host needs a signing key of its own. It encrypts the issuer's private keys at rest and is never sent anywhere:

```sh
sudo sh -c 'umask 077; head -c 48 /dev/urandom > /etc/condor/passwords.d/POOL'
sudo chown htcondor-iri: /etc/condor/passwords.d/POOL
```

Back it up. Without it the issuer's keys cannot be opened, and the server refuses to start rather than make new ones.

Put this in `/etc/condor/config.d/90-htcondor-iri.conf`:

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
- The issuer's URL is `IRI_PUBLIC_URL` followed by `/issuer` unless `IRI_ISSUER_URL` says otherwise. It must be `https`, and the AP must trust its certificate: the AP's SciTokens library fetches the issuer's keys over HTTPS only. Serve TLS from the server itself, as above, or from a proxy in front of it.

### Create the issuer

```sh
sudo htcondor-iri issuer init
```

`init` creates the keystore, `$(IRI_STATE_DIR)/issuer.json`, with the issuer's first key, sealed with the host's signing key, and prints the AP's configuration. `serve` also creates the first key if there is none.

### Start

The package's systemd unit runs `htcondor-iri serve`:

```sh
sudo systemctl enable --now htcondor-iri
sudo journalctl -u htcondor-iri
```

Started as root, the server reads the signing key and TLS key pair, gives the keystore to `htcondor-iri`, binds `IRI_LISTEN`, and runs as `htcondor-iri`. The issuer's discovery document and keys are then at:

```sh
curl -s https://iri.example.org/issuer/.well-known/openid-configuration
curl -s https://iri.example.org/issuer/jwks
```

## On the AP

Run on the IRI host:

```sh
htcondor-iri issuer schedd-config
```

It prints what the AP's administrator adds:

1. `CERTIFICATE_MAPFILE`, if the AP does not set one already, and the issuer's audience in `SCITOKENS_SERVER_AUDIENCE`.
2. The mapfile line. It maps a token from the issuer to the local account its subject names, and only for subjects that are valid account names:

   ```
   SCITOKENS ^<issuer URL, as a regular expression>,([A-Za-z_][A-Za-z0-9_.-]*)$ \1
   ```

   `htcondor-iri issuer schedd-config -mapfile-line` prints the exact line alone.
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

This section is being written.

## Commands

```
htcondor-iri issuer init            create the keystore and its first key; print the AP's configuration
htcondor-iri issuer list            the keys and their state (pending, active, retiring)
htcondor-iri issuer rotate [-now]   add a key
htcondor-iri issuer jwks            the published key set
htcondor-iri issuer schedd-config   the AP's configuration; -mapfile-line for the mapfile line alone
```

Run them as root or as `htcondor-iri`, on the IRI host.
