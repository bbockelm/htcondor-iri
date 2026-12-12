# The web interface and the API

The web interface is a browser client of the IRI API. Everything a client can do, the pages do through `/api/v2`, as the logged-in user, with the same checks a client's request meets. `/web/api` keeps only what the API does not offer.

## What stays under /web/api

| Route | Why the API cannot answer it |
|---|---|
| `GET /web/api/session`, `POST /logout`, `/login` | The browser session itself. |
| `POST /web/api/token` | A session token for the API (below). |
| `GET /web/api/activity`, `/web/api/activity/{kind}/{id}` | Jobs and tasks together, queue and history in one list, from htcondordb. |
| `GET /web/api/events` | Live changes to that list (below). |
| `/web/api/admin/*` | Every user's activity; the API has no administrator role. |
| `GET /web/api/openapi.json` | The API's document with this user's values as examples (CSRF token required; kept a minute per session). |
| `GET /web/api/info`, `/web/api/docs/*` | The deployment's name, limits and documentation, the queue names each compute resource accepts, and each filesystem's root. |

Job and task details, submit, update and cancel, filesystem operations, status and account all go to `/api/v2`.

## Session tokens

Session cookies do not authenticate `/api/*`: the API takes bearer tokens only. The pages get a bearer token for the session instead.

- `POST /web/api/token` answers `{"access_token", "expires_at", "user"}` for the logged-in session. It needs the session's CSRF token in `X-CSRF-Token` and a same-origin `Origin` and `Sec-Fetch-Site`, as logout does.
- The token is a JWT signed with an ECDSA P-256 key the server makes at start and keeps in memory. `iss` is `<IRI_PUBLIC_URL>/web-session`, `aud` is `<IRI_PUBLIC_URL>`, `sub` is the local account, and it lasts 5 minutes. It names its session by a hash of the session ID (`sid`).
- The API accepts it through one more authenticator, first in its list, that verifies the signature with that key and requires the session to still exist. The principal is the session's: the account the provider's mapfile gave at login, with no other rights. Logging out ends every token of the session; a restart ends them all, and the pages mint again.
- The pages keep the token in memory only (not in storage that outlives the page), mint a new one a minute before it expires while the page is open, and mint again after a 401.
- Each mint maps the login again, through the provider's mapfile and then its mapping service, which is sent the same claims as at login: the session keeps the login's `MAPPING_CLAIMS` (in the session file too); the web routes do the same at most every 5 minutes, and at the first use of a session read from the file. A login that no longer maps, or maps to another account, ends its session (401); a mapping that cannot be read answers 503 and keeps it.
- The API's access log marks a session token's requests `via=web-session` with a prefix of the session's hash.
- `htcondor-iri web sessions revoke -user NAME` ends every session of an account through the daemon's command port (ADMINISTRATOR, audited); like logout, it reaches the receiving process and the session file, not another process's sessions in memory.
- The API's limits count its requests per account, as for any client; the server's own in-process reads are not charged again. `POST /web/api/token` is limited per session (10 a minute).
- The key never leaves the process and no keys are published: no other server accepts the tokens. Behind several replicas, a token works only on the replica that minted it; a shared key would need a shared store.

Test jobs and the API reference first called the API handler in-process with a one-time credential carried by the request's context. That stays only for the server's own reads that fill the reference's examples; the pages use session tokens, and the API reference is authorized with one ("authorized as alice", renewed while the page is open).

## Test jobs

Presets on the submit page (below): hello world, sleep N (1 to 600 s), exit N (0 to 255), and two nodes on an HTCondor-CE whose routes may pass multi-node jobs. They are JobSpecs like any other, sent to `POST /api/v2/compute/job/{resource_id}` with the session token and the header `X-IRI-Test-Job: 1`. The API honors that header only with a session token: the job gets `IriTestJob = true`, the activity and admin pages label it "test", and an account may submit 5 test jobs at once and one more each minute after that, counted once the API accepts each (429 with `Retry-After` beyond). `IriTestJob` and `IriResource` cannot be the target of `IRI_CUSTOM_ATTRIBUTES`. A client with its own token cannot mark a job a test job.

## Live updates

`GET /web/api/events` is a server-sent event stream of changes to the user's activity (on the admin pages: every user's).

