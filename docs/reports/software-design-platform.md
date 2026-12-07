# Software Design Report: Platform & Backup lane

The Platform & Backup lane's section of the Software Design Report (WBS-18.6, due 7 Dec 2026). Author: Ceyda Akın (Platform & Backup owner). Editor: Abdullah Akcan. It describes the design **as built** in git2-deploy and in git2's `gateway/` on 7 Dec 2026, and marks what is still in review or to build. The requirements it meets are FR-02, FR-03, FR-05, FR-70 to FR-82, FR-99, FR-100, NFR-04, NFR-05, NFR-15, NFR-21, NFR-23 to NFR-26 and NFR-35, and UC-01, UC-02, UC-09, UC-11, UC-25 and UC-26 of the Requirements Specification.

Headings are numbered from 1 here; the editor renumbers them into the report.

## 1. Purpose and scope

The lane owns how git2 is reached, installed, upgraded and brought back after a loss:

- the **gateway**, the one public entry point: TLS, routing, the sign-in check, Git over HTTPS;
- **packaging**: one image per service, the Compose stack for a single host, `git2ctl install` and `upgrade`, and the Helm chart for Kubernetes;
- **backup-svc** and **restore**: encrypted snapshots of the whole instance in a bucket, and `git2ctl restore` onto a new server.

