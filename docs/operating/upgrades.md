# Upgrades

The server keeps no state of its own beyond the off-host issuer's keystore: jobs, tasks and `Idempotency-Key`s live in the schedd and htcondordb, incidents and events in htcondordb. An upgrade replaces the binary and restarts the server.

## Co-located

```sh
sudo dnf upgrade htcondor-iri      # or install the new tarball's binary at /usr/sbin/htcondor-iri
sudo condor_off -daemon IRI
sudo condor_on -daemon IRI
```

Task jobs run `/usr/sbin/htcondor-iri fsop`, so replacing the binary also upgrades tasks that start afterwards.

## Off-host

Upgrade the binary on the IRI host and on the AP (task jobs run the AP's copy), then:

```sh
sudo systemctl restart htcondor-iri
```

Back up `$(IRI_STATE_DIR)/issuer.json` and the host's signing key before an upgrade.

## After an upgrade

- Run `htcondor-iri self-test`: it checks, among other things, that htcondordb's `iri_*` tables are owned by the server's identity, and prints the owner lines a new table needs on a host configured by hand (`iri_service`, [Admin actions](admin-actions.md#upgrading)).
- Rename `IRI_WEB_ADMINS` to `IRI_ADMINS`; the former name is still read, with a warning.
- Run `htcondor-iri config check`: a release may add knobs, change defaults, or refuse a value an older one accepted. The [configuration reference](configuration.md) is the release's list.
- Resource ids derive from `IRI_FACILITY_SHORT_NAME` and the resources' names, so they stay the same as long as those do.
- Clients see the OpenAPI document of the IRI specification version the release is built from, at `/api/v2/openapi.json`.
