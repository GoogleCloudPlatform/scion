{{/*
Copyright 2026 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/}}

{{/* Expand the name of the chart. */}}
{{- define "scion-relay.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" -}}
{{- end }}

{{/*
Create a default fully qualified app name, truncated to 63 chars.
If release name already contains chart name, avoid duplicating it.
*/}}
{{- define "scion-relay.fullname" -}}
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
{{- end }}

{{/* Create chart name and version as used by the chart label. */}}
{{- define "scion-relay.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" -}}
{{- end }}

{{/* Selector labels for scion-relay pods. */}}
{{- define "scion-relay.selectorLabels" -}}
app.kubernetes.io/name: {{ include "scion-relay.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/* Common labels for scion-relay objects. */}}
{{- define "scion-relay.labels" -}}
helm.sh/chart: {{ include "scion-relay.chart" . }}
{{ include "scion-relay.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/component: relay
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/* ServiceAccount name. */}}
{{- define "scion-relay.serviceAccountName" -}}
{{- if .Values.serviceAccount.create -}}
{{- default (include "scion-relay.fullname" .) .Values.serviceAccount.name -}}
{{- else -}}
{{- default "default" .Values.serviceAccount.name -}}
{{- end -}}
{{- end }}

{{/* Settings Secret name. */}}
{{- define "scion-relay.settingsSecretName" -}}
{{- $base := include "scion-relay.fullname" . -}}
{{- $cand := printf "%s-settings" $base -}}
{{- if le (len $cand) 63 -}}
{{- $cand -}}
{{- else -}}
{{- $digest := sha256sum $cand | trunc 8 -}}
{{- printf "%s-%s-settings" ($base | trunc 45 | trimSuffix "-") $digest -}}
{{- end -}}
{{- end }}

{{/* SecretProviderClass name for GKE Secret Manager CSI mode. */}}
{{- define "scion-relay.csiSecretProviderClassName" -}}
{{- $tlsCsi := .Values.internalTls.csi | default dict -}}
{{- $override := trim (toString ($tlsCsi.secretProviderClassName | default "")) -}}
{{- if $override -}}
{{- $override -}}
{{- else -}}
{{- $base := include "scion-relay.fullname" . -}}
{{- $cand := printf "%s-conduit-csi" $base -}}
{{- if le (len $cand) 63 -}}
{{- $cand -}}
{{- else -}}
{{- $digest := sha256sum $cand | trunc 8 -}}
{{- printf "%s-%s-conduit-csi" ($base | trunc 41 | trimSuffix "-") $digest -}}
{{- end -}}
{{- end -}}
{{- end }}

{{/* Effective Kubernetes Secret name for SCION_SERVER_HUB_CONDUIT_PEERSECRET. */}}
{{- define "scion-relay.peerSecretName" -}}
{{- $peerCsi := .Values.peerSecret.csi | default dict -}}
{{- if $peerCsi.enabled -}}
{{- $override := trim (toString ($peerCsi.secretName | default "")) -}}
{{- if $override -}}
{{- $override -}}
{{- else -}}
{{- $base := include "scion-relay.fullname" . -}}
{{- $cand := printf "%s-conduit-peer" $base -}}
{{- if le (len $cand) 63 -}}
{{- $cand -}}
{{- else -}}
{{- $digest := sha256sum $cand | trunc 8 -}}
{{- printf "%s-%s-conduit-peer" ($base | trunc 40 | trimSuffix "-") $digest -}}
{{- end -}}
{{- end -}}
{{- else -}}
{{- trim (toString (.Values.peerSecret.existingSecret | default "")) -}}
{{- end -}}
{{- end }}

{{/* .scion config directory under home. */}}
{{- define "scion-relay.scionDir" -}}
{{- printf "%s/.scion" (trimSuffix "/" (.Values.home | default "/home/scion")) -}}
{{- end }}

{{/* Hub ID annotation value. */}}
{{- define "scion-relay.hubId" -}}
{{- $id := trim (toString (.Values.hubId | default "")) -}}
{{- if $id -}}
{{- $id -}}
{{- else -}}
{{- .Release.Name -}}
{{- end -}}
{{- end }}

{{/* Non-root securityContext shared by pod and containers.
     runAsUser is omitted when null/unset so kubelet evaluates runAsNonRoot: true
     against the container image's USER directive instead of overriding USER root. */}}
{{- define "scion-relay.nonRootSecurityContext" -}}
{{- $sc := .Values.securityContext | default (dict) }}
{{- $rawUid := get $sc "runAsUser" }}
{{- $hasUid := and (hasKey $sc "runAsUser") (not (kindIs "invalid" $rawUid)) }}
{{- $uid := 0 }}
{{- if $hasUid }}
{{- $uidIsNum := or (kindIs "int" $rawUid) (kindIs "int64" $rawUid) (kindIs "uint" $rawUid) (kindIs "uint64" $rawUid) (kindIs "float64" $rawUid) }}
{{- if not $uidIsNum }}
{{- fail (printf "securityContext.runAsUser must be a positive integer (>= 1) or null, got %s." (include "scion-relay.diagValue" $rawUid)) }}
{{- end }}
{{- if ne (float64 (int $rawUid)) (float64 $rawUid) }}
{{- fail (printf "securityContext.runAsUser must be a positive integer (>= 1) or null, got %s." (include "scion-relay.diagValue" $rawUid)) }}
{{- end }}
{{- $uid = int $rawUid }}
{{- if eq $uid 0 }}
{{- fail "securityContext.runAsUser may not be 0: the relay always runs with runAsNonRoot, so uid 0 would fail pod admission rather than grant root." }}
{{- end }}
{{- if lt $uid 0 }}
{{- fail (printf "securityContext.runAsUser must be a positive integer (>= 1), got %d." $uid) }}
{{- end }}
{{- end }}
{{- $rawGid := get $sc "runAsGroup" }}
{{- $gidPresent := and (hasKey $sc "runAsGroup") (not (kindIs "invalid" $rawGid)) }}
{{- $gidIsNum := and $gidPresent (or (kindIs "int" $rawGid) (kindIs "int64" $rawGid) (kindIs "uint" $rawGid) (kindIs "uint64" $rawGid) (kindIs "float64" $rawGid)) }}
{{- if not $gidIsNum }}
{{- fail (printf "securityContext.runAsGroup must be a positive integer (>= 1), got %s." (include "scion-relay.diagValue" $rawGid)) }}
{{- end }}
{{- if ne (float64 (int $rawGid)) (float64 $rawGid) }}
{{- fail (printf "securityContext.runAsGroup must be a positive integer (>= 1), got %s." (include "scion-relay.diagValue" $rawGid)) }}
{{- end }}
{{- $gid := int $rawGid }}
{{- if eq $gid 0 }}
{{- fail "securityContext.runAsGroup may not be 0: the relay always runs non-root." }}
{{- end }}
{{- if lt $gid 0 }}
{{- fail (printf "securityContext.runAsGroup must be a positive integer (>= 1), got %d." $gid) }}
{{- end -}}
runAsNonRoot: true
{{- if $hasUid }}
runAsUser: {{ $uid }}
{{- end }}
runAsGroup: {{ $gid }}
{{- end }}

{{/* Relay container image reference (digest takes precedence over tag). */}}
{{- define "scion-relay.image" -}}
{{- $repo := trim (toString (.Values.image.repository | default "")) -}}
{{- if not $repo -}}
{{- fail "image.repository is required." -}}
{{- end -}}
{{- $digest := trim (toString (.Values.image.digest | default "")) -}}
{{- if $digest -}}
{{- printf "%s@%s" $repo $digest -}}
{{- else -}}
{{- $tag := trim (toString (default .Chart.AppVersion .Values.image.tag)) -}}
{{- printf "%s:%s" $repo $tag -}}
{{- end -}}
{{- end }}

{{/* Cloud SQL Auth Proxy image reference. */}}
{{- define "scion-relay.cloudsqlProxyImage" -}}
{{- $img := .Values.cloudsql.image -}}
{{- $digest := trim (toString ($img.digest | default "")) -}}
{{- if $digest -}}
{{- printf "%s@%s" $img.repository $digest -}}
{{- else -}}
{{- printf "%s:%s" $img.repository $img.tag -}}
{{- end -}}
{{- end }}

{{/* Diagnostic formatter that never echoes long secret-looking strings. */}}
{{- define "scion-relay.diagValue" -}}
{{- $s := toString . -}}
{{- if gt (len $s) 48 -}}
{{- printf "<redacted len=%d>" (len $s) -}}
{{- else -}}
{{- $s | quote -}}
{{- end -}}
{{- end }}

{{/*
Credential-leak guards (mirroring scion-hub): refuse private keys, tokens,
passwords, and embedded credentials in non-secret chart values.
*/}}
{{- define "scion-relay.assertNoCredentialName" -}}
{{- $raw := toString .name -}}
{{- $camel := regexReplaceAll "([A-Z]+)([A-Z][a-z])" (regexReplaceAll "([a-z0-9])([A-Z])" $raw "${1}-${2}") "${1}-${2}" -}}
{{- $seg := lower (regexReplaceAll "[^A-Za-z0-9]+" $camel "-") | trimAll "-" -}}
{{- if regexMatch "(^|-)(secret|password|passwd|token|credential|key|apikey|pat)$" $seg -}}
{{- fail (printf "%s looks like a credential name; pass credentials only through dedicated secret references." .source) -}}
{{- end -}}
{{- end }}

{{- define "scion-relay.assertNoCredential" -}}
{{- $v := toString .value -}}
{{- if regexMatch "-----BEGIN [A-Z ]*PRIVATE KEY-----" $v -}}
{{- fail (printf "%s contains a PEM private key; mount TLS keys from a Kubernetes Secret instead." .source) -}}
{{- end -}}
{{- if regexMatch "(?i)(^|[^A-Za-z0-9_])(ghp_|gho_|github_pat_|AIza[0-9A-Za-z_-]{30}|sk-[A-Za-z0-9]{20}|ya29\\.|AKIA[0-9A-Z]{16})" $v -}}
{{- fail (printf "%s appears to contain an inline token or API key." .source) -}}
{{- end -}}
{{- if regexMatch "(?i)://[^/@\\s]+:[^/@\\s]+@" $v -}}
{{- fail (printf "%s contains embedded URL userinfo credentials." .source) -}}
{{- end -}}
{{- end }}

{{- define "scion-relay.assertNoCredentialTree" -}}
{{- $val := .value -}}
{{- $src := .source -}}
{{- if kindIs "map" $val -}}
{{- range $k, $v := $val -}}
{{- include "scion-relay.assertNoCredential" (dict "value" $k "source" (printf "%s (a map key)" $src)) -}}
{{- include "scion-relay.assertNoCredentialTree" (dict "value" $v "source" (printf "%s.%s" $src $k)) -}}
{{- end -}}
{{- else if kindIs "slice" $val -}}
{{- range $i, $v := $val -}}
{{- include "scion-relay.assertNoCredentialTree" (dict "value" $v "source" (printf "%s[%d]" $src $i)) -}}
{{- end -}}
{{- else if kindIs "string" $val -}}
{{- include "scion-relay.assertNoCredential" (dict "value" $val "source" $src) -}}
{{- end -}}
{{- end }}

{{- define "scion-relay.assertNoCredentialsInValues" -}}
{{- range $k, $v := .Values -}}
{{- if eq $k "database" -}}
{{- range $dk, $dv := $v -}}
{{- if ne $dk "password" -}}
{{- include "scion-relay.assertNoCredentialTree" (dict "value" $dv "source" (printf "database.%s" $dk)) -}}
{{- end -}}
{{- end -}}
{{- else -}}
{{- include "scion-relay.assertNoCredentialTree" (dict "value" $v "source" $k) -}}
{{- end -}}
{{- end -}}
{{- range $k, $v := (.Values.podAnnotations | default dict) -}}
{{- include "scion-relay.assertNoCredentialName" (dict "name" $k "source" (printf "podAnnotations.%s" $k)) -}}
{{- end -}}
{{- end }}

{{/*
Minimum hub/relay release supporting settings-based internal_tls_*_file.
Mirrors scion-hub.relayTlsImageCheck: refuses known-old semver tags (< 0.2.0),
allows >= 0.2.0, and requires internalTls.allowUnverifiedImage: true when
pinned by digest or non-semver tag (returning "unverified" for annotation).
*/}}
{{- define "scion-relay.relayImageCheck" -}}
{{- $digest := trim (toString (.Values.image.digest | default "")) -}}
{{- $tag := trim (toString (default .Chart.AppVersion .Values.image.tag)) -}}
{{- $allowUnverified := .Values.internalTls.allowUnverifiedImage -}}
{{- if $digest -}}
{{- if $allowUnverified -}}
unverified
{{- else -}}
{{- fail "image.digest is set without internalTls.allowUnverifiedImage: true; digest-pinned images cannot be semver-checked against the relay TLS minimum release (0.2.0). Set internalTls.allowUnverifiedImage: true once you have verified the image supports server.hub.conduit.internal_tls_*." -}}
{{- end -}}
{{- else if regexMatch "^v?(0|[1-9][0-9]*)\\.(0|[1-9][0-9]*)\\.(0|[1-9][0-9]*)" $tag -}}
{{- $clean := trimPrefix "v" $tag -}}
{{- $parts := splitList "." $clean -}}
{{- $maj := int (index $parts 0) -}}
{{- $min := int (index $parts 1) -}}
{{- if and (eq $maj 0) (lt $min 2) -}}
{{- fail (printf "image.tag %q is below the minimum relay TLS release 0.2.0; upgrade image.tag (or pin a verified image.digest with internalTls.allowUnverifiedImage: true)." $tag) -}}
{{- end -}}
{{- else -}}
{{- if $allowUnverified -}}
unverified
{{- else -}}
{{- fail (printf "image.tag %q is not a semver release and cannot be checked against the relay TLS minimum release (0.2.0); set internalTls.allowUnverifiedImage: true once verified." $tag) -}}
{{- end -}}
{{- end -}}
{{- end }}

{{/* Native sidecar Kubernetes version guard (requires >= 1.29). */}}
{{- define "scion-relay.assertNativeSidecarSupported" -}}
{{- if and .Values.cloudsql.enabled .Values.cloudsql.nativeSidecar -}}
{{- $maj := int (.Capabilities.KubeVersion.Major | default "1") -}}
{{- $minStr := regexReplaceAll "[^0-9].*$" (toString (.Capabilities.KubeVersion.Minor | default "29")) "" -}}
{{- $min := int (default "29" $minStr) -}}
{{- if or (lt $maj 1) (and (eq $maj 1) (lt $min 29)) -}}
{{- fail (printf "cloudsql.nativeSidecar is true on Kubernetes %s (< 1.29); set cloudsql.nativeSidecar: false for clusters below 1.29." .Capabilities.KubeVersion.Version) -}}
{{- end -}}
{{- end -}}
{{- end }}

{{/*
Core render guards for scion-relay (design.md §3.2).
*/}}
{{- define "scion-relay.assertGuards" -}}
{{- include "scion-relay.assertNoCredentialsInValues" . -}}
{{- if lt (int .Values.replicaCount) 1 -}}
{{- fail (printf "replicaCount is %d; scion-relay requires replicaCount >= 1." (int .Values.replicaCount)) -}}
{{- end -}}
{{- $hubInternal := trim (toString (.Values.hubInternalUrl | default "")) -}}
{{- if or (not $hubInternal) (not (hasPrefix "https://" $hubInternal)) -}}
{{- fail (printf "hubInternalUrl is %s; it is required and must start with https://." (include "scion-relay.diagValue" $hubInternal)) -}}
{{- end -}}
{{- $publicUrl := trim (toString (.Values.publicUrl | default "")) -}}
{{- if or (not $publicUrl) (not (hasPrefix "https://" $publicUrl)) -}}
{{- fail (printf "publicUrl is %s; it is required and must start with https://." (include "scion-relay.diagValue" $publicUrl)) -}}
{{- end -}}
{{- $tlsSecret := trim (toString (.Values.internalTls.existingSecret | default "")) -}}
{{- $tlsCsi := .Values.internalTls.csi | default dict -}}
{{- $tlsCsiOn := eq (toString ($tlsCsi.enabled | default false)) "true" -}}
{{- $peerCsi := .Values.peerSecret.csi | default dict -}}
{{- $peerCsiOn := eq (toString ($peerCsi.enabled | default false)) "true" -}}
{{- $smResRe := "^projects/[^/\\s]+/secrets/[^/\\s]+/versions/[^/\\s]+$" -}}
{{- $k8sNameRe := "^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$" -}}
{{- if $tlsCsiOn -}}
{{- if $tlsSecret -}}
{{- fail "internalTls.existingSecret and internalTls.csi.enabled are mutually exclusive; omit internalTls.existingSecret when using Secret Manager CSI mode." -}}
{{- end -}}
{{- $certRes := trim (toString ($tlsCsi.certSecret | default "")) -}}
{{- if or (not $certRes) (not (regexMatch $smResRe $certRes)) -}}
{{- fail (printf "internalTls.csi.certSecret is %s; it is required in CSI mode and must match projects/<project>/secrets/<id>/versions/<version>." (include "scion-relay.diagValue" $certRes)) -}}
{{- end -}}
{{- $keyRes := trim (toString ($tlsCsi.keySecret | default "")) -}}
{{- if and $keyRes (not (regexMatch $smResRe $keyRes)) -}}
{{- fail (printf "internalTls.csi.keySecret is %s; when set it must match projects/<project>/secrets/<id>/versions/<version>." (include "scion-relay.diagValue" $keyRes)) -}}
{{- end -}}
{{- $caRes := trim (toString ($tlsCsi.caSecret | default "")) -}}
{{- if or (not $caRes) (not (regexMatch $smResRe $caRes)) -}}
{{- fail (printf "internalTls.csi.caSecret is %s; it is required in CSI mode and must match projects/<project>/secrets/<id>/versions/<version>." (include "scion-relay.diagValue" $caRes)) -}}
{{- end -}}
{{- else -}}
{{- if not $tlsSecret -}}
{{- fail "internalTls.existingSecret is required (unless internalTls.csi.enabled is true): separate Conduit Relay pods must encrypt and authenticate the internal hop." -}}
{{- end -}}
{{- if or (trim (toString ($tlsCsi.certSecret | default ""))) (trim (toString ($tlsCsi.keySecret | default ""))) (trim (toString ($tlsCsi.caSecret | default ""))) -}}
{{- fail "internalTls.csi.certSecret/keySecret/caSecret may only be set when internalTls.csi.enabled is true." -}}
{{- end -}}
{{- end -}}
{{- $spcName := trim (toString ($tlsCsi.secretProviderClassName | default "")) -}}
{{- if $spcName -}}
{{- if and (not $tlsCsiOn) (not $peerCsiOn) -}}
{{- fail "internalTls.csi.secretProviderClassName may only be set when internalTls.csi.enabled or peerSecret.csi.enabled is true." -}}
{{- end -}}
{{- if not (regexMatch $k8sNameRe $spcName) -}}
{{- fail (printf "internalTls.csi.secretProviderClassName is %s; it must be a valid Kubernetes resource name." (include "scion-relay.diagValue" $spcName)) -}}
{{- end -}}
{{- end -}}
{{- $serverName := trim (toString (.Values.internalTls.serverName | default "")) -}}
{{- if not $serverName -}}
{{- fail "internalTls.serverName is required: relay pods must verify the Hub's internal TLS certificate SAN." -}}
{{- end -}}
{{- $peerSecret := trim (toString (.Values.peerSecret.existingSecret | default "")) -}}
{{- if $peerCsiOn -}}
{{- if $peerSecret -}}
{{- fail "peerSecret.existingSecret and peerSecret.csi.enabled are mutually exclusive; omit peerSecret.existingSecret when using Secret Manager CSI mode." -}}
{{- end -}}
{{- $peerRes := trim (toString ($peerCsi.secret | default "")) -}}
{{- if or (not $peerRes) (not (regexMatch $smResRe $peerRes)) -}}
{{- fail (printf "peerSecret.csi.secret is %s; it is required in CSI mode and must match projects/<project>/secrets/<id>/versions/<version>." (include "scion-relay.diagValue" $peerRes)) -}}
{{- end -}}
{{- $peerSyncName := trim (toString ($peerCsi.secretName | default "")) -}}
{{- if and $peerSyncName (not (regexMatch $k8sNameRe $peerSyncName)) -}}
{{- fail (printf "peerSecret.csi.secretName is %s; it must be a valid Kubernetes Secret name." (include "scion-relay.diagValue" $peerSyncName)) -}}
{{- end -}}
{{- else -}}
{{- if not $peerSecret -}}
{{- fail "peerSecret.existingSecret is required (unless peerSecret.csi.enabled is true): separate Conduit Relay pods require the shared HMAC peer secret." -}}
{{- end -}}
{{- if or (trim (toString ($peerCsi.secret | default ""))) (trim (toString ($peerCsi.secretName | default ""))) -}}
{{- fail "peerSecret.csi.secret/secretName may only be set when peerSecret.csi.enabled is true." -}}
{{- end -}}
{{- end -}}
{{- if ne (toString .Values.database.driver) "postgres" -}}
{{- fail (printf "database.driver is %s; scion-relay requires database.driver: postgres." (include "scion-relay.diagValue" .Values.database.driver)) -}}
{{- end -}}
{{- if not .Values.cloudsql.enabled -}}
{{- fail "cloudsql.enabled must be true: scion-relay connects to Cloud SQL PostgreSQL via the cloud-sql-proxy sidecar." -}}
{{- end -}}
{{- if not (trim (toString (.Values.cloudsql.instanceConnectionName | default ""))) -}}
{{- fail "cloudsql.instanceConnectionName is required when cloudsql.enabled is true." -}}
{{- end -}}
{{- if not (trim (toString (.Values.database.name | default ""))) -}}
{{- fail "database.name is required." -}}
{{- end -}}
{{- $auth := trim (toString (.Values.database.auth | default "")) -}}
{{- if not (has $auth (list "iam" "password")) -}}
{{- fail (printf "database.auth is %s; it must be \"iam\" or \"password\"." (include "scion-relay.diagValue" $auth)) -}}
{{- end -}}
{{- $pw := toString (.Values.database.password | default "") -}}
{{- if and (eq $auth "iam") (ne $pw "") -}}
{{- fail "database.password must be empty when database.auth is \"iam\"." -}}
{{- end -}}
{{- if and (eq $auth "password") (eq $pw "") -}}
{{- fail "database.password is required when database.auth is \"password\"." -}}
{{- end -}}
{{- $grace := int .Values.shutdownGraceSeconds -}}
{{- $tgps := int .Values.terminationGracePeriodSeconds -}}
{{- if lt $grace 1 -}}
{{- fail (printf "shutdownGraceSeconds is %d; it must be >= 1." $grace) -}}
{{- end -}}
{{- if lt $tgps (add $grace 15) -}}
{{- fail (printf "terminationGracePeriodSeconds (%d) must be >= shutdownGraceSeconds + 15 (%d) so --role relay (relayShutdownTimeout = shutdown_grace + 10s) retains at least a 5s margin before SIGKILL." $tgps (add $grace 15)) -}}
{{- end -}}
{{- include "scion-relay.assertPorts" . -}}
{{- include "scion-relay.assertExtraEnv" . -}}
{{- include "scion-relay.assertNativeSidecarSupported" . -}}
{{- end }}

{{/* Port-collision check inside the relay pod's network namespace. */}}
{{- define "scion-relay.assertPorts" -}}
{{- $ports := list
    (dict "n" (int .Values.port) "name" "port")
    (dict "n" (int .Values.internalTls.port) "name" "internalTls.port")
    (dict "n" (int .Values.cloudsql.port) "name" "cloudsql.port")
    (dict "n" (int .Values.cloudsql.healthCheckPort) "name" "cloudsql.healthCheckPort") -}}
{{- $seen := dict -}}
{{- range $p := $ports -}}
{{- $k := printf "p%d" $p.n -}}
{{- if hasKey $seen $k -}}
{{- fail (printf "port %d is claimed by both %s and %s inside the relay pod." $p.n (get $seen $k) $p.name) -}}
{{- end -}}
{{- $_ := set $seen $k $p.name -}}
{{- end -}}
{{- end }}

{{/* Environment-variable guard for extraEnv. */}}
{{- define "scion-relay.assertExtraEnv" -}}
{{- $shadowable := list "HOME" "SCION_SERVER_HUB_CONDUIT_PEERSECRET" "SCION_OTEL_ENDPOINT" -}}
{{- range $entry := (.Values.extraEnv | default list) -}}
{{- $name := toString (dig "name" "" $entry) -}}
{{- if or (regexMatch "^SCION_SERVER_(DATABASE|OIDC|SECRETS|RELAY)_" (upper $name)) (hasPrefix "SCION_SERVER_HUB_CONDUIT_" (upper $name)) -}}
{{- fail (printf "extraEnv may not set %s: configure database, conduit and server.relay settings through chart values instead." $name) -}}
{{- end -}}
{{- if has (upper $name) (list "SCION_SERVER_SESSION_SECRET" "SESSION_SECRET" "K_SERVICE") -}}
{{- fail (printf "extraEnv may not set %s: --role relay must never carry the hub session secret or K_SERVICE on Kubernetes." $name) -}}
{{- end -}}
{{- if has $name $shadowable -}}
{{- fail (printf "extraEnv may not set %s: the chart manages that environment variable on the relay container." $name) -}}
{{- end -}}
{{- if hasKey $entry "value" -}}
{{- include "scion-relay.assertNoCredentialName" (dict "name" (replace "_" "-" $name) "source" (printf "extraEnv entry %s" $name)) -}}
{{- include "scion-relay.assertNoCredential" (dict "value" (dig "value" "" $entry) "source" (printf "extraEnv value of %s" $name)) -}}
{{- end -}}
{{- end -}}
{{- end }}

{{/* Percent-encode RFC 3986 userinfo characters for PostgreSQL DSNs. */}}
{{- define "scion-relay.pctEncodeUserinfo" -}}
{{- $s := toString . -}}
{{- $s = replace "%" "%25" $s -}}
{{- $s = replace ":" "%3A" $s -}}
{{- $s = replace "@" "%40" $s -}}
{{- $s = replace "/" "%2F" $s -}}
{{- $s = replace "?" "%3F" $s -}}
{{- $s = replace "#" "%23" $s -}}
{{- $s = replace "[" "%5B" $s -}}
{{- $s = replace "]" "%5D" $s -}}
{{- $s = replace " " "%20" $s -}}
{{- $s -}}
{{- end }}

{{/* Effective PostgreSQL user for relay pods. */}}
{{- define "scion-relay.databaseUser" -}}
{{- $u := trim (toString (.Values.database.user | default "")) -}}
{{- if $u -}}
{{- $u -}}
{{- else if eq .Values.database.auth "iam" -}}
{{- $gsa := trim (toString (.Values.serviceAccount.gcpServiceAccount | default "")) -}}
{{- if $gsa -}}
{{- trimSuffix ".gserviceaccount.com" $gsa -}}
{{- else -}}
{{- fail "database.user or serviceAccount.gcpServiceAccount is required when database.auth is \"iam\"." -}}
{{- end -}}
{{- else -}}
{{- fail "database.user is required when database.auth is \"password\"." -}}
{{- end -}}
{{- end }}

{{/* Derived server.database.url (with credentials when auth=password). */}}
{{- define "scion-relay.databaseUrl" -}}
{{- $user := include "scion-relay.databaseUser" . | include "scion-relay.pctEncodeUserinfo" -}}
{{- $cred := $user -}}
{{- if eq .Values.database.auth "password" -}}
{{- $pw := include "scion-relay.pctEncodeUserinfo" .Values.database.password -}}
{{- $cred = printf "%s:%s" $user $pw -}}
{{- end -}}
{{- printf "postgres://%s@127.0.0.1:%d/%s?sslmode=disable" $cred (int .Values.cloudsql.port) .Values.database.name -}}
{{- end }}

{{/* Redacted server.database.url for pod annotation checksum (never hashes password). */}}
{{- define "scion-relay.databaseUrlRedacted" -}}
{{- $user := include "scion-relay.databaseUser" . | include "scion-relay.pctEncodeUserinfo" -}}
{{- $cred := $user -}}
{{- if eq .Values.database.auth "password" -}}
{{- $cred = printf "%s:REDACTED" $user -}}
{{- end -}}
{{- printf "postgres://%s@127.0.0.1:%d/%s?sslmode=disable" $cred (int .Values.cloudsql.port) .Values.database.name -}}
{{- end }}

{{/* CLI arguments for `scion server start --role relay` (no --internal-tls-* flags). */}}
{{- define "scion-relay.args" -}}
{{- $args := list
    "server" "start"
    "--foreground"
    "--hosted"
    "--role" "relay"
    "--host" "0.0.0.0"
    "--port" (printf "%d" (int .Values.port))
    "--global" -}}
{{- $reserved := list
    "foreground" "hosted" "production" "role" "host" "port" "global"
    "config" "c" "project" "g" "profile"
    "enable-hub" "enable-runtime-broker" "enable-web" "web-port" "auto-provide"
    "session-secret" "dev-auth" "auth-token" "test-mode"
    "keyring-file" "keyring-file-allow-world-readable"
    "internal-listen" "internal-advertise"
    "internal-tls-cert-file" "internal-tls-key-file" "internal-tls-ca-file" "internal-tls-server-name" -}}
{{- range $raw := (.Values.args | default list) -}}
{{- $s := toString $raw -}}
{{- if ne (trim $s) $s -}}
{{- fail (printf "args entry %s has leading or trailing whitespace." (include "scion-relay.diagValue" $s)) -}}
{{- end -}}
{{- if hasPrefix "-" $s -}}
{{- $trimmed := regexReplaceAll "^--?" $s "" -}}
{{- $flag := lower (index (splitList "=" $trimmed) 0) -}}
{{- if has $flag $reserved -}}
{{- fail (printf "args may not set --%s: that flag is owned by the chart or invalid on --role relay." $flag) -}}
{{- end -}}
{{- include "scion-relay.assertNoCredentialName" (dict "name" $flag "source" (printf "args flag --%s" $flag)) -}}
{{- end -}}
{{- include "scion-relay.assertNoCredential" (dict "value" $s "source" "args entry") -}}
{{- $args = append $args $s -}}
{{- end -}}
{{- range $a := $args }}
- {{ $a | quote }}
{{- end }}
{{- end }}

{{/* Cloud SQL Auth Proxy container spec. */}}
{{- define "scion-relay.cloudsqlProxyContainer" -}}
{{- $cs := .Values.cloudsql -}}
{{- $args := list
    "--structured-logs"
    (printf "--port=%d" (int $cs.port))
    "--health-check"
    "--http-address=0.0.0.0"
    (printf "--http-port=%d" (int $cs.healthCheckPort)) -}}
{{- if eq .Values.database.auth "iam" -}}
{{- $args = append $args "--auto-iam-authn" -}}
{{- end -}}
{{- if $cs.privateIp -}}
{{- $args = append $args "--private-ip" -}}
{{- end -}}
{{- $args = append $args $cs.instanceConnectionName -}}
- name: cloud-sql-proxy
  image: {{ include "scion-relay.cloudsqlProxyImage" . | quote }}
  imagePullPolicy: {{ $cs.image.pullPolicy }}
  args:
    {{- range $a := $args }}
    - {{ $a | quote }}
    {{- end }}
  startupProbe:
    httpGet:
      path: /startup
      port: {{ int $cs.healthCheckPort }}
    periodSeconds: 1
    failureThreshold: 60
    timeoutSeconds: 5
  readinessProbe:
    httpGet:
      path: /readiness
      port: {{ int $cs.healthCheckPort }}
    periodSeconds: 10
    failureThreshold: 3
    timeoutSeconds: 5
  securityContext:
    {{- include "scion-relay.nonRootSecurityContext" . | nindent 4 }}
    allowPrivilegeEscalation: false
    readOnlyRootFilesystem: true
    capabilities:
      drop:
        - ALL
  {{- with $cs.resources }}
  resources:
    {{- toYaml . | nindent 4 }}
  {{- end }}
{{- end }}

{{/* Minimal settings.yaml for --role relay pods. Accepts dict: root, redact (bool). */}}
{{- define "scion-relay.settingsDoc" -}}
{{- $root := .root -}}
{{- $redact := .redact -}}
{{- $tls := $root.Values.internalTls -}}
{{- $tlsCsiOn := eq (toString (($tls.csi | default dict).enabled | default false)) "true" -}}
{{- $caDir := ternary $tls.certDir $tls.caDir $tlsCsiOn -}}
{{- $conduitOut := dict
    "internal_listen" (printf "0.0.0.0:%d" (int $tls.port))
    "internal_tls_cert_file" (printf "%s/tls.crt" $tls.certDir)
    "internal_tls_key_file" (printf "%s/tls.key" $tls.certDir)
    "internal_tls_ca_file" (printf "%s/ca.crt" $caDir)
    "internal_tls_server_name" $tls.serverName
    "peer_auth" "hmac"
    "shutdown_grace" (printf "%ds" (int $root.Values.shutdownGraceSeconds)) -}}
{{- if and (ne (toString $root.Values.lifetimeCapSeconds) "<nil>") (gt (int $root.Values.lifetimeCapSeconds) 0) -}}
{{- $conduitOut = set $conduitOut "lifetime_cap" (printf "%ds" (int $root.Values.lifetimeCapSeconds)) -}}
{{- end -}}
{{- $hubOut := dict
    "host" "0.0.0.0"
    "port" (int $root.Values.port)
    "ha" true
    "observability" (dict "metrics_enabled" $root.Values.observability.metricsEnabled)
    "conduit" $conduitOut -}}
{{- $gcpProject := trim (toString ($root.Values.observability.gcpProjectId | default "")) -}}
{{- if $gcpProject -}}
{{- $hubOut = set $hubOut "gcp_project_id" $gcpProject -}}
{{- end -}}
{{- $dbUrl := ternary (include "scion-relay.databaseUrlRedacted" $root) (include "scion-relay.databaseUrl" $root) $redact -}}
{{- $database := dict
    "driver" $root.Values.database.driver
    "url" $dbUrl
    "max_open_conns" (int $root.Values.database.maxOpenConns)
    "max_idle_conns" (int $root.Values.database.maxIdleConns)
    "conn_max_lifetime" $root.Values.database.connMaxLifetime
    "conn_max_idle_time" $root.Values.database.connMaxIdleTime -}}
{{- $trusted := list -}}
{{- range $cidr := ($root.Values.trustedProxies | default list) -}}
{{- $trusted = append $trusted (trim (toString $cidr)) -}}
{{- end -}}
{{- $server := dict
    "mode" "hosted"
    "hub" $hubOut
    "relay" (dict "hub_internal_url" $root.Values.hubInternalUrl "public_url" $root.Values.publicUrl)
    "trusted_proxies" $trusted
    "database" $database -}}
{{- $doc := dict "schema_version" "1" "server" $server -}}
{{- toYaml $doc -}}
{{- end }}

{{/* Credential-redacted SHA-256 checksum for relay settings Secret. */}}
{{- define "scion-relay.settingsChecksum" -}}
{{- include "scion-relay.settingsDoc" (dict "root" . "redact" true) | sha256sum -}}
{{- end }}

{{/* PodDisruptionBudget budget validation and rendering. */}}
{{- define "scion-relay.pdbBudget" -}}
{{- $pdb := .Values.pdb | default dict -}}
{{- $minRaw := trim (toString (ternary "" $pdb.minAvailable (eq (toString $pdb.minAvailable) "<nil>"))) -}}
{{- $maxRaw := trim (toString (ternary "" $pdb.maxUnavailable (eq (toString $pdb.maxUnavailable) "<nil>"))) -}}
{{- $validBudget := "^(0|[1-9][0-9]*|(100|[1-9]?[0-9])%)$" -}}
{{- if and $minRaw (not (regexMatch $validBudget $minRaw)) -}}
{{- fail (printf "pdb.minAvailable is %s; it must be a non-negative integer or a percentage such as \"50%%\"." (include "scion-relay.diagValue" $minRaw)) -}}
{{- end -}}
{{- if and $maxRaw (not (regexMatch $validBudget $maxRaw)) -}}
{{- fail (printf "pdb.maxUnavailable is %s; it must be a non-negative integer or a percentage such as \"50%%\"." (include "scion-relay.diagValue" $maxRaw)) -}}
{{- end -}}
{{- if and $minRaw $maxRaw -}}
{{- fail "pdb.minAvailable and pdb.maxUnavailable are both set; Kubernetes PodDisruptionBudget accepts one or the other, never both." -}}
{{- end -}}
{{- if $pdb.enabled -}}
{{- if $maxRaw -}}
{{- if regexMatch "^[0-9]+$" $maxRaw }}
maxUnavailable: {{ int $maxRaw }}
{{- else }}
maxUnavailable: {{ $maxRaw | quote }}
{{- end -}}
{{- else if $minRaw -}}
{{- if regexMatch "^[0-9]+$" $minRaw }}
minAvailable: {{ int $minRaw }}
{{- else }}
minAvailable: {{ $minRaw | quote }}
{{- end -}}
{{- else }}
maxUnavailable: 1
{{- end -}}
{{- end -}}
{{- end }}
