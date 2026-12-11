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

# Retag existing same-commit preview/rc container images in ghcr.io/homebrew-scion
# for a stable (vX.Y.Z) or release-candidate (vX.Y.Z-rc.N) release.
#
# Usage:
#   retag-homebrew-images.sh [OPTIONS] TAG
#
#   TAG                    Stable or rc release tag (vX.Y.Z or vX.Y.Z-rc.N).
#   --registry REGISTRY    Registry prefix (default: ghcr.io/homebrew-scion).
#   --repo-root DIR        Repository root on TAG (default: git top-level or $PWD).
#   --remote NAME          Also query NAME via `git ls-remote --tags` so shallow
#                          single-tag checkouts find sibling tags without
#                          modifying local refs.
#   --github-output FILE   Write `retagged=true|false` and `source_tag=<tag>`.
#   --step-summary FILE    Append a summary line when retagging succeeds.
#   --dry-run              Inspect source images and print planned commands only.
#   -h, --help             Show this help message.
#
# Environment:
#   RETAG_RETRY_DELAY_SECONDS  Delay in seconds between transient retries
#                              (default: 2; set to 0 in tests).
#
# Exit codes:
#   0  All catalog images verified at a same-commit preview/rc tag and retagged
#      (or verified in --dry-run mode).
#   3  No complete same-commit preview/rc image set exists on the registry; the
#      caller should fall back to a full multi-arch build.
#   1  Hard error (auth/permission/tool error, persistent 5xx/network error,
#      unreachable explicit --remote, registry write failure, digest mismatch,
#      invalid checkout, or empty catalog).
#   2  Usage or argument error.
#
# Tests: scripts/release/test-retag-homebrew-images.sh

set -euo pipefail

REGISTRY="ghcr.io/homebrew-scion"
REPO_ROOT_ARG=""
REMOTE=""
GITHUB_OUTPUT_FILE=""
STEP_SUMMARY_FILE=""
DRY_RUN="false"

RETRY_ATTEMPTS=3
RETRY_DELAY="${RETAG_RETRY_DELAY_SECONDS:-2}"

STABLE_RE='^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)$'
RC_RE='^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)-rc\.(0|[1-9][0-9]*)$'
PRERELEASE_RE='^v(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)\.(0|[1-9][0-9]*)-(preview|rc)\.(0|[1-9][0-9]*)$'
DIGEST_RE='^sha256:[0-9a-f]{64}$'
# Same OCI reference grammar as image-build/scripts/build-release-images.sh:
# host[:port]/<lowercase-path-segments>.
REGISTRY_RE='^[A-Za-z0-9]([A-Za-z0-9.-]*[A-Za-z0-9])?(:[0-9]+)?(/[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*)+$'
IMAGE_NAME_RE='^[a-z0-9]+((\.|_|__|-+)[a-z0-9]+)*$'

# Error-first precedence markers (matching image-build/scripts/build-images.sh):
# any auth, permission, tool, rate-limit, 5xx, TLS, or network failure is a
# lookup error even if the message also contains "not found".
INSPECT_ERROR_MARKERS='executable file not found|command not found|credential|unauthori[sz]ed|denied|forbidden|permission|Mirrors also failed|timeout|timed out|deadline exceeded|toomanyrequests|too many requests|rate limit|401 |403 |429 |status:? 40[13]|status:? 429|status:? 5[0-9][0-9]|HTTP 40[13]|HTTP 429|HTTP 5[0-9][0-9]|Internal Server Error|Service Unavailable|Bad Gateway|Gateway Timeout|connection (refused|reset)|network is unreachable|no such host|dial tcp|tls handshake|x509|certificate|unexpected EOF|crashed|Traceback|Cannot connect to (the )?Docker|Is the docker daemon running'
TRANSIENT_ERROR_MARKERS='timeout|timed out|deadline exceeded|toomanyrequests|too many requests|rate limit|429 |status:? 429|HTTP 429|status:? 5[0-9][0-9]|HTTP 5[0-9][0-9]|Internal Server Error|Service Unavailable|Bad Gateway|Gateway Timeout|connection (refused|reset)|network is unreachable|no such host|dial tcp|tls handshake|unexpected EOF'

