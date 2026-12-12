# Using the Example Facility IRI API

The API is served at `https://iri.example.org/api/v2`. Every operation except the facility and status groups needs a bearer token from one of the issuers this deployment accepts.

```sh
curl -H "Authorization: Bearer $TOKEN" https://iri.example.org/api/v2/account/whoami
```

Jobs run on the HTCondor access point `ap.example.org`. See [submitting a job](submit-a-job.md).
