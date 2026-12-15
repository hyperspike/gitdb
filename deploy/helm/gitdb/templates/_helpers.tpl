{{- define "gitdb.fullname" -}}
{{- if contains .Chart.Name .Release.Name -}}{{ .Release.Name | trunc 40 | trimSuffix "-" }}{{- else -}}{{ printf "%s-%s" .Release.Name .Chart.Name | trunc 40 | trimSuffix "-" }}{{- end -}}
{{- end -}}

{{- define "gitdb.version" -}}{{ .Values.image.tag | default .Chart.AppVersion }}{{ if .Values.image.fips }}-fips{{ end }}{{- end -}}

{{- define "gitdb.image" -}}{{ .root.Values.image.registry }}/gitdb-{{ .name }}:{{ include "gitdb.version" .root }}{{- end -}}

{{- define "gitdb.labels" -}}
app.kubernetes.io/name: gitdb-{{ .name }}
app.kubernetes.io/instance: {{ .root.Release.Name }}
app.kubernetes.io/part-of: gitdb
app.kubernetes.io/version: {{ include "gitdb.version" .root | quote }}
app.kubernetes.io/managed-by: {{ .root.Release.Service }}
helm.sh/chart: {{ .root.Chart.Name }}-{{ .root.Chart.Version | replace "+" "_" }}
{{- end -}}

{{- define "gitdb.selector" -}}
app.kubernetes.io/name: gitdb-{{ .name }}
app.kubernetes.io/instance: {{ .root.Release.Name }}
{{- end -}}

{{/* A cert-manager issuerRef. */}}
{{- define "gitdb.issuerRef" -}}
name: {{ required "an issuer name is required" .name }}
kind: {{ .kind | default "Issuer" }}
group: {{ .group | default "cert-manager.io" }}
{{- end -}}

{{/* Pod security: uid 10001, secrets group-readable through fsGroup and never by others (M4.X1). */}}
{{- define "gitdb.podSecurity" -}}
securityContext:
  runAsNonRoot: true
  runAsUser: 10001
  runAsGroup: 10001
  fsGroup: 10001
  fsGroupChangePolicy: OnRootMismatch
  seccompProfile: {type: RuntimeDefault}
{{- end -}}

{{- define "gitdb.containerSecurity" -}}
securityContext:
  allowPrivilegeEscalation: false
  readOnlyRootFilesystem: true
  capabilities: {drop: [ALL]}
{{- end -}}

{{/* The DSN of a service login: certificate or passfile auth. */}}
{{- define "gitdb.dsn" -}}
{{- $v := .root.Values.postgres -}}
{{- $q := list "sslmode=verify-full" -}}
{{- if $v.rootCA.secret -}}{{- $q = append $q (printf "sslrootcert=/etc/gitdb/pg-ca/%s" $v.rootCA.key) -}}{{- else if eq $v.auth "cert" -}}{{- $q = append $q "sslrootcert=/etc/gitdb/pg/ca.crt" -}}{{- else -}}{{- fail "postgres.auth=passfile needs postgres.rootCA.secret" -}}{{- end -}}
{{- if eq $v.auth "cert" -}}{{- $q = concat $q (list "sslcert=/etc/gitdb/pg/tls.crt" "sslkey=/etc/gitdb/pg/tls.key") -}}{{- else -}}{{- $q = append $q "passfile=/etc/gitdb/secrets/pgpass" -}}{{- end -}}
{{- if contains "," $v.hosts -}}{{- $q = append $q "target_session_attrs=read-write" -}}{{- end -}}
{{- if $v.params -}}{{- $q = append $q $v.params -}}{{- end -}}
postgres://{{ .login }}@{{ $v.hosts }}/{{ $v.database }}?{{ join "&" $q }}
{{- end -}}

{{/* Volumes every service has: its mTLS certificate, its PostgreSQL certificate, its secrets, /tmp. */}}
{{- define "gitdb.volumes" -}}
- name: tls
  secret: {secretName: {{ .tls }}, defaultMode: 0440}
{{- if .pg }}
- name: pg
  secret: {secretName: {{ .pg }}, defaultMode: 0440}
{{- end }}
{{- if .root.Values.postgres.rootCA.secret }}
- name: pg-ca
  secret:
    secretName: {{ .root.Values.postgres.rootCA.secret }}
    defaultMode: 0440
    items: [{key: {{ .root.Values.postgres.rootCA.key }}, path: {{ .root.Values.postgres.rootCA.key }}}]
{{- end }}
{{- if .secret }}
- name: secrets
  secret: {secretName: {{ .secret }}, defaultMode: 0440}
{{- end }}
- name: tmp
  emptyDir: {}
{{- end -}}

