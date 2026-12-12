# Troubleshooting

## Where to look

- `htcondor-iri self-test` ([Self-test](self-test.md)): every part of the deployment, each failure with its fix; `-e2e` runs a job through the API.
- The server's log: `IRI_LOG` (co-located, `$(LOG)/iri/IriLog`, such as `/var/log/condor/iri/IriLog`) or `journalctl -u htcondor-iri` (off-host). Each request is one `access` line with its method, path, status, local user and duration. `serve -debug` adds debug lines, among them why a token was refused.
- `htcondor-iri config check` (off-host and on a CE, with the server's `CONDOR_CONFIG`): the configuration as the server reads it, the resources and their ids, and warnings.
- The schedd's log with `SCHEDD_DEBUG = D_COMMAND`: each command with the identity it authenticated as.
- `condor_q -constraint 'IriJob || IriTask'` and `condor_history` for the jobs and tasks the server submitted.

## The server does not start

| Log or symptom | Cause |
|---|---|
| `configuration refused` | A knob is wrong; `config check` names it. |
| `all three are needed to mint IDTOKENs` | Co-located: `SEC_PASSWORD_DIRECTORY`, `TRUST_DOMAIN` or `UID_DOMAIN` is set to nothing. |
| `reading the IDTOKEN signing key` | Co-located: `$(SEC_PASSWORD_DIRECTORY)/POOL` is missing. HTCondor's AP installation (`get_htcondor`, or `condor_store_cred add -c` with the pool password) puts it there. |
| `no key pair is readable` | `IRI_TLS_CERTIFICATE_FILE` and `IRI_TLS_KEY_FILE`, or the host's `AUTH_SSL_SERVER_CERTFILE` and `AUTH_SSL_SERVER_KEYFILE` when those are unset, name no pair the server can read ([HTTPS](colocated.md#https)). Off-host the server reads them as `htcondor-iri`. |
| `cannot give up root` | `IRI_SERVICE_USER` (default `htcondor-iri`) does not exist. |
| `cannot listen` | `IRI_LISTEN` is in use, the TLS files do not hold a certificate and its key, or (`permission denied`) its port is below 1024 and the server started neither as root nor with `CAP_NET_BIND_SERVICE`. |
| Nothing in `IRI_LOG`, and `condor_master` restarts `IRI` every few seconds | `IRI_LOG` is set to nothing or not writable, or the configuration was refused before the log opened, so the error went to `/dev/null`; run `sudo htcondor-iri serve` by hand to see it. |
| `is not writable by htcondor-iri` | `IRI_LOG` or `IRI_AUDIT_LOG` is in a directory the server's account cannot write, such as `$(LOG)` itself; use `$(LOG)/iri/`, which the server creates. |
| `collector advertise failed ... DENIED` in `IRI_LOG` | The collector does not take the server's ad; add `COLLECTOR.ALLOW_DAEMON = $(ALLOW_DAEMON) htcondor-iri@$(UID_DOMAIN)`, or set `IRI_ADVERTISE = false`. |
| `condor_restart -daemon IRI` says `Can't find address for local IRI` | `IRI_ADDRESS_FILE` is not set. |
| `SciTokens issuer setup failed` | Off-host: the keystore cannot be opened with the host's signing keys, or the signing algorithm cannot be presented by this build. `holds no readable signing key` means the keystore exists but its signing key is gone: restore it from the backup. |
| `IRI_ACCOUNT_SOURCE = htcondor needs htcondordb` | htcondordb cannot be found; set `COLLECTOR_HOST` or `IRI_HTCONDORDB_ADDRESS`. |

## Requests fail

| Answer | Look at |
|---|---|
| `401` for every token | The token's `iss` must equal a provider's `ISSUER` exactly, and every `aud` value must be in its `AUDIENCE`. Run `serve -debug` to see the reason. |
| `401` for some users | The AmSC project or the OIDC identity is not in the provider's map, or `allowed_sub` leaves the user out. The map must be readable by `htcondor-iri`. |
| `422` on submit naming `directory` or a path | The path is not under any `IRI_FILESYSTEM_<name>_ROOT`. |
| `422` naming `attributes.account` | The project is not one of the caller's (`GET /account/projects`); check `IRI_ACCOUNT_PROJECT_MAP`. |
| `422` naming `attributes.queue_name` | AP: add the name to `IRI_COMPUTE_<name>_QUEUE`. CE: no route accepts the job; check the routes with `condor_ce_job_router_info`. |
| `503` on a keyed submit | htcondordb cannot be reached, so the `Idempotency-Key` cannot be checked against finished jobs. |
| `503` on anything else | The schedd cannot be reached. The compute resource shows `down` and a generated incident. |
| A submitted job is owned by `htcondor-iri`, not the user | The schedd authenticated the server with `FS`. The server never offers `FS`; check that the schedd accepts `IDTOKENS` (co-located) or `SCITOKENS` (off-host) for `WRITE`. |

## Filesystem tasks stay `pending`

A task is a local-universe job on the schedd's host. `condor_q -constraint IriTask -better-analyze` says why it does not start. On a CE, `START_LOCAL_UNIVERSE` must admit it ([HTCondor-CE](ce.md#let-task-jobs-run-in-the-local-universe)), and `/usr/sbin/htcondor-iri` must be the installed binary (`IRI_TASK_EXECUTABLE`).

## Job status lags

Status comes from htcondordb, which follows the schedd's job queue log. Without `SCHEDD_JOB_QUEUE_LOG_FLUSH_DELAY = 1` a state change reaches it up to 5 seconds late.

## Off-host

- Every request fails with an authorization error: the AP's mapfile line is missing or does not match `IRI_ISSUER_URL`. `htcondor-iri issuer schedd-config -mapfile-line` prints the line it must have.
- The schedd logs that it cannot fetch the issuer's keys: the AP must reach `https://iri.example.org/issuer/jwks` and trust its certificate.
- Tokens are refused for a few minutes after a key change: see [Issuer keys and algorithms](offhost.md#issuer-keys-and-algorithms).
