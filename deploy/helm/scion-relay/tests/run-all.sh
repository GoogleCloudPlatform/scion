#!/usr/bin/env bash
# Copyright 2026 Google LLC
#
# Licensed under the Apache License, Version 2.0 (the "License");
# you may not use this file except in compliance with the License.
# You may obtain a copy of the License at
#
#     http://www.apache.org/licenses/LICENSE-2.0
#
# Unless required by applicable law or agreed to in writing, software
# distributed under the License is distributed on an "AS IS" BASIS,
# WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
# See the License for the specific language governing permissions and
# limitations under the License.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
CHART_DIR="$(cd "${SCRIPT_DIR}/.." && pwd)"
TMP_DIR="$(mktemp -d)"
trap 'rm -rf "${TMP_DIR}"' EXIT

if ! command -v helm >/dev/null 2>&1; then
  echo "META-FAILURE: helm not found on PATH" >&2
  exit 2
fi
if ! command -v kubeconform >/dev/null 2>&1; then
  echo "META-FAILURE: kubeconform not found on PATH" >&2
  exit 2
fi

PASS=0
FAIL=0

pass() {
  PASS=$((PASS + 1))
  echo "PASS: $1"
}

fail() {
  FAIL=$((FAIL + 1))
  echo "FAIL: $1" >&2
}

expect_fail() {
  local label="$1"
  local pattern="$2"
  shift 2
  local errfile="${TMP_DIR}/err.txt"
  if helm template ci-guard "${CHART_DIR}" -f "${CHART_DIR}/ci/values-minimal.yaml" --namespace ci-test "$@" >"${TMP_DIR}/out.yaml" 2>"${errfile}"; then
    fail "${label} (expected render failure, but succeeded)"
  elif grep -qiE "${pattern}" "${errfile}"; then
    pass "${label}"
  else
    fail "${label} (failed, but error did not match /${pattern}/: $(head -n 3 "${errfile}"))"
  fi
}

echo "=== 1. Helm lint --strict ==="
for vf in "${CHART_DIR}/ci/values-minimal.yaml" "${CHART_DIR}/ci/values-terraform-relay-gke.yaml" "${CHART_DIR}/ci/values-csi.yaml"; do
  if helm lint --strict "${CHART_DIR}" -f "${vf}" >/dev/null; then
    pass "helm lint --strict $(basename "${vf}")"
  else
    fail "helm lint --strict $(basename "${vf}")"
  fi
done

echo "=== 2. Helm template + kubeconform -strict ==="
for pair in \
  "ci-minimal:ci/values-minimal.yaml" \
  "tfha-gke-h3-scion-relay:ci/values-terraform-relay-gke.yaml" \
  "aaaaaaaaa-bbbbbbbbb-ccccccccc-ddddddddd-eeeeeeeee-fff:ci/values-minimal.yaml"; do
  rel="${pair%%:*}"
  vf="${pair#*:}"
  out="${TMP_DIR}/render-${rel}.yaml"
  if helm template "${rel}" "${CHART_DIR}" -f "${CHART_DIR}/${vf}" --namespace ci-test >"${out}" \
     && kubeconform -strict -summary "${out}"; then
    pass "template + kubeconform (${rel} / ${vf})"
  else
    fail "template + kubeconform (${rel} / ${vf})"
  fi
done

echo "=== 3. Schema rejection of unknown key ==="
if helm template ci-schema "${CHART_DIR}" -f "${CHART_DIR}/ci/values-unknown-key.yaml" --namespace ci-test >/dev/null 2>"${TMP_DIR}/schema.err"; then
  fail "values.schema.json did not reject _ciNegativeControl"
else
  pass "values.schema.json rejected unknown key _ciNegativeControl"
fi

echo "=== 4. Rendered manifest invariants ==="
TF_OUT="${TMP_DIR}/render-tfha-gke-h3-scion-relay.yaml"
if grep -q 'maxUnavailable: 0' "${TF_OUT}" && grep -q 'maxSurge: 1' "${TF_OUT}"; then
  pass "RollingUpdate maxUnavailable: 0, maxSurge: 1"
else
  fail "RollingUpdate strategy missing maxUnavailable: 0 / maxSurge: 1"
fi

if grep -q 'scion.dev/conduit-peer-checksum: "0270da4daac514f30bece5788a87ad7b800f59476d0d7e6f70d4b61fbc4f5e9e"' "${TF_OUT}"; then
  pass "pod annotation scion.dev/conduit-peer-checksum rendered"
else
  fail "pod annotation scion.dev/conduit-peer-checksum missing"
fi

if grep -q 'shutdown_grace: 25s' "${TF_OUT}" && grep -q 'terminationGracePeriodSeconds: 45' "${TF_OUT}"; then
  pass "default shutdown_grace (25s) and terminationGracePeriodSeconds (45)"
else
  fail "shutdown_grace or terminationGracePeriodSeconds mismatch"
fi

lifecycle_block() {
  awk '
    /^          lifecycle:$/ { p=1; print; next }
    p && /^          [^ ]/ { p=0 }
    p { print }
  ' "$1"
}

if lifecycle_block "${TF_OUT}" | grep -qE '^            preStop:$' \
   && lifecycle_block "${TF_OUT}" | grep -qE '^                  - /bin/sleep$' \
   && lifecycle_block "${TF_OUT}" | grep -qE '^                  - "5"$'; then
  pass "default lifecycle.preStop hook sleeps 5s"
else
  fail "default lifecycle.preStop hook missing or mismatched"
fi

