# Real-client results

## 2026-12-11 — AP, co-located under condor_master

Branch `integration` (main a0dabe9 merged), htcondor-iri at bbbd56a. Reproduce with
`test/integration/clients/run.sh` (KEEP=1 keeps the environment up).

**Deployment.** `test/env/ap` (HTCondor 25.0.15, htcondordb v0.36.1-8-g7ac7914, EL9
aarch64). `condor_master` starts `htcondor-iri serve` (`IRI` in `DAEMON_LIST`), as root,
logging to `IRI_LOG = $(LOG)/IriLog`. Knobs: `test/integration/clients/iri.conf`. Tokens:
AmSC-Keycard-shaped JWTs from `iri-test-issuer` (`amsc_project_context = interactive`,
mapped to alice), revocation through the issuer's DNSBL with `REVOCATION_FAIL_OPEN = false`
(a revoked token is refused with 401). `IRI_PUBLIC_URL` = the published loopback port the
clients use. One resolved incident is seeded so incident and event lookups have real ids.

**Supervision.** `kill -9` → restarted by the master after 10 s. `condor_reconfig` →
SIGHUP caught, same pid, still serving. `condor_off -daemon IRI` / `condor_on -daemon IRI`
stop and start it. `condor_restart -daemon IRI` does not work: the tool sends DC_OFF to
the daemon itself, which a non-DaemonCore daemon has no command socket for ("Can't find
address for local IRI").

**Pins** (`test/pins.env`, lock files): IRI docs/spec dd6be30; toolkit 6d37760
(amscrot-py 1.2.1, amsc-iri 1.2.0); amsc-iri-v2 1.0.0; examples aba2e20; validator from
the docs commit with schemathesis 4.35.3; reference ca51684 + demo adapter 6854dcf.

| Runner | Result | Numbers |
|---|---|---|
| toolkit (`tests/test_iri_integration.py`, unmodified) | PASSED | 2/2 passed; job COMPLETED, stdout `Hello AmSC` downloaded through `filesystem/download`; destroy → CANCELED; discovery 8 items |
| generated client (amsc-iri-v2, all ops) | PASSED | 48/48 operations called, 47 ok, `chown` 501 (declared unimplemented, `--allow-not-ok chown`); 17/17 tasks completed |
| examples (genesis_hackathon 01–10, unmodified) | PASSED | 10/10 scripts, 12/12 steps; both notebooks skipped (not parameterizable without edits) |
| validator (official schema) | PASSED | official: 48 executed, 0 failures, 1 skipped (`test_spec_compliance`, needs compliance mode; compliance checked separately: 47 present, `chown` missing = declared); 6937 requests, no 5xx except 43 excused `chown` 501s |
| schemathesis (MAX_EXAMPLES=10, free + seeded) | FAILED | 6275 requests, 48/48 operations exercised, no 500/502/503; 270 × 501: 116 `chown` (excused), 151 `launchJob` (`launcher`), 3 `updateJob` (`arguments`). ~340 jobs created, almost all task jobs (they leave after `IRI_TASK_LINGER`) |
| differential vs reference | PASSED | toolkit 15/15 groups, generated 64/65, examples 13/13; every difference triaged in `differential/differences.md`: 294 intentional, 4 upstream, 10 ours (all one gap, below) |

The reference baseline (`.cache/harness/baseline-reference`, same pins) has its own failures:
generated (the demo adapter's chown task fails) and examples (the demo sandbox refuses
`/tmp` for `05_view_file`; the cancel step raced the job's completion).

### Filesystems for the toolkit's default profile

The toolkit's default profile (any profile name it does not know) submits with directory
`/tmp`, a relative `stdout_path`, and downloads `/tmp/iri_test_stdout.log` from the storage
resource whose **name** contains `home`, else the first one not `down`. With
`IRI_FILESYSTEMS = home tmp` it picks `home` (root `/home`), and the download task is refused
as outside the root (checked: 2/2 pytest pass, stdout not retrieved, runner FAILED).

What works without weakening confinement: list the `/tmp` filesystem first and give no
resource a name containing `home`:

    IRI_FILESYSTEMS = scratch users
    IRI_FILESYSTEM_scratch_ROOT = /tmp       (logical name scratch)
    IRI_FILESYSTEM_users_ROOT   = /home      (logical name home, so the home tier is kept)

Each root is still confined by `os.Root`, and every task runs as the user, so `/tmp`'s
sticky bit and file modes decide what alice can read. The only cost is that the home
filesystem's resource name is `users`, chosen to steer one client's heuristic. A deployment
that wants a resource called `home` and a separate `/tmp` cannot satisfy the default
profile; the toolkit's own facility profiles name their directories explicitly.

### Failures found and their classification

| Failure | Class | Status |
|---|---|---|
| Server log lost under condor_master (stdio on /dev/null) | ours | fixed: `IRI_LOG` |
| generated `getCapabilities` parse error: amsc-iri-v2's Capability requires `_links`. It also stopped the toolkit's discovery before projects, allocations and incidents (toolkit groups went 11 → 15) | ours | fixed: HAL `_links` on capabilities |
| validator ST202 ×6: integer ≥ 2^63 (schema has no bound) or a malformed multipart part, on resource `0`, answered 400 instead of 404 | ours | fixed: unknown resource is 404 before the body is decoded |
| examples: a job read 160 ms after submit was `held` ("submitted on hold at user's request"): IriPending is cleared before the release | ours | fixed: on the submit hold with IriPending false, `queued` within PendingGrace |
| gates counted the declared-unimplemented `chown`'s 501s as failures | harness | fixed: excused when every response was 501 |
| schemathesis: 2930 × 502 after ~3600 requests: a new TCP connection per request exhausted Docker Desktop's port forwarding | env / harness | fixed: record proxy keeps upstream connections alive |
| generated `getIncident`, `getEventByIncident` 404: no incident existed | env | seeded one resolved incident |
| schemathesis 501 for `launcher` and for updating `arguments` | gate vs design | open: the [design](../docs/design_notes/DESIGN.md) prescribes 501 for unsupported fields, the gate allows no 5xx. Decide which yields |
| `chown` 501 | intentional | a task runs as the user, who cannot chown |
| resources lack `iri:has-capability` (differential `ours`) | ours | fixed: the compute resource links the compute capability (`capability_uris`, `iri:has-capability`); filesystem resources have no storage capability to link |
| notebooks skipped | client | BASE_URL is a literal and they call `input()` |
| `cancelJob` 204 labeled application/json; symlink `link_target` null | reference | upstream |

### Not verified here / gaps

- The server runs as root under the master; the design says it drops to `htcondor-iri` after
  reading the signing keys. Not implemented.
- `attributes.account` is not checked against the caller's projects (the design says it must be);
  the runs used `interactive`, alice's own project.
- Real AmSC tokens, CE mode, off-host topology, latest (unpinned) clients.
