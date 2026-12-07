{{- define "otel-shop.name" -}}
{{- .Chart.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}

{{- define "otel-shop.fullname" -}}
{{- if contains .Chart.Name .Release.Name -}}
{{- .Release.Name | trunc 63 | trimSuffix "-" -}}
{{- else -}}
{{- printf "%s-%s" .Release.Name .Chart.Name | trunc 63 | trimSuffix "-" -}}
{{- end -}}
{{- end -}}

{{/* Common labels, without instance: combine with selectorLabels. */}}
{{- define "otel-shop.labels" -}}
helm.sh/chart: {{ printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" }}
app.kubernetes.io/part-of: {{ include "otel-shop.name" . }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end -}}

{{/* Common labels for objects that have no component selector. */}}
{{- define "otel-shop.allLabels" -}}
{{ include "otel-shop.labels" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end -}}

{{/* Selector labels for one component: (dict "root" $ "component" "orders") */}}
{{- define "otel-shop.selectorLabels" -}}
app.kubernetes.io/name: {{ .component }}
app.kubernetes.io/instance: {{ .root.Release.Name }}
{{- end -}}

{{- define "otel-shop.image" -}}
{{- $tag := default .root.Chart.AppVersion .root.Values.image.tag -}}
{{- printf "%s/%s%s:%s" .root.Values.image.registry .root.Values.image.repositoryPrefix .component $tag -}}
{{- end -}}

{{- define "otel-shop.collectorEndpoint" -}}
{{- printf "http://%s-collector:4317" (include "otel-shop.fullname" .) -}}
{{- end -}}

{{- define "otel-shop.serviceURL" -}}
{{- printf "http://%s-%s:%v" (include "otel-shop.fullname" .root) .component (index .root.Values.services .component).port -}}
{{- end -}}

{{/* Environment shared by every service container. */}}
{{- define "otel-shop.commonEnv" -}}
- name: OTEL_SERVICE_NAME
  value: {{ .component | quote }}
- name: OTEL_EXPORTER_OTLP_ENDPOINT
  value: {{ include "otel-shop.collectorEndpoint" .root | quote }}
- name: OTEL_EXPORTER_OTLP_INSECURE
  value: "true"
- name: K8S_POD_NAME
  valueFrom: { fieldRef: { fieldPath: metadata.name } }
- name: K8S_NAMESPACE
  valueFrom: { fieldRef: { fieldPath: metadata.namespace } }
- name: K8S_NODE_NAME
  valueFrom: { fieldRef: { fieldPath: spec.nodeName } }
- name: OTEL_RESOURCE_ATTRIBUTES
  value: "k8s.pod.name=$(K8S_POD_NAME),k8s.namespace.name=$(K8S_NAMESPACE),k8s.node.name=$(K8S_NODE_NAME),service.instance.id=$(K8S_POD_NAME)"
- name: DEPLOYMENT_ENVIRONMENT
  value: {{ .root.Values.environment | quote }}
- name: SERVICE_VERSION
  value: {{ default .root.Chart.AppVersion .root.Values.image.tag | quote }}
- name: TRACE_SAMPLE_RATIO
  value: {{ .root.Values.telemetry.traceSampleRatio | quote }}
- name: METRIC_EXPORT_INTERVAL
  value: {{ .root.Values.telemetry.metricExportInterval | quote }}
- name: LOG_LEVEL
  value: {{ .root.Values.telemetry.logLevel | quote }}
{{- end -}}
