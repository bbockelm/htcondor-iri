# htcondor-iri for coding agents

An IRI Facility API v2 server in Go in front of one HTCondor schedd (an Access Point or an HTCondor-CE). Read [docs/design_notes/DESIGN.md](docs/design_notes/DESIGN.md) for the architecture and [docs/README.md](docs/README.md) for behavior as users and operators see it.

## Layout

| Path | What |
|---|---|
| `cmd/htcondor-iri` | The one binary: `serve`, `config check`, `incident`, `event`, `mode`, `resource`, `issuer`, `fsop`, `demo` |
| `cmd/iri-test-issuer` | A local token issuer and revocation DNS zone for tests |
| `iri` | The `http.Handler`: routing, auth, validation, errors, the served OpenAPI overlay. No mode logic; backends come in as interfaces |
| `api` | Code generated from the pinned spec (`api.gen.go`, committed) |
| `spec` | The pinned IRI v2 OpenAPI document, embedded |
| `backend/apcompute`, `backend/cecompute`, `backend/jobspec` | Jobs on an AP and on a CE; JobSpec translation and job state |
| `backend/tasks`, `fsop` | Filesystem tasks as local-universe jobs; the operations themselves, run inside a task job on `os.Root` |
| `backend/status`, `store` | Status, incidents, events, the service mode and status overrides (htcondordb tables) |
| `internal/admin` | The admin operations (mode, incidents, events, status overrides) the API, CLI and web interface share; `Operations` is the registry `TestAdminSymmetry` checks every surface against |
| `account/*` | Account sources: `htcondor`, `slurm`, `none`, and the project map |
| `auth/*`, `principal` | Bearer-token authenticators (`amsc_keycard`, `oidc`) and the caller's identity |
| `condor` | The schedd and htcondordb connection, acting as a user (IDTOKENs or SciTokens) |
| `issuer`, `store/keystore` | The off-host SciTokens issuer and its sealed keystore |
| `grant` | Off-host with `IRI_USER_CREDENTIALS = htcondor-api`: users' htcondor-api login grants, sealed in `iri_identity_links`, and the IDTOKENs they refresh |
| `internal/config` | Every `IRI_*` knob, read from HTCondor configuration |
| `internal/demo`, `internal/demo/idp` | `htcondor-iri demo`: a personal AP under `condor_master`, the server, and the demo's own OIDC provider ([Demo mode](docs/using/demo.md)) |
| `internal/condortest` | The tier-1 test harness: the demo's environment once per test package |
| `internal/metrics`, `internal/opname` | Prometheus metrics (`/metrics`), their counters kept in htcondordb (`iri_metrics`), the dashboards' hour counts; the operation name each handler gives a request |
| `internal/privdrop`, `internal/reload` | Giving up root; files reread when they change |
| `docs` | Markdown documentation and the `docs` package that embeds it |
| `test` | Docker environments, integration tests, client and contract runners |

## Make targets

`make build`, `make test`, `make test-race`, `make test-integration`, `make lint` (golangci-lint, zero issues), `make fmt`, `make vet`, `make generate`, `make conformance`, `make packages`. `make test lint` must pass before a change is done.

## Tests

- Unit: `make test`. Each package's tests run without HTCondor.
- Contract and clients: `test/run_all.sh BASE_URL TOKEN OUT_DIR` runs the AmSC toolkit's own integration test, the generated `amsc-iri-v2` client over all 48 operations, the example scripts, IRI's validator and schemathesis against a running server. Each runner gates on its own counts. `test/differential/` compares against the reference implementation.
- Tier-1 integration: `make test-integration` runs the packages in `test/tier1/packages` with `go test` against a personal HTCondor started by `internal/condortest` (the `htcondor-iri demo` environment: every daemon and the server run as you; demo users map to HTCondor Owners of the same name). Needs HTCondor's `sbin` and `bin` on `PATH`, htcondordb (`IRI_TEST_HTCONDORDB` or `PATH`) and Python 3; without them the tests skip, and `IRI_REQUIRE_CONDOR=1` makes that a failure. `make test-integration-linux` runs them on Linux in Docker as CI does (the `tier1` job of `ci.yml`). Prefer tier 1 for a new test that needs only API behaviour, Owner and authorization.
  - A tier-1 package: `TestMain` calls `os.Exit(condortest.Run(m, condortest.Options{...}))` (`Config` for extra knobs, `Setup` to start helpers such as token issuers before the daemons, `Require` for extra programs); each test calls `condortest.Get(t)`, then uses `env.Client(user)` (API calls with the demo provider's tokens), `env.ClientWithToken`, `env.JobAttrs`/`QueueAds`/`MirrorAds` (the schedd and htcondordb as the service account), `Client.WaitJob`/`WaitTask` and `condortest.Poll` (deadlines, no sleeps), and `condortest.NewChecks(t)` to count checks. Add the package to `test/tier1/packages`.
- Docker integration, for what needs root, several OS users, Slurm or a CE: `test/env/ap/env.sh up` brings up an AP with htcondordb; `test/integration/{tasks,clients,ce}/run.sh` and `test/offhost/{ap,ce}/run.sh` run the server against real daemons (`KEEP=1` keeps the environment). Give compose projects and containers your own names (`COMPOSE_PROJECT_NAME`) and tear down what you start. Results land under `.cache/`.

## Generated code

The spec is pinned to one commit of `doe-iri/iri-facility-api-docs`, in the `Makefile`, `spec/README.md` and `spec/spec.go`. `make generate` runs the `oapi-codegen` tool from `go.mod` over `spec/all_spec_v2.yaml` into `api/api.gen.go`. Moving the pin is its own change: update all three, regenerate, and rerun the client runners.

## Conventions

- Real clients are the acceptance test. A unit test passing does not show that the toolkit, the generated client or the validator works; run them.
- Tests prove they ran: assert the number of cases, requests or checks. An all-skipped suite or a missing count is a failure.
- No sleep-based waits in tests. Poll with a deadline, use channels, or `testing/synctest`.
- Keep the daemons' shipped authentication defaults in test environments (`FS` first). A test that removes `FS` to pass covers a configuration nobody runs.
- When acting for a user, never offer `FS` authentication: the schedd would authenticate the server's own OS account instead of the user.
- The server never opens user files itself; every user-file operation runs in a task job as the user.
- Code comments state facts. They do not cite the design document or its section numbers.
- Never log or print tokens or key material.

## Documentation

User and operator documentation is Markdown under `docs/using/` and `docs/operating/`, indexed by `docs/README.md`, and embedded by the `docs` package for the web UI. `go test ./docs` checks every page: one level-1 title, no front matter, links and anchors that resolve, every page linked from the index, every `IRI_*` knob the server reads documented in `docs/operating/configuration.md` (and nothing it does not read).

Examples use the canonical values in `docs.Vocabulary`, which the web UI replaces with the deployment's own: `https://iri.example.org/issuer`, `https://iri.example.org`, `ap.example.org`, `Example Facility`. Other example hosts must not start with `iri`, `ap` or `ce` under `example.org` or `example.com`. Write the facts and stop: no rationale padding, no history. Examples must work with the package's shipped configuration plus what the page tells the reader to add.
