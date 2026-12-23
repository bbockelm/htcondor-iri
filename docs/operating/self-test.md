# Self-test

`htcondor-iri self-test` checks a deployment: its configuration, the schedd and htcondordb, the batch system a CE routes to, filesystems, authentication providers, TLS and, off-host, the SciTokens issuer. Each check prints one line, `PASS`, `WARN`, `FAIL` or `SKIP`, with its reason; a `WARN` or `FAIL` line is followed by a fix. The exit status is 1 when any check fails.

Run it where the server runs, as the server is started: co-located and on a CE as root on the schedd's host, off-host as `htcondor-iri` with the server's configuration.

```sh
sudo htcondor-iri self-test                    # co-located on an AP
sudo env CONDOR_CONFIG=/etc/condor-ce/condor_config htcondor-iri self-test   # on a CE
sudo -u htcondor-iri CONDOR_CONFIG=/etc/htcondor-iri/condor_config htcondor-iri self-test   # off-host
htcondor-iri self-test -json                   # one JSON document: results, timeline, summary
```

`-config FILE` reads another configuration than `CONDOR_CONFIG`. The self-test changes nothing except with `-e2e`, and off-host in front of a CE, where each route check is a route-check job on the CE, as for every submit.

## Checks

| Group | Check | Fails or warns when |
|---|---|---|
| `config` | `load`, `knob` | The configuration does not load; each wrong knob is one line. |
| `config` | `unknown-knob` | An `IRI_*` knob is set that the server does not read, directly or as a `$(NAME)` in another knob: misspelled (the closest knob is suggested), or for a resource or provider its list knob does not name. |
| `config` | `deprecated-knob` | A deprecated knob is set; the fix names its replacement. |
| `config` | `warning`, `project-map` | The configuration's own warnings; `IRI_ACCOUNT_PROJECT_MAP` does not parse. |
| `schedd` | `reachable`, `identity` | The schedd does not answer the server's credential at `READ`, or maps it to an account other than `IRI_SERVICE_USER`. |
| `schedd` | `version` | The schedd's collector ad is not found. On success, its version. |
| `schedd` | `flush-delay` | `SCHEDD_JOB_QUEUE_LOG_FLUSH_DELAY` is not `1` on the schedd. |
| `schedd` | `local-universe` | `START_LOCAL_UNIVERSE` does not admit task jobs running `IRI_TASK_EXECUTABLE`; off-host in front of a CE, route-check jobs too; on a CE, also when it admits other local-universe jobs. |
| `htcondordb` | `reachable`, `mirror`, `lag` | htcondordb is not found or refuses the server; it does not mirror this schedd; it is more than 30 seconds behind. |
| `ce` | `router-tool`, `route` | The route check does not run (`IRI_CE_JOB_ROUTER_INFO`; off-host, a route-check job on the CE); no route accepts a job for a compute resource's queue. Each resource's route and target are listed. |
| `slurm` | `sbatch`, `squeue`, `scontrol`, `sacct`, `scancel`, `accounting` | For a route to BLAHP Slurm: a command is missing from `slurm_binpath` in `/etc/blah.config` (or `PATH`) or `--version` fails; `sacct` returns no accounting because Slurm accounting storage is disabled or slurmdbd cannot be reached. |
| `condor` | `pool-schedd` | For a route to another HTCondor pool: its schedd is not in its collector. |
| `filesystem` | `<name>` | A root does not exist or is not a directory; `/proc` or a mount point lies beneath it, which `os.Root` does not confine. |
| `filesystem` | `task-executable` | `IRI_TASK_EXECUTABLE` is missing, is not executable, or reports another version than this program. |
| `auth` | `<provider>/config` | The provider's knobs, mapfile or project map do not load. |
| `auth` | `<provider>/discovery`, `<provider>/jwks` | `oidc` and `amsc_keycard`: the discovery document or key set cannot be fetched, the discovery document names another issuer, or the key set holds no signing key. |
| `auth` | `<provider>/metadata` | `htcondor_api`: the authorization server metadata at `<ISSUER>/.well-known/oauth-authorization-server` cannot be fetched, names another issuer, or names no authorization or token endpoint. |
| `auth` | `<provider>/whoami` | `htcondor_api`: `WHOAMI_URL`, asked without a token, answers neither htcondor-api's whoami document nor 401. |
| `auth` | `<provider>/clock` | This host's clock differs from the issuer's `Date` header by more than 5 seconds (warn) or more than the provider's `LEEWAY` (fail). |
| `tls` | `listener` | No TLS and `IRI_PUBLIC_URL` is not `https` (off-host this fails: the schedd's host fetches the issuer's keys over HTTPS only). |
| `tls` | `certificate`, `validity`, `name`, `chain` | The certificate and key do not load or match; it expires within 14 days or has expired; it does not name the host in `IRI_PUBLIC_URL`; its chain does not verify against this host's trust store (a private CA warns). The pair is the one the server serves ([HTTPS](colocated.md#https)): from `IRI_TLS_CERTIFICATE_FILE` and `IRI_TLS_KEY_FILE`, or the host's `AUTH_SSL_SERVER_CERTFILE` and `AUTH_SSL_SERVER_KEYFILE` when those are unset; `certificate` fails when pairs are named and none is readable. With the TLS knobs set to nothing, the certificate served at `IRI_PUBLIC_URL` is checked. |
| `issuer` | `keys`, `jwks` | Off-host: the keystore has no published key for an algorithm in `IRI_ISSUER_ALGORITHM` or `IRI_ISSUER_STANDBY_ALGORITHMS`, or no active signing key; `IRI_ISSUER_URL` does not serve the keystore's keys. |
| `issuer` | `schedd-trust` | Off-host: the schedd did not accept a token from this issuer. The `schedd` check presents one, so this fails when the schedd cannot fetch the issuer's keys or its `CERTIFICATE_MAPFILE` does not map the issuer; the fix gives the mapfile line. |

