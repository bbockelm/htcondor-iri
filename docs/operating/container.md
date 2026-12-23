# Containers and Kubernetes

The server image, `ghcr.io/bbockelm/htcondor-iri`, runs the server in the [off-host](offhost.md) topology, on a host or in a cluster of its own. It is the release's static binary, with the web interface, on a distroless base with no shell, for `linux/amd64` and `linux/arm64`.

| Tag | What |
|---|---|
| `1.2.3` | That release. |
| `1.2` | The latest release of 1.2. |
| `latest` | The latest release. |

A prerelease such as `1.3.0-rc1` has only its own tag. [Installing](install.md#verifying-a-release) shows how to verify an image's signature, SBOM and provenance.

The image needs the AP's side of the off-host topology, as in [Off-host](offhost.md#on-the-ap): the mapfile line for the issuer, and `/usr/sbin/htcondor-iri` installed on the AP for filesystem tasks.

## What the image holds

| Path | What |
|---|---|
| `/usr/sbin/htcondor-iri` | The binary; the entry point. The default command is `serve`. |
| `/etc/htcondor-iri/condor_config` | The HTCondor configuration; `CONDOR_CONFIG` names it. It sets `IRI_TOPOLOGY = REMOTE` and `IRI_LISTEN = :8443`, reads `/etc/htcondor-iri/config.d/`, and keeps the state in `/var/lib/htcondor-iri`. |
| `/etc/htcondor-iri/config.d/` | Empty. Mount the `IRI_*` settings here. |
| `/etc/htcondor-iri/tls/tls.crt`, `tls.key` | Where the image's configuration looks for the TLS key pair (`IRI_TLS_CERTIFICATE_FILE`, `IRI_TLS_KEY_FILE`). Not in the image. |
| `/var/lib/htcondor-iri/` | A volume: `IRI_STATE_DIR`, the issuer keystore `issuer.json`, and the signing key that seals it, `passwords.d/POOL` (`SEC_PASSWORD_DIRECTORY`). |

The server runs as uid and gid 65532 and listens on port 8443. The first start creates the signing key and the keystore on the volume. Keep the volume: without the signing key the server refuses to start with the keystore it sealed.

## Docker

Put the settings of [Off-host](offhost.md#install-and-configure) in `config.d/90-htcondor-iri.conf`, without `IRI_LISTEN` and the TLS lines. The mapfile it names goes in another directory, mounted at `/etc/htcondor-iri/maps`:

```
IRI_AUTH_cilogon_MAPFILE = /etc/htcondor-iri/maps/cilogon.map
```

Every file in `config.d` is read as configuration. With the TLS key pair in `tls/tls.crt` and `tls/tls.key`, readable by uid 65532:

```sh
docker volume create htcondor-iri-state
docker run --rm \
    -v $PWD/config.d:/etc/htcondor-iri/config.d:ro \
    -v $PWD/maps:/etc/htcondor-iri/maps:ro \
    -v $PWD/tls:/etc/htcondor-iri/tls:ro \
    ghcr.io/bbockelm/htcondor-iri:1.2.3 config check
docker run -d --name htcondor-iri --restart unless-stopped -p 443:8443 \
    -v $PWD/config.d:/etc/htcondor-iri/config.d:ro \
    -v $PWD/maps:/etc/htcondor-iri/maps:ro \
    -v $PWD/tls:/etc/htcondor-iri/tls:ro \
    -v htcondor-iri-state:/var/lib/htcondor-iri \
    ghcr.io/bbockelm/htcondor-iri:1.2.3
```

The server logs to its standard error (`docker logs htcondor-iri`). The other commands run the same way, for example the AP's configuration:

```sh
docker exec htcondor-iri htcondor-iri issuer schedd-config
```

The server can run with a read-only root filesystem (`--read-only --tmpfs /tmp`).

### Behind a TLS proxy

To have a proxy or ingress terminate TLS, turn the server's TLS off and trust the proxy's address for `X-Forwarded-*` ([Behind a reverse proxy](configuration.md#behind-a-reverse-proxy)):

```
IRI_TLS_CERTIFICATE_FILE =
IRI_TLS_KEY_FILE =
IRI_TRUSTED_PROXIES = 10.0.0.0/8
```

The AP fetches the issuer's keys over HTTPS, so the proxy must serve `https://iri.example.org/issuer`.

## Kubernetes

A Deployment with one replica, a Service, a ConfigMap with the configuration and the mapfile, a PersistentVolumeClaim for the state, and a TLS secret, `htcondor-iri-tls`, which cert-manager or `kubectl create secret tls` provides:

```yaml
apiVersion: v1
kind: ConfigMap
metadata:
  name: htcondor-iri
data:
  90-htcondor-iri.conf: |
    COLLECTOR_HOST = cm.example.org
    IRI_SCHEDD_NAME = ap.example.org
    IRI_PUBLIC_URL = https://iri.example.org
    IRI_FACILITY_NAME = Example Facility
    IRI_FACILITY_SHORT_NAME = example
    IRI_COMPUTE_RESOURCES = pool
    IRI_FILESYSTEMS = home
    IRI_FILESYSTEM_home_ROOT = /home
    IRI_AUTH_PROVIDERS = cilogon
    IRI_AUTH_cilogon_TYPE = oidc
    IRI_AUTH_cilogon_ISSUER = https://cilogon.org
    IRI_AUTH_cilogon_AUDIENCE = https://iri.example.org
    IRI_AUTH_cilogon_MAPFILE = /etc/htcondor-iri/maps/cilogon.map
  cilogon.map: |
    SCITOKENS "https://cilogon.org,http://cilogon.org/serverA/users/1234" alice
---
apiVersion: v1
kind: PersistentVolumeClaim
metadata:
  name: htcondor-iri-state
spec:
  accessModes: [ ReadWriteOnce ]
  resources:
    requests:
      storage: 1Gi
---
apiVersion: apps/v1
kind: Deployment
metadata:
  name: htcondor-iri
spec:
  replicas: 1
  # One server at a time owns the state volume.
  strategy:
    type: Recreate
  selector:
    matchLabels:
      app: htcondor-iri
  template:
    metadata:
      labels:
        app: htcondor-iri
    spec:
      securityContext:
        runAsNonRoot: true
        runAsUser: 65532
        runAsGroup: 65532
        fsGroup: 65532
        seccompProfile:
          type: RuntimeDefault
      containers:
        - name: htcondor-iri
          image: ghcr.io/bbockelm/htcondor-iri:1.2.3
          ports:
            - name: https
              containerPort: 8443
          securityContext:
            allowPrivilegeEscalation: false
            readOnlyRootFilesystem: true
            capabilities:
              drop: [ ALL ]
          readinessProbe:
            httpGet:
              path: /api/v2/facility
              port: https
              scheme: HTTPS
          livenessProbe:
            tcpSocket:
              port: https
            periodSeconds: 30
          volumeMounts:
            - { name: config, mountPath: /etc/htcondor-iri/config.d, readOnly: true }
            - { name: maps, mountPath: /etc/htcondor-iri/maps, readOnly: true }
            - { name: tls, mountPath: /etc/htcondor-iri/tls, readOnly: true }
            - { name: state, mountPath: /var/lib/htcondor-iri }
            - { name: tmp, mountPath: /tmp }
      volumes:
        - name: config
          configMap:
            name: htcondor-iri
            items: [ { key: 90-htcondor-iri.conf, path: 90-htcondor-iri.conf } ]
        - name: maps
          configMap:
            name: htcondor-iri
            items: [ { key: cilogon.map, path: cilogon.map } ]
        - name: tls
          secret:
            secretName: htcondor-iri-tls
        - name: state
          persistentVolumeClaim:
            claimName: htcondor-iri-state
        - name: tmp
          emptyDir: {}
---
apiVersion: v1
kind: Service
metadata:
  name: htcondor-iri
spec:
  type: LoadBalancer
  selector:
    app: htcondor-iri
  ports:
    - name: https
      port: 443
      targetPort: https
```

- `cm.example.org` stands for the pool's central manager, and the mapfile line for your users' mapping ([Authentication](authentication.md)).
- The configuration and the TLS key pair are read at start. After changing the ConfigMap's configuration or the TLS secret, restart the server: `kubectl rollout restart deployment/htcondor-iri`. A changed mapfile is read again without a restart.
- `fsGroup` makes the volume writable by the server. The keystore and the signing key on it are the server's secrets: back the volume up, and restrict who can read it.
- With `IRI_USER_CREDENTIALS = htcondor-api` ([Grants through htcondor-api](offhost.md#grants-through-htcondor-api)), mount the server's token as a secret at `/etc/htcondor-iri/tokens.d` (the image's `SEC_TOKEN_SYSTEM_DIRECTORY`): `kubectl create secret generic htcondor-iri-token --from-file=htcondor-iri.token`. A replaced secret is read again without a restart. Keep `replicas: 1`.
- With an Ingress or Gateway that terminates TLS in place of the LoadBalancer, set the TLS knobs to nothing and `IRI_TRUSTED_PROXIES` to the ingress's pod network ([Behind a TLS proxy](#behind-a-tls-proxy)), drop the `tls` volume, and probe with `scheme: HTTP`.

Then, as in [Off-host](offhost.md#create-the-issuer):

```sh
kubectl exec deploy/htcondor-iri -- htcondor-iri config check
kubectl exec deploy/htcondor-iri -- htcondor-iri issuer schedd-config
```
