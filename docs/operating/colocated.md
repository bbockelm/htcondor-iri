# Co-located on an Access Point

In the co-located topology (`IRI_TOPOLOGY = COLOCATED`, the default) the server runs on the AP, `ap.example.org`, started and restarted by the AP's `condor_master`. It reads the AP's own HTCondor configuration and acts as each user toward the schedd with IDTOKENs it signs with the AP's signing key.

## Before you start

- The AP is installed as HTCondor's [Administrative Quick Start Guide](https://htcondor.readthedocs.io/en/latest/getting-htcondor/admin-quick-start.html) sets one up. That gives it the signing key the server signs IDTOKENs with, `$(SEC_PASSWORD_DIRECTORY)/POOL`: `get_htcondor` stores the pool password there, and on a single-machine pool the collector creates it. `sudo ls $(condor_config_val SEC_PASSWORD_DIRECTORY)` lists it.
- The schedd accepts `IDTOKENS` for `READ` and `WRITE`, as it does with `use security:recommended`. Nothing else in the AP's security configuration changes: the server leaves `FS` out of the methods it offers, so the schedd authenticates each request as the mapped user, not as the server.
- The AP runs htcondordb in ScheddSync mode ([htcondordb](htcondordb.md)).
- htcondor-iri is [installed](install.md).
- A TLS certificate for `https://iri.example.org`. The server uses the AP's HTCondor host certificate (`AUTH_SSL_SERVER_CERTFILE`, `AUTH_SSL_SERVER_KEYFILE`) unless `IRI_TLS_CERTIFICATE_FILE` and `IRI_TLS_KEY_FILE` name another; root must be able to read it ([HTTPS](#https)).

## Configure

Put this in `/etc/condor/config.d/90-htcondor-iri.conf`. The package's `60-htcondor-iri.conf` sets `IRI`, `IRI_ARGS`, `DC_DAEMON_LIST` and `IRI_ADDRESS_FILE`, and gives htcondordb's incident and event tables to the server ([htcondordb](htcondordb.md)); the server logs to `$(LOG)/IriLog`, with its audit journal beside it.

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

The server saves every resource ID in `ids.json` in `IRI_STATE_DIR` at its first start ([Resource IDs](resource-ids.md)).

Map identities to local accounts in `/etc/htcondor-iri/cilogon.map`, one line per person, with the issuer and the token's `sub`:

```
SCITOKENS "https://cilogon.org,http://cilogon.org/serverA/users/1234" alice
```

and list each account's projects in `/etc/condor/projects.map`:

```
* alice physics-lab,chem-lab
```

Both files must be readable by the `condor` account (`IRI_SERVICE_USER`); the server rereads them when they change. [Authentication](authentication.md) covers AmSC Keycard tokens and the other provider settings; [Accounts and projects](accounts.md) covers projects, allocations and holding `ProjectName` to a user's projects.

The [configuration reference](configuration.md) lists every knob. `examples/ap-colocated.conf` in the source tree is a fuller example.

## Start

```sh
sudo htcondor-iri config check
sudo condor_reconfig
```

`condor_reconfig` makes the master start `IRI`. Then:

```sh
sudo tail /var/log/condor/IriLog  # look for "listening" and "running as the service account"
condor_status -any -constraint 'MyType == "IRI"' -af Name IriScheddReachable
curl -s https://iri.example.org/api/v2/facility
curl -s https://iri.example.org/api/v2/status/resources
(umask 077; printf 'Authorization: Bearer %s\n' "$(cat ~/.iri-token)" > ~/.iri-auth)
curl -s -H @$HOME/.iri-auth https://iri.example.org/api/v2/account/whoami
```

