# 0005. ci-svc is pulled from git2-runner's image pipeline

- Status: Accepted
- Date: 2026-12-06
- Amends: [0001](0001-images-built-here-from-source-repos.md), for ci-svc only

## Context

ADR 0001 keeps every image recipe here, and #34 built ci-svc from git2-runner with `images/ci-svc`, adding `grpc_health_probe` for the Compose health check. Since then the CI lane ships its own images (git2-deploy#35, 5–6 Dec):

- git2-runner#60 publishes `ghcr.io/git2-project/ci-svc` and `git2-runner` from its own `app/Dockerfile`, amd64 and arm64: `:main` and `:sha-<7>` on every merge, `:X.Y.Z` on release tags.
- git2-runner#59 adds `ci-svc health`, so the image needs no probe binary.
- Its image and ours have the same name. A `docker compose pull` would swap ours for theirs, and our probe-based health check would then fail.

NFR-15 asks for installs from published images. The runner image (for build hosts) is the CI lane's alone; ci-svc is the only CI image this repo runs.

## Options

1. **Keep building ci-svc here** (0001 as is). Every install compiles Go from a Git URL; two Dockerfiles for one binary, and ours is not what the CI lane tests.
2. **Pull the CI lane's image** by default, and keep `images/ci-svc` for an opt-in build from a source.
3. **Publish ours** from `images/ci-svc` under the same name. Two pipelines racing for one tag.

## Decision

Option 2.

- `compose.yaml` runs `${GIT2_CISVC_IMAGE:-ghcr.io/git2-project/ci-svc:sha-95e6ae8}`, pinned by commit until git2-runner tags releases; `git2ctl` keeps the same default in `DefaultCISvcImage` (a test ties the two).
- `compose.ci-build.yaml` builds from `RUNNER_SRC` with `images/ci-svc`, for work on git2-runner (`git2ctl --runner-src`).
- The health check is `ci-svc health`, which both images have.

git2 core, git-svc, migrate and the gateway keep 0001.

## Consequences

- An install pulls ci-svc in seconds instead of compiling it, and runs the image the CI lane tests.
- The package must be public on GHCR, or the host logged in. Until an org owner flips it, a default install with CI fails to pull.
- The pin moves by hand (here and in `DefaultCISvcImage`) when git2-runner tags a release.
- `images/ci-svc` and git2-runner's `app/Dockerfile` can drift. Only the opt-in build uses ours; the smoke test runs the pulled image.
- 11 Dec: the package is public and the pin is git2-runner's first release, `0.5.0` (built from 78c4460, the same ci-svc code as `sha-95e6ae8`). `git2ctl upgrade` moves instances on the old default.
- Open: pin by digest (`:0.5.0@sha256:…`), so a re-pushed tag cannot change what an install runs.
