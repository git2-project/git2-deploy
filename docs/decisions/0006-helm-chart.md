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
- **C. A third-party subchart** (Bitnami PostgreSQL and Redis). Less code here, but Bitnami moved its free images to a legacy repository in 2025, so the chart would depend on an image source we do not control, plus their values and upgrade cycle.

**How users reach the gateway.**

- **A. An Ingress with a configurable class** (chosen). What issue #33 asks for, and every controller still reads it (Traefik, HAProxy, Kong, NGINX's own). Tested on kind with Traefik.
- **B. Gateway API `HTTPRoute`.** The Kubernetes recommendation after ingress-nginx, but the cluster needs the Gateway API CRDs and a controller that implements them; kind and k3d need extra setup for both.
- **C. Both, toggled.** Most flexible, twice the templates and tests. `HTTPRoute` can be added when a user asks.

**How the schema gets migrated.**

- **A. A Job per release revision, and a `wait-for-migrations` init container in every service** (chosen). The init container uses the migrate image (it has `psql`) and waits until every file in that image's `migrations/` is in `schema_migrations`. `migrate.sh` is idempotent, so the Job runs on every install and upgrade.
- **B. A Helm `pre-install,pre-upgrade` hook Job.** The common pattern, but hooks run before the chart's own resources exist, so the hook would wait for a PostgreSQL that is never created on a first install with the built-in database.
- **C. Let services crash until the schema is there.** No extra container, but the pods loop through CrashLoopBackOff on every install, and readiness says nothing about why.

## Decision

Chart `helm/git2/`:

| Part | Object | Replicas |
|---|---|---|
| gateway | Deployment, Service (ClusterIP), Ingress | values, 1..n |
| git2 core | Deployment, Service | values, 1..n |
| git-svc | StatefulSet with a ReadWriteOnce volume | always 1 |
| ci-svc | Deployment, Service 9090, Service `ci-svc-runner` 9091 | 1 with a `file://` bucket volume, n with `s3://` (the chart refuses n > 1 on `file://`) |
| migrate | Job `<release>-migrate-<revision>` | |
| PostgreSQL, Redis | StatefulSet, Deployment, if enabled | 1 |

- **Secrets** come from values or from an existing Secret with the keys `postgres-password`, `postgres-dsn`, `jwt-secret`, `ci-secrets-key`. The render fails without them (`required`), like Compose's `${VAR:?}`. The PostgreSQL password must be URL-safe because it goes into the DSN as is.
- **NetworkPolicy** per target: git2 core only from the gateway; git-svc 9080 only from the gateway, 9090 from the gateway, git2 core and ci-svc; PostgreSQL and Redis only from the services that use them; ci-svc 9090 from git2 core and git-svc, 9091 from `ci.runnerCIDRs`. The gateway has none, so the Ingress controller in its own namespace reaches it. This is stricter than Compose, where every container on the network reaches every port (ADR 0002).
- **`TRUSTED_PROXY_CIDRS`** for git2 core is the pod network: only the gateway can reach git2 core, so only it can set `X-Real-IP` there.
- **Hardening** on every pod we build and on PostgreSQL and Redis: `runAsNonRoot`, a fixed uid, `readOnlyRootFilesystem`, `capabilities.drop: [ALL]`, `allowPrivilegeEscalation: false`, seccomp `RuntimeDefault`, no service account token. `fsGroup` gives the volumes to the service's uid, which replaces Compose's `ci-bucket-init` chown container.
- **Images** keep the names Compose uses; until the image pipeline (WBS-13.4) publishes them, they are built from `images/` and loaded into the cluster (`kind load`) or pushed to a registry.

## Consequences

- `tests/helm/render_test.go` checks the rendered chart on every `go test ./...` (only one Ingress, hardening on every container, git-svc at one replica, every service waits for migrations, 9080 open to the gateway only, render refuses without secrets). `tests/helm/helm_smoke.sh` runs the acceptance on kind: install, sign-in, push and clone, scaling git2 core, a pod without a role refused by the NetworkPolicy, `helm upgrade` with a second migrate Job, a git-svc restart that keeps the repository.
- The gateway sees the Ingress controller's address as the client, so its per-IP limits count all users behind one controller as one. The gateway does not read `X-Forwarded-For` yet; that is a gateway change (Open).
- The migrate Job applies the full DSN from the Secret. In Compose the password stays out of the process list on the host (ADR 0002); in a pod the process list is the pod's own.
- The built-in PostgreSQL is a single pod with no backups of its own; backup-svc (WBS-12) covers it once it joins the chart.
- The NetworkPolicy needs a CNI that enforces it. kind's default CNI does (the smoke test proves it); on a cluster whose CNI ignores policies, the rules are silently inactive.

## Revisit when

- backup-svc has an image: add it, with BundleService on git-svc's backup port (git2-codeplane#39) opened only to it.
- A user asks for Gateway API: add an `HTTPRoute` template beside the Ingress.
- git-svc can share storage between replicas: lift the one-replica rule.
