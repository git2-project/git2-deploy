# syntax=docker/dockerfile:1
#
# ci-svc: the CI service from git2-runner (cmd/ci-svc), plus
# grpc_health_probe for a Compose health check. git2-runner's own
# app/Dockerfile has no health check because its image has no shell; the
# probe is a static binary, so the image stays distroless.
#
# The source comes from the named build context "src", which Compose sets to
# a git2-runner checkout (a local path or a Git URL). The Go module is in
# app/ there.

ARG GO_VERSION=1.26

FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-alpine AS build
ARG TARGETOS TARGETARCH
# Pinned: https://github.com/grpc-ecosystem/grpc-health-probe/releases
ARG GRPC_HEALTH_PROBE_VERSION=v0.4.63
WORKDIR /src
COPY --from=src app/go.mod app/go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY --from=src app/ .
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/ci-svc ./cmd/ci-svc
# go install puts a cross-compiled binary under bin/<os>_<arch>/, a native
# one under bin/; GOBIN cannot be set for a cross build, so find it.
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go install -trimpath -ldflags="-s -w" github.com/grpc-ecosystem/grpc-health-probe@${GRPC_HEALTH_PROBE_VERSION} \
 && find /go/bin -type f -name grpc-health-probe -exec cp {} /out/grpc_health_probe \; \
 && test -x /out/grpc_health_probe

# Static binaries, no shell, no package manager, runs as uid 65532.
FROM gcr.io/distroless/static-debian12:nonroot
LABEL org.opencontainers.image.source="https://github.com/git2-project/git2-runner" \
      org.opencontainers.image.description="git2 ci-svc: pipelines, jobs, runners and CI secrets"
COPY --from=build /out/ci-svc /usr/local/bin/ci-svc
COPY --from=build /out/grpc_health_probe /usr/local/bin/grpc_health_probe
USER nonroot:nonroot
# 9090: instance network only. 9091: the runner port, for build hosts.
EXPOSE 9090 9091
ENTRYPOINT ["/usr/local/bin/ci-svc"]
