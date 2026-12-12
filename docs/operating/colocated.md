# Co-located on an Access Point

In the co-located topology (`IRI_TOPOLOGY = COLOCATED`, the default) the server runs on the AP, `ap.example.org`, started and restarted by the AP's `condor_master`. It reads the AP's own HTCondor configuration and acts as each user toward the schedd with IDTOKENs it signs with the AP's signing key.

## Before you start

- The AP is installed as HTCondor's [Administrative Quick Start Guide](https://htcondor.readthedocs.io/en/latest/getting-htcondor/admin-quick-start.html) sets one up. That gives it the signing key the server signs IDTOKENs with, `$(SEC_PASSWORD_DIRECTORY)/POOL`: `get_htcondor` stores the pool password there, and on a single-machine pool the collector creates it. `sudo ls $(condor_config_val SEC_PASSWORD_DIRECTORY)` lists it.
- The schedd accepts `IDTOKENS` for `READ` and `WRITE`, as it does with `use security:recommended`. Nothing else in the AP's security configuration changes: the server leaves `FS` out of the methods it offers, so the schedd authenticates each request as the mapped user, not as the server.
- The AP runs htcondordb in ScheddSync mode ([htcondordb](htcondordb.md)).
- htcondor-iri is [installed](install.md).
- A TLS certificate for `https://iri.example.org`. The server uses the AP's HTCondor host certificate (`AUTH_SSL_SERVER_CERTFILE`, `AUTH_SSL_SERVER_KEYFILE`) unless `IRI_TLS_CERTIFICATE_FILE` and `IRI_TLS_KEY_FILE` name another; root must be able to read it ([HTTPS](#https)).

## Configure

Put this in `/etc/condor/config.d/90-htcondor-iri.conf`. The package's `60-htcondor-iri.conf` sets `IRI` and `IRI_ARGS`, and gives htcondordb's incident and event tables to the server ([htcondordb](htcondordb.md)); the server logs to `$(LOG)/IriLog`.

```
DAEMON_LIST = $(DAEMON_LIST) IRI

IRI_LISTEN = :443
IRI_PUBLIC_URL = https://iri.example.org

IRI_FACILITY_NAME = Example Facility
IRI_FACILITY_SHORT_NAME = example
IRI_SITE_LOCATION = Madison, WI, United States

IRI_COMPUTE_RESOURCES = pool
IRI_COMPUTE_pool_DESCRIPTION = The Example Facility HTCondor pool

IRI_FILESYSTEMS = home
IRI_FILESYSTEM_home_ROOT = /home

IRI_AUTH_PROVIDERS = cilogon
IRI_AUTH_cilogon_TYPE = oidc
IRI_AUTH_cilogon_ISSUER = https://cilogon.org
IRI_AUTH_cilogon_AUDIENCE = https://iri.example.org
IRI_AUTH_cilogon_MAPFILE = /etc/htcondor-iri/cilogon.map

IRI_ACCOUNT_SOURCE = htcondor
IRI_ACCOUNT_PROJECT_MAP = /etc/condor/projects.map
```

`IRI_FACILITY_SHORT_NAME` is part of every resource id: changing it changes them all.

Map identities to local accounts in `/etc/htcondor-iri/cilogon.map`, one line per person, with the issuer and the token's `sub`:

```
SCITOKENS "https://cilogon.org,http://cilogon.org/serverA/users/1234" alice
```

and list each account's projects in `/etc/condor/projects.map`:

```
* alice physics-lab,chem-lab
```

Both files must be readable by the `htcondor-iri` account; the server rereads them when they change. [Authentication](authentication.md) covers AmSC Keycard tokens and the other provider settings; [Accounts and projects](accounts.md) covers projects, allocations and holding `ProjectName` to a user's projects.

The [configuration reference](configuration.md) lists every knob. `examples/ap-colocated.conf` in the source tree is a fuller example.

## Start

```sh
sudo htcondor-iri config check
sudo condor_reconfig
```

`condor_reconfig` makes the master start `IRI`. Then:

