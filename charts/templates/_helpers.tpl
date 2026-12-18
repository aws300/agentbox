{{/* Names and labels. */}}
{{- define "agentbox.fullname" -}}
{{- if contains "agentbox" .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-agentbox" .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{- define "agentbox.labels" -}}
app.kubernetes.io/name: agentbox
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" }}
{{- end -}}

{{/* Selector labels of a component: backend, viewer-backend, viewer-frontend,
     playground-backend, playground-frontend. */}}
{{- define "agentbox.selector" -}}
app.kubernetes.io/name: agentbox
app.kubernetes.io/instance: {{ .root.Release.Name }}
app.kubernetes.io/component: {{ .component }}
{{- end -}}

{{- define "agentbox.serviceAccountName" -}}
{{- .Values.agentbox.serviceAccount.name | default (include "agentbox.fullname" .) -}}
{{- end -}}

{{/* server.public_url. */}}
{{- define "agentbox.publicUrl" -}}
{{- .Values.agentbox.publicUrl | default (printf "https://%s" .Values.agentbox.host) | trimSuffix "/" -}}
{{- end -}}

{{/* true when the replicas share state in Redis. */}}
{{- define "agentbox.hasRedis" -}}
{{- if or .Values.agentbox.redis.dsn .Values.agentbox.serverConfig.existingSecret -}}true{{- end -}}
{{- end -}}

{{/* Number of backend replicas; fails rendering when it cannot be served. */}}
{{- define "agentbox.replicas" -}}
{{- $r := .Values.agentbox.replicas -}}
{{- if kindIs "invalid" $r -}}
{{- $r = ternary 2 1 (eq (include "agentbox.hasRedis" .) "true") -}}
{{- end -}}
{{- $r = int $r -}}
{{- if and (gt $r 1) (ne (include "agentbox.hasRedis" .) "true") -}}
{{- fail (printf "agentbox.replicas is %d but agentbox.redis.dsn is empty: more than one replica needs Redis for shared resource records, quotas and tickets. Set agentbox.redis.dsn (or serverConfig.existingSecret), or agentbox.replicas: 1." $r) -}}
{{- end -}}
{{- $r -}}
{{- end -}}

{{/* Internal listener Service host, as the viewer reaches it. */}}
{{- define "agentbox.internalUrl" -}}
{{- printf "https://%s-internal.%s.svc.cluster.local:%d" (include "agentbox.fullname" .) .Release.Namespace (int .Values.agentbox.internal.port) -}}
{{- end -}}

{{/* The parent domain of sandbox.suffix: "-sbx.example.com" -> "example.com". */}}
{{- define "agentbox.sandboxParent" -}}
{{- regexReplaceAll "^[^.]*\\." (.Values.agentbox.sandbox.suffix | default "") "" -}}
{{- end -}}

{{/*
The Host header of a box in the suffix form, and nothing else. FULLY ANCHORED on purpose: the
route that uses it is on *.<parent domain>, which other routes share, and a looser expression
would take their traffic. The label is the backend's own (internal/config/sandboxhost.go): a
port without a leading zero, "-", the 32 hex digits of a box id; then the suffix, quoted, and an
optional port.
*/}}
{{- define "agentbox.sandboxHostRegex" -}}
{{- printf "^[1-9][0-9]{0,4}-[0-9a-f]{32}%s(:[0-9]+)?$" (regexQuoteMeta .Values.agentbox.sandbox.suffix) -}}
{{- end -}}

{{/* true when either sandbox form is set, so the sandbox route exists. */}}
{{- define "agentbox.hasSandbox" -}}
{{- if or .Values.agentbox.sandbox.domain .Values.agentbox.sandbox.suffix -}}true{{- end -}}
{{- end -}}

{{/* Scheduling of the viewer's and the playground's pods: their own, else the backend's.
     Call with (dict "root" . "own" .Values.viewer). */}}
{{- define "agentbox.scheduling" -}}
{{- with (.own.nodeSelector | default .root.Values.agentbox.nodeSelector) }}
nodeSelector:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- with (.own.tolerations | default .root.Values.agentbox.tolerations) }}
tolerations:
  {{- toYaml . | nindent 2 }}
{{- end }}
{{- end -}}