- **One watch for the server.** A single htcondordb watch per table (`jobs` and `history`, `WatchTable` from the newest cursor) feeds every stream; a stream does not open its own watch. A watch is a long-lived stream, not a call: it takes no slot of the htcondordb gate's lanes, which bound calls in progress. It keeps an index of the queue's keys and owners, so a removal goes to the right user.
- **Filtering.** An event reaches a stream only if its ad passes the checks the activity list makes: an IRI job or task, not routed, not deleted, and `Owner` equal to the session's account, compared exactly in Go (the watch has no constraint). Admin streams get every user's.
- **Events.** `row` (the activity row of a new or changed job or task), `gone` (left the queue; its history record follows as a `row`; `deleted: true` for a deleted task, which has none), `reset` (re-query the list), and a comment every 20 seconds as a heartbeat. Each event has an ID: the server's start epoch and a sequence number.
- **Reconnect.** The browser sends `Last-Event-ID`. The server keeps the last 1000 events; a reconnect within them gets what it missed, otherwise (an ID from before a restart, or too old) a `reset`. An htcondordb `WatchReset`, or a watch that drops, sends `reset` to every stream while the watch restarts.
- **Bounds.** 4 streams per account; a fifth ends that account's oldest. A stream ends after 30 minutes and the browser reconnects; each write must finish within 30 seconds, so a browser that stops reading ends its stream. At each heartbeat the stream ends if its session has ended, and its login is mapped again every 5 minutes. A stream does not hold an in-flight request slot. Streams close when the server shuts down.
- **Pages.** The activity list and detail pages apply events as they come, re-query the full list every 3 minutes regardless, close the stream while the tab is hidden, and re-query when it is shown again. The two watches deliver one job's queue and history events in either order: a history row is final, and no later queue event replaces or removes it. A job that leaves the queue moves to history at once with its last known state, marked until its history record arrives, and the list is re-queried 8 seconds later. A re-query drops only the changes it has already seen.

## Submit

`/submit` builds a JobSpec and sends it to the API:

- the presets above, as cards at the top, which fill the form;
- the compute resource, with its description from `GET /api/v2/compute/resources`;
- executable, arguments, the working directory (the user's home on the first filesystem, from `GET /api/v2/storage/locations/{id}`, changed with a directory browser over `ls`), input files (a drop zone), and the job name;
- the resources: the queue (a choice of the names `IRI_COMPUTE_<name>_QUEUE` allows, from `/web/api/info`; on a CE the resource's batch queue), duration, the project (from `GET /api/v2/account/projects`, with its allocation's remainder), memory and cores per process;
- under Advanced: nodes, processes, environment variables, and stdout and stderr paths;
- input files are uploaded into the working directory before the job is submitted;
- the exact JSON to be sent, in a closed disclosure.

After the submit the page goes to the job's live page, `/activity/job/<id>?submitted=<ms>`. Until the activity list has the job (htcondordb follows the schedd), that page shows that the job was submitted and reads again every 1.5 seconds, for up to 3 minutes, instead of an error.

## Files

`/files` browses the filesystem resources through the API's filesystem operations. Each is a task (a local-universe job); the page shows its progress until it ends (`GET /api/v2/task/{id}`).

- List (`ls`, with `dereference`) and navigate into directories. A directory is entered only after its listing succeeds. Directories are links only where the user can list them: inside the filesystem's root, with read and execute for the user by the owner's bits (for the owner) or the other bits; group access is checked by listing when selected, and a refusal is marked. Breadcrumbs are links for the user's directory and below, and for the ancestors up to the root that a listing (once per tab session) showed listable. Symbolic links that lead out of the root are shown but not opened.
- The listing and the selected file are separate panels: the file's details and actions (view, download, rename, delete), and its content when viewed.
- Make a directory (`mkdir`), rename (`mv`), delete (`rm`, after a confirmation naming the path).
- View a small text file (`view`, up to the deployment's view limit).
- Download a file (`download`, up to the download limit). A directory is downloaded by archiving it (`compress` beside it) and downloading the archive, when that fits the limit; otherwise the page says so.
- Upload files and directories, by drag-and-drop or a picker (directories through the browser's directory picker). Each file is one `upload` into the matching path, after the `mkdir` its directory needs. The page shows each file's progress and error, and refuses before sending a file over the upload limit, which `/web/api/info` reports.

## Tests

- Go: the token's claims, lifetime and audience; a token refused after logout, after a restart, with another session's `sid`, or with a changed signature; bob's token cannot read alice's job; the mint needs the CSRF token. The events hub: rows of another owner, a case-folded owner, routed and deleted ads are never sent; a removal whose owner is unknown is not sent; reconnect within and beyond the kept events; the per-account cap.
- Playwright on the fixture server (`test/webui/run.sh`), with the filesystem answered in the browser (`web/e2e/mockfs.ts`): the preset cards, the environment editor and field checks, the directory picker, a real drag onto the submit page's drop zone and the upload it causes, the pending job page with no error shown, the file browser offering only listable paths and an empty file as 0 bytes, sortable and filtered tables, the JobSpec view, a live row updated in place, and a job leaving the queue for history with the stream's events in each order.
- Playwright on the demo (`make test-demo`): a job moves from the queue to history without a reload, the job page after a submit shows no error, an empty file is 0 bytes.
- Playwright on the AP environment (`test/webui/ap-env.sh`): submit with an uploaded input, the status to completion through the stream, then the output downloaded; a dropped directory uploaded whole; mkdir, rename and delete in the file browser; bob sees none of alice's files or events; the stream recovers after the server restarts.