usage() {
  cat >&2 <<'EOF'
Usage:
  retag-homebrew-images.sh [OPTIONS] TAG

  TAG                    Stable or rc release tag (vX.Y.Z or vX.Y.Z-rc.N).
  --registry REGISTRY    Registry prefix (default: ghcr.io/homebrew-scion).
  --repo-root DIR        Repository root on TAG (default: git top-level or $PWD).
  --remote NAME          Also query NAME via `git ls-remote --tags` so shallow
                         single-tag checkouts find sibling tags without
                         modifying local refs.
  --github-output FILE   Write `retagged=true|false` and `source_tag=<tag>`.
  --step-summary FILE    Append a summary line when retagging succeeds.
  --dry-run              Inspect source images and print planned commands only.
  -h, --help             Show this help message.
EOF
  exit 2
}

die() {
  echo "retag-homebrew-images: error: $*" >&2
  exit 1
}

write_outputs() {
  local retagged="$1" source_tag="$2"
  if [ -n "$GITHUB_OUTPUT_FILE" ]; then
    {
      echo "retagged=${retagged}"
      echo "source_tag=${source_tag}"
    } >> "$GITHUB_OUTPUT_FILE"
  fi
}

sleep_retry() {
  if [ "$RETRY_DELAY" -gt 0 ]; then
    sleep "$RETRY_DELAY"
  fi
}

# mask_ref <output> <ref>: replace literal image path and tag in <output> so
# words inside a custom registry path cannot trigger error markers.
mask_ref() {
  local out="$1" ref="${2:-}" image tag=""
  if [ -z "$ref" ]; then
    printf '%s\n' "$out"
    return 0
  fi
  image="$ref"
  if [[ "${ref##*/}" == *:* ]]; then
    image="${ref%:*}"
    tag="${ref##*:}"
  fi
  printf '%s\n' "$out" | awk -v b="$image" -v t="$tag" '
    function rep(str, from, to,   res, i) {
      if (from == "") return str
      res = ""
      while ((i = index(str, from)) > 0) {
        res = res substr(str, 1, i - 1) to
        str = substr(str, i + length(from))
      }
      return res str
    }
    {
      l = rep($0, b, "<image>")
      if (t != "") {
        l = rep(l, ":" t, ":<tag>")
      }
      print l
    }'
}

args=()
while [ $# -gt 0 ]; do
  case "$1" in
    --registry)
      [ $# -ge 2 ] || usage
      REGISTRY="$2"
      shift 2
      ;;
    --repo-root)
      [ $# -ge 2 ] || usage
      REPO_ROOT_ARG="$2"
      shift 2
      ;;
    --remote)
      [ $# -ge 2 ] || usage
      REMOTE="$2"
      shift 2
      ;;
    --github-output)
      [ $# -ge 2 ] || usage
      GITHUB_OUTPUT_FILE="$2"
      shift 2
      ;;
    --step-summary)
      [ $# -ge 2 ] || usage
      STEP_SUMMARY_FILE="$2"
      shift 2
      ;;
    --dry-run)
      DRY_RUN="true"
      shift
      ;;
    -h|--help)
      usage
      ;;
    --)
      shift
      args+=("$@")
      break
      ;;
    -*)
      echo "retag-homebrew-images: unknown option: $1" >&2
      usage
      ;;
    *)
      args+=("$1")
      shift
      ;;
  esac
done

[ "${#args[@]}" -eq 1 ] || usage
TAG="${args[0]}"

if [[ ! "$TAG" =~ $STABLE_RE && ! "$TAG" =~ $RC_RE ]]; then
  echo "retag-homebrew-images: TAG must be a stable (vX.Y.Z) or rc (vX.Y.Z-rc.N) tag, got '${TAG}'" >&2
  exit 2
fi

if [[ ! "$RETRY_DELAY" =~ ^[0-9]+$ ]]; then
  echo "retag-homebrew-images: RETAG_RETRY_DELAY_SECONDS must be a non-negative integer, got '${RETRY_DELAY}'" >&2
  exit 2
fi

REGISTRY="${REGISTRY%/}"
if [ -z "$REGISTRY" ] || [[ ! "$REGISTRY" =~ $REGISTRY_RE ]]; then
  echo "retag-homebrew-images: invalid --registry value (want <host>[:<port>]/<lowercase-path>): '${REGISTRY}'" >&2
  exit 2
fi

if [ -n "$REPO_ROOT_ARG" ]; then
  REPO_ROOT="$REPO_ROOT_ARG"
