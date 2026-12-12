# htcondor-iri

htcondor-iri serves the DOE Integrated Research Infrastructure (IRI) [Facility API v2](https://github.com/doe-iri/iri-facility-api-docs) in front of one HTCondor schedd: an Access Point, or an HTCondor-CE that routes jobs to a batch system. It is one Go binary. Jobs submitted through the API are ordinary HTCondor jobs owned by the caller's local account, filesystem operations run as short HTCondor jobs as that account, and job status is read from htcondordb. Tokens come from AmSC Keycard or any OIDC issuer, such as CILogon. Unmodified IRI clients work against it: the AmSC toolkit, the generated `amsc-iri-v2` client, and the IRI validator.

The [documentation](docs/README.md) covers using the API and operating a deployment.

## Install

Releases are on [GitHub Releases](https://github.com/bbockelm/htcondor-iri/releases).

RPM (EL9 or EL10, `x86_64` or `aarch64`):

```sh
VERSION=1.0.0 DIST=el9   # or el10
sudo dnf install https://github.com/bbockelm/htcondor-iri/releases/download/v$VERSION/htcondor-iri-$VERSION-1.$DIST.$(uname -m).rpm
```

Binary tarball (`amd64` or `arm64`):

```sh
VERSION=1.0.0 ARCH=amd64
curl -LO https://github.com/bbockelm/htcondor-iri/releases/download/v$VERSION/htcondor-iri_${VERSION}_linux_$ARCH.tar.gz
tar xzf htcondor-iri_${VERSION}_linux_$ARCH.tar.gz
sudo install -m 0755 htcondor-iri_${VERSION}_linux_$ARCH/htcondor-iri /usr/sbin/htcondor-iri
sudo useradd --system --home-dir /var/lib/htcondor-iri --no-create-home --shell /sbin/nologin htcondor-iri
```

See [Installing](docs/operating/install.md) for the Debian package and what each installs.

## Quickstart: co-located on an Access Point

The server runs on the AP, `ap.example.org`, started by its `condor_master`. You need:

- htcondordb running on the AP in ScheddSync mode;
- the AP's signing key in `$(SEC_PASSWORD_DIRECTORY)/POOL`, and `TRUST_DOMAIN` and `UID_DOMAIN` set;
- a TLS certificate for `https://iri.example.org` in `/etc/htcondor-iri/tls.crt` and `tls.key`;
- a CILogon client whose tokens carry the audience `https://iri.example.org`.

1. Write `/etc/condor/config.d/90-htcondor-iri.conf`:

   ```
   DAEMON_LIST = $(DAEMON_LIST) IRI
   DC_DAEMON_LIST = +IRI
   IRI = /usr/sbin/htcondor-iri
   IRI_ARGS = serve
   IRI_ADDRESS_FILE = $(LOG)/.iri_address
   IRI_LOG = $(LOG)/iri/IriLog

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

   SCHEDD_JOB_QUEUE_LOG_FLUSH_DELAY = 1
   HTCONDORDB_TABLE_IRI_INCIDENTS_OWNER = htcondor-iri@$(UID_DOMAIN)
   HTCONDORDB_TABLE_IRI_EVENTS_OWNER = htcondor-iri@$(UID_DOMAIN)
   HTCONDORDB_TABLE_IRI_ALLOCATIONS_OWNER = htcondor-iri@$(UID_DOMAIN)
   HTCONDORDB_TABLE_IRI_ALLOCATION_CHANGES_OWNER = htcondor-iri@$(UID_DOMAIN)
   HTCONDORDB_TABLE_IRI_USAGE_LEDGER_OWNER = htcondor-iri@$(UID_DOMAIN)
   HTCONDORDB_TABLE_IRI_USAGE_RUNNING_OWNER = htcondor-iri@$(UID_DOMAIN)
   ```

2. Map each CILogon identity to a local account in `/etc/htcondor-iri/cilogon.map`, readable by `htcondor-iri`:

   ```
   SCITOKENS "https://cilogon.org,http://cilogon.org/serverA/users/1234" alice
   ```

3. Check the configuration and start the server:

   ```sh
   sudo htcondor-iri config check
   sudo condor_reconfig
   sudo tail /var/log/condor/iri/IriLog
   ```

4. Verify with curl:

   ```sh
   curl -s https://iri.example.org/api/v2/facility
   curl -s https://iri.example.org/api/v2/status/resources
   curl -s -H "Authorization: Bearer $(cat ~/.iri-token)" https://iri.example.org/api/v2/account/whoami
   ```

5. Verify with a client, as alice, using the generated client (`pip install amsc-iri-v2`):

   ```python
   import os, amsc_iri_v2 as iri
   cfg = iri.Configuration(host="https://iri.example.org",
                           access_token=open(os.path.expanduser("~/.iri-token")).read().strip())
   with iri.ApiClient(cfg) as api:
       compute = iri.ComputeApi(api)
       pool = compute.get_compute_resources()[0]
       job = compute.launch_job(pool.id, iri.JobSpec.from_dict({
           "executable": "/bin/hostname", "directory": "/home/alice",
           "stdout_path": "hostname.out", "resources": {"exclusive_node_use": False}}))
       print(job.id, compute.get_job(pool.id, job.id).status.state)
   ```

   `condor_q alice` on the AP shows the job.

Next: [authentication](docs/operating/authentication.md) (AmSC Keycard), [accounts and projects](docs/operating/accounts.md), [off-host](docs/operating/offhost.md) and [HTCondor-CE](docs/operating/ce.md) deployments, and the [configuration reference](docs/operating/configuration.md).

## Developing

Go 1.26 or later. `make help` lists the targets:

| Target | |
|---|---|
| `make build` | `bin/htcondor-iri` |
| `make test` | Unit tests (`go test ./...`) |
| `make test-race` | Unit tests with the race detector |
| `make lint` | golangci-lint |
| `make generate` | Regenerate the server code from the pinned IRI spec (`spec/`) |
| `make conformance` | Run IRI's validator against `IRI_BASE_URL` (token in `IRI_API_TOKEN`) |
| `make packages` | RPM and deb with nfpm |
| `make demo` | `htcondor-iri demo`: a throwaway Access Point, the server and demo users ([Demo mode](docs/using/demo.md)); `make test-demo` tests it |

To try the server, the web interface and IRI clients on your own machine, with HTCondor on `PATH`: `make build htcondordb && bin/htcondor-iri demo -seed` ([Demo mode](docs/using/demo.md)).

Integration tests run real HTCondor daemons in Docker:

- `test/env/ap/env.sh up`: an Access Point with htcondordb ([test/env/ap/README.md](test/env/ap/README.md)).
- `test/integration/compute/run.sh`, `test/integration/tasks/run.sh`: the server co-located on that AP.
- `test/integration/clients/run.sh`: the unmodified IRI clients and the validator against it ([test/RESULTS.md](test/RESULTS.md)).
- `test/offhost/ap/run.sh`: the off-host topology with its SciTokens issuer; `test/offhost/ce/run.sh condor|slurm`, the same in front of an HTCondor-CE.
- `test/integration/ce/run.sh`: HTCondor-CE with Slurm and with an HTCondor pool.

[AGENTS.md](AGENTS.md) describes the repository for coding agents. The design is in [docs/design_notes/DESIGN.md](docs/design_notes/DESIGN.md).

## License

Apache License 2.0; see [LICENSE](LICENSE).
