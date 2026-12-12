# `ap` test environment

An HTCondor Access Point for htcondor-iri's backend integration tests (Layer 1 in the [design notes](../../../docs/design_notes/DESIGN.md)), plus `ap-remote`, an off-host client on the same network.

| Container | Hostname | What runs |
|---|---|---|
| `iri-ap-ap` | `ap.iri-ap.test` | `htcondor/mini:26.1.0-el9` (HTCondor 26.1.0, EL9; amd64 or arm64, as the Docker host): collector, negotiator, schedd, startd under `condor_master`; htcondordb in ScheddSync mode under the same master; the htcondor-iri slot (off by default) |
| `iri-ap-remote` | `remote.iri-ap.test` | No daemons. Its own HTCondor configuration (`CONDOR_CONFIG=/etc/condor-remote/condor_config`, `CONDOR_HOST = ap.iri-ap.test`) |

Both run the image `iri-ap:dev` (`IRI_AP_IMAGE` names another tag, for `env.sh build` and every script that runs this environment), on the Docker network `iri-ap`.

What the AP is configured with:

- Users `alice` (uid 2001) and `bob` (uid 2002), homes under `/home`; service account `htcondor-iri`.
- `UID_DOMAIN = TRUST_DOMAIN = iri-ap.test`. The pool signing key `/etc/condor/passwords.d/POOL` is created at first start, so IDTOKENs for `<user>@iri-ap.test` work.
- Authentication is the shipped `security:recommended` default (`FS,IDTOKENS,KERBEROS,SCITOKENS,SSL`, FS first). Nothing reorders it.
- `SCHEDD_DEBUG = D_COMMAND`: every command the schedd handles is logged with the authenticated identity (`Calling HandleReq <...> for command N (NAME) from <user> <peer>`).
- htcondordb is the release of the version `test/deps/go.mod` requires, installed from its RPM (checked against the release's `SHA256SUMS.txt`); with `HTCONDORDB_REF` set, it is built from that ref of `HTCONDORDB_REPO` (default `~/projects/htcondordb`) instead. It runs as `HTCONDORDB` in `DAEMON_LIST`/`DC_DAEMON_LIST` with `HTCONDORDB_SYNC_SCHEDD = true`, using the package's own `50-htcondordb.conf`.
- The htcondordb tables `iri_incidents`, `iri_events`, `iri_allocations`, `iri_allocation_changes`, `iri_usage_ledger` and `iri_usage_running` are owned by `condor@iri-ap.test`, the co-located server's identity (`HTCONDORDB_TABLE_<NAME>_OWNER`): the owner can write them, and every other identity can only read them.
- `/usr/libexec/iri-firsttest/fsop-test.sh`: the stand-in for `htcondor-iri fsop` that the first tests' task jobs run.

## The htcondor-iri slot

`test/env/ap/iri/` (or `IRI_SLOT_DIR`) is mounted at `/opt/htcondor-iri`:

| In the slot | Becomes |
|---|---|
| `htcondor-iri` | `/usr/sbin/htcondor-iri` (a Linux binary for the Docker host's architecture) |
| `config.d/*.conf` | copied to `/etc/condor/config.d/70-htcondor-iri-*.conf` at start (`IRI_*` knobs) |
| `etc/` | `/etc/htcondor-iri` (mapfiles and the like) |

`IRI = /usr/sbin/htcondor-iri` and `IRI_ARGS = serve` are always defined. Start with `IRI_ENABLE=true` to add `IRI` to `DAEMON_LIST`; the container refuses to start if the binary is missing. The server listens inside the network; nothing is published on the host.

## Use

```sh
test/env/ap/env.sh up      # build iri-ap:dev, start, wait until ready
test/firsttests/ap/run.sh  # the first tests (below); brings the environment up if needed
test/env/ap/env.sh down    # remove containers, network and volumes
```

`env.sh build` only builds; `env.sh wait` waits for the schedd, startd and htcondordb ads and the signing key. A cold build downloads the htcondordb RPM; a build from `HTCONDORDB_REF` takes about a minute more for htcondordb's Go build (the Go module cache is a BuildKit cache mount).

Handy inside the AP: `docker exec -u alice iri-ap-ap condor_q`, `docker exec iri-ap-ap htcondordb-cli -e 'SELECT ClusterId, Owner, IriTask FROM history'`, `docker exec iri-ap-ap tail -f /var/log/condor/SchedLog`.

## Status, account and storage

`test/env/ap/status-account-test.sh` builds `htcondor-iri` and `iri-test-issuer` for the container, copies them and a test configuration into the running AP, starts both on ports 18443 and 18900, and checks:

- `htcondor-iri incident open|resolve` and `event add`, run as root, show up under `GET /status/incidents` and move the resources' `current_status`.
- The same commands with `IRI_SERVICE_USER` set to `alice` or `htcondor-iri` are refused by htcondordb and store nothing.
- Jobs alice and bob submit with `ProjectName` appear as projects, allocations and node-hour usage under `/account`, after `htcondor-iri allocation reconcile-now` charges them.
- `/storage/locations` for `home` and `tmp`.

It removes everything it installed on exit, prints a PASS/FAIL line per check and exits non-zero on any failure.

## Allocations

`test/env/ap/allocation-test.sh` does the same on ports 18444 and 18901 with `IRI_ALLOCATION_ENFORCEMENT = deny` and `IRI_ALLOCATION_HOLD_IDLE_JOBS = true`, and checks 42 things:

- `htcondor-iri allocation create` as root; as `alice` or `htcondor-iri` it is refused and stores nothing.
- Two finished `condor_submit` jobs are charged once by `reconcile-now`, and not again by a second pass; a running job is counted so far.
- `/account` reports the allocation, usage and job counts from the tables.
- An API submit to the exhausted project answers `403`; after `allocation adjust -credit 1`, a 600 s job is accepted and a 10 h one refused.
- A pass holds alice's idle API job of the exhausted project, and the pass after the credit releases it; bob's idle `condor_submit` jobs of the same project stay idle and are never held.
- An idle API job of alice's declaring 30 minutes reserves 0.5 node-hours: `/account` and `allocation usage` show it, and an API submit of 30 minutes that would fit without it is refused. bob's `condor_submit` job declaring 30 minutes reserves nothing.
- An API submit to a project with no allocation answers `403` (`No allocation`).

The server's passes are an hour apart; the test drives each pass it checks with `reconcile-now`.

## A second copy

To run beside another copy of the environment, give the containers, network and image other names in a compose override and point the scripts at the AP container:

```sh
export COMPOSE_PROJECT_NAME=iri-mine COMPOSE_FILE=compose.yaml:/path/to/override.yaml
export IRI_AP_CONTAINER=iri-mine-ap IRI_AP_REMOTE_CONTAINER=iri-mine-remote
test/env/ap/env.sh up
```

## First tests

`test/firsttests/ap/run.sh [a c d e f b]` cross-compiles `iri-ap-firsttest` (a Go program using golang-htcondor v0.34.0 the way the server will), mounts it at `/opt/firsttests`, and runs each test in the right container: as `htcondor-iri` on the AP with IDTOKENs minted as root beforehand, or as a client in `ap-remote`. Each step prints `RESULT {json}` lines; they are collected in `.cache/firsttests/ap/results.jsonl` with each step's stdout and log beside it. The driver exits non-zero unless every expected result is present and `PASS`.

| Test | What it does |
|---|---|
| `a` | As alice (IDTOKEN, FS stripped): `SubmitRemote` a local-universe task with `request.json` spooled, reschedule, wait, fetch `result.json` from the spool over cedar. Asserts Owner, the uid and user the script ran as, and the request round trip. Probes `StageOutFinish` and waits for the job to leave the queue |
| `b` | `LATENCY_N` (100) sequential tasks like `a`; `b-noresched`: `NORESCHED_N` (10) without the reschedule; `b-noinput`: `NOINPUT_N` (20) with the request as an argument and nothing spooled. Median, p95, min, max of submit-to-result-readable |
| `c` | From `ap-remote`, as alice, local `Submit` (no spooling) of a vanilla job with `initialdir = /home/alice/iri-c`; `c-output` checks on the AP that `out.txt` is there, owned by alice, and written by uid 2001 |
| `d-a`, `d-c` | The schedd's `D_COMMAND` lines for `a` and `c`: every client command authenticated as `alice@iri-ap.test` |
| `d-fsfirst` | The trap: alice's token presented with `FS` also offered, by the `htcondor-iri` process on the AP. PASS means FS won (job owned by `htcondor-iri`) |
| `e` | htcondordb: a held keyed task appears in `jobs` with `IriTask` and `IdempotencyKey`, then in `history` once removed; `a`'s and `c`'s jobs are in `history` with their custom attributes |
| `f` | golang-htcondor's `webapi/idempotency` `Guard` (FULL) with the schedd for the queue and htcondordb for history: replay refused by the claim, by the queue after a restart, by history after the job left; bob's identical key and a new key are not refused |