| WBS | Item | State on 7 Dec |
|---|---|---|
| 1.1 | Contracts v0: gateway contract, `backup.v1` | Done (git2-deploy#3, #10) |
| 1.2 | Gateway: TLS, routes, sign-in, Git over HTTPS | Done (git2#21, #24, #25, #58) |
| 13.1 | Dockerfiles and Compose | Done (git2-deploy#2, #9, #21) |
| 13.2 | `git2ctl install`, `upgrade` | Done (git2-deploy#17, #22) |
| 12.1 | Encrypted snapshot: write and verify | Done as a library (git2-deploy#24); the service around it comes with 12.3 |
| 1.4 | Redis rate limits and cached reads | To build (git2-deploy#32) |
| 12.2 | Bucket drivers and the nightly schedule | In progress (git2-deploy#31) |
| 13.3 | Helm chart | In review (git2-deploy#33) |
| 12.3 | Restore to a fresh server | W7–W8, M4 demo on 18 Dec |

Out of scope: the services behind the gateway (other lanes), the backup screens in the Console (Admin lane, through admin-api), and the image pipeline that publishes images (WBS-13.4, Pipelines lane).

## 2. Architecture

### 2.1 Components

```mermaid
flowchart LR
  user(["browser, git client"])
  subgraph instance["git2 instance (Compose or Kubernetes)"]
    gw["gateway<br/>:443 TLS, :80 redirect"]
    core["git2 core<br/>auth-svc, dash-api, admin-api"]
    gitsvc["git-svc<br/>:9080 Smart HTTP, :9090 gRPC"]
    ci["ci-svc"]
    backup["backup-svc"]
    pg[("PostgreSQL")]
    redis[("Redis<br/>no persistence")]
    migrate["migrate<br/>(one-shot)"]
  end
  bucket[("bucket<br/>S3-compatible or disk")]
  op(["operator"]) -- "git2ctl install, upgrade, restore" --> instance
  user -- HTTPS --> gw
  gw -- "/api/*, X-Real-IP" --> core
  gw -- "/owner/repo.git, X-Git2-User-Id" --> gitsvc
  gw -- "FindRepository" --> gitsvc
  gw -. "revoked, disabled, sign-in limits" .-> redis
  core --> pg
  gitsvc --> pg
  ci --> pg
  migrate --> pg
  backup -- "pg_dump" --> pg
  backup -- "one bundle per repository" --> gitsvc
  backup -- "snapshot" --> bucket
  op -. "restore reads" .-> bucket
```

| Component | Responsibility | State it holds |
|---|---|---|
| gateway | Terminates TLS, adds HSTS, redirects HTTP; checks the access token on `/api/*` and Git credentials on `*.git`; strips client-sent trusted headers and sets `X-Real-IP`, `X-Git2-User-Id`; serves both web apps | None. Failure counters in Redis |
| migrate | Applies git2's `migrations/` with git2's `migrate.sh`, then exits; every service waits for it | `schema_migrations` |
| backup-svc | Takes a snapshot on a schedule or on request, keeps the newest N, reports them to admin-api | Its rows in schema `backup_svc`; the archives in the bucket |
| `git2ctl` | Installs, upgrades and restores one instance on a Docker host | `git2.yaml` and `.env` (0600) |
| Helm chart | The same services on Kubernetes, one workload each | Kubernetes objects |

### 2.2 Why the gateway is its own process

The services behind it trust headers: git-svc's Smart HTTP port takes the user from `X-Git2-User-Id`, git2 core takes the client address from `X-Real-IP`. Something must be the single place that strips what a client sent and sets those headers, and that place must also stream large pushes with no timeout while keeping a 30 s timeout on the API. A separate gateway process (ADR 0004) gives one public port, its own limits per route, and lets git2 core scale on its own. It reuses auth-svc's code (`authsvc.RequireAuth`, `authsvc.Credentials`), so the sign-in rules exist once.

### 2.3 Two ways to run it

| | Compose (one host) | Helm (Kubernetes) |
|---|---|---|
| Entry | the gateway publishes 443 and 80; nothing else is published | the gateway's own LoadBalancer Service, TLS at the gateway; an Ingress as an option |
| Start order | health checks, `depends_on`, `service_completed_successfully` on migrate | a migrate Job per revision; every service waits in a `wait-for-migrations` init container |
| Who may call whom | one network; ports are internal | a NetworkPolicy per target; `helm test` proves it |
| Install | `git2ctl install --url https://host --tls-dir dir` | `helm install` with a TLS Secret |
| Scale | one of each | git2 core, the gateway and ci-svc by replicas; git-svc stays at one per volume |

### 2.4 Main design decisions

ADR numbers are git2-deploy's (`docs/decisions/`).

| ADR | Decision | Main reason |
|---|---|---|
| 0001 | Every image recipe lives in git2-deploy and builds from the source repos as a named context | One place for images and their hardening; a source repo needs no Dockerfile |
| 0002 | Compose: PostgreSQL 18, Redis without persistence, a one-shot migrate service, hardening on every container | Redis holds nothing durable by rule, so nothing in it needs backing up; no service ever starts on an old schema |
| 0003 | backup-svc and its contract live in git2-deploy | The snapshot writer and `git2ctl restore` read the same format, so it changes in one PR |
| 0004 | The gateway is its own process, the only public port | One place sets trusted headers; per-route timeouts; core scales alone |
| 0005 | ci-svc comes from git2-runner's image, pinned by commit | The Pipelines lane owns and publishes it |
| 0006 | Helm: built-in toggleable PostgreSQL and Redis, the gateway's own LoadBalancer with TLS, a migrate Job per revision, an always-on NetworkPolicy | Real client addresses and HSTS without depending on an Ingress controller; git-svc's 9080 is closed to everyone but the gateway (in review) |

## 3. Data design

The lane keeps very little state of its own. Users, repositories and pipelines belong to other lanes; the gateway reads them, it does not store them.

### 3.1 Schema `backup_svc`

Designed from `backup.v1`; the migration (`migrations/NNN_backup_*.sql` in git2) comes with the service in 12.3.

```mermaid
erDiagram
  backup_settings ||--o{ snapshots : "schedules"
  snapshots ||--o{ outbox : "SnapshotFinished, SnapshotDeleted"
  backup_settings {
    int id PK "always 1"
    text schedule "cron, UTC"
    int retention_count "1..365"
    uuid updated_by_user_id
    timestamptz updated_at
  }
  snapshots {
    uuid id PK
    text state "PENDING, RUNNING, SUCCEEDED, FAILED"
    text trigger "MANUAL, SCHEDULED"
    uuid request_id UK "idempotent CreateSnapshot"
    uuid requested_by_user_id
    bigint size_bytes
    int repository_count
    text git2_version
    text recipient "age public key"
    text failure_reason "no secrets"
    timestamptz created_at
    timestamptz finished_at
  }
  outbox {
    uuid event_id PK
    text type "backup.v1.*"
    jsonb payload
    timestamptz created_at
    timestamptz delivered_at
  }
```

A partial unique index on `snapshots` where the state is `PENDING` or `RUNNING` keeps at most one snapshot in flight; a second `CreateSnapshot` gets `ABORTED`. The target bucket, its credentials and the age recipient are **not** in the database: they are in `git2.yaml`, so a restore needs only the bucket and the private key, and admin-api can never read bucket credentials.

### 3.2 The snapshot

`docs/api/snapshot-format.md`, format version 1:

```
backups/<UTC time>_<snapshot-id>/
  snapshot.tar.zst.age   tar, zstd, age-encrypted:
                           database/git2.dump        pg_dump --format=custom, every schema
                           repositories/<id>.bundle  one Git bundle per repository
                           config/git2.yaml
                           secrets/                  JWT key, ci-svc secrets key, ...
                           manifest.json             size and sha256 of every file, written last
  snapshot.json          plain index: archive size and sha256, no secrets
backups/latest           key of the newest succeeded snapshot, written last
```

`snapshot.json` and `latest` are written only after the archive upload finishes, so a half-written snapshot is never restored.

### 3.3 Redis keys the gateway reads

| Key | Written by | Meaning |
|---|---|---|
| `revoked:<jti>` | auth-svc on sign-out | the access token is revoked until it expires |
| `disabled:<uid>` | auth-svc when a user is disabled | tokens issued before this time are refused |
| sign-in failure counters | gateway | 30 failures per IP or 100 per username in 10 min block Git sign-in |

## 4. Interface design

| Interface | Provider | Clients | Notes |
|---|---|---|---|
| Public HTTPS: `/api/*`, `/<owner>/<repo>.git/*`, `/admin/*`, `/*` | gateway | browsers, git, the CLI and TUI | Gateway contract v0.1 (`docs/api/gateway.md`) |
| Headers to upstreams: `X-Real-IP`, `X-Request-Id`, `X-Git2-User-Id` | gateway | git2 core, git-svc | Client-sent `X-Git2-*`, `X-Real-IP` and `X-Forwarded-*` are always stripped |
| `backup.v1.BackupService` (gRPC) | backup-svc | admin-api | `CreateSnapshot` (idempotent by `request_id`), `GetSnapshot`, `ListSnapshots`, `DeleteSnapshot`, `Get/UpdateBackupSettings` |
| `backup.v1` events | backup-svc outbox | admin-api's audit log | `SnapshotFinished`, `SnapshotDeleted`, `BackupSettingsChanged`, at least once |
| Snapshot format v1 | backup-svc writes | `git2ctl restore` reads | No RPC: a restore works with no instance running |
| `git2ctl install`, `upgrade`, `restore` | git2ctl | operators | `docs/api/git2ctl.md` |
| Helm values | the chart | operators | `docs/api/helm.md` (in review) |

**Error rules.** The gateway answers `401` for a missing, expired or revoked token, before git2 core sees the request; `404` for a repository the signed-in user may not see, never `403`, so names do not leak; `429` with `Retry-After` when sign-in is blocked; `503` when an upstream, the database or Redis cannot answer, never `401`. The API token checks fail open on a Redis fault (signature and expiry are still checked; agreed in git2#14). backup-svc does no authorization of its own: admin-api checks for an instance admin and passes the user's ID.

## 5. Dynamic behaviour

### 5.1 A push through the gateway

```mermaid
sequenceDiagram
  actor Dev as git client
  participant GW as gateway
  participant R as Redis
  participant A as auth-svc users
  participant G as git-svc
  Dev->>GW: GET /deniz/api.git/info/refs?service=git-receive-pack
  GW-->>Dev: 401, WWW-Authenticate Basic
  Dev->>GW: same, with username and password
  GW->>R: sign-in blocked?
  alt blocked
    GW-->>Dev: 429, Retry-After
  else
    GW->>A: Credentials.Check (bcrypt)
    alt wrong or disabled
      GW->>R: count the failure
      GW-->>Dev: 401
    else owner is someone else
      GW-->>Dev: 404
    else
      GW->>G: FindRepository(owner, name)
      GW->>G: /<repo-id>.git/..., X-Git2-User-Id, streamed, no timeout
      G-->>Dev: refs, then the pack result
    end
  end
```

A stalled stream is cut after 5 minutes without a byte (git2#58), so a dead client cannot hold a connection forever.

### 5.2 Install and upgrade

`git2ctl install` checks before it writes anything: Docker and Compose versions, no leftover containers or volumes of the project, the TLS files, free ports, and an `https://` URL (plain HTTP only on loopback, NFR-04). Then it writes `git2.yaml` and `.env` with new random secrets (0600), runs `compose up`, and waits until the gateway answers `/readyz` and git2 core answers `/api/auth/me` with 401. A failed check names the missing prerequisite and leaves nothing behind. `git2ctl upgrade` builds from the next pinned sources (a pull, once WBS-13.4 publishes images); the migrate service applies new migrations before any service starts. Migrations are additive (expand, then contract a release later), so the previous release still runs on the new schema during the switch.

### 5.3 Snapshot and restore

```mermaid
sequenceDiagram
  participant S as backup-svc
  participant PG as PostgreSQL
  participant G as git-svc
  participant B as bucket
  participant C as git2ctl restore
  S->>PG: snapshot PENDING, then RUNNING
  S->>PG: pg_dump, one repeatable-read transaction
  S->>G: one bundle per repository
  S->>S: manifest (sha256 per file), tar, zstd, age to the recipient
  S->>B: snapshot.tar.zst.age, then snapshot.json, then latest
  S->>PG: SUCCEEDED, outbox SnapshotFinished
  Note over C,B: later, on a new server
  C->>B: latest, snapshot.json
  C->>C: check the archive sha256, decrypt with the private key, check every manifest entry
  C->>C: only then: restore the database, then the repositories, config and secrets
```

The database is dumped before the repositories. A repository created in between has no row, and git-svc's sweeper removes it after a restore; the other order would leave rows that point at missing repositories (FR-71).

### 5.4 A snapshot's states

```mermaid
stateDiagram-v2
  [*] --> PENDING: CreateSnapshot or schedule
  PENDING --> RUNNING: no other snapshot in flight
  RUNNING --> SUCCEEDED: archive, snapshot.json and latest written
  RUNNING --> FAILED: any step fails (failure_reason, no secrets)
  SUCCEEDED --> [*]: deleted by an admin or by retention
  FAILED --> [*]: deleted by an admin or by retention
```

Lowering the retention deletes old snapshots only after the next one reaches `SUCCEEDED` (FR-100), so a broken bucket never leaves the instance with no snapshot at all.

### 5.5 Failure and recovery

| What fails | What happens | Recovery |
|---|---|---|
| Redis is down or emptied | API tokens still checked for signature and expiry; a revoked token works until it expires (15 min). Git sign-in answers 503. Rate-limit counters reset | Redis restarts; nothing is lost because nothing durable is in it |
| A migration fails | Services stay waiting for the schema; during an upgrade the old ones keep serving | Fix the migration and upgrade again, or roll back |
| git-svc restarts | Push and clone fail until it is back (one replica per volume) | Same volume, same repositories; the Helm smoke test checks this |
| The gateway's certificate expires | Clients refuse the connection | Replace the files or the Secret, restart the gateway |
| A snapshot fails half-way | No `snapshot.json`, `latest` unchanged; the snapshot is `FAILED` with a reason | The next run; retention keeps older snapshots |
| A damaged archive in the bucket | `git2ctl restore` stops at the sha256 check, before decrypting or writing | Restore an older snapshot |
| The server is lost | | `git2ctl restore <bucket>/latest` on a new server with the age private key (M4) |

## 6. Quality attributes

| Attribute | How the design meets it |
|---|---|
| Security | One public port. HTTPS only off loopback, with HSTS and a 308 redirect (NFR-04). Trusted headers set only by the gateway; git2 core believes `X-Real-IP` only from trusted addresses (B-02). Every container non-root, read-only, no capabilities. Snapshots are age-encrypted; the private key never touches the instance. Secrets are generated at install, 0600, and out of process arguments |
| Reliability | No service starts on an old schema. Redis holds nothing durable. Snapshots are checked file by file before a restore writes anything; a weekly restore test (NFR-23) is planned with 12.3 |
| Scalability | git2 core, the gateway and ci-svc scale by replicas in Helm, each on its own; the chart refuses pool sizes PostgreSQL cannot serve |
| Operability | One command to install, upgrade and restore; health checks on every service; the Compose and Helm smoke tests run the whole path on a real stack |
| Portability | Images for amd64 and arm64; the same settings in Compose and Helm; any S3-compatible bucket or a local disk |

## 7. Still to build

- **Rate limits and cached reads** (1.4, git2-deploy#32): per-user and per-IP API limits in Redis at the gateway, and short-lived caches for hot reads.
- **Bucket drivers and the schedule** (12.2, git2-deploy#31): local disk and S3-compatible, the nightly cron, retention.
- **backup-svc as a service and `git2ctl restore`** (12.3, M4 on 18 Dec): the `backup.v1` server, the `backup_svc` migration, and a restore onto a fresh server that brings back users, repositories and settings.
- **Helm** (13.3, in review): backup-svc joins the chart once it has an image.
- **Install and admin guide** (16.1, W8): checked by someone outside the lane installing from it.

Open: with an Ingress in front, the gateway sees the controller as the client until it reads `X-Forwarded-For` from trusted proxies; git-svc's Smart HTTP port relies on the network alone to trust the gateway.