{{/* Checks that span several values. Included once, from the backend Deployment. */}}
{{- define "agentbox.validate" -}}
{{- $a := .Values.agentbox -}}
{{- if not $a.host -}}
{{- fail "agentbox.host is required" -}}
{{- end -}}
{{- if and $a.internal.enabled (not $a.internal.tlsSecretName) -}}
{{- fail "agentbox.internal.tlsSecretName is required when agentbox.internal.enabled is true (a Secret with tls.crt, tls.key and ca.crt)" -}}
{{- end -}}
{{- if hasKey ($a.config.server | default dict) "public_url" -}}
{{- fail "set agentbox.publicUrl (or agentbox.host), not agentbox.config.server.public_url: the chart builds the server section" -}}
{{- end -}}
{{- if hasKey ($a.config.policy | default dict) "files" -}}
{{- fail "agentbox.config.policy.files is built from agentbox.policies; put policy text there instead" -}}
{{- end -}}
{{- $d := $a.sandbox.domain | default "" -}}
{{- if $d -}}
{{- $pubHost := regexReplaceAll ":[0-9]+$" (get (urlParse (include "agentbox.publicUrl" .)) "host") "" -}}
{{- range $h := list $a.host $pubHost -}}
{{- if or (eq $h $d) (hasSuffix (printf ".%s" $d) $h) (hasSuffix (printf ".%s" $h) $d) -}}
{{- fail (printf "agentbox.sandbox.domain %q must be a domain separate from %q: what a box serves is untrusted web content" $d $h) -}}
{{- end -}}
{{- end -}}
{{- $v := .Values.viewer.host | default "" -}}
{{- if and .Values.viewer.enabled $v (or (eq $v $d) (hasSuffix (printf ".%s" $d) $v)) -}}
{{- fail (printf "viewer.host %q must not be under agentbox.sandbox.domain %q" $v $d) -}}
{{- end -}}
{{- $p := .Values.playground.host | default "" -}}
{{- if and .Values.playground.enabled $p (or (eq $p $d) (hasSuffix (printf ".%s" $d) $p)) -}}
{{- fail (printf "playground.host %q must not be under agentbox.sandbox.domain %q" $p $d) -}}
{{- end -}}
{{- end -}}
{{- $sfx := $a.sandbox.suffix | default "" -}}
{{- if $sfx -}}
{{- if $d -}}
{{- fail "set agentbox.sandbox.domain or agentbox.sandbox.suffix, not both" -}}
{{- end -}}
{{- if not (regexMatch "^-[a-z0-9-]+(\\.[a-z0-9-]+)+$" $sfx) -}}
{{- fail (printf "agentbox.sandbox.suffix %q must look like \"-sbx.example.com\": lower case, \"-\", a label part, then the parent domain" $sfx) -}}
{{- end -}}
{{- if gt (len (regexFind "^[^.]*" $sfx)) 25 -}}
{{- fail (printf "agentbox.sandbox.suffix %q: the part before the first dot is longer than 25 characters, which leaves no room for a port and a box id in one DNS label" $sfx) -}}
{{- end -}}
{{- if dig "e2b" "enabled" false ($a.config | default dict) -}}
{{- fail "agentbox.config.e2b.enabled needs agentbox.sandbox.domain: the E2B SDK builds <port>-<id>.<domain> itself, which the suffix form cannot serve" -}}
{{- end -}}
{{- $pubHost := regexReplaceAll ":[0-9]+$" (get (urlParse (include "agentbox.publicUrl" .)) "host") "" -}}
{{- $hosts := concat (list $a.host $pubHost) ($a.hostAliases | default list) -}}
{{- if .Values.viewer.enabled -}}
{{- $hosts = concat $hosts (list (.Values.viewer.host | default "")) (.Values.viewer.hostAliases | default list) -}}
{{- end -}}
{{- if .Values.playground.enabled -}}
{{- $hosts = concat $hosts (list (.Values.playground.host | default "")) (.Values.playground.hostAliases | default list) -}}
{{- end -}}
{{- range $h := $hosts -}}
{{- if hasSuffix $sfx (lower $h) -}}
{{- fail (printf "host %q ends with agentbox.sandbox.suffix %q: it would be served as a box" $h $sfx) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- if .Values.viewer.enabled -}}
{{- if not .Values.viewer.host -}}
{{- fail "viewer.host is required when viewer.enabled is true" -}}
{{- end -}}
{{- if not $a.internal.enabled -}}
{{- fail "viewer.enabled needs agentbox.internal.enabled: the viewer redeems view requests on the internal mTLS listener" -}}
{{- end -}}
{{- if not .Values.viewer.clientTlsSecretName -}}
{{- fail "viewer.clientTlsSecretName is required when viewer.enabled is true (a Secret with tls.crt, tls.key and ca.crt)" -}}
{{- end -}}
{{- if and (not .Values.viewer.oidc.dsn) (not .Values.viewer.backend.existingConfigSecret) -}}
{{- fail "viewer.oidc.dsn (or viewer.backend.existingConfigSecret) is required when viewer.enabled is true" -}}
{{- end -}}
{{- end -}}
{{- if .Values.playground.enabled -}}
{{- $pg := .Values.playground -}}
{{- if not $pg.host -}}
{{- fail "playground.host is required when playground.enabled is true" -}}
{{- end -}}
{{- if gt (int $pg.replicas) 1 -}}
{{- fail (printf "playground.replicas is %d: the playground keeps conversations, transcripts and artifacts in the memory and on the disk of one process, so it runs as one replica" (int $pg.replicas)) -}}
{{- end -}}
{{- if has $pg.host (concat (list $a.host) ($a.hostAliases | default list) (list (.Values.viewer.host | default "-"))) -}}
{{- fail (printf "playground.host %q must be a hostname of its own, not agentbox's or the viewer's" $pg.host) -}}
{{- end -}}
{{- if and $pg.delegation.agentId (not $pg.agentSecret.existingSecret) (not $pg.backend.existingConfigSecret) -}}
{{- fail "playground.delegation.agentId is set without playground.agentSecret.existingSecret: the backend refuses to start with an agent id and no secret" -}}
{{- end -}}
{{- if and $pg.agentSecret.existingSecret (not $pg.delegation.agentId) (not $pg.backend.existingConfigSecret) -}}
{{- fail "playground.agentSecret.existingSecret is set without playground.delegation.agentId: the backend refuses to start with a secret and no agent id" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/* The agentbox.yaml document. */}}
{{- define "agentbox.configYaml" -}}
{{- $a := .Values.agentbox -}}
{{- $c := deepCopy ($a.config | default dict) -}}
{{- $server := dict "public_url" (include "agentbox.publicUrl" .) -}}
{{- if $a.sandbox.domain -}}
{{- $_ := set $server "sandbox_domain" $a.sandbox.domain -}}
{{- end -}}
{{- if $a.sandbox.suffix -}}
{{- $_ := set $server "sandbox_suffix" $a.sandbox.suffix -}}
{{- end -}}
{{- if $a.sandbox.frameAncestors -}}
{{- $_ := set $server "sandbox_frame_ancestors" $a.sandbox.frameAncestors -}}
{{- end -}}
{{- if .Values.viewer.enabled -}}
{{- $_ := set $server "view_page_url" (printf "https://%s" .Values.viewer.host) -}}
{{- end -}}
{{- if $a.internal.enabled -}}
{{- $in := dict "addr" (printf "[::]:%d" (int $a.internal.port)) "cert_file" "/etc/agentbox/tls/tls.crt" "key_file" "/etc/agentbox/tls/tls.key" "client_ca_file" "/etc/agentbox/tls/ca.crt" -}}
{{- with $a.internal.allowedClientNames -}}
{{- $_ := set $in "allowed_client_names" . -}}
{{- end -}}
{{- $_ := set $server "internal" $in -}}
{{- end -}}
{{- with ($c.server | default dict).mcp -}}
{{- $_ := set $server "mcp" . -}}
{{- end -}}
{{- $_ := set $c "server" $server -}}
{{- $files := list -}}
{{- range $name, $text := ($a.policies | default dict) -}}
{{- if $text -}}
{{- $files = append $files (printf "/etc/agentbox/policies/%s" $name) -}}
{{- end -}}
{{- end -}}
{{- $policy := dict -}}
{{- with $files -}}
{{- $_ := set $policy "files" . -}}
{{- end -}}
{{- with ($c.policy | default dict).inline -}}
{{- $_ := set $policy "inline" . -}}
{{- end -}}
{{- $_ := set $c "policy" $policy -}}
{{- toYaml $c -}}
{{- end -}}

