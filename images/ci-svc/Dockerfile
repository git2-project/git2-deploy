# syntax=docker/dockerfile:1
#
# ci-svc: the CI service from git2-runner (cmd/ci-svc), for
# compose.ci-build.yaml. compose.yaml pulls git2-runner's published image
# instead. The health check is `ci-svc health` (git2-runner#59), so the image
# needs no probe binary.
#
# The source comes from the named build context "src", which Compose sets to
# a git2-runner checkout (a local path or a Git URL). The Go module is in
# app/ there.

ARG GO_VERSION=1.26

FROM --platform=$BUILDPLATFORM golang:${GO_VERSION}-alpine AS build
ARG TARGETOS TARGETARCH
WORKDIR /src
COPY --from=src app/go.mod app/go.sum ./
RUN --mount=type=cache,target=/go/pkg/mod go mod download
COPY --from=src app/ .
RUN --mount=type=cache,target=/go/pkg/mod \
    --mount=type=cache,target=/root/.cache/go-build \
    CGO_ENABLED=0 GOOS=$TARGETOS GOARCH=$TARGETARCH \
    go build -trimpath -ldflags="-s -w" -o /out/ci-svc ./cmd/ci-svc

# A static binary, no shell, no package manager, runs as uid 65532.
FROM gcr.io/distroless/static-debian12:nonroot
LABEL org.opencontainers.image.source="https://github.com/git2-project/git2-runner" \
      org.opencontainers.image.description="git2 ci-svc: pipelines, jobs, runners and CI secrets"
COPY --from=build /out/ci-svc /usr/local/bin/ci-svc
USER nonroot:nonroot
# 9090: instance network only. 9091: the runner port, for build hosts.
EXPOSE 9090 9091
ENTRYPOINT ["/usr/local/bin/ci-svc"]
