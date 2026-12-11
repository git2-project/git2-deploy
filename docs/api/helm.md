# Helm chart

`helm/git2/` installs git2 on Kubernetes, one workload per service, with the gateway as the only way in. Why each choice: [ADR 0006](../decisions/0006-helm-chart.md). The single-machine install is Compose ([compose.md](compose.md)); both pass the services the same settings.

## Install

```bash
kubectl create namespace git2
kubectl -n git2 create secret tls git2-tls --cert fullchain.pem --key privkey.pem
helm install git2 ./helm/git2 -n git2 \
  --set externalURL=https://git.example.com \
  --set gateway.tls.secretName=git2-tls \
  --set podCIDR=10.42.0.0/16 \
  --set secrets.postgresPassword=$(openssl rand -hex 24) \
  --set secrets.jwtSecret=$(openssl rand -hex 32) \
  --set secrets.ciSecretsKey=$(openssl rand -base64 32)
```

The gateway gets its own `LoadBalancer` Service (443, and 80 for the redirect to HTTPS) and terminates TLS itself, as in `compose.tls.yaml`: HSTS, the HTTP redirect and the client's real address (`externalTrafficPolicy: Local`) come with it. Point DNS at the Service's address. Without a load balancer (kind, bare metal without MetalLB) set `gateway.service.type=NodePort`. The gateway reads the certificate at start: restart it after a renewal (`kubectl rollout restart deploy/<release>-gateway`).

Keep the three secrets: the database password applies only when its volume is first created, and every CI secret is encrypted with `ciSecretsKey`. Or create a Secret yourself with the keys `postgres-password`, `postgres-dsn`, `jwt-secret` and `ci-secrets-key`, and pass `--set secrets.existingSecret=<name>`. The render stops without them.

Scale with the values (`git2.replicas`, `gateway.replicas`, `ci.replicas`) and `helm upgrade`. After a `kubectl scale`, kubectl owns the replica count under Helm 4's server-side apply, and the next `helm upgrade` stops with a conflict on `.spec.replicas`; pass `--force-conflicts` to return it to the chart's value.

`helm upgrade` runs a new migrate Job (`<release>-migrate-<revision>`); every service waits in its `wait-for-migrations` init container until the schema in its migrate image is applied.

## Behind an Ingress instead

`--set expose=ingress` puts the gateway behind a ClusterIP Service and an Ingress (`ingress.className`, `.host`, `.tlsSecret`, `.annotations`); TLS ends at the controller. The controller then does what the gateway did, so set it up for that:

- no read or idle timeout on the git2 route (Traefik: entry point `transport.respondingTimeouts.readTimeout=0`): a large push streams for minutes;
- serve HTTPS only and redirect HTTP (Traefik: the route on `websecure`, a `redirectScheme` middleware);
- add HSTS (Traefik: a `headers` middleware with `stsSeconds`); the gateway adds it only when it does TLS itself.

The gateway then sees the controller as the client (Known limits).

## What runs

| Part | Object | Ports | Scales |
|---|---|---|---|
| gateway | Deployment, Service (LoadBalancer or NodePort; ClusterIP plus Ingress with `expose=ingress`) | 443 → 8443, 80 → 8080 (redirect) | `gateway.replicas` |
| git2 core | Deployment, Service | 8080 | `git2.replicas` |
| git-svc | StatefulSet, volume `repositories` | 9090 gRPC, 9080 Smart HTTP | always 1 |
| ci-svc | Deployment, Services `ci-svc` and `ci-svc-runner` | 9090, 9091 | `ci.replicas` (more than 1 needs an `s3://` bucket) |
| migrate | Job per revision | | |
| PostgreSQL | StatefulSet, if `postgresql.enabled` | 5432 | 1 |
| Redis | Deployment, if `redis.enabled` | 6379 | 1 |

## Values

