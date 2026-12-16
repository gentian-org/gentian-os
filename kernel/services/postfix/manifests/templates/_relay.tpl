{{- /*
The provider Postfix hands mail on to, read from the Cluster claim, which the
mail ApplicationSet hands this chart as a values file (.Values.spec). A commit
to the claim is a sync of this chart, so a relay named after the install
(mail.host, mail.port, mail.ssl) is taken without an install run.

The claim in git carries only what was written: the API server's defaults are
not on it, so each field takes the XRD's default here.
*/ -}}

{{- define "postfix.mail" -}}
{{- toYaml (dig "mail" dict ((.Values.spec | default dict))) -}}
{{- end -}}

{{- /* postfix.relayHost: the claim's mail.host, empty while it names none. */ -}}
{{- define "postfix.relayHost" -}}
{{- dig "host" "" (fromYaml (include "postfix.mail" .)) -}}
{{- end -}}

{{- /* postfix.relayPort: the claim's mail.port, 587 unless stated. */ -}}
{{- define "postfix.relayPort" -}}
{{- dig "port" 587 (fromYaml (include "postfix.mail" .)) | int -}}
{{- end -}}

{{- /* postfix.relaySSL: "true" where the claim's mail.ssl says TLS from the
     first byte. */ -}}
{{- define "postfix.relaySSL" -}}
{{- ternary "true" "false" (eq (toString (dig "ssl" false (fromYaml (include "postfix.mail" .)))) "true") -}}
{{- end -}}

{{- /* postfix.lastHop: how Postfix hands mail on. The claim's mail.lastHop,
     else direct where the mailboxes are hosted and no provider is named, else
     through the provider -- the rule the installer applies
     (scripts/lib/mail-lib.sh gentian_mail_last_hop). */ -}}
{{- define "postfix.lastHop" -}}
{{- $hop := dig "lastHop" "" (fromYaml (include "postfix.mail" .)) -}}
{{- if not $hop }}{{ $hop = ternary "direct" "provider" (and (eq .Values.mailboxes "hosted") (not (include "postfix.relayHost" .))) }}{{ end -}}
{{- if not (has $hop (list "provider" "direct")) }}{{ fail (printf "the claim's mail.lastHop must be provider or direct, not %q" $hop) }}{{ end -}}
{{- $hop -}}
{{- end -}}