else
  REPO_ROOT="$(git rev-parse --show-toplevel 2>/dev/null || pwd)"
fi
[ -d "$REPO_ROOT" ] || die "repository root does not exist: ${REPO_ROOT}"
git -C "$REPO_ROOT" rev-parse --is-inside-work-tree >/dev/null 2>&1 \
  || die "not inside a git repository: ${REPO_ROOT}"

HEAD_COMMIT="$(git -C "$REPO_ROOT" rev-parse HEAD 2>/dev/null)" \
  || die "could not resolve HEAD commit in ${REPO_ROOT}"
TAG_COMMIT="$(git -C "$REPO_ROOT" rev-parse --verify --quiet "refs/tags/${TAG}^{commit}" 2>/dev/null || true)"
if [ -z "$TAG_COMMIT" ]; then
  die "tag '${TAG}' does not exist in ${REPO_ROOT}"
fi
if [ "$TAG_COMMIT" != "$HEAD_COMMIT" ]; then
  die "checkout HEAD (${HEAD_COMMIT}) does not match tag '${TAG}' (${TAG_COMMIT})"
fi

SHORT_SHA="$(git -C "$REPO_ROOT" rev-parse --short HEAD 2>/dev/null || true)"
if [ -z "$SHORT_SHA" ] || [[ ! "$SHORT_SHA" =~ ^[0-9a-f]+$ ]]; then
  die "could not determine short commit SHA for HEAD"
fi

# Load the release's own image catalog (resolve_targets all).
TARGETS_LIB="${REPO_ROOT}/image-build/scripts/lib/targets.sh"
[ -f "$TARGETS_LIB" ] || die "image target library not found: ${TARGETS_LIB}"
export REPO_ROOT
# shellcheck source=../../image-build/scripts/lib/targets.sh
source "$TARGETS_LIB"

catalog="$(resolve_targets all)" || die "resolve_targets all failed"
IMAGES=()
while IFS= read -r img; do
  if [ -n "$img" ]; then
    if [[ ! "$img" =~ $IMAGE_NAME_RE ]]; then
      die "unexpected image name '${img}' from resolve_targets all"
    fi
    IMAGES+=("$img")
  fi
done <<< "$catalog"
if [ "${#IMAGES[@]}" -eq 0 ]; then
  die "the image catalog lists no images for --target all"
fi

TMP_WORK="$(mktemp -d "${TMPDIR:-/tmp}/retag-homebrew-images.XXXXXX")"
trap 'rm -rf "$TMP_WORK"' EXIT

# Target base version vX.Y.Z (strip -rc.N when TAG is an rc tag).
TARGET_BASE="${TAG%%-*}"

# candidate_sort_key <tag>:
# Prints "MATCH_BASE X Y Z RANK N TAG" for valid preview/rc tags other than TAG.
# Higher values sort first:
#   1. Same vX.Y.Z base as TAG (1 > 0)
#   2. Higher X, Y, Z numerically
#   3. rc (1) > preview (0)
#   4. Higher prerelease number N numerically
candidate_sort_key() {
  local t="$1"
  [ "$t" != "$TAG" ] || return 0
  if [[ "$t" =~ $PRERELEASE_RE ]]; then
    local x="${BASH_REMATCH[1]}"
    local y="${BASH_REMATCH[2]}"
    local z="${BASH_REMATCH[3]}"
    local kind="${BASH_REMATCH[4]}"
    local num="${BASH_REMATCH[5]}"
    local base="v${x}.${y}.${z}"
    local match_base=0
    [ "$base" = "$TARGET_BASE" ] && match_base=1
    local rank=0
    [ "$kind" = "rc" ] && rank=1
    printf '%s %s %s %s %s %s %s\n' "$match_base" "$x" "$y" "$z" "$rank" "$num" "$t"
  fi
}