The last two lines put the token in a header file only you can read, as in [Client tools](../using/clients.md#curl).

Then run a client tool as a user would ([Client tools](../using/clients.md)): a job submitted through the API appears in `condor_q` owned by the mapped user.

## How the server runs

- It runs as HTCondor's daemons do. It starts as root and reads the signing key, the TLS key pair and the web client secret, and binds `IRI_LISTEN`; then its effective user and group are `condor` (`IRI_SERVICE_USER`), with root kept as the saved user id, and a thread raises itself to root only to read a root-only credential. It logs to `IRI_LOG` (default `$(LOG)/IriLog`; set to nothing for standard error). `IRI_DROP_PRIVILEGES = false` keeps it root.
- The processes it starts (`sacctmgr`, `sshare`, the CE's route check) inherit its ids. It does no file work on paths a request names: filesystem operations run as jobs.
- For each request it signs a short-lived IDTOKEN for `<user>@$(UID_DOMAIN)` and talks to the schedd with it, so the job's `Owner` and every permission check come from the schedd.
- Filesystem operations run as local-universe jobs owned by the user, executing `/usr/sbin/htcondor-iri fsop <op>` on the AP. The server itself opens no user files.

### Under condor_master

The server is a DaemonCore daemon (`DC_DAEMON_LIST = +IRI`):

- `condor_master` hands it a command socket through the shared port (`USE_SHARED_PORT = true`, the default) and a family session, which needs a crypto method both understand: `SEC_DEFAULT_CRYPTO_METHODS` includes `AES`, as it does by default. The server tells the master when it is ready and sends keepalives; a server that stops answering is restarted.
- `condor_off -daemon IRI`, `condor_on -daemon IRI` and `condor_restart -daemon IRI` stop, start and restart it. The tools find it through `IRI_ADDRESS_FILE`.
- `condor_reconfig` rereads the configuration without a restart: log levels (`IRI_DEBUG`), authentication providers and their mapfiles, the facility, site and resource descriptions, account and project settings, request limits, `IRI_TRUSTED_PROXIES` and the web interface's other `IRI_WEB_*` knobs take effect at once. Web logins outlive a reconfig and a restart: the sessions are kept in `IRI_STATE_DIR`. The settings marked *restart* in the [configuration reference](configuration.md) keep their running values; the log names each one changed, and the daemon ad lists them in `IriRestartNeeded`. A new signing key or TLS certificate also takes effect at the next start. Files the server rereads must be readable by `condor`.
- The log, `IRI_LOG`, rotates at `MAX_IRI_LOG` like other daemons' logs.

### Daemon ad

Every `UPDATE_INTERVAL` the server sends an ad with `MyType = "IRI"` to the collectors in `COLLECTOR_HOST`, as `condor`, as the other daemons' are; the collector needs no setting of its own for it. Besides the usual daemon attributes (`Name`, `Machine`, `MyAddress`, `CondorVersion`) it carries:

| Attribute | Meaning |
|---|---|
| `IriVersion`, `IriBackend`, `IriTopology` | The server's version, `IRI_BACKEND` and `IRI_TOPOLOGY`. |
| `IriPublicURL`, `IriListenAddress`, `IriFacilityID`, `IriSchedd` | Where the API is and what it serves. |
| `IriRequests`, `IriServerErrors`, `IriAuthRefused` | Requests since start, those answered `5xx`, and those refused `401`. |
| `IriScheddReachable`, `IriScheddError` | Whether the schedd answered the last probe (every minute). |
| `IriHTCondorDBDiscovered`, `IriHTCondorDBReachable`, `IriHTCondorDBError` | What the server last saw of htcondordb. |
| `IriRequestsThrottled`, `IriRequestsThrottled_<reason>`, `IriRequestsInFlight`, `IriRateLimitClients`, `IriRateLimitEvictions` | The request limits ([configuration](configuration.md)): requests refused `429` or `503`, in total and by limit, and the clients tracked. |
| `IriScheddCalls`, `IriScheddCallsWaited`, `IriScheddCallsBusy`, `IriScheddCallsInFlight`, `IriScheddCallWaitSeconds`, and the same for `IriHTCondorDB` | The server's calls to the schedd and to htcondordb under their limits. |
| `IriRestartNeeded` | Changed settings that wait for a restart. |

`IRI_ADVERTISE = false` sends no ad.

### Audit journal

The server keeps an audit journal, `IRI_AUDIT_LOG`: one hash-chained record per line, rotated at `MAX_IRI_AUDIT_LOG`. Besides HTCondor's own records for its command socket, it records:

| Type | When |
|---|---|
| `app.iri.job.submit`, `app.iri.job.update`, `app.iri.job.cancel` | Every job submit, update and cancel. A submit answered from an earlier one with the same `Idempotency-Key` has `Reason = "idempotent_replay"`. |
| `app.iri.task.submit`, `app.iri.task.delete` | Every filesystem task submitted or deleted. |
| `app.iri.auth.refused` | A request refused `401`, with the reason (`expired`, `revoked`, `missing_token`, ...). Refusals from one host for one reason are recorded once a minute, the next record counting the others in `Details.Repeats`. |
| `app.token.issued` | Off-host: a new token the issuer signs for a user (`Details.Jti`, `Details.Expires`); a token reused from its cache is not recorded again. |
| `app.iri.issuer.key` | An issuer key made by the server or by `htcondor-iri issuer init` or `rotate`. |
| `app.iri.incident`, `app.iri.event`, `app.iri.allocation` | A change made with `htcondor-iri incident`, `event` or `allocation`. |
| `app.iri.testkey` | A test-token key installed, removed or refused ([Self-test](self-test.md#test-tokens)). |
| `app.iri.privileges.dropped` | The server switched to its service account, root saved. |

A request's records carry the caller's local account (`Actor`), the authentication provider, the token's issuer and subject, the client's address and the request id the server returned in `X-Request-Id`; never a token. The `incident`, `event`, `allocation` and `issuer` commands send their records to the running server, which records them with the identity they authenticated as (`Actor`) and the account they say they ran as, unverified (`OnBehalfOf`); run them as root, or as an account in `ALLOW_ADMINISTRATOR`. The server takes these records only over an authenticated session with integrity, at most a burst of 20 and then one a second from each host. When the server is not running they say so and make the change anyway.

Read the journal with golang-htcondor's `htcondor-audit`, from the file or from the running server (`AUDIT_READ`, at `DAEMON` level):

```sh
sudo htcondor-audit verify /var/log/condor/IriAuditLog*
sudo htcondor-audit cat -remote "$(head -1 /var/log/condor/.iri_address)"
```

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
