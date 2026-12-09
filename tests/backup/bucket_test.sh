#!/usr/bin/env bash
# The bucket drivers against a real S3 server (git2-deploy#31): starts MinIO
# in Docker, runs the Go tests tagged `bucket`, and stops MinIO whatever the
# result. Run it with `make test-bucket`.
#
# MinIO's own Docker images stopped in October 2025; Chainguard publishes a
# maintained build. Pinned by digest, so a new upstream build cannot change
# the test under us.
set -euo pipefail

image=cgr.dev/chainguard/minio@sha256:b76ffa2ab2e8ce1e2616995370c6c512c8acca40643f3c4240be6b1a67ae504c
name=git2-test-minio-$$
user=git2test
pass=$(openssl rand -hex 16)

docker run -d --rm --name "$name" -p 127.0.0.1::9000 \
  -e MINIO_ROOT_USER="$user" -e MINIO_ROOT_PASSWORD="$pass" \
  "$image" server /data >/dev/null
trap 'docker stop "$name" >/dev/null' EXIT

port=$(docker port "$name" 9000/tcp | head -n1 | cut -d: -f2)
endpoint=http://127.0.0.1:$port
for _ in $(seq 1 30); do
  curl -fsS "$endpoint/minio/health/ready" >/dev/null 2>&1 && break
  sleep 1
done
curl -fsS "$endpoint/minio/health/ready" >/dev/null

GIT2_TEST_S3_ENDPOINT=$endpoint GIT2_TEST_S3_BUCKET=git2-test \
GIT2_TEST_S3_ACCESS_KEY=$user GIT2_TEST_S3_SECRET_KEY=$pass \
  go test -count=1 -tags bucket ./tests/backup/ "$@"
