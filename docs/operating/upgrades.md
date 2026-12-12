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

Back up `IRI_STATE_DIR` (`ids.json`, `issuer.json`) and the host's signing key before an upgrade.

## After an upgrade

- On htcondordb's host, if its configuration does not come from the package, add the owner of the new table `iri_service`, `HTCONDORDB_TABLE_IRI_SERVICE_OWNER` ([htcondordb](htcondordb.md#settings-on-the-schedds-host)).
- On htcondordb's host, if its configuration does not come from the package, add the owner of the new table `iri_identity_links`, `HTCONDORDB_TABLE_IRI_IDENTITY_LINKS_OWNER` ([htcondordb](htcondordb.md#settings-on-the-schedds-host)).
- Every request is now checked against the schedd's user records ([Suspended accounts](authentication.md#suspended-accounts)): the server's identity needs `READ` at the schedd (it has it already), and a schedd it cannot query makes requests answer `503` after `IRI_ACCOUNT_DIRECTORY_MAX_STALENESS` seconds. `IRI_ACCOUNT_DIRECTORY_CHECK = false` restores the former behaviour.
- Rename `IRI_WEB_ADMINS` to `IRI_ADMINS`; the former name is still read, with a warning.
- Run `htcondor-iri config check`: a release may add knobs, change defaults, or refuse a value an older one accepted. The [configuration reference](configuration.md) is the release's list.
- The first start of a release that keeps resource IDs in `IRI_STATE_DIR/ids.json` saves the IDs the deployment published before ([Resource IDs](resource-ids.md)).
- Clients see the OpenAPI document of the IRI specification version the release is built from, at `/api/v2/openapi.json`.