PRESTOP_ZERO_OUT="${TMP_DIR}/render-prestop-zero.yaml"
if helm template ci-prestop-zero "${CHART_DIR}" \
     -f "${CHART_DIR}/ci/values-minimal.yaml" \
     --set preStopSleepSeconds=0 \
     --namespace ci-test >"${PRESTOP_ZERO_OUT}" \
   && kubeconform -strict -summary "${PRESTOP_ZERO_OUT}" \
   && ! grep -q 'lifecycle:' "${PRESTOP_ZERO_OUT}" \
   && ! grep -q 'preStop:' "${PRESTOP_ZERO_OUT}"; then
  pass "preStopSleepSeconds=0 omits lifecycle.preStop hook"
else
  fail "preStopSleepSeconds=0 did not omit lifecycle.preStop hook cleanly"
fi

PRESTOP_NULL_OUT="${TMP_DIR}/render-prestop-null.yaml"
if helm template ci-prestop-null "${CHART_DIR}" \
     -f "${CHART_DIR}/ci/values-minimal.yaml" \
     --set preStopSleepSeconds=null \
     --namespace ci-test >"${PRESTOP_NULL_OUT}" \
   && kubeconform -strict -summary "${PRESTOP_NULL_OUT}" \
   && lifecycle_block "${PRESTOP_NULL_OUT}" | grep -qE '^            preStop:$' \
   && lifecycle_block "${PRESTOP_NULL_OUT}" | grep -qE '^                  - /bin/sleep$' \
   && lifecycle_block "${PRESTOP_NULL_OUT}" | grep -qE '^                  - "5"$'; then
  pass "preStopSleepSeconds=null falls back to default 5s preStop hook"
else
  fail "preStopSleepSeconds=null did not fall back to default 5s preStop hook"
fi

PRESTOP_CUSTOM_OUT="${TMP_DIR}/render-prestop-custom.yaml"
if helm template ci-prestop-custom "${CHART_DIR}" \
     -f "${CHART_DIR}/ci/values-minimal.yaml" \
     --set preStopSleepSeconds=10 \
     --set terminationGracePeriodSeconds=50 \
     --namespace ci-test >"${PRESTOP_CUSTOM_OUT}" \
   && kubeconform -strict -summary "${PRESTOP_CUSTOM_OUT}" \
   && lifecycle_block "${PRESTOP_CUSTOM_OUT}" | grep -qE '^            preStop:$' \
   && lifecycle_block "${PRESTOP_CUSTOM_OUT}" | grep -qE '^                  - /bin/sleep$' \
   && lifecycle_block "${PRESTOP_CUSTOM_OUT}" | grep -qE '^                  - "10"$'; then
  pass "custom preStopSleepSeconds=10 with terminationGracePeriodSeconds=50 renders cleanly"
else
  fail "custom preStopSleepSeconds=10 failed to render"
fi

if grep -q 'metrics_enabled: true' "${TF_OUT}" && grep -q 'gcp_project_id: example-project' "${TF_OUT}"; then
  pass "observability.metrics_enabled and gcp_project_id rendered in settings.yaml"
else
  fail "observability settings missing from settings.yaml"
fi

if grep -q 'trusted_proxies: \[\]' "${TF_OUT}"; then
  pass "trusted_proxies: [] rendered"
else
  fail "trusted_proxies: [] missing"
fi

if [[ $(grep -c 'defaultMode: 0440' "${TF_OUT}") -ge 2 ]]; then
  pass "relay-settings and relay-tls Secret volumes use defaultMode: 0440"
else
  fail "relay-settings and relay-tls Secret volumes missing defaultMode: 0440"
fi

# scion-home ownership (#7309): init-scion-home creates a 0700 non-root state
# subdir inside the emptyDir (clearing setgid from fsGroup) and relay mounts it
# via subPath: state instead of mounting the uid-0 emptyDir root over ~/.scion.
INIT_BLK="$(awk '/^      initContainers:$/{in_init=1;next} /^      containers:$/{in_init=0;f=0} in_init && /^        - name: init-scion-home$/{f=1} in_init && /^        - name: / && !/^        - name: init-scion-home$/{f=0} f' "${TF_OUT}")"
MAIN_BLK="$(awk '/^      containers:$/{f=1;next} /^      volumes:$/{f=0} f' "${TF_OUT}")"
if grep -qF -- '- name: init-scion-home' <<<"${INIT_BLK}" \
   && grep -qF 'mkdir -p /scion-home/state && chmod 0700 /scion-home/state && chmod g-s /scion-home/state' <<<"${INIT_BLK}" \
   && grep -qF 'runAsNonRoot: true' <<<"${INIT_BLK}" \
   && grep -qF 'allowPrivilegeEscalation: false' <<<"${INIT_BLK}" \
   && grep -qF 'readOnlyRootFilesystem: true' <<<"${INIT_BLK}" \
   && grep -qF -- '- ALL' <<<"${INIT_BLK}" \
   && grep -qF 'mountPath: /scion-home' <<<"${INIT_BLK}" \
   && ! grep -qE 'relay-settings|relay-tls|conduit-peer' <<<"${INIT_BLK}"; then
  pass "init-scion-home prepares non-root 0700 /scion-home/state without mounting secrets"
else
  fail "init-scion-home missing expected non-root setup or unexpectedly references secrets"
fi

if grep -A2 -F 'mountPath: "/home/scion/.scion"' <<<"${MAIN_BLK}" | grep -qF 'subPath: state'; then
  pass "relay container mounts scion-home with subPath: state at /home/scion/.scion"
else
  fail "relay container does not mount scion-home with subPath: state at /home/scion/.scion"
fi

