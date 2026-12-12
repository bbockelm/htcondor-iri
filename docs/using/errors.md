# Limits and errors

## Error bodies

An error answers with `Content-Type: application/problem+json` (RFC 9457):

```json
{
  "type": "https://iri.example.org/problems/unprocessable-entity",
  "title": "Unprocessable Entity",
  "status": 422,
  "detail": "attributes.queue_name: \"gpu\" is not a queue here (accepted: default)",
  "instance": "https://iri.example.org/api/v2/compute/job/6b0e…",
  "invalid_params": [{"name": "attributes.queue_name", "reason": "\"gpu\" is not a queue here (accepted: default)"}]
}
```

`invalid_params` names the field or parameter at fault when there is one.

## Status codes

| Status | Meaning |
|---|---|
| `400` | The request does not match the API's schema, or a malformed `Idempotency-Key` |
| `401` | No token, or a token the server refuses (see [Getting a token](tokens.md)) |
| `404` | No such resource, job or task, or one that belongs to another account |
| `405` | The path exists but not with this method; `Allow` lists the methods |
| `409` | An update of a job that is no longer queued, or a request with an `Idempotency-Key` still being processed (`Retry-After` says when to retry) |
| `422` | A value the deployment refuses: a path outside every filesystem root, an account that is not one of your projects, an unknown queue or custom attribute, a body over the size limit, or an `Idempotency-Key` reused with a different request |
| `501` | Something the deployment does not do: an operation (such as `chown`), or a JobSpec field it cannot honor (such as `launcher` or `node_count` above 1 on an Access Point). The detail names it |
| `429` | Too many requests from your account or address; `Retry-After` gives the seconds to wait |
| `503` | The schedd or htcondordb cannot be reached right now, or the server or the schedd is too busy; retry later, after `Retry-After` seconds when it is present |

The OpenAPI document at `/api/v2/openapi.json` leaves out the operations the deployment does not implement; calling one still answers `501`, not `404`.

## Request limits

- A JSON body may be at most 1 MiB (`IRI_MAX_REQUEST_BYTES`); an `upload` body at most the upload limit, 5 MiB by default.
- A request must arrive in full within 300 seconds, and its answer is written within 300 seconds of its headers.
- Filesystem operations have their own [size limits](filesystem.md#size-limits).
- An account may send 20 requests a second on average, in bursts of up to 200. Job submits, updates and cancels, filesystem operations and task deletes count also toward 5 a second, in bursts of up to 50. A request over a limit answers `429`.

The values above are the defaults; a facility may change them.

## Idempotency-Key

`POST /compute/job` (submit) and `PUT /compute/job/{job_id}` (update) accept an `Idempotency-Key` header, a client-generated UUID. Send a new key for each new request and the same key when retrying it:

| Retry | Answer |
|---|---|
| First use of the key | `200`, `Idempotency-Key-Reply: miss` |
| Same key, same body | `200` with the job the first request made, `Idempotency-Key-Reply: hit`; nothing new is submitted |
| Same key, different body | `422` |
| Same key while the first request is still running | `409` with `Retry-After` |
| The server cannot check finished jobs right now | `503`; nothing is submitted |

A key is yours alone: another account's identical key is a different key. A key is remembered for as long as its job is in the queue, and for one day after the job finishes (`IRI_IDEMPOTENCY_HISTORY_WINDOW`).
