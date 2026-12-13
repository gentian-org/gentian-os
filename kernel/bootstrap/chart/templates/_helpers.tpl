{{/*
ns — the kernel namespace with a function, from kernel/namespaces.yaml as the
installer passed it in: {{ include "ns" (list . "edge") }}. A function the
layout does not have fails the render, which is the point: nothing here can
address a namespace by a name of its own.
*/}}
{{- define "ns" -}}
{{- $root := index . 0 -}}
{{- $fn := index . 1 -}}
{{- $found := "" -}}
{{- range $root.Values.namespaces.kernel }}{{ if eq .function $fn }}{{ $found = .name }}{{ end }}{{ end -}}
{{- if not $found }}{{ fail (printf "kernel/namespaces.yaml has no kernel namespace with function %q (was it passed as .Values.namespaces?)" $fn) }}{{ end -}}
{{- $found -}}
{{- end -}}

{{- /*
  gentianOsRevision: the git revision every Application on the gentian-os
  repository follows. The installer passes this checkout's commit, which the
  operator image is built from (gentian_os_revision); the branch only where
  it passes none.
*/ -}}
{{- define "gentianOsRevision" -}}
{{ .Values.gentianOsRevision | default .Values.gentianOsBranch }}
{{- end -}}

{{- /* sizeParameters (list . "<component>" "<values path of its requests>"
     ["<values path of its limits>"]) -- the component's cpu and memory
     request at the cluster's size, as Helm parameters for the chart that
     runs it, and its memory limit when the row gives one and the path of
     the chart's limits is named. Nothing when the row passed
     in (.Values.sizes) does not name the component: its chart's own requests
     then apply. */ -}}
{{- define "sizeParameters" -}}
{{- $root := index . 0 -}}{{- $component := index . 1 -}}{{- $path := index . 2 -}}
{{- with index ($root.Values.sizes | default dict) $component }}
- name: {{ $path }}.cpu
  value: {{ .cpu | toString | quote }}
  forceString: true
- name: {{ $path }}.memory
  value: {{ .memory | toString | quote }}
  forceString: true
{{- if and .memoryLimit (gt (len $) 3) }}
- name: {{ index $ 3 }}.memory
  value: {{ .memoryLimit | toString | quote }}
  forceString: true
{{- end }}
{{- end }}
{{- end -}}

{{- /* issuerHostAliases -- the host-table entry of a pod that is told the
     kernel realm's issuer and nothing else, and so dials id.<kernelDomain>
     itself: the name at the address of the platform's Service of the edge
     (waysIn.edge), as a list for a pod's hostAliases. Nothing on a cluster
     without a kernel domain, and nothing while the installer passed no
     address. */ -}}
{{- define "issuerHostAliases" -}}
{{- $address := toString (dig "edge" "" (.Values.waysIn | default dict)) -}}
{{- if and $address .Values.kernelDomain -}}
- ip: {{ $address | quote }}
  hostnames:
  - {{ printf "id.%s" .Values.kernelDomain | quote }}
{{- end -}}
{{- end -}}