CUSTOM_HOME_OUT="${TMP_DIR}/render-custom-home.yaml"
if helm template ci-custom-home "${CHART_DIR}" -f "${CHART_DIR}/ci/values-minimal.yaml" --set home=/srv/relay --set cloudsql.nativeSidecar=false --namespace ci-test >"${CUSTOM_HOME_OUT}" \
   && kubeconform -strict -summary "${CUSTOM_HOME_OUT}" \
   && grep -A2 -F 'mountPath: "/srv/relay/.scion"' "${CUSTOM_HOME_OUT}" | grep -qF 'subPath: state' \
   && awk '/^      initContainers:$/{f=1;next} /^      containers:$/{f=0} f' "${CUSTOM_HOME_OUT}" | grep -qF -- '- name: init-scion-home' \
   && ! awk '/^      initContainers:$/{f=1;next} /^      containers:$/{f=0} f' "${CUSTOM_HOME_OUT}" | grep -qF -- '- name: cloud-sql-proxy' \
   && awk '/^      containers:$/{f=1;next} /^      volumes:$/{f=0} f' "${CUSTOM_HOME_OUT}" | grep -qF -- '- name: cloud-sql-proxy'; then
  pass "custom home (/srv/relay) mounts subPath: state and nativeSidecar=false keeps init-scion-home in initContainers while moving proxy to containers"
else
  fail "custom home or nativeSidecar=false initContainer placement failed"
fi

# Settings isolation: no hub session secret, OAuth, GCS, or Secret Manager backend.
if grep -qE 'session_secret|oauth|storage:|gcpsm|secret_manager' "${TF_OUT}"; then
  fail "relay settings leaked hub-only config keys"
else
  pass "relay settings isolated (no session/oauth/storage/gcpsm keys)"
fi

# Password redaction in checksum/relay-settings: changing password alone must NOT change checksum.
PW1_OUT="${TMP_DIR}/pw1.yaml"
PW2_OUT="${TMP_DIR}/pw2.yaml"
helm template tfha-gke-h3-scion-relay "${CHART_DIR}" -f "${CHART_DIR}/ci/values-terraform-relay-gke.yaml" --set database.password=first-pw-12345 --namespace ci-test >"${PW1_OUT}"
helm template tfha-gke-h3-scion-relay "${CHART_DIR}" -f "${CHART_DIR}/ci/values-terraform-relay-gke.yaml" --set database.password=second-pw-67890 --namespace ci-test >"${PW2_OUT}"
CS1="$(grep 'checksum/relay-settings:' "${PW1_OUT}")"
CS2="$(grep 'checksum/relay-settings:' "${PW2_OUT}")"
if [[ -n "${CS1}" && "${CS1}" == "${CS2}" ]]; then
  pass "checksum/relay-settings redacts database.password"
else
  fail "checksum/relay-settings changed when only database.password changed (${CS1} vs ${CS2})"
fi

# IAM auth passes --auto-iam-authn to cloud-sql-proxy.
MIN_OUT="${TMP_DIR}/render-ci-minimal.yaml"
if grep -q -- '--auto-iam-authn' "${MIN_OUT}"; then
  pass "IAM auth passes --auto-iam-authn to cloud-sql-proxy"
else
  fail "IAM auth missing --auto-iam-authn"
fi

# NetworkPolicy is opt-in (default false).
if grep -q '^kind: NetworkPolicy$' "${MIN_OUT}" || grep -q '^kind: NetworkPolicy$' "${TF_OUT}"; then
  fail "NetworkPolicy rendered when networkPolicy.enabled is false"
else
  pass "NetworkPolicy omitted by default (networkPolicy.enabled: false)"
fi

echo "=== 4b. NetworkPolicy render + kubeconform -strict (design.md §3.5) ==="
NP_OUT="${TMP_DIR}/render-netpol.yaml"
if helm template tfha-gke-h3-scion-relay "${CHART_DIR}" \
     -f "${CHART_DIR}/ci/values-terraform-relay-gke.yaml" \
     --set networkPolicy.enabled=true \
     --namespace ci-test >"${NP_OUT}" \
   && kubeconform -strict -summary "${NP_OUT}"; then
  pass "NetworkPolicy render + kubeconform -strict (default hub selector)"
else
  fail "NetworkPolicy render + kubeconform -strict (default hub selector)"
fi

# Extract only the NetworkPolicy document for focused assertions.
NP_DOC="${TMP_DIR}/netpol-only.yaml"
awk '/^---$/{if(doc ~ /kind: NetworkPolicy/) print doc; doc=""; next} {doc = doc $0 "\n"} END{if(doc ~ /kind: NetworkPolicy/) print doc}' "${NP_OUT}" >"${NP_DOC}"

if grep -q '^kind: NetworkPolicy$' "${NP_DOC}" \
   && grep -q 'app.kubernetes.io/name: scion-relay' "${NP_DOC}" \
   && grep -q 'app.kubernetes.io/instance: tfha-gke-h3-scion-relay' "${NP_DOC}" \
   && grep -q 'app.kubernetes.io/name: scion-hub' "${NP_DOC}" \
   && grep -q 'app.kubernetes.io/instance: "tfha-gke-h3"' "${NP_DOC}" \
   && grep -q 'protocol: TCP' "${NP_DOC}" \
   && grep -q 'port: 9443' "${NP_DOC}" \
   && ! grep -q 'port: 8080' "${NP_DOC}" \
   && ! grep -q 'namespaceSelector:' "${NP_DOC}" \
   && ! grep -q 'Egress' "${NP_DOC}" \
   && ! grep -q '^  egress:' "${NP_DOC}"; then
  pass "NetworkPolicy selects relay pods and restricts TCP 9443 ingress to Hub + Relay pods in namespace (no 8080, no Egress)"
