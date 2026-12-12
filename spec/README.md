# Pinned IRI Facility API specification

`all_spec_v2.yaml` is the IRI Facility API v2.0.0 OpenAPI document, copied
unmodified from
[`doe-iri/iri-facility-api-docs`](https://github.com/doe-iri/iri-facility-api-docs)
at commit `dd6be3096c3125c06ea7b41bd81bebc16859a0ed` (2026-12-02), path
`specification-v2/openapi/all_spec_v2.yaml`.

Moving the pin is a deliberate change: replace the file, update the commit
here, in `spec.go` and in the `Makefile`, and run `make generate`.

## Code generation

The document is OpenAPI 3.1.0 (nullable fields are written
`anyOf: [X, {type: 'null'}]`). oapi-codegen v2.9.0 reads 3.1 directly,
including those null branches, so no 3.1 to 3.0 downgrade step is needed.

- `api/oapi-codegen.yaml` configures the generator: models, the standard
  library `net/http` server and the strict server interface, with JSON
  `number` mapped to `float64`.
- `api/generate.go` holds the `//go:generate` line; `make generate` (or
  `go generate ./...`) rewrites `api/api.gen.go`. The generated file is
  committed.
- oapi-codegen is a `tool` dependency in `go.mod`, so `go tool oapi-codegen`
  runs the pinned version without a separate install.

## Serving

Package `spec` embeds this file. The server publishes it at
`/openapi.json` and `/api/v2/openapi.json` with a deployment overlay
applied at runtime (package `iri`): the deployment's `servers`, its bearer
`securitySchemes`, and removal of the operations the deployment does not
implement together with their `x-iri-relation` bindings.
