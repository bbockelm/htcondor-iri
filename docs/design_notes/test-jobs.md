# Test jobs from the web interface

A logged-in user can submit a small job from the web interface to check that the facility runs their work, without a token or a command-line client. The job is an ordinary IRI job of that user, made through the same API operation a client calls.

## Requirements

- The job is submitted as the logged-in user and nobody else. An administrator submits only as themself.
- It passes every check a client's job passes: the operation's enablement, authentication, the per-account request limit, the request body limit, schema validation, the write limit, the compute backend's translation and policy, and the allocation check. A refusal reaches the user as the API's problem detail.
- The submit is protected against cross-site requests and limited per account.
- The job carries a mark that tells administrators it is a test job.
- Status and cancel go through the API too, so one user cannot see or cancel another's test job.

## How the web interface calls the API

Session cookies do not authenticate `/api/*`, and should not: the API takes bearer tokens only. Two ways were considered.

1. **Mint a token for the session's identity.** The server would sign a short-lived token and the API would accept it. That makes the server an issuer the API trusts, a second root of trust beside the configured providers, and the token is a credential that works over the network for its lifetime.
2. **Call the API handler in-process with a one-time credential.** The web interface builds the API request (`POST /api/v2/compute/job/{resource_id}`, `GET /api/v2/compute/status/...`, `DELETE /api/v2/compute/cancel/...`, `GET /api/v2/account/projects`) and passes it to the same `http.Handler` that serves `/api/*`. The request carries a random bearer token, and the request's context carries the same token and the session's principal. An authenticator placed first in the API's list accepts a token only when the context it arrives with carries that token. Context values cannot be set from the network, so the token authenticates nothing outside that one in-process call.

The web interface uses the second. The request runs the API's whole path, so every check a client meets applies, and the only identity it can carry is the session's, which came from the same provider and mapfile a bearer token from that issuer would.

## The routes

| Route | API operation |
|---|---|
| `GET /web/api/test-jobs/options` | `GET /api/v2/account/projects`, and the compute resources and presets |
| `POST /web/api/test-jobs` | `POST /api/v2/compute/job/{resource_id}` |
| `GET /web/api/test-jobs/{resource_id}/{job_id}` | `GET /api/v2/compute/status/{resource_id}/{job_id}` |
| `POST /web/api/test-jobs/{resource_id}/{job_id}/cancel` | `DELETE /api/v2/compute/cancel/{resource_id}/{job_id}` |

The two POSTs need the session's CSRF token in `X-CSRF-Token` and a same-origin `Origin` and `Sec-Fetch-Site`, as logout does. The API's answer (status and body, a problem detail included) is passed back as it is.

## Presets

The body names a preset, not a JobSpec; the server builds the JobSpec.

| Preset | Runs | Parameter |
|---|---|---|
| `hello` | `/bin/echo` with a greeting | none |
| `sleep` | `/bin/sleep N` | N, 1 to 600 seconds |
| `exit` | `/bin/sh -c 'exit N'` | N, 0 to 255 |
| `multinode` | `/bin/hostname` on 2 nodes | none; offered for an HTCondor-CE whose routes may pass multi-node jobs |

Each JobSpec is named `iri-test-<preset>` and asks for one core, 128 MiB, and a duration of the expected run time plus a minute, so the allocation check charges it like any job of that size. The user picks the project from their own `/account/projects`, or none.

## The mark

The in-process context also carries a test-job flag. Both compute backends read it and add `IriTestJob = true` to the job. Only the web interface sets the flag: a JobSpec cannot. The activity and admin pages show a "test" label on such jobs.

## Limits

- Per account, 5 test jobs at once and one more each minute after that (a token bucket); over it, 429 with `Retry-After`.
- The request limits of the API apply as well, as for any client.

## Not done

- A form for any executable and arguments. The presets cover checking that the facility works; a free form would repeat what clients already do.
- Test tasks (filesystem operations).