```sh
sudo tail /var/log/condor/IriLog      # look for "listening" and "gave up root"
curl -s https://iri.example.org/api/v2/facility
curl -s https://iri.example.org/api/v2/status/resources
curl -s -H "Authorization: Bearer $(cat ~/.iri-token)" https://iri.example.org/api/v2/account/whoami
```

Then run a client tool as a user would ([Client tools](../using/clients.md)): a job submitted through the API appears in `condor_q` owned by the mapped user.

## How the server runs

- It starts as root, reads the signing key, the TLS key pair and `IRI_LOG` (default `$(LOG)/IriLog`; set to nothing for standard error), binds `IRI_LISTEN`, and then runs as `htcondor-iri` (`IRI_SERVICE_USER`) for good, with no way back to root. `IRI_DROP_PRIVILEGES = false` keeps it root.
- For each request it signs a short-lived IDTOKEN for `<user>@$(UID_DOMAIN)` and talks to the schedd with it, so the job's `Owner` and every permission check come from the schedd.
- Filesystem operations run as local-universe jobs owned by the user, executing `/usr/sbin/htcondor-iri fsop <op>` on the AP. The server itself opens no user files.
- It is not a DaemonCore daemon. The master restarts it when it exits. `condor_off -daemon IRI` and `condor_on -daemon IRI` stop and start it; `condor_restart -daemon IRI` does not work.
- It reads its configuration once, at start. `condor_reconfig` does not change a running server; stop and start it instead. A new signing key or TLS certificate also takes effect at the next start.
- `IRI_LOG` is opened for appending, so `logrotate` with `copytruncate` works.

## HTTPS

The server serves HTTPS with the first of these that applies:

1. `IRI_TLS_CERTIFICATE_FILE` and `IRI_TLS_KEY_FILE`, when either is set.
2. The AP's HTCondor host certificate, `AUTH_SSL_SERVER_CERTFILE` and `AUTH_SSL_SERVER_KEYFILE`.

Each is a comma-separated list, as HTCondor's are: the n-th certificate goes with the n-th key, and of the pairs whose files exist and are readable the server takes the last, the one the AP's daemons present. When pairs are named and none is readable, `config check` fails and the server does not start. `config check` prints the pair it takes, and warns when the certificate does not name the host of `IRI_PUBLIC_URL`.

For a certificate other than the AP's:

```
IRI_TLS_CERTIFICATE_FILE = /etc/htcondor-iri/tls.crt
IRI_TLS_KEY_FILE = /etc/htcondor-iri/tls.key
```

Both set to nothing serve plain HTTP, for a TLS proxy in front ([Behind a reverse proxy](configuration.md#behind-a-reverse-proxy)):

```
IRI_TLS_CERTIFICATE_FILE =
IRI_TLS_KEY_FILE =
```

## Filesystem resources

Each entry of `IRI_FILESYSTEMS` is one filesystem resource, confined to its root.

```
IRI_FILESYSTEMS = home staging
IRI_FILESYSTEM_home_ROOT = /home
IRI_FILESYSTEM_staging_ROOT = /staging
IRI_FILESYSTEM_staging_LOGICAL_NAME = project
IRI_FILESYSTEM_staging_USER_PATH = /staging/%u
```

- `LOGICAL_NAME` is one of `home`, `scratch`, `project`, `campaign`, `archive`, `shared` or `temporary`; it defaults to the entry's name, which must then be one of them.
- `USER_PATH` is each user's location on the resource (`%u` is the account name). It defaults to `<root>/%u` for `home` and the root itself for the others.
- A root of `/` is refused. `config check` warns about a root that contains `/proc` or other mount points: confinement stops `..` and symbolic links that leave the root, not bind mounts.
- The account's file permissions still decide what each user can read and write.

## Queues

On an AP, `attributes.queue_name` is accepted when it is one of the names in `IRI_COMPUTE_<name>_QUEUE` (default `default`), or anything with `*`. The AmSC toolkit's tests send `debug`:

```
IRI_COMPUTE_pool_QUEUE = default debug
```
