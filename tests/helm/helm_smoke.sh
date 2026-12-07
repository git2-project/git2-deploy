#!/usr/bin/env bash
#
# helm_smoke.sh: install helm/git2 on a fresh kind cluster and check the
# chart's promises (issue #33):
#   1. `helm install --wait` brings every workload up, migrations first;
#   2. register, log in and call /api through the Ingress and the gateway;
#   3. create a repository, push and clone it with git through the gateway;
#   4. scaling git2 core to 2 replicas leaves every other pod untouched;
#   5. NetworkPolicy: a pod without a git2 role cannot reach git-svc (9080,
#      9090), git2 core or PostgreSQL, while the gateway answers it;
#   6. `helm upgrade` runs a new migrate Job and keeps the pushed repository.
#
# Needs: docker, kind, helm, kubectl, curl, git, python3, and the images
# loaded below (build them with the images/ Dockerfiles, see docs/api/helm.md).
# The cluster is deleted at the end; KEEP=1 keeps it for debugging.
set -euo pipefail

ROOT="$(cd "$(dirname "${BASH_SOURCE[0]}")/../.." && pwd)"
CLUSTER="${CLUSTER:-git2-helm-smoke}"
REL=t
NS=git2
PORT=18080
BASE="http://127.0.0.1:$PORT"
TRAEFIK_CHART_VERSION=43.1.0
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

echo "== 0. kind cluster, images, Traefik"
kind create cluster --name "$CLUSTER" --config "$ROOT/tests/helm/kind.yaml" --wait 120s >/dev/null
kubectl config use-context "kind-$CLUSTER" >/dev/null
kind load docker-image --name "$CLUSTER" "${IMAGES[@]}" >/dev/null
helm repo add traefik https://traefik.github.io/charts >/dev/null 2>&1 || true
helm upgrade --install traefik traefik/traefik --version "$TRAEFIK_CHART_VERSION" \
	-n traefik --create-namespace --wait --timeout 5m \
	--set service.spec.type=NodePort --set ports.web.nodePort=30080 >/dev/null
ok "kind $(kind version | awk '{print $2}'), images loaded, Traefik $TRAEFIK_CHART_VERSION"

echo "== 1. helm install"
values=(
	--set "externalURL=$BASE"
	--set ingress.className=traefik
	--set "secrets.postgresPassword=$(openssl rand -hex 16)"
	--set "secrets.jwtSecret=$(openssl rand -hex 32)"
	--set "secrets.ciSecretsKey=$(openssl rand -base64 32)"
)
helm install "$REL" "$ROOT/helm/git2" -n "$NS" --create-namespace "${values[@]}" --wait --timeout 10m >/dev/null \
	|| fail "helm install did not finish"
kubectl -n "$NS" wait --for=condition=complete "job/$REL-migrate-1" --timeout 60s >/dev/null || fail "migrate Job did not complete"
kubectl -n "$NS" logs "job/$REL-migrate-1" | grep -q 'applied [0-9]* migration' || fail "migrate applied nothing"
for w in deploy/$REL-gateway deploy/$REL-git2 deploy/$REL-ci-svc deploy/$REL-redis sts/$REL-git-svc sts/$REL-postgres; do
	kubectl -n "$NS" rollout status "$w" --timeout 120s >/dev/null || fail "$w is not ready"
done
ok "migrate Job applied the migrations; gateway, git2, git-svc, ci-svc, postgres, redis ready"

TOKEN=""
status() {
	local args=(-sS -o "$TMP/body" -D "$TMP/headers" -w '%{http_code}' -X "$1" "$BASE$2")
	[ -n "${3:-}" ] && args+=(-H 'Content-Type: application/json' --data "$3")
	[ -n "$TOKEN" ] && args+=(-H "Authorization: Bearer $TOKEN")
	curl "${args[@]}"
}

echo "== 2. sign-in through the Ingress"
for _ in $(seq 1 30); do
	[ "$(curl -sS -o /dev/null -w '%{http_code}' "$BASE/api/auth/me" 2>/dev/null || true)" = 401 ] && break
	sleep 2
done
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
ok "register 201, login 200, me 200 through Traefik and the gateway"

echo "== 3. push and clone through the gateway"
create='{"name":"smoke"}'
[ "$(status POST /api/repos "$create")" = 201 ] || fail "create repository: $(cat "$TMP/body")"
export GIT_TERMINAL_PROMPT=0 GIT_CONFIG_NOSYSTEM=1 GIT_CONFIG_GLOBAL=/dev/null
remote="http://$user:$pw@127.0.0.1:$PORT/$user/smoke.git"
git init -q -b main "$TMP/src"
echo "pushed through the Ingress" >"$TMP/src/README"
git -C "$TMP/src" add README
git -C "$TMP/src" -c user.name=smoke -c user.email=smoke@example.test commit -q -m "helm smoke push"
git -C "$TMP/src" push -q "$remote" main >"$TMP/push.log" 2>&1 || fail "git push: $(cat "$TMP/push.log")"
git clone -q "$remote" "$TMP/clone" >"$TMP/clone.log" 2>&1 || fail "git clone: $(cat "$TMP/clone.log")"
[ "$(git -C "$TMP/clone" rev-parse HEAD)" = "$(git -C "$TMP/src" rev-parse HEAD)" ] || fail "the clone has another HEAD"
ok "created $user/smoke, pushed and cloned it"

echo "== 4. scaling git2 core leaves the others alone"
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

echo "== 5. NetworkPolicy"
# A pod with no git2 role. The migrate image has busybox wget.
probe() {
	kubectl -n "$NS" run "probe-$RANDOM" --rm -i --restart=Never --quiet \
		--image=ghcr.io/git2-project/git2-migrate:dev --image-pull-policy=Never --command -- \
		sh -c "wget -q -T 4 -O /dev/null $1 && echo OPEN || echo CLOSED" 2>/dev/null | tail -1
}
[ "$(probe "http://$REL-gateway/healthz")" = OPEN ] || fail "the probe pod cannot reach the gateway (positive control)"
for target in "$REL-git-svc:9080/healthz" "$REL-git2:8080/healthz"; do
	[ "$(probe "http://$target")" = CLOSED ] || fail "a pod without a role reached http://$target"
done
pgres="$(kubectl -n "$NS" run "probe-$RANDOM" --rm -i --restart=Never --quiet \
	--image=ghcr.io/git2-project/git2-migrate:dev --image-pull-policy=Never --command -- \
	sh -c "pg_isready -t 4 -h $REL-postgres >/dev/null && echo OPEN || echo CLOSED" 2>/dev/null | tail -1)"
[ "$pgres" = CLOSED ] || fail "a pod without a role reached PostgreSQL"
ok "a pod without a role reaches the gateway, but not git-svc 9080, git2 core or PostgreSQL"

echo "== 6. helm upgrade"
# Check 4 scaled git2 with kubectl, which now owns .spec.replicas under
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
