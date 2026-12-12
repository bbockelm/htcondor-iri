# syntax=docker/dockerfile:1
#
# The `ap` test environment for backend integration tests: an HTCondor Access Point
# with central manager, schedd and startd in one container, htcondordb in
# ScheddSync mode under the same condor_master, and a slot for htcondor-iri.
# The same image, run with CONDOR_CONFIG=/etc/condor-remote/condor_config and
# no daemons, is the `ap-remote` off-host client.
#
# Build through env.sh, which first writes .build/htcondordb/.

# --- htcondordb -----------------------------------------------------------------
# .build/htcondordb/version alone: the release RPM of that version for the
# image's architecture (it also carries the package's 50-htcondordb.conf),
# from github.com/htcondor/htcondordb, checked against the release's
# SHA256SUMS.txt. With .build/htcondordb/source.tar.gz (env.sh with
# HTCONDORDB_REF): built from that source the way htcondordb's own
# Dockerfile.release builds: Go 1.27 (the SIMD engine's arm64 half needs it),
# pure Go, sibling modules resolved from GitHub. Runs on the build host.
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS htcondordb
ARG TARGETOS TARGETARCH
RUN apk --no-cache add ca-certificates curl git libarchive-tools
COPY .build/htcondordb/ /in/
ENV GOWORK=off \
    CGO_ENABLED=0 \
    GOFLAGS=-mod=mod \
    GOPRIVATE=github.com/bbockelm,github.com/PelicanPlatform \
    GOEXPERIMENT=simd
RUN --mount=type=cache,id=iri-ap-gomod,target=/go/pkg/mod \
    --mount=type=cache,id=iri-ap-gobuild,target=/root/.cache/go-build <<'EOF'
set -eu
version=$(cat /in/version)
mkdir -p /out
if [ -f /in/source.tar.gz ]; then
    mkdir /src
    tar -xzf /in/source.tar.gz -C /src
    cd /src
    GOOS=$TARGETOS GOARCH=$TARGETARCH \
        go build -trimpath -ldflags "-s -w -X main.version=$version" -o /out/ ./cmd/htcondordb ./cmd/htcondordb-cli
    cp packaging/htcondordb.conf /out/50-htcondordb.conf
    exit 0
fi
case $TARGETARCH in
amd64) arch=x86_64 ;;
arm64) arch=aarch64 ;;
*) echo "htcondordb: no RPM for $TARGETARCH" >&2; exit 1 ;;
esac
base=https://github.com/htcondor/htcondordb/releases/download/$version
mkdir /rpm
cd /rpm
curl -fsSL --retry 5 -O "$base/SHA256SUMS.txt"
rpm=$(awk -v p="htcondordb-${version#v}-" -v s=".$arch.rpm" \
    'index($2, p) == 1 && substr($2, length($2) - length(s) + 1) == s {print $2}' SHA256SUMS.txt)
if [ -z "$rpm" ] || [ "$(echo "$rpm" | wc -l)" -ne 1 ]; then
    echo "htcondordb $version: no single $arch RPM in SHA256SUMS.txt" >&2
    exit 1
fi
curl -fsSL --retry 5 -O "$base/$rpm"
grep "  $rpm\$" SHA256SUMS.txt | sha256sum -c -
bsdtar -xf "$rpm"
mv usr/sbin/htcondordb usr/bin/htcondordb-cli /out/
mv etc/condor/config.d/50-htcondordb.conf /out/50-htcondordb.conf
EOF

# --- the AP --------------------------------------------------------------------
# Named here, not through a build argument, so Dependabot can update it.
FROM htcondor/mini:26.1.0-el9

# Test users. Fixed uids, so assertions and the remote container agree.
# htcondor-iri is the service account the co-located server runs as.
RUN useradd -u 2001 -m alice \
 && useradd -u 2002 -m bob \
 && useradd -r -m -d /var/lib/htcondor-iri -s /sbin/nologin htcondor-iri \
 && chmod 0755 /home/alice /home/bob

# No REST daemon: cut mini's condor_restd program (the last section) out of
# supervisord's configuration, and fail the build if anything else changed.
RUN sed -i '/^\[program:condor_restd\]/,$d' /etc/supervisord.conf \
 && ! grep -q restd /etc/supervisord.conf \
 && grep -q '^\[program:condor_master\]' /etc/supervisord.conf

COPY --from=htcondordb /out/htcondordb /out/htcondordb-cli /usr/sbin/
COPY --from=htcondordb /out/50-htcondordb.conf /etc/condor/config.d/50-htcondordb.conf
RUN ln -s /usr/sbin/htcondordb-cli /usr/bin/htcondordb-cli

COPY config/50-iri-ap.conf config/51-htcondordb.conf config/60-htcondor-iri.conf /etc/condor/config.d/
COPY config/remote_config /etc/condor-remote/condor_config
RUN mkdir -p /var/lib/condor-remote/log /var/lib/condor-remote/run \
             /var/lib/condor-remote/spool /var/lib/condor-remote/execute \
             /opt/htcondor-iri /opt/firsttests \
 && ln -s /opt/htcondor-iri/htcondor-iri /usr/sbin/htcondor-iri \
 && ln -s /opt/htcondor-iri/etc /etc/htcondor-iri

COPY pre-exec.sh /root/config/pre-exec.sh
COPY fsop-test.sh /usr/libexec/iri-firsttest/fsop-test.sh

LABEL org.htcondor-iri.env="ap"
