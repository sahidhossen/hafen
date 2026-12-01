{{/*
The chart name, used as app.kubernetes.io/name.
*/}}
{{- define "hafen.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
The prefix of every object name. A release called "hafen" gets plain "hafen"
so the names match the kustomize install in config/default.
*/}}
{{- define "hafen.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else if contains (include "hafen.name" .) .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name (include "hafen.name" .) | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}

{{- define "hafen.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Labels for every object the chart owns. Pod templates use the selector labels
instead, because the router pods must carry managed-by=hafen.
*/}}
{{- define "hafen.labels" -}}
helm.sh/chart: {{ include "hafen.chart" . }}
{{ include "hafen.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{- define "hafen.selectorLabels" -}}
app.kubernetes.io/name: {{ include "hafen.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{- define "hafen.operator.fullname" -}}
{{- printf "%s-controller-manager" (include "hafen.fullname" .) | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "hafen.operator.selectorLabels" -}}
{{ include "hafen.selectorLabels" . }}
app.kubernetes.io/component: operator
{{- end }}

{{- define "hafen.operator.serviceAccountName" -}}
{{- default (include "hafen.operator.fullname" .) .Values.operator.serviceAccount.name }}
{{- end }}

{{- define "hafen.router.fullname" -}}
{{- printf "%s-router" (include "hafen.fullname" .) | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "hafen.router.selectorLabels" -}}
{{ include "hafen.selectorLabels" . }}
app.kubernetes.io/component: router
{{- end }}

{{/*
The label selector the operator uses to find the router pods it scrapes for
held requests, as a comma separated string for --router-selector.
*/}}
{{- define "hafen.router.selector" -}}
{{- $labels := include "hafen.router.selectorLabels" . | fromYaml }}
{{- $pairs := list }}
{{- range $k := keys $labels | sortAlpha }}
{{- $pairs = append $pairs (printf "%s=%s" $k (get $labels $k)) }}
{{- end }}
{{- join "," $pairs }}
{{- end }}

{{- define "hafen.router.serviceAccountName" -}}
{{- default (include "hafen.router.fullname" .) .Values.router.serviceAccount.name }}
{{- end }}

{{/*
Image reference for a component. Usage:
include "hafen.image" (dict "image" .Values.operator.image "root" .)
*/}}
{{- define "hafen.image" -}}
{{- $tag := default .root.Chart.AppVersion .image.tag }}
{{- if .image.digest }}
{{- printf "%s:%s@%s" .image.repository $tag .image.digest }}
{{- else }}
{{- printf "%s:%s" .image.repository $tag }}
{{- end }}
{{- end }}

{{/*
The rules of a Role or ClusterRole in files/rbac, which make helm-sync copies
from config/rbac so the chart grants exactly what the kustomize install does.
*/}}
{{- define "hafen.rbacRules" -}}
{{- $role := .root.Files.Get (printf "files/rbac/%s" .file) | fromYaml }}
{{- if not $role.rules }}
{{- fail (printf "files/rbac/%s has no rules; run make helm-sync" .file) }}
{{- end }}
{{- toYaml $role.rules }}
{{- end }}
