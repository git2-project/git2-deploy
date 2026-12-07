# 0006. The Helm chart

- Status: Proposed
- Date: 2026-12-07

## Context

WBS-13.3 (issue #33, W6 to W7): git2 must install on Kubernetes with one workload per service, so a team can scale the services they need. Acceptance: on a fresh kind cluster, `helm install`, then a sign-in and a `git push` through the gateway work, and scaling one Deployment leaves the others untouched.

What the chart has to carry over from Compose (ADR 0002, `compose/compose.yaml`):

- seven parts: PostgreSQL, Redis, the migrate job, git2 core, the gateway, git-svc, ci-svc;
- the gateway as the only way in (ADR 0004); git-svc's Smart HTTP port 9080 trusts `X-Git2-User-Id` from any caller, so nothing else may reach it;
- one git-svc replica per repositories volume (assumptions.md);
- no service starts on an unmigrated schema (git-svc and ci-svc check it and exit);
- every git2 container non-root, read-only, without capabilities.

Constraints: one chart that works on kind and k3d for the course demo and on a real cluster for a self-hosted team; nothing that costs money; ingress-nginx, the usual default, is retired since March 2026 ([Kubernetes blog, 2025-11-11](https://kubernetes.io/blog/2025/11/11/ingress-nginx-retirement/)).

## Options

**Where PostgreSQL and Redis come from.**

- **A. A small built-in StatefulSet and Deployment, each toggleable** (chosen). One `helm install` gives a working instance on kind; production sets `postgresql.enabled=false` and an external DSN. Cost: two short templates. Fails like a single pod: no failover, which a managed or operator-run database gives.
- **B. External only.** The smallest chart, but every install, the smoke test included, needs a database set up first, and the acceptance step "helm install, then sign in" grows a step.
- **C. A third-party subchart** (Bitnami PostgreSQL and Redis). Less code here, but Bitnami moved its free images to `bitnamilegacy` on 28 August 2025, where they get no updates ([bitnami/containers#83267](https://github.com/bitnami/containers/issues/83267)), so the chart would depend on an image source we do not control, plus their values and upgrade cycle.

**How users reach the gateway.**

- **A. An Ingress only, TLS at the controller.** What issue #33 first named, and every controller reads it (Traefik, HAProxy, Kong, NGINX's own). But the controller takes over what the gateway does in `compose.tls.yaml`: the gateway sees the controller as the client (per-IP limits count one user per controller, and it does not read `X-Forwarded-For` yet), HSTS and the HTTP redirect must be configured in the controller, and its default read timeouts (Traefik: 60 s) cut long pushes. Each install depends on how someone set up their controller.
- **B. Gateway API `HTTPRoute`.** The Kubernetes recommendation after ingress-nginx, with the same trade as A, and the cluster needs the Gateway API CRDs and a controller that implements them; kind and k3d need extra setup for both.
- **C. Both A and B, toggled.** Most flexible, twice the templates and tests, and A's problems twice.
- **D. The gateway's own LoadBalancer Service, TLS at the gateway, Ingress as an option** (chosen). The gateway already terminates TLS, adds HSTS and redirects HTTP (`GATEWAY_TLS_*`, `GATEWAY_HTTP_REDIRECT_PORT`); with `externalTrafficPolicy: Local` the Service keeps the client's address, so the gateway's limits and git2 core's `X-Real-IP` see real users. Works on kind and bare metal as a NodePort. Cost: one address per install, and certificate renewal is a Secret update plus a gateway restart. `expose=ingress` keeps A for clusters that share one address; the guide lists what the controller must do.

**How the schema gets migrated.**

- **A. A Job per release revision, and a `wait-for-migrations` init container in every service** (chosen). The init container uses the migrate image (it has `psql`) and waits until every file in that image's `migrations/` is in `schema_migrations`. `migrate.sh` is idempotent, so the Job runs on every install and upgrade.
- **B. A Helm `pre-install,pre-upgrade` hook Job.** The common pattern, but hooks run before the chart's own resources exist, so the hook would wait for a PostgreSQL that is never created on a first install with the built-in database.
- **C. Let services crash until the schema is there.** No extra container, but the pods loop through CrashLoopBackOff on every install, and readiness says nothing about why.

## Decision

Chart `helm/git2/`:

| Part | Object | Replicas |
|---|---|---|
| gateway | Deployment, Service (LoadBalancer or NodePort; ClusterIP plus Ingress with `expose=ingress`) | values, 1..n |
| git2 core | Deployment, Service | values, 1..n |
| git-svc | StatefulSet with a ReadWriteOnce volume | always 1 |
| ci-svc | Deployment, Service 9090, Service `ci-svc-runner` 9091 | 1 with a `file://` bucket volume, n with `s3://` (the chart refuses n > 1 on `file://`) |
| migrate | Job `<release>-migrate-<revision>` | |
| PostgreSQL, Redis | StatefulSet, Deployment, if enabled | 1 |

- **The render refuses** what would run unsafely or not at all (`templates/validate.yaml`): no `externalURL`, `http://` on a non-loopback host (NFR-04), `https://` without a certificate Secret, the runner port exposed without TLS, a release name over 30 characters (object names would be cut), and service pools that could exceed `postgresql.maxConnections`.
- **Secrets** come from values or from an existing Secret with the keys `postgres-password`, `postgres-dsn`, `jwt-secret`, `ci-secrets-key`. The render fails without them (`required`), like Compose's `${VAR:?}`. The PostgreSQL password must be URL-safe because it goes into the DSN as is.
- **NetworkPolicy** per target: git2 core only from the gateway; git-svc 9080 only from the gateway, 9090 from the gateway, git2 core and ci-svc; PostgreSQL and Redis only from the services that use them; ci-svc 9090 from git2 core and git-svc, 9091 from `ci.runner.cidrs`. The gateway has none, so users (or the Ingress controller) reach it. The policy is always rendered, not a toggle: turning it off would reopen git-svc's 9080 to every pod. `helm test` checks from a pod without a role that git-svc and git2 core are closed, which also tells whether the CNI enforces it. This is stricter than Compose, where every container on the network reaches every port (ADR 0002).
- **`TRUSTED_PROXY_CIDRS`** for git2 core is the pod network: only the gateway can reach git2 core, so only it can set `X-Real-IP` there.
- **Hardening** on every pod we build and on PostgreSQL and Redis: `runAsNonRoot`, a fixed uid, `readOnlyRootFilesystem`, `capabilities.drop: [ALL]`, `allowPrivilegeEscalation: false`, seccomp `RuntimeDefault`, no service account token. `fsGroup` gives the volumes to the service's uid, which replaces Compose's `ci-bucket-init` chown container.
- **Images** keep the names Compose uses; until the image pipeline (WBS-13.4) publishes them, they are built from `images/` and loaded into the cluster (`kind load`) or pushed to a registry.

## Numbers

- Database connections: each Go service pools `POSTGRES_MAX_CONNS` (default 10), the gateway a fixed 4. With rolling updates one extra pod per Deployment: `(git2 + 1) × 10 + (gateway + 1) × 4 + 10 + 5 + (ci + 1) × 10` = 63 at the defaults, against PostgreSQL 18's default `max_connections` of 100. The built-in PostgreSQL is started with 200; the render fails above it.
- Volumes: repositories 20 Gi, PostgreSQL 10 Gi, the CI bucket 10 Gi (defaults, all values). git-svc's `/tmp` is an `emptyDir` capped at 2 Gi for pack building.

## Failure and recovery

| What fails | What happens | Recovery |
|---|---|---|
| migrate Job (bad migration) | Services stay in `wait-for-migrations`; old pods keep serving during an upgrade | Fix the migration, `helm upgrade` (a new Job); or `helm rollback` |
| PostgreSQL pod | Services fail readiness, the gateway's `/readyz` fails, users get 503 | The StatefulSet restarts it on the same volume |
| git-svc pod | Push and clone fail until it is back (one replica) | Restarts on the same volume; the smoke test checks the repository survives |
| Redis pod | Sessions and rate-limit counters reset (nothing durable) | Restarts |
| CNI without NetworkPolicy | Rules silently inactive; git-svc 9080 open to every pod | `helm test` fails; use a CNI that enforces it |
| Certificate expires | Clients refuse the gateway | Update the Secret, restart the gateway |

## Rollout

- `helm install` on a fresh namespace; `helm upgrade` for every change. Each revision runs its own migrate Job; services in the new revision wait for it, old pods keep serving.
- Migrations must stay expand-then-contract: add columns and tables in one release, drop them a release later, so pods of the old revision keep working while the new one rolls out.
- A new migrate image tag changes the pod template of every service (its init container), so an upgrade with new migrations restarts git-svc too; with one replica that is a short push and clone outage.
- Undo: `helm rollback <release> <revision>` restores the templates. It does not undo applied migrations, which is why they are additive.
- With Argo CD or another tool that renders with `helm template`, `.Release.Revision` is always 1, so the migrate Job name does not change; such a setup needs a sync hook instead.

## Consequences

- `tests/helm/render_test.go` checks the rendered chart on every `go test ./...`: the gateway is the only way in, in both modes; TLS at the gateway; hardening on every container; git-svc at one replica; every service waits for migrations and the wait fails closed; the trusting ports are open to the gateway only; every refused render. `tests/helm/helm_smoke.sh` runs the acceptance on kind: install with no restarts, HSTS and the redirect, sign-in, push and clone, the client address git2 core sees, scaling git2 core, `helm test`, `helm upgrade` with a second migrate Job, a git-svc restart that keeps the repository.
- With `expose=ingress` the gateway sees the controller's address as the client, so its per-IP limits count everyone behind one controller as one. Reading `X-Forwarded-For` from a trusted controller is a gateway change (Open).
- git-svc's 9080 trusts `X-Git2-User-Id` from the network; the NetworkPolicy is its only protection here. git-svc authenticating the gateway is a git2-codeplane change (Open).
- With an external database the migrate Job and the wait checks pass the DSN, password included, on the command line; the process list is the pod's own (Open: pass it as `PGPASSWORD` only).
- The built-in PostgreSQL is a single pod with no backups of its own; backup-svc (WBS-12) covers it once it joins the chart.

## Revisit when

- backup-svc has an image: add it, with BundleService on git-svc's backup port (git2-codeplane#39) opened only to it.
- A user asks for Gateway API: add an `HTTPRoute` template beside the Ingress.
- The gateway reads `X-Forwarded-For` from trusted proxies: `expose=ingress` then keeps client addresses too.
- git-svc can share storage between replicas: lift the one-replica rule.
