{{- define "external-services.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "external-services.fullname" -}}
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

{{- define "external-services.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "external-services.labels" -}}
helm.sh/chart: {{ include "external-services.chart" . }}
{{ include "external-services.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/part-of: external-services
{{- end }}

{{- define "external-services.selectorLabels" -}}
app.kubernetes.io/name: {{ include "external-services.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{- define "external-services.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "external-services.fullname" .) .Values.serviceAccount.name }}
{{- else }}
{{- default "default" .Values.serviceAccount.name }}
{{- end }}
{{- end }}

{{- define "external-services.image" -}}
{{- printf "%s:%s" .Values.image.repository (default .Chart.AppVersion .Values.image.tag) }}
{{- end }}

{{/* Image for health-check pods; falls back to the operator image. */}}
{{- define "external-services.probeImage" -}}
{{- with .Values.healthCheckPods.image }}
{{- if .repository }}
{{- printf "%s:%s" .repository (default $.Chart.AppVersion .tag) }}
{{- else }}
{{- include "external-services.image" $ }}
{{- end }}
{{- end }}
{{- end }}

{{/* Operator config file (see operator/internal/config). */}}
{{- define "external-services.config" -}}
{{- $hc := .Values.healthCheckPods -}}
{{- $probe := dict "image" (include "external-services.probeImage" .) "imagePullPolicy" (default .Values.image.pullPolicy $hc.image.pullPolicy) "startingDeadlineSeconds" (int $hc.startingDeadlineSeconds) "successfulJobsHistoryLimit" (int $hc.successfulJobsHistoryLimit) "failedJobsHistoryLimit" (int $hc.failedJobsHistoryLimit) -}}
{{- with $hc.imagePullSecrets }}
{{- $secrets := list }}
{{- range . }}{{ $secrets = append $secrets (dict "name" .) }}{{ end }}
{{- $_ := set $probe "imagePullSecrets" $secrets }}
{{- end }}
{{- with $hc.resources }}{{ $_ := set $probe "resources" . }}{{ end }}
{{- with $hc.nodeSelector }}{{ $_ := set $probe "nodeSelector" . }}{{ end }}
{{- with $hc.tolerations }}{{ $_ := set $probe "tolerations" . }}{{ end }}
{{- with $hc.affinity }}{{ $_ := set $probe "affinity" . }}{{ end }}
{{- with $hc.priorityClassName }}{{ $_ := set $probe "priorityClassName" . }}{{ end }}
{{- with $hc.podLabels }}{{ $_ := set $probe "podLabels" . }}{{ end }}
{{- with $hc.podAnnotations }}{{ $_ := set $probe "podAnnotations" . }}{{ end }}
{{- with $hc.serviceAccountName }}{{ $_ := set $probe "serviceAccountName" . }}{{ end }}
{{- with $hc.defaultCABundle }}
{{- if and .configMapName .secretName }}
{{- fail "healthCheckPods.defaultCABundle: set configMapName or secretName, not both" }}
{{- end }}
{{- if .configMapName }}
{{- $_ := set $probe "defaultCABundle" (dict "configMapName" .configMapName "key" (default "ca.crt" .key)) }}
{{- else if .secretName }}
{{- $_ := set $probe "defaultCABundle" (dict "secretName" .secretName "key" (default "ca.crt" .key)) }}
{{- end }}
{{- end }}
{{- dict "probe" $probe "dnsRefreshInterval" .Values.dnsRefreshInterval "resyncInterval" .Values.resyncInterval | toYaml }}
{{- end }}
