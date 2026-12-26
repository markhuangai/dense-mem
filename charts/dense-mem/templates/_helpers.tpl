{{- define "dense.selector" -}}
app.kubernetes.io/name: dense-mem
app.kubernetes.io/instance: {{ .Release.Name | quote }}
{{- end }}

{{- define "dense.peer" -}}
namespaceSelector:
  matchLabels:
    kubernetes.io/metadata.name: {{ .namespace | quote }}
podSelector:
  matchLabels:
    app.kubernetes.io/name: {{ .name | quote }}
    app.kubernetes.io/instance: {{ .instance | quote }}
{{- end }}

{{/* Restrict both the pod mounts and credential-file environment to enabled features. */}}
{{- define "dense.files" -}}
POSTGRES_DSN_FILE: postgres-dsn
AI_API_KEY_FILE: embedding-key
{{- if .Values.secrets.verifierKey }}
AI_VERIFIER_API_KEY_FILE: verifier-key
{{- end }}
{{- if .Values.secrets.verifierHeaders }}
AI_VERIFIER_HEADERS_FILE: verifier-headers
{{- end }}
{{- if ne .Values.settings.ai.decision.provider "disabled" }}
AI_DECISION_API_KEY_FILE: decision-key
{{- end }}
{{- if .Values.secrets.traceHeaders }}
OTLP_TRACE_HEADERS_FILE: trace-headers
{{- end }}
{{- if .Values.secrets.metricHeaders }}
OTLP_METRIC_HEADERS_FILE: metric-headers
{{- end }}
{{- end }}

{{- define "dense.config" -}}
{{- $cfg := deepCopy .Values.settings -}}
{{- $_ := set $cfg "version" 2 -}}
{{- $_ := set $cfg.app "user_portal_base_path" "/" -}}
{{- $_ := set $cfg "control" (dict "http_addr" ":8090") -}}
{{- $_ := set $cfg.ai.decision "auth_mode" "api_key" -}}
{{- $distributed := eq .Values.coordination "redis" -}}
{{- $_ := set $cfg "coordination" (dict "distributed_required" $distributed) -}}
{{- if $distributed -}}
{{- $_ := set $cfg "redis" (dict "addr" (printf "%s:%d" .Values.redis.host (int .Values.redis.port)) "db" 0 "tls_enabled" true) -}}
{{- end -}}
{{- toYaml $cfg -}}
{{- end }}

{{- define "dense.validate" -}}
{{- $v := .Values -}}
{{- $c := $v.settings -}}
{{- $p := $c.postgres -}}
{{- if not (regexMatch "^[a-z][a-z0-9-]*$" .Release.Name) -}}
{{- fail "use a DNS label beginning with a letter for the release" -}}
{{- end -}}
{{- if eq $v.coordination "redis" -}}
  {{- if or (not $v.redis.host) (lt (int $v.redis.port) 1) (gt (int $v.redis.port) 65535) -}}
    {{- fail "set the external Redis primary host and TCP port" -}}
  {{- end -}}
  {{- if regexMatch "^[0-9.]+$" $v.redis.host -}}
    {{- if ne (len (splitList "." $v.redis.host)) 4 }}{{ fail "invalid Redis IPv4 address" }}{{ end -}}
    {{- range splitList "." $v.redis.host -}}
      {{- if or (not (regexMatch "^(0|[1-9][0-9]{0,2})$" .)) (gt (int .) 255) }}{{ fail "invalid Redis IPv4 address" }}{{ end -}}
    {{- end -}}
  {{- end -}}
{{- else if or (ne $v.coordination "fenced-local") (ne (int $v.replicas) 1) $v.redis.host $v.redis.caConfigMap -}}
  {{- fail "fenced-local requires one replica with no Redis endpoint or CA" -}}
{{- end -}}
{{- if or (lt (int $p.migration_timeout_seconds) 1) (gt (int $p.migration_timeout_seconds) 86400) -}}
{{- fail "set a finite migration timeout between 1 and 86400 seconds" -}}
{{- end -}}
{{- if or (gt (int $p.max_idle_conns) (int $p.max_open_conns)) (ge (int $p.advisory_lock_concurrency) (int $p.max_open_conns)) -}}
{{- fail "idle connections must fit the pool and locks must leave a query slot" -}}
{{- end -}}
{{- if and $v.secrets.verifierHeaders (not $c.ai.verifier.api_url) -}}
{{- fail "verifier headers require an explicit verifier URL" -}}
{{- end -}}
{{- if and $c.ai.verifier.api_url (not $v.secrets.verifierKey) -}}
{{- fail "a dedicated verifier URL requires secrets.verifierKey" -}}
{{- end -}}
{{- if gt (int $c.ai.verifier.max_candidate_context_tokens) (int $c.ai.verifier.max_input_tokens) -}}
{{- fail "verifier candidate context exceeds the input budget" -}}
{{- end -}}
{{- $d := $c.ai.decision -}}
{{- if and (ne $d.provider "disabled") (or (not $d.api_url) (not $d.model) (gt (int $d.max_question_input_tokens) (int $d.max_input_tokens))) -}}
{{- fail "enabled Decisions require a URL, model and question budget within the input budget" -}}
{{- end -}}
{{- if or (eq $v.secrets.runtime $v.secrets.scrape) (has $v.ingress.tlsSecret (list $v.secrets.runtime $v.secrets.scrape)) -}}
{{- fail "keep runtime, scrape and TLS Secrets separate" -}}
{{- end -}}
{{- if and $v.ingress.enabled (or (not $v.ingress.host) (not $v.peers.gateways)) -}}
{{- fail "TLS ingress requires a host and trusted gateway peers" -}}
{{- end -}}
{{- if and (or $v.serviceMonitor.enabled $v.peers.monitors) (not (and $c.telemetry.enabled $v.peers.monitors)) -}}
{{- fail "scraping requires enabled telemetry and explicit monitor peers" -}}
{{- end -}}
{{- $o := $c.otlp -}}
{{- if and $o.enabled (or (not $c.telemetry.enabled) (not (or $o.trace_endpoint $o.metric_endpoint))) -}}
{{- fail "OTLP requires telemetry and at least one endpoint" -}}
{{- end -}}
{{- if or (and $v.secrets.traceHeaders (not (and $o.enabled $o.trace_endpoint))) (and $v.secrets.metricHeaders (not (and $o.enabled $o.metric_endpoint))) -}}
{{- fail "header files require their enabled OTLP destination" -}}
{{- end -}}
{{- end }}
