{{/*
Helpers shared by every template. A service is an entry of .Values.services; most helpers take
a dict {root, name, svc}.
*/}}

{{- define "otomo.labels" -}}
app.kubernetes.io/name: otomo
app.kubernetes.io/instance: {{ .root.Release.Name }}
app.kubernetes.io/component: {{ .name }}
app.kubernetes.io/managed-by: {{ .root.Release.Service }}
app.kubernetes.io/version: {{ include "otomo.tag" .root | quote }}
helm.sh/chart: {{ printf "%s-%s" .root.Chart.Name .root.Chart.Version | replace "+" "_" }}
{{- end }}

{{- define "otomo.selector" -}}
app.kubernetes.io/name: otomo
app.kubernetes.io/instance: {{ .root.Release.Name }}
app.kubernetes.io/component: {{ .name }}
{{- end }}

{{/* The release tag: global.imageTag, else the chart's appVersion. */}}
{{- define "otomo.tag" -}}
{{- default .Chart.AppVersion .Values.global.imageTag -}}
{{- end }}

{{/* "true" when the service is on: not disabled, and its profile (if any) is on. */}}
{{- define "otomo.enabled" -}}
{{- $on := ne (toString .svc.enabled) "false" -}}
{{- if and $on .svc.profile -}}
{{- $on = index .root.Values.profiles .svc.profile | default false -}}
{{- end -}}
{{- if $on }}true{{ end -}}
{{- end }}

{{/*
The image reference: svc.imageRef, else global.images[<name>] (from images.lock), else
<registry>/otomo-<name>:<tag>.
*/}}
{{- define "otomo.image" -}}
{{- $g := .root.Values.global -}}
{{- if .svc.imageRef -}}
{{- .svc.imageRef -}}
{{- else if not .svc.image -}}
{{- fail (printf "services.%s: set imageRef (no published image)" .name) -}}
{{- else if hasKey ($g.images | default dict) .svc.image -}}
{{- index $g.images .svc.image -}}
{{- else -}}
{{- printf "%s/otomo-%s:%s" (trimSuffix "/" $g.imageRegistry) .svc.image (include "otomo.tag" .root) -}}
{{- end -}}
{{- end }}

{{/* A Postgres URL. dict {root, db, host, port}. The password is $(KEY), expanded by the kubelet. */}}
{{- define "otomo.dbUrl" -}}
{{- printf "postgres://%s:$(%s)@%s:%v/%s?sslmode=%s" .db.role .db.passwordKey .host .port .db.name .root.Values.database.sslmode -}}
{{- end }}

{{/* env entries for a secret key in secrets.env. dict {root, name, key, optional} */}}
{{- define "otomo.secretEnv" -}}
- name: {{ .name }}
  valueFrom:
    secretKeyRef:
      name: {{ .root.Values.secrets.env }}
      key: {{ .key }}
      {{- if .optional }}
      optional: true
      {{- end }}
{{- end }}

{{/*
The container environment of a service. Secret-backed variables come first, because the kubelet
expands $(VAR) only from variables defined earlier in the list.
*/}}
{{- define "otomo.env" -}}
{{- $root := .root -}}
{{- $svc := .svc -}}
{{- $db := $root.Values.database -}}
{{- range $svc.databases }}
{{ include "otomo.secretEnv" (dict "root" $root "name" .passwordKey "key" .passwordKey) }}
{{- end }}
{{- $vk := $svc.valkey | default dict -}}
{{- $useValkey := and $vk.prefix (or (not $vk.limiter) $root.Values.valkey.sharedLimiters) -}}
{{- if $useValkey }}
{{ include "otomo.secretEnv" (dict "root" $root "name" "VALKEY_PASSWORD" "key" "VALKEY_PASSWORD") }}
{{- end }}
{{- range $svc.secretEnv }}
{{ include "otomo.secretEnv" (dict "root" $root "name" .name "key" .key "optional" .optional) }}
{{- end }}
{{- range $svc.databases }}
{{- $base := trimSuffix "_DATABASE_URL" .urlVar }}
{{- if $db.pgbouncer.enabled }}
- name: {{ .urlVar }}
  value: {{ include "otomo.dbUrl" (dict "root" $root "db" . "host" $db.pgbouncer.host "port" $db.pgbouncer.port) | quote }}
- name: {{ $base }}_DATABASE_DIRECT_URL
  value: {{ include "otomo.dbUrl" (dict "root" $root "db" . "host" $db.host "port" $db.port) | quote }}
{{- else }}
- name: {{ .urlVar }}
  value: {{ include "otomo.dbUrl" (dict "root" $root "db" . "host" $db.host "port" $db.port) | quote }}
{{- end }}
{{- if $db.readHost }}
- name: {{ $base }}_DATABASE_READ_URL
  value: {{ include "otomo.dbUrl" (dict "root" $root "db" . "host" $db.readHost "port" $db.readPort) | quote }}
{{- end }}
{{- end }}
{{- if $useValkey }}
{{- $dbn := ternary $root.Values.valkey.sharedLimiterDb $vk.db (eq (toString $vk.limiter) "true") }}
{{- if $root.Values.valkey.sentinel.enabled }}
{{- /* Sentinel form (design/46 §5): the first address in the host, the rest as &addr=, and the
       master set the client asks the Sentinels about. */ -}}
{{- $addrs := splitList "," (nospace $root.Values.valkey.sentinel.addrs) }}
{{- $more := "" }}
{{- range rest $addrs }}{{ $more = printf "%s&addr=%s" $more . }}{{ end }}
- name: {{ $vk.prefix }}_VALKEY_URL
  value: {{ printf "valkey://default:$(VALKEY_PASSWORD)@%s/%v?master_set=%s%s" (first $addrs) $dbn $root.Values.valkey.sentinel.masterName $more | quote }}
{{- else }}
- name: {{ $vk.prefix }}_VALKEY_URL
  value: {{ printf "valkey://default:$(VALKEY_PASSWORD)@%s:%v/%v" $root.Values.valkey.host $root.Values.valkey.port $dbn | quote }}
{{- end }}
{{- end }}
{{- range $k, $v := $svc.env }}
- name: {{ $k }}
  value: {{ tpl (toString $v) $root | quote }}
{{- end }}
{{- end }}

