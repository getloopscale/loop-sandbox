{{/*
The runtime driver of the API and the worker. The chart runs only the container
driver: the firecracker driver needs /dev/kvm and the Firecracker binary, kernel and
root filesystem on the node, and keeps its microVMs in the API process, so its worker
loops cannot run in a separate pod. Any other value fails the render instead of
starting pods that exit at startup.
*/}}
{{- define "loopsandbox.driver" -}}
{{- $driver := required "driver is required: this chart runs the container driver" .Values.driver -}}
{{- if eq $driver "firecracker" -}}
{{- fail "driver firecracker is not supported by this chart: it needs /dev/kvm and the Firecracker assets on the node, which the chart does not mount. Set driver: container, or run the API with LOOPSANDBOX_DRIVER=firecracker on a KVM host as the README describes" -}}
{{- else if ne $driver "container" -}}
{{- fail (printf "driver %q is not supported by this chart: set driver: container" $driver) -}}
{{- end -}}
{{- $driver -}}
{{- end -}}

{{/*
The name of the Secret that holds the bundled PostgreSQL password, under the key `password`.
The chart has no default password: the render fails when none is given, and refuses the
well known value `postgres`.
*/}}
{{- define "loopsandbox.postgresPasswordSecret" -}}
{{- if .Values.postgres.existingSecret -}}
{{- .Values.postgres.existingSecret -}}
{{- else -}}
{{- if not .Values.postgres.password -}}
{{- fail "postgres.password is required: the chart ships no default password. Set postgres.password, name a Secret with a `password` key in postgres.existingSecret, or set postgres.enabled=false and point externalDatabase.existingSecret at your own database" -}}
{{- end -}}
{{- if eq .Values.postgres.password "postgres" -}}
{{- fail "postgres.password must not be `postgres`: choose a password nobody can guess" -}}
{{- end -}}
{{- printf "%s-postgres" .Release.Name -}}
{{- end -}}
{{- end -}}

{{/*
The database environment of the API and the worker. With the bundled PostgreSQL the URL has no
password and asks for TLS; pgx reads the password from PGPASSWORD, which comes from a Secret.
With an external database the whole URL comes from a Secret.
*/}}
{{- define "loopsandbox.databaseEnv" -}}
{{- if .Values.postgres.enabled }}
- name: DATABASE_URL
  value: "postgres://{{ .Values.postgres.user }}@{{ .Release.Name }}-postgres:5432/{{ .Values.postgres.database }}?sslmode=require"
- name: PGPASSWORD
  valueFrom:
    secretKeyRef:
      name: {{ include "loopsandbox.postgresPasswordSecret" . }}
      key: password
{{- else }}
{{- if not .Values.externalDatabase.existingSecret }}
{{- fail "externalDatabase.existingSecret is required when postgres.enabled is false: name a Secret that holds the connection string, with sslmode=verify-full or sslmode=require" }}
{{- end }}
- name: DATABASE_URL
  valueFrom:
    secretKeyRef:
      name: {{ .Values.externalDatabase.existingSecret }}
      key: {{ .Values.externalDatabase.key }}
{{- end }}
{{- end -}}
