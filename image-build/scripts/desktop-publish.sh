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

# Orchestration for the desktop-linux dogfood publication pipeline. Thin
# subcommands called from image-build/cloudbuild-desktop-linux*.yaml; all
# decision logic lives in desktop-publish-lib.sh.
#
#   preflight <registry> <image-name> <commit-sha> <build-tag|""> <build-id>
#   stage                         unpack image.tar, start a worker-local staging registry
#   validate  <build-id>          checks on the staged exact bytes, pre-push
#   write-auth                    scoped registry auth for the digest-preserving push
#   verify-remote                 remote manifest/config digests == validated bytes
#   coldpull  <registry> <image-name> <sha256:digest> <build-id>
#
# State lives under ${DESKTOP_WORK:-/workspace/desktop}. Nothing here pushes: the
# push itself is a separate crane step so the validated OCI bytes are uploaded
# as-is. This pipeline never creates a floating tag and never rebuilds after
# validation.

set -euo pipefail

here="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck disable=SC1091
. "$here/desktop-publish-lib.sh"
work="${DESKTOP_WORK:-/workspace/desktop}"
# registry:2 (Docker Hub library/registry index), resolved and pinned by digest.
LOCALREG_IMAGE="${DESKTOP_LOCALREG_IMAGE:-registry:2@sha256:a3d8aaa63ed8681a604f1dea0aa03f100d5895b6a58ace528858a7b332415373}"
dockerfile="${DESKTOP_DOCKERFILE:-$here/../desktop-linux/Dockerfile}"

cmd_preflight() {
  local registry="${1:-}" name="${2:-}" commit="${3:-}" tag="${4:-}" build="${5:-}"
  dp_require_registry "$registry"
  dp_require_image_name "$name"
  [[ -n "$tag" ]] || tag="$(dp_derive_tag "$commit" "$build")"
  dp_check_tag "$tag"
  [[ "$commit" =~ ^[0-9a-f]{12,40}$ ]] || dp_die "_COMMIT_SHA must be a 12-40 char hex commit"
  for t in docker python3 sha256sum tar; do
    command -v "$t" >/dev/null || dp_die "required tool missing on this worker: $t"
  done
  dp_dockerfile_base_pin "$dockerfile" >/dev/null
  mkdir -p "$work/report" "$work/oci"
  {
    echo "REGISTRY=$registry"
    echo "IMAGE_NAME=$name"
    echo "COMMIT_SHA=$commit"
    echo "TAG=$tag"
    echo "REF=$registry/$name:$tag"
  } > "$work/state.env"
  echo "preflight ok: unique tag $tag (no floating tag)"
}

# Docker 20.10 workers cannot "docker load" an OCI layout tarball, so the exact
# bytes are staged into a throwaway registry on the worker (crane push preserves
# every digest) and pulled back by digest for the guest checks. The staging
# registry is local to this worker and is removed afterwards.
cmd_stage() {
  local tar_file="$work/image.tar" report="$work/report" mdig
  dp_require_pinned_image "$LOCALREG_IMAGE"
  mkdir -p "$report" "$work/oci"
  tar -C "$work/oci" -xf "$tar_file"
  cp "$work/oci/index.json" "$report/oci-index.json"
  mdig="$(dp_oci_manifest_digest "$report/oci-index.json")"
  cp "$work/oci/blobs/sha256/${mdig#sha256:}" "$report/oci-manifest.json"
  # The extracted manifest must hash to the digest the index names.
  dp_digests_equal "OCI manifest blob" "$mdig" "$(dp_file_digest "$report/oci-manifest.json")"
  {
    echo "MANIFEST_DIGEST=$mdig"
    echo "CONFIG_DIGEST=$(dp_manifest_config_digest "$report/oci-manifest.json")"
  } > "$work/digests.env"
  docker rm -f desktop-localreg >/dev/null 2>&1 || true
  docker run -d --name desktop-localreg --network=cloudbuild -p 127.0.0.1:5000:5000 "$LOCALREG_IMAGE" >/dev/null
}

