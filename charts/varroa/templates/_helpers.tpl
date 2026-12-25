{{/*
Common labels
*/}}
{{- define "varroa.labels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
helm.sh/chart: {{ .Chart.Name }}-{{ .Chart.Version }}
{{- end }}

{{/*
Selector labels
*/}}
{{- define "varroa.selectorLabels" -}}
app.kubernetes.io/name: {{ .Chart.Name }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/*
Full name for a component
*/}}
{{- define "varroa.fullname" -}}
{{- printf "%s-%s" .Release.Name .name }}
{{- end }}

{{/*
Default resource requests/limits
*/}}
{{- define "varroa.defaultResources" -}}
requests:
  cpu: 100m
  memory: 128Mi
limits:
  cpu: 500m
  memory: 512Mi
{{- end }}

{{/*
NATS bus — memoized credential seed. Called once per render; caches all
credentials (per-service passwords, CA, TLS) on $ so every consumer gets
the same values. On upgrade reuses the existing Secret; on first install
generates everything fresh.
Sprig cannot read a certificate, so three annotations on the Secret record
what the stored certificates hold: varroa.dev/nats-tls-sans (the SAN list),
varroa.dev/nats-tls-not-after, and varroa.dev/nats-ca-not-after (RFC 3339,
UTC). An absent or unreadable date counts as expired.
The helper signs a new server certificate with the stored CA key when the
SAN list differs or fewer than 180 days remain. It renews the CA
certificate with the same key and the same name when fewer than 365 days
remain, and then also signs a new server certificate. The earlier and the
renewed CA certificate both verify a server certificate of that key, so a
member copy of ca.crt stays valid until its own end date. The passwords
never change. tests/test-nats-tls-resign.sh replaces the lookup call below
with a fixture, so keep that call on one line in this form. The test also
holds the four day counts below.
*/}}
{{- define "varroa.nats.creds" -}}
{{- if not (hasKey $ "natsCreds") -}}
  {{- $secretName := printf "%s-nats-creds" $.Release.Name -}}
  {{- $existing := lookup "v1" "Secret" $.Release.Namespace $secretName -}}
  {{- $altNames := list (printf "%s-nats" $.Release.Name) (printf "%s-nats.%s.svc" $.Release.Name $.Release.Namespace) (printf "%s-nats.%s.svc.cluster.local" $.Release.Name $.Release.Namespace) (printf "*.%s-nats.%s.svc.cluster.local" $.Release.Name $.Release.Namespace) -}}
  {{- $external := .Values.nats.external | default dict -}}
  {{- if $external.host -}}
    {{- $altNames = append $altNames $external.host -}}
  {{- end -}}
  {{- range $external.extraSANs -}}
    {{- $altNames = append $altNames . -}}
  {{- end -}}
  {{- $ipSANs := $external.ipSANs | default list -}}
  {{- $sanRecord := printf "dns=%s;ip=%s" (join "," $altNames) (join "," $ipSANs) -}}
  {{- $layout := "2006-01-02T15:04:05Z07:00" -}}
  {{- $now := now -}}
  {{- $tlsDays := 365 -}}
  {{- $caDays := 3650 -}}
  {{- $tlsRenewSeconds := mul 180 86400 -}}
  {{- $caRenewSeconds := mul 365 86400 -}}
  {{- $tlsNotAfterNew := dateInZone $layout ($now | dateModify (printf "+%dh" (mul $tlsDays 24))) "UTC" -}}
  {{- $caNotAfterNew := dateInZone $layout ($now | dateModify (printf "+%dh" (mul $caDays 24))) "UTC" -}}
  {{- $caCN := printf "%s-nats-ca" $.Release.Name -}}
  {{- if $existing -}}
    {{- /*
      recorder-password is new. A release from before this change stores no
      such key, so `index` would return an empty string. Reuse the stored
      value when present, and generate one only the first time it appears.
    */ -}}
    {{- $recorderPass := randAlphaNum 32 -}}
    {{- if hasKey $existing.data "recorder-password" -}}
      {{- $recorderPass = index $existing.data "recorder-password" | b64dec -}}
    {{- end -}}
    {{- $agentPass := randAlphaNum 32 -}}
    {{- if hasKey $existing.data "agentrunner-password" -}}
      {{- $agentPass = index $existing.data "agentrunner-password" | b64dec -}}
    {{- end -}}
    {{- $tlsNotAfter := dig "metadata" "annotations" "varroa.dev/nats-tls-not-after" "" $existing -}}
    {{- $caNotAfter := dig "metadata" "annotations" "varroa.dev/nats-ca-not-after" "" $existing -}}
    {{- $caDue := lt (sub (toDate $layout $caNotAfter).Unix $now.Unix) $caRenewSeconds -}}
    {{- $sanStale := ne (dig "metadata" "annotations" "varroa.dev/nats-tls-sans" "" $existing) $sanRecord -}}
    {{- $tlsDue := lt (sub (toDate $layout $tlsNotAfter).Unix $now.Unix) $tlsRenewSeconds -}}
    {{- $caCert := index $existing.data "ca.crt" | b64dec -}}
    {{- $tlsCert := index $existing.data "tls.crt" | b64dec -}}
    {{- $tlsKey := index $existing.data "tls.key" | b64dec -}}
    {{- $caRenewed := false -}}
    {{- if or $caDue $sanStale $tlsDue -}}
      {{- if not (and (hasKey $existing.data "ca.crt") (hasKey $existing.data "ca.key")) -}}
        {{- fail (printf "Secret %s holds no ca.crt or ca.key, so the chart cannot sign a new NATS server certificate or renew the NATS CA." $secretName) -}}
      {{- end -}}
      {{- if $caDue -}}
        {{- $renewedCA := genCAWithKey $caCN $caDays (index $existing.data "ca.key" | b64dec) -}}
        {{- $caCert = $renewedCA.Cert -}}
        {{- $caNotAfter = $caNotAfterNew -}}
        {{- $caRenewed = true -}}
      {{- end -}}
      {{- $ca := buildCustomCert ($caCert | b64enc) (index $existing.data "ca.key") -}}
      {{- $cert := genSignedCert (printf "%s-nats" $.Release.Name) $ipSANs $altNames $tlsDays $ca -}}
      {{- $tlsCert = $cert.Cert -}}
      {{- $tlsKey = $cert.Key -}}
      {{- $tlsNotAfter = $tlsNotAfterNew -}}
    {{- end -}}
    {{- $_ := set $ "natsCreds" (dict
          "operator" (index $existing.data "operator-password" | b64dec)
          "gateway"  (index $existing.data "gateway-password"  | b64dec)
          "bff"      (index $existing.data "bff-password"       | b64dec)
          "recorder" $recorderPass
          "agentrunner" $agentPass
          "caCert"   $caCert
          "caKey"    (index $existing.data "ca.key" | b64dec)
          "tlsCert"  $tlsCert
          "tlsKey"   $tlsKey
          "tlsSANs"  $sanRecord
          "tlsNotAfter" $tlsNotAfter
          "caNotAfter" $caNotAfter
          "caRenewed" $caRenewed) -}}
  {{- else -}}
    {{- $ca := genCA $caCN $caDays -}}
    {{- $cert := genSignedCert (printf "%s-nats" $.Release.Name) $ipSANs $altNames $tlsDays $ca -}}
    {{- $_ := set $ "natsCreds" (dict
          "operator" (randAlphaNum 32)
          "gateway"  (randAlphaNum 32)
          "bff"      (randAlphaNum 32)
          "recorder" (randAlphaNum 32)
          "agentrunner" (randAlphaNum 32)
          "caCert"   $ca.Cert
          "caKey"    $ca.Key
          "tlsCert"  $cert.Cert
          "tlsKey"   $cert.Key
          "tlsSANs"  $sanRecord
          "tlsNotAfter" $tlsNotAfterNew
          "caNotAfter" $caNotAfterNew
          "caRenewed" false) -}}
  {{- end -}}
{{- end -}}
{{- end -}}

{{- define "varroa.nats.operatorPassword" -}}{{- include "varroa.nats.creds" $ -}}{{- $.natsCreds.operator -}}{{- end -}}
{{- define "varroa.nats.gatewayPassword" -}}{{- include "varroa.nats.creds" $ -}}{{- $.natsCreds.gateway -}}{{- end -}}
{{- define "varroa.nats.bffPassword"     -}}{{- include "varroa.nats.creds" $ -}}{{- $.natsCreds.bff     -}}{{- end -}}
{{- define "varroa.nats.recorderPassword" -}}{{- include "varroa.nats.creds" $ -}}{{- $.natsCreds.recorder -}}{{- end -}}
{{- define "varroa.nats.agentrunnerPassword" -}}{{- include "varroa.nats.creds" $ -}}{{- $.natsCreds.agentrunner -}}{{- end -}}
{{- define "varroa.nats.caCert"          -}}{{- include "varroa.nats.creds" $ -}}{{- $.natsCreds.caCert  -}}{{- end -}}
{{- define "varroa.nats.caKey"           -}}{{- include "varroa.nats.creds" $ -}}{{- $.natsCreds.caKey   -}}{{- end -}}
{{- define "varroa.nats.tlsCert"         -}}{{- include "varroa.nats.creds" $ -}}{{- $.natsCreds.tlsCert -}}{{- end -}}
{{- define "varroa.nats.tlsKey"          -}}{{- include "varroa.nats.creds" $ -}}{{- $.natsCreds.tlsKey  -}}{{- end -}}

{{/*
Record-store Postgres role password — stable-lookup, mirroring
varroa.nats.creds. Generates once per install and reuses the stored value
across an upgrade, so the recorder and client roles never lose access to
an existing database.
Usage: {{ include "varroa.recordStore.password" (dict "root" $ "role" "recorder") }}
*/}}
{{- define "varroa.recordStore.password" -}}
{{- $root := .root -}}
{{- $role := .role -}}
{{- $cacheKey := printf "recordStorePassword_%s" $role -}}
{{- if not (hasKey $root $cacheKey) -}}
  {{- $secretName := printf "varroa-recordstore-%s" $role -}}
  {{- $existing := lookup "v1" "Secret" $root.Release.Namespace $secretName -}}
  {{- if $existing -}}
    {{- $_ := set $root $cacheKey (index $existing.data "password" | b64dec) -}}
  {{- else -}}
    {{- $_ := set $root $cacheKey (randAlphaNum 32) -}}
  {{- end -}}
{{- end -}}
{{- index $root $cacheKey -}}
{{- end -}}

{{/*
Record-store Postgres DSN secretKeyRef name, for role "recorder" or
"client". cnpg mode uses the chart's own role Secret. External mode
points every role at the operator's single existingSecret.
Usage: {{ include "varroa.recordStore.dsnSecretName" (dict "root" $ "role" "recorder") }}
*/}}
{{- define "varroa.recordStore.dsnSecretName" -}}
{{- if eq .root.Values.recordStore.postgres.mode "external" -}}
{{- .root.Values.recordStore.postgres.external.existingSecret -}}
{{- else -}}
{{- printf "varroa-recordstore-%s" .role -}}
{{- end -}}
{{- end -}}

{{/*
Record-store Postgres DSN secretKeyRef key, mirroring
varroa.recordStore.dsnSecretName's mode split.
Usage: {{ include "varroa.recordStore.dsnSecretKey" $ }}
*/}}
{{- define "varroa.recordStore.dsnSecretKey" -}}
{{- if eq .Values.recordStore.postgres.mode "external" -}}
{{- .Values.recordStore.postgres.external.dsnKey -}}
{{- else -}}
dsn
{{- end -}}
{{- end -}}

{{/*
Record-store Postgres egress rule body, shared by the recorder, bff, and
gateway NetworkPolicy blocks. An empty cidrs list selects the in-cluster
CNPG pods in cnpg mode, and fails the render in external mode because no
selector can stand in for a pinned endpoint.
Usage: {{ include "varroa.np.recordStorePostgresEgress" $ | nindent 4 }}
*/}}
{{- define "varroa.np.recordStorePostgresEgress" -}}
{{- $toggle := .Values.networkPolicy.recordStorePostgresEgress -}}
{{- if $toggle.enabled -}}
- to:
{{- if $toggle.cidrs }}
{{- range $toggle.cidrs }}
  - ipBlock:
      cidr: {{ . }}
{{- end }}
{{- else if eq .Values.recordStore.postgres.mode "external" -}}
{{- fail "networkPolicy.recordStorePostgresEgress.cidrs must be set when recordStore.postgres.mode is \"external\" — pin the Postgres endpoint." -}}
{{- else }}
  - podSelector:
      matchLabels:
        cnpg.io/cluster: varroa-recordstore
{{- end }}
  ports:
{{- range $toggle.ports }}
  - protocol: TCP
    port: {{ . }}
{{- end }}
{{- end -}}
{{- end -}}

{{/*
Record-store blob egress rule body, shared by the recorder, bff, and
gateway NetworkPolicy blocks. Renders nothing in postgres blob mode,
because that path needs no external egress.
Usage: {{ include "varroa.np.recordStoreBlobEgress" $ | nindent 4 }}
*/}}
{{- define "varroa.np.recordStoreBlobEgress" -}}
{{- $toggle := .Values.networkPolicy.recordStoreBlobEgress -}}
{{- if and $toggle.enabled $toggle.cidrs (ne .Values.recordStore.blobs.mode "postgres") -}}
- to:
{{- range $toggle.cidrs }}
  - ipBlock:
      cidr: {{ . }}
{{- end }}
  ports:
{{- range $toggle.ports }}
  - protocol: TCP
    port: {{ . }}
{{- end }}
{{- end -}}
{{- end -}}

{{/*
Completion webhook egress rule for the recorder. Renders nothing unless
networkPolicy.recorderWebhookEgress.enabled is true and cidrs is non-empty.
The guard fails the render for enabled with an empty list.
Usage: {{ include "varroa.np.recorderWebhookEgress" $ | nindent 4 }}
*/}}
{{- define "varroa.np.recorderWebhookEgress" -}}
{{- $toggle := .Values.networkPolicy.recorderWebhookEgress -}}
{{- if and $toggle.enabled $toggle.cidrs -}}
- to:
{{- range $toggle.cidrs }}
  - ipBlock:
      cidr: {{ . }}
{{- end }}
  ports:
{{- range $toggle.ports }}
  - protocol: TCP
    port: {{ . }}
{{- end }}
{{- end -}}
{{- end -}}

{{/*
Pod placement (nodeSelector/tolerations/affinity) for a component.
It renders each of the three keys only when its value is set and not empty.
The operator, gateway, bff, recorder, and agentRunner values carry a default
affinity, so their Deployments render one unless a user removes it. The
helper writes the 6-space `spec.template.spec.*` indentation of each
Deployment that calls it (operator, gateway, bff, dex, recorder,
agentrunner). Put the call immediately before `containers:`.
Usage: {{- include "varroa.podPlacement" .Values.operator }}
*/}}
{{- define "varroa.podPlacement" -}}
{{- with .nodeSelector }}
      nodeSelector:
        {{- toYaml . | nindent 8 }}
{{- end }}
{{- with .tolerations }}
      tolerations:
        {{- toYaml . | nindent 8 }}
{{- end }}
{{- with .affinity }}
      affinity:
        {{- toYaml . | nindent 8 }}
{{- end }}
{{- end }}

{{/*
Hive-mode helper: returns "true" when .Values.mode is "hive".
*/}}
{{- define "varroa.isHive" -}}{{- if eq (.Values.mode | default "full") "hive" -}}true{{- end -}}{{- end -}}

{{/*
varroa.oidcIssuer gives the OIDC issuer that the BFF and the operator get:
auth.oidc.issuer, else bff.oidcIssuer, else the Dex issuer when dex.enabled
is true. It gives "" when no issuer applies. auth-mode-guard.yaml fails an
oidc-mode render with a BFF when it gives "".
Usage: {{ include "varroa.oidcIssuer" . }}
*/}}
{{- define "varroa.oidcIssuer" -}}
{{- .Values.auth.oidc.issuer | default .Values.bff.oidcIssuer | default (and .Values.dex.enabled (.Values.dex.config.issuer | default (printf "https://dex.%s" .Values.global.domain))) | default "" -}}
{{- end -}}

{{/*
Local issuer: true when the BFF issues sessions that Jenkins controllers
verify. Each controller then fetches the BFF's JWKS from auth.bffUrl. The
auth-mode and local-accounts guards make auth.bffUrl a requirement here.
*/}}
{{- define "varroa.localIssuerInUse" -}}
{{- if and .Values.auth.bffUrl (or (eq .Values.auth.mode "local") (eq .Values.auth.mode "ldap") .Values.auth.localAccounts.enabled) -}}true{{- end -}}
{{- end -}}

{{/*
varroa.mcpOAuthEffective gives "true" when OAuth for the MCP endpoint takes
effect: auth.mcp.oauth.enabled is true and the whole auth.dashboardUrl is an
https origin, or an http origin on a loopback host. The two expressions are
the bytes of HTTPSOriginExpr and LoopbackOriginExpr in
internal/oauthserver/effective.go; TestEffectiveExpressionsMatchChart compares
them.
Usage: {{ include "varroa.mcpOAuthEffective" . }}
*/}}
{{- define "varroa.mcpOAuthEffective" -}}
{{- $u := .Values.auth.dashboardUrl | default "" -}}
{{- if and .Values.auth.mcp.oauth.enabled
      (or (regexMatch `(?i)^https://[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)*(:([1-9][0-9]{0,3}|[1-5][0-9]{4}|6[0-4][0-9]{3}|65[0-4][0-9]{2}|655[0-2][0-9]|6553[0-5]))?/?$` $u) (regexMatch `(?i)^http://(localhost|127\.0\.0\.1|\[::1\])(:([1-9][0-9]{0,3}|[1-5][0-9]{4}|6[0-4][0-9]{3}|65[0-4][0-9]{2}|655[0-2][0-9]|6553[0-5]))?/?$` $u)) -}}true{{- end -}}
{{- end -}}

{{/*
varroa.busURL gives the NATS bus URL of every bus client: bus.url, else the
in-cluster default nats://<release>-nats:4222. No component has its own bus
URL value, because the core NATS egress rule reads only bus.url. The default
applies only with varroa.inClusterBus. Otherwise mode-guard.yaml fails an
empty bus.url.
Usage: {{ include "varroa.busURL" $ }}
*/}}
{{- define "varroa.busURL" -}}
{{- .Values.bus.url | default (printf "nats://%s-nats:4222" .Release.Name) -}}
{{- end -}}

{{/*
varroa.inClusterBus is true when this release deploys the NATS that its bus
clients dial: full mode with nats.enabled. Hive mode, or full mode with
nats.enabled=false, dials the NATS that bus.url names outside the release.
mode-guard.yaml and the NetworkPolicy templates read this one decision.
*/}}
{{- define "varroa.inClusterBus" -}}
{{- if and (not (include "varroa.isHive" .)) .Values.nats.enabled -}}true{{- end -}}
{{- end -}}

{{/*
Actual NATS server count the nats-1.2.0 subchart will render, per its own
stateful-set.yaml: replicas = .Values.config.cluster.replicas when
.Values.config.cluster.enabled, else always 1 (a disabled cluster stanza
hardcodes a single standalone server no matter what replicas says).
Usage: {{ include "varroa.natsServerCount" $ }}
*/}}
{{- define "varroa.natsServerCount" -}}
{{- if .Values.nats.config.cluster.enabled -}}
{{- int (.Values.nats.config.cluster.replicas | default 1) -}}
{{- else -}}
1
{{- end -}}
{{- end -}}

{{/*
JetStream replica count for streams and KV buckets (VARROA_JETSTREAM_REPLICAS).
Precedence: explicit .Values.jetStreamReplicas → derived from the REAL
clustering keys the nats-1.2.0 subchart reads, nats.config.cluster.enabled /
nats.config.cluster.replicas (see varroa.natsServerCount) — NOT the old decoy
top-level nats.replicas (issue #433), which the subchart never read.
The value is clamped to the range 1..3: JetStream requires >= 1 replica, and the
cap at 3 is intentional — JetStream R>3 is rarely useful, so a larger NATS cluster
still tops out at 3-way replication. Even hive-mode installs (nats.enabled=false)
render this from nats.config.cluster.replicas so they replicate against the
core's NATS cluster.
Usage: {{ include "varroa.jetStreamReplicas" $ }}
*/}}
{{- define "varroa.jetStreamReplicas" -}}
{{- $n := 1 -}}
{{- if kindIs "invalid" .Values.jetStreamReplicas -}}
{{-   $n = int (include "varroa.natsServerCount" $) -}}
{{- else -}}
{{-   $n = int .Values.jetStreamReplicas -}}
{{- end -}}
{{- if lt $n 1 -}}{{- $n = 1 -}}{{- end -}}
{{- if gt $n 3 -}}{{- $n = 3 -}}{{- end -}}
{{- $n -}}
{{- end -}}

{{- /*
varroa.imagePullSecrets renders the pod-level imagePullSecrets list from
global.image.pullSecretNames. The NATS subchart reads the same global key,
so one value covers every pod of the release. Renders nothing when the
list is empty. varroa.pullSecretNames answers the names joined by commas,
and fails the render on a value that is not a list of strings.
Usage: {{- include "varroa.imagePullSecrets" . | nindent 6 }}
*/}}
{{- define "varroa.pullSecretNames" -}}
{{- $names := dig "image" "pullSecretNames" list (.Values.global | default dict) -}}
{{- if not (kindIs "slice" $names) -}}
{{- fail "global.image.pullSecretNames must be a list of Secret names" -}}
{{- end -}}
{{- range $names -}}
{{- if not (kindIs "string" .) -}}
{{- fail (printf "global.image.pullSecretNames must hold Secret names as strings, not %v" .) -}}
{{- end -}}
{{- end -}}
{{- join "," $names -}}
{{- end -}}

{{- define "varroa.imagePullSecrets" -}}
{{- $names := splitList "," (include "varroa.pullSecretNames" .) | compact -}}
{{- with $names }}
imagePullSecrets:
{{- range . }}
  - name: {{ . | quote }}
{{- end }}
{{- end }}
{{- end -}}

{{/*
"true" when the dashboard makes spans. The BFF serves their route on the same
value, so the dashboard and the route are always on together.
*/}}
{{- define "varroa.telemetry.browserTraces" -}}
{{- $t := .Values.telemetry -}}
{{- and (not $t.disabled) (ne $t.endpoint "") $t.traces.enabled $t.services.frontend.traces.enabled -}}
{{- end -}}

{{/*
Environment of the secrets engine. It holds only the signal of the feature. The
SecretsEngine object holds each setting.
*/}}
{{- define "varroa.secretsEngine.env" -}}
- name: VARROA_SECRETS_ENGINE
  value: "1"
{{- end -}}

{{/*
Issuer of the identities. Only the core cluster has one, because only the core
signs. The guard fails a core render with no issuer and no dashboard URL.
*/}}
{{- define "varroa.secretsEngine.issuer" -}}
{{- .Values.secretsEngine.identity.issuer | default (printf "%s/api/v1/identity" (trimSuffix "/" (.Values.auth.dashboardUrl | default ""))) -}}
{{- end -}}

{{/*
Environment of the agent task rules. The BFF, the agent runner, and the
operator apply one rule set, so each gets the same values. A Helm integer can
be a float, so the limit goes through int64.
*/}}
{{- define "varroa.agentTasks.env" -}}
- name: VARROA_AGENT_TASKS
  value: "1"
- name: VARROA_AGENT_TASKS_MAX_PER_TENANT
  value: {{ .Values.agentTasks.maxTasksPerTenant | int64 | quote }}
- name: VARROA_AGENT_TASKS_MAX_TIMEOUT
  value: {{ .Values.agentTasks.maxTimeout | quote }}
- name: VARROA_AGENT_TASKS_MAX_CPU
  value: {{ .Values.agentTasks.limits.cpu | quote }}
- name: VARROA_AGENT_TASKS_MAX_MEMORY
  value: {{ .Values.agentTasks.limits.memory | quote }}
- name: VARROA_AGENT_TASKS_ALLOWED_INTERNAL_HOSTS
  value: {{ join "," .Values.agentTasks.reach.allowedInternalHosts | quote }}
{{- end -}}
