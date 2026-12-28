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

# Pure helper functions for the desktop-linux dogfood publication pipeline.
# Sourced by desktop-publish.sh and exercised by test-desktop-publish-lib.sh.
# No network, docker or registry access happens here. Every check fails closed:
# a missing, ambiguous or malformed input returns non-zero.

dp_die() { echo "desktop-publish: $*" >&2; return 1; }

# dp_check_digest <digest>: strict sha256:<64 hex>.
dp_check_digest() {
  [[ "${1:-}" =~ ^sha256:[0-9a-f]{64}$ ]] || dp_die "not a sha256 digest: '${1:-}'"
}

# dp_require_pinned_image <ref>: image reference must carry an @sha256 digest.
dp_require_pinned_image() {
  [[ "${1:-}" =~ ^[a-z0-9][a-zA-Z0-9._/:-]*@sha256:[0-9a-f]{64}$ ]] || dp_die "image must be digest-pinned (name@sha256:<hex>): '${1:-}'"
}

# dp_require_registry <registry>: <host>/<project>/<repo>, no placeholder left.
dp_require_registry() {
  local r="${1:-}"
  [[ -n "$r" ]] || { dp_die "_REGISTRY is required (host/project/repo)"; return 1; }
  [[ "$r" != *REQUIRED* && "$r" != *PLACEHOLDER* && "$r" != *'$'* ]] || { dp_die "_REGISTRY still holds a placeholder: $r"; return 1; }
  [[ "$r" =~ ^[a-z0-9.-]+(:[0-9]+)?/[a-z0-9._-]+/[a-z0-9._/-]+$ && "$r" != */ ]] || dp_die "_REGISTRY must look like host/project/repo: $r"
}

# dp_require_image_name <name>: repository name, no tag or digest.
dp_require_image_name() {
  [[ "${1:-}" =~ ^[a-z0-9]+([._/-][a-z0-9]+)*$ ]] || dp_die "_IMAGE_NAME is required and must not contain a tag or digest: '${1:-}'"
}

# dp_check_tag <tag>: only unique per-build immutable tags sha-<commit>-<build>.
dp_check_tag() {
  local t="${1:-}"
  [[ -n "$t" ]] || { dp_die "empty tag"; return 1; }
  case "$t" in
    latest|main|master|stable|dev|nightly|release) dp_die "refusing floating tag '$t'"; return 1 ;;
  esac
  [[ "$t" =~ ^sha-[0-9a-f]{7,40}-[A-Za-z0-9][A-Za-z0-9-]*$ ]] || dp_die "tag must be sha-<commit>-<build id>: '$t'"
}

# dp_derive_tag <commit_sha> <build_id>: the default unique tag.
dp_derive_tag() {
  local c="${1:-}" b="${2:-}"
  [[ "$c" =~ ^[0-9a-f]{12,40}$ ]] || { dp_die "_COMMIT_SHA must be a 12-40 char hex commit: '$c'"; return 1; }
  [[ -n "$b" ]] || { dp_die "build id is required"; return 1; }
  echo "sha-${c:0:12}-$b"
}

# dp_dockerfile_base_pin <Dockerfile>: prints the pinned base index digest.
dp_dockerfile_base_pin() {
  local ref pin
  ref="$(awk 'toupper($1)=="FROM"{print $2; exit}' "$1")"
  pin="${ref##*@}"
  [[ "$ref" == *@* ]] || { dp_die "base image is not digest-pinned: $ref"; return 1; }
  dp_check_digest "$pin" || return 1
  echo "$pin"
}

# dp_base_amd64_digest <base-index.json> [pinned-index-digest]
# Prints the single linux/amd64 platform digest. Fails if there is none, more
# than one, the digest is malformed, or (when a pin is given) the index bytes do
# not hash to the pinned digest.
dp_base_amd64_digest() {
  local f="$1" pin="${2:-}" got
  [[ -s "$f" ]] || { dp_die "base index missing or empty: $f"; return 1; }
  if [[ -n "$pin" ]]; then
    got="sha256:$(sha256sum "$f" | awk '{print $1}')"
    [[ "$got" == "$pin" ]] || { dp_die "base index digest $got does not match Dockerfile pin $pin"; return 1; }
  fi
  python3 -I -c '
import json, re, sys
try:
    idx = json.load(open(sys.argv[1]))
except Exception as e:
    sys.exit("base index is not JSON: %s" % e)
hits = [m.get("digest", "") for m in idx.get("manifests", [])
        if m.get("platform", {}).get("os") == "linux"
        and m.get("platform", {}).get("architecture") == "amd64"]
if len(hits) != 1:
    sys.exit("want exactly one linux/amd64 base manifest, found %d" % len(hits))
if not re.fullmatch(r"sha256:[0-9a-f]{64}", hits[0]):
    sys.exit("malformed base digest: %r" % hits[0])
print(hits[0])
' "$f"
}

# dp_oci_manifest_digest <oci-index.json>: the one manifest digest.
dp_oci_manifest_digest() {
  python3 -I -c '
import json, re, sys
m = json.load(open(sys.argv[1])).get("manifests", [])
if len(m) != 1:
    sys.exit("OCI index must hold exactly one manifest, found %d" % len(m))
d = m[0].get("digest", "")
if not re.fullmatch(r"sha256:[0-9a-f]{64}", d):
    sys.exit("malformed manifest digest: %r" % d)
print(d)
' "$1"
}

# dp_manifest_config_digest <manifest.json>: the config descriptor digest.
dp_manifest_config_digest() {
  python3 -I -c '
import json, re, sys
d = json.load(open(sys.argv[1])).get("config", {}).get("digest", "")
if not re.fullmatch(r"sha256:[0-9a-f]{64}", d):
    sys.exit("manifest has no valid config digest: %r" % d)
print(d)
' "$1"
}

# dp_file_digest <file>: sha256:<hex> of the raw bytes.
dp_file_digest() { echo "sha256:$(sha256sum "$1" | awk '{print $1}')"; }

# dp_match_image_id <local-id> <config-digest> <manifest-digest>
# Prints "config digest" (classic image store) or "manifest digest"
# (containerd image store); any other ID is rejected.
dp_match_image_id() {
  local id="$1" cfg="$2" man="$3"
  dp_check_digest "$id" || return 1
  dp_check_digest "$cfg" || return 1
  dp_check_digest "$man" || return 1
  if [[ "$id" == "$cfg" ]]; then echo "config digest"
  elif [[ "$id" == "$man" ]]; then echo "manifest digest"
  else dp_die "image ID $id matches neither config digest $cfg nor manifest digest $man"; return 1
  fi
}

# dp_digests_equal <label> <want> <got>
dp_digests_equal() {
  dp_check_digest "$2" && dp_check_digest "$3" || return 1
  [[ "$2" == "$3" ]] || { dp_die "$1 mismatch: want $2 got $3"; return 1; }
}

# dp_verify_remote <oci-index.json> <oci-manifest-blob> <remote-manifest.json>
# The promoted manifest must be byte-identical: same digest, same config digest.
dp_verify_remote() {
  local want_m want_c got_m got_c
  want_m="$(dp_oci_manifest_digest "$1")" || return 1
  want_c="$(dp_manifest_config_digest "$2")" || return 1
  got_m="$(dp_file_digest "$3")"
  got_c="$(dp_manifest_config_digest "$3")" || return 1
  dp_digests_equal "manifest digest" "$want_m" "$got_m" || return 1
  dp_digests_equal "config digest" "$want_c" "$got_c"
}
