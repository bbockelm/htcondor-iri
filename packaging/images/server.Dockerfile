# syntax=docker/dockerfile:1
#
# ghcr.io/bbockelm/htcondor-iri: the server alone, for the off-host
# topology, on a distroless base with no shell. The binary is the release's
# static one, with the web interface embedded: `make dist-bin` leaves it in
# dist/linux_<arch>/. Build with `make image-server`, or:
#
#   docker buildx build -f packaging/images/server.Dockerfile --platform linux/amd64,linux/arm64 .

FROM gcr.io/distroless/static-debian13:nonroot@sha256:8ce6dd87e9823c5b48dcfb2c8604714ccb351ce59607327bcc4957448da279b5

ARG TARGETARCH
ARG VERSION=dev
ARG REVISION=unknown

LABEL org.opencontainers.image.title="htcondor-iri" \
      org.opencontainers.image.description="DOE IRI Facility API server for an HTCondor schedd" \
      org.opencontainers.image.source="https://github.com/bbockelm/htcondor-iri" \
      org.opencontainers.image.url="https://github.com/bbockelm/htcondor-iri" \
      org.opencontainers.image.documentation="https://github.com/bbockelm/htcondor-iri/blob/main/docs/operating/container.md" \
      org.opencontainers.image.version="${VERSION}" \
      org.opencontainers.image.revision="${REVISION}" \
      org.opencontainers.image.licenses="Apache-2.0"

# The mount point for the IRI_* settings, owned by root. Made first: COPY
# --chmod gives the directories it creates the file's mode.
WORKDIR /etc/htcondor-iri/config.d
COPY --chmod=0755 dist/linux_${TARGETARCH}/htcondor-iri /usr/sbin/htcondor-iri
COPY --chmod=0644 packaging/images/server/condor_config /etc/htcondor-iri/condor_config

ENV CONDOR_CONFIG=/etc/htcondor-iri/condor_config
# distroless's nonroot user. WORKDIR creates the state volume's directory
# owned by it.
USER 65532:65532
WORKDIR /var/lib/htcondor-iri
VOLUME /var/lib/htcondor-iri
EXPOSE 8443
ENTRYPOINT ["/usr/sbin/htcondor-iri"]
CMD ["serve"]
