# Submitting a job

POST a JobSpec to the compute resource:

```sh
curl -X POST -H "Authorization: Bearer $TOKEN" -H "Content-Type: application/json" \
  -d '{"executable": "/bin/hostname", "directory": "/home/me"}' \
  https://iri.example.org/api/v2/compute/job/<resource id>
```

The answer is the job, with its id. `GET https://iri.example.org/api/v2/compute/status/<resource id>/<job id>` reports its state.