cmd_validate() {
  local build="${1:?build id}" report="$work/report"
  local pin base_ref ref mdig cdig id how platform
  # The staging registry never outlives a failed validation.
  trap 'docker rm -f desktop-localreg >/dev/null 2>&1 || true' EXIT
  # shellcheck disable=SC1091
  . "$work/digests.env"
  mdig="$MANIFEST_DIGEST"; cdig="$CONFIG_DIGEST"
  # The staged copy must be byte-identical to the built OCI artifact.
  dp_verify_remote "$report/oci-index.json" "$report/oci-manifest.json" "$report/staged-manifest.json"
  ref="127.0.0.1:5000/desktop-linux@$mdig"
  docker pull "$ref"
  docker tag "$ref" scion-desktop-candidate:test
  id="$(docker image inspect --format '{{.Id}}' scion-desktop-candidate:test)"
  how="$(dp_match_image_id "$id" "$cdig" "$mdig")"

  pin="$(dp_dockerfile_base_pin "$dockerfile")"
  base_ref="$(awk 'toupper($1)=="FROM"{print $2; exit}' "$dockerfile")"
  docker buildx imagetools inspect "$base_ref" --raw > "$report/base-index.json"
  platform="$(dp_base_amd64_digest "$report/base-index.json" "$pin")"
  docker run --rm --network=none --entrypoint dpkg-query scion-desktop-candidate:test \
    -W -f='${Package}=${Version}\n' > "$report/packages.txt"

  {
    echo "## Desktop guest image validation (pre-push, exact OCI bytes)"
    echo "- Git revision: $COMMIT_SHA_REPORT"
    echo "- Target architecture: linux/amd64 (linux/arm64 runtime UNVERIFIED, not built here)"
    echo "- Base index pin: $pin"
    echo "- Base linux/amd64 platform manifest: $platform"
    echo "- OCI manifest digest: $mdig"
    echo "- OCI config digest: $cdig"
    echo "- Local image ID $id equals the OCI $how"
    echo "- Packages: $(wc -l < "$report/packages.txt")"
  } > "$report/validation-report.md"
  "$here/desktop-guest-suite.sh" scion-desktop-candidate:test "$report" "validate-$build"
  cat "$report/capture-proofs.md" >> "$report/validation-report.md"
  cat "$report/validation-report.md"
  docker rm -f desktop-localreg >/dev/null 2>&1 || true
}

cmd_write_auth() {
  # Static auth for the crane step, which has no gcloud credential helper. The
  # token is the builder's own short-lived token; it is deleted after the push.
  local host
  # shellcheck disable=SC1091
  . "$work/state.env"
  # shellcheck disable=SC2153 # REGISTRY comes from state.env
  host="${REGISTRY%%/*}"
  mkdir -p "$work/docker-config"
  umask 077
  python3 -I - "$host" "$work/docker-config/config.json" <<'PY'
import base64, json, subprocess, sys
tok = subprocess.check_output(["gcloud", "auth", "print-access-token"], text=True).strip()
auth = base64.b64encode(("oauth2accesstoken:" + tok).encode()).decode()
json.dump({"auths": {sys.argv[1]: {"auth": auth}}}, open(sys.argv[2], "w"))
PY
}

cmd_verify_remote() {
  local report="$work/report"
  # shellcheck disable=SC1091
  . "$work/state.env"
  rm -rf "$work/docker-config"
  # remote-manifest.json is the raw manifest fetched by tag in the push step.
  dp_verify_remote "$report/oci-index.json" "$report/oci-manifest.json" "$report/remote-manifest.json"
  # shellcheck disable=SC1091
  . "$work/digests.env"
  echo "$REGISTRY/$IMAGE_NAME@$MANIFEST_DIGEST" > "$work/published-digest-ref.txt"
  echo "promoted $REGISTRY/$IMAGE_NAME@$MANIFEST_DIGEST (tag $TAG); remote manifest and config digests equal the validated OCI bytes"
  echo "NOT QUALIFIED until the cold-pull build passes for this digest"
}

cmd_coldpull() {
  local registry="${1:-}" name="${2:-}" digest="${3:-}" build="${4:?build id}"
  local ref report="$work/report" mdig cdig id how
  dp_require_registry "$registry"
  dp_require_image_name "$name"
  dp_check_digest "$digest"
  mkdir -p "$report"
  ref="$registry/$name@$digest"
  # Clean worker: the target must not be in any local cache before the pull.
  if docker image inspect "$ref" >/dev/null 2>&1; then
    dp_die "image already present locally before the cold pull: $ref"; return 1
  fi
  docker buildx imagetools inspect "$ref" --raw > "$report/cold-manifest.json"
  mdig="$(dp_file_digest "$report/cold-manifest.json")"
  dp_digests_equal "registry manifest digest" "$digest" "$mdig"
  cdig="$(dp_manifest_config_digest "$report/cold-manifest.json")"
  docker pull "$ref"
  id="$(docker image inspect --format '{{.Id}}' "$ref")"
  how="$(dp_match_image_id "$id" "$cdig" "$digest")"
  {
    echo "## Cold-pull verification"
    echo "- Pulled by immutable digest: $ref"
    echo "- Manifest digest: $digest"
    echo "- Config digest: $cdig"
    echo "- Local image ID $id equals the $how"
  } | tee "$report/coldpull-report.md"
  "$here/desktop-guest-suite.sh" "$ref" "$report" "coldpull-$build"
  tee -a "$report/coldpull-report.md" < "$report/capture-proofs.md"
  echo "cold pull PASS for $ref: this digest may be treated as qualified. A failure leaves the prior pin untouched."
}

sub="${1:-}"; shift || true
case "$sub" in
  preflight) cmd_preflight "$@" ;;
  stage) cmd_stage ;;
  validate) COMMIT_SHA_REPORT="$(grep ^COMMIT_SHA= "$work/state.env" | cut -d= -f2)" cmd_validate "$@" ;;
  write-auth) cmd_write_auth ;;
  verify-remote) cmd_verify_remote ;;
  coldpull) cmd_coldpull "$@" ;;
  *) echo "usage: desktop-publish.sh preflight|stage|validate|write-auth|verify-remote|coldpull ..." >&2; exit 2 ;;
esac
