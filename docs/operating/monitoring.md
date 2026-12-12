# Monitoring

The server serves its metrics at `/metrics` in the Prometheus exposition format, keeps its counters in htcondordb so they continue across restarts, and shows the main numbers on the web interface's home and admin pages.

## Reaching /metrics

There are two ways to read `/metrics`; use either or both.

- **A listener of its own.** `IRI_METRICS_LISTEN` names an address where `/metrics` is served over plain HTTP, with no authentication, to anyone who reaches it. It must be a loopback address (`127.0.0.1`, `[::1]`, `localhost`), for a Prometheus or agent on the same host. Another address, a private one only the monitoring network reaches or all addresses, needs `IRI_METRICS_LISTEN_ALLOW_REMOTE = true`. It answers at most 4 scrapes at once, and `503` beyond.
- **The API's listener.** `/metrics` on `IRI_LISTEN` answers only a request with a bearer token: the token in `IRI_METRICS_TOKEN_FILE`, or an API token of an account in `IRI_ADMINS` ([Admin actions](admin-actions.md)). Anything else is answered `401`; an API token of another account, or one signed by a temporary test key, `403`. These requests count toward the [rate limits](configuration.md#rate-limits) as the API's do: a refused token spends its address's allowance of refused credentials.

Use the separate listener when Prometheus runs on the server's host, or on a private network with `IRI_METRICS_LISTEN_ALLOW_REMOTE`. Use the token file when Prometheus scrapes across a network the server does not control: the request then goes over the API's TLS.

A Prometheus on the same host, with `IRI_METRICS_LISTEN = 127.0.0.1:9464`:

```yaml
scrape_configs:
  - job_name: htcondor-iri
    static_configs:
      - targets: ["127.0.0.1:9464"]
```

Across the network, with the token file:

```
IRI_METRICS_TOKEN_FILE = /etc/htcondor-iri/metrics-token
```

```
openssl rand -hex 32 | sudo tee /etc/htcondor-iri/metrics-token
sudo chmod 0600 /etc/htcondor-iri/metrics-token
```

and on the Prometheus host, with the same token in `/etc/prometheus/htcondor-iri-token` and the host and port of `https://iri.example.org` in place of `server.example.org:443`:

```yaml
scrape_configs:
  - job_name: htcondor-iri
    scheme: https
    authorization:
      credentials_file: /etc/prometheus/htcondor-iri-token
    static_configs:
      - targets: ["server.example.org:443"]
```

The token file is read once at start, as root; it must hold at least 16 characters. Changes to the `IRI_METRICS_*` knobs take effect at restart.

## Metrics

Every metric the server defines starts with `iri_`. The Go runtime's (`go_*`) and the process's (`process_*`) are served too.

