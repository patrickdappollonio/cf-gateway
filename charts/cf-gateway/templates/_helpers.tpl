{{- define "cf-gateway.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- define "cf-gateway.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name (include "cf-gateway.name" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}
{{- define "cf-gateway.selectorLabels" -}}
{{- $name := include "cf-gateway.name" . -}}
app.kubernetes.io/name: {{ ternary "cf-gateway" $name (eq $name "cloudflared") | quote }}
app.kubernetes.io/instance: {{ .Release.Name | quote }}
{{- end -}}
{{- define "cf-gateway.labels" -}}
{{ include "cf-gateway.selectorLabels" . }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" }}
{{- end -}}
{{- define "cf-gateway.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (include "cf-gateway.fullname" .) .Values.serviceAccount.name -}}
{{- else -}}
{{- .Values.serviceAccount.name -}}
{{- end -}}
{{- end -}}

{{- define "cf-gateway.clusterRBACName" -}}
{{- printf "%s.%s" .Release.Namespace (include "cf-gateway.fullname" .) -}}
{{- end -}}

{{- define "cf-gateway.connectorName" -}}
{{- $name := include "cf-gateway.fullname" . -}}
{{- if gt (len $name) 52 -}}
{{- $name = printf "%s-%s" ($name | trunc 43 | trimSuffix "-") ($name | sha256sum | trunc 8) -}}
{{- end -}}
{{- printf "%s-connectors" $name -}}
{{- end -}}
