# Installing

htcondor-iri is one binary, `htcondor-iri`, for Linux on `x86_64` and `aarch64`. Releases are on the project's [GitHub Releases](https://github.com/bbockelm/htcondor-iri/releases) page as an RPM and as a tarball.

Install it on the host the server runs on: the AP or CE host for a [co-located](colocated.md) deployment, or the server's own host for an [off-host](offhost.md) one. Filesystem tasks run the binary on the schedd's host, so an off-host deployment needs it installed there too.

## RPM

```sh
VERSION=1.0.0   # the release to install
ARCH=$(uname -m)
sudo dnf install \
    https://github.com/bbockelm/htcondor-iri/releases/download/v$VERSION/htcondor-iri-$VERSION-1.$ARCH.rpm
```

The package installs:

- the binary, `/usr/sbin/htcondor-iri`;
- the `htcondor-iri` system account the server runs as;
- disabled HTCondor and HTCondor-CE configuration that start the server under `condor_master`, and a disabled drop-in that lets an HTCondor-CE accept the server's IDTOKENs;
- a systemd unit, `htcondor-iri.service`, for off-host deployments.

## Tarball

```sh
VERSION=1.0.0
ARCH=amd64      # or arm64
curl -LO https://github.com/bbockelm/htcondor-iri/releases/download/v$VERSION/htcondor-iri_${VERSION}_linux_$ARCH.tar.gz
tar xzf htcondor-iri_${VERSION}_linux_$ARCH.tar.gz
sudo install -m 0755 htcondor-iri /usr/sbin/htcondor-iri
sudo useradd --system --no-create-home --shell /sbin/nologin htcondor-iri
```

Install the binary at `/usr/sbin/htcondor-iri`: task jobs run it from there (`IRI_TASK_EXECUTABLE`), and an HTCondor-CE admits only that path to its local universe.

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
