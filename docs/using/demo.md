# Demo mode

`htcondor-iri demo` runs a throwaway Access Point on your own machine: a personal HTCondor pool with htcondordb, htcondor-iri co-located on it with its web interface, and a small OpenID Connect provider with fixed demo users. Use it to try the web interface and IRI clients. It is not a deployment.

With Docker, the image `ghcr.io/bbockelm/htcondor-iri-demo` runs it with nothing else to install ([Docker](#docker)).

## Requirements

- macOS or Linux, as an ordinary user. The demo refuses to run as root.
- HTCondor on `PATH`: `condor_master` and, beside it, `condor_collector`, `condor_negotiator`, `condor_schedd`, `condor_startd`, `condor_shadow` and `condor_starter`; `condor_submit` and the other tools. For an HTCondor build tree:

  ```sh
  export PATH=<build>/release_dir/sbin:<build>/release_dir/bin:$PATH
  ```

- htcondordb. `make htcondordb` downloads the htcondordb release the tests use, for this machine, to `bin/htcondordb`, and checks it against the release's `SHA256SUMS.txt`. The demo looks for `htcondordb` on `PATH`, then beside `htcondor-iri`; `-htcondordb` names it.
- For the web pages, a release binary (the Linux and macOS tarballs on the [releases page](https://github.com/bbockelm/htcondor-iri/releases)) or one built with `make build` (Node.js 20 or later). A `make build-noweb` binary serves the API and login, without pages.

## Start

```sh
make build htcondordb
bin/htcondor-iri demo -dir ~/iri-demo -seed
```

`make demo DEMO_ARGS="-dir ~/iri-demo -seed"` does the same. The demo is ready in about 20 seconds and prints its URLs, the users and their password, and commands to get a token.

| Flag | Default | Meaning |
|---|---|---|
| `-dir` | a new temporary directory, removed on exit | The demo's state. Kept across runs. |
| `-port` | the last run's, else `8743` | The port of `http://localhost:<port>`. |
| `-listen` | loopback only | An IP address the demo's port also listens on, such as `0.0.0.0` in a container. Whoever reaches it there can log in with the demo password. |
| `-users` | the last run's, else `alice,bob` | The demo users, comma-separated. |
| `-admin` | the last run's, else the first user | The user who sees the web interface's admin views. |
| `-seed` | off | Once ready, submit three jobs and three filesystem tasks for each user through the API. |
| `-htcondordb` | on `PATH`, else beside `htcondor-iri` | The htcondordb binary. |

## What runs

- `condor_master`, started from `<dir>/condor_config`, with a collector, negotiator, schedd, startd (two partitionable slots sharing 4 CPUs and 4 GB), htcondordb in ScheddSync mode, and htcondor-iri as the daemon `IRI`.
- Every daemon listens on `127.0.0.1` only. The demo's own port listens on loopback too, and on the `-listen` address.
- One port serves everything at `http://localhost:8743`: the demo's OIDC provider under `/idp`, and htcondor-iri (the API under `/api/v2`, the web interface, the documentation) for every other path.
- Everything runs as you. The schedd sees the demo user: a job submitted as alice has `Owner = alice` and runs under your account.
- The facility is `HTCondor Demo`. The compute resource is `pool`; the filesystem resources are `home` (`<dir>/fs/home`, each user's home `<dir>/fs/home/<user>`) and `scratch` (`<dir>/fs/scratch`).
- The account source is `htcondor`: each user has the projects `<user>-project` and `demo`.

The demo serves plain `http` on loopback, so clients need no CA certificate. The server sets its usual session and login cookies, `__Host-iri_session` and `__Host-iri_login`, which are `Secure`; Safari keeps no `Secure` cookie over `http`. Between the browser and the server, the demo's front end renames them to `iri-demo-iri_session` and `iri-demo-iri_login` without `Secure`, and back.

## Logging in

The demo users share one password, generated at the first start, kept in `<dir>/idp/password`, and printed in the banner.

- Browser: open `http://localhost:8743/`, select **Log in**, choose a user and enter the password.
- Command line: a token for alice, valid for 12 hours:

  ```sh
  export IRI_TOKEN=$(bin/htcondor-iri demo token -dir ~/iri-demo -user alice)
  ```

  or from the provider's password grant:

  ```sh
  curl -s -d grant_type=password -d client_id=htcondor-iri-cli \
       -d username=alice -d password=<password> http://localhost:8743/idp/token
  ```

The provider's discovery document is `http://localhost:8743/idp/.well-known/openid-configuration`. It supports the authorization code flow with PKCE (`S256`) for the client `htcondor-iri-web`, whose redirect URI is `http://localhost:8743/login/callback`, and the password grant for `htcondor-iri-cli`. Access tokens carry the audience `http://localhost:8743`; the server maps them to accounts through `<dir>/idp/users.map`. The provider exists only inside `htcondor-iri demo`: no configuration knob starts it in `htcondor-iri serve`.

## Using it

```sh
(umask 077; printf 'Authorization: Bearer %s\n' "$IRI_TOKEN" > ~/.iri-demo-auth)
curl -s -H @$HOME/.iri-demo-auth http://localhost:8743/api/v2/account/whoami
```

The [client tools](clients.md) work with `http://localhost:8743` as the server's URL and `$IRI_TOKEN` as the token; for the curl examples, set `API=http://localhost:8743/api/v2` and `AUTH=@$HOME/.iri-demo-auth`. Job directories and filesystem paths are under `<dir>/fs/home/<user>`.

HTCondor's tools reach the demo's pool with its configuration:

```sh
export CONDOR_CONFIG=~/iri-demo/condor_config
condor_q -all
condor_history -limit 5 -af ClusterId Owner ExitCode
```

## Configuration

The demo writes `<dir>/condor_config` at every start. Of other HTCondor configuration:

- `CONDOR_CONFIG` and `_CONDOR_*` settings in the environment are not passed on; the demo names the ones it drops.
- `~/.condor/user_config` is not read.
- Files in `<dir>/config.d` are read last and win over the demo's settings, for example `NUM_CPUS = 8`. Restart the demo to apply them.

## Logs

`<dir>/log` holds every daemon's log: `IriLog` (htcondor-iri), `MasterLog`, `SchedLog`, `StartLog`, `NegotiatorLog`, `CollectorLog`, `HtcondordbLog`, and `master.out` (the master's own output). When the demo does not become ready it prints the end of `IriLog` and `MasterLog`.

## Stopping, restarting and resetting

- Ctrl-C, `SIGTERM` or `SIGHUP` stops htcondor-iri, the daemons and `condor_master`, then the demo.
- Running `htcondor-iri demo -dir <dir>` again restarts the same Access Point: the job queue and history, htcondordb, the users, the password, the signing keys and the port are kept.
- One demo runs in a directory at a time.
- If the demo is killed (`SIGKILL`), the next start in the same directory first stops what it left running. On Linux `condor_master` also stops on its own when the demo dies.
- Without `-dir` the temporary directory is removed when the demo stops.
- To reset, stop the demo and remove the directory: `rm -rf ~/iri-demo`.

## Docker

The image `ghcr.io/bbockelm/htcondor-iri-demo` is the demo on HTCondor's `htcondor/mini` image, with htcondordb, for `linux/amd64` and `linux/arm64`. It runs `htcondor-iri demo -seed` as the user `iri-demo` (uid 10001), with its state in the volume `/var/lib/htcondor-iri-demo`:

```sh
docker run -d --name iri-demo -p 127.0.0.1:8743:8743 \
    -v iri-demo:/var/lib/htcondor-iri-demo ghcr.io/bbockelm/htcondor-iri-demo
docker logs -f iri-demo
```

It is ready when the log shows the banner, in under a minute. Open `http://localhost:8743/` and log in with the password the banner prints. `-p 127.0.0.1:8743:8743` publishes the port on your machine's loopback only; `-p 8743:8743` publishes it on every address of your machine.

- The demo's URLs name its port, so both sides of `-p` must be the same. For another port, give `-port` to the demo after the image name, with `-seed` to keep the example jobs: `docker run ... -p 127.0.0.1:9000:9000 ghcr.io/bbockelm/htcondor-iri-demo -seed -port 9000`.
- Every password and key is made at the container's first start, in its volume: the image holds none, and two containers from it share none.
- The volume keeps the job queue and history, the users, the password and the keys across `docker stop` and `docker start`, and for a new container given the same volume. `docker volume rm iri-demo` resets it. A bind mount in its place must be a directory owned by uid 10001.
- Run the commands on this page inside the container:

  ```sh
  export IRI_TOKEN=$(docker exec iri-demo htcondor-iri demo token -dir /var/lib/htcondor-iri-demo -user alice)
  docker exec -e CONDOR_CONFIG=/var/lib/htcondor-iri-demo/condor_config iri-demo condor_q -all
  docker exec iri-demo cat /var/lib/htcondor-iri-demo/idp/password
  ```

- Jobs run in the container, as `iri-demo`. Job directories and filesystem paths are under `/var/lib/htcondor-iri-demo/fs/home/<user>` in the container.
- `docker stop iri-demo` stops the demo as Ctrl-C does.

`make images` builds both images, the demo's and the [server's](../operating/container.md), for your Docker host's architecture, and `make test-images` runs their smoke tests (`test/images/run.sh`).

## Testing the demo

`make test-demo` builds the binaries and runs `TestDemo` in `internal/demo` with HTCondor from `PATH`: it starts `demo -seed`, gets a token for alice, submits a job through the API and checks that it completes with `Owner = alice`, runs a filesystem task, checks that bob cannot read alice's job, kills the demo, restarts it and finds the job in the history, stops it with `SIGTERM` and checks that no process is left. With `IRI_DEMO_BROWSER=1`, which `make test-demo` sets, it also runs the Playwright test `web/e2e/demo.spec.ts` in Chromium and WebKit (`IRI_DEMO_BROWSERS`, default `chromium,webkit`; `cd web && npx playwright install chromium webkit`): logging in through the demo's sign-in page, a user's own seeded activity, the admin views and the documentation. Without `condor_master` on `PATH` the test is skipped.

`TestDemo` is one of the tier-1 integration tests: `make test-integration` runs it with the others, and `test/tier1/run.sh` runs them, without the browsers, on Linux in the AP test image's HTCondor as an ordinary user, as CI does on every pull request.