else
  fail "NetworkPolicy document did not match expected ingress rules"
fi

NP_CUSTOM_OUT="${TMP_DIR}/render-netpol-custom.yaml"
if helm template ci-netpol-custom "${CHART_DIR}" \
     -f "${CHART_DIR}/ci/values-minimal.yaml" \
     --set networkPolicy.enabled=true \
     --set internalTls.port=9444 \
     --set networkPolicy.hubSelectorLabels.app=custom-hub \
     --namespace ci-test >"${NP_CUSTOM_OUT}" \
   && kubeconform -strict -summary "${NP_CUSTOM_OUT}" \
   && grep -q 'app: custom-hub' "${NP_CUSTOM_OUT}" \
   && grep -q 'port: 9444' "${NP_CUSTOM_OUT}"; then
  pass "NetworkPolicy supports custom hubSelectorLabels and custom internalTls.port"
else
  fail "NetworkPolicy custom hubSelectorLabels / internalTls.port failed"
fi

NP_EGRESS_OUT="${TMP_DIR}/render-netpol-egress.yaml"
if helm template ci-netpol-egress "${CHART_DIR}" \
     -f "${CHART_DIR}/ci/values-minimal.yaml" \
     --set networkPolicy.enabled=true \
     --set networkPolicy.egress.enabled=true \
     --set-json 'networkPolicy.egress.rules=[{"to":[{"namespaceSelector":{"matchLabels":{"kubernetes.io/metadata.name":"kube-system"}},"podSelector":{"matchLabels":{"k8s-app":"kube-dns"}}}],"ports":[{"protocol":"UDP","port":53},{"protocol":"TCP","port":53}]},{"to":[{"ipBlock":{"cidr":"10.0.0.0/8","except":["10.0.1.0/24"]}}],"ports":[{"protocol":"TCP","port":443}]}]' \
     --namespace ci-test >"${NP_EGRESS_OUT}" \
   && kubeconform -strict -summary "${NP_EGRESS_OUT}"; then
  NP_EGRESS_DOC="${TMP_DIR}/netpol-egress-only.yaml"
  awk '/^---$/{if(doc ~ /kind: NetworkPolicy/) print doc; doc=""; next} {doc = doc $0 "\n"} END{if(doc ~ /kind: NetworkPolicy/) print doc}' "${NP_EGRESS_OUT}" >"${NP_EGRESS_DOC}"
  if grep -q '^    - Ingress$' "${NP_EGRESS_DOC}" \
     && grep -q '^    - Egress$' "${NP_EGRESS_DOC}" \
     && grep -q '^  egress:$' "${NP_EGRESS_DOC}" \
     && grep -q 'k8s-app: kube-dns' "${NP_EGRESS_DOC}" \
     && grep -q 'kubernetes.io/metadata.name: kube-system' "${NP_EGRESS_DOC}" \
     && grep -q 'protocol: UDP' "${NP_EGRESS_DOC}" \
     && grep -q 'port: 53' "${NP_EGRESS_DOC}" \
     && grep -q 'cidr: 10.0.0.0/8' "${NP_EGRESS_DOC}" \
     && grep -q '10.0.1.0/24' "${NP_EGRESS_DOC}" \
     && grep -q 'port: 443' "${NP_EGRESS_DOC}"; then
    pass "NetworkPolicy egress rules render + kubeconform -strict (DNS + CIDR)"
  else
    fail "NetworkPolicy egress rules rendered but did not match expected policyTypes / egress content"
  fi
else
  fail "NetworkPolicy egress rules render + kubeconform -strict"
fi

NP_EGRESS_DENY_OUT="${TMP_DIR}/render-netpol-egress-deny.yaml"
if helm template ci-netpol-egress-deny "${CHART_DIR}" \
     -f "${CHART_DIR}/ci/values-minimal.yaml" \
     --set networkPolicy.enabled=true \
     --set networkPolicy.egress.enabled=true \
     --namespace ci-test >"${NP_EGRESS_DENY_OUT}" \
   && kubeconform -strict -summary "${NP_EGRESS_DENY_OUT}" \
   && grep -q '^    - Egress$' "${NP_EGRESS_DENY_OUT}" \
   && grep -q '^  egress: \[\]$' "${NP_EGRESS_DENY_OUT}"; then
  pass "NetworkPolicy egress.enabled=true with empty rules emits explicit default-deny egress: [] + kubeconform -strict"
else
  fail "NetworkPolicy egress.enabled=true with empty rules failed"
fi

