
{{/*
Expand the name of the chart.
*/}}
{{- define "gatekeeper.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
Create a default fully qualified app name.
We truncate at 63 chars because some Kubernetes name fields are limited to this (by the DNS naming spec).
If release name contains chart name it will be used as a full name.
*/}}
{{- define "gatekeeper.fullname" -}}
{{- if .Values.fullnameOverride -}}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- $name := default .Chart.Name .Values.nameOverride -}}
{{- if contains $name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}
{{- end -}}

{{/*
Create chart name and version as used by the chart label.
*/}}
{{- define "gatekeeper.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{/*
Adds additional pod labels to the common ones
*/}}
{{- define "gatekeeper.podLabels" -}}
{{- if .Values.podLabels }}
{{- toYaml .Values.podLabels }}
{{- end }}
{{- end -}}

{{/*
Adds additional controller-manager pod labels to the common ones
*/}}
{{- define "controllerManager.podLabels" -}}
{{- if .Values.controllerManager.podLabels }}
{{- toYaml .Values.controllerManager.podLabels }}
{{- end }}
{{- end -}}

{{/*
Adds additional audit pod labels to the common ones
*/}}
{{- define "audit.podLabels" -}}
{{- if .Values.audit.podLabels }}
{{- toYaml .Values.audit.podLabels }}
{{- end }}
{{- end -}}


{{/*
Mandatory labels
*/}}
{{- define "gatekeeper.mandatoryLabels" -}}
app: {{ include "gatekeeper.name" . }}
chart: {{ include "gatekeeper.name" . }}
gatekeeper.sh/system: "yes"
heritage: {{ .Release.Service }}
release: {{ .Release.Name }}
{{- end }}

{{/*
Common labels
*/}}
{{- define "gatekeeper.commonLabels" -}}
helm.sh/chart: {{ include "gatekeeper.chart" . }}
{{ include "gatekeeper.selectorLabels" . }}
{{- if .Chart.Version }}
app.kubernetes.io/version: {{ .Chart.Version | replace "+" "_" | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- if .Values.commonLabels }}
{{ toYaml .Values.commonLabels }}
{{- end }}
{{- end }}

{{/*
Common annotations
*/}}
{{- define "gatekeeper.commonAnnotations" -}}
{{- if .Values.commonAnnotations }}
{{ toYaml .Values.commonAnnotations }}
{{- end }}
{{- end }}

{{/*
Selector labels
*/}}
{{- define "gatekeeper.selectorLabels" -}}
app.kubernetes.io/name: {{ include "gatekeeper.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Output post install webhook probe container entry
*/}}
{{- define "gatekeeper.postInstallWebhookProbeContainer" -}}
- name: webhook-probe-post
  image: "{{ .Values.postInstall.probeWebhook.image.repository }}:{{ .Values.postInstall.probeWebhook.image.tag }}"
  imagePullPolicy: {{ .Values.postInstall.probeWebhook.image.pullPolicy }}
  command:
    - "curl"
  args:
    - "--retry"
    - "99999"
    - "--retry-connrefused"
    - "--retry-max-time"
    - "{{ .Values.postInstall.probeWebhook.waitTimeout }}"
    - "--retry-delay"
    - "1"
    - "--max-time"
    - "{{ .Values.postInstall.probeWebhook.httpTimeout }}"
    {{- if .Values.postInstall.probeWebhook.insecureHTTPS }}
    - "--insecure"
    {{- else }}
    - "--cacert"
    - /certs/ca.crt
    {{- end }}
    - "-v"
    - "https://gatekeeper-webhook-service.{{ .Release.Namespace }}.svc/v1/admitlabel?timeout=2s"
  resources:
  {{- toYaml .Values.postInstall.resources | nindent 4 }}
  securityContext:
    {{- if .Values.enableRuntimeDefaultSeccompProfile }}
    seccompProfile:
      type: RuntimeDefault
    {{- end }}
  {{- toYaml .Values.postInstall.securityContext | nindent 4 }}
  volumeMounts:
  - mountPath: /certs
    name: cert
    readOnly: true
{{- end -}}

{{/*
Output post install webhook probe volume entry
*/}}
{{- define "gatekeeper.postInstallWebhookProbeVolume" -}}
- name: cert
  secret:
    secretName: {{ .Values.externalCertInjection.secretName }}
{{- end -}}

{{/*
Extra volume mounts for audit and controller-manager pods
*/}}
{{- define "gatekeeper.extraVolumeMounts" -}}
{{- if .Values.extraVolumeMounts }}
{{- toYaml .Values.extraVolumeMounts }}
{{- end -}}
{{- end -}}

{{/*
Extra volume mounts for audit and controller-manager pods
*/}}
{{- define "gatekeeper.extraVolumes" -}}
{{- if .Values.extraVolumes }}
{{- toYaml .Values.extraVolumes }}
{{- end -}}
{{- end -}}

{{/*
Extra env vars for audit and controller-manager pods
*/}}
{{- define "gatekeeper.extraEnvs" -}}
{{- if .Values.extraEnvs }}
{{- toYaml .Values.extraEnvs }}
{{- end -}}
{{- end -}}

{{/*
Extra env vars for controller-manager pods
*/}}
{{- define "controllerManager.extraEnvs" -}}
{{- $env := .Values.controllerManager.extraEnvs | default list -}}
{{- if eq (get (.Values.validatingWebhookAnnotations | default dict) "gatekeeper.sh/webhook-routing") "automatic" -}}
{{- $env = append $env (dict "name" "GATEKEEPER_VALIDATING_WEBHOOK_ROUTING" "value" "automatic") -}}
{{- end -}}
{{- if eq (get (.Values.mutatingWebhookAnnotations | default dict) "gatekeeper.sh/webhook-routing") "automatic" -}}
{{- $env = append $env (dict "name" "GATEKEEPER_MUTATING_WEBHOOK_ROUTING" "value" "automatic") -}}
{{- end -}}
{{- if $env }}
{{- toYaml $env }}
{{- end -}}
{{- end -}}

{{/*
Extra env vars for audit pods
*/}}
{{- define "audit.extraEnvs" -}}
{{- if .Values.audit.extraEnvs }}
{{- toYaml .Values.audit.extraEnvs }}
{{- end -}}
{{- end -}}

{{/*
Mandatory namespace exemption for Gatekeeper.
Used in the NamespaceSelector of the Gatekeeper validating and mutating webhook to ensure
deployed namespace is exempted.
*/}}
{{- define "gatekeeper.mandatoryNamespaceExemption" -}}
"kubernetes.io/metadata.name":
  - {{ .Release.Namespace }}
{{- end -}}

{{/*
Returns "true" for true, t or 1 and "false" for false, f or 0, in any case.
Unset, null or "" returns the default; other values are returned unchanged.
Usage: include "gatekeeper.boolFlag" (dict "value" .Values.enableViolationExport "default" "true")
*/}}
{{- define "gatekeeper.boolFlag" -}}
{{- $value := toString .value -}}
{{- if or (kindIs "invalid" .value) (eq $value "") -}}
{{- .default -}}
{{- else if has (lower $value) (list "true" "t" "1") -}}
true
{{- else if has (lower $value) (list "false" "f" "0") -}}
false
{{- else -}}
{{- $value -}}
{{- end -}}
{{- end -}}

{{- define "gatekeeper.exportFlag" -}}
{{- include "gatekeeper.boolFlag" . -}}
{{- end -}}

{{- define "gatekeeper.auditTriggerFlag" -}}
{{- $flag := include "gatekeeper.boolFlag" (dict "value" .Values.enableAuditTrigger "default" "") -}}
{{- if not (has $flag (list "" "true" "false")) -}}
{{- fail "enableAuditTrigger must be a boolean" -}}
{{- end -}}
{{- $flag -}}
{{- end -}}

{{/*
Returns "true" if the chart creates the disk Connection: the disk backend and
either audit or admission export set to true.
*/}}
{{- define "gatekeeper.diskConnectionRendered" -}}
{{- $audit := include "gatekeeper.exportFlag" (dict "value" .Values.enableViolationExport "default" "false") -}}
{{- $admission := include "gatekeeper.exportFlag" (dict "value" .Values.enableAdmissionViolationExport "default" "false") -}}
{{- if and (eq (.Values.exportBackend | default "" | lower) "disk") (or (eq $audit "true") (eq $admission "true")) -}}
true
{{- else -}}
false
{{- end -}}
{{- end -}}