{{- define "gitdb.mounts" -}}
- {name: tls, mountPath: /etc/gitdb/tls, readOnly: true}
{{- if .pg }}
- {name: pg, mountPath: /etc/gitdb/pg, readOnly: true}
{{- end }}
{{- if .root.Values.postgres.rootCA.secret }}
- {name: pg-ca, mountPath: /etc/gitdb/pg-ca, readOnly: true}
{{- end }}
{{- if .secret }}
- {name: secrets, mountPath: /etc/gitdb/secrets, readOnly: true}
{{- end }}
- {name: tmp, mountPath: /tmp}
{{- end -}}

{{/* Env every service has. */}}
{{- define "gitdb.commonEnv" -}}
- name: GITDB_INSTANCE
  valueFrom: {fieldRef: {fieldPath: metadata.name}}
- {name: GITDB_TELEMETRY_METRICS_ADDR, value: ":9090"}
- {name: GITDB_TLS_CA_FILE, value: /etc/gitdb/tls/ca.crt}
- {name: GITDB_TLS_CERT_FILE, value: /etc/gitdb/tls/tls.crt}
- {name: GITDB_TLS_KEY_FILE, value: /etc/gitdb/tls/tls.key}
- {name: GITDB_TLS_TRUST_DOMAIN, value: {{ .root.Values.trustDomain | quote }}}
- {name: GITDB_PG_DSN, value: {{ include "gitdb.dsn" . | quote }}}
{{- range $k, $v := .root.Values.env }}
- {name: GITDB_{{ $k }}, value: {{ $v | quote }}}
{{- end }}
{{- range $k, $v := .env }}
- {name: GITDB_{{ $k }}, value: {{ $v | quote }}}
{{- end }}
{{- end -}}

{{- define "gitdb.probes" -}}
readinessProbe:
  httpGet: {path: /readyz, port: metrics}
  periodSeconds: {{ .period | default 5 }}
  failureThreshold: {{ .failures | default 2 }}
livenessProbe:
  httpGet: {path: /livez, port: metrics}
  periodSeconds: 10
  failureThreshold: 6
{{- end -}}

{{/* A service's mTLS and PostgreSQL client Certificates. */}}
{{- define "gitdb.serviceCerts" -}}
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: {{ .name }}-mtls
  labels: {{- include "gitdb.labels" (dict "root" .root "name" .role) | nindent 4 }}
spec:
  secretName: {{ .name }}-mtls
  commonName: {{ .name }}
  uris: ["spiffe://{{ .root.Values.trustDomain }}/{{ .role }}/{{ .name }}"]
  usages: [server auth, client auth, digital signature]
  duration: {{ .root.Values.certificates.duration }}
  renewBefore: {{ .root.Values.certificates.renewBefore }}
  privateKey: {algorithm: ECDSA, size: 256, rotationPolicy: Always}
  issuerRef: {{- include "gitdb.issuerRef" .root.Values.certificates.issuer | nindent 4 }}
{{- if eq .root.Values.postgres.auth "cert" }}
---
apiVersion: cert-manager.io/v1
kind: Certificate
metadata:
  name: {{ .name }}-pg
  labels: {{- include "gitdb.labels" (dict "root" .root "name" .role) | nindent 4 }}
spec:
  secretName: {{ .name }}-pg
  commonName: {{ .login }}
  usages: [client auth, digital signature]
  duration: {{ .root.Values.certificates.duration }}
  renewBefore: {{ .root.Values.certificates.renewBefore }}
  privateKey: {algorithm: ECDSA, size: 256, rotationPolicy: Always}
  issuerRef: {{- include "gitdb.pgIssuerRef" .root | nindent 4 }}
{{- end }}
{{- end -}}

{{/* Object store settings, with the secret key in dir/s3-secret-key. */}}
{{- define "gitdb.objectStoreEnv" -}}
{{- $o := .root.Values.objectStore -}}
- {name: GITDB_OBJECT_STORE_BUCKET, value: {{ $o.bucket | quote }}}
- {name: GITDB_OBJECT_STORE_REGION, value: {{ $o.region | quote }}}
{{- with $o.endpoint }}
- {name: GITDB_OBJECT_STORE_ENDPOINT, value: {{ . | quote }}}
{{- end }}
{{- with .accessKey }}
- {name: GITDB_OBJECT_STORE_ACCESS_KEY, value: {{ . | quote }}}
- {name: GITDB_OBJECT_STORE_SECRET_KEY_FILE, value: {{ $.dir }}/s3-secret-key}
{{- end }}
{{- end -}}

{{/* The PostgreSQL client certificates' issuer. */}}
{{- define "gitdb.pgIssuerRef" -}}
{{- include "gitdb.issuerRef" (.Values.certificates.postgresIssuer.name | empty | ternary .Values.certificates.issuer .Values.certificates.postgresIssuer) -}}
{{- end -}}