expect_fail "schema: unknown key under networkPolicy rejected" "additionalProperties|not allowed" --set networkPolicy.unknownField=true
expect_fail "schema: unknown key under networkPolicy.egress rejected" "additionalProperties|not allowed" --set networkPolicy.enabled=true --set networkPolicy.egress.unknownField=true
expect_fail "schema: unknown key under networkPolicy.egress.rules rejected" "additionalProperties|not allowed" --set networkPolicy.enabled=true --set networkPolicy.egress.enabled=true --set-json 'networkPolicy.egress.rules=[{"from":[{"ipBlock":{"cidr":"10.0.0.0/8"}}]}]'
expect_fail "schema: invalid protocol under networkPolicy.egress.rules rejected" "protocol|must be one of|not valid" --set networkPolicy.enabled=true --set networkPolicy.egress.enabled=true --set-json 'networkPolicy.egress.rules=[{"ports":[{"protocol":"ICMP","port":53}]}]'
expect_fail "schema: out-of-range port under networkPolicy.egress.rules rejected" "port|65535|not valid|oneOf" --set networkPolicy.enabled=true --set networkPolicy.egress.enabled=true --set-json 'networkPolicy.egress.rules=[{"ports":[{"protocol":"TCP","port":65536}]}]'
expect_fail "schema: endPort with string port rejected" "port|integer|not valid|schema" --set networkPolicy.enabled=true --set networkPolicy.egress.enabled=true --set-json 'networkPolicy.egress.rules=[{"ports":[{"protocol":"TCP","port":"https","endPort":8443}]}]'
expect_fail "schema: empty peer under networkPolicy.egress.rules rejected" "oneOf|not valid|schema" --set networkPolicy.enabled=true --set networkPolicy.egress.enabled=true --set-json 'networkPolicy.egress.rules=[{"to":[{}]}]'
expect_fail "schema: combining ipBlock and podSelector under networkPolicy.egress.rules rejected" "oneOf|not valid|schema" --set networkPolicy.enabled=true --set networkPolicy.egress.enabled=true --set-json 'networkPolicy.egress.rules=[{"to":[{"ipBlock":{"cidr":"10.0.0.0/8"},"podSelector":{"matchLabels":{"app":"hub"}}}]}]'
expect_fail "guard: networkPolicy.egress.enabled=true without networkPolicy.enabled refused" "networkPolicy.egress.enabled is true while networkPolicy.enabled is false" --set networkPolicy.egress.enabled=true
expect_fail "guard: networkPolicy.egress.rules without networkPolicy.egress.enabled refused (policy off)" "networkPolicy.egress.rules is set while networkPolicy.egress.enabled is false" --set-json 'networkPolicy.egress.rules=[{"ports":[{"protocol":"UDP","port":53}]}]'
expect_fail "guard: networkPolicy.egress.rules without networkPolicy.egress.enabled refused (policy on)" "networkPolicy.egress.rules is set while networkPolicy.egress.enabled is false" --set networkPolicy.enabled=true --set-json 'networkPolicy.egress.rules=[{"ports":[{"protocol":"UDP","port":53}]}]'
expect_fail "guard: non-boolean networkPolicy.egress.enabled rejected with --skip-schema-validation" 'networkPolicy.egress.enabled is "yes"; it must be a boolean' --skip-schema-validation --set networkPolicy.enabled=true --set-string networkPolicy.egress.enabled=yes
expect_fail "guard: credential embedded in networkPolicy.egress.rules refused" "inline token" --set networkPolicy.enabled=true --set networkPolicy.egress.enabled=true --set 'networkPolicy.egress.rules[0].to[0].ipBlock.cidr=ghp_1234567890abcdef'

# SecretProviderClass is opt-in (default false).
if grep -q '^kind: SecretProviderClass$' "${MIN_OUT}" || grep -q '^kind: SecretProviderClass$' "${TF_OUT}"; then
  fail "SecretProviderClass rendered when CSI mode is disabled"
else
  pass "SecretProviderClass omitted by default (CSI disabled)"
fi

echo "=== 4c. Secret Manager CSI render + kubeconform -strict (design.md §3.4 Mode 3) ==="
CSI_OUT="${TMP_DIR}/render-csi.yaml"
if helm template tfha-gke-h3-scion-relay "${CHART_DIR}" \
     -f "${CHART_DIR}/ci/values-csi.yaml" \
     --namespace ci-test >"${CSI_OUT}" \
   && kubeconform -strict -skip SecretProviderClass -summary "${CSI_OUT}"; then
  pass "CSI fixture render + kubeconform -strict (skipping SecretProviderClass CRD)"
else
  fail "CSI fixture render + kubeconform -strict"
fi

SPC_DOC="${TMP_DIR}/spc-only.yaml"
awk '/^---$/{if(doc ~ /kind: SecretProviderClass/) print doc; doc=""; next} {doc = doc $0 "\n"} END{if(doc ~ /kind: SecretProviderClass/) print doc}' "${CSI_OUT}" >"${SPC_DOC}"

if grep -q '^apiVersion: secrets-store.csi.x-k8s.io/v1$' "${SPC_DOC}" \
   && grep -q '^kind: SecretProviderClass$' "${SPC_DOC}" \
   && grep -q 'provider: gcp' "${SPC_DOC}" \
   && grep -q 'projects/example-project/secrets/tfha-gke-h3-conduit-tls-relay/versions/latest' "${SPC_DOC}" \
   && grep -q 'projects/example-project/secrets/tfha-gke-h3-conduit-ca/versions/latest' "${SPC_DOC}" \
   && grep -q 'projects/example-project/secrets/tfha-gke-h3-conduit-peer/versions/latest' "${SPC_DOC}" \
   && grep -q 'path: "tls.crt"' "${SPC_DOC}" \
   && grep -q 'path: "tls.key"' "${SPC_DOC}" \
   && grep -q 'path: "ca.crt"' "${SPC_DOC}" \
   && grep -q 'path: "peer-secret"' "${SPC_DOC}" \
   && grep -q 'secretName: tfha-gke-h3-conduit-peer' "${SPC_DOC}" \
   && grep -q 'objectName: peer-secret' "${SPC_DOC}" \
   && grep -q 'key: SCION_SERVER_HUB_CONDUIT_PEERSECRET' "${SPC_DOC}"; then
  pass "SecretProviderClass renders GCP provider, TLS files, and peer secretObjects"
else
  fail "SecretProviderClass document did not match expected CSI spec"
fi

if grep -q 'driver: secrets-store.csi.k8s.io' "${CSI_OUT}" \
   && grep -q 'secretProviderClass: "tfha-gke-h3-scion-relay-conduit-csi"' "${CSI_OUT}" \
   && grep -q 'name: tfha-gke-h3-conduit-peer' "${CSI_OUT}" \
   && grep -q 'internal_tls_ca_file: /var/run/scion/conduit-tls/ca.crt' "${CSI_OUT}" \
   && ! grep -q 'name: relay-tls-ca$' "${CSI_OUT}"; then
  pass "CSI Deployment mounts secrets-store.csi.k8s.io volume, points internal_tls_ca_file at certDir, and refs synced peer Secret"