{{/* configs/config.yaml of the backend (common-go). */}}
{{- define "agentbox.serverConfigYaml" -}}
{{- $s := .Values.agentbox.serverConfig -}}
{{- $obs := .Values.agentbox.observability -}}
apis:
  httpAddr: "[::]:8080"
  grpcAddr: "[::]:8081"
  metricsAddr: "[::]:9090"
  tracing: {{ ne ($obs.traces.otlpEndpoint | default "") "" }}
  reflection: {{ $s.apis.reflection | default false }}
  {{- with $s.apis.timeouts }}
  timeouts:
    {{- toYaml . | nindent 4 }}
  {{- end }}
  {{- with ($s.apis.webSocket | default dict).allowedOrigins }}
  webSocket:
    allowedOrigins:
      {{- toYaml . | nindent 6 }}
  {{- end }}
log:
  {{- toYaml ($s.log | default (dict "level" "info")) | nindent 2 }}
dependencies:
  redis: {{ .Values.agentbox.redis.dsn | default "" | quote }}
{{- end -}}

{{/*
The procedures of agentbox.v1 that are served as Connect over WebSocket: its client and
bidirectional streams. The Gateway sends their WebSocket handshakes to the HTTP/1.1 port.
*/}}
{{- define "agentbox.webSocketProcedures" -}}
- /agentbox.v1.BoxService/ExecuteCommandStream
- /agentbox.v1.BoxService/Shell
{{- end -}}
