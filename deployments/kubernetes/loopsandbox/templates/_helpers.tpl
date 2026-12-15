{{/*
The runtime driver of the API and the worker: container or firecracker. The firecracker
driver keeps its microVMs in the API process, which also runs the worker loops, and
needs KVM nodes, the Firecracker assets on them and a volume for its state: the render
fails while a value it needs is missing, instead of starting pods that exit at startup.
Any other driver fails the render.
*/}}
{{- define "loopsandbox.driver" -}}
{{- $driver := required "driver is required: set driver to container or firecracker" .Values.driver -}}
{{- if eq $driver "firecracker" -}}
{{- $fc := .Values.firecracker -}}
{{- if and (not $fc.assetsImage) (not $fc.assetsHostPath) -}}
{{- fail "firecracker.assetsImage or firecracker.assetsHostPath is required with driver firecracker: the image, or the directory on the node, that holds firecracker, jailer, vmlinux.bin and rootfs-lsb.ext4" -}}
{{- end -}}
{{- if and $fc.assetsImage $fc.assetsHostPath -}}
{{- fail "firecracker.assetsImage and firecracker.assetsHostPath are two sources of the same files: set one" -}}
{{- end -}}
{{- if not $fc.snapshotKey.existingSecret -}}
{{- fail "firecracker.snapshotKey.existingSecret is required with driver firecracker: a Secret whose `key` entry is 64 hexadecimal characters (openssl rand -hex 32), which seals paused sandboxes and snapshots at rest" -}}
{{- end -}}
{{- if not $fc.nodeSelector -}}
{{- fail "firecracker.nodeSelector is required with driver firecracker: the labels of the nodes with KVM, where the API and its microVMs run" -}}
{{- end -}}
{{- if ne (int .Values.api.replicas) 1 -}}
{{- fail "driver firecracker runs one API replica: the microVMs live in that process and its state on one volume. Set api.replicas to 1" -}}
{{- end -}}
{{- else if ne $driver "container" -}}
{{- fail (printf "driver %q is not supported by this chart: set driver to container or firecracker" $driver) -}}
{{- end -}}
{{- $driver -}}
{{- end -}}

{{/*
The name of the claim that holds the firecracker state directory.
*/}}
{{- define "loopsandbox.firecrackerStateClaim" -}}
{{- default (printf "%s-firecracker-state" .Release.Name) .Values.firecracker.state.existingClaim -}}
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

{{/*
How the API authenticates its callers, and the key that seals the tenants' secrets.
*/}}
{{- define "loopsandbox.authEnv" -}}
{{- $mode := .Values.auth.mode -}}
{{- if not (has $mode (list "standalone" "gateway")) -}}
{{- fail (printf "auth.mode %q is not supported by this chart: set auth.mode to standalone or gateway" $mode) -}}
{{- end }}
- name: LOOPSANDBOX_AUTH
  value: {{ $mode | quote }}
{{- if eq $mode "gateway" }}
{{- with .Values.auth.gateway }}
{{- if not .publicKeys.existingSecret }}
{{- fail "auth.gateway.publicKeys.existingSecret is required with auth.mode gateway: a Secret with the Ed25519 public keys of the gateways the API trusts, separated by commas" }}
{{- end }}
- name: LOOPSANDBOX_GATEWAY_PUBKEYS
  valueFrom:
    secretKeyRef:
      name: {{ .publicKeys.existingSecret }}
      key: {{ .publicKeys.key }}
- name: LOOPSANDBOX_GATEWAY_TENANT_PLAN
  value: {{ .tenantPlan | quote }}
{{- end }}
{{- end }}
{{- with .Values.secretsKey }}
{{- if .existingSecret }}
- name: LOOPSANDBOX_SECRETS_KEY
  valueFrom:
    secretKeyRef:
      name: {{ .existingSecret }}
      key: {{ .key }}
{{- end }}
{{- end }}
{{- end -}}

{{/*
The service account of the API pod: the one the chart creates, the one named in
serviceAccount.name, or none, which leaves the namespace default.
*/}}
{{- define "loopsandbox.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (printf "%s-api" .Release.Name) .Values.serviceAccount.name -}}
{{- else -}}
{{- .Values.serviceAccount.name -}}
{{- end -}}
{{- end -}}
