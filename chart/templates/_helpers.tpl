{{- define "solarbank-bot.name" -}}
{{- .Chart.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "solarbank-bot.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{- define "solarbank-bot.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{ include "solarbank-bot.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end -}}

{{- define "solarbank-bot.selectorLabels" -}}
app.kubernetes.io/name: {{ include "solarbank-bot.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{- define "solarbank-bot.secretName" -}}
{{- if .Values.solix.existingSecret -}}
{{- .Values.solix.existingSecret -}}
{{- else -}}
{{- include "solarbank-bot.fullname" . -}}
{{- end -}}
{{- end -}}

{{- define "solarbank-bot.clientID" -}}
{{- if .Values.mqtt.clientID -}}
{{- .Values.mqtt.clientID -}}
{{- else -}}
{{- printf "%s-%s" .Release.Namespace (include "solarbank-bot.fullname" .) | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}
