#!/usr/bin/env bash
#
# helm_smoke.sh: install helm/git2 on a fresh kind cluster and check the
# chart's promises (issue #33, ADR 0006):
#   1. `helm install --wait` brings every workload up, migrations first, and
#      no container restarted (a service that started on an old schema would
#      have crashed on its schema check);
#   2. TLS at the gateway: HTTPS with HSTS, plain HTTP redirects, and git2
#      core sees the client's address, not a pod or node one;
#   3. register, log in and call /api through the gateway;
#   4. create a repository, push and clone it with git;
#   5. scaling git2 core to 2 replicas leaves every other pod untouched;
#   6. `helm test`: a pod without a git2 role cannot reach git-svc (9080,
#      9090) or git2 core; it cannot reach PostgreSQL either;
#   7. `helm upgrade` runs a new migrate Job and keeps the pushed repository
#      across a git-svc restart.
#
# Needs: docker, kind, helm, kubectl, curl, git, openssl, and the images
# loaded below (docs/api/helm.md, "Building the images").
# The cluster is deleted at the end; KEEP=1 keeps it for debugging.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
CLUSTER="${CLUSTER:-git2-helm-smoke}"
REL=t
NS=git2
PORT=18443
BASE="https://127.0.0.1:$PORT"
REDIRECT="http://127.0.0.1:18080"
IMAGES=(
	ghcr.io/git2-project/git2:dev
	ghcr.io/git2-project/git2-gateway:dev
	ghcr.io/git2-project/git2-migrate:dev
	ghcr.io/git2-project/git-svc:dev
	ghcr.io/git2-project/ci-svc:sha-95e6ae8
)
TMP="$(mktemp -d)"

ok() { echo "   ok: $*"; }
fail() {
	echo "FAIL: $*" >&2
	kubectl -n "$NS" get pods -o wide >&2 || true
	exit 1
}
cleanup() {
	rm -rf "$TMP"
	[ "${KEEP:-0}" = 1 ] && { echo "kept cluster $CLUSTER"; return; }
	kind delete cluster --name "$CLUSTER" >/dev/null 2>&1 || true
}
trap cleanup EXIT

for img in "${IMAGES[@]}"; do
	docker image inspect "$img" >/dev/null 2>&1 || fail "image $img is not built (docs/api/helm.md, Building the images)"
done

echo "== 0. kind cluster, images, certificate"
kind create cluster --name "$CLUSTER" --config "$ROOT/tests/helm/kind.yaml" --wait 120s >/dev/null
kubectl config use-context "kind-$CLUSTER" >/dev/null
kind load docker-image --name "$CLUSTER" "${IMAGES[@]}" >/dev/null
# A throwaway self-signed certificate for 127.0.0.1.
openssl req -x509 -newkey rsa:2048 -nodes -days 1 -subj "/CN=127.0.0.1" \
	-addext "subjectAltName=IP:127.0.0.1" -keyout "$TMP/tls.key" -out "$TMP/tls.crt" 2>/dev/null
kubectl create namespace "$NS" >/dev/null
kubectl -n "$NS" create secret tls git2-tls --cert "$TMP/tls.crt" --key "$TMP/tls.key" >/dev/null
ok "kind $(kind version | awk '{print $2}'), images loaded, TLS Secret created"

echo "== 1. helm install"
values=(
	--set "externalURL=$BASE"
	--set gateway.tls.secretName=git2-tls
	--set gateway.service.type=NodePort
	--set gateway.service.nodePorts.https=30443
	--set gateway.service.nodePorts.http=30080
	--set "secrets.postgresPassword=$(openssl rand -hex 16)"
	--set "secrets.jwtSecret=$(openssl rand -hex 32)"
	--set "secrets.ciSecretsKey=$(openssl rand -base64 32)"
)
helm install "$REL" "$ROOT/helm/git2" -n "$NS" "${values[@]}" --wait --timeout 10m >/dev/null \
	|| fail "helm install did not finish"
kubectl -n "$NS" wait --for=condition=complete "job/$REL-migrate-1" --timeout 60s >/dev/null || fail "migrate Job did not complete"
kubectl -n "$NS" logs "job/$REL-migrate-1" | grep -q 'applied [0-9]* migration' || fail "migrate applied nothing"
for w in deploy/$REL-gateway deploy/$REL-git2 deploy/$REL-ci-svc deploy/$REL-redis sts/$REL-git-svc sts/$REL-postgres; do
	kubectl -n "$NS" rollout status "$w" --timeout 120s >/dev/null || fail "$w is not ready"