# Fetch same-commit tags from explicit --remote (with retries) in the main
# shell so a persistent remote failure fails fast (exit 1) instead of silently
# dropping remote tags and triggering a multi-hour fallback rebuild.
REMOTE_TAGS=""
if [ -n "$REMOTE" ]; then
  ls_errf="${TMP_WORK}/ls-remote.err"
  ls_out=""
  ls_ok="false"
  attempt=1
  while [ "$attempt" -le "$RETRY_ATTEMPTS" ]; do
    : > "$ls_errf"
    if ls_out="$(git -C "$REPO_ROOT" ls-remote --tags -- "$REMOTE" 'refs/tags/v*' 2>"$ls_errf")"; then
      ls_ok="true"
      break
    fi
    ls_err_line="$(head -n 1 "$ls_errf" | tr -d '\r')"
    if [ "$attempt" -lt "$RETRY_ATTEMPTS" ]; then
      echo "retag-homebrew-images: git ls-remote --tags -- '${REMOTE}' failed (attempt ${attempt}/${RETRY_ATTEMPTS}): ${ls_err_line:-unknown error}; retrying..." >&2
      sleep_retry
    fi
    attempt=$((attempt + 1))
  done
  if [ "$ls_ok" != "true" ]; then
    ls_err_line="$(head -n 1 "$ls_errf" | tr -d '\r')"
    die "git ls-remote --tags -- '${REMOTE}' failed after ${RETRY_ATTEMPTS} attempts: ${ls_err_line:-unknown error}"
  fi
  if [ -n "$ls_out" ]; then
    REMOTE_TAGS="$(printf '%s\n' "$ls_out" | awk -v target="$HEAD_COMMIT" '
      {
        sha = $1
        ref = $2
        sub(/^refs\/tags\//, "", ref)
        if (ref ~ /\^\{\}$/) {
          sub(/\^\{\}$/, "", ref)
          peeled[ref] = sha
        } else {
          direct[ref] = sha
        }
      }
      END {
        for (ref in direct) {
          commit = (ref in peeled) ? peeled[ref] : direct[ref]
          if (commit == target) {
            print ref
          }
        }
      }
    ')"
  fi
fi

LOCAL_TAGS="$(git -C "$REPO_ROOT" tag --points-at "$HEAD_COMMIT" --list 'v*' 2>/dev/null || true)"

CANDIDATES=()
while IFS= read -r c; do
  [ -n "$c" ] && CANDIDATES+=("$c")
done < <(
  {
    [ -n "$LOCAL_TAGS" ] && printf '%s\n' "$LOCAL_TAGS"
    [ -n "$REMOTE_TAGS" ] && printf '%s\n' "$REMOTE_TAGS"
  } \
    | LC_ALL=C sort -u \
    | while IFS= read -r t; do
        [ -n "$t" ] && candidate_sort_key "$t"
      done \
    | LC_ALL=C sort -k1,1nr -k2,2nr -k3,3nr -k4,4nr -k5,5nr -k6,6nr \
    | awk '{ print $7 }'
)

if [ "${#CANDIDATES[@]}" -eq 0 ]; then
  echo "retag-homebrew-images: no same-commit preview or rc tags found for ${TAG} (${HEAD_COMMIT})"
  write_outputs "false" ""
  exit 3
fi

# Verify docker and the buildx plugin are usable before probing the registry.
command -v docker >/dev/null 2>&1 || die "docker is not installed"
docker buildx version >/dev/null 2>&1 \
  || die "docker buildx is not available (docker buildx version failed)"

# inspect_digest <ref>:
#   Returns 0 and sets INSPECT_DIGEST to sha256:<64 hex> when found.
#   Returns 1 and sets INSPECT_ERR when the registry explicitly reports not found.
#   Returns 2 and sets INSPECT_ERR on auth/permission/tool/malformed/persistent
#   5xx or network errors (after retrying transient errors).
INSPECT_DIGEST=""
INSPECT_ERR=""
inspect_digest() {
  local ref="$1" out="" errf="${TMP_WORK}/inspect.err" rc=0 first_line=""
  local raw_err="" masked_err="" attempt=1
  INSPECT_DIGEST=""
  INSPECT_ERR=""

  while [ "$attempt" -le "$RETRY_ATTEMPTS" ]; do
    : > "$errf"
    rc=0
    out="$(docker buildx imagetools inspect --format '{{.Manifest.Digest}}' "$ref" 2>"$errf")" || rc=$?
    if [ "$rc" -eq 0 ]; then
      first_line="${out%%$'\n'*}"
      first_line="${first_line%$'\r'}"
      if [[ ! "$first_line" =~ $DIGEST_RE ]]; then
        INSPECT_ERR="unexpected digest output '${first_line}'"
        return 2
      fi
      INSPECT_DIGEST="$first_line"
      return 0
    fi

    raw_err="$(cat "$errf")"
    INSPECT_ERR="$(head -n 1 "$errf" | tr -d '\r')"
    masked_err="$(mask_ref "$raw_err" "$ref")"

    # Error-first precedence: auth, tool, rate-limit, 5xx, TLS, or network
    # failures are never classified as "not found".
    if grep -qiE "$INSPECT_ERROR_MARKERS" <<<"$masked_err"; then
      if grep -qiE "$TRANSIENT_ERROR_MARKERS" <<<"$masked_err" && [ "$attempt" -lt "$RETRY_ATTEMPTS" ]; then
        echo "retag-homebrew-images: transient inspect error on ${ref} (attempt ${attempt}/${RETRY_ATTEMPTS}): ${INSPECT_ERR:-unknown error}; retrying..." >&2
        sleep_retry
        attempt=$((attempt + 1))
        continue
      fi
      return 2
    fi

    # Explicit registry not-found with no error markers (POSIX ERE, matching
    # image-build/scripts/build-images.sh).
    if grep -qiE 'manifest[ _]unknown|:[[:space:]]*not[ _]found$' <<<"$masked_err"; then
      return 1
    fi

    # Unclassified non-zero failure: retry briefly, then fail closed.
    if [ "$attempt" -lt "$RETRY_ATTEMPTS" ]; then
      echo "retag-homebrew-images: inspect error on ${ref} (attempt ${attempt}/${RETRY_ATTEMPTS}): ${INSPECT_ERR:-unknown error}; retrying..." >&2
      sleep_retry
      attempt=$((attempt + 1))
      continue
    fi
    return 2
  done
  return 2
}

# retag_create <dst_ref> <src_by_digest>:
# Runs `docker buildx imagetools create -t <dst> <src>` with retries on
# transient registry errors. Sets CREATE_ERR on failure.
CREATE_ERR=""
retag_create() {
  local dst="$1" src="$2" errf="${TMP_WORK}/create.err" rc=0
  local raw_err="" masked_err="" attempt=1
  CREATE_ERR=""

  while [ "$attempt" -le "$RETRY_ATTEMPTS" ]; do
    : > "$errf"
    rc=0
    if docker buildx imagetools create -t "$dst" "$src" 2>"$errf"; then
      return 0
    else
      rc=$?
    fi
    raw_err="$(cat "$errf")"
    CREATE_ERR="$(head -n 1 "$errf" | tr -d '\r')"
    masked_err="$(mask_ref "$raw_err" "$dst")"
    if grep -qiE "$TRANSIENT_ERROR_MARKERS" <<<"$masked_err" && [ "$attempt" -lt "$RETRY_ATTEMPTS" ]; then
      echo "retag-homebrew-images: transient imagetools create error for ${dst} (attempt ${attempt}/${RETRY_ATTEMPTS}): ${CREATE_ERR:-exit ${rc}}; retrying..." >&2
      sleep_retry
      attempt=$((attempt + 1))
      continue
    fi
    return 1
  done
  return 1
}

SELECTED_SOURCE_TAG=""
SELECTED_DIGESTS=()

for candidate in "${CANDIDATES[@]}"; do
  echo "retag-homebrew-images: checking candidate source tag ${candidate} (${#IMAGES[@]} images)..."
  candidate_digests=()
  all_present="true"
  for img in "${IMAGES[@]}"; do
    src_ref="${REGISTRY}/${img}:${candidate}"
    inspect_rc=0
    inspect_digest "$src_ref" || inspect_rc=$?
    case "$inspect_rc" in
      0)
        candidate_digests+=("$INSPECT_DIGEST")
        ;;
      1)
        echo "retag-homebrew-images: candidate ${candidate} missing at ${src_ref}: ${INSPECT_ERR:-not found}"
        all_present="false"
        break
        ;;
      *)
        die "inspecting ${src_ref} failed: ${INSPECT_ERR:-unknown error}"
        ;;
    esac
  done
  if [ "$all_present" = "true" ]; then
    SELECTED_SOURCE_TAG="$candidate"
    SELECTED_DIGESTS=("${candidate_digests[@]}")
    break
  fi