| Value | Default | What it does |
|---|---|---|
| `externalURL` | (required) | The address users type. Clone URLs and the redirect use it. `https://`; `http://` only on a loopback host. |
| `expose` | `loadBalancer` | `loadBalancer`: the gateway's own Service, TLS at the gateway. `ingress`: see above. |
| `gateway.tls.secretName` | empty | A `kubernetes.io/tls` Secret; required with an `https://` externalURL. |
| `gateway.service.type`, `.externalTrafficPolicy`, `.nodePorts` | `LoadBalancer`, `Local` | `NodePort` where there is no load balancer. `Local` keeps the client's address. |
| `images.<name>.repository`, `.tag` | `ghcr.io/git2-project/...:dev`, ci-svc `0.5.0` | The images, with the names Compose uses. |
| `secrets.*` | (required) | See Install. |
| `postgresql.enabled` | `true` | A single-pod PostgreSQL 18. Off: set `postgresql.externalDSN`. |
| `postgresql.maxConnections` | `200` | The render stops if the services' pools could need more (below). |
| `redis.enabled` | `true` | Redis without persistence. Off: set `redis.externalAddr`. |
| `podCIDR` | `10.244.0.0/16` | git2 core believes `X-Real-IP` from these addresses (B-02). kind 10.244.0.0/16, k3s and k3d 10.42.0.0/16. |
| `git2.dbPool`, `gitSvc.dbPool`, `ci.dbPool` | `10` | Database connections per pod (`POSTGRES_MAX_CONNS`). |
| `ci.enabled` | `true` | ci-svc, and git2 core's `CI_SVC_GRPC_ADDR=<release>-ci-svc:9090` for Dash's pipeline pages. Off: git-svc keeps its events in the outbox. |
| `ci.bucketURL` | `file:///var/lib/git2/bucket` | Artifacts. `file://` mounts a volume (kept on uninstall); `s3://` with credentials from `ci.extraEnvFrom`; prefix, lifecycle rule and credentials in [snapshot-format.md](snapshot-format.md#ci-svc-in-the-same-bucket). |
| `ci.runner.service.type` | `ClusterIP` | The runner port for build hosts: `LoadBalancer` or `NodePort` to expose it, only with `ci.runner.tlsSecret`. |
| `ci.runner.cidrs` | `[0.0.0.0/0]` | Who may reach 9091. Set the build hosts' addresses. An empty list stops the render: the rule would admit every source. |
| `*.resources`, `*.storage`, `*.storageClass` | empty, sizes | Requests, limits and volumes. |

Connection budget, checked at render time with the built-in database: `(git2.replicas + 1) × git2.dbPool + (gateway.replicas + 1) × 4 + gitSvc.dbPool + 5 + (ci.replicas + 1) × ci.dbPool` must fit `postgresql.maxConnections` (the `+ 1` is the extra pod during a rolling update, 4 the gateway's fixed pool, 5 the migrate Job and the wait checks). The defaults need 63 of 200.

## Who may call whom

The NetworkPolicy is always on; a pod accepts only:

| To | Port | From |
|---|---|---|
| gateway | 8443, 8080 | anyone |
| git2 core | 8080 | gateway |
| git-svc | 9080 | gateway only (it trusts `X-Git2-User-Id`) |
| git-svc | 9090 | gateway, git2 core, ci-svc |
| ci-svc | 9090 | git2 core, git-svc |
| ci-svc | 9091 | `ci.runner.cidrs` |
| PostgreSQL | 5432 | the services and the migrate Job |
| Redis | 6379 | gateway, git2 core, ci-svc |

The cluster's CNI must enforce NetworkPolicy, or these rules do nothing: `helm test <release>` checks it, from a pod without a role that must not reach git-svc or git2 core.

## Building the images

Until the image pipeline (WBS-13.4) publishes them, build from source checkouts and load them into the cluster:

```bash
docker build -t ghcr.io/git2-project/git2:dev            --build-context src=../git2 images/git2
docker build -t ghcr.io/git2-project/git2-gateway:dev    --build-context src=../git2 images/gateway
docker build -t ghcr.io/git2-project/git2-migrate:dev    --build-context src=../git2 images/migrate
docker build -t ghcr.io/git2-project/git-svc:dev         --build-context src=../git2-codeplane images/git-svc
kind load docker-image ghcr.io/git2-project/git2:dev ...   # or push to your registry
```

ci-svc comes from git2-runner's image (ADR 0005).

## Checks

- `go test ./tests/helm/` renders the chart and checks its promises (needs `helm`).
- `make helm-smoke` runs `tests/helm/helm_smoke.sh`: a kind cluster, `helm install` with TLS at the gateway on a NodePort, no restarts, HSTS and the redirect, sign-in, push and clone, the client address git2 core sees, scaling git2 core, `helm test`, `helm upgrade`. It deletes the cluster at the end.

## Known limits

- With `expose=ingress` the gateway sees the controller as the client, so per-IP limits share one bucket per controller; the gateway does not read `X-Forwarded-For` yet.
- A LoadBalancer Service per install: on a cloud each costs an address. Several installs behind one address need `expose=ingress`.
- The built-in PostgreSQL is one pod without failover; use an external database in production.
- backup-svc is not in the chart yet.
