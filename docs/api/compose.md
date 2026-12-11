# Compose stack

How git2 runs on one machine with Docker Compose (`compose/compose.yaml`). This page is for the other lanes: what is running, how services reach each other, and what to tell Deploy when your service joins.

## Run it

```bash
cd compose
cp env.example .env && chmod 600 .env   # set POSTGRES_PASSWORD and JWT_SECRET (openssl rand -hex 24 / -hex 32)
docker compose up -d --build
curl http://127.0.0.1:8080/healthz          # the gateway: {"status":"ok"}
open http://127.0.0.1:8080/                 # Dash; Admin at /admin/
```

Add `--profile git-svc` to also start git-svc (its Smart HTTP health check needs git2-codeplane#5), and `--profile ci` for ci-svc ([CI](#ci) below). The images are built from your local checkouts next to this repo (`../git2`, `../git2-codeplane`, `../git2-runner`). To build a branch from GitHub instead:

```bash
GIT2_SRC='https://github.com/git2-project/git2.git#feat/my-branch' docker compose up -d --build
```

`docker compose down` stops everything and keeps the data. `docker compose down -v` also deletes the database, the repositories and the CI artifacts.

## Services

| Service | Image | Listens on | Reachable from | Data |
|---|---|---|---|---|
| `postgres` | `postgres:18-alpine` | 5432 | Compose network only | volume `postgres-data` |
| `redis` | `redis:7.4-alpine` | 6379 | Compose network only | none (persistence off) |
| `migrate` | `ghcr.io/git2-project/git2-migrate` | none | runs once, then exits | none |
| `git2` | `ghcr.io/git2-project/git2` | 8080 (HTTP) | Compose network only | none |
| `gateway` | `ghcr.io/git2-project/git2-gateway` | 8000 (HTTP) | host `127.0.0.1:${GIT2_HTTP_PORT:-8080}`, the only published port | none (Dash and Admin are in the image) |
| `git-svc` (profile `git-svc`) | `ghcr.io/git2-project/git-svc` | 9090 (gRPC), 9080 (Smart HTTP) | Compose network only | volume `repositories` at `/var/lib/git2` |
| `ci-svc` (profile `ci`) | `ghcr.io/git2-project/ci-svc` (pulled; `compose.ci-build.yaml` builds it) | 9090 (gRPC), 9091 (runner gRPC) | 9090: Compose network only. 9091: host `${GIT2_RUNNER_BIND:-127.0.0.1}:${GIT2_RUNNER_PORT:-9091}`, not behind the gateway (A-09) | volume `ci-bucket` at `/var/lib/git2/bucket` for job artifacts; the rest is the `ci_svc` schema |
| `ci-bucket-init` (profile `ci`) | `alpine:3.22` | none | no network | one-shot: hands `ci-bucket` to uid 65532 before ci-svc starts |

Start order: `postgres` and `redis` healthy → `migrate` exits 0 → `git2` and `git-svc` start → `gateway` starts. Until git2 answers, the gateway returns 503 on `/api`. If a migration fails, no service starts; `docker compose logs migrate` shows which file.

Inside the network, services reach each other by service name: `postgres:5432`, `redis:6379`, `git2:8080`, `git-svc:9090`, `git-svc:9080`, `ci-svc:9090`. Routes and headers through the gateway: [gateway.md](gateway.md).

## Settings (`compose/.env`)

| Variable | Default | Meaning |
|---|---|---|
| `POSTGRES_PASSWORD` | — (required) | Password of the `git2` database user. Use hex: it goes into a connection URL. Applied only when the database volume is first created. Changing it later locks every service out; change it in Postgres first (`ALTER ROLE`). |
| `JWT_SECRET` | — (required) | auth-svc's signing key, at least 32 characters. A shorter one makes git2 exit at start and restart in a loop. |
| `GIT2_BIND` | `127.0.0.1` | Host address the gateway listens on. For other machines use TLS (below), where it defaults to `0.0.0.0`. |
| `GIT2_HTTP_PORT` | `8080` | Host port of the gateway. With TLS: the redirect port, default `80`. |
| `GIT2_HTTPS_PORT` | `443` | With TLS only: the HTTPS port. |
| `GIT2_EXTERNAL_URL` | `http://127.0.0.1:${GIT2_HTTP_PORT}`; required with TLS | The address users type: `https://<host>[:port]` with TLS. HTTP redirects go here, and git2 core builds clone URLs from it (dash-api); git2 refuses to start in prod without it. |
| `GIT2_TLS_DIR` | — (required with TLS) | Directory with `fullchain.pem` and `privkey.pem`, readable by uid 65532. |
| `GIT2_SUBNET` | `172.31.250.0/24` | Subnet of the Compose network. git2 core believes `X-Real-IP` only from it (`TRUSTED_PROXY_CIDRS`). Change it if it clashes with a host network. |
| `GIT2_SRC` | `../../git2` | git2 source: a path relative to `compose/` or a Git URL with `#ref`. |
| `CODEPLANE_SRC` | `../../git2-codeplane` | git2-codeplane source, same rules. |
| `GIT2_CISVC_BUCKET_URL` | `file:///var/lib/git2/bucket` | Where ci-svc keeps job artifacts (git2-runner `config.md`): the `ci-bucket` volume by default, or `s3://…` with credentials added by an override (prefix, lifecycle rule and credentials: [snapshot-format.md](snapshot-format.md#ci-svc-in-the-same-bucket)). |
| `GIT2_CISVC_IMAGE` | `ghcr.io/git2-project/ci-svc:0.5.0` | ci-svc image, from git2-runner's image pipeline (git2-runner#60), at its release tag. |
| `RUNNER_SRC` | `../../git2-runner` | git2-runner source for ci-svc, same rules. Only with `compose.ci-build.yaml`. |
| `GIT2_CI_SECRETS_KEY` | empty | With `--profile ci`: 32 random bytes in base64 (`openssl rand -base64 32`). Encrypts every CI secret. Keep it with the backup: without it every stored CI secret is unreadable, and ci-svc refuses to start with another one. Not checked by Compose (see [CI](#ci)); ci-svc exits when it is empty. |
| `GIT2_GITSVC_EVENT_SINKS` | empty | git-svc's event subscribers. With `--profile ci`: `ci-svc:9090=git.v1.RepositoryPushed`, so a push starts its pipeline. Empty: pushes wait in `git_svc.outbox`. |
| `GIT2_RUNNER_BIND` | `127.0.0.1`; `0.0.0.0` with `compose.tls.yaml` | Host address of ci-svc's runner port. |
| `GIT2_RUNNER_PORT` | `9091` | Host port of ci-svc's runner port. |
| `GIT2_TAG` | `dev` | Tag for the image names. |
| `GIT2_ENVIRONMENT` | `prod` | git2's `ENVIRONMENT`. |

Every service gets the same database URL in `POSTGRES_DSN`: `postgres://git2:<password>@postgres:5432/git2?sslmode=disable`.

## TLS

```sh
docker compose -f compose.yaml -f compose.tls.yaml up -d
```

`compose.tls.yaml` turns on TLS at the gateway (FR-02, NFR-04): HTTPS on `GIT2_HTTPS_PORT`, TLS 1.2 and newer, `Strict-Transport-Security` for a year. Plain HTTP on `GIT2_HTTP_PORT` answers only with `308` to `GIT2_EXTERNAL_URL`; `308` keeps the method, so a `git push` to `http://` is not replayed as a GET. It replaces the loopback port of `compose.yaml`.

- The certificate files are read at start. Restart the gateway after a renewal: `docker compose -f compose.yaml -f compose.tls.yaml restart gateway`.
- certbot's `live/` directory holds symlinks into `archive/`, which a bind mount does not follow. Copy `fullchain.pem` and `privkey.pem` to `GIT2_TLS_DIR` on each renewal.
- `git2ctl install` (WBS-13.2) will write these settings; this file is what it uses.
- **Runner port.** With `--profile ci` the same file puts TLS on ci-svc's runner port 9091 (`GIT2_CISVC_RUNNER_TLS_CERT`/`_KEY`, the same two files, read by uid 65532) and binds it to `${GIT2_RUNNER_BIND:-0.0.0.0}`, so runners on other hosts can register with `-url https://<host>:9091`. They check the certificate against their system CAs. Restart ci-svc after a renewal too.

## CI

```sh
docker compose --profile git-svc --profile ci up -d
# or build ci-svc from RUNNER_SRC instead of pulling it:
docker compose -f compose.yaml -f compose.ci-build.yaml --profile git-svc --profile ci up -d --build
```

with `GIT2_CI_SECRETS_KEY` and `GIT2_GITSVC_EVENT_SINKS=ci-svc:9090=git.v1.RepositoryPushed` in `.env`. `git2ctl install` writes both (CI is on by default there).

- **A Compose profile**, because ci-svc refuses to start without git2's migrations 003, 006 and 007, and needs git-svc. For the same reason `GIT2_CI_SECRETS_KEY` is not `${VAR:?}`: Compose checks required variables of every service, also those of a profile that is off, so `:?` would stop instances without CI.
- **Image:** git2-runner's published `ghcr.io/git2-project/ci-svc`, pinned to a git2-runner release tag (`GIT2_CISVC_IMAGE`). `compose.ci-build.yaml` builds it here from `RUNNER_SRC` with `images/ci-svc` instead, for work on git2-runner. The package must be public, or the host logged in to `ghcr.io`, for the pull.
- **Health:** `ci-svc health` (git2-runner#59) asks the standard gRPC health service on 9090 and exits 0 only for `SERVING`. It works with both images. `docker compose ps ci-svc` shows `healthy` once ci-svc serves.
- **Runners** are installed on build hosts ([git2-runner runners.md](https://github.com/git2-project/git2-runner/blob/main/docs/api/runners.md#installing-a-runner)) and dial the runner port. Without TLS it stays on loopback, for a runner on this host: it is plain gRPC and runners send their token on it, so set `GIT2_RUNNER_BIND` to another address only on a private network. For other hosts use `compose.tls.yaml` ([TLS](#tls)). The first runner token: `docker compose exec ci-svc /usr/local/bin/ci-svc registration-token -description build-01` (one-time, valid 1 h).
- **Turning CI on later** delivers every push still pending in `git_svc.outbox`, and each with a `.git2-ci.yml` starts a pipeline. `git2ctl upgrade` counts them and warns.
- **Artifacts** go to the `ci-bucket` volume (`GIT2_CISVC_BUCKET_URL=file:///var/lib/git2/bucket`), under `ci/`. A new volume belongs to root, so the one-shot `ci-bucket-init` (root with only `CHOWN`, no network) hands its top directory to uid 65532 before ci-svc starts. They are not restore data: the rows are in the dump, and an artifact whose bytes are gone answers `NOT_FOUND` (git2-runner ADR 0011). Once backup-svc has its bucket (#31), ci-svc can share it under `ci/`, with S3 credentials limited to `ci/*`. Artifacts need git2's migration 013 (git2#80); without it ci-svc runs with artifacts off.
- **Helm:** the same settings under `ci.*` ([helm.md](helm.md)).
- **Backup:** the `ci_svc` schema is in the database dump. The key must be in the snapshot's `secrets/` (A-05); `git2ctl` keeps it in `git2.yaml`.
- Full settings: [git2-runner docs/api/config.md](https://github.com/git2-project/git2-runner/blob/main/docs/api/config.md).

## Rules every git2 service gets

These apply to the images built here (gateway, git2, migrate, git-svc, ci-svc). The official `postgres` and `redis` images run as their own non-root users after start-up; they are not read-only.

- Runs as a non-root user, with a read-only root file system, no Linux capabilities and `no-new-privileges`. Write only to the volume or tmpfs Deploy gives you, and to stdout for logs.
- Configuration comes from environment variables only.
- No published ports. Only the gateway is reachable from outside the machine, and ci-svc's runner port for build hosts.
- Every container on the Compose network may set `X-Real-IP` for git2 core and reach git-svc's 9080, which trusts `X-Git2-User-Id`. Only git2 services join this network; CI job containers never do (git2-runner A-09).
- Your schema comes from git2's `migrations/`. The `migrate` service applies it before you start, so a startup schema check (like git-svc's) is safe.
- Redis may be empty at any time. Prefix your keys with your service name.

## Known limits (W1)

- **Rate limits by IP.** git2 core now sees the client the gateway saw (`X-Real-IP`, B-02). Behind Docker's port publishing that is often the Docker bridge address (on Docker Desktop: `172.31.250.1`), so clients on one host can still share a bucket. The gateway on the host network (with TLS, so it can face clients) would give the real address; not done yet.
- **Postgres major upgrades.** Changing `postgres:18-alpine` to a new major does not upgrade the data: the new server starts an empty cluster next to the old one, and git2 comes up empty. Until `git2ctl upgrade` handles it (W3–W4), upgrade with `pg_dump` from the old version and restore into the new one.
- **Everything shares one database role and one network,** and Redis has no password. Least-privilege roles and split networks are planned with `git2ctl install` (W3–W4).

## Adding your service

Open an issue on git2-deploy, or note it in your version note under "Deploy (Ceyda)", with:

1. the repo and `cmd/` path of the binary, and whether it needs CGO or tools at run time (git-svc needs `git` ≥ 2.38);
2. the ports it listens on and who calls each one;
3. its environment variables and defaults;
4. where it writes (a volume, a tmpfs), and whether that data must be in the backup;
5. its health or readiness check, if it has one.

Deploy adds `images/<name>/Dockerfile`, the Compose service, and the Helm templates ([helm.md](helm.md)).

## Checking it

`tests/smoke/compose_smoke.sh` (or `make tests`) brings the stack up in a throwaway project and checks everything on this page: missing secrets are refused, migrations run once, sign-in works end to end through the gateway, only the gateway has a host port, every git2 container is non-root and read-only, data survives `down` + `up`, the gateway serves both web apps and refuses an API call without a token before git2 core sees it, and git2 core sees the client's IP, not the gateway's or a spoofed one. `--with-git-svc` also creates a repository over gRPC and waits for 9080 to be healthy. `--with-ci` (with `--with-git-svc`) checks that ci-svc refuses to start without its key, gets healthy with it, publishes only 9091 on loopback, and receives a push from git-svc; with `--with-tls` too, that 9091 answers TLS with HTTP/2 and the instance certificate.