done
restarts="$(kubectl -n "$NS" get pods -l "app.kubernetes.io/instance=$REL" \
	-o jsonpath='{range .items[*]}{.metadata.name}{" "}{range .status.initContainerStatuses[*]}{.restartCount}{" "}{end}{range .status.containerStatuses[*]}{.restartCount}{" "}{end}{"\n"}{end}' \
	| awk '{for (i = 2; i <= NF; i++) if ($i != 0) print $1}')"
[ -z "$restarts" ] || fail "containers restarted during install (started too early?): $restarts"
ok "migrate Job applied the migrations; every workload ready; no container restarted"

echo "== 2. TLS at the gateway"
export CURL_CA_BUNDLE="$TMP/tls.crt" GIT_SSL_CAINFO="$TMP/tls.crt"
for _ in $(seq 1 30); do
	[ "$(curl -sS -o /dev/null -w '%{http_code}' "$BASE/api/auth/me" 2>/dev/null || true)" = 401 ] && break
	sleep 2
done
curl -sS -o /dev/null -D "$TMP/headers" "$BASE/" || fail "HTTPS on the gateway does not answer"
grep -qi '^strict-transport-security: max-age=' "$TMP/headers" || fail "no HSTS header over HTTPS"
got="$(curl -sS -o /dev/null -w '%{http_code} %{redirect_url}' "$REDIRECT/admin/users?tab=all")"
[ "$got" = "308 $BASE/admin/users?tab=all" ] || fail "plain HTTP answered [$got], want a 308 to $BASE"
ok "HTTPS with HSTS; plain HTTP redirects with 308 to externalURL"

TOKEN=""
status() {
	local args=(-sS -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' -X "$1" "$BASE$2")
	[ -n "${3:-}" ] && args+=(-H 'Content-Type: application/json' --data "$3")
	[ -n "$TOKEN" ] && args+=(-H "Authorization: Bearer $TOKEN")
	curl "${args[@]}"
}

echo "== 3. sign-in through the gateway"
user="smoke$RANDOM"
pw="Smoke-test-pw-1"
# Bodies go through variables: a literal {a,b} inside "$(...)" is brace-expanded.
register="{\"email\":\"$user@example.test\",\"username\":\"$user\",\"password\":\"$pw\"}"
login="{\"email\":\"$user@example.test\",\"password\":\"$pw\"}"
[ "$(status POST /api/auth/register "$register")" = 201 ] || fail "register: $(cat "$TMP/body")"
[ "$(status POST /api/auth/login "$login")" = 200 ] || fail "login: $(cat "$TMP/body")"
TOKEN="$(sed -n 's/^[Xx]-[Aa]ccess-[Tt]oken: *//p' "$TMP/headers" | tr -d '\r')"
[ -n "$TOKEN" ] || fail "login returned no X-Access-Token header"
[ "$(status GET /api/auth/me)" = 200 ] && grep -q "\"$user\"" "$TMP/body" || fail "me: $(cat "$TMP/body")"
# git2 core logs "from <client>"; with externalTrafficPolicy Local that is
# the client (here the Docker host), not a pod address or the gateway.
seen="$(kubectl -n "$NS" logs -l "app.kubernetes.io/component=git2" -c git2 --tail=200 | grep 'POST .*/api/auth/register' | tail -1 | sed -n 's/.* from \([0-9.]*\):.*/\1/p')"
[ -n "$seen" ] || fail "git2 core logged no client address for the register call"
case "$seen" in 10.244.*) fail "git2 core sees a pod address ($seen) as the client: the client IP is lost" ;; esac
ok "register 201, login 200, me 200; git2 core sees the client as $seen"

