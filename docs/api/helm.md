# Helm chart

`helm/git2/` installs git2 on Kubernetes, one workload per service, with the gateway as the only Ingress. Why each choice: [ADR 0006](../decisions/0006-helm-chart.md). The single-machine install is Compose ([compose.md](compose.md)); both pass the services the same settings.

## Install

```bash
helm install git2 ./helm/git2 -n git2 --create-namespace \
  --set externalURL=https://git.example.com \
  --set ingress.host=git.example.com --set ingress.className=traefik \
  --set ingress.tlsSecret=git2-tls \
  --set secrets.postgresPassword=$(openssl rand -hex 24) \
  --set secrets.jwtSecret=$(openssl rand -hex 32) \
  --set secrets.ciSecretsKey=$(openssl rand -base64 32)
```

Keep the three secrets: the database password applies only when its volume is first created, and every CI secret is encrypted with `ciSecretsKey`. Or create a Secret yourself with the keys `postgres-password`, `postgres-dsn`, `jwt-secret` and `ci-secrets-key`, and pass `--set secrets.existingSecret=<name>`. The render stops without them.

Scale with the values (`git2.replicas`, `gateway.replicas`, `ci.replicas`) and `helm upgrade`. After a `kubectl scale`, kubectl owns the replica count under Helm 4's server-side apply, and the next `helm upgrade` stops with a conflict on `.spec.replicas`; pass `--force-conflicts` to return it to the chart's value.

`helm upgrade` runs a new migrate Job (`<release>-migrate-<revision>`); every service waits in its `wait-for-migrations` init container until the schema in its migrate image is applied.

## What runs

| Part | Object | Ports | Scales |
|---|---|---|---|
| gateway | Deployment, Service, Ingress | 80 → 8000 | `gateway.replicas` |
| git2 core | Deployment, Service | 8080 | `git2.replicas` |
| git-svc | StatefulSet, volume `repositories` | 9090 gRPC, 9080 Smart HTTP | always 1 |
| ci-svc | Deployment, Services `ci-svc` and `ci-svc-runner` | 9090, 9091 | `ci.replicas` (more than 1 needs an `s3://` bucket) |
| migrate | Job per revision | | |
| PostgreSQL | StatefulSet, if `postgresql.enabled` | 5432 | 1 |
| Redis | Deployment, if `redis.enabled` | 6379 | 1 |

## Values

| Value | Default | What it does |
|---|---|---|
| `externalURL` | (required) | The address users type. Clone URLs are built from it. |
| `images.<name>.repository`, `.tag` | `ghcr.io/git2-project/...:dev`, ci-svc `sha-95e6ae8` | The images, with the names Compose uses. |
| `secrets.*` | (required) | See Install. |
| `postgresql.enabled` | `true` | A single-pod PostgreSQL 18. Off: set `postgresql.externalDSN`. |
| `redis.enabled` | `true` | Redis without persistence. Off: set `redis.externalAddr`. |
| `podCIDR` | `10.244.0.0/16` | git2 core believes `X-Real-IP` from these addresses (B-02). Set your cluster's pod range. |
| `ingress.className`, `.host`, `.tlsSecret`, `.annotations` | empty | The Ingress for the gateway. TLS ends at the controller. |
| `ci.enabled` | `true` | ci-svc. Off: git-svc keeps its events in the outbox. |
| `ci.bucketURL` | `file:///var/lib/git2/bucket` | Artifacts. `file://` mounts a volume; `s3://` with credentials from `ci.extraEnvFrom`. |
| `ci.runner.service.type` | `ClusterIP` | The runner port for build hosts: `LoadBalancer` or `NodePort` to expose it. |
| `ci.runner.tlsSecret` | empty | A `kubernetes.io/tls` Secret for 9091. Expose 9091 beyond the cluster only with it. |
| `ci.runnerCIDRs` | `[0.0.0.0/0]` | Who may reach 9091 under the NetworkPolicy. Set the build hosts' addresses. |
| `networkPolicy.enabled` | `true` | Who may call whom (below). |
| `*.resources`, `*.storage`, `*.storageClass` | empty, sizes | Requests, limits and volumes. |

## Who may call whom

With `networkPolicy.enabled`, a pod accepts only:

| To | Port | From |
|---|---|---|
| gateway | 8000 | anyone (the Ingress controller) |
| git2 core | 8080 | gateway |
| git-svc | 9080 | gateway only (it trusts `X-Git2-User-Id`) |
| git-svc | 9090 | gateway, git2 core, ci-svc |
| ci-svc | 9090 | git2 core, git-svc |
| ci-svc | 9091 | `ci.runnerCIDRs` |
| PostgreSQL | 5432 | the services and the migrate Job |
| Redis | 6379 | gateway, git2 core, ci-svc |

The cluster's CNI must enforce NetworkPolicy, or these rules do nothing.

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
- `make helm-smoke` runs `tests/helm/helm_smoke.sh`: a kind cluster with Traefik, `helm install`, sign-in, push and clone through the Ingress, scaling git2 core, the NetworkPolicy, `helm upgrade`. It deletes the cluster at the end.

## Known limits

- The gateway sees the Ingress controller as the client, so per-IP limits share one bucket per controller.
- The built-in PostgreSQL is one pod without failover; use an external database in production.
- backup-svc is not in the chart yet.
