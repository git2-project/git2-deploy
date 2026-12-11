# git2ctl

`git2ctl` installs git2 on one Linux or macOS host with Docker (WBS-13.2, UC-01, FR-77). Source: `cmd/git2ctl`, `internal/git2ctl`.

**Status:** `install` (W3) and `upgrade` (FR-78, W4) work. `restore` (FR-75) follows in W7–W8.

## install

```sh
go build -o git2ctl ./cmd/git2ctl     # until releases ship binaries (WBS-13.4)

# For other machines: HTTPS, with the certificate in /etc/git2/tls
sudo ./git2ctl install --url https://git.example.com --tls-dir /etc/git2/tls

# This machine only: plain HTTP on loopback
./git2ctl install --dir ~/git2 --url http://127.0.0.1:8080
```

What it does, in order (UC-01):

1. **Preflight.** It writes nothing until every check passes, and names the first one that fails:
   - the directory has no `git2.yaml` yet (otherwise: use `git2ctl upgrade`);
   - the Docker daemon answers, and its architecture is amd64 or arm64 (NFR-24);
   - Docker Compose is 2.24.4 or newer (`compose.tls.yaml` uses `!override`);
   - the Compose project (`--project`) has no containers or volumes yet. Its volumes live in Docker, not in the directory, so they outlive a removed directory or a failed install, and PostgreSQL keeps the password its volume was created with: a new install's fresh secrets could never sign in to it. The error names both ways out: `docker compose -p <project> down -v` (deletes the old database and repositories) or another `--project`;
   - with TLS, `fullchain.pem` and `privkey.pem` are in `--tls-dir`;
   - the ports are free.
2. **Writes** the install directory: `git2.yaml` (0600), `compose/.env` (0600, generated from `git2.yaml`), `compose/` and `images/` as in this repo. A directory git2ctl creates is 0700; an existing one keeps its mode, and the two secret files are 0600 either way. Secrets are new random hex: 24 bytes for the database password, 32 for the JWT key; and 32 random bytes in base64 for ci-svc's `GIT2_CI_SECRETS_KEY`, written even without `--with-ci`, so every backup has it before the first CI secret is stored.
3. **Starts** `docker compose up -d --build` in that directory, with `compose.tls.yaml` for an https URL, the `git-svc` profile with `--with-git-svc`, and the `ci` profile with `--with-ci` (plus `compose.ci-build.yaml` with `--runner-src`). With CI it then prints the command for the first runner token.
4. **Waits** until git2 core answers through the gateway (`/api/auth/me` is 401), with git-svc until `/readyz` is 200, and with CI until `docker compose ps ci-svc` says `healthy`. With TLS the check trusts the instance's own `fullchain.pem` and verifies the external host name.
5. **Prints** the address. Opening it shows the first-run setup.

If the stack does not become ready in `--timeout` (8 minutes by default; the clock starts after `docker compose up` returns, so a cold install takes the image build plus this, until images are published, WBS-13.4), it prints `docker compose ps` and leaves the containers running so their logs can be read.

| Flag | Default | Meaning |
|---|---|---|
| `--url` | (required) | The address users type. `https://<host>[:port]`, or `http://127.0.0.1:<port>` / `http://localhost:<port>` for this machine only (NFR-04: no plain HTTP for others). |
| `--tls-dir` | | `fullchain.pem` and `privkey.pem`, readable by uid 65532. Required for https. |
| `--http-port` | `80` | With https: the plain-HTTP port, which only redirects. |
| `--with-git-svc` | on | Run git-svc, the Git engine. Without it an instance has no Git at all (FR-27); `--with-git-svc=false` only for a stack without Git. |
| `--with-ci` | on | Run ci-svc, and have git-svc deliver pushes to it. Needs git-svc: `--with-git-svc=false` alone turns it off, and only `--with-ci --with-git-svc=false` together is an error. Publishes the runner port 9091 (preflight checks it is free): on 127.0.0.1 over plain gRPC, or on every interface over TLS with an https URL. Runners go on build hosts. Without a runner ci-svc costs almost nothing. |
| `--ci-image` | `ghcr.io/git2-project/ci-svc:0.5.0` | ci-svc image to pull, from git2-runner's image pipeline. `upgrade` moves an instance on an earlier default (`sha-95e6ae8`) to this one; an image you chose stays. |
| `--runner-src` | | Build ci-svc from this git2-runner source instead of pulling `--ci-image`. Not with `--ci-image`. |
| `--dir` | `/opt/git2` | Install directory. |
| `--project` | `git2` | Compose project name. |
| `--git2-src`, `--codeplane-src` | GitHub: git2 `dev/main`, git2-codeplane tag `v0.4.0` | Sources to build from, until images are published (WBS-13.4). git-svc is pinned to the tag git2 pins in `contracts/git/README.md`, so an install gets a known git-svc; `upgrade` moves it to the next tag. A local checkout works too. |
| `--timeout` | `8m` | How long to wait for git2 to answer. |

## upgrade

