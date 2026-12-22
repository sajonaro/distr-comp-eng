{{- define "dce.labels" -}}
app.kubernetes.io/name: dce
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}

{{/* The data volume as a pod volume source; claim wins over hostPath. */}}
{{- define "dce.dataSource" -}}
{{- if .Values.data.claim -}}
persistentVolumeClaim: {claimName: {{ .Values.data.claim }}, readOnly: true}
{{- else if .Values.data.hostPath -}}
hostPath: {path: {{ .Values.data.hostPath }}, type: DirectoryOrCreate}
{{- else -}}
{{ fail "data: set data.claim (a ReadWriteMany PVC) or data.hostPath" }}
{{- end -}}
{{- end }}

{{/* DCE_DATA: the default data volume of DagRuns. */}}
{{- define "dce.dataEnv" -}}
{{- if .Values.data.claim -}}
{{ dict "claim" .Values.data.claim | toJson }}
{{- else -}}
{{ dict "host_path" .Values.data.hostPath | toJson }}
{{- end -}}
{{- end }}

{{/* The Secret that holds the database URL. */}}
{{- define "dce.dbSecret" -}}
{{- .Values.database.existingSecret | default (printf "%s-db" .Release.Name) -}}
{{- end }}
