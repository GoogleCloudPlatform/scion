#!/bin/bash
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

# extras/cloudrun-iap-proxy/deploy-public.sh - Deploy Go Public Ingress Reverse Proxy to Cloud Run

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"

# Configuration with defaults
PROJECT_ID="${PROJECT_ID:-$(gcloud config get-value project 2>/dev/null || true)}"
REGION="${REGION:-us-central1}"
SERVICE_NAME="${SERVICE_NAME:-scion-hub-public-proxy}"
TARGET_URL="${TARGET_URL:-}"
PUBLIC_HOST="${PUBLIC_HOST:-}"
CONTENT_HOST="${CONTENT_HOST:-}"
TRUST_GFE_XFF="${TRUST_GFE_XFF:-true}"
VPC_NETWORK="${VPC_NETWORK:-default}"
VPC_SUBNET="${VPC_SUBNET:-default}"
MIN_INSTANCES="${MIN_INSTANCES:-0}"

usage() {
    echo "Usage: TARGET_URL=<target-url> PUBLIC_HOST=<public-host> [CONTENT_HOST=<content-host>] [PROJECT_ID=<project-id>] [REGION=<region>] [SERVICE_NAME=<service-name>] $0"
    echo ""
    echo "Environment Variables:"
    echo "  TARGET_URL     Target backend URL to proxy to (e.g., http://10.128.0.2:8080) [Required]"
    echo "  PUBLIC_HOST    Hostname pinned onto outbound Host header (e.g., public.example.com) [Required]"
    echo "  CONTENT_HOST   Optional secondary content hostname (e.g., content.example-usercontent.com)"
    echo "  TRUST_GFE_XFF  Trust Google Front End X-Forwarded-For client IP (default: '${TRUST_GFE_XFF}')"
    echo "  PROJECT_ID     GCP project ID (default: current gcloud project: '${PROJECT_ID}')"
    echo "  REGION         Cloud Run region (default: '${REGION}')"
    echo "  SERVICE_NAME   Cloud Run service name (default: '${SERVICE_NAME}')"
    echo "  VPC_NETWORK    VPC network for Direct VPC Egress (default: '${VPC_NETWORK}')"
    echo "  VPC_SUBNET     VPC subnetwork for Direct VPC Egress (default: '${VPC_SUBNET}')"
    echo "  MIN_INSTANCES  Minimum Cloud Run instances (default: '${MIN_INSTANCES}')"
    exit 1
}

validate_host_var() {
    local name="$1"
    local val="$2"
    if [[ "${val}" == *"://"* || "${val}" == *"/"* || "${val}" == *"?"* || "${val}" == *"#"* || "${val}" == *"@"* || "${val}" == *","* || "${val}" =~ [[:space:]] ]]; then
        echo "ERROR: ${name} ('${val}') must be a plain host or host:port with no scheme, path, query, comma, or whitespace." >&2
        usage
    fi
}

if [[ -z "${TARGET_URL}" ]]; then
    echo "ERROR: TARGET_URL is required." >&2
    usage
fi

if [[ "${TARGET_URL}" == *","* || "${TARGET_URL}" =~ [[:space:]] ]]; then
    echo "ERROR: TARGET_URL ('${TARGET_URL}') must not contain commas or whitespace." >&2
    usage
fi

if [[ -z "${PUBLIC_HOST}" ]]; then
    echo "ERROR: PUBLIC_HOST is required in public proxy mode." >&2
    usage
fi
validate_host_var "PUBLIC_HOST" "${PUBLIC_HOST}"

if [[ -n "${CONTENT_HOST}" ]]; then
    validate_host_var "CONTENT_HOST" "${CONTENT_HOST}"
    if [[ "$(printf '%s' "${CONTENT_HOST}" | tr '[:upper:]' '[:lower:]')" == "$(printf '%s' "${PUBLIC_HOST}" | tr '[:upper:]' '[:lower:]')" ]]; then
        echo "ERROR: CONTENT_HOST ('${CONTENT_HOST}') must not equal PUBLIC_HOST ('${PUBLIC_HOST}')." >&2
        usage
    fi
fi

case "${TRUST_GFE_XFF}" in
    true|false) ;;
    *)
        echo "ERROR: TRUST_GFE_XFF must be 'true' or 'false' (got '${TRUST_GFE_XFF}')." >&2
        usage
        ;;
esac

if [[ ! "${MIN_INSTANCES}" =~ ^[0-9]+$ ]]; then
    echo "ERROR: MIN_INSTANCES must be a non-negative integer (got '${MIN_INSTANCES}')." >&2
    usage
fi

if [[ -z "${PROJECT_ID}" ]]; then
    echo "ERROR: PROJECT_ID is required (set PROJECT_ID or configure active gcloud project)." >&2
    usage
fi

ENV_VARS="PROXY_MODE=public,TARGET_URL=${TARGET_URL},PUBLIC_HOST=${PUBLIC_HOST},TRUST_GFE_XFF=${TRUST_GFE_XFF}"
if [[ -n "${CONTENT_HOST}" ]]; then
    ENV_VARS="${ENV_VARS},CONTENT_HOST=${CONTENT_HOST}"
fi

echo "=== Deploying Cloud Run Public Ingress Proxy ==="
echo "Project:       ${PROJECT_ID}"
echo "Region:        ${REGION}"
echo "Service Name:  ${SERVICE_NAME}"
echo "Target URL:    ${TARGET_URL}"
echo "Public Host:   ${PUBLIC_HOST}"
if [[ -n "${CONTENT_HOST}" ]]; then
    echo "Content Host:  ${CONTENT_HOST}"
fi
echo "Trust GFE XFF: ${TRUST_GFE_XFF}"
echo "VPC Network:   ${VPC_NETWORK}"
echo "VPC Subnet:    ${VPC_SUBNET}"
echo "Min Instances: ${MIN_INSTANCES}"

# Deploy Cloud Run service with Direct VPC Egress, IAP disabled, and public invoker (allUsers)
gcloud run deploy "${SERVICE_NAME}" \
    --project="${PROJECT_ID}" \
    --region="${REGION}" \
    --source="${SCRIPT_DIR}" \
    --set-env-vars="${ENV_VARS}" \
    --network="${VPC_NETWORK}" \
    --subnet="${VPC_SUBNET}" \
    --vpc-egress=all-traffic \
    --no-iap \
    --allow-unauthenticated \
    --min-instances="${MIN_INSTANCES}" \
    --port=8080

URL=$(gcloud run services describe "${SERVICE_NAME}" --project="${PROJECT_ID}" --region="${REGION}" --format="value(status.url)")

echo ""
echo "=== Deployment Successful ==="
echo "Cloud Run URL: ${URL}"
echo ""
echo "Next steps:"
step=1
echo "  ${step}. Enable hub.public_ingress on the Hub and set server.hub.public_ingress.url=https://${PUBLIC_HOST}."
step=$((step + 1))
echo "  ${step}. Add your Direct VPC Egress subnet CIDR to server.trusted_proxies on the Hub."
step=$((step + 1))
echo "  ${step}. Map ${PUBLIC_HOST} to ${SERVICE_NAME} (Cloud Run domain mapping or external LB)."
if [[ -n "${CONTENT_HOST}" ]]; then
    step=$((step + 1))
    echo "  ${step}. Map ${CONTENT_HOST} to ${SERVICE_NAME} as well for content-host routing."
fi
echo ""
echo "Testing Cloud Run proxy connection..."
curl -s "${URL}/proxy-healthz" || true
echo ""
