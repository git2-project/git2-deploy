{{/* Names: <release>-<component>, cut to 63 characters. */}}
{{- define "git2.name" -}}
{{- printf "%s-%s" .root.Release.Name .component | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "git2.labels" -}}
app.kubernetes.io/name: git2
app.kubernetes.io/instance: {{ .root.Release.Name }}
app.kubernetes.io/component: {{ .component }}
app.kubernetes.io/managed-by: {{ .root.Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .root.Chart.Name .root.Chart.Version }}
{{- end -}}

{{/* Selector labels: stable across upgrades. */}}
{{- define "git2.selector" -}}
app.kubernetes.io/name: git2
app.kubernetes.io/instance: {{ .root.Release.Name }}
app.kubernetes.io/component: {{ .component }}
{{- end -}}

{{- define "git2.image" -}}
{{- printf "%s:%s" .repository .tag -}}
{{- end -}}

{{- define "git2.secretName" -}}
{{- .Values.secrets.existingSecret | default (printf "%s-secrets" .Release.Name) -}}
{{- end -}}

{{- define "git2.redisAddr" -}}
{{- if .Values.redis.enabled -}}
{{- printf "%s-redis:6379" .Release.Name -}}
{{- else -}}
{{- required "redis.externalAddr is required when redis.enabled is false" .Values.redis.externalAddr -}}
{{- end -}}
{{- end -}}

{{- define "git2.gitSvcGRPC" -}}{{ printf "%s-git-svc:9090" .Release.Name }}{{- end -}}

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
Waits until every migration in the migrate image is recorded in
schema_migrations, so no service starts on an older schema. Uses the migrate
image (psql) and runs as the postgres user of that image.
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
    {{- include "git2.secretEnv" (dict "root" . "name" "POSTGRES_DSN" "key" "postgres-dsn") | nindent 4 }}
  command: ["/bin/sh", "-c"]
  args:
    - |
      want="$(cd /git2/migrations && ls *.sql)"
      while :; do
        got="$(psql "$POSTGRES_DSN" -At -c 'SELECT filename FROM schema_migrations' 2>/dev/null || true)"
        missing=""
        for f in $want; do
          printf '%s\n' "$got" | grep -qxF "$f" || missing="$missing $f"
        done
        [ -z "$missing" ] && exit 0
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
