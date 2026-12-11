# Snapshot format (v1)

What backup-svc writes to the bucket and `git2ctl restore` reads. Both live in this repo, so the format changes in one PR. Format version 1, settled in W4 (WBS-12.1). Writer and checker: `internal/snapshot` (`Write`, `Verify`); tests in `tests/snapshot/`.

## In the bucket

backup-svc owns the `backups/` prefix of the instance bucket. Other lanes keep their own prefixes (`ci/` for git2-runner) and never write here.

```
backups/
  20261123T020000Z_<snapshot-id>/
    snapshot.tar.zst.age     the archive: tar, compressed with zstd, encrypted with age
    snapshot.json            plain-text index, no secrets (below)
  latest                     key of the newest succeeded snapshot directory, written last
```

- The bucket is a `git2.yaml` target ([git2ctl.md](git2ctl.md#git2yaml)): an S3-compatible bucket (AWS S3, R2, MinIO ...) or a directory on the server. A directory holds exactly this layout, so a restore reads it in place. With a `prefix`, `backups/` sits under it.
- The key in `secrets.backup` is backup-svc's alone, limited to `<prefix>backups/*`, never shared with another lane. A snapshot is encrypted to a public key and carries no signature, so anyone who can write here could plant one that `Verify` accepts. **Open:** decide how a restore checks who wrote a snapshot before `git2ctl restore` reads from the bucket.
- ci-svc can share the bucket: see [ci-svc in the same bucket](#ci-svc-in-the-same-bucket).
- The directory name starts with the UTC time, so a plain listing is in time order.
- `snapshot.json` and `latest` are written only after the archive upload has finished. A snapshot without `snapshot.json` is incomplete and is never restored.

`snapshot.json`:

```json
{
  "format_version": 1,
  "id": "<snapshot-id>",
  "created_at": "2026-11-23T02:00:00Z",
  "git2_version": "1.0.0",
  "recipient": "age1...",
  "archive": { "key": "snapshot.tar.zst.age", "size_bytes": 123456, "sha256": "<hex>" }
}
```

`git2ctl restore` checks `sha256` before decrypting, so a damaged upload fails early with a clear message.

### ci-svc in the same bucket

ci-svc keeps job artifacts under `ci/` (git2-runner `config.md`, `GIT2_CISVC_BUCKET_URL`). On an S3 target, three things are the operator's, since git2ctl and the chart create no bucket:

- **The same prefix.** With `backup.target.prefix`, give ci-svc that prefix too, so `ci/` sits next to `backups/`: `GIT2_CISVC_BUCKET_URL=s3://<bucket>?prefix=<prefix>&region=<region>&endpoint=<url>&use_path_style=true`. gocloud reads `prefix` for any driver and ci-svc adds `ci/` after it, so objects land in `<prefix>ci/`.
- **A lifecycle rule** that deletes `<prefix>ci/artifacts/` objects after 365 days. A restore can leave artifacts without their rows (below), and nothing else removes them. AWS, R2 and MinIO all take an expiration rule with a prefix filter ([S3 lifecycle examples](https://docs.aws.amazon.com/AmazonS3/latest/userguide/lifecycle-configuration-examples.html)):
  ```json
  {"Rules": [{"ID": "git2-ci-artifacts", "Status": "Enabled",
              "Filter": {"Prefix": "<prefix>ci/artifacts/"}, "Expiration": {"Days": 365}}]}
  ```
  `aws s3api put-bucket-lifecycle-configuration --bucket <bucket> --lifecycle-configuration file://rule.json`. It replaces the bucket's whole lifecycle configuration, so merge it with any rule already there.
- **Its own credentials**, never backup-svc's: `s3:GetObject`, `s3:PutObject` and `s3:DeleteObject` on `arn:aws:s3:::<bucket>/<prefix>ci/*` only, and no `s3:ListBucket` (git2-runner#69). ci-svc's health check reads and writes `ci/.healthz`, which that covers. Then ci-svc cannot read or delete a snapshot. Where a key cannot be limited to a prefix (R2 API tokens are scoped to whole buckets), give ci-svc its own bucket instead.

## Inside the archive

| Path | What | Source |
|---|---|---|
| `manifest.json` | format version, snapshot ID, git2 version, and a size and sha256 for every file below | backup-svc |
| `database/git2.dump` | the whole database, every service schema, `pg_dump --format=custom` | PostgreSQL |
| `repositories/<repo-id>.bundle` | one Git bundle per repository with all refs | git-svc (B-01) |
| `config/git2.yaml` | instance configuration | git2.yaml |
| `secrets/` | instance secrets: auth-svc's JWT key, ci-svc's `GIT2_CI_SECRETS_KEY` (git2-runner A-05), backup-svc's own settings | secret store |

Entries are plain files (PAX tar, mode 0600, no owner names or times from the backed-up server), in this order: the database, the repositories sorted by ID, `git2.yaml`, the secrets sorted by name, and **`manifest.json` last**. An empty repository has an empty `.bundle` file. A repository deleted after it was listed (git-svc answers NOT_FOUND) is left out; any other error fails the whole snapshot.

`manifest.json`:

```json
{
  "format_version": 1,
  "id": "<snapshot-id>",
  "created_at": "2026-11-23T02:00:00Z",
  "git2_version": "1.0.0",
  "files": [
    { "path": "database/git2.dump", "size_bytes": 123, "sha256": "<hex>" }
  ]
}
```

A snapshot is accepted only when (`Verify`): `snapshot.json` exists and its `format_version` is known; the archive has its size and sha256 (before decrypting); it decrypts with the operator's key; every entry is a plain file with a clean relative path (no `..`, no leading `/`) that appears once; `manifest.json` is the last entry, names the same snapshot ID, and lists exactly the other entries with their sizes and checksums. Anything else is `ErrDamaged` and a restore stops before writing.

Not in the archive:
- Redis. It holds nothing durable.
- `ci/cache/` and the rest of the bucket. Restore keeps using the same bucket, or a bucket migration copies it.
  - `ci/artifacts/` too (git2#80, `013_ci_artifacts.sql`). Their rows in `ci_svc.artifacts` are in the dump, the bytes are not, so rows and objects can part ways: an artifact written after the snapshot comes back as an object without a row, removed by the bucket's 365-day lifecycle rule on `ci/artifacts/` if it has one ([below](#ci-svc-in-the-same-bucket), git2-runner ADR 0011); a restore onto an empty or different bucket leaves rows without objects, and ci-svc answers `NOT_FOUND` for them. To keep artifacts across a move, copy `ci/artifacts/` with the rest of the bucket.
- git-svc's `tmp/`, `home/` and `trash/` (git2-codeplane's version note of 26 Oct).

## Order and consistency

1. `pg_dump` runs first, in one repeatable-read transaction, so all schemas are from the same moment.
2. Then the repositories are bundled. A repository created after step 1 is in the archive but has no database row. After a restore, git-svc's sweeper removes it, as ADR 0005 of git2-codeplane already plans. Doing the steps the other way round would leave rows pointing at missing repositories, which is worse.
3. A Git bundle is a consistent copy of one repository even while a push is running. GitLab's backup uses the same per-repository bundles.

## Writing

- `snapshot.json` is written after the archive is complete, and `latest` after that, each to a temporary name, synced and renamed. A failed snapshot removes its directory and leaves `latest` alone.
- tar needs an entry's size before its content, and a dump or a bundle has none in advance. Each entry is first spooled to a file in a private `0700` directory under the target, hashed on the way, copied into the archive and removed. **Disk:** the target needs room for the archive plus the largest single entry.
- **Open:** a crash mid-upload can also leave, on a file target, an archive without `snapshot.json` and a fileblob `*.tmp` file next to it. They are never restored; removing them is #40's startup cleanup. On S3 an archive over 16 MiB goes up in parts, and an upload that never completes leaves no object, only parts that a listing does not show and that are still billed. Give the bucket a lifecycle rule `AbortIncompleteMultipartUpload` after 1 day on `<prefix>backups/`, or have #40's cleanup abort them.
- **Open:** a crash mid-snapshot can leave that spool directory, which holds plain-text data, and a snapshot directory without `snapshot.json`. backup-svc runs one snapshot at a time, so at startup it removes `.spool-*` and every snapshot directory without `snapshot.json` (next backup-svc PR, #24).

## Uploading and reading back

`backup.Take` runs one snapshot: `Write` builds it in a local staging directory, `Publish` (`internal/snapshot/bucket.go`) uploads it, and the staging copy is removed either way.

`Publish` uploads in the same order as `Write`: the archive, `snapshot.json`, then `latest`.
- An object becomes readable only once its upload has finished, so no reader sees `snapshot.json` before the whole archive.
- If the archive or `snapshot.json` fails, the cleanup deletes what was written for that snapshot and leaves `latest` alone. It runs on its own context, so a cancelled job still cleans up. A failed delete is part of the returned error.
- A snapshot with its `snapshot.json` is complete. If only `latest` fails, the snapshot is kept and `latest` still names the previous one.

`Fetch` reads a snapshot back into a local directory for `Verify`. Everything in the bucket is untrusted, `snapshot.json` included:
- The caller passes a size ceiling. An archive that `snapshot.json` announces above it, or whose object size differs from the announced one, is refused before a byte is written.
- It never downloads more than announced plus one byte.
- A `latest` that names anything but `<time>_<uuid>` is `ErrDamaged`, so it cannot point outside `backups/`.
- A failed `Fetch` removes its directory.

**S3 client:** the wait for each response's headers is one minute, so a server that accepts the connection and never answers fails the run instead of stopping every later one. Plain `http` endpoints, which are allowed only on loopback, are always path style. Virtual-host style would send `<bucket>.localhost` to DNS or a proxy.

**File target:** the directories backup-svc creates are 0700, even inside an existing world-readable directory. fileblob creates the files themselves as 0666 minus the umask, with no option to change that, so the directories keep them private. backup-svc should run with umask 077 (#40).

**Disk:** staging needs room for the archive plus the largest single entry. With a file target on the same disk, the archive is briefly there twice, until `Take` removes the staging copy.

Tests: `tests/snapshot/bucket_test.go`. `make test-bucket` runs the same path against a real MinIO.

## Encryption

- age ([age-encryption.org/v1](https://age-encryption.org/v1)), X25519 recipient, streamed. The private key never touches the server that is backed up; the operator keeps it.
- Restore without the key is impossible by design. The W9 security check verifies that an archive cannot be read without it.
