# Reference implementation (iri-facility-api-python) + demo adapter, both at
# the commits pinned in test/pins.env. Build through compose.yaml, which
# supplies the two sources as the named contexts "iri" and "demo".
FROM python:3.15-slim@sha256:0f67aa500f18586fe4e9bb124c4431661e28e5254fddab76027fc8b8fc751b8a

ENV PIP_DISABLE_PIP_VERSION_CHECK=1 PYTHONDONTWRITEBYTECODE=1
# The demo filesystem adapter shells out to file(1), which the full python:3.13
# image (the reference's own base) has and -slim lacks.
RUN apt-get update && apt-get install -y --no-install-recommends file && rm -rf /var/lib/apt/lists/*
COPY requirements.lock /tmp/requirements.lock
RUN pip install --no-cache-dir --require-hashes -r /tmp/requirements.lock

COPY --from=iri . /src/iri
COPY --from=demo . /src/demo
# Run from source, as the reference's own Dockerfile does.
ENV PYTHONPATH=/src/iri:/src/demo:/app

# Harness-only additions: the root /openapi.json alias (harness_app.py) and
# the local token issuer. Neither changes the reference's behavior.
COPY harness_app.py /app/harness_app.py
COPY issuer/issuer.py /issuer/issuer.py

# The demo filesystem sandbox is <cwd>/iri_sandbox.
WORKDIR /app
RUN useradd --create-home --uid 10001 iri && chown iri /app
USER iri
EXPOSE 8000
CMD ["uvicorn", "harness_app:APP", "--host", "0.0.0.0", "--port", "8000"]
