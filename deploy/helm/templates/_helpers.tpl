{{- /*
Copyright 2026 Revington
SPDX-License-Identifier: Apache-2.0

The chart's shared templates. docs/operations/01-deployment-topologies.md
"T4" is its specification.
*/ -}}

{{- /*
ruralz.labels are the labels of an object of a component; ruralz.selector
those that select its pods, which never change: neither the chart's version
nor the image's is among them, so an upgrade replaces no pod by itself.
*/ -}}
{{- define "ruralz.selector" -}}
app.kubernetes.io/name: ruralz
app.kubernetes.io/instance: {{ .root.Release.Name }}
app.kubernetes.io/component: {{ .component }}
{{- end }}

{{- define "ruralz.labels" -}}
{{ include "ruralz.selector" . }}
app.kubernetes.io/managed-by: {{ .root.Release.Service }}
app.kubernetes.io/version: {{ .root.Chart.AppVersion | replace "+" "_" | trunc 63 | quote }}
helm.sh/chart: {{ printf "%s-%s" .root.Chart.Name .root.Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- /*
ruralz.image is an image of the release: image.tag, a tag that may carry a
digest as TAG@sha256:<64 hex>, or else the chart's appVersion.
*/ -}}
{{- define "ruralz.image" -}}
ghcr.io/ravindu-rev/{{ .name }}:{{ .image.tag | default .root.Chart.AppVersion }}
{{- end }}

{{- /*
ruralz.podSecurity and ruralz.containerSecurity meet the restricted Pod
Security Standard. fsGroup lets the images' user, 65532, read the mounted
Secrets and write its volume; OnRootMismatch sets the volume's modes once,
so the private keys a process writes there stay its own.
*/ -}}
{{- define "ruralz.podSecurity" -}}
runAsNonRoot: true
runAsUser: 65532
runAsGroup: 65532
fsGroup: 65532
fsGroupChangePolicy: OnRootMismatch
seccompProfile:
  type: RuntimeDefault
{{- end }}

{{- define "ruralz.containerSecurity" -}}
allowPrivilegeEscalation: false
readOnlyRootFilesystem: true
capabilities:
  drop:
    - ALL
{{- end }}

{{- /*
ruralz.memoryLimit is GOMEMLIMIT for a container memory limit: 90% of it,
in MiB.
*/ -}}
{{- define "ruralz.memoryLimit" -}}
{{- $number := regexFind "^[0-9.]+" . -}}
{{- $units := dict "" 1.0 "k" 1e3 "M" 1e6 "G" 1e9 "T" 1e12 "Ki" 1024.0 "Mi" 1048576.0 "Gi" 1073741824.0 "Ti" 1099511627776.0 -}}
{{- printf "%.0fMiB" (divf (mulf (float64 $number) (get $units (trimPrefix $number .)) 0.9) 1048576.0) -}}
{{- end }}

{{- /*
ruralz.zoneShare is one zone's share of the Nodes at minimum scale over
three zones, at least one: what an update, an eviction or a scale-down may
take at a time.
*/ -}}
{{- define "ruralz.zoneShare" -}}
{{- max 1 (div (int .Values.nodes.autoscaling.minReplicas) 3) -}}
{{- end }}

{{- /*
ruralz.spread spreads a component's pods over the zones, which no pod may
unbalance, and prefers different Kubernetes nodes within a zone, as the
scheduler does by default only for pods without a constraint of their own.
*/ -}}
{{- define "ruralz.spread" -}}
- maxSkew: 1
  topologyKey: topology.kubernetes.io/zone
  whenUnsatisfiable: DoNotSchedule
  labelSelector:
    matchLabels:
      {{- include "ruralz.selector" . | nindent 6 }}
- maxSkew: 1
  topologyKey: kubernetes.io/hostname
  whenUnsatisfiable: ScheduleAnyway
  labelSelector:
    matchLabels:
      {{- include "ruralz.selector" . | nindent 6 }}
{{- end }}

{{- /*
ruralz.secretKeys are the keys of a Secret of the release's namespace, as a
JSON object with the Secret's data under them; none when the Secret does not
exist or Helm renders without access to the cluster.
*/ -}}
{{- define "ruralz.secretKeys" -}}
{{- $secret := lookup "v1" "Secret" .root.Release.Namespace .name | default dict -}}
{{- get $secret "data" | default dict | toJson -}}
{{- end }}

{{- /*
ruralz.adminEnv are the admin port's settings: each only for a file its
Secret holds, because a process refuses to start on a setting whose file
does not exist.
*/ -}}
{{- define "ruralz.adminEnv" -}}
{{- $keys := include "ruralz.secretKeys" . | fromJson }}
{{- if hasKey $keys "token" }}
- name: RURALZ_ADMIN_TOKEN_FILE
  value: {{ .dir }}/token
{{- end }}
{{- if hasKey $keys "metrics-token" }}
- name: RURALZ_ADMIN_METRICS_TOKEN_FILE
  value: {{ .dir }}/metrics-token
{{- end }}
{{- if and (hasKey $keys "tls.crt") (hasKey $keys "tls.key") }}
- name: RURALZ_ADMIN_TLS_DIR
  value: {{ .dir }}
{{- end }}
{{- end }}

{{- /*
ruralz.probes are a container's probes on its admin port, over TLS when the
Secret of the admin port holds a certificate. The readiness probe finds a
process that stopped serving within the 5 s accept window of its Drain.
*/ -}}
{{- define "ruralz.probes" -}}
{{- $keys := include "ruralz.secretKeys" . | fromJson }}
{{- $scheme := ternary "HTTPS" "HTTP" (and (hasKey $keys "tls.crt") (hasKey $keys "tls.key")) }}
startupProbe:
  httpGet:
    path: /healthz
    port: admin
    scheme: {{ $scheme }}
  periodSeconds: 2
  timeoutSeconds: 2
  failureThreshold: 60