done

if [ -z "$SELECTED_SOURCE_TAG" ]; then
  echo "retag-homebrew-images: no same-commit candidate tag has a complete image set on ${REGISTRY} for ${TAG}"
  write_outputs "false" ""
  exit 3
fi

echo "retag-homebrew-images: selected same-commit source tag ${SELECTED_SOURCE_TAG} for ${TAG} (commit ${SHORT_SHA})"

RETAGGED_REFS=()
i=0
for img in "${IMAGES[@]}"; do
  digest="${SELECTED_DIGESTS[$i]}"
  src_by_digest="${REGISTRY}/${img}@${digest}"
  dst_tag_ref="${REGISTRY}/${img}:${TAG}"

  if [ "$DRY_RUN" = "true" ]; then
    echo "[dry-run] docker buildx imagetools create -t ${dst_tag_ref} ${src_by_digest}"
  else
    if ! retag_create "$dst_tag_ref" "$src_by_digest"; then
      die "docker buildx imagetools create -t ${dst_tag_ref} ${src_by_digest} failed: ${CREATE_ERR:-unknown error} (retagged so far: ${RETAGGED_REFS[*]+${RETAGGED_REFS[*]}})"
    fi
    got=""
    readback_rc=0
    inspect_digest "$dst_tag_ref" || readback_rc=$?
    if [ "$readback_rc" -eq 0 ]; then
      got="$INSPECT_DIGEST"
    fi
    if [ "$got" != "$digest" ]; then
      RETAGGED_REFS+=("$dst_tag_ref")
      die "${dst_tag_ref} resolved to '${got:-<unavailable>}' after retag, expected ${digest} (retagged so far: ${RETAGGED_REFS[*]})"
    fi
    RETAGGED_REFS+=("$dst_tag_ref")
    echo "retag-homebrew-images: retagged ${dst_tag_ref} -> ${digest}"
  fi

  # Ensure the immutable :<short-sha> tag also exists on the registry.
  if [ "$SHORT_SHA" != "$TAG" ]; then
    dst_sha_ref="${REGISTRY}/${img}:${SHORT_SHA}"
    sha_rc=0
    inspect_digest "$dst_sha_ref" || sha_rc=$?
    case "$sha_rc" in
      0)
        if [ "$INSPECT_DIGEST" = "$digest" ]; then
          echo "retag-homebrew-images: ${dst_sha_ref} already exists (${INSPECT_DIGEST})"
        else
          echo "::warning::${dst_sha_ref} already exists with digest ${INSPECT_DIGEST}, which differs from ${SELECTED_SOURCE_TAG} (${digest}); leaving existing short-sha tag unchanged" >&2
        fi
        ;;
      1)
        if [ "$DRY_RUN" = "true" ]; then
          echo "[dry-run] docker buildx imagetools create -t ${dst_sha_ref} ${src_by_digest}"
        else
          if ! retag_create "$dst_sha_ref" "$src_by_digest"; then
            die "docker buildx imagetools create -t ${dst_sha_ref} ${src_by_digest} failed: ${CREATE_ERR:-unknown error} (retagged so far: ${RETAGGED_REFS[*]+${RETAGGED_REFS[*]}})"
          fi
          got_sha=""
          readback_sha_rc=0
          inspect_digest "$dst_sha_ref" || readback_sha_rc=$?
          if [ "$readback_sha_rc" -eq 0 ]; then
            got_sha="$INSPECT_DIGEST"
          fi
          if [ "$got_sha" != "$digest" ]; then
            RETAGGED_REFS+=("$dst_sha_ref")
            die "${dst_sha_ref} resolved to '${got_sha:-<unavailable>}' after retag, expected ${digest} (retagged so far: ${RETAGGED_REFS[*]})"
          fi
          RETAGGED_REFS+=("$dst_sha_ref")
          echo "retag-homebrew-images: retagged missing ${dst_sha_ref} -> ${digest}"
        fi
        ;;
      *)
        die "inspecting ${dst_sha_ref} failed: ${INSPECT_ERR:-unknown error} (retagged so far: ${RETAGGED_REFS[*]+${RETAGGED_REFS[*]}})"
        ;;
    esac
  fi

  i=$((i + 1))
done

if [ "$DRY_RUN" = "true" ]; then
  write_outputs "false" "$SELECTED_SOURCE_TAG"
else
  write_outputs "true" "$SELECTED_SOURCE_TAG"
  if [ -n "$STEP_SUMMARY_FILE" ]; then
    echo "Retagged ${#IMAGES[@]} ${REGISTRY} images for ${TAG} from ${SELECTED_SOURCE_TAG}" >> "$STEP_SUMMARY_FILE"
  fi
fi
