{{/*
ns — the kernel namespace with a function, from kernel/namespaces.yaml (the
chart's files/namespaces.yaml is that file):
{{ include "ns" (list . "edge") }}. A function the layout does not have fails
the render, which is the point: nothing here can address a namespace by a
name of its own.
*/}}
{{- define "ns" -}}
{{- $root := index . 0 -}}
{{- $fn := index . 1 -}}
{{- $found := "" -}}
{{- range ($root.Files.Get "files/namespaces.yaml" | fromYaml).kernel }}{{ if eq .function $fn }}{{ $found = .name }}{{ end }}{{ end -}}
{{- if not $found }}{{ fail (printf "kernel/namespaces.yaml has no kernel namespace with function %q" $fn) }}{{ end -}}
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

{{- /*
  sizes -- what each component requests on this cluster, as YAML: the row of
  kernel/sizes.yaml (the chart's files/sizes.yaml is that file) the claim's
  size names, and over it what the claim's requests say for a component.
  Every value is a string. A size the table does not have fails the render,
  and so does a request for something that is no cpu, memory or memoryLimit
  of a component in the row: nothing would read it, and the component would
  keep the request it was meant to lose.
*/ -}}
{{- define "sizes" -}}
{{- $claim := include "claim" . | fromYaml -}}
{{- $size := toString $claim.size -}}
{{- $table := (.Files.Get "files/sizes.yaml" | fromYaml).cluster | default dict -}}
{{- if not (hasKey $table $size) }}{{ fail (printf "size: %q is no size of kernel/sizes.yaml; it is one of: %s" $size (keys $table | sortAlpha | join ", ")) }}{{ end -}}
{{- $row := dict -}}
{{- range $component, $request := index $table $size -}}
{{- $strings := dict -}}
{{- range $key, $value := $request }}{{ $_ := set $strings $key (toString $value) }}{{ end -}}
{{- $_ := set $row $component $strings -}}
{{- end -}}
{{- range $component, $request := ($claim.requests | default dict) -}}
{{- range $key, $value := $request -}}
{{- if not (and (has $key (list "cpu" "memory" "memoryLimit")) (hasKey $row $component) (hasKey (index $row $component) $key)) }}{{ fail (printf "requests: %s.%s is no cpu, memory or memoryLimit of a component in kernel/sizes.yaml at size %s" $component $key $size) }}{{ end -}}
{{- $_ := set (index $row $component) $key (toString $value) -}}
{{- end -}}
{{- end -}}
{{- toYaml $row -}}
{{- end -}}

{{- /* sizeParameters (list . "<component>" "<values path of its requests>"
     ["<values path of its limits>"]) -- the component's cpu and memory
     request on this cluster (the "sizes" helper), as Helm parameters for the
     chart that runs it, and its memory limit when the row gives one and the
     path of the chart's limits is named. Nothing for a component the row
     does not name: its chart's own requests then apply. */ -}}
{{- define "sizeParameters" -}}
{{- $root := index . 0 -}}{{- $component := index . 1 -}}{{- $path := index . 2 -}}
{{- with index (include "sizes" $root | fromYaml) $component }}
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
{{- $claim := include "claim" . | fromYaml -}}
{{- if and $address $claim.kernelDomain -}}
- ip: {{ $address | quote }}
  hostnames:
  - {{ printf "id.%s" $claim.kernelDomain | quote }}
{{- end -}}
{{- end -}}

{{- /*
  claim -- the Cluster claim's spec as this chart reads it, as YAML: what the
  claim says (.Values.spec; clusters/<cluster>/kernel/claims/cluster.yaml is
  passed as a values file as it is, and its spec is the key) laid over the
  defaults the Cluster XRD gives (claimDefaults, generated). A template reads
  it once: {{- $claim := include "claim" . | fromYaml }}. Every setting the
  claim models is read here and nowhere else, so the chart rendered from the
  file alone is the chart the cluster's settings describe.
*/ -}}
{{- define "claim" -}}
{{- mergeOverwrite (include "claimDefaults" . | fromYaml) (deepCopy (.Values.spec | default dict)) | toYaml -}}
{{- end -}}

{{- /* claim.acmeStaging -- "true" where the claim asks Let's Encrypt's
     staging endpoint (certificates.acmeEnv), "false" otherwise. */ -}}
{{- define "claim.acmeStaging" -}}
{{- $claim := include "claim" . | fromYaml -}}
{{- eq (dig "certificates" "acmeEnv" "" $claim | toString) "staging" | toString -}}
{{- end -}}