```sh
# Move git-svc to a newer tag; git2.yaml keeps the new source
sudo ./git2ctl upgrade --codeplane-src https://github.com/git2-project/git2-codeplane.git#v0.4.0

# Same sources, newer Compose files from a newer git2ctl
sudo ./git2ctl upgrade
```

What it does, in order (FR-78):

1. **Reads** `git2.yaml` from `--dir`. No file: it says to run `install`. An unknown key, another format `version` or missing secrets are refused, and nothing is written: a rewrite would drop the key, and new secrets would lock the instance out of its PostgreSQL volume.
2. **Checks** Docker and Compose as install does (no port or project checks: the instance is running).
3. **Writes** the new sources (only those given) into `git2.yaml`, and the Compose files and `.env` from this git2ctl and that config. The secrets stay the same. A `git2.yaml` from before CI gets a new `ci_secrets_key` and the default `ci_svc_image`: no CI secret can exist yet, and ci-svc would refuse to start (naming both keys) if one did. To turn CI on later, set `with_ci: true` in `git2.yaml` and run `upgrade`. The default `source.runner` that git2ctl wrote before 6 Dec (`…git2-runner.git#main`) is dropped, so ci-svc moves to the image. With an https URL the runner port now listens on every interface, over TLS. When ci-svc has no container yet, `upgrade` warns that git-svc will now deliver every push pending in `git_svc.outbox` (with the count), each starting a pipeline if it has a `.git2-ci.yml`.
4. **Starts** `docker compose up -d --build --remove-orphans`: changed images are rebuilt, `migrate` runs again before git2 core starts, and services the stack no longer has are removed. Volumes are kept.
5. **Waits** until git2 answers, as install does, and leaves the containers running for their logs if it does not.

| Flag | Default | Meaning |
|---|---|---|
| `--dir` | `/opt/git2` | Install directory with `git2.yaml`. |
| `--project` | `git2` | Compose project name, as at install. |
| `--git2-src`, `--codeplane-src` | keep | Move a source, for example to a newer tag. |
| `--ci-image` | keep | Pull this ci-svc image from now on, and stop building it. |
| `--runner-src` | keep | Build ci-svc from this git2-runner source from now on. Not with `--ci-image`. |
| `--timeout` | `8m` | How long to wait for git2 to answer. |

Downgrades are not checked: an older source with newer migrations already applied is the operator's call. Take a snapshot first (FR-70, from W5).

## git2.yaml

The one file an operator keeps (FR-70 backs it up with the instance):

```yaml
version: 1
external_url: https://git.example.com
tls_dir: /etc/git2/tls
http_port: 80
https_port: 443
with_git_svc: true
with_ci: true
source:
  git2: https://github.com/git2-project/git2.git#dev/main
  codeplane: https://github.com/git2-project/git2-codeplane.git#v0.4.0
  ci_svc_image: ghcr.io/git2-project/ci-svc:0.5.0
  # runner: <git2-runner source>   # set: build ci-svc from it instead
backup:                       # optional; without it there are no backups
  target:
    kind: s3                  # or: file, with path: /var/backups/git2
    bucket: acme-git2
    prefix: git2/             # optional; snapshots go under <prefix>backups/
    region: eu-central-1
    endpoint: https://s3.example.com   # optional; empty means AWS
    path_style: true          # MinIO and most self-hosted servers
  recipient: age1...          # the operator's age public key
  schedule: "0 2 * * *"       # five-field cron, UTC; missing: 0 2 * * *; "" turns scheduled snapshots off
secrets:
  postgres_password: <hex>
  jwt_secret: <hex>
  ci_secrets_key: <base64>
  backup:                     # only for an s3 target
    access_key_id: <key id>
    secret_access_key: <secret>
```

`compose/.env` is derived from it; edit `git2.yaml`, not `.env`.

`backup` (WBS-12.2) is read by backup-svc and checked by `git2ctl upgrade`. A mistake there is refused before anything is written, not found at 02:00:
- **`recipient`** must be an age public key.
- **`recipient`** is never echoed in the error. A private key (`AGE-SECRET-KEY-...`) pasted there is named as such.
- **`schedule`** must be a five-field cron expression that can match some date. It has no time zone and no `@daily`, and is always UTC. Without the key, snapshots run at 02:00 UTC; `schedule: ""` turns them off.
- **A `file` target** takes an absolute `path` and nothing else.
- **An `s3` target** needs `bucket`, `region` and the key in `secrets.backup`. ci-svc in the same bucket takes the same `prefix` and its own key: [snapshot-format.md](snapshot-format.md#ci-svc-in-the-same-bucket). Its `endpoint` must be `https`; plain `http` is allowed only on `127.0.0.1` or `localhost`, and is then always path style.

The S3 key is read only from this file, never from the environment, `~/.aws` or an instance role, so the key in use is always the one written here. It prints as `[redacted]` in logs and errors. The schedule here is the default; once backup-svc stores it (#40), the Console changes it there.

## Not yet

- Images from GHCR instead of a local build (WBS-13.4). The first install builds for a few minutes; later ones reuse Docker's cache.
- Certificate renewal: copy the new files into `tls_dir` and restart the gateway (ACME is open, git2-deploy#16).
