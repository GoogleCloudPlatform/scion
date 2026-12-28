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

# Unit tests for desktop-publish-lib.sh and the desktop-publish.sh argument
# gates. Pure shell and python3; no docker, network or GCP project needed.
#
# Usage: bash image-build/scripts/test-desktop-publish-lib.sh

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
# shellcheck disable=SC1091
. "${SCRIPT_DIR}/desktop-publish-lib.sh"

TMP="$(mktemp -d "${TMPDIR:-/tmp}/test-desktop-publish.XXXXXX")"
trap 'rm -rf -- "${TMP:?}"' EXIT
PASSES=0
FAILS=0
pass() { PASSES=$((PASSES + 1)); echo "ok   - $1"; }
fail() { FAILS=$((FAILS + 1)); echo "FAIL - $1" >&2; }
# ok <name> <cmd...>: must succeed. bad <name> <cmd...>: must fail non-zero.
ok() { local n="$1"; shift; if "$@" >/dev/null 2>&1; then pass "$n"; else fail "$n (expected success)"; fi; }
bad() { local n="$1"; shift; if "$@" >/dev/null 2>&1; then fail "$n (expected failure)"; else pass "$n"; fi; }
eq() { if [[ "$2" == "$3" ]]; then pass "$1"; else fail "$1: want '$3' got '$2'"; fi; }

D1="sha256:$(printf 'a%.0s' $(seq 64))"
D2="sha256:$(printf 'b%.0s' $(seq 64))"
D3="sha256:$(printf 'c%.0s' $(seq 64))"

# --- digest / tag / registry gates
ok  "valid digest accepted" dp_check_digest "$D1"
bad "short digest rejected" dp_check_digest "sha256:abc"
bad "uppercase digest rejected" dp_check_digest "sha256:$(printf 'A%.0s' $(seq 64))"
bad "empty registry refused" dp_require_registry ""
bad "placeholder registry refused" dp_require_registry "REQUIRED/x/y"
bad "registry without repo refused" dp_require_registry "host.example/project"
ok  "well-formed registry accepted" dp_require_registry "host.example/project/repo"
bad "image name with tag refused" dp_require_image_name "desktop-linux:latest"
ok  "plain image name accepted" dp_require_image_name "desktop-linux"
bad "floating :latest refused" dp_check_tag latest
bad "floating main refused" dp_check_tag main
bad "empty tag refused" dp_check_tag ""
bad "tag without commit refused" dp_check_tag "build-1234"
ok  "unique sha tag accepted" dp_check_tag "sha-0123456789ab-8f1e-22"
eq  "derived tag" "$(dp_derive_tag 0123456789abcdef0123456789abcdef01234567 b1-2)" "sha-0123456789ab-b1-2"
bad "derive refuses short commit" dp_derive_tag abc b1
bad "derive refuses missing build id" dp_derive_tag 0123456789abcdef ""

# --- pinned staging image
ok  "digest-pinned image accepted" dp_require_pinned_image "registry:2@$D1"
bad "tag-only image refused" dp_require_pinned_image "registry:2"
bad "floating latest image refused" dp_require_pinned_image "registry:latest"
bad "empty image refused" dp_require_pinned_image ""
msg="$(DESKTOP_LOCALREG_IMAGE=registry:2 DESKTOP_WORK="$TMP/stagework" bash "${SCRIPT_DIR}/desktop-publish.sh" stage 2>&1 || true)"
case "$msg" in *"must be digest-pinned"*) pass "stage refuses unpinned DESKTOP_LOCALREG_IMAGE" ;; *) fail "stage refuses unpinned DESKTOP_LOCALREG_IMAGE: $msg" ;; esac

# --- base index: exactly one linux/amd64 digest, tied to the pin
mk_index() { # file entries-json
  printf '{"schemaVersion":2,"manifests":%s}' "$2" > "$1"
}
amd="{\"digest\":\"$D1\",\"platform\":{\"os\":\"linux\",\"architecture\":\"amd64\"}}"
arm="{\"digest\":\"$D2\",\"platform\":{\"os\":\"linux\",\"architecture\":\"arm64\"}}"
mk_index "$TMP/one.json" "[$amd,$arm]"
eq "single amd64 resolved" "$(dp_base_amd64_digest "$TMP/one.json")" "$D1"
mk_index "$TMP/none.json" "[$arm]"
bad "missing amd64 fails closed" dp_base_amd64_digest "$TMP/none.json"
mk_index "$TMP/two.json" "[$amd,{\"digest\":\"$D3\",\"platform\":{\"os\":\"linux\",\"architecture\":\"amd64\"}}]"
bad "ambiguous amd64 fails closed" dp_base_amd64_digest "$TMP/two.json"
mk_index "$TMP/badd.json" "[{\"digest\":\"sha256:zz\",\"platform\":{\"os\":\"linux\",\"architecture\":\"amd64\"}}]"
bad "malformed amd64 digest fails closed" dp_base_amd64_digest "$TMP/badd.json"
: > "$TMP/empty.json"
bad "empty (unresolved) base index fails closed" dp_base_amd64_digest "$TMP/empty.json"
echo 'not json' > "$TMP/junk.json"
bad "non-JSON base index fails closed" dp_base_amd64_digest "$TMP/junk.json"
bad "missing base index fails closed" dp_base_amd64_digest "$TMP/absent.json"
pin="sha256:$(sha256sum "$TMP/one.json" | awk '{print $1}')"
eq "index bytes equal to pin accepted" "$(dp_base_amd64_digest "$TMP/one.json" "$pin")" "$D1"
bad "index bytes differing from pin rejected" dp_base_amd64_digest "$TMP/one.json" "$D3"

