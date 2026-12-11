{{/*
Names: <release>-<component>. The release name is capped at 30 characters
(checked in git2.checks), so no name is ever cut and every address built
from git2.name matches the object it points at. StatefulSet names must stay
under 53 characters for the controller-revision-hash label.
*/}}
{{- define "git2.name" -}}
{{- printf "%s-%s" .root.Release.Name .component -}}
{{- end -}}

{{/* <name>:<port>, the in-cluster address of a component's Service. */}}
{{- define "git2.addr" -}}
{{- printf "%s:%v" (include "git2.name" .) .port -}}
{{- end -}}

{{/* Selector labels: stable across upgrades and chart versions. */}}
{{- define "git2.selector" -}}
app.kubernetes.io/name: git2
app.kubernetes.io/instance: {{ .root.Release.Name }}
app.kubernetes.io/component: {{ .component }}
{{- end -}}

{{/* Object labels. Pod templates use git2.selector only, so a chart version
bump does not restart PostgreSQL or git-svc. */}}
{{- define "git2.labels" -}}
{{ include "git2.selector" . }}
app.kubernetes.io/managed-by: {{ .root.Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .root.Chart.Name .root.Chart.Version }}
{{- end -}}

{{- define "git2.image" -}}
{{- printf "%s:%s" .repository .tag -}}
{{- end -}}

{{- define "git2.secretName" -}}
{{- .Values.secrets.existingSecret | default (printf "%s-secrets" .Release.Name) -}}
{{- end -}}

{{/*
Pod annotations. When the chart owns the Secret, its checksum restarts every
pod that reads it, so a new jwtSecret reaches git2 core and the gateway
together (one signs, the other checks). Only the values are hashed: the
Secret's labels carry the chart version, which must not restart anything.
*/}}
{{- define "git2.podAnnotations" -}}
{{- if not .Values.secrets.existingSecret }}
annotations:
  checksum/secret: {{ (include (print .Template.BasePath "/secret.yaml") . | fromYaml).stringData | toJson | sha256sum }}
{{- end }}
{{- end -}}

{{- define "git2.redisAddr" -}}
{{- if .Values.redis.enabled -}}
{{- include "git2.addr" (dict "root" . "component" "redis" "port" 6379) -}}
{{- else -}}
{{- required "redis.externalAddr is required when redis.enabled is false" .Values.redis.externalAddr -}}
{{- end -}}
{{- end -}}

{{- define "git2.gitSvcGRPC" -}}{{ include "git2.addr" (dict "root" . "component" "git-svc" "port" 9090) }}{{- end -}}
{{- define "git2.ciSvcGRPC" -}}{{ include "git2.addr" (dict "root" . "component" "ci-svc" "port" 9090) }}{{- end -}}

{{/* Every git2 pod: non-root, no privilege escalation, default seccomp. */}}
{{- define "git2.podSecurity" -}}
runAsNonRoot: true
runAsUser: {{ .uid }}
runAsGroup: {{ .uid }}
fsGroup: {{ .uid }}
seccompProfile:
  type: RuntimeDefault
{{- end -}}

{{/* Every git2 container: read-only root fs, no capabilities. */}}
{{- define "git2.containerSecurity" -}}
allowPrivilegeEscalation: false
readOnlyRootFilesystem: true
capabilities:
  drop: [ALL]
{{- end -}}

{{- define "git2.secretEnv" -}}
- name: {{ .name }}
  valueFrom:
    secretKeyRef:
      name: {{ include "git2.secretName" .root }}
      key: {{ .key }}
{{- end -}}

{{/*
The database for psql (migrate Job, wait-for-migrations). With the built-in
PostgreSQL the password goes in PGPASSWORD and the DSN carries none, so it is
not in the process arguments (/proc/<pid>/cmdline is readable on the node;
ADR 0002 does the same in Compose). An external DSN is used as given.
*/}}
{{- define "git2.psqlEnv" -}}
{{- if .Values.postgresql.enabled }}
- name: POSTGRES_DSN
  value: {{ printf "postgres://git2@%s/git2?sslmode=disable" (include "git2.addr" (dict "root" . "component" "postgres" "port" 5432)) | quote }}
{{ include "git2.secretEnv" (dict "root" . "name" "PGPASSWORD" "key" "postgres-password") }}
{{- else }}
{{ include "git2.secretEnv" (dict "root" . "name" "POSTGRES_DSN" "key" "postgres-dsn") }}
{{- end }}
{{- end -}}

{{/*
Waits until every migration in the migrate image is recorded in
schema_migrations, so no service starts on an older schema. Fails when the
image holds no migrations (nothing to compare would pass everything) and
after migrate.waitSeconds, so a failed migrate Job shows as a failing init
container instead of a pod stuck in Init.
*/}}
{{- define "git2.waitForMigrations" -}}
- name: wait-for-migrations
  image: {{ include "git2.image" .Values.images.migrate }}
  imagePullPolicy: {{ .Values.images.pullPolicy }}
  securityContext:
    {{- include "git2.containerSecurity" . | nindent 4 }}
    runAsUser: 70
    runAsGroup: 70
  env:
    {{- include "git2.psqlEnv" . | nindent 4 }}
    - {name: WAIT_SECONDS, value: {{ .Values.migrate.waitSeconds | quote }}}
  command: ["/bin/sh", "-c"]
  args:
    - |
      want="$(cd /git2/migrations && ls *.sql 2>/dev/null)"
      [ -n "$want" ] || { echo "no migrations in the migrate image"; exit 1; }
      deadline=$(( $(date +%s) + WAIT_SECONDS ))
      while :; do
        got="$(psql "$POSTGRES_DSN" -At -c 'SELECT filename FROM schema_migrations' 2>/dev/null || true)"
        missing=""
        for f in $want; do
          printf '%s\n' "$got" | grep -qxF "$f" || missing="$missing $f"
        done
        [ -z "$missing" ] && exit 0
        [ "$(date +%s)" -lt "$deadline" ] || { echo "migrations still missing after ${WAIT_SECONDS}s:$missing"; exit 1; }
        echo "waiting for migrations:$missing"
        sleep 3
      done
{{- end -}}

{{/* NetworkPolicy "from" entries for a list of components. */}}
{{- define "git2.from" -}}
{{- range .components }}
- podSelector:
    matchLabels:
      {{- include "git2.selector" (dict "root" $.root "component" .) | nindent 6 }}
{{- end }}
{{- end -}}

{{/* "true" when a URL's host is loopback: plain HTTP is allowed only there (NFR-04). */}}
{{- define "git2.loopback" -}}
{{- $h := (urlParse .).host -}}
{{- range list "127.0.0.1" "localhost" "[::1]" -}}
{{- if or (eq $h .) (hasPrefix (print . ":") $h) }}true{{ end -}}
{{- end -}}
{{- end -}}