{{- /* claim.dns01Issuer -- the ClusterIssuer tenant certificates are
     requested from, by the rule the installer names the issuers it creates
     with (gentian_dns01_cluster_issuer_name): the ACME endpoint and the DNS
     provider. */ -}}
{{- define "claim.dns01Issuer" -}}
{{- $claim := include "claim" . | fromYaml -}}
{{- $provider := dig "certificates" "dnsProvider" "" $claim | default "cloudflare" -}}
{{- if eq (include "claim.acmeStaging" .) "true" -}}
{{- printf "letsencrypt-staging-dns01-%s" $provider -}}
{{- else -}}
{{- printf "letsencrypt-dns01-%s" $provider -}}
{{- end -}}
{{- end -}}

{{- /* claim.mailboxes -- where people's mailboxes are (mail.mailboxes: none,
     hosted, outside). A claim that does not say follows mail.serviceMode,
     its shorthand: internal is hosted, external outside, relay none. */ -}}
{{- define "claim.mailboxes" -}}
{{- $claim := include "claim" . | fromYaml -}}
{{- $named := dig "mail" "mailboxes" "" $claim | toString -}}
{{- if $named -}}
{{- $named -}}
{{- else -}}
{{- $mode := dig "mail" "serviceMode" "" $claim | toString -}}
{{- if eq $mode "internal" -}}hosted{{- else if eq $mode "external" -}}outside{{- else -}}none{{- end -}}
{{- end -}}
{{- end -}}

{{- /* claim.listener (list . "<submission|imaps>") -- whether the mail edge
     serves that port for mail clients (mail.listeners.<port>), as "true" or
     "false"; empty where the claim does not say, which keeps it served. A
     boolean false is a statement, so it is told from an absent key. */ -}}
{{- define "claim.listener" -}}
{{- $claim := include "claim" (index . 0) | fromYaml -}}
{{- $listeners := dig "mail" "listeners" dict $claim | default dict -}}
{{- $value := index $listeners (index . 1) -}}
{{- if not (kindIs "invalid" $value) -}}{{- toString $value -}}{{- end -}}
{{- end -}}

{{- /* platform.proxyProtocol -- "true" where the load balancers of this cluster's
     platform send the PROXY protocol (gentianos.io/proxy-protocol in the
     entry's lbAnnotations in kernel/platforms.yaml), else "false". */ -}}
{{- define "platform.proxyProtocol" -}}
{{- $entry := index (.Values.platforms | default dict) (.Values.platform | toString) | default dict -}}
{{- eq (toString (index ($entry.lbAnnotations | default dict) "gentianos.io/proxy-protocol")) "true" | toString -}}
{{- end -}}

{{- /*
  rootValues -- the values the root Application (templates/bootstrap-root.yaml)
  hands this chart, as YAML: every value the installer passes that is neither
  a file of this repository nor a field of the Cluster claim. A chart version
  nobody named is left out, so that the operator chart works it out.

  The three switches are on by construction: the root Application exists from
  the moment the operator, the ApplicationSets and Headlamp's OIDC all are.
  installer.applies is off: the two objects the installer applies itself are
  not Argo CD's.
*/ -}}
{{- define "rootValues" -}}
{{- $values := dict
    "cluster" (.Values.cluster | toString)
    "stage" (.Values.stage | toString)
    "platform" (.Values.platform | toString)
    "osRepo" (.Values.osRepo | default "https://github.com/gentian-org/gentian-os")
    "gentianOsBranch" (.Values.gentianOsBranch | toString)
    "gentianOsRevision" (.Values.gentianOsRevision | toString)
    "deployments" (dict
        "repo" (.Values.deployments.repo | toString)
        "revision" (.Values.deployments.revision | default "main" | toString)
        "cluster" (.Values.deployments.cluster | toString))
    "waysIn" (dict
        "edge" (dig "edge" "" (.Values.waysIn | default dict) | toString)
        "submission" (dig "submission" "" (.Values.waysIn | default dict) | toString))
    "openbao" (dict
        "storage" (.Values.openbao.storage | toString)
        "transitStorage" (.Values.openbao.transitStorage | toString))
    "signing" (dict "keys" (.Values.signing.keys | default list))
    "appsets" (dict "enabled" true)
    "operator" (dict "enabled" true "tag" (.Values.operator.tag | toString))
    "headlamp" (dict "oidc" (dict "enabled" true))
    "installer" (dict "applies" false)
-}}
{{- range $key := list "desktop" "adminConsole" "concierge" "homesync" "porter" "liaison" -}}
{{- with dig $key "chartVersion" "" $.Values.AsMap -}}
{{- $_ := set $values $key (dict "chartVersion" (toString .)) -}}
{{- end -}}
{{- end -}}
{{- with dig "storageClass" "" (.Values.root | default dict) -}}
{{- $_ := set $values "spec" (dict "storageClass" (toString .)) -}}
{{- end -}}
{{- toYaml $values -}}
{{- end -}}
