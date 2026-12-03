{{- define "mikrotik-nms.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "mikrotik-nms.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{- define "mikrotik-nms.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "mikrotik-nms.labels" -}}
helm.sh/chart: {{ include "mikrotik-nms.chart" . }}
{{ include "mikrotik-nms.selectorLabels" . }}
app.kubernetes.io/version: {{ include "mikrotik-nms.imageTag" . | trunc 63 | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/part-of: mikrotik-nms
{{- end }}

{{- define "mikrotik-nms.selectorLabels" -}}
app.kubernetes.io/name: {{ include "mikrotik-nms.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{- define "mikrotik-nms.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "mikrotik-nms.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{- define "mikrotik-nms.imageTag" -}}
{{- default .Chart.AppVersion .Values.image.tag }}
{{- end }}

{{- define "mikrotik-nms.backendImage" -}}
{{- printf "%s:%s" .Values.image.backend.repository (include "mikrotik-nms.imageTag" .) }}
{{- end }}

{{- define "mikrotik-nms.frontendImage" -}}
{{- printf "%s:%s" .Values.image.frontend.repository (include "mikrotik-nms.imageTag" .) }}
{{- end }}

{{/* Name of the Secret with the secret environment variables. */}}
{{- define "mikrotik-nms.secretName" -}}
{{- if .Values.secrets.existingSecret }}
{{- .Values.secrets.existingSecret }}
{{- else }}
{{- printf "%s-secrets" (include "mikrotik-nms.fullname" .) }}
{{- end }}
{{- end }}

{{/* True when the pod should load a Secret through envFrom. */}}
{{- define "mikrotik-nms.hasSecret" -}}
{{- if or .Values.secrets.existingSecret .Values.secrets.create }}true{{- end }}
{{- end }}

{{- define "mikrotik-nms.claimName" -}}
{{- default (printf "%s-data" (include "mikrotik-nms.fullname" .)) .Values.persistence.existingClaim }}
{{- end }}