livenessProbe:
  httpGet:
    path: /healthz
    port: admin
    scheme: {{ $scheme }}
  periodSeconds: 10
  timeoutSeconds: 5
  failureThreshold: 3
readinessProbe:
  httpGet:
    path: /readyz
    port: admin
    scheme: {{ $scheme }}
  periodSeconds: 2
  timeoutSeconds: 2
  failureThreshold: 2
{{- end }}

{{- /*
ruralz.nodesConfig is the Nodes' RURALZ_CONFIG: nodes.config, or else this
release's Ruralz Control. ruralz.nodesMode is the mode its scheme selects:
control, oci or path.
*/ -}}
{{- define "ruralz.nodesConfig" -}}
{{- if .Values.nodes.config -}}
{{- .Values.nodes.config -}}
{{- else if .Values.control.enabled -}}
ruralz-control://{{ .Release.Name }}-control-stream.{{ .Release.Namespace }}.svc:8091
{{- end -}}
{{- end }}

{{- define "ruralz.nodesMode" -}}
{{- $config := include "ruralz.nodesConfig" . -}}
{{- if hasPrefix "ruralz-control://" $config -}}control
{{- else if hasPrefix "oci://" $config -}}oci
{{- else -}}path
{{- end -}}
{{- end }}

{{- /*
ruralz.postgresDriver is "true" in the chart of a release that serves the
postgres driver of the Control Store, Planned (M4: Multi-region). Without it
checks.yaml refuses the driver, before an upgrade replaces a replica by one that
does not start.
*/ -}}
{{- define "ruralz.postgresDriver" -}}
{{- end }}

{{- /*
ruralz.onPostgres is "true" when the release keeps its Control Store in
PostgreSQL. Its replicas join nothing and do not listen on 8092.
*/ -}}
{{- define "ruralz.onPostgres" -}}
{{- if eq "postgres" (toString (get .Values.control.config "controlStore" | default dict).driver) -}}
true
{{- end -}}
{{- end }}

{{- /*
ruralz.conversionWebhook is "true" in the chart of a release that serves more
than one version of ruralz.io, whose ruralz-control answers the conversion
requests of the API server on 8093. It brings the port, its
Service, the right to name that in the CustomResourceDefinitions and the Job
that takes it out again.
*/ -}}
{{- define "ruralz.conversionWebhook" -}}
true
{{- end }}

{{- /*
ruralz.definitions are the names of the CustomResourceDefinitions of
ruralz.io, separated by commas.
*/ -}}
{{- define "ruralz.definitions" -}}
{{- list "gateways" "routes" "upstreams" "policies" "plugins" "consumers" "aiproviders" "aimodels" "environments" "clusters" | join ".ruralz.io," -}}.ruralz.io
{{- end }}

{{- /*
ruralz.cleanupJob is "true" when an uninstall runs the clean-up Job:
control.cleanupJob is not false, which is also so when the values of an
earlier chart lack it, and the release's leader may name its webhook in the
CustomResourceDefinitions.
*/ -}}
{{- define "ruralz.cleanupJob" -}}
{{- $control := .Values.control -}}
{{- $wanted := or (not (hasKey $control "cleanupJob")) $control.cleanupJob -}}
{{- if and $wanted $control.enabled (get $control.config "crd" | default dict).bindings (include "ruralz.conversionWebhook" .) -}}
true
{{- end -}}
{{- end }}

{{- /*
ruralz.helper is the rest of a container that runs the chart's helper
program, which the ruralz-control image holds.
*/ -}}
{{- define "ruralz.helper" -}}
image: {{ include "ruralz.image" (dict "root" . "name" "ruralz-control" "image" .Values.control.image) }}
terminationMessagePolicy: FallbackToLogsOnError
securityContext:
  {{- include "ruralz.containerSecurity" . | nindent 2 }}
{{- end }}

{{- /*
ruralz.logLevel passes RURALZ_LOG_LEVEL of the control pods' environment
Secret to a container that needs nothing else of it.
*/ -}}
{{- define "ruralz.logLevel" -}}
- name: RURALZ_LOG_LEVEL
  valueFrom:
    secretKeyRef:
      name: {{ .Release.Name }}-control-env
      key: RURALZ_LOG_LEVEL
      optional: true
{{- end }}

{{- /*
ruralz.jobFlags are the flags that both the bootstrap and the replacement Job
take. Without --join-secret they mint no join token.
*/ -}}
{{- define "ruralz.jobFlags" -}}
{{- $release := .Release.Name -}}
- --statefulset={{ $release }}-control
- --selector=app.kubernetes.io/name=ruralz,app.kubernetes.io/instance={{ $release }},app.kubernetes.io/component=control
- --labels=app.kubernetes.io/name=ruralz,app.kubernetes.io/instance={{ $release }},app.kubernetes.io/managed-by=ruralz-control-kube
{{- if not (include "ruralz.onPostgres" .) }}
- --join-secret={{ $release }}-control-join
{{- end }}
- --pins={{ $release }}-enrollment-pins
- --marker={{ $release }}-control-installed
- --replacement-secret={{ $release }}-control-replacement
{{- end }}

{{- /*
ruralz.jobResources are the resources of the helper's Jobs.
*/ -}}
{{- define "ruralz.jobResources" -}}
requests:
  cpu: 100m
  memory: 128Mi
limits:
  cpu: 100m
  memory: 128Mi
{{- end }}
