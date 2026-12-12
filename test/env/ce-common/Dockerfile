# syntax=docker/dockerfile:1
#
# HTCondor-CE test images for htcondor-iri, modeled on htcondor-ce's
# tests/containers/entrypoint image. Targets:
#
#   ce-condor  a CE routing to an HTCondor pool in the same container
#   ce-slurm   a CE with a BLAHP Slurm route, slurmctld, slurmdbd, MariaDB;
#              the same image runs the Slurm compute nodes (IRI_ROLE=slurm-node)
#
# Build context: test/env/ce-common. `prepare.sh` puts the htcondordb snapshot
# in .cache/ first.

# --- htcondordb, from the snapshot prepare.sh took ------------------------------
# Runs on the build host and cross-compiles for the image's platform.
FROM --platform=$BUILDPLATFORM golang:1.27-alpine AS htcondordb
ARG TARGETOS TARGETARCH
RUN apk --no-cache add ca-certificates git
WORKDIR /src
ADD .cache/htcondordb.tar.gz /src/
ENV GOWORK=off CGO_ENABLED=0 GOFLAGS=-mod=mod
RUN --mount=type=cache,target=/root/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    GOOS=$TARGETOS GOARCH=$TARGETARCH go build -trimpath -ldflags "-s -w" -o /out/ ./cmd/htcondordb ./cmd/htcondordb-cli

# --- common CE base -------------------------------------------------------------
FROM almalinux:9 AS base
ARG CONDOR_SERIES=26.x
RUN dnf install -y -q epel-release \
 && dnf config-manager --set-enabled crb \
 && dnf install -y -q https://htcss-downloads.chtc.wisc.edu/repo/${CONDOR_SERIES}/htcondor-release-current.el9.noarch.rpm \
 && dnf install -y -q condor htcondor-ce supervisor openssl procps-ng jq \
 && dnf clean all && rm -rf /var/cache/dnf

# Test users. Fixed uids so every container that shares /home agrees.
RUN for u in alice:20001 bob:20002 iri:20010; do \
      n=${u%%:*}; id=${u##*:}; groupadd -g $id $n && useradd -m -u $id -g $id -s /bin/bash $n; \
    done

COPY --from=htcondordb /out/htcondordb /usr/sbin/htcondordb
COPY --from=htcondordb /out/htcondordb-cli /usr/bin/htcondordb-cli
COPY rootfs/ /
RUN chmod 0755 /usr/local/sbin/* \
 && mkdir -p /etc/supervisord.d/available /var/log/supervisor
CMD ["/usr/local/sbin/iri-ce-startup.sh"]

# --- CE routing to a local HTCondor pool ----------------------------------------
FROM base AS ce-condor
RUN dnf install -y -q htcondor-ce-condor && dnf clean all && rm -rf /var/cache/dnf
ENV IRI_ROLE=ce-condor

# --- CE routing to Slurm through BLAHP; also the Slurm compute node --------------
FROM base AS ce-slurm
RUN dnf install -y -q htcondor-ce-slurm slurm slurm-slurmd slurm-slurmctld slurm-slurmdbd \
        munge mariadb-server \
 && dnf clean all && rm -rf /var/cache/dnf \
 && /usr/sbin/create-munge-key -f \
 && mkdir -p /var/log/slurm /var/spool/slurmd /var/spool/slurmctld /run/munge \
 && chown munge:munge /run/munge
ENV IRI_ROLE=ce-slurm