# --- Dockerfile pin
printf 'FROM debian:trixie-slim@%s\n' "$D1" > "$TMP/Dockerfile"
eq "dockerfile pin read" "$(dp_dockerfile_base_pin "$TMP/Dockerfile")" "$D1"
printf 'FROM debian:trixie-slim\n' > "$TMP/Dockerfile.unpinned"
bad "unpinned base refused" dp_dockerfile_base_pin "$TMP/Dockerfile.unpinned"
ok  "repository desktop Dockerfile is digest pinned" dp_dockerfile_base_pin "${SCRIPT_DIR}/../desktop-linux/Dockerfile"

# --- OCI digests and image ID tie
printf '{"manifests":[{"digest":"%s"}]}' "$D1" > "$TMP/oci-index.json"
eq "oci manifest digest" "$(dp_oci_manifest_digest "$TMP/oci-index.json")" "$D1"
printf '{"manifests":[{"digest":"%s"},{"digest":"%s"}]}' "$D1" "$D2" > "$TMP/oci-two.json"
bad "oci index with two manifests refused" dp_oci_manifest_digest "$TMP/oci-two.json"
printf '{"config":{"digest":"%s"}}' "$D2" > "$TMP/manifest.json"
eq "manifest config digest" "$(dp_manifest_config_digest "$TMP/manifest.json")" "$D2"
echo '{}' > "$TMP/noconfig.json"
bad "manifest without config refused" dp_manifest_config_digest "$TMP/noconfig.json"
eq "image ID equal to config digest (classic store)" "$(dp_match_image_id "$D2" "$D2" "$D1")" "config digest"
eq "image ID equal to manifest digest (containerd store)" "$(dp_match_image_id "$D1" "$D2" "$D1")" "manifest digest"
bad "unrelated image ID rejected" dp_match_image_id "$D3" "$D2" "$D1"
bad "malformed image ID rejected" dp_match_image_id "abc" "$D2" "$D1"

# --- remote verification: manifest bytes and config both equal the validated ones
cp "$TMP/manifest.json" "$TMP/remote-same.json"
mdig="$(dp_file_digest "$TMP/manifest.json")"
printf '{"manifests":[{"digest":"%s"}]}' "$mdig" > "$TMP/oci-real.json"
ok  "remote identical to validated bytes accepted" dp_verify_remote "$TMP/oci-real.json" "$TMP/manifest.json" "$TMP/remote-same.json"
printf '{"config":{"digest":"%s"}}' "$D3" > "$TMP/remote-otherconfig.json"
bad "remote with different config refused" dp_verify_remote "$TMP/oci-real.json" "$TMP/manifest.json" "$TMP/remote-otherconfig.json"
printf '{"config":{"digest":"%s"},"extra":1}' "$D2" > "$TMP/remote-rewritten.json"
bad "remote with same config but rewritten manifest refused" dp_verify_remote "$TMP/oci-real.json" "$TMP/manifest.json" "$TMP/remote-rewritten.json"
bad "digests_equal mismatch refused" dp_digests_equal "x" "$D1" "$D2"
ok  "digests_equal match accepted" dp_digests_equal "x" "$D1" "$D1"

# --- desktop-publish.sh gates (no docker reached)
PUB="${SCRIPT_DIR}/desktop-publish.sh"
export DESKTOP_WORK="$TMP/work"
C=0123456789abcdef0123456789abcdef01234567
bad "preflight refuses missing _REGISTRY" bash "$PUB" preflight "" desktop-linux "$C" "" b1
bad "preflight refuses :latest build tag" bash "$PUB" preflight host.example/p/r desktop-linux "$C" latest b1
bad "preflight refuses short commit" bash "$PUB" preflight host.example/p/r desktop-linux abc "" b1
bad "coldpull refuses tag instead of digest" bash "$PUB" coldpull host.example/p/r desktop-linux latest b1
bad "coldpull refuses missing registry" bash "$PUB" coldpull "" desktop-linux "$D1" b1
bad "unknown subcommand refused" bash "$PUB" nonsense
if command -v docker >/dev/null 2>&1; then
  ok "preflight writes unique tag state" bash "$PUB" preflight host.example/p/r desktop-linux "$C" "" b1
  eq "state tag" "$(grep ^TAG= "$TMP/work/state.env" | cut -d= -f2)" "sha-0123456789ab-b1"
else
  echo "skip - preflight success path needs docker on PATH"
fi

echo
echo "passes=$PASSES fails=$FAILS"
[[ $FAILS -eq 0 ]]
