# Configuration reference

htcondor-iri reads its settings from HTCondor configuration: the AP's when co-located, the CE's (`/etc/condor-ce/config.d/`) on an HTCondor-CE, and `/etc/htcondor-iri/condor_config` with `/etc/htcondor-iri/config.d/` off-host. `condor_config_val` reads the same values, and `htcondor-iri config check` validates them and names every knob at fault. The server reads its configuration at start and again on `condor_reconfig` (or `SIGHUP`); the knobs marked *restart* below take effect only at the next start.

Names in the list knobs (`IRI_COMPUTE_RESOURCES`, `IRI_FILESYSTEMS`, `IRI_AUTH_PROVIDERS`) become part of other knob names, written `<name>` below; they may hold letters, digits and `_`, and are compared without regard to case. Lists are separated by spaces or commas. Times are in seconds.

## Deployment

| Knob | Default | Meaning |
|---|---|---|
| `IRI_BACKEND` | `AP` | `AP` (an Access Point) or `CE` (an HTCondor-CE). *Restart.* |
| `IRI_TOPOLOGY` | `COLOCATED` | `COLOCATED`: on the schedd's host, under its `condor_master`. `REMOTE`: on a host of its own ([Off-host](offhost.md)). *Restart.* |
| `IRI_USER_CREDENTIALS` | `issuer` | Read only with `IRI_TOPOLOGY = REMOTE`: how the server acts as each user. `issuer`: tokens from its own SciTokens issuer, which the AP maps through its mapfile. `htcondor-api`: IDTOKENs from the grant each user gives at web login through an `htcondor_api` provider; needs `IRI_WEB_ENABLE` and `IRI_BACKEND = AP` ([Grants through htcondor-api](offhost.md#grants-through-htcondor-api)). *Restart.* |
| `IRI_SCHEDD_NAME` | | The schedd's name, located through the collector. Empty: the collector's only, or local, schedd. `REMOTE` needs this or `IRI_SCHEDD_ADDRESS`. *Restart.* |
| `IRI_SCHEDD_ADDRESS` | | The schedd's address (a sinful string); the collector is not asked. *Restart.* |
| `IRI_HTCONDORDB_ADDRESS` | | htcondordb's address. Empty: located through the collector. *Restart.* |
| `IRI_SERVICE_USER` | co-located: `condor`; off-host: `htcondor-iri` | The server's own local account: started as root, it runs with this account's user and group as its effective ids and root as its saved user id, as HTCondor's daemons do; and its identity toward htcondordb, which owns the iri_* tables. *Restart.* |
| `IRI_DROP_PRIVILEGES` | `true` | Started as root on Linux, the server reads what needs root and then runs as `IRI_SERVICE_USER` with root saved. `false` keeps root. *Restart.* |
| `IRI_STATE_DIR` | co-located: `$(SPOOL)/iri`; off-host: `/var/lib/htcondor-iri` | The resource IDs, `ids.json` ([Resource IDs](resource-ids.md)), the web interface's sessions and, off-host, the keystore, `issuer.json`, which holds the issuer's keys and the key that seals users' htcondor-api grants. *Restart.* |
| `IRI_STATUS_STORE` | `htcondordb` | Where incidents, events, the service mode and resource status overrides are kept: `htcondordb`, or `memory` (lost on restart, out of the CLI's reach; for development). *Restart.* |
| `IRI_ADMINS` | | Local accounts allowed the admin operations: the API's under `/api/v2/x-htcondor/admin/`, with any accepted token, and the web interface's admin pages ([Admin actions](admin-actions.md)). |

## Daemon

The server is an HTCondor daemon with the subsystem name `IRI`. These knobs follow HTCondor's per-daemon conventions; `MAX_IRI_LOG`, `MAX_NUM_IRI_LOG`, `MAX_IRI_AUDIT_LOG`, `MAX_NUM_IRI_AUDIT_LOG`, `AUDIT_FLUSH_INTERVAL`, `AUDIT_LOG_COMPRESS` and `UPDATE_INTERVAL` apply as they do to other daemons.

| Knob | Default | Meaning |
|---|---|---|
| `IRI_LOG` | co-located: `$(LOG)/IriLog`; off-host: none | The file the server appends its log to and rotates at `MAX_IRI_LOG`, in a directory `IRI_SERVICE_USER` can write. Set to nothing: standard error, which `condor_master` sends to `/dev/null` and `htcondor-iri.service` to the journal. *Restart.* |
| `IRI_DEBUG` | | Log levels, as for other daemons: a level (`D_FULLDEBUG`, `D_ALWAYS`) or per-destination levels. |
| `IRI_AUDIT_LOG` | `$(LOG)/IriAuditLog` | The audit journal ([Co-located: audit journal](colocated.md#audit-journal)). Defined but empty turns it off. *Restart.* |
| `IRI_ADDRESS_FILE` | `$(LOG)/.iri_address` | Where the server writes its command address. HTCondor's tools (`condor_restart -daemon IRI`) find the server only when this knob is set; the `incident`, `event` and `issuer` commands read the default too. |
| `IRI_COMMAND_LISTEN` | `127.0.0.1:0` | Where the command socket listens when `condor_master` does not hand one over and no shared port server takes it. *Restart.* |
| `IRI_ADVERTISE` | `true` | Send the server's daemon ad (`MyType` `IRI`) to the collectors in `COLLECTOR_HOST`. *Restart.* |
| `IRI_NAME` | `iri@<host>` | The ad's `Name`. |
| `IRI_UPDATE_INTERVAL` | `UPDATE_INTERVAL` | Seconds between ads. |

## HTTP

| Knob | Default | Meaning |
|---|---|---|
| `IRI_LISTEN` | `:8443` | The address the server listens on, such as `:443`. A port below 1024 works when the server starts as root (under `condor_master`) and under the package's `htcondor-iri.service`, which grants `CAP_NET_BIND_SERVICE`. *Restart.* |
| `IRI_PUBLIC_URL` | | The URL clients reach the server at, without `/api/v2`, such as `https://iri.example.org`. It appears in links and in the OpenAPI document. Empty: derived from each request ([Behind a reverse proxy](#behind-a-reverse-proxy)). |
| `IRI_TRUSTED_PROXIES` | | IP addresses and CIDR networks, such as `127.0.0.1, 10.0.0.0/8`. A request from one of them is rate-limited as the client its `X-Forwarded-For` names and, with `IRI_PUBLIC_URL` empty, takes its URL from the `X-Forwarded-Host`, `X-Forwarded-Proto` and `X-Forwarded-Prefix` headers. Requests from any other address ignore those headers. |
| `IRI_TLS_CERTIFICATE_FILE` | `AUTH_SSL_SERVER_CERTFILE` | PEM certificate chains, a comma-separated list; the n-th goes with the n-th `IRI_TLS_KEY_FILE`, and the last pair whose files are readable is served. Set both knobs or neither; both set to nothing serve plain HTTP. When pairs are named and none is readable, the server does not start ([HTTPS](colocated.md#https)). *Restart.* |
| `IRI_TLS_KEY_FILE` | `AUTH_SSL_SERVER_KEYFILE` | PEM private keys, a list like `IRI_TLS_CERTIFICATE_FILE`. Read as root at start. *Restart.* |
| `IRI_MAX_REQUEST_BYTES` | `1048576` | The largest JSON request body; a larger one answers `422`. An upload is bounded by `IRI_TASK_UPLOAD_SIZE_LIMIT` instead. |
| `IRI_HTTP_READ_TIMEOUT` | `300` | Time to read a whole request, body included. *Restart.* |
| `IRI_HTTP_WRITE_TIMEOUT` | `300` | Time from the end of a request's headers to the end of its answer. *Restart.* |
| `IRI_HTTP_IDLE_TIMEOUT` | `120` | How long a kept-alive connection waits for its next request. *Restart.* |

### Behind a reverse proxy

Links in answers and the OpenAPI document's server name the URL clients reached the server at. With `IRI_PUBLIC_URL` set, that is `IRI_PUBLIC_URL`. Set it whenever the URL is fixed, such as behind a reverse proxy or the AmSC gateway (`https://iri.example.org`, or the gateway's URL with its path).

With `IRI_PUBLIC_URL` empty, the URL is `https://` or `http://` (as the connection is TLS or not) followed by the request's `Host`. A request whose TCP peer is in `IRI_TRUSTED_PROXIES` may replace them:

| Header | Replaces |
|---|---|
| `X-Forwarded-Host` | The host and port. |
| `X-Forwarded-Proto` | The scheme: `http` or `https`. |
| `X-Forwarded-Prefix` | Adds a path before `/api/v2`, such as `/iri`. |

The server reads the last value of each header, the one the nearest proxy set. A proxy in the list must set or remove each of the three itself: a header it passes through unchanged is the client's. Answers to a trusted proxy carry `Vary` with the three header names.

The [rate limits](#rate-limits) count a request from a trusted proxy as the client's: the address in `X-Forwarded-For` found by reading back from its last entry past every trusted proxy. This holds with `IRI_PUBLIC_URL` set too.

The issuer's URL (`IRI_ISSUER_URL`), its discovery document and key set, and the tokens it signs never depend on a request.

On the server's host, a proxy that terminates TLS on port 443 forwards to the server on another port, in plain HTTP:

```
IRI_LISTEN = 127.0.0.1:8443
IRI_TRUSTED_PROXIES = 127.0.0.1
IRI_TLS_CERTIFICATE_FILE =
IRI_TLS_KEY_FILE =
```

## Rate limits

Every request the server answers, the web interface and the issuer's endpoints included, passes through the request limits, and every call the server makes to the schedd or htcondordb through the outgoing ones. Each `_RATE` is requests (or calls) per second on average, and its `_BURST` the number allowed at once; a `_RATE` of `0` turns that limit off.

| Knob | Default | Meaning |
|---|---|---|
| `IRI_RATE_LIMIT_GLOBAL_RATE`, `IRI_RATE_LIMIT_GLOBAL_BURST` | `1000`, `3000` | Every request the server answers, all clients together, the web interface's files included. *Restart.* |
| `IRI_RATE_LIMIT_IN_FLIGHT` | `256` | Requests in progress at once; past it, a request answers `503`. `0`: no cap. *Restart.* |
| `IRI_RATE_LIMIT_CLIENT_RATE`, `IRI_RATE_LIMIT_CLIENT_BURST` | `20`, `200` | Each client's requests. An API request whose token authenticates, and a web interface request of a logged-in session, is counted for its account; any other, for the client's address. The web interface's scripts, styles, page payloads and prefetches and its documentation are not counted: a page view costs its address one or two tokens. *Restart.* |
| `IRI_RATE_LIMIT_WRITE_RATE`, `IRI_RATE_LIMIT_WRITE_BURST` | `5`, `50` | Each account's job submits, updates and cancels, filesystem operations (uploads among them) and task deletes, counted once the request is valid. *Restart.* |
| `IRI_RATE_LIMIT_LOGIN_RATE`, `IRI_RATE_LIMIT_LOGIN_BURST` | `2`, `60` | Each address's requests to the web interface's login and its identity link callback, and to the off-host issuer's discovery document and key set. *Restart.* |
| `IRI_RATE_LIMIT_AUTH_FAILURE_RATE`, `IRI_RATE_LIMIT_AUTH_FAILURE_BURST` | `1`, `30` | Each address's requests answered `401` despite a token. Once spent, the address's requests with a token answer `429` until it refills. *Restart.* |
| `IRI_RATE_LIMIT_CLIENTS` | `10000` | Clients each limit tracks. Past it, the client seen least recently is forgotten and starts again with a full burst. *Restart.* |
| `IRI_RATE_LIMIT_SCHEDD_CONCURRENCY` | `8` | Schedd operations (a submit, query, job action or file transfer) in progress at once. `0`: no cap. *Restart.* |
| `IRI_RATE_LIMIT_SCHEDD_RATE`, `IRI_RATE_LIMIT_SCHEDD_BURST` | `20`, `40` | How often schedd operations start. *Restart.* |
| `IRI_RATE_LIMIT_HTCONDORDB_CONCURRENCY` | `64` | htcondordb reads and writes in progress at once. `0`: no cap. *Restart.* |
| `IRI_RATE_LIMIT_HTCONDORDB_RATE`, `IRI_RATE_LIMIT_HTCONDORDB_BURST` | `500`, `1000` | How often htcondordb calls start. *Restart.* |
| `IRI_RATE_LIMIT_QUEUE_TIMEOUT` | `10` | Seconds an operation waits for room under the schedd or htcondordb limits. Past it, the request answers `503`. *Restart.* |

A request a limit refuses answers `429` (`503` for `IRI_RATE_LIMIT_IN_FLIGHT` and the outgoing limits) with `Retry-After` and a problem body. The server log gets one warning per limit every ten seconds, with the number of refusals left out of the log since the last one, and every five minutes in which a limit refused or delayed something, an `INFO` line `rate limits` with the counts since start.

## Facility and site

| Knob | Default | Meaning |
|---|---|---|
| `IRI_FACILITY_NAME` | required | The facility's name, such as `Example Facility`. |
| `IRI_FACILITY_SHORT_NAME` | required | Letters, digits and `_`. A new resource's ID is derived from it and the resource's name; IDs already in `ids.json` stay ([Resource IDs](resource-ids.md)). |
| `IRI_FACILITY_ID` | `ids.json` | The facility's ID, a UUID. *Restart.* |
| `IRI_FACILITY_URL` | | The facility's support URL. |
| `IRI_SITE_NAME` | `IRI_FACILITY_NAME` | The site's name. |
| `IRI_SITE_LOCATION` | | `<locality>[, <state or province>[, <country>]]`, such as `Madison, WI, United States`. |
| `IRI_SITE_ID` | `ids.json` | The site's ID, a UUID. |
| `IRI_PELICAN_FEDERATION_URL` | | A Pelican or OSDF federation (`pelican://`, `osdf://` or `https://`) the pool reads and writes, published as a data-transfer resource. |
| `IRI_SERVICE_PELICAN_ID` | `ids.json` | The Pelican resource's ID, a UUID. |

## Compute

| Knob | Default | Meaning |
|---|---|---|
| `IRI_COMPUTE_RESOURCES` | | The compute resources' names. An AP has at most one; a CE has one per batch queue. Empty: no compute resource, and the compute group answers `501`. |
| `IRI_COMPUTE_<name>_ID` | `ids.json` | The resource's ID, a UUID ([Resource IDs](resource-ids.md)). |
| `IRI_COMPUTE_<name>_DESCRIPTION` | `HTCondor <backend> compute resource <name>` | The resource's description. |
| `IRI_COMPUTE_<name>_QUEUE` | AP: `default`; CE: required | AP: the `attributes.queue_name` values a job may give, `*` for any. CE: the batch queue the resource submits to. |
| `IRI_AP_EXCLUSIVE` | `ignore` | AP: a job asking for `exclusive_node_use` runs on a shared node with a note (`ignore`) or answers `501` (`reject`). |
| `IRI_CE_EXCLUSIVE` | `honor` | CE: a job asking for `exclusive_node_use` gets whole nodes (`honor`), a note (`ignore`) or `501` (`reject`). |
| `IRI_CE_MULTINODE` | `auto` | CE: whether `node_count` above 1 reaches the batch system: checked against the routes per job (`auto`), assumed (`yes`), or refused with `501` (`no`). |
| `IRI_CE_JOB_ROUTER_INFO` | `condor_ce_job_router_info` | CE, co-located: the command that checks a job against the CE's routes before submit. Off-host the check is a route-check job on the CE. |
| `IRI_JOB_RECENT_WINDOW` | `86400` | How long a finished job still answers without `historical=true`. |
| `IRI_CUSTOM_ATTRIBUTES` | | The `attributes.custom_attributes` keys a job may set, as `key=JobAttribute` pairs; each value is stored in that job attribute. Attributes the server sets itself (`Owner`, `Cmd`, `IriJob` and the like) are refused. |
| `IRI_IDEMPOTENCY_HISTORY_WINDOW` | `86400` | How far back in job history an `Idempotency-Key` is looked for. |

## Filesystems

| Knob | Default | Meaning |
|---|---|---|
| `IRI_FILESYSTEMS` | | The filesystem resources' names. Empty: no filesystem resource, and the filesystem and task groups answer `501`. |
| `IRI_FILESYSTEM_<name>_ID` | `ids.json` | The resource's ID, a UUID ([Resource IDs](resource-ids.md)). |
| `IRI_FILESYSTEM_<name>_ROOT` | required | The absolute path every operation on the resource is confined to. `/` is refused, and no two resources share a root. |
| `IRI_FILESYSTEM_<name>_LOGICAL_NAME` | `<name>` | `home`, `scratch`, `project`, `campaign`, `archive`, `shared` or `temporary`. |
| `IRI_FILESYSTEM_<name>_DESCRIPTION` | `Filesystem <root>` | The resource's description. |
| `IRI_FILESYSTEM_<name>_USER_PATH` | `<root>/%u` for `home`, else `<root>` | Each user's location on the resource, under the root; `%u` is the account name. |
| `IRI_FILESYSTEM_<name>_TYPE` | | The filesystem's type, such as `nfs` or `lustre`, shown in storage locations. |
| `IRI_FILESYSTEM_<name>_PURGE_DAYS` | `0` | Days of inactivity after which files are purged, shown in storage locations; `0` for none. |

## Filesystem tasks

| Knob | Default | Meaning |
|---|---|---|
| `IRI_TASK_EXECUTABLE` | `/usr/sbin/htcondor-iri` | The binary task jobs run on the schedd's host, as `<executable> fsop <op>`; off-host in front of a CE, also route-check jobs, as `<executable> ce-route match` or `route`. |
| `IRI_TASK_RETENTION` | `86400` | How long a finished task whose result was never read stays readable, and how far back the task listing reaches. |
| `IRI_TASK_LINGER` | `300` | How long a task stays in the queue after its result is first read. |
| `IRI_TASK_SIZE_LIMIT` | `5242880` | Bytes `view`, `head`, `tail`, `download` and `upload` may handle; the per-operation knobs override it. |
| `IRI_TASK_VIEW_SIZE_LIMIT`, `IRI_TASK_HEAD_SIZE_LIMIT`, `IRI_TASK_TAIL_SIZE_LIMIT` | `IRI_TASK_SIZE_LIMIT` | At most 10474837: a larger result could not be read back. |
| `IRI_TASK_DOWNLOAD_SIZE_LIMIT` | `IRI_TASK_SIZE_LIMIT` | At most 47136768, for the same reason. |
| `IRI_TASK_UPLOAD_SIZE_LIMIT` | `IRI_TASK_SIZE_LIMIT` | Also bounds an upload request's body. |
| `IRI_TASK_LS_LIMIT` | `100000` | Entries one `ls` returns. |

## Authentication

| Knob | Default | Meaning |
|---|---|---|
| `IRI_AUTH_PROVIDERS` | | The providers' names, tried in order for tokens from their issuer. Empty: every operation that needs a token answers `401`. |
| `IRI_AUTH_<name>_TYPE` | required | `amsc_keycard`, `oidc` or `htcondor_api` (browser login with the site account through htcondor-api; it accepts no bearer token, and only `IRI_WEB_PROVIDER` names it). |
| `IRI_AUTH_<name>_ISSUER` | required | The `iss` the provider accepts. |
| `IRI_AUTH_<name>_AUDIENCE` | required | The accepted `aud` values, a list. Every value in a token's `aud` must be one of them. Not set for `htcondor_api`. |
| `IRI_AUTH_<name>_DISCOVERY_URL` | `<ISSUER>/.well-known/openid-configuration` | The issuer's OIDC discovery document. |
| `IRI_AUTH_<name>_JWKS_URL` | from discovery | The issuer's key set, in place of the discovery document's `jwks_uri`. |
| `IRI_AUTH_<name>_ALGORITHMS` | from discovery, else `RS256 ES256 RS384 RS512 ES384 ES512` | Accepted signing algorithms; asymmetric only. |
| `IRI_AUTH_<name>_LEEWAY` | `30` | Clock skew allowed on `exp`, `nbf` and `iat`; `0` for none. |
| `IRI_AUTH_<name>_JWKS_CACHE_TTL` | `3600` | How long the key set is cached. |
| `IRI_AUTH_<name>_JWKS_MIN_REFRESH` | `30` | Least time between refetches for an unknown key id. |
| `IRI_AUTH_<name>_HTTP_TIMEOUT` | `5` | Timeout of each request to the issuer. |
| `IRI_AUTH_<name>_CA_FILE` | | PEM CA certificates trusted for the issuer's HTTPS, beside the system's. |
| `IRI_AUTH_<name>_PROJECT_MAP` | `amsc_keycard`: this, `MAPPING_URL` or both | The AmSC project map ([Authentication](authentication.md#amsc-keycard-amsc_keycard)). Looked up before the mapping service. |
| `IRI_AUTH_<name>_REVOCATION_CHECK` | `true` | `amsc_keycard`: look each token up in AmSC's revocation list. |
| `IRI_AUTH_<name>_REVOCATION_ZONE` | `revoked.americansciencecloud.org` | `amsc_keycard`: the revocation list's DNS zone. |
| `IRI_AUTH_<name>_REVOCATION_TIMEOUT` | `2` | `amsc_keycard`: timeout of one lookup. |
| `IRI_AUTH_<name>_REVOCATION_RESOLVER` | the system's | `amsc_keycard`: `host:port` of the DNS server to ask. |
| `IRI_AUTH_<name>_REVOCATION_FAIL_OPEN` | `true` | `amsc_keycard`: accept a token, with a warning, when the lookup fails other than by "not listed". `false` refuses it. |
| `IRI_AUTH_<name>_USERINFO_CHECK` | `false` | `amsc_keycard`: ask the userinfo endpoint about every token; refuse it unless the answer is `200`. |
| `IRI_AUTH_<name>_USERINFO_URL` | from discovery | `amsc_keycard`: the userinfo endpoint. |
| `IRI_AUTH_<name>_MAPFILE` | `oidc`: this, `MAPPING_URL` or both | The HTCondor mapfile from `<iss>,<sub>` to a local account. Looked up before the mapping service. |
| `IRI_AUTH_<name>_MAPFILE_METHOD` | `SCITOKENS` | `oidc`: the method field the mapfile is searched under. |
| `IRI_AUTH_<name>_MAPPING_URL` | | The `https` URL of a mapping service, asked for identities the mapfile (`oidc`) or project map (`amsc_keycard`) does not map ([Mapping service](authentication.md#mapping-service)). |
| `IRI_AUTH_<name>_MAPPING_TOKEN_FILE` | | A file holding the bearer credential sent to the mapping service. Reread when it changes; must not be accessible to other users. |
| `IRI_AUTH_<name>_MAPPING_CLAIMS` | | Token claims sent to the mapping service beside `iss` and `sub`, a list. `amsc_keycard` always sends `amsc_project_context`. |
| `IRI_AUTH_<name>_MAPPING_TIMEOUT` | `5` | Timeout of one request to the mapping service. |
| `IRI_AUTH_<name>_MAPPING_CACHE_TTL` | `300` | Seconds a mapped answer is kept; `0` asks on every request. |
| `IRI_AUTH_<name>_MAPPING_NEGATIVE_CACHE_TTL` | `60` | Seconds an unmapped answer is kept; `0` asks on every request. |
| `IRI_AUTH_<name>_MAPPING_CA_FILE` | | PEM CA certificates trusted for the mapping service's HTTPS, beside the system's. |
| `IRI_AUTH_<name>_WHOAMI_URL` | `<ISSUER>/api/v1/whoami` | `htcondor_api`: htcondor-api's whoami, asked who the login is. |
| `IRI_AUTH_<name>_LINKS` | `false` | Map the provider's tokens through the identities users linked to their accounts (after the mapfile or project map, before the mapping service), and let users link identities of its issuer ([Linked identities](authentication.md#linked-identities)). `false` stops its links mapping at once; the links stay. |
| `IRI_AUTH_<name>_LINK_CLIENT_ID` | | The OAuth2 client a browser link logs in with, registered with redirect URI `IRI_PUBLIC_URL` + `/link/callback`. Without it, users cannot link the provider's identities; administrators and SCIM provisioning can. |
| `IRI_AUTH_<name>_LINK_CLIENT_SECRET_FILE` | | Absolute path of a file holding that client's secret. Read as root at start. Empty: a public client. |
| `IRI_AUTH_<name>_LINK_MAX_AGE` | `300` | Seconds since the issuer login a browser link accepts (sent as `max_age`, with `prompt=login`). |
| `IRI_AUTH_<name>_LINK_REQUIRE_AUTH_TIME` | `true` | Refuse a browser link whose ID token has no `auth_time`. `false` takes `iat` in its place. |

## Identity links and the account directory

| Knob | Default | Meaning |
|---|---|---|
| `IRI_LINK_SESSION_MAX_AGE` | `900` | Seconds since a web login within which it may link an identity; an older login logs in again. |
| `IRI_IDENTITY_STORE` | `htcondordb` | Where identity links are kept: `htcondordb`, or `memory` (lost on restart; for demos and tests). Without htcondordb, a server with links in use refuses to start unless this is `memory`. *Restart.* |
| `IRI_LINK_CACHE_TTL` | `30` | Seconds each server process keeps a link lookup. An unlink through another process takes effect here within it. *Restart.* |
| `IRI_ACCOUNT_DIRECTORY` | `schedd` | Where an account's standing is read: `schedd` (the schedd's user records, as the server's account) or `scim` (the AP's SCIM directory, with the schedd's records for accounts SCIM does not have) ([Suspended accounts](authentication.md#suspended-accounts)). *Restart.* |
| `IRI_ACCOUNT_DIRECTORY_URL` | | `scim`: the SCIM base URL, such as `https://ap.example.org/scim/v2`. *Restart.* |
| `IRI_ACCOUNT_DIRECTORY_TOKEN_FILE` | | `scim`: absolute path of a file holding an htcondor-api API key with `scim:read`. Reread when it changes. *Restart.* |
| `IRI_ACCOUNT_DIRECTORY_CA_FILE` | | `scim`: PEM CA certificates trusted for the directory's HTTPS, beside the system's. *Restart.* |
| `IRI_ACCOUNT_DIRECTORY_FALLBACK` | `schedd` | `scim`: read the schedd's user records when the SCIM directory cannot be reached; `none` does not. *Restart.* |
| `IRI_ACCOUNT_DIRECTORY_CHECK` | `true` | Check the account of every request that maps to one; `false` checks nothing. *Restart.* |
| `IRI_ACCOUNT_DIRECTORY_CACHE_TTL` | `30` | Seconds an answer is used; the directory is read again this often. *Restart.* |
| `IRI_ACCOUNT_DIRECTORY_MAX_STALENESS` | `120` | Seconds an answer is used while the directory cannot be reached; after that, requests the check applies to answer `503`. *Restart.* |
| `IRI_ACCOUNT_DIRECTORY_REQUIRED` | `false` | Refuse an account the directory has no record of. *Restart.* |
| `IRI_SCIM_ENABLE` | `false` | Serve the SCIM identities extension at `/scim/v2/Users` ([Provisioning links through SCIM](authentication.md#provisioning-links-through-scim)). |
| `IRI_SCIM_CLIENTS_FILE` | | With `IRI_SCIM_ENABLE`: absolute path of the SCIM clients file, one `<name> <sha256 of the secret, hex>` per line. Reread when it changes. |

## Accounting

| Knob | Default | Meaning |
|---|---|---|
| `IRI_ACCOUNT_SOURCE` | `none` | Where projects and allocations come from: `none`, `htcondor` or `slurm` ([Accounts and projects](accounts.md)). *Restart.* |
| `IRI_ACCOUNT_ATTRIBUTE` | `ProjectName` | The job attribute `attributes.account` is stored in and usage is summed by. *Restart.* |
| `IRI_ACCOUNT_PROJECT_MAP` | | `htcondor`: the file listing each local account's projects, in `CLASSAD_USER_MAPFILE` format. |
| `IRI_ACCOUNT_ALLOCATIONS` | | `htcondor`: `project:node-hours` entries, imported once into `iri_allocations` ([Allocations](allocations.md#configuration-import)). *Restart.* |
| `IRI_ACCOUNT_DEFAULT_ALLOCATION` | `0` | `htcondor`: node-hours given to a project that never had an allocation; `0` gives none. |
| `IRI_ACCOUNT_CORES_PER_NODE` | `0` | `htcondor`: cores in a node, to turn core-hours into node-hours; `0` counts each job as one node. *Restart.* |
| `IRI_ACCOUNT_HISTORY_LIMIT` | `100000` | `htcondor`: queue and history records one read of a caller's projects takes. |

## Allocations

Read with `IRI_ACCOUNT_SOURCE = htcondor` ([Allocations](allocations.md)).

| Knob | Default | Meaning |
|---|---|---|
| `IRI_ALLOCATION_ENFORCEMENT` | `warn` | A job submitted or updated through the API that asks for more than its project has left, or whose project has no allocation: `warn` (accepted, with a warning), `deny` (`403`) or `none`. *Restart.* |
| `IRI_ALLOCATION_OVERDRAFT` | `0` | How far a project may go beyond its allocation: node-hours, or a percentage of the allocation (`10%`). *Restart.* |
| `IRI_ALLOCATION_HOLD_IDLE_JOBS` | `false` | Hold idle jobs submitted through the API that what their project has left does not cover; release them when it does. Other jobs are never held. *Restart.* |
| `IRI_ALLOCATION_RECONCILE_INTERVAL` | `300` | Seconds between reconciler passes. *Restart.* |
| `IRI_ALLOCATION_RECONCILE_PAGE_SIZE` | `500` | History records one read and one ledger write hold. *Restart.* |
| `IRI_ALLOCATION_RECONCILE_MAX_PAGES` | `200` | Pages one pass reads at most. *Restart.* |
| `IRI_ALLOCATION_RECONCILE_FALLBACK_WINDOW` | `86400` | Seconds of history read by time when htcondordb's history log no longer holds the reconciler's position. *Restart.* |
| `IRI_ALLOCATION_DEPARTED_TTL` | `604800` | Seconds a job that left the queue may be missing from the history before it is charged from its last queue snapshot. *Restart.* |

## Off-host issuer

Read only with `IRI_TOPOLOGY = REMOTE` and `IRI_USER_CREDENTIALS = issuer`.

| Knob | Default | Meaning |
|---|---|---|
| `IRI_ISSUER_URL` | `IRI_PUBLIC_URL` + `/issuer` | The issuer, the `iss` of its tokens, such as `https://iri.example.org/issuer`. An `https` URL whose path is not under `/api`. |
| `IRI_ISSUER_AUDIENCE` | the host part of `IRI_SCHEDD_NAME` | The `aud` of its tokens, which the schedd's host lists in `SCITOKENS_SERVER_AUDIENCE`; `ANY` for any audience. |
| `IRI_ISSUER_TOKEN_LIFETIME` | `1200` | Lifetime of each token. |
| `IRI_ISSUER_KEY_LEAD` | `900` | How long a key added by `issuer rotate` is published before it signs. |
| `IRI_ISSUER_ALGORITHM` | `RS256` | The signing algorithm: `RS256`, `ES256`, `ML-DSA-44`, `ML-DSA-65` or `ML-DSA-87` ([Issuer keys and algorithms](offhost.md#issuer-keys-and-algorithms)). |
| `IRI_ISSUER_STANDBY_ALGORITHMS` | `RS256, ML-DSA-44` | Algorithms whose keys are published without signing. |

## Test tokens

| Knob | Default | Meaning |
|---|---|---|
| `IRI_TEST_TOKENS` | `false` | `true` lets a peer with HTCondor `ADMINISTRATOR` authorization install a temporary verification key for `htcondor-iri test-token` ([Self-test](self-test.md#test-tokens)). |
| `IRI_TEST_TOKENS_LOCAL_ONLY` | `true` | The peer installing a test key must be on the server's host: `FS` authentication or a loopback address. `false` accepts any peer with `ADMINISTRATOR`. |

## Web interface

Read only with `IRI_WEB_ENABLE = true` ([Web interface](web-interface.md)).

| Knob | Default | Meaning |
|---|---|---|
| `IRI_WEB_ENABLE` | `false` | Serve the web interface beside the API. Needs `IRI_PUBLIC_URL`: `https`, or `http` for `localhost`, with no path. *Restart.* |
| `IRI_WEB_PROVIDER` | required | The entry of `IRI_AUTH_PROVIDERS` browsers log in through: an `htcondor_api` provider (the site account), or an `oidc` provider, whose mapfile, links and mapping service map the identity to an account and which must read a discovery document (not `JWKS_URL` without `DISCOVERY_URL`). |
| `IRI_WEB_CLIENT_ID` | required | The OAuth2 client registered with that issuer, with redirect URI `IRI_PUBLIC_URL` + `/login/callback`. |
| `IRI_WEB_CLIENT_SECRET_FILE` | | Absolute path of a file holding the client's secret. Read as root at start. Empty: a public client. *Restart.* |
| `IRI_WEB_SCOPES` | `openid`; `htcondor:identity` with an `htcondor_api` provider; `openid offline_access htcondor:idtoken condor:/READ condor:/WRITE` with `IRI_USER_CREDENTIALS = htcondor-api` | Scopes requested at login, a list. With an `oidc` provider it must include `openid`. With an `htcondor_api` provider, `htcondor:identity` goes with no scope but `openid`; set `openid` alone for htcondor-api v0.35.0 and earlier. With `IRI_USER_CREDENTIALS = htcondor-api`, `htcondor:identity` is an error and the server warns when `offline_access` or `htcondor:idtoken` is missing. |
| `IRI_WEB_ADMINS` | | Former name of `IRI_ADMINS`, read when `IRI_ADMINS` is not set. |
| `IRI_WEB_SESSION_LIFETIME` | `28800` | How long a login lasts. |
| `IRI_WEB_ACTIVITY_WINDOW` | `1209600` | How far back the activity pages read history: the jobs that left the queue within it. |

## Metrics

[Monitoring](monitoring.md) describes `/metrics` and the counters kept in htcondordb.

| Knob | Default | Meaning |
|---|---|---|
| `IRI_METRICS_LISTEN` | | An address (`host:port`) where `/metrics` is served over plain HTTP, without authentication: a loopback address (`127.0.0.1`, `[::1]`, `localhost`) unless `IRI_METRICS_LISTEN_ALLOW_REMOTE` is `true`. Empty: no such listener. `/metrics` on `IRI_LISTEN` always needs a bearer token. *Restart.* |
| `IRI_METRICS_LISTEN_ALLOW_REMOTE` | `false` | `true` accepts an `IRI_METRICS_LISTEN` address that is not loopback: a private address, or all addresses. *Restart.* |
| `IRI_METRICS_TOKEN_FILE` | | Absolute path of a file holding a bearer token (at least 16 characters) that reads `/metrics` on `IRI_LISTEN`. Read as root at start. API tokens of the accounts in `IRI_ADMINS` read it too. *Restart.* |
| `IRI_METRICS_INSTANCE` | `<host>:<IRI_LISTEN port>` | The name this server keeps its counters under in the `iri_metrics` table. Each server sharing one htcondordb needs its own. *Restart.* |
| `IRI_METRICS_PERSIST_INTERVAL` | `60` | Seconds between writes of the counters to htcondordb (at least 10), and between reads of the history; they are also written at a clean stop. `0` keeps them in memory: they start from zero at each start, and the history is read every minute. *Restart.* |
| `IRI_METRICS_HISTORY_DAYS` | `14` | Days of hour-by-hour counts kept (in the table and in memory), 1 to 90. Totals rows of instances that have written nothing for as long are removed. *Restart.* |

## condor_master

Co-located, the schedd host's `condor_master` starts the server:

| Knob | Value | Meaning |
|---|---|---|
| `DAEMON_LIST` | `$(DAEMON_LIST) IRI` | Start the server. |
| `IRI` | `/usr/sbin/htcondor-iri` | The program. |
| `IRI_ARGS` | `serve` | Its arguments. |

The package's `60-htcondor-iri.conf` sets `IRI` and `IRI_ARGS`.

## HTCondor settings the server relies on

| Knob | Where | Meaning |
|---|---|---|
| `SEC_PASSWORD_DIRECTORY` | server's host | Holds the signing key `POOL`. Co-located it signs IDTOKENs: HTCondor's AP installation puts it there, and a CE's collector creates it. Off-host it seals the issuer's keys, and `issuer init` or the server's first start creates it. |
| `TRUST_DOMAIN`, `UID_DOMAIN` | co-located | The IDTOKENs' issuer and the domain of each user's identity, `<user>@$(UID_DOMAIN)`. HTCondor's defaults (`$(UID_DOMAIN)`, `$(FULL_HOSTNAME)`) serve. |
| `AUTH_SSL_SERVER_CERTFILE`, `AUTH_SSL_SERVER_KEYFILE` | server's host | The host's certificate, served when `IRI_TLS_CERTIFICATE_FILE` and `IRI_TLS_KEY_FILE` are unset. |
| `SEC_TOKEN_DIRECTORY`, `SEC_TOKEN_SYSTEM_DIRECTORY` | off-host | With `IRI_USER_CREDENTIALS = htcondor-api`: the directory holding the server's own IDTOKEN, for `IRI_SERVICE_USER@$(UID_DOMAIN)`, which the AP's administrator issues. `SEC_TOKEN_DIRECTORY` wins when set; the package's `condor_config` sets `SEC_TOKEN_SYSTEM_DIRECTORY = /etc/htcondor-iri/tokens.d`. Reread when it changes. |
| `COLLECTOR_HOST` | server's host | Where the schedd and htcondordb are located. |
| `SCHEDD_JOB_QUEUE_LOG_FLUSH_DELAY` | schedd's host | Optional: `1` brings job states to htcondordb within a second ([htcondordb](htcondordb.md)). |
| `HTCONDORDB_TABLE_IRI_INCIDENTS_OWNER`, `HTCONDORDB_TABLE_IRI_EVENTS_OWNER`, `HTCONDORDB_TABLE_IRI_SERVICE_OWNER`, `HTCONDORDB_TABLE_IRI_ALLOCATIONS_OWNER`, `HTCONDORDB_TABLE_IRI_ALLOCATION_CHANGES_OWNER`, `HTCONDORDB_TABLE_IRI_USAGE_LEDGER_OWNER`, `HTCONDORDB_TABLE_IRI_USAGE_RUNNING_OWNER`, `HTCONDORDB_TABLE_IRI_METRICS_OWNER`, `HTCONDORDB_TABLE_IRI_IDENTITY_LINKS_OWNER` | schedd's host | `condor@$(UID_DOMAIN), htcondor-iri@$(UID_DOMAIN)`, set by the package's `60-htcondor-iri.conf` ([htcondordb](htcondordb.md), [Allocations](allocations.md#tables)). |
| `START_LOCAL_UNIVERSE` | CE | Admits the task jobs ([HTCondor-CE](ce.md#let-task-jobs-run-in-the-local-universe)), and off-host the route-check jobs ([Off-host](offhost.md#on-the-ce)). |
| `CERTIFICATE_MAPFILE`, `SCITOKENS_SERVER_AUDIENCE` | AP, off-host | Trust the issuer ([Off-host](offhost.md#on-the-ap)). Not needed with `IRI_USER_CREDENTIALS = htcondor-api`. |
| `SCITOKENS_SERVER_AUDIENCE`, `HTCONDORDB.SEC_DEFAULT_AUTHENTICATION_METHODS` | CE, off-host | Trust the issuer; the mapfile line goes in `/etc/condor-ce/mapfiles.d/` ([Off-host](offhost.md#on-the-ce)). |
| `UID_DOMAIN` | off-host, CE | The CE's `UID_DOMAIN`, the domain of each user's identity on the CE. |
