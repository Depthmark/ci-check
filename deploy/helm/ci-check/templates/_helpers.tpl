{{- define "ci-check.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/* The release name alone when it already contains the chart name. */}}
{{- define "ci-check.fullname" -}}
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

{{- define "ci-check.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
app.kubernetes.io/part-of: {{ include "ci-check.name" . }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/* app.kubernetes.io/name is the program and not the chart: the sandbox's
policies let in the pods named checks-service, and no other pod of the release. */}}
{{- define "ci-check.operator.selectorLabels" -}}
app.kubernetes.io/name: pool-operator
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{- define "ci-check.service.selectorLabels" -}}
app.kubernetes.io/name: checks-service
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{- define "ci-check.image" -}}
{{- $repo := .Values.image.repository -}}
{{- with .Values.image.registry }}{{ $repo = printf "%s/%s" . $repo }}{{ end -}}
{{- if .Values.image.digest -}}
{{- printf "%s@%s" $repo .Values.image.digest -}}
{{- else -}}
{{- printf "%s:%s" $repo (.Values.image.tag | default .Chart.AppVersion) -}}
{{- end -}}
{{- end }}

{{/* What the operator would refuse at startup, refused here with the value's
name. values.schema.json covers types and unknown values; required ones are
here, since a schema would also refuse a bare `helm lint`. */}}
{{- define "ci-check.validate" -}}
{{- if not .Values.sandbox.networkPolicy -}}
{{- fail "sandbox.networkPolicy is required: cilium or kubernetes, the kind this cluster enforces" -}}
{{- end -}}
{{- if eq .Values.sandbox.namespace .Release.Namespace -}}
{{- fail "sandbox.namespace must differ from the release's namespace: the operator would close its own network" -}}
{{- end -}}
{{- if and .Values.github.appId (not .Values.github.existingSecret) -}}
{{- fail "github.existingSecret is required with github.appId: the Secret with the App's private-key.pem and webhook-secret" -}}
{{- end -}}
{{- end }}