{{/*
Volumes and mounts. dict {root, name, svc}. Secrets named by an empty value under .Values.secrets
are skipped, so an optional secret (cdn, chatTranslation) is simply not mounted.
*/}}
{{- define "otomo.volumes" -}}
{{- $root := .root -}}
{{- range $i, $k := .svc.privateKeys }}
- name: key-src-{{ $i }}
  secret:
    secretName: {{ index $root.Values.secrets $k.secret }}
    defaultMode: 0444
- name: key-{{ $i }}
  emptyDir:
    medium: Memory
    sizeLimit: 1Mi
{{- end }}
{{- range $i, $m := .svc.secretMounts }}
{{- $name := index $root.Values.secrets $m.secret }}
{{- if $name }}
- name: secret-{{ $i }}
  secret:
    secretName: {{ $name }}
    defaultMode: 0440
{{- end }}
{{- end }}
{{- range .svc.claims }}
- name: claim-{{ .claim }}
  persistentVolumeClaim:
    claimName: otomo-{{ .claim }}
{{- end }}
{{- if .svc.adminUiEnvJson }}
- name: adminui-env
  configMap:
    name: otomo-adminui-env
{{- end }}
- name: tmp
  emptyDir:
    sizeLimit: 64Mi
{{- end }}

{{- define "otomo.mounts" -}}
{{- $root := .root -}}
{{- range $i, $k := .svc.privateKeys }}
- name: key-{{ $i }}
  mountPath: {{ $k.path }}
  readOnly: true
{{- end }}
{{- range $i, $m := .svc.secretMounts }}
{{- if index $root.Values.secrets $m.secret }}
- name: secret-{{ $i }}
  mountPath: {{ $m.path }}
  readOnly: true
{{- end }}
{{- end }}
{{- range .svc.claims }}
- name: claim-{{ .claim }}
  mountPath: {{ .path }}
  readOnly: {{ .readOnly | default false }}
{{- end }}
{{- if .svc.adminUiEnvJson }}
- name: adminui-env
  mountPath: /usr/share/nginx/html/admin/env.json
  subPath: env.json
  readOnly: true
{{- end }}
- name: tmp
  mountPath: /tmp
{{- end }}

{{/*
The init container that copies private keys into memory-backed volumes with mode 0400, owned by
the service's user. auth, admin-auth and the allocator refuse a key group or other can read.
*/}}
{{- define "otomo.keyInit" -}}
{{- if .svc.privateKeys }}
- name: private-keys
  image: {{ .root.Values.keyCopyImage }}
  imagePullPolicy: {{ .root.Values.global.imagePullPolicy }}
  command: ["/bin/sh", "-ec"]
  args:
    - |
      {{- range $i, $k := .svc.privateKeys }}
      for f in /key-src/{{ $i }}/*; do cp -L "$f" /key/{{ $i }}/; done
      chmod 0400 /key/{{ $i }}/*
      {{- end }}
  securityContext:
    runAsNonRoot: true
    runAsUser: 65532
    runAsGroup: 65532
    allowPrivilegeEscalation: false
    readOnlyRootFilesystem: true
    capabilities: {drop: [ALL]}
  volumeMounts:
    {{- range $i, $k := .svc.privateKeys }}
    - {name: key-src-{{ $i }}, mountPath: /key-src/{{ $i }}, readOnly: true}
    - {name: key-{{ $i }}, mountPath: /key/{{ $i }}}
    {{- end }}
{{- end }}
{{- end }}

{{/* Probes from svc.probes: {port, liveness, readiness} or {tcp}. */}}
{{- define "otomo.probes" -}}
{{- $p := .svc.probes | default dict -}}
{{- if $p.tcp }}
readinessProbe:
  tcpSocket: {port: {{ $p.tcp }}}
  periodSeconds: 10
livenessProbe:
  tcpSocket: {port: {{ $p.tcp }}}
  periodSeconds: 20
  failureThreshold: 3
{{- else if $p.port }}
startupProbe:
  httpGet: {path: {{ $p.liveness }}, port: {{ $p.port }}}
  periodSeconds: 5
  failureThreshold: 60
readinessProbe:
  httpGet: {path: {{ $p.readiness }}, port: {{ $p.port }}}
  periodSeconds: 10
  timeoutSeconds: 3
  failureThreshold: 3
livenessProbe:
  httpGet: {path: {{ $p.liveness }}, port: {{ $p.port }}}
  periodSeconds: 20
  timeoutSeconds: 3
  failureThreshold: 3
{{- end }}
{{- end }}