| Metric | Type | Labels | Meaning |
|---|---|---|---|
| `iri_build_info` | gauge | `version`, `goversion`, `backend`, `topology` | Always 1. |
| `iri_http_requests_total` | counter | `operation`, `code` | Requests answered. `operation` is the API's `operationId` (`launchJob`, `getJobs`, ...), `web <path>` for a web interface route, `web_page` for its pages and files, `openapi`, `metrics`, `throttled` for a request a rate limit refused before it was routed, `unrouted` otherwise. `code` is the HTTP status. |
| `iri_http_request_duration_seconds` | histogram | `operation` | Time to answer. Live-update streams are counted, not timed. |
| `iri_auth_total` | counter | `provider`, `outcome`, `reason` | Bearer tokens checked. `outcome` is `accepted` or `refused`; `provider` is the `IRI_AUTH_PROVIDERS` entry, `web_session` for the web interface's session tokens, `none` when no provider took the token. A refusal's `reason` is the one the audit journal records (`missing_token`, `expired`, `unknown_issuer`, ...). |
| `iri_web_logins_total` | counter | `outcome` | Browser logins: `ok`, or the error the home page shows (`expired`, `denied`, `unmapped`, `failed`, `unavailable`). |
| `iri_tokens_minted_total` | counter | `kind`, `outcome` | Tokens minted: `web_session` for the pages, `idtoken` (co-located) or `scitoken` (off-host) for the tokens the server presents to the schedd for a user. A token reused from the server's cache is not counted again. |
| `iri_jobs_total` | counter | `resource`, `action`, `outcome` | Job `submit`, `update` and `cancel` requests on each compute resource. `outcome`: `ok`, `replay` (an `Idempotency-Key` answered with the job it made), `refused` (a 4xx), `busy` (the schedd's limit was full), `error`. |
| `iri_jobs_finished_total` | counter | `resource`, `outcome` | API jobs that left the queue: `completed` (exit code 0), `failed`, `canceled`. |
| `iri_jobs_core_seconds_total` | counter | `resource` | Wall time times cores of those jobs. |
| `iri_tasks_total` | counter | `operation`, `outcome` | Filesystem task submissions, by operation (`ls`, `upload`, ...). |
| `iri_tasks_finished_total` | counter | `operation`, `outcome` | Filesystem tasks that left the queue. |
| `iri_ratelimit_refused_total` | counter | `reason` | Requests the [rate limits](configuration.md#rate-limits) refused, by limit. |
| `iri_ratelimit_in_flight` | gauge | | Requests in progress. |
| `iri_ratelimit_clients`, `iri_ratelimit_evictions_total` | gauge, counter | | Clients the per-client limits track, and those forgotten to stay within `IRI_RATE_LIMIT_CLIENTS`. |
| `iri_outgoing_calls_total`, `iri_outgoing_waited_total`, `iri_outgoing_busy_total`, `iri_outgoing_canceled_total`, `iri_outgoing_wait_seconds_total`, `iri_outgoing_in_flight` | counters, gauge | `target` | Calls to the `schedd` and `htcondordb` through their limits: let through, of those the ones that waited, refused after waiting as long as allowed, given up while waiting, the time spent waiting, and in progress. |
| `iri_backend_up`, `iri_backend_probe_seconds`, `iri_backend_probe_timestamp_seconds` | gauges | `backend` | The last probe of the `schedd` and of `htcondordb`, made every minute: whether it answered, how long it took, and when. |
| `iri_allocation_reconcile_passes_total` | counter | `outcome` | Passes of the [allocation reconciler](allocations.md), `ok` or `error`. |
| `iri_allocation_jobs_charged_total`, `iri_allocation_history_records_total` | counters | | Jobs it charged to the usage ledger, and history records it read. |
| `iri_allocation_reconcile_duration_seconds`, `iri_allocation_reconcile_lag_seconds`, `iri_allocation_reconcile_last_success_timestamp_seconds` | gauges | | The last pass's duration; how far behind the history it is (0 when its last pass read to the end); when the last good pass ended. |
| `iri_web_sessions`, `iri_web_event_streams` | gauges | | Web logins in effect, and live-update streams being served. |
| `iri_metrics_persist_total`, `iri_metrics_persist_last_success_timestamp_seconds` | counter, gauge | `outcome` | Writes of the counters to htcondordb. |

No label holds a user name, a job id or any other value a client chooses. A `resource` is one of the configured compute and filesystem resources, and a task's `operation` one of the filesystem operations; any other value is `other`. A request's `operation`, `provider` and `reason` take at most 200, 32 and 32 distinct values, beyond which the value is `other`.

`iri_jobs_finished_total`, `iri_jobs_core_seconds_total` and `iri_tasks_finished_total` are read from htcondordb's history: every server instance in front of the same schedd counts the same jobs. Aggregate them across instances with `max`, not `sum`. The other counters count each instance's own requests; `sum` them.

The history counts the jobs that carry the attributes the server sets on every job it submits (`IriJob`, `IriJobSpec`, `IriRequestHash`) and the tasks that carry `IriTask` and `IriTaskNonce`. These are job attributes like any other: a job a user submits with them, outside the API, is counted too.

The daemon ad's counters (`IriRequests`, `IriServerErrors`, `IriAuthRefused`, `IriRequestsThrottled`, `IriSchedd*`, `IriHTCondorDB*`) are the same values `/metrics` serves.

## Persistence

Every `IRI_METRICS_PERSIST_INTERVAL` seconds, and when the server stops, it writes its counters to the htcondordb table `iri_metrics`; at start it reads them back. The package's `60-htcondor-iri.conf` gives the table to the server's identity (`HTCONDORDB_TABLE_IRI_METRICS_OWNER`), as for the other [iri_* tables](htcondordb.md#settings-on-the-schedds-host).

Each server instance keeps its own rows, under `IRI_METRICS_INSTANCE`: by default the host's name and the port of `IRI_LISTEN`. Servers sharing one htcondordb never add their totals together. Two processes running at once must have different names; in a Kubernetes Deployment, whose pod names change on every restart, set it per replica (a StatefulSet's pod name) to keep the totals across restarts.

How a counter continues after a restart:

Each write holds two sets of totals: the lifetime totals, every process's counts added up, and the values `/metrics` serves at that moment.

- **After a clean stop** (`condor_off`, `SIGTERM`) the last write holds exactly what `/metrics` last served. `/metrics` continues from those values: Prometheus sees no reset.
- **After a crash** the last write can be up to one interval behind what was served. A counter that goes down reads to Prometheus as a reset whose increase is the whole value, so `/metrics` starts from zero instead, an ordinary reset. The lifetime totals still continue: the next write adds this process's counts to them.
- **When htcondordb cannot be read at start** (within 5 seconds), `/metrics` starts from zero and the server reads the stored totals later; it writes nothing until it has read them.

The stored values are read back as the server labels its own: a series whose labels differ from its metric's is dropped, and a value the server would not use becomes `other`.

Histograms and gauges are not stored: they describe the running process.

The table also holds, for `IRI_METRICS_HISTORY_DAYS` days:

- each instance's counts hour by hour: requests, client and server errors, refused tokens, rate-limit refusals, jobs submitted and canceled, tasks submitted, logins, tokens minted, and calls that waited for the schedd or htcondordb. The admin page adds the instances' hours together.
- each user's files moved through the API's upload and download operations, hour by hour: the number of files and their bytes. An upload counts when its task is submitted; a download when the server first returns its result. These rows hold user names; whoever may read htcondordb's tables may read them.

Once an hour the server removes the rows older than that, and the totals rows of instances that have written nothing for as long.

Without htcondordb, or with `IRI_METRICS_PERSIST_INTERVAL = 0`, the counters start from zero at each start; the history is still read every minute, and the hours are kept in memory for `IRI_METRICS_HISTORY_DAYS` days.

## Dashboards

With the [web interface](web-interface.md) on, the home page shows a logged-in user their own numbers, and the admin page the site's.

| Page | Now | Recently |
|---|---|---|
| Home (`/web/api/dashboard`) | The user's jobs queued, running and held; their filesystem tasks in progress. | Over the last 24 hours and 7 days: jobs completed, failed and canceled; tasks completed and failed; core-hours and node-hours; bytes transferred into and out of the jobs; files and bytes uploaded and downloaded through the API. Bars of jobs finished per hour and per day. |
| Admin (`/web/api/admin/dashboard`) | Requests per minute and the share that failed (this instance, the last 5 minutes); requests in progress, web logins, live-update streams; every user's jobs queued, running and held, tasks in progress, users with work in the queue; the last schedd and htcondordb probes. | Over the last 24 hours and 7 days: requests, errors, refused tokens, rate-limit refusals, jobs and tasks submitted, logins, tokens minted (every instance, from the hour counts); jobs finished, core-hours, active users (from htcondordb). Charts of requests and jobs per hour over the week. |

Finished jobs, core-hours and transfers come from htcondordb's history of the API's jobs (`IriJob`), read when the page asks. Node-hours divide core-hours by `IRI_ACCOUNT_CORES_PER_NODE`, or count each job as one node when it is 0. The admin numbers are read at most every 30 seconds; when a part could not be read, the next request reads them again.

## Configuration

| Knob | Default | Meaning |
|---|---|---|
| `IRI_METRICS_LISTEN` | | Address of the plain-HTTP `/metrics` listener, loopback unless `IRI_METRICS_LISTEN_ALLOW_REMOTE`. Empty: none. |
| `IRI_METRICS_LISTEN_ALLOW_REMOTE` | `false` | Accept an `IRI_METRICS_LISTEN` address that is not loopback. |
| `IRI_METRICS_TOKEN_FILE` | | File holding the bearer token that reads `/metrics` on the API's listener. |
| `IRI_METRICS_INSTANCE` | `<host>:<IRI_LISTEN port>` | The name this server keeps its counters under. |
| `IRI_METRICS_PERSIST_INTERVAL` | `60` | Seconds between writes to htcondordb; 0 keeps the counters in memory. |
| `IRI_METRICS_HISTORY_DAYS` | `14` | Days of hour-by-hour counts kept, 1 to 90. |
