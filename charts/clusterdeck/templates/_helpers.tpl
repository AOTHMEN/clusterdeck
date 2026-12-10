{{- define "clusterdeck.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "clusterdeck.fullname" -}}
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

{{- define "clusterdeck.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" }}
{{ include "clusterdeck.selectorLabels" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{- define "clusterdeck.selectorLabels" -}}
app.kubernetes.io/name: {{ include "clusterdeck.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{- define "clusterdeck.image" -}}
{{ .Values.image.repository }}:{{ .Values.image.tag | default .Chart.AppVersion }}
{{- end }}

{{/*
Security context of the pods. On OpenShift the restricted-v2 SCC assigns the UID and GID of the namespace's range:
a fixed runAsUser / runAsGroup would be refused, so they are left out.
*/}}
{{- define "clusterdeck.podSecurityContext" -}}
{{- $psc := deepCopy .Values.podSecurityContext -}}
{{- if include "clusterdeck.openshift" . -}}
{{- $_ := unset $psc "runAsUser" -}}
{{- $_ := unset $psc "runAsGroup" -}}
{{- end -}}
{{- toYaml $psc -}}
{{- end -}}

{{/*
OpenShift mode. Read through dig: an upgrade with --reuse-values keeps the values of the previous release, which may
not have the "openshift" key at all.
*/}}
{{- define "clusterdeck.openshift" -}}
{{- if dig "openshift" "enabled" false (.Values | toYaml | fromYaml) }}true{{ end -}}
{{- end -}}