Off-host, the filesystem and batch-system checks are skipped: the roots and the batch system's commands are on the schedd's host, and `-e2e` reaches them there.

## End to end

`-e2e` also runs a job through the server's own API, as a client would:

1. `GET /account/whoami` with the token.
2. A `mkdir` filesystem task makes `iri-self-test-<random>` in the user's storage location on the first filesystem whose `USER_PATH` names the user (`-dir` picks another directory).
3. A job runs `/bin/sh -c "echo <marker>"` on the first compute resource, its stdout in that directory.
4. The job is followed to `completed`, each state change with its time.
5. A `download` task fetches the stdout, which must be the marker.
6. An `rm` task removes the directory, and the tasks are deleted.

```sh
sudo htcondor-iri self-test -e2e -token token.jwt
sudo htcondor-iri self-test -e2e -user alice      # mints a test token; needs IRI_TEST_TOKENS
```

The report ends with the timeline:

```
end-to-end timeline:
  14:25:47.766  +    0.0s  token accepted for local user alice
  14:25:47.786  +    0.0s  mkdir task 2.0-a31a19e53e2bdf7a9d30a05a8dfd74de submitted
  14:25:47.799  +    0.1s  mkdir task 2.0-a31a19e53e2bdf7a9d30a05a8dfd74de pending
  14:25:48.801  +    1.1s  mkdir task 2.0-a31a19e53e2bdf7a9d30a05a8dfd74de active
  14:25:49.053  +    1.3s  mkdir task 2.0-a31a19e53e2bdf7a9d30a05a8dfd74de completed
  14:25:49.060  +    1.3s  job 3.0 submitted to pool
  14:25:49.062  +    1.3s  job 3.0 queued: Waiting in the queue
  14:25:52.063  +    4.3s  job 3.0 active: Running
  14:25:54.065  +    6.3s  job 3.0 completed: Exited with code 0
  14:25:54.078  +    6.3s  download task 4.0-fa6b24c743f6c75dd6b670f35a216495 submitted
  ...
  14:25:55.350  +    7.6s  stdout downloaded and matches
  ...
  14:25:56.633  +    8.9s  deleted 3 task(s)
```

The server is reached at `-url`, or at `IRI_PUBLIC_URL`, or at `IRI_LISTEN` on this host. Its certificate is checked against this host's trust store, the certificate the server serves and `-ca FILE`, for the host in `IRI_PUBLIC_URL`. `-timeout` (default `10m`) bounds the job; a job that does not finish in time is canceled. The token is sent only over `https`, or `http` to a loopback address.

## Test tokens

`htcondor-iri test-token` mints a token the running server accepts as if a configured provider had issued it, for a subject the operator names. It makes a new key pair and asks the server, over its HTCondor command port, to trust the public key for that provider's issuer until the token expires. The server holds the key in memory only and records its installation and removal, and every refused request, in its log and its [audit journal](colocated.md#audit-journal) (`app.iri.testkey`). A request authenticated with it is logged with `test_key=<kid>`.

```sh
sudo htcondor-iri test-token -provider cilogon -sub http://cilogon.org/serverA/users/1234 > token.jwt
sudo htcondor-iri test-token -provider amsc -sub alice -claim amsc_project_context=proj-a -lifetime 30m > token.jwt
sudo htcondor-iri test-token -provider cilogon -remove iri-test-0123abcd
```

| Flag | Meaning |
|---|---|
| `-provider` | The provider, an `IRI_AUTH_PROVIDERS` entry. |
| `-sub` | The token's subject, mapped to a local user as the provider maps any token. The key verifies tokens with this subject only. |
| `-claim NAME=VALUE` | An extra claim, repeatable; `true`, `false` and integers keep their JSON types. `iss`, `aud`, `exp`, `iat`, `nbf`, `jti` and `sub` are set by the tool. |
| `-lifetime` | The token's and the key's lifetime; default `10m`, at most `1h`. |
| `-remove KID` | Remove the key `KID` (printed on standard error when it was installed) before it expires. |
| `-address` | The server's command address. Default: the first line of `IRI_ADDRESS_FILE`. |

Limits:

- The server answers only while `IRI_TEST_TOKENS = true`, and only to a peer with HTCondor `ADMINISTRATOR` authorization over an authenticated, integrity-protected session.
- The peer must be on the server's host: authenticated with `FS`, or connected from a loopback address. `IRI_TEST_TOKENS_LOCAL_ONLY = false` lifts this, so any peer with `ADMINISTRATOR` may install keys.
- A token signed by a test key is refused when it maps to `root`, `condor`, `IRI_SERVICE_USER` or an account in `QUEUE_SUPER_USERS`.
- A test key signs API bearer tokens only; an ID token it signed is refused for a [web interface](web-interface.md) login.
- A test key's id starts with `iri-test-`. A key id the provider's issuer publishes is never installed, and a key the issuer starts publishing under the same id takes precedence.

`IRI_TEST_TOKENS` is off by default: a token minted this way acts as any unprivileged user the provider maps, which `ADMINISTRATOR` does not otherwise grant. Set it on test deployments, or for the duration of a test, and run `condor_reconfig` (off-host, `systemctl reload htcondor-iri`); `self-test` warns while it is on. Turning it off and reconfiguring removes every test key, as does a restart. A reconfig that changes the `IRI_AUTH_*` settings replaces the providers and their test keys with them.

`self-test -e2e -user NAME` uses a test token with subject `NAME` for the first provider, and removes its key when it finishes; `-provider`, `-sub` and `-claim` choose others.
