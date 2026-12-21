{{- define "vedasila.name" -}}
{{- if or (contains "." .Release.Name) (gt (len .Release.Name) 49) }}{{ fail "Use a release name of at most 49 characters without dots" }}{{ end -}}
{{- printf "vs-%s" .Release.Name -}}
{{- end }}

{{- define "vedasila.selector" -}}
app.kubernetes.io/name: vedasila
app.kubernetes.io/instance: {{ .Release.Name | quote }}
{{- end }}

{{- define "vedasila.labels" -}}
{{ include "vedasila.selector" . }}
app.kubernetes.io/managed-by: {{ .Release.Service | quote }}
helm.sh/chart: "vedasila-{{ .Chart.Version }}"
{{- end }}

{{- define "vedasila.credentials" -}}
{{- default (printf "%s-credentials" (include "vedasila.name" .)) .Values.existingSecret -}}
{{- end }}
