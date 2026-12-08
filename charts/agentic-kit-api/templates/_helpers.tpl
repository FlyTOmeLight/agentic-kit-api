{{/*
Bounded K8s resource/label names (<= 63 chars, DNS-1123 safe) for up to 53-char Helm release names.
*/}}
{{- define "agentic-kit-api.metricsServiceName" -}}
{{- $full := printf "%s-api-metrics" .Release.Name -}}
{{- if le (len $full) 63 -}}
  {{- $full -}}
{{- else -}}
  {{- printf "%s-%s-api-metrics" (.Release.Name | trunc 42 | trimSuffix "-") (sha256sum .Release.Name | trunc 8) -}}
{{- end -}}
{{- end -}}

{{- define "agentic-kit-api.serviceMonitorName" -}}
{{- $full := printf "%s-api" .Release.Name -}}
{{- if le (len $full) 63 -}}
  {{- $full -}}
{{- else -}}
  {{- printf "%s-%s-api" (.Release.Name | trunc 50 | trimSuffix "-") (sha256sum .Release.Name | trunc 8) -}}
{{- end -}}
{{- end -}}

{{- define "agentic-kit-api.prometheusRuleName" -}}
{{- $full := printf "%s-alerts" .Release.Name -}}
{{- if le (len $full) 63 -}}
  {{- $full -}}
{{- else -}}
  {{- printf "%s-%s-alerts" (.Release.Name | trunc 47 | trimSuffix "-") (sha256sum .Release.Name | trunc 8) -}}
{{- end -}}
{{- end -}}

{{/*
Parse and validate metrics.adminListen ONLY when metrics.service or metrics.serviceMonitor is enabled.
When both are disabled, returns "" so legacy adminListen values (e.g. 127.0.0.1:0) remain untouched.
Rejects invalid host:port syntax, leading-zero/out-of-range ports, and IPv4/IPv6 loopback binds.
*/}}
{{- define "agentic-kit-api.metricsAdminPort" -}}
{{- $metrics := default dict .Values.metrics -}}
{{- $svc := default dict $metrics.service -}}
{{- $sm := default dict $metrics.serviceMonitor -}}
{{- if or $svc.enabled $sm.enabled -}}
  {{- $addr := trim (default "" $metrics.adminListen) -}}
  {{- if $addr -}}
    {{- if not (regexMatch "^(\\[[^\\]]+\\]|[^:]*):([0-9]+)$" $addr) -}}
      {{- fail (printf "metrics.adminListen %q must be a valid host:port (e.g. :9090, 0.0.0.0:9090, or [::]:9090)" $addr) -}}
    {{- end -}}
    {{- $hostRaw := regexReplaceAll "^(\\[[^\\]]+\\]|[^:]*):([0-9]+)$" $addr "${1}" -}}
    {{- $portStr := regexReplaceAll "^(\\[[^\\]]+\\]|[^:]*):([0-9]+)$" $addr "${2}" -}}
    {{- if not (regexMatch "^[1-9][0-9]*$" $portStr) -}}
      {{- fail (printf "metrics.adminListen %q port must be a decimal integer 1..65535 without leading zeros" $addr) -}}
    {{- end -}}
    {{- $port := atoi $portStr -}}
    {{- if or (lt $port 1) (gt $port 65535) (eq $port 8080) -}}
      {{- fail (printf "metrics.adminListen %q port must be a dedicated admin port 1..65535 (not external API port 8080)" $addr) -}}
    {{- end -}}
    {{- $host := trimPrefix "[" (trimSuffix "]" (lower $hostRaw)) -}}
    {{- if or (eq $host "localhost") (hasSuffix ".localhost" $host) (regexMatch "^127\\." $host) (regexMatch "^(0*:)+0*1$" $host) (regexMatch "^(0*:)*:0*1$" $host) (regexMatch "^(0*:)+0*ffff:(127\\.|0*7f[0-9a-f]{2}:[0-9a-f]{1,4}$)" $host) -}}
      {{- fail (printf "metrics.adminListen %q binds loopback and is unreachable from Kubernetes Service/ServiceMonitor; use :%s or 0.0.0.0:%s" $addr $portStr $portStr) -}}
    {{- end -}}
    {{- $portStr -}}
  {{- end -}}
{{- end -}}
{{- end -}}
