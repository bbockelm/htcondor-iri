# Web interface

With `IRI_WEB_ENABLE = true` the server also serves pages for browsers, at `https://iri.example.org/`:

- **My activity**: the logged-in user's own IRI jobs and filesystem tasks, in the queue and finished, with their status, times, exit codes and task results, updated live.
- **Submit a job**: a form for a JobSpec, with test-job presets (hello world, sleep, exit code, two nodes on an HTCondor-CE), input files uploaded into the job's directory, and a preview of the JSON sent.
- **Files**: a browser over the filesystem resources: list, make directories, rename, delete, view small text files, download, and upload files and whole directories.
- **Admin**: for the accounts in `IRI_ADMINS`, every user's activity, counts per user, recent failures, incidents and events, and the health of the schedd and htcondordb; and a page that sets the service mode, opens, updates and resolves incidents, records events and overrides resource status ([Admin actions](admin-actions.md)).
- **Documentation**: these pages, with this deployment's URL, schedd host and facility name in place of the examples.
- A banner on every page while the service is read-only or in maintenance.
- **Server info**: the server's version, commit and start time, the facility and the schedd with its HTCondor version, and how far the job lists of the other pages trail the queue: they are reported behind when htcondordb last synced the job queue more than 30 seconds earlier or reports part of the job queue log unread, as the [self-test](self-test.md) checks. Administrators also see htcondordb's name and address, the schedd it copies, and its history's lag. The version is also at the foot of the sidebar.
- **API reference**: the OpenAPI document the server serves at `https://iri.example.org/api/v2/openapi.json`, with the user's own resources, jobs and files as examples, authorized as the user.

The pages do everything through the API, as the logged-in user, with session tokens (below): the same checks, limits and allocation a client meets. Test jobs carry `IriTestJob = true`; an account may submit 5 at once, then one a minute.

## Logging in

Browsers log in through the provider in `IRI_AUTH_PROVIDERS` that `IRI_WEB_PROVIDER` names: an `htcondor_api` provider, with the site account ([Site login](authentication.md#site-login-htcondor_api)), or an OpenID Connect issuer (`oidc`), as below. The server never sees a password. The identity in the ID token maps to a local account through that provider's mapfile, as a bearer token's does; an identity the mapfile does not map is refused.

Register an OAuth2 client for the server with the issuer:

- redirect URI `https://iri.example.org/login/callback`;
- the authorization code grant, with PKCE (`S256`);
- the `openid` scope, and whatever scopes the issuer needs to release the claims the mapfile uses.

Then:

```
IRI_AUTH_PROVIDERS = $(IRI_AUTH_PROVIDERS) cilogon
IRI_AUTH_cilogon_TYPE = oidc
IRI_AUTH_cilogon_ISSUER = https://cilogon.org
IRI_AUTH_cilogon_AUDIENCE = https://iri.example.org
IRI_AUTH_cilogon_MAPFILE = /etc/htcondor-iri/cilogon.map

IRI_PUBLIC_URL = https://iri.example.org
IRI_WEB_ENABLE = true
IRI_WEB_PROVIDER = cilogon
IRI_WEB_CLIENT_ID = cilogon:/client_id/1234
IRI_WEB_CLIENT_SECRET_FILE = /etc/htcondor-iri/web-client-secret
IRI_WEB_SCOPES = openid email profile org.cilogon.userinfo
IRI_ADMINS = alice
```

The provider must read the issuer's discovery document, which names the authorization and token endpoints: `IRI_AUTH_<name>_JWKS_URL` alone is refused. The ID token's audience is the client ID, so `IRI_AUTH_<name>_AUDIENCE` does not need to list it. `IRI_WEB_CLIENT_SECRET_FILE` is read once at start, as root; leave it empty for a public client.

`IRI_PUBLIC_URL` is required, at the root of its host (no path), and `https`: session cookies are `Secure`. Plain `http` is accepted only for `localhost`.

A login lasts `IRI_WEB_SESSION_LIFETIME`. Logins are saved in `web-sessions.json` in `IRI_STATE_DIR` (mode 0600, the service account's), so they outlive a restart; the file holds a hash of each session cookie, never the cookie. An account has at most 20 logins at once: a new one ends its oldest.

The pages call the API with session tokens: 5-minute bearer tokens the server mints for the login, accepted only by this server and only while the login lasts. The access log marks their requests `via=web-session`, with a prefix of the session's hash.

Each token mint, and each page request at most every 5 minutes, maps the login's identity again through the provider's mapfile, links and mapping service. A login that no longer maps to its account ends. A login through htcondor-api is checked again against the reserved accounts only. Every request is also checked against the account directory: a suspended account's logins end ([Suspended accounts](authentication.md#suspended-accounts)).

Users link external identities to their account on the Identities page, and administrators see each user's links in the admin view ([Linked identities](authentication.md#linked-identities)).

To end every login of an account at once, and with them its session tokens:

```
htcondor-iri web sessions revoke -user alice
```

It needs `ADMINISTRATOR` authorization on the server's command port, and is recorded in the audit journal as `app.iri.web.sessions.revoke`.

A revoke or a logout reaches the server process that receives it, and the session file. Other processes sharing the file (several servers behind one name) keep the sessions they hold in memory until they restart; revoke on each of them.

## Activity

The activity pages read the jobs and their history from [htcondordb](htcondordb.md), as the server's own account, and show only those whose `Owner` is the logged-in user. History holds the jobs that left the queue within `IRI_WEB_ACTIVITY_WINDOW`. One read takes at most 5000 jobs and tasks from the queue and 5000 from history, the newest; when more match, the page says so. Without htcondordb the pages say activity is unavailable.

The admin views show a failed task's result and leave out the results of other tasks, which hold users' file contents and listings.

## Dashboards

The home page shows a logged-in user what is running for them now and what finished for them in the last day and week; the admin page shows the same for the whole site, with request and error rates. [Monitoring](monitoring.md#dashboards) lists the numbers and where they come from.

## Live updates

The activity, job and admin pages follow changes through a stream fed by htcondordb's watch of the `jobs` and `history` tables: one watch per table for the server, whatever the number of browsers. The two watches are long-lived streams, not calls: they take no slot of the htcondordb rate limits' lanes. A browser keeps at most 4 streams per account; the pages also read everything again every 3 minutes, and when a hidden tab is shown again. Without htcondordb the pages read again on those occasions only.

A watch that ends is started again, and every page reads everything again. The wait before the restart starts at 1 second and doubles up to a minute; it goes back to 1 second only after a watch that stayed open 30 seconds. The log warns of an ended watch at most once a minute per table, with how long it was open, how many events of each kind it delivered, whether htcondordb said it fell behind (its last event a `resync`), and `ended_again`, the ends since the last warning; the others are logged at `DEBUG`.

## Building the pages

The pages are a static site under `web/`, built with Node.js and embedded in the binary: `make build` builds both, and the released packages include them. `make build-noweb` builds the binary without them; the server then answers the pages' paths with `404` and logs that the web interface has no pages.

`make test-web` runs the browser tests: Playwright drives Chromium against the server and a stub OIDC issuer. It needs Node.js 20 or later, Python 3, and the browser (`cd web && npx playwright install --with-deps chromium`).
