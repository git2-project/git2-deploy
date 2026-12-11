# Gateway (contract v0.1)

The gateway is the one HTTPS entry point of a git2 instance (WBS-1.2, W2–W3). This page is the contract other lanes build against: which paths go where, what is checked, and what upstreams receive. Where the gateway runs is proposed in [ADR 0004](../decisions/0004-gateway-is-its-own-process.md).

**Status:** v0.1 (6 Nov), aligned with auth-svc (git2#14, git2#18), git-svc Smart HTTP (git2-codeplane#5) and the dash-api contract (git2#17). Built in git2: `/api` and the web apps (git2#21), the Git route and `/readyz` (git2#24), TLS (git2#25). Compose runs it ([compose.md](compose.md)). Personal access tokens on `/api` and as the only Git password: git2#63 (WBS-3.2), effective once it merges.

## Routes

First match wins. The Git route comes first and matches only when the second path segment ends in `.git`, so it cannot be confused with the others.

| Path | Goes to | Sign-in check at the gateway | Limits |
|---|---|---|---|
| `/<owner>/<repo>.git/*` | git-svc Smart HTTP (`git-svc:9080`), as `/<repo-id>.git/*` | Git credentials (below) | Git limits |
| `GET /healthz` | gateway itself: is the process up | none | none |
| `GET /readyz` | gateway itself: are git2 core and git-svc reachable | none | none |
| `/api/auth/*` | git2 core (auth-svc) | none; auth-svc checks `/api/auth/me` itself | API limits |
| `/api/setup/*` | git2 core (auth-svc first-admin setup, git2#18) | none; auth-svc checks the one-time setup token | API limits |
| `/api/*` | git2 core (dash-api, admin-api) | access token required | API limits |
| `/admin`, `/admin/*` | admin-web static files; unknown paths serve `admin/index.html` | none (the app signs in through `/api`) | none |
| `/*` | dash-web static files; unknown paths serve `index.html` | none | none |

**Reserved names.** Because Dash pages use `/<owner>/<repo>` paths, no user or organization may be called `admin`, `api`, `assets`, `dashboard`, `explore`, `healthz`, `login`, `logout`, `new`, `notifications`, `orgs`, `readyz`, `register`, `repos`, `search`, `settings`, `sign-in`, `static`, `users`. They are the gateway's own paths (`healthz`, `readyz`, `api`, `admin`), the web apps' top-level routes (`sign-in`, `register`, the OIDC `/sign-in/callback`, and the rest), and names reserved ahead of Dash routes. auth-svc refuses them after trimming and lowercasing, at sign-up, first-admin setup and admin-api (`reservedNames` in `auth-svc/user.go`, git2#29); its list and this one must stay the same (assumption B-05).

CI runners do not use the gateway. They connect to ci-svc's runner port directly (git2-runner assumption A-09).

## Sign-in check

The gateway **authenticates; it does not authorize.** It decides who the caller is. Whether that caller may read or change a resource is decided by the service that owns it. A resource the caller may not see answers `404`, not `403`, so names do not leak.

### API (`/api/*`)

- `Authorization: Bearer <access token>`. The gateway runs auth-svc's own check (`authsvc.RequireAuth`): HS256, `exp` required, the JTI is not revoked (`revoked:<jti>` in Redis), and the token was not issued before its user was disabled (`disabled:<uid>` in Redis).
- **Or a personal access token** (`Authorization: Bearer git2_pat_...`, git2#63). The gateway checks it in PostgreSQL on every request, with no cache: not revoked, not expired, its user active, and made after the user was last disabled. A `read` token may only use `GET` and `HEAD`; any other method gets `403`. Where a token is refused by the service (admin-api, `/api/auth/tokens`), the answer is `403`, not `401`, so clients keep a valid token.
- A missing, invalid, expired or revoked token, or a disabled user, gets `401 {"error": "..."}` and never reaches git2 core.
- **Invalid personal access tokens are limited per client IP:** after 30 unknown, expired or revoked tokens in a minute, the check answers `429` with `Retry-After: 60`. It fails open on a Redis fault and never affects sessions.
- **Database fault** during a personal access token check: `503`, never `401`.
- **Redis fault:** the revoked and disabled checks fail open, as in auth-svc (agreed in git2#14). The token's signature and expiry are still checked, so the worst case is a revoked token that works until it expires (`JWT_EXPIRY`, 15 min). The gateway logs each such request at WARN.
- The gateway forwards `Authorization` unchanged. **Services verify the token again** with `authsvc.RequireAuth` and read the caller with `authsvc.UserID(ctx)`. They do not read `X-Git2-User-Id`, which the gateway does not set on `/api/*`.

### Git over HTTPS (`*.git/*`)

- HTTP Basic auth, as every Git client sends it. The username is the git2 **username**, the password a **personal access token** of that user (git2#63). **The account password no longer works for Git**; it was a stopgap until tokens arrived (W2 to W5).
  - The gateway checks the token with auth-svc's `authsvc.Credentials`: the same rules as on `/api`, and the username must be the token owner's.
  - **Push needs the `write` scope:** `git-receive-pack` and its `info/refs` with a `read` token get `403`, with a message the Git client prints. Fetch and clone work with either scope.
- An anonymous request, an unknown, expired or revoked token, another user's name or a disabled account gets `401` with `WWW-Authenticate: Basic realm="git2"`, so the Git client asks for credentials.
- If the database or Redis cannot answer, the gateway returns `503`, never `401`.
- Only the Smart HTTP paths are served, each with its one method: `GET info/refs`, `POST git-upload-pack`, `POST git-receive-pack`. Another method gets `405` with `Allow`; any other path under `.git` gets `404`.
- The client's `Authorization` header (its token) is not passed to git-svc.
- **Who may use a repository (v0):** only its owner. `<owner>` must be the signed-in user's username; the gateway then calls `FindRepository(owner_id, name)` on git-svc and forwards by repository ID. git-svc never sees names (git2-codeplane ADR 0002). Any other owner, and an unknown repository, get `404`. Repository roles, teams and visibility replace this rule when they exist (dash-api contract, open questions 3 and 4).

## What upstreams receive

| Header | Routes | Value |
|---|---|---|
| `Authorization` | `/api/*` | the client's, unchanged |
| `X-Git2-User-Id` | Git only | the signed-in user's ID |
| `X-Request-Id` | all | a request ID, or the client's if it sent a valid one; also returned to the client |
| `X-Real-IP` | all | the client's IP address, as the gateway saw it |
| `X-Forwarded-For`, `X-Forwarded-Proto`, `X-Forwarded-Host` | all | set by the gateway; `X-Forwarded-For` is the client IP alone |
| `Content-Type`, `Content-Encoding`, `Git-Protocol` | Git | the client's, unchanged; bodies stream both ways without buffering |

The gateway is the edge: **on every route** it deletes every `X-Git2-*`, `X-Real-IP` and `X-Forwarded-*` header the client sent and writes its own, so a client cannot claim to be someone else or spoof its IP.

Upstreams trust these headers only on connections from the gateway. Two things enforce that:
- once the gateway exists, it is the only published service; git2 core and git-svc have no host port;
- git2 core accepts `X-Real-IP` only when the connection comes from the gateway's network address (`TRUSTED_PROXY_CIDRS`).

git2 core does this in one place, `internal/realip` (git2#22, assumption B-02): for a connection from `TRUSTED_PROXY_CIDRS` it replaces `RemoteAddr` with `X-Real-IP`, and from anywhere else it ignores the header. Services keep reading the client IP from `RemoteAddr` (`internal/ratelimit`) and never read `X-Real-IP` themselves, so the trust check cannot be skipped.

## What clients receive

- Response headers from upstreams pass through unchanged (`Cache-Control`, `Content-Disposition`, `Content-Security-Policy` and the rest). A service sets its own; for example dash-api sets them on `/raw`.
- The gateway adds `X-Content-Type-Options: nosniff` to every response.

## Limits

| | API (`/api/*`) | Git (`*.git/*`) |
|---|---|---|
| Request body | 64 KiB, enforced by git2 core | no cap at the gateway; git-svc caps a push at 2 GiB and a fetch request at 64 MiB |
| Response body | no cap at the gateway; a service caps its own (for example `/raw` in dash-api) | no cap |
| Timeout | 30 s per request | no total timeout at the gateway, 5 min idle; git-svc ends one operation after 2 h |
| Rate limit | per user and per IP (WBS-1.4, W5) | failed sign-ins: 30 per IP and 100 per username in 10 minutes, then `429` with `Retry-After`; only failures count; per user from W5 |

The 30 s API timeout covers streams too. A server-sent-events response, such as dash-api's job log (`streamJobLog`, draft for W6), is cut after 30 s; the client reconnects and resumes with `offset`. If that proves too short, streaming paths get their own idle timeout before W6.

## Errors

Every error from the gateway itself is JSON, `{"error": "<message>"}`, like git2 core's. Git routes answer `401`, `404`, `405`, `429` and `503` in plain text, because Git clients print the body.

| Status | When |
|---|---|
| 401 | sign-in missing or invalid |
| 403 | a `read` personal access token on a write: any method but `GET`/`HEAD` on `/api`, or a Git push |
| 404 | no route, or a repository the user may not see |
| 405 | Git: wrong method for the Smart HTTP path, with `Allow` |
| 413 | body over the limit |
| 429 | rate limit (W5), too many failed Git sign-ins, or too many invalid personal access tokens from one IP; with `Retry-After` |
| 502 | upstream answered with a broken response |
| 503 | upstream, the database or Redis not reachable (except the fail-open API checks above) |

## TLS

The gateway terminates TLS when it has a certificate (`GATEWAY_TLS_CERT_FILE`, `GATEWAY_TLS_KEY_FILE`; one without the other refuses to start).

- TLS 1.2 and newer, Go's default cipher suites (Mozilla "intermediate").
- `Strict-Transport-Security: max-age=31536000` on every response, without `includeSubDomains`.
- Plain HTTP, when `GATEWAY_HTTP_REDIRECT_PORT` is set, answers only `308` to the same path and query on `GIT2_EXTERNAL_URL`. `308` keeps the method and body, and the host is never taken from the request.
- Certificates are read at start; a renewal takes a restart. ACME (Let's Encrypt) is not built; `git2ctl install` decides whether it is needed (W3–W4).
- Without a certificate the gateway serves plain HTTP, for a TLS proxy in front or the loopback dev stack. Compose: `compose.tls.yaml` ([compose.md](compose.md#tls)).

## Open questions

1. **Download links.** `<a href>` and `<img src>` cannot send the bearer header, so Dash fetches `/raw` and opens a Blob URL (dash-api contract, open question 6). Later: short-lived signed URLs (`?exp=…&sig=…`, HMAC). Who verifies them, the gateway or dash-api, is open.