else
  fail "CSI Deployment volume or settings mismatch"
fi

expect_fail "schema: unknown key under internalTls.csi rejected" "additionalProperties|not allowed" --set internalTls.csi.unknownField=true
expect_fail "schema: unknown key under peerSecret.csi rejected" "additionalProperties|not allowed" --set peerSecret.csi.unknownField=true

echo "=== 4d. PodDisruptionBudget auto defaults ==="
if grep -q '^kind: PodDisruptionBudget$' "${MIN_OUT}" && grep -q 'maxUnavailable: 1' "${MIN_OUT}"; then
  pass "pdb.enabled=auto renders PDB (maxUnavailable: 1) by default at replicaCount=2"
else
  fail "pdb.enabled=auto did not render PDB at default replicaCount=2"
fi

PDB_ONE_OUT="${TMP_DIR}/render-pdb-one.yaml"
if helm template ci-pdb-one "${CHART_DIR}" -f "${CHART_DIR}/ci/values-minimal.yaml" --set replicaCount=1 --namespace ci-test >"${PDB_ONE_OUT}" \
   && ! grep -q '^kind: PodDisruptionBudget$' "${PDB_ONE_OUT}"; then
  pass "pdb.enabled=auto omits PDB when replicaCount=1"
else
  fail "pdb.enabled=auto rendered PDB when replicaCount=1"
fi

PDB_OFF_OUT="${TMP_DIR}/render-pdb-off.yaml"
if helm template ci-pdb-off "${CHART_DIR}" -f "${CHART_DIR}/ci/values-minimal.yaml" --set pdb.enabled=false --namespace ci-test >"${PDB_OFF_OUT}" \
   && ! grep -q '^kind: PodDisruptionBudget$' "${PDB_OFF_OUT}"; then
  pass "pdb.enabled=false suppresses PDB at replicaCount=2"
else
  fail "pdb.enabled=false rendered PDB at replicaCount=2"
fi

expect_fail "schema: invalid pdb.enabled string rejected" "does not match|not valid|must be" --set-string pdb.enabled=invalid
expect_fail "guard: invalid pdb.enabled string rejected with --skip-schema-validation" 'pdb.enabled is "invalid"' --skip-schema-validation --set-string pdb.enabled=invalid -s templates/deployment.yaml

echo "=== 5. Render guards (design.md §3.2) ==="
expect_fail "guard 1a: missing hubInternalUrl" "hubInternalUrl" --set hubInternalUrl=""
expect_fail "guard 1b: non-https hubInternalUrl" "hubInternalUrl" --set hubInternalUrl="http://hub:9443"
expect_fail "guard 2a: missing publicUrl" "publicUrl" --set publicUrl=""
expect_fail "guard 2b: non-https publicUrl" "publicUrl" --set publicUrl="http://example.com"
expect_fail "guard 3a: missing internalTls.existingSecret" "internalTls.existingSecret" --set internalTls.existingSecret=""
expect_fail "guard 3b: missing internalTls.serverName" "internalTls.serverName" --set internalTls.serverName=""
expect_fail "guard 4: missing peerSecret.existingSecret" "peerSecret.existingSecret" --set peerSecret.existingSecret=""
expect_fail "guard 5a: database.driver != postgres" "database.driver" --set database.driver="sqlite"
expect_fail "guard 5b: cloudsql.enabled != true" "cloudsql.enabled" --set cloudsql.enabled=false
expect_fail "guard 6a: iam auth with non-empty password" "database.password" --set database.auth=iam --set database.password=oops
expect_fail "guard 6b: password auth with empty password" "database.password" --set database.auth=password --set database.password=""
expect_fail "guard 7: replicaCount < 1" "replicaCount" --set replicaCount=0
expect_fail "guard 8: TGPS < shutdownGraceSeconds + preStopSleepSeconds + 15" "terminationGracePeriodSeconds" --set shutdownGraceSeconds=35 --set terminationGracePeriodSeconds=45
expect_fail "guard 8b: TGPS < shutdownGraceSeconds + preStopSleepSeconds + 15 (preStop boundary)" "terminationGracePeriodSeconds" --set shutdownGraceSeconds=26 --set terminationGracePeriodSeconds=45 --set preStopSleepSeconds=5
expect_fail "guard 8c: negative preStopSleepSeconds rejected by schema" "preStopSleepSeconds|greater than or equal to 0|>= 0" --set preStopSleepSeconds=-1
expect_fail "guard 8d: negative preStopSleepSeconds rejected by template guard" "preStopSleepSeconds" --skip-schema-validation --set preStopSleepSeconds=-1
printf 'preStopSleepSeconds: -0.5\n' >"${TMP_DIR}/prestop-neg-frac.yaml"
expect_fail "guard 8e: negative fractional preStopSleepSeconds rejected by template guard" "preStopSleepSeconds must be a non-negative integer" --skip-schema-validation -f "${TMP_DIR}/prestop-neg-frac.yaml"
printf 'preStopSleepSeconds: 5.5\n' >"${TMP_DIR}/prestop-pos-frac.yaml"
expect_fail "guard 8f: positive fractional preStopSleepSeconds rejected by template guard" "preStopSleepSeconds must be a non-negative integer" --skip-schema-validation -f "${TMP_DIR}/prestop-pos-frac.yaml"
expect_fail "guard 8g: int64-overflowing preStopSleepSeconds rejected without wrap bypass" "must be strictly less than terminationGracePeriodSeconds" --set preStopSleepSeconds=9223372036854775800
expect_fail "guard 8h: int64-overflowing shutdownGraceSeconds rejected without wrap bypass" "terminationGracePeriodSeconds" --set shutdownGraceSeconds=9223372036854775800
expect_fail "guard 9: port collision (port == internalTls.port)" "claimed by both" --set port=9443 --set internalTls.port=9443
expect_fail "guard 10a: credential leak in podAnnotations" "credential|private key|token" --set podAnnotations.my_password=abc
expect_fail "guard 10b: reserved SCION_SERVER_SESSION_SECRET in extraEnv" "extraEnv may not set" --set 'extraEnv[0].name=SCION_SERVER_SESSION_SECRET' --set 'extraEnv[0].value=x'
expect_fail "guard 10b2: canonical SCION_SERVER_OIDCLOGIN_ENABLED in extraEnv" "extraEnv may not set" --set 'extraEnv[0].name=SCION_SERVER_OIDCLOGIN_ENABLED' --set 'extraEnv[0].value=true'
expect_fail "guard 10b3: mixed-case SCION_SERVER_OidcLogin_ClientId in extraEnv" "extraEnv may not set" --set 'extraEnv[0].name=SCION_SERVER_OidcLogin_ClientId' --set 'extraEnv[0].value=id'
expect_fail "guard 10b4: mixed-case SCION_SERVER_database_driver in extraEnv" "extraEnv may not set" --set 'extraEnv[0].name=SCION_SERVER_database_driver' --set 'extraEnv[0].value=sqlite'
expect_fail "guard 10b5: collapsed credential suffix MY_DEVTOKEN in extraEnv" "looks like a credential name" --set 'extraEnv[0].name=MY_DEVTOKEN' --set 'extraEnv[0].value=x'
if helm template scion-relay "${CHART_DIR}" -f "${CHART_DIR}/ci/values-iam.yaml" --set 'extraEnv[0].name=SCION_SERVER_LOG_LEVEL' --set 'extraEnv[0].value=debug' >/dev/null 2>&1; then
  pass "guard 10b6: allowed SCION_SERVER_LOG_LEVEL in extraEnv passes"
