# htcondor-iri documentation

htcondor-iri serves the DOE Integrated Research Infrastructure (IRI) Facility API, version 2, in front of one HTCondor schedd: an Access Point (AP) or an HTCondor-CE. Jobs submitted through the API are HTCondor jobs, filesystem operations run as HTCondor jobs on the schedd's host, and every request runs as the caller's own local account.

## Using the API

For people and programs that call the API.

- [Overview and concepts](using/overview.md): facility, resources, status, accounts, jobs and tasks.
- [Getting a token](using/tokens.md): AmSC Keycard and OIDC (CILogon) tokens.
- [Linking identities](using/identities.md): link your CILogon or AmSC identity to your account, so its tokens act as you.
- [Client tools](using/clients.md): the AmSC toolkit, the generated Python client, the IRI validator, and curl.
- [Jobs](using/jobs.md): submit, status, list, update, cancel, and how a JobSpec becomes an HTCondor job.
- [Filesystem tasks](using/filesystem.md): ls, upload, download and the other operations, and how their results come back.
- [Limits and errors](using/errors.md): status codes, error bodies, size limits and `Idempotency-Key`.
- [Demo mode](using/demo.md): `htcondor-iri demo`, a throwaway Access Point with the server and demo users on your own machine.

## Operating a deployment

For the administrators of an AP or CE.

- [Installing](operating/install.md): the RPM, the binary tarball, and verifying a release's signatures.
- [Co-located on an Access Point](operating/colocated.md): the server under the AP's `condor_master`.
- [Off-host](operating/offhost.md): the server on its own host, trusted through a SciTokens issuer.
- [Containers and Kubernetes](operating/container.md): the server image, with Docker and in a Kubernetes Deployment.
- [HTCondor-CE](operating/ce.md): jobs routed to a batch system.
- [htcondordb](operating/htcondordb.md): the mirror every deployment reads from.
- [Authentication](operating/authentication.md): token providers, mapping tokens to local accounts, site login through htcondor-api, linked identities and suspended accounts.
- [Accounts and projects](operating/accounts.md): projects, allocations and usage.
- [Allocations](operating/allocations.md): allocation and usage tables, the reconciler, enforcement, the `htcondor-iri allocation` commands.
- [Incidents and events](operating/incidents.md): the `htcondor-iri incident` and `event` commands.
- [Admin actions](operating/admin-actions.md): read-only and maintenance modes, incidents, events and resource status from the API, the CLI and the web interface.
- [Resource IDs](operating/resource-ids.md): where IDs come from, renaming a resource, setting IDs in the configuration.
- [Web interface](operating/web-interface.md): browser login, users' activity, the admin views.
- [Monitoring](operating/monitoring.md): Prometheus metrics at `/metrics`, their persistence in htcondordb, and the dashboards.
- [Configuration reference](operating/configuration.md): every `IRI_*` knob.
- [Self-test](operating/self-test.md): `htcondor-iri self-test`, end to end with `-e2e`, and test tokens.
- [Troubleshooting](operating/troubleshooting.md)
- [Upgrades](operating/upgrades.md)

## Design notes

The design notes are in the repository on GitHub.

- [Design](https://github.com/bbockelm/htcondor-iri/blob/main/docs/design_notes/DESIGN.md): architecture, behavior and the test plan.
- [Allocations in htcondordb](https://github.com/bbockelm/htcondor-iri/blob/main/docs/design_notes/allocations.md): the ledger, the reconciler and the policy.
- [The web interface and the API](https://github.com/bbockelm/htcondor-iri/blob/main/docs/design_notes/web-interface.md): session tokens, live updates, test jobs, submit and files.
- [Web interface layout and components](https://github.com/bbockelm/htcondor-iri/blob/main/docs/design_notes/web-ux.md): the page layouts, the form and table components, basic and advanced inputs.
- [Admin actions](https://github.com/bbockelm/htcondor-iri/blob/main/docs/design_notes/admin-actions.md): one operation layer for the API, the CLI and the web interface; the service mode.
- [Site login, linked identities, and the account directory](https://github.com/bbockelm/htcondor-iri/blob/main/docs/design_notes/identity-linking.md): login through htcondor-api, external identities linked here, the schedd or SCIM directory, and suspension.
- [Linking an identity by pairing a command-line client](https://github.com/bbockelm/htcondor-iri/blob/main/docs/design_notes/identity-link-pairing.md): a pairing code from the web interface, a Keycard presented as a bearer from `htcondor-iri pair`, the confirmations and the threat model.

## Example values

The pages use these example values where a deployment's own values belong. A page served by a deployment shows that deployment's values in their place.

| Example | Stands for |
|---|---|
| `https://iri.example.org` | The URL clients reach the server at (`IRI_PUBLIC_URL`) |
| `https://iri.example.org/issuer` | The off-host SciTokens issuer (`IRI_ISSUER_URL`) |
| `ap.example.org` | The schedd's host |
| `Example Facility` | The facility's name (`IRI_FACILITY_NAME`) |

Other `example.org` and `example.com` names (an OIDC issuer, a mail domain) are illustrations and stay as written.
