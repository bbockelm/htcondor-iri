# syntax=docker/dockerfile:1
# check=skip=InvalidDefaultArgInFrom
#
# ghcr.io/bbockelm/htcondor-iri-demo: `htcondor-iri demo` on HTCondor's
# mini image, for evaluation. Every key and password is made at the first
# start, in the state volume; the image holds none.
#
# Build arguments (packaging/images/build-args.sh prints them):
#   HTCONDOR_IMAGE      the htcondor/mini image test/env/ap/Dockerfile names
#   HTCONDORDB_VERSION  the htcondordb release whose tarball is installed
# The htcondor-iri binary is the release's: `make dist-bin` leaves it in
# dist/linux_<arch>/. Build with `make image-demo`.

ARG HTCONDOR_IMAGE

# --- htcondordb, from its GitHub release, checked against SHA256SUMS.txt ---
FROM --platform=$BUILDPLATFORM ${HTCONDOR_IMAGE} AS htcondordb
ARG TARGETOS
ARG TARGETARCH
ARG HTCONDORDB_VERSION
RUN set -eu; \
    test -n "${HTCONDORDB_VERSION}"; \
    name="htcondordb_${HTCONDORDB_VERSION}_${TARGETOS}_${TARGETARCH}"; \
    url="https://github.com/htcondor/htcondordb/releases/download/${HTCONDORDB_VERSION}"; \
    mkdir -p /tmp/h /out; cd /tmp/h; \
    curl -fsSL --retry 5 -o "${name}.tar.gz" "${url}/${name}.tar.gz"; \
    curl -fsSL --retry 5 -o SHA256SUMS.txt "${url}/SHA256SUMS.txt"; \
    test "$(grep -c "  ${name}.tar.gz\$" SHA256SUMS.txt)" = 1; \
    grep "  ${name}.tar.gz\$" SHA256SUMS.txt | sha256sum -c -; \
    tar -xzf "${name}.tar.gz"; \
    install -m 0755 "${name}/htcondordb" "${name}/htcondordb-cli" /out/

# --- the demo ---
FROM ${HTCONDOR_IMAGE}
ARG TARGETARCH
ARG VERSION=dev
ARG REVISION=unknown
ARG HTCONDOR_IMAGE
ARG HTCONDORDB_VERSION

LABEL org.opencontainers.image.title="htcondor-iri-demo" \
      org.opencontainers.image.description="htcondor-iri demo: a throwaway HTCondor Access Point with the IRI Facility API server, its web interface and demo users" \
      org.opencontainers.image.source="https://github.com/bbockelm/htcondor-iri" \
      org.opencontainers.image.url="https://github.com/bbockelm/htcondor-iri" \
      org.opencontainers.image.documentation="https://github.com/bbockelm/htcondor-iri/blob/main/docs/using/demo.md" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${REVISION}" \
      org.opencontainers.image.licenses="Apache-2.0" \
      org.opencontainers.image.base.name="docker.io/${HTCONDOR_IMAGE}" \
      org.htcondor-iri.htcondordb.version="${HTCONDORDB_VERSION}"

# The demo runs as an ordinary user; uid 1000 is the base image's restd.
RUN useradd -u 10001 -m -s /bin/bash iri-demo \
 && install -d -o iri-demo -g iri-demo -m 0700 /var/lib/htcondor-iri-demo

COPY --from=htcondordb /out/ /usr/bin/
COPY --chmod=0755 dist/linux_${TARGETARCH}/htcondor-iri /usr/sbin/htcondor-iri

USER 10001:10001
WORKDIR /home/iri-demo
VOLUME /var/lib/htcondor-iri-demo
EXPOSE 8743
# The front end listens on every address inside the container; only the
# port that `docker run -p` publishes reaches it from outside.
ENTRYPOINT ["/usr/sbin/htcondor-iri", "demo", "-dir", "/var/lib/htcondor-iri-demo", "-listen", "0.0.0.0"]
CMD ["-seed"]
