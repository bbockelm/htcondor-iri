# Installing

htcondor-iri is one binary, `htcondor-iri`, for Linux on `x86_64` and `aarch64`. Releases are on the project's [GitHub Releases](https://github.com/bbockelm/htcondor-iri/releases) page as RPMs for EL9 and EL10, Debian packages, and tarballs, with their checksums in `SHA256SUMS`.

Install it on the host the server runs on: the AP or CE host for a [co-located](colocated.md) deployment, or the server's own host for an [off-host](offhost.md) one. Filesystem tasks run the binary on the schedd's host, so an off-host deployment needs it installed there too.

## RPM

```sh
VERSION=1.0.0   # the release to install
DIST=el9        # or el10
sudo dnf install \
    https://github.com/bbockelm/htcondor-iri/releases/download/v$VERSION/htcondor-iri-$VERSION-1.$DIST.$(uname -m).rpm
```

The Debian package is `htcondor-iri_${VERSION}-1_amd64.deb` (or `_arm64.deb`).

The package installs:

| Path | What |
|---|---|
| `/usr/sbin/htcondor-iri` | The binary. |
| `htcondor-iri` | The system account the off-host server runs as, home `/var/lib/htcondor-iri`. Co-located, the server runs as `condor`. |
| `/etc/condor/config.d/60-htcondor-iri.conf` | On an AP: `IRI`, `IRI_ARGS`, `DC_DAEMON_LIST` and `IRI_ADDRESS_FILE`, with the `DAEMON_LIST` line commented out, and the owners of htcondordb's `iri_incidents` and `iri_events` tables. |
| `/etc/condor-ce/config.d/60-htcondor-iri.conf` | The same for an HTCondor-CE. |
| `/etc/condor-ce/config.d/61-htcondor-iri-idtokens.conf` | Commented out: lets the CE's schedd and htcondordb accept the server's IDTOKENs. |
| `/etc/condor-ce/config.d/62-htcondor-iri-offhost.conf` | Commented out: what a CE adds for a server on a host of its own ([Off-host](offhost.md#on-the-ce)). |
| `/usr/lib/systemd/system/htcondor-iri.service` | Off-host: runs `htcondor-iri serve` as `htcondor-iri` with `CONDOR_CONFIG=/etc/htcondor-iri/condor_config`. |
| `/etc/htcondor-iri/condor_config` | Off-host: the server's HTCondor configuration. It sets `IRI_TOPOLOGY = REMOTE` and reads `/etc/htcondor-iri/config.d/`. |
| `/etc/htcondor-iri/passwords.d/` | Off-host: the host's signing keys (`SEC_PASSWORD_DIRECTORY`), empty until `htcondor-iri issuer init` or the server's first start creates `POOL`. |
| `/var/lib/htcondor-iri/` | `IRI_STATE_DIR`'s default off-host. |

Installing the package starts nothing. The configuration files are not replaced on upgrade.

## Tarball

```sh
VERSION=1.0.0
ARCH=amd64      # or arm64
curl -LO https://github.com/bbockelm/htcondor-iri/releases/download/v$VERSION/htcondor-iri_${VERSION}_linux_$ARCH.tar.gz
tar xzf htcondor-iri_${VERSION}_linux_$ARCH.tar.gz
sudo install -m 0755 htcondor-iri_${VERSION}_linux_$ARCH/htcondor-iri /usr/sbin/htcondor-iri
sudo useradd --system --home-dir /var/lib/htcondor-iri --no-create-home --shell /sbin/nologin htcondor-iri
```

Install the binary at `/usr/sbin/htcondor-iri`: task jobs run it from there (`IRI_TASK_EXECUTABLE`), and an HTCondor-CE admits only that path to its local universe.

The tarball holds the binary, `LICENSE`, `README.md` and `examples/`; it has no configuration files or systemd unit. The [off-host](offhost.md) instructions use the package's.

## Check

```sh
htcondor-iri version
htcondor-iri config check
```

`config check` reads the HTCondor configuration (`CONDOR_CONFIG`, or `-config FILE`), validates every `IRI_*` knob, and prints the facility, the resources and their ids. It exits non-zero and names each knob at fault when the configuration is refused, and prints warnings for what it accepts but doubts.

## Next

- [Co-located on an Access Point](colocated.md)
- [Off-host](offhost.md)
- [HTCondor-CE](ce.md)