else
  fail "guard 10b6: allowed SCION_SERVER_LOG_LEVEL in extraEnv was rejected"
fi
expect_fail "guard 10c: token in peerSecret.checksum" "inline token" --set peerSecret.checksum=ghp_1234567890abcdef
expect_fail "guard 10d: mid-string token in args" "inline token" --set 'args[0]=--flag=ghp_1234567890abcdef'
expect_fail "guard 11a: known-old image tag < 0.2.0" "below the minimum relay TLS release" --set image.tag=0.1.0
expect_fail "guard 11b: digest without allowUnverifiedImage" "allowUnverifiedImage" --set image.digest=sha256:feedfacefeedfacefeedfacefeedfacefeedfacefeedfacefeedfacefeedface --set internalTls.allowUnverifiedImage=false
expect_fail "guard liveness without startup" "probes.liveness.enabled" --set probes.startup.enabled=false --set probes.liveness.enabled=true
expect_fail "guard csi: internalTls.existingSecret mutually exclusive with internalTls.csi.enabled" "mutually exclusive" \
  --set internalTls.csi.enabled=true \
  --set internalTls.csi.certSecret=projects/p/secrets/s/versions/latest \
  --set internalTls.csi.caSecret=projects/p/secrets/ca/versions/latest
expect_fail "guard csi: internalTls.csi.enabled requires certSecret" "internalTls.csi.certSecret" \
  --set internalTls.existingSecret="" \
  --set internalTls.csi.enabled=true \
  --set internalTls.csi.caSecret=projects/p/secrets/ca/versions/latest
expect_fail "guard csi: internalTls.csi.enabled requires caSecret" "internalTls.csi.caSecret" \
  --set internalTls.existingSecret="" \
  --set internalTls.csi.enabled=true \
  --set internalTls.csi.certSecret=projects/p/secrets/s/versions/latest
expect_fail "guard csi: peerSecret.existingSecret mutually exclusive with peerSecret.csi.enabled" "mutually exclusive" \
  --set peerSecret.csi.enabled=true \
  --set peerSecret.csi.secret=projects/p/secrets/peer/versions/latest
expect_fail "guard csi: peerSecret.csi.enabled requires secret" "peerSecret.csi.secret" \
  --set peerSecret.existingSecret="" \
  --set peerSecret.csi.enabled=true

echo "=== 6. External / in-cluster PostgreSQL (cloudsql.enabled=false + database.existingSecret) ==="
EXT_PG_OUT="${TMP_DIR}/render-ext-pg.yaml"
if helm template ci-ext-pg "${CHART_DIR}" \
     -f "${CHART_DIR}/ci/values-minimal.yaml" \
     --set cloudsql.enabled=false \
     --set cloudsql.instanceConnectionName="" \
     --set database.auth=password \
     --set database.name="" \
     --set database.user="" \
     --set database.password="" \
     --set database.existingSecret=relay-pg-dsn \
     --set database.existingSecretKey=RELAY_PG_URL \
     --namespace ci-test >"${EXT_PG_OUT}" \
   && kubeconform -strict -summary "${EXT_PG_OUT}"; then
  pass "external Postgres render + kubeconform -strict"
else
  fail "external Postgres render + kubeconform -strict"
fi

