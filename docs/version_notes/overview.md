# Version notes overview

One line per deploy-lane change that touches another lane, **newest first**.
Open the linked note for the details.

| Tag | Meaning |
|---|---|
| 🔴 Breaking | Something your lane already built stops working until you change it. |
| 🟠 Action | Nothing breaks, but your lane must build or change something. |
| 🟢 New | New service, contract, setting or option. Use it when you're ready. |
| ⚪ FYI | Inside the deploy lane only. Nothing to do. |

**Affects** names the lanes with something to read or do: Dash (Bilge),
Console (Beste), Codeplane (Apo), CI (Osman).

Notes live in `<year>/<month>/<day>_<month>.md`.

---

## 2026 · December

| Date | What changed | Affects | Tag |
|---|---|---|---|
| [11 Dec](2026/12/11_12.md) | CI follow-ups (#47): Helm gives git2 core `CI_SVC_GRPC_ADDR`; an empty `ci.runner.cidrs` stops the render; ci-svc pinned to `0.5.0` everywhere, and `git2ctl upgrade` moves the old pin; ci-svc in the backup bucket: same prefix, lifecycle rule on `ci/artifacts/`, its own key. | CI, Dash | 🟢 New |
| [9 Dec](2026/12/09_12.md) | Backup targets in `git2.yaml`: an S3-compatible bucket or a directory, the S3 key in `secrets.backup`, the age recipient and a UTC cron schedule (02:00 when the key is missing). `git2ctl upgrade` checks them. Console: `display_name` never carries an endpoint or a key. | Console, CI | 🟢 New |
| [7 Dec](2026/12/07_12.md) | Helm chart `helm/git2/` (#33): one workload per service, the gateway as the only way in (its own LoadBalancer with TLS by default, Ingress optional), git-svc at one replica, a migrate Job per revision, NetworkPolicy between services. Every service image must run read-only, non-root, with a fixed uid, as in Compose. | All | 🟢 New |
| [6 Dec](2026/12/06_12.md) | ci-svc is pulled from git2-runner's image (`GIT2_CISVC_IMAGE`, pinned `sha-95e6ae8`); `compose.ci-build.yaml` builds it instead. Health check `ci-svc health`. TLS on the runner port 9091 with `compose.tls.yaml`. `git2ctl install` runs CI by default and prints the runner-token command; `upgrade` warns before replaying the outbox. CI: make the image public. | CI | 🟠 Action |
| [2 Dec](2026/12/02_12.md) | ci-svc in Compose (`--profile ci`) and `git2ctl install --with-ci`: runner port 9091 on loopback, health check, git-svc delivers pushes to ci-svc. `git2.yaml` keeps `GIT2_CI_SECRETS_KEY` for backups. git2ctl's default git2-codeplane is now `v0.4.0`. Fix: git2 core gets `GIT2_EXTERNAL_URL`, without which it no longer started. | CI, Codeplane, Dash | 🟢 New |

## 2026 · November

| Date | What changed | Affects | Tag |
|---|---|---|---|
| [18 Nov](2026/11/18_11.md) | Snapshot format v1 settled: `manifest.json` last, the checks a restore makes, empty and deleted repositories. backup-svc writes and checks snapshots (`internal/snapshot`). | All | ⚪ FYI |
| [17 Nov](2026/11/17_11.md) | Reserved owner names (B-05) match auth-svc's list from git2#29: 19 names, adding `sign-in`, `register` and six names reserved ahead of Dash routes. Dash: a new top-level route needs a line in both lists. | Dash, Console | 🟠 Action |
| [8 Nov](2026/11/08_11.md) | Git over HTTPS through the gateway: clone, fetch and push as the owner, with username and password; failed sign-ins limited. TLS with `compose.tls.yaml` (HTTPS, HSTS, HTTP redirect). `git2ctl install`. Console and Codeplane: review git2#24. | Console, Codeplane | 🟢 New |
| [6 Nov](2026/11/06_11.md) | Gateway contract v0.1: it authenticates, services authorize. `X-Git2-User-Id` on Git routes only; `/api` services verify the token themselves. API Redis checks fail open as in auth-svc. Git route to `git-svc:9080`, owner-only in v0. Dash: `/raw` headers and size cap. Console: username lookup for Git sign-in. Codeplane: cut `v0.1.0`. Compose: the gateway is the only published port; `GIT2_SUBNET`; git-svc 9080. | All | 🟠 Action |

## 2026 · October

| Date | What changed | Affects | Tag |
|---|---|---|---|
| [28 Oct](2026/10/28_10.md) | `docker compose up` runs git2 (Postgres 18, Redis, migrations, git2 core, git-svc). Contracts v0 for `backup.v1` and the gateway are ready for review. Console: review backup.v1. git2: client IP from `X-Real-IP` behind the gateway. Codeplane: a bundle RPC for backups. CI: A-05/06/08/09/15 answered. | All | 🟠 Action |
