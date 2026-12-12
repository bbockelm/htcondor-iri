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

Container images, for `linux/amd64` and `linux/arm64`: the server, `ghcr.io/bbockelm/htcondor-iri` ([Containers and Kubernetes](docs/operating/container.md)), and a self-contained demo with HTCondor, `ghcr.io/bbockelm/htcondor-iri-demo`:

```sh
docker run -d --name iri-demo -p 127.0.0.1:8743:8743 -v iri-demo:/var/lib/htcondor-iri-demo ghcr.io/bbockelm/htcondor-iri-demo
docker logs -f iri-demo   # then open http://localhost:8743/
```

See [Installing](docs/operating/install.md) for the Debian package, the macOS tarballs, what each installs, and verifying a release's signatures, and [Demo mode](docs/using/demo.md#docker) for the demo image.

## Quickstart: co-located on an Access Point

The server runs on the AP, `ap.example.org`, started by its `condor_master`. You need:

- an AP installed as HTCondor's [Administrative Quick Start Guide](https://htcondor.readthedocs.io/en/latest/getting-htcondor/admin-quick-start.html) sets one up; the server signs its IDTOKENs with the signing key that installation leaves in `$(SEC_PASSWORD_DIRECTORY)/POOL`;
- [htcondordb](https://github.com/htcondor/htcondordb) on the AP in ScheddSync mode: install its RPM and uncomment the three lines in its `50-htcondordb.conf` ([htcondordb](docs/operating/htcondordb.md#install));
- a TLS certificate valid for `https://iri.example.org`: the AP's HTCondor host certificate (`AUTH_SSL_SERVER_CERTFILE`), or another named in `IRI_TLS_CERTIFICATE_FILE` and `IRI_TLS_KEY_FILE`;
- a CILogon client, registered at [cilogon.org/oauth2/register](https://cilogon.org/oauth2/register), whose tokens carry the audience `https://iri.example.org` ([Authentication](docs/operating/authentication.md#oidc-oidc)).

1. Write `/etc/condor/config.d/90-htcondor-iri.conf`. The package's `60-htcondor-iri.conf` sets the rest.

   ```
   DAEMON_LIST = $(DAEMON_LIST) IRI

   IRI_LISTEN = :443
   IRI_PUBLIC_URL = https://iri.example.org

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

2. Map each CILogon identity to a local account in `/etc/htcondor-iri/cilogon.map`, readable by `condor`:

   ```
   SCITOKENS "https://cilogon.org,http://cilogon.org/serverA/users/1234" alice
   ```

3. Check the configuration and start the server:

   ```sh
   sudo htcondor-iri config check
   sudo condor_reconfig
   sudo tail /var/log/condor/IriLog
   ```

4. Verify with curl:

   ```sh
   curl -s https://iri.example.org/api/v2/facility
   curl -s https://iri.example.org/api/v2/status/resources
   (umask 077; printf 'Authorization: Bearer %s\n' "$(cat ~/.iri-token)" > ~/.iri-auth)
   curl -s -H @$HOME/.iri-auth https://iri.example.org/api/v2/account/whoami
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
| `make test-integration` | Tier-1 integration tests against a personal HTCondor (below) |

To try the server, the web interface and IRI clients on your own machine, with HTCondor on `PATH`: `make build htcondordb && bin/htcondor-iri demo -seed` ([Demo mode](docs/using/demo.md)).

Tier-1 integration tests run under `go test` against a personal HTCondor: `condor_master` with a collector, negotiator, schedd, startd, htcondordb and the server, all as you, started once per test package. They need HTCondor's `sbin` and `bin` directories on `PATH` and an htcondordb binary (`IRI_TEST_HTCONDORDB`, else `htcondordb` on `PATH`, else `bin/htcondordb`), and Python 3:

```sh
export PATH=/path/to/htcondor/sbin:/path/to/htcondor/bin:$PATH
export IRI_TEST_HTCONDORDB=/path/to/htcondordb
make test-integration
```

The packages are listed in `test/tier1/packages`. Without HTCondor on `PATH`, `go test` skips them and says why; `IRI_REQUIRE_CONDOR=1` (which `make test-integration` sets) makes that a failure. `IRI_TEST_KEEP=1` keeps the environment's directory, and `IRI_TEST_LOG_DIR` receives its logs. `make test-integration-linux` (`test/tier1/run.sh`) runs them on Linux in the AP test image as an ordinary user, with htcondordb's release binary, as CI does.

Tests that need root, several OS users, Slurm or an HTCondor-CE run real HTCondor daemons in Docker:

- `test/env/ap/env.sh up`: an Access Point with htcondordb ([test/env/ap/README.md](test/env/ap/README.md)).
- `test/integration/tasks/run.sh`: the server co-located on that AP.
- `test/integration/clients/run.sh`: the unmodified IRI clients and the validator against it.
- `test/offhost/ap/run.sh`: the off-host topology with its SciTokens issuer; `test/offhost/ce/run.sh condor|slurm`, the same in front of an HTCondor-CE.
- `test/integration/ce/run.sh`: HTCondor-CE with Slurm and with an HTCondor pool.

[AGENTS.md](AGENTS.md) describes the repository for coding agents. The design is in [docs/design_notes/DESIGN.md](docs/design_notes/DESIGN.md).

## License

Apache License 2.0; see [LICENSE](LICENSE).