EXT_PG_SECRET="${TMP_DIR}/render-ext-pg-secret.yaml"
awk '/^---$/{if(doc ~ /kind: Secret/) print doc; doc=""; next} {doc = doc $0 "\n"} END{if(doc ~ /kind: Secret/) print doc}' "${EXT_PG_OUT}" >"${EXT_PG_SECRET}"
if grep -q 'name: SCION_SERVER_DATABASE_URL' "${EXT_PG_OUT}" \
   && grep -q 'name: "relay-pg-dsn"' "${EXT_PG_OUT}" \
   && grep -q 'key: "RELAY_PG_URL"' "${EXT_PG_OUT}" \
   && grep -q 'driver: postgres' "${EXT_PG_SECRET}" \
   && ! grep -q 'cloud-sql-proxy' "${EXT_PG_OUT}" \
   && ! grep -qE '^[[:space:]]+url:' "${EXT_PG_SECRET}"; then
  pass "external Postgres injects SCION_SERVER_DATABASE_URL secretKeyRef and omits cloud-sql-proxy and settings url"
else
  fail "external Postgres manifest did not match expected secretKeyRef / no-proxy shape"
fi

# Numeric/boolean Secret name and key must be YAML-quoted so kubeconform/K8s parse them as strings.
EXT_PG_NUM_OUT="${TMP_DIR}/render-ext-pg-num.yaml"
if helm template ci-ext-pg-num "${CHART_DIR}" \
     -f "${CHART_DIR}/ci/values-minimal.yaml" \
     --set cloudsql.enabled=false \
     --set cloudsql.instanceConnectionName="" \
     --set database.auth=password \
     --set database.name="" \
     --set database.user="" \
     --set database.password="" \
     --set-string database.existingSecret=123456 \
     --set-string database.existingSecretKey=true \
     --namespace ci-test >"${EXT_PG_NUM_OUT}" \
   && kubeconform -strict -summary "${EXT_PG_NUM_OUT}" \
   && grep -q 'name: "123456"' "${EXT_PG_NUM_OUT}" \
   && grep -q 'key: "true"' "${EXT_PG_NUM_OUT}"; then
  pass "external Postgres YAML-quotes numeric/boolean secretKeyRef name and key (kubeconform -strict)"
else
  fail "external Postgres failed quoting/kubeconform for numeric/boolean secretKeyRef"
fi

# When cloudsql.enabled is false, cloudsql ports are not active so port 5432 does not collide.
if helm template ci-ext-pg-port "${CHART_DIR}" \
     -f "${CHART_DIR}/ci/values-minimal.yaml" \
     --set cloudsql.enabled=false \
     --set cloudsql.instanceConnectionName="" \
     --set database.auth=password \
     --set database.name="" \
     --set database.user="" \
     --set database.password="" \
     --set database.existingSecret=relay-pg-dsn \
     --set port=5432 \
     --namespace ci-test >/dev/null 2>"${TMP_DIR}/ext-port.err"; then
  pass "external Postgres ignores cloudsql.port in pod port-collision check"
else
  fail "external Postgres falsely flagged cloudsql.port collision: $(head -n 2 "${TMP_DIR}/ext-port.err")"
fi

expect_fail "guard ext-pg: database.existingSecret mutually exclusive with cloudsql.enabled=true" "mutually exclusive" \
  --set database.existingSecret=relay-pg-dsn
expect_fail "guard ext-pg: database.existingSecretKey requires database.existingSecret" "existingSecret" \
  --set database.existingSecretKey=RELAY_PG_URL
expect_fail "guard ext-pg: inert Cloud SQL fields refused alongside database.existingSecret" "silently discarded" \
  --set cloudsql.enabled=false \
  --set database.existingSecret=relay-pg-dsn
expect_fail "guard ext-pg: inert database.auth=iam refused alongside database.existingSecret" "database.auth" \
  --set cloudsql.enabled=false \
  --set cloudsql.instanceConnectionName="" \
  --set database.auth=iam \
  --set database.name="" \
  --set database.user="" \
  --set database.password="" \
  --set database.existingSecret=relay-pg-dsn
expect_fail "guard ext-pg: invalid Kubernetes Secret name rejected (schema)" "pattern|existingSecret" \
  --set cloudsql.enabled=false \
  --set cloudsql.instanceConnectionName="" \
  --set database.auth=password \
  --set database.name="" \
  --set database.user="" \
  --set database.password="" \
  --set database.existingSecret=BAD_SECRET
expect_fail "guard ext-pg: invalid Kubernetes Secret name rejected (template)" "valid Kubernetes Secret name" \
  --skip-schema-validation \
  --set cloudsql.enabled=false \
  --set cloudsql.instanceConnectionName="" \
  --set database.auth=password \
  --set database.name="" \
  --set database.user="" \
  --set database.password="" \
  --set database.existingSecret=a..b
expect_fail "guard ext-pg: invalid Secret key rejected (schema)" "pattern|existingSecretKey" \
  --set cloudsql.enabled=false \
  --set cloudsql.instanceConnectionName="" \
  --set database.auth=password \
  --set database.name="" \
  --set database.user="" \
  --set database.password="" \
  --set database.existingSecret=relay-pg-dsn \
  --set database.existingSecretKey=bad/key
expect_fail "guard ext-pg: dot-dot Secret key rejected (template)" "Secret data key" \
  --skip-schema-validation \
  --set cloudsql.enabled=false \
  --set cloudsql.instanceConnectionName="" \
  --set database.auth=password \
  --set database.name="" \
  --set database.user="" \
  --set database.password="" \
  --set database.existingSecret=relay-pg-dsn \
  --set database.existingSecretKey=..

echo "=== Summary: ${PASS} passed, ${FAIL} failed ==="
if [[ "${FAIL}" -gt 0 ]]; then
  exit 1
fi