echo "== 4. push and clone through the gateway"
create='{"name":"smoke"}'
[ "$(status POST /api/repos "$create")" = 201 ] || fail "create repository: $(cat "$TMP/body")"
export GIT_TERMINAL_PROMPT=0 GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null
remote="https://$user:$pw@127.0.0.1:$PORT/$user/smoke.git"
git init -q -b main "$TMP/src"
echo "pushed through the gateway" >"$TMP/src/README"
git -C "$TMP/src" add README
git -C "$TMP/src" -c user.name=smoke -c user.email=smoke@example.test commit -q -m "helm smoke push"
git -C "$TMP/src" push -q "$remote" main >"$TMP/push.log" 2>&1 || fail "git push: $(cat "$TMP/push.log")"
git clone -q "$remote" "$TMP/clone" >"$TMP/clone.log" 2>&1 || fail "git clone: $(cat "$TMP/clone.log")"
[ "$(git -C "$TMP/clone" rev-parse HEAD)" = "$(git -C "$TMP/src" rev-parse HEAD)" ] || fail "the clone has another HEAD"
ok "created $user/smoke, pushed and cloned it"

echo "== 5. scaling git2 core leaves the others alone"
others() {
	kubectl -n "$NS" get pods -l "app.kubernetes.io/instance=$REL,app.kubernetes.io/component!=git2,app.kubernetes.io/component!=migrate" \
		-o jsonpath='{range .items[*]}{.metadata.name}={.metadata.uid}:{.status.containerStatuses[0].restartCount}{"\n"}{end}' | sort
}
before="$(others)"
kubectl -n "$NS" scale "deploy/$REL-git2" --replicas=2 >/dev/null
kubectl -n "$NS" rollout status "deploy/$REL-git2" --timeout 120s >/dev/null || fail "git2 did not scale to 2"
[ "$(kubectl -n "$NS" get "deploy/$REL-git2" -o jsonpath='{.status.readyReplicas}')" = 2 ] || fail "git2 has not 2 ready replicas"
after="$(others)"
[ "$before" = "$after" ] || fail "other pods changed while git2 scaled:
before: $before
after:  $after"
[ "$(status GET /api/auth/me)" = 200 ] || fail "sign-in broke after scaling git2"
ok "git2 at 2 replicas; $(echo "$before" | wc -l | tr -d ' ') other pods unchanged (same UIDs, no restarts)"

echo "== 6. NetworkPolicy (helm test)"
helm test "$REL" -n "$NS" --timeout 2m >"$TMP/test.log" 2>&1 || fail "helm test: $(cat "$TMP/test.log"; kubectl -n "$NS" logs "$REL-policy-test" 2>/dev/null)"
# The same kind of pod, without a git2 role, against PostgreSQL.
pgres="$(kubectl -n "$NS" run "probe-$RANDOM" --rm -i --restart=Never --quiet \
	--image=ghcr.io/git2-project/git2-migrate:dev --image-pull-policy=Never --command -- \
	sh -c "nc -z -w 4 $REL-postgres 5432 && echo OPEN || echo CLOSED" 2>/dev/null | tail -1)"
[ "$pgres" = CLOSED ] || fail "a pod without a role reached PostgreSQL"
ok "helm test passed (git-svc 9080 and 9090, git2 core closed to a pod without a role); PostgreSQL closed too"

echo "== 7. helm upgrade"
# Check 5 scaled git2 with kubectl, which now owns .spec.replicas under
# server-side apply; --force-conflicts hands it back to the chart's value.
helm upgrade "$REL" "$ROOT/helm/git2" -n "$NS" "${values[@]}" --reuse-values --set git2.replicas=1 --force-conflicts --wait --timeout 10m >/dev/null \
	|| fail "helm upgrade did not finish"
kubectl -n "$NS" wait --for=condition=complete "job/$REL-migrate-2" --timeout 120s >/dev/null || fail "the upgrade's migrate Job did not complete"
kubectl -n "$NS" logs "job/$REL-migrate-2" | grep -q 'no pending migrations' || fail "the upgrade's migrate Job did not find the schema current"
kubectl -n "$NS" delete pod "$REL-git-svc-0" --wait >/dev/null
kubectl -n "$NS" rollout status "sts/$REL-git-svc" --timeout 120s >/dev/null || fail "git-svc did not come back"
rm -rf "$TMP/clone2"
for _ in $(seq 1 30); do
	git clone -q "$remote" "$TMP/clone2" >"$TMP/clone.log" 2>&1 && break
	sleep 2
done
[ "$(git -C "$TMP/clone2" rev-parse HEAD 2>/dev/null)" = "$(git -C "$TMP/src" rev-parse HEAD)" ] \
	|| fail "the repository did not survive the upgrade and a git-svc restart: $(cat "$TMP/clone.log")"
ok "upgrade ran migrate Job 2 (no pending migrations); the repository survived a git-svc restart"

echo "PASS: helm smoke"
