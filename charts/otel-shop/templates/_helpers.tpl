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
{{- /* Exemplars come from the collector after tail sampling. */}}
- name: OTEL_METRICS_EXEMPLAR_FILTER
  value: always_off
- name: LOG_LEVEL
  value: {{ .root.Values.telemetry.logLevel | quote }}
{{- end -}}

{{/*
One collector tier: Deployment + Service, or StatefulSet + Service when
collector.queueStorage.persistence.enabled (one PersistentVolumeClaim per
pod, so the export queue survives the pod). Takes a dict with root, name,
component, replicas, args, env (map), headless (bool) and checksum, and
optionally autoscaled (bool: an autoscaler owns the replica count) and
drainSeconds (keep running this long after termination starts).
*/}}
{{- define "otel-shop.collector" -}}
{{- $root := .root }}
{{- $ctx := dict "root" $root "component" .component }}
{{- $pvc := $root.Values.collector.queueStorage.persistence }}
{{- $drain := int .drainSeconds }}
{{- if not (semverCompare ">=1.30.0-0" $root.Capabilities.KubeVersion.Version) }}{{ $drain = 0 }}{{ end }}
---
apiVersion: apps/v1
kind: {{ ternary "StatefulSet" "Deployment" $pvc.enabled }}
metadata:
  name: {{ .name }}
  labels:
    {{- include "otel-shop.labels" $root | nindent 4 }}
    {{- include "otel-shop.selectorLabels" $ctx | nindent 4 }}
spec:
  {{- if not .autoscaled }}
  replicas: {{ .replicas }}
  {{- end }}
  {{- if $pvc.enabled }}
  serviceName: {{ .name }}
  # Collectors share no state with each other: start and stop them all at
  # once rather than one by one.
  podManagementPolicy: Parallel
  # A claim outlives its pod: a replacement pod (rollout, eviction, node
  # drain) mounts the same volume and sends the backlog the old one left.
  # Scaling down keeps the claims of the removed pods, so scaling back up
  # picks their backlogs up again. Uninstalling deletes them unless
  # collector.queueStorage.persistence.retainOnUninstall.
  persistentVolumeClaimRetentionPolicy:
    whenScaled: Retain
    whenDeleted: {{ ternary "Retain" "Delete" $pvc.retainOnUninstall }}
  {{- end }}
  selector:
    matchLabels:
      {{- include "otel-shop.selectorLabels" $ctx | nindent 6 }}
  template:
    metadata:
      labels:
        {{- include "otel-shop.labels" $root | nindent 8 }}
        {{- include "otel-shop.selectorLabels" $ctx | nindent 8 }}
      annotations:
        checksum/config: {{ .checksum }}
    spec:
      automountServiceAccountToken: false
      securityContext:
        {{- toYaml $root.Values.podSecurityContext | nindent 8 }}
        {{- if $pvc.enabled }}
        # A fresh block volume's root is owned by root; make it writable by
        # the collector's group (only when the ownership is wrong, so a big
        # backlog does not slow every start).
        fsGroup: {{ $root.Values.podSecurityContext.runAsGroup }}
        fsGroupChangePolicy: OnRootMismatch
        {{- end }}
      {{- if $drain }}
      # The drain below, then the usual 30s to shut down.
      terminationGracePeriodSeconds: {{ add $drain 30 }}
      {{- end }}
      containers:
        - name: otel-collector
          image: "{{ $root.Values.collector.image.repository }}:{{ $root.Values.collector.image.tag }}"
          args:
            {{- toYaml .args | nindent 12 }}
          env:
            {{- range $k, $v := .env }}
            - name: {{ $k }}
              value: {{ $v | quote }}
            {{- end }}
            - name: GOMEMLIMIT
              value: "400MiB"
          ports:
            - { name: otlp-grpc, containerPort: 4317 }
            - { name: otlp-http, containerPort: 4318 }
            - { name: app-metrics, containerPort: 8889 }
            - { name: self-metrics, containerPort: 8888 }
            - { name: health, containerPort: 13133 }
          readinessProbe:
            httpGet: { path: /, port: health }
          livenessProbe:
            httpGet: { path: /, port: health }
          {{- if $drain }}
          # Gateways send here until DNS tells them otherwise: keep
          # receiving (see collector.scaleOut.drainSeconds).
          lifecycle:
            preStop:
              sleep: { seconds: {{ $drain }} }
          {{- end }}
          resources:
            {{- toYaml $root.Values.collector.resources | nindent 12 }}
          securityContext:
            {{- toYaml $root.Values.securityContext | nindent 12 }}
          volumeMounts:
            - name: config
              mountPath: /etc/otelcol
              readOnly: true
            # On-disk export queues (file_storage/queue in the configs).
            - name: queue
              mountPath: /var/lib/otelcol
      volumes:
        - name: config
          configMap:
            name: {{ include "otel-shop.fullname" $root }}-collector
        {{- if not $pvc.enabled }}
        # An emptyDir outlives container restarts (crash, OOM kill) but not
        # the pod: a rollout, eviction or drain drops the backlog. Turn on
        # collector.queueStorage.persistence to keep it.
        - name: queue
          emptyDir:
            sizeLimit: {{ $root.Values.collector.queueStorage.sizeLimit }}
        {{- end }}
  {{- if $pvc.enabled }}
  volumeClaimTemplates:
    - metadata:
        name: queue
        labels:
          {{- include "otel-shop.selectorLabels" $ctx | nindent 10 }}
      spec:
        accessModes: [ReadWriteOnce]
        {{- with $pvc.storageClassName }}
        storageClassName: {{ . | quote }}
        {{- end }}
        resources:
          requests:
            storage: {{ $pvc.size }}
  {{- end }}
---
apiVersion: v1
kind: Service
metadata:
  name: {{ .name }}
  labels:
    {{- include "otel-shop.labels" $root | nindent 4 }}
    {{- include "otel-shop.selectorLabels" $ctx | nindent 4 }}
spec:
  {{- if .headless }}
  # Headless: DNS returns every ready pod, which is what the gateways'
  # loadbalancing exporter hashes trace IDs onto.
  clusterIP: None
  {{- end }}
  selector:
    {{- include "otel-shop.selectorLabels" $ctx | nindent 4 }}
  ports:
    - { name: otlp-grpc, port: 4317, targetPort: otlp-grpc, appProtocol: grpc }
    - { name: otlp-http, port: 4318, targetPort: otlp-http }
    - { name: app-metrics, port: 8889, targetPort: app-metrics }
    - { name: self-metrics, port: 8888, targetPort: self-metrics }
{{- end -}}
