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

# Tests for scripts/release/retag-homebrew-images.sh and the gating/wiring of
# .github/workflows/publish-homebrew.yml and .github/workflows/build-release.yml.
# Needs only bash, git, awk, and coreutils; no network or real Docker daemon.

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "$0")" && pwd)"
REPO_ROOT_SRC="$(cd "${SCRIPT_DIR}/../.." && pwd)"
SCRIPT="${SCRIPT_DIR}/retag-homebrew-images.sh"
TARGETS_SRC="${REPO_ROOT_SRC}/image-build/scripts/lib/targets.sh"
PUBLISH_HOMEBREW="${REPO_ROOT_SRC}/.github/workflows/publish-homebrew.yml"
BUILD_RELEASE="${REPO_ROOT_SRC}/.github/workflows/build-release.yml"

tmp="$(mktemp -d)"
trap 'rm -rf "$tmp"' EXIT

export GIT_AUTHOR_NAME=t GIT_AUTHOR_EMAIL=t@example.com
export GIT_COMMITTER_NAME=t GIT_COMMITTER_EMAIL=t@example.com
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1

passed=0
failed=0

pass() {
  echo "ok   - $1"
  passed=$((passed + 1))
}

fail() {
  echo "FAIL - $1" >&2
  failed=$((failed + 1))
}

check_eq() {
  local label="$1" want="$2" got="$3"
  if [ "$want" = "$got" ]; then
    pass "$label"
  else
    fail "$label: want $(printf '%q' "$want"), got $(printf '%q' "$got")"
  fi
}

check_rc() {
  local label="$1" want="$2" got="$3"
  if [ "$want" -eq "$got" ]; then
    pass "$label"
  else
    fail "$label: exit ${got}, want ${want}"
  fi
}

check_contains() {
  local label="$1" needle="$2" haystack="$3"
  case "$haystack" in
    *"$needle"*) pass "$label" ;;
    *) fail "$label: expected substring $(printf '%q' "$needle") in $(printf '%q' "$haystack")" ;;
  esac
}

check_not_contains() {
  local label="$1" needle="$2" haystack="$3"
  case "$haystack" in
    *"$needle"*) fail "$label: did not expect substring $(printf '%q' "$needle") in $(printf '%q' "$haystack")" ;;
    *) pass "$label" ;;
  esac
}

# Deterministic 64-hex digest for any string key.
fake_digest() {
  local key="$1" hex=""
  if command -v sha256sum >/dev/null 2>&1; then
    hex="$(printf '%s' "$key" | sha256sum | awk '{print $1}')"
  else
    hex="$(printf '%s' "$key" | shasum -a 256 | awk '{print $1}')"
  fi
  printf 'sha256:%s' "$hex"
}

# Stub docker CLI: implements `docker buildx version`,
# `docker buildx imagetools inspect`, and `docker buildx imagetools create`
# against a flat key-value state directory ($STUB_REG_DIR) where filenames are
# sanitized refs (/, :, @ -> _) containing either:
#   - a digest (sha256:...)
#   - "ERR:<message>" (always fails with <message>)
#   - "TRANSIENT:<remaining>:<message>|<digest>" (fails <remaining> times, then returns <digest>)
STUBBIN="${tmp}/stubbin"
mkdir -p "$STUBBIN"
cat > "${STUBBIN}/docker" <<'STUB'
#!/usr/bin/env bash
set -euo pipefail

sanitize() {
  printf '%s' "$1" | tr '/:@' '___'
}

printf 'docker %s\n' "$*" >> "${STUB_DOCKER_LOG}"

if [ "${1:-}" = "buildx" ] && [ "${2:-}" = "version" ]; then
  if [ "${STUB_BUILDX_FAIL:-}" = "1" ]; then
    echo "docker: 'buildx' is not a docker command." >&2
    exit 1
  fi
  echo "github.com/docker/buildx v0.17.1-stub"
  exit 0
fi

if [ "${1:-}" != "buildx" ] || [ "${2:-}" != "imagetools" ]; then
  echo "stub docker: unexpected invocation: $*" >&2
  exit 2
fi
sub="${3:-}"
shift 3

case "$sub" in
  inspect)
    fmt=""
    ref=""
    while [ $# -gt 0 ]; do
      case "$1" in
        --format) fmt="$2"; shift 2 ;;
        *) ref="$1"; shift ;;
      esac
    done
    if [ "$fmt" != '{{.Manifest.Digest}}' ]; then
      echo "stub docker: unexpected inspect format: ${fmt}" >&2
      exit 2
    fi
    key="$(sanitize "$ref")"
    state_file="${STUB_REG_DIR}/${key}"
    if [ ! -f "$state_file" ]; then
      echo "ERROR: ${ref}: not found" >&2
      exit 1
    fi
    val="$(cat "$state_file")"
    case "$val" in
      TRANSIENT:*)
        rest="${val#TRANSIENT:}"
        rem="${rest%%:*}"
        tail="${rest#*:}"
        msg="${tail%%|*}"
        ok_val="${tail#*|}"
        if [ "$rem" -gt 0 ]; then
          printf 'TRANSIENT:%d:%s|%s' "$((rem - 1))" "$msg" "$ok_val" > "$state_file"
          echo "$msg" >&2
          exit 1
        fi
        printf '%s\n' "$ok_val"
        ;;
      ERR:*)
        echo "${val#ERR:}" >&2
        exit 1
        ;;
      *)
        printf '%s\n' "$val"
        ;;
    esac
    ;;
  create)
    dst=""
    src=""
    while [ $# -gt 0 ]; do
      case "$1" in
        -t|--tag) dst="$2"; shift 2 ;;
        *) src="$1"; shift ;;
      esac
    done
    if [ -n "${STUB_CREATE_TRANSIENT_FILE:-}" ] && [ -f "${STUB_CREATE_TRANSIENT_FILE}" ] \
       && [ "$dst" = "${STUB_CREATE_TRANSIENT_REF:-}" ]; then
      rem="$(cat "${STUB_CREATE_TRANSIENT_FILE}")"
      if [ "$rem" -gt 0 ]; then
        printf '%d' "$((rem - 1))" > "${STUB_CREATE_TRANSIENT_FILE}"
        echo "ERROR: HTTP 502 Bad Gateway pushing ${dst}" >&2
        exit 1
      fi
    fi
    if [ -n "${STUB_CREATE_FAIL:-}" ] && [ "$dst" = "$STUB_CREATE_FAIL" ]; then
      echo "ERROR: denied pushing ${dst}" >&2
      exit 1
    fi
    if [[ "$src" != *@sha256:* ]]; then
      echo "stub docker: expected digest-pinned source, got ${src}" >&2
      exit 1
    fi
    digest="${src#*@}"
    if [ -n "${STUB_CREATE_BAD_READBACK:-}" ] && [ "$dst" = "$STUB_CREATE_BAD_READBACK" ]; then
      printf 'sha256:%064d' 0 > "${STUB_REG_DIR}/$(sanitize "$dst")"
    else
      printf '%s' "$digest" > "${STUB_REG_DIR}/$(sanitize "$dst")"
    fi
    ;;
  *)
    echo "stub docker: unexpected imagetools subcommand: ${sub}" >&2
    exit 2
    ;;
esac
STUB
chmod +x "${STUBBIN}/docker"

# Minimal fixture repo with targets.sh and two harnesses (claude, codex) so
# resolve_targets all yields: core-base scion-base scion-claude scion-codex scion-hub-dev
FIXTURE_IMAGES=(core-base scion-base scion-claude scion-codex scion-hub-dev)

make_fixture_repo() {
  local dir="$1"
  mkdir -p "${dir}/image-build/scripts/lib" \
    "${dir}/harnesses/claude" \
    "${dir}/harnesses/codex"
  cp "$TARGETS_SRC" "${dir}/image-build/scripts/lib/targets.sh"
  printf 'FROM scratch\n' > "${dir}/harnesses/claude/Dockerfile"
  printf 'FROM scratch\n' > "${dir}/harnesses/codex/Dockerfile"
  git init -q "$dir"
  git -C "$dir" add .
  git -C "$dir" commit -q -m "initial fixture"
}

reg_key() {
  printf '%s' "$1" | tr '/:@' '___'
}

reset_registry() {
  rm -rf "${tmp}/reg"
  mkdir -p "${tmp}/reg"
  : > "${tmp}/docker.log"
  : > "${tmp}/github_output"
  : > "${tmp}/step_summary"
}

seed_tag_images() {
  local registry="$1" tag="$2"
  local img ref
  for img in "${FIXTURE_IMAGES[@]}"; do
    ref="${registry}/${img}:${tag}"
    fake_digest "${img}:${tag}" > "${tmp}/reg/$(reg_key "$ref")"
  done
}

seed_sha_images() {
  local registry="$1" sha="$2" src_tag="$3"
  local img ref
  for img in "${FIXTURE_IMAGES[@]}"; do
    ref="${registry}/${img}:${sha}"
    fake_digest "${img}:${src_tag}" > "${tmp}/reg/$(reg_key "$ref")"
  done
}

run_retag() {
  local repo="$1"
  shift
  set +e
  OUT="$(PATH="${STUBBIN}:${PATH}" \
    RETAG_RETRY_DELAY_SECONDS=0 \
    STUB_REG_DIR="${tmp}/reg" \
    STUB_DOCKER_LOG="${tmp}/docker.log" \
    STUB_BUILDX_FAIL="${STUB_BUILDX_FAIL:-}" \
    STUB_CREATE_FAIL="${STUB_CREATE_FAIL:-}" \
    STUB_CREATE_BAD_READBACK="${STUB_CREATE_BAD_READBACK:-}" \
    STUB_CREATE_TRANSIENT_FILE="${STUB_CREATE_TRANSIENT_FILE:-}" \
    STUB_CREATE_TRANSIENT_REF="${STUB_CREATE_TRANSIENT_REF:-}" \
    "$SCRIPT" --repo-root "$repo" \
      --github-output "${tmp}/github_output" \
      --step-summary "${tmp}/step_summary" \
      "$@" 2>&1)"
  RC=$?
  set -e
}

# ---------------------------------------------------------------------------
# 1. Argument, tag, & --registry validation (including ADV-04)
# ---------------------------------------------------------------------------

repo_val="${tmp}/repo-val"
make_fixture_repo "$repo_val"
git -C "$repo_val" tag v0.4.0

reset_registry
run_retag "$repo_val"
check_rc "missing tag exits 2" 2 "$RC"

run_retag "$repo_val" v0.4.0-preview.6
check_rc "preview tag rejected with exit 2" 2 "$RC"

run_retag "$repo_val" nightly-20261204
check_rc "nightly tag rejected with exit 2" 2 "$RC"

run_retag "$repo_val" v0.4.0-rc.01
check_rc "leading-zero rc tag rejected with exit 2" 2 "$RC"

run_retag "$repo_val" --help
check_rc "--help exits 2" 2 "$RC"
check_contains "--help prints usage header" "Usage:" "$OUT"
check_contains "--help documents --dry-run" "--dry-run" "$OUT"

run_retag "$repo_val" --bogus v0.4.0
check_rc "unknown option exits 2" 2 "$RC"

run_retag "$repo_val" --registry -foo/bar v0.4.0
check_rc "registry with leading hyphen rejected with exit 2" 2 "$RC"

run_retag "$repo_val" --registry ghcr.io/Homebrew-Scion v0.4.0
check_rc "registry with uppercase path segment rejected with exit 2" 2 "$RC"

run_retag "$repo_val" --registry ghcr.io v0.4.0
check_rc "registry without repository path rejected with exit 2" 2 "$RC"

run_retag "$repo_val" v0.9.9
check_rc "nonexistent tag exits 1" 1 "$RC"

# HEAD mismatch: commit after tag
git -C "$repo_val" commit -q --allow-empty -m "ahead of tag"
run_retag "$repo_val" v0.4.0
check_rc "HEAD ahead of tag exits 1" 1 "$RC"
check_contains "HEAD mismatch error mentions checkout HEAD" "does not match tag 'v0.4.0'" "$OUT"

# ---------------------------------------------------------------------------
# 2. Happy path: stable v0.4.0 retagged from same-commit v0.4.0-preview.6
# ---------------------------------------------------------------------------

repo_happy="${tmp}/repo-happy"
make_fixture_repo "$repo_happy"
git -C "$repo_happy" tag nightly-20261204
git -C "$repo_happy" tag v0.4.0-preview.6
git -C "$repo_happy" tag v0.4.0
short_sha="$(git -C "$repo_happy" rev-parse --short HEAD)"

reset_registry
seed_tag_images "ghcr.io/homebrew-scion" "v0.4.0-preview.6"
seed_sha_images "ghcr.io/homebrew-scion" "$short_sha" "v0.4.0-preview.6"

run_retag "$repo_happy" v0.4.0
check_rc "happy path: exits 0" 0 "$RC"
check_contains "happy path: github_output retagged=true" "retagged=true" "$(cat "${tmp}/github_output")"
check_contains "happy path: github_output source_tag=v0.4.0-preview.6" "source_tag=v0.4.0-preview.6" "$(cat "${tmp}/github_output")"
check_contains "happy path: step summary written" "Retagged 5 ghcr.io/homebrew-scion images for v0.4.0 from v0.4.0-preview.6" "$(cat "${tmp}/step_summary")"

create_lines="$(grep 'imagetools create' "${tmp}/docker.log" || true)"
check_eq "happy path: exactly 5 imagetools create calls (existing short-sha untouched)" "5" "$(printf '%s\n' "$create_lines" | grep -c .)"
for img in "${FIXTURE_IMAGES[@]}"; do
  d="$(fake_digest "${img}:v0.4.0-preview.6")"
  check_contains "happy path: ${img} retagged by verified digest" \
    "docker buildx imagetools create -t ghcr.io/homebrew-scion/${img}:v0.4.0 ghcr.io/homebrew-scion/${img}@${d}" \
    "$create_lines"
done
check_not_contains "happy path: short-sha not recreated when present" ":${short_sha}" "$create_lines"

# Valid nested double-hyphen registry path (matching Artifact Registry grammar).
reset_registry
seed_tag_images "us-docker.pkg.dev/my--proj/repo" "v0.4.0-preview.6"
seed_sha_images "us-docker.pkg.dev/my--proj/repo" "$short_sha" "v0.4.0-preview.6"
run_retag "$repo_happy" --registry us-docker.pkg.dev/my--proj/repo v0.4.0
check_rc "double-hyphen nested registry path accepted" 0 "$RC"

# ---------------------------------------------------------------------------
# 3. :<short-sha> handling: missing created, differing digest warns, error fails (ADV-06)
# ---------------------------------------------------------------------------

# 3a. Missing :<short-sha> for one image gets retagged too
reset_registry
seed_tag_images "ghcr.io/homebrew-scion" "v0.4.0-preview.6"
seed_sha_images "ghcr.io/homebrew-scion" "$short_sha" "v0.4.0-preview.6"
rm -f "${tmp}/reg/$(reg_key "ghcr.io/homebrew-scion/scion-claude:${short_sha}")"

run_retag "$repo_happy" v0.4.0
check_rc "missing short-sha: exits 0" 0 "$RC"
create_lines="$(grep 'imagetools create' "${tmp}/docker.log" || true)"
check_eq "missing short-sha: 6 imagetools create calls (5 tags + 1 missing short-sha)" "6" "$(printf '%s\n' "$create_lines" | grep -c .)"
check_contains "missing short-sha: scion-claude short-sha created from verified digest" \
  "docker buildx imagetools create -t ghcr.io/homebrew-scion/scion-claude:${short_sha} ghcr.io/homebrew-scion/scion-claude@$(fake_digest "scion-claude:v0.4.0-preview.6")" \
  "$create_lines"

# 3b. Existing :<short-sha> with a DIFFERENT digest warns and leaves it unchanged
reset_registry
seed_tag_images "ghcr.io/homebrew-scion" "v0.4.0-preview.6"
seed_sha_images "ghcr.io/homebrew-scion" "$short_sha" "v0.4.0-preview.6"
other_digest="$(fake_digest "scion-codex:earlier-build")"
printf '%s' "$other_digest" > "${tmp}/reg/$(reg_key "ghcr.io/homebrew-scion/scion-codex:${short_sha}")"

run_retag "$repo_happy" v0.4.0
check_rc "differing short-sha digest: exits 0" 0 "$RC"
check_contains "differing short-sha digest: emits warning" \
  "::warning::ghcr.io/homebrew-scion/scion-codex:${short_sha} already exists with digest ${other_digest}, which differs from v0.4.0-preview.6" "$OUT"
check_not_contains "differing short-sha digest: does not overwrite existing short-sha" \
  "imagetools create -t ghcr.io/homebrew-scion/scion-codex:${short_sha}" "$(cat "${tmp}/docker.log")"

# 3c. Auth/permission error inspecting :<short-sha> fails hard (exit 1), does not create
reset_registry
seed_tag_images "ghcr.io/homebrew-scion" "v0.4.0-preview.6"
seed_sha_images "ghcr.io/homebrew-scion" "$short_sha" "v0.4.0-preview.6"
printf 'ERR:ERROR: 403 forbidden reading short-sha' > "${tmp}/reg/$(reg_key "ghcr.io/homebrew-scion/scion-base:${short_sha}")"

run_retag "$repo_happy" v0.4.0
check_rc "short-sha auth error: exits 1" 1 "$RC"
check_contains "short-sha auth error: reports inspect failure" "inspecting ghcr.io/homebrew-scion/scion-base:${short_sha} failed" "$OUT"
check_not_contains "short-sha auth error: does not attempt create for short-sha" \
  "imagetools create -t ghcr.io/homebrew-scion/scion-base:${short_sha}" "$(cat "${tmp}/docker.log")"

# ---------------------------------------------------------------------------
# 4. Candidate tag ranking: rc > preview, numeric N, matching base preferred,
#    self excluded, invalid/nightly tags ignored
# ---------------------------------------------------------------------------

repo_rank="${tmp}/repo-rank"
make_fixture_repo "$repo_rank"
for t in nightly-20261204 v0.4.0-preview.2 v0.4.0-preview.10 v0.4.0-preview.09 \
         v0.4.0-rc.1 v0.4.0-rc.2 v0.5.0-preview.1 v0.4.0; do
  git -C "$repo_rank" tag "$t"
done
rank_sha="$(git -C "$repo_rank" rev-parse --short HEAD)"

# Target v0.4.0: prefers matching base v0.4.0 over v0.5.0-preview.1, and rc.2 > rc.1 > preview.10 > preview.2.
reset_registry
for t in v0.4.0-preview.2 v0.4.0-preview.10 v0.4.0-rc.1 v0.4.0-rc.2 v0.5.0-preview.1; do
  seed_tag_images "ghcr.io/homebrew-scion" "$t"
done
seed_sha_images "ghcr.io/homebrew-scion" "$rank_sha" "v0.4.0-rc.2"

run_retag "$repo_rank" v0.4.0
check_rc "ranking stable: exits 0" 0 "$RC"
check_contains "ranking stable: selects v0.4.0-rc.2" "source_tag=v0.4.0-rc.2" "$(cat "${tmp}/github_output")"

# Target v0.4.0-rc.2: excludes itself -> selects v0.4.0-rc.1.
reset_registry
for t in v0.4.0-preview.10 v0.4.0-rc.1 v0.4.0-rc.2; do
  seed_tag_images "ghcr.io/homebrew-scion" "$t"
done
seed_sha_images "ghcr.io/homebrew-scion" "$rank_sha" "v0.4.0-rc.1"

run_retag "$repo_rank" v0.4.0-rc.2
check_rc "ranking rc.2: exits 0" 0 "$RC"
check_contains "ranking rc.2: excludes self and selects v0.4.0-rc.1" "source_tag=v0.4.0-rc.1" "$(cat "${tmp}/github_output")"

# Target v0.4.0-rc.1 (with rc.2 missing on registry): skips incomplete rc.2, selects preview.10 (> preview.2).
reset_registry
for t in v0.4.0-preview.2 v0.4.0-preview.10; do
  seed_tag_images "ghcr.io/homebrew-scion" "$t"
done
seed_sha_images "ghcr.io/homebrew-scion" "$rank_sha" "v0.4.0-preview.10"

run_retag "$repo_rank" v0.4.0-rc.1
check_rc "ranking rc.1 with fallback candidate: exits 0" 0 "$RC"
check_contains "ranking rc.1: selects v0.4.0-preview.10 over preview.2" "source_tag=v0.4.0-preview.10" "$(cat "${tmp}/github_output")"

# ---------------------------------------------------------------------------
# 5. Incomplete top candidate falls through to complete second candidate
# ---------------------------------------------------------------------------

reset_registry
seed_tag_images "ghcr.io/homebrew-scion" "v0.4.0-rc.2"
rm -f "${tmp}/reg/$(reg_key "ghcr.io/homebrew-scion/scion-hub-dev:v0.4.0-rc.2")"
seed_tag_images "ghcr.io/homebrew-scion" "v0.4.0-rc.1"
seed_sha_images "ghcr.io/homebrew-scion" "$rank_sha" "v0.4.0-rc.1"

run_retag "$repo_rank" v0.4.0
check_rc "incomplete top candidate: exits 0 via second candidate" 0 "$RC"
check_contains "incomplete top candidate: selects v0.4.0-rc.1" "source_tag=v0.4.0-rc.1" "$(cat "${tmp}/github_output")"
check_not_contains "incomplete top candidate: never retagged from incomplete v0.4.0-rc.2 digest" \
  "$(fake_digest "core-base:v0.4.0-rc.2")" "$(cat "${tmp}/docker.log")"

# ---------------------------------------------------------------------------
# 6. Fallback to full build (exit 3) ONLY on genuine absence / not-found
# ---------------------------------------------------------------------------

# 6a. Preview tag is on a DIFFERENT commit (parent commit) -> no same-commit candidate.
repo_diff="${tmp}/repo-diff"
make_fixture_repo "$repo_diff"
git -C "$repo_diff" tag v0.4.0-preview.6
git -C "$repo_diff" commit -q --allow-empty -m "fix after preview"
git -C "$repo_diff" tag v0.4.0

reset_registry
seed_tag_images "ghcr.io/homebrew-scion" "v0.4.0-preview.6"
run_retag "$repo_diff" v0.4.0
check_rc "different commit: exits 3 (fallback)" 3 "$RC"
check_contains "different commit: retagged=false" "retagged=false" "$(cat "${tmp}/github_output")"
check_eq "different commit: zero docker commands" "" "$(cat "${tmp}/docker.log")"

# 6b. Same commit, but one catalog image is explicitly not found on GHCR -> exit 3, zero creates.
reset_registry
seed_tag_images "ghcr.io/homebrew-scion" "v0.4.0-preview.6"
rm -f "${tmp}/reg/$(reg_key "ghcr.io/homebrew-scion/scion-codex:v0.4.0-preview.6")"
run_retag "$repo_happy" v0.4.0
check_rc "missing catalog image: exits 3 (fallback)" 3 "$RC"
check_contains "missing catalog image: logs missing image" "scion-codex:v0.4.0-preview.6" "$OUT"
check_contains "missing catalog image: retagged=false" "retagged=false" "$(cat "${tmp}/github_output")"
check_not_contains "missing catalog image: zero imagetools create calls" "imagetools create" "$(cat "${tmp}/docker.log")"

# ---------------------------------------------------------------------------
# 7. Shallow single-tag checkout with --remote origin & --remote failures (ADV-02)
# ---------------------------------------------------------------------------

origin_bare="${tmp}/origin.git"
repo_seed="${tmp}/repo-seed"
make_fixture_repo "$repo_seed"
git -C "$repo_seed" tag nightly-20261204
git -C "$repo_seed" tag v0.4.0-preview.6
git -C "$repo_seed" tag -a -m "annotated rc" v0.4.0-rc.1
git -C "$repo_seed" tag v0.4.0
git clone -q --bare "$repo_seed" "$origin_bare"

# Simulate actions/checkout ref: refs/tags/v0.4.0 (shallow, only v0.4.0 local tag).
repo_shallow="${tmp}/repo-shallow"
git init -q "$repo_shallow"
git -C "$repo_shallow" remote add origin "$origin_bare"
git -C "$repo_shallow" fetch -q --depth=1 --no-tags origin refs/tags/v0.4.0:refs/tags/v0.4.0
git -C "$repo_shallow" checkout -q refs/tags/v0.4.0
shallow_sha="$(git -C "$repo_shallow" rev-parse --short HEAD)"

check_eq "shallow setup: only v0.4.0 exists locally" "v0.4.0" "$(git -C "$repo_shallow" tag -l)"

reset_registry
seed_tag_images "ghcr.io/homebrew-scion" "v0.4.0-rc.1"
seed_sha_images "ghcr.io/homebrew-scion" "$shallow_sha" "v0.4.0-rc.1"

run_retag "$repo_shallow" --remote origin v0.4.0
check_rc "shallow --remote origin: exits 0" 0 "$RC"
check_contains "shallow --remote origin: resolves annotated v0.4.0-rc.1 via ls-remote" \
  "source_tag=v0.4.0-rc.1" "$(cat "${tmp}/github_output")"
check_eq "shallow --remote origin: local tags remain untouched (only v0.4.0)" \
  "v0.4.0" "$(git -C "$repo_shallow" tag -l)"

# Explicit --remote pointing to an unreachable/nonexistent remote fails fast (exit 1, NOT exit 3).
reset_registry
run_retag "$repo_shallow" --remote nonexistent-remote v0.4.0
check_rc "unreachable explicit --remote: exits 1 (not fallback 3)" 1 "$RC"
check_contains "unreachable explicit --remote: reports retry exhaustion" \
  "git ls-remote --tags -- 'nonexistent-remote' failed after 3 attempts:" "$OUT"

# Explicit --remote with leading hyphen does not get parsed as a git flag.
reset_registry
run_retag "$repo_shallow" --remote -not-a-flag v0.4.0
check_rc "leading-hyphen --remote: exits 1 safely" 1 "$RC"
check_contains "leading-hyphen --remote: reports ls-remote failure" \
  "git ls-remote --tags -- '-not-a-flag' failed after 3 attempts:" "$OUT"

# ---------------------------------------------------------------------------
# 8. Error-first classification, buildx preflight, & transient retries (ADV-01)
# ---------------------------------------------------------------------------

# 8a. Missing buildx plugin fails fast (exit 1) before inspecting any images.
reset_registry
seed_tag_images "ghcr.io/homebrew-scion" "v0.4.0-preview.6"
STUB_BUILDX_FAIL=1 run_retag "$repo_happy" v0.4.0
check_rc "buildx preflight failure: exits 1" 1 "$RC"
check_contains "buildx preflight failure: clear message" "docker buildx is not available" "$OUT"
check_not_contains "buildx preflight failure: no imagetools inspect attempted" "imagetools inspect" "$(cat "${tmp}/docker.log")"

# 8b. Auth/denied error during inspect fails fast (exit 1, NOT fallback exit 3).
reset_registry
seed_tag_images "ghcr.io/homebrew-scion" "v0.4.0-preview.6"
printf 'ERR:ERROR: denied: unauthenticated' > "${tmp}/reg/$(reg_key "ghcr.io/homebrew-scion/scion-codex:v0.4.0-preview.6")"
run_retag "$repo_happy" v0.4.0
check_rc "inspect auth denied: exits 1 (not fallback 3)" 1 "$RC"
check_contains "inspect auth denied: reports inspect failure" "inspecting ghcr.io/homebrew-scion/scion-codex:v0.4.0-preview.6 failed" "$OUT"
check_not_contains "inspect auth denied: zero creates" "imagetools create" "$(cat "${tmp}/docker.log")"

# 8c. Error-first precedence: auth/tool error that ALSO says "not found" fails fast (exit 1).
reset_registry
seed_tag_images "ghcr.io/homebrew-scion" "v0.4.0-preview.6"
# shellcheck disable=SC2016 # literal docker-credential error text, not an expansion
printf 'ERR:exec: "docker-credential-pass": executable file not found in $PATH' \
  > "${tmp}/reg/$(reg_key "ghcr.io/homebrew-scion/core-base:v0.4.0-preview.6")"
run_retag "$repo_happy" v0.4.0
check_rc "inspect error-first precedence: exits 1 (not fallback 3)" 1 "$RC"
check_contains "inspect error-first precedence: reports credential error" "executable file not found" "$OUT"

# 8d. Malformed digest fails fast (exit 1, NOT fallback exit 3).
reset_registry
seed_tag_images "ghcr.io/homebrew-scion" "v0.4.0-preview.6"
printf 'not-a-digest' > "${tmp}/reg/$(reg_key "ghcr.io/homebrew-scion/scion-base:v0.4.0-preview.6")"
run_retag "$repo_happy" v0.4.0
check_rc "malformed digest: exits 1 (not fallback 3)" 1 "$RC"
check_contains "malformed digest: logs unexpected digest" "unexpected digest output" "$OUT"
check_not_contains "malformed digest: zero imagetools create calls" "imagetools create" "$(cat "${tmp}/docker.log")"

# 8e. Transient 503 during inspect retries and succeeds on attempt 2.
reset_registry
seed_tag_images "ghcr.io/homebrew-scion" "v0.4.0-preview.6"
seed_sha_images "ghcr.io/homebrew-scion" "$short_sha" "v0.4.0-preview.6"
printf 'TRANSIENT:1:ERROR: HTTP 503 Service Unavailable|%s' "$(fake_digest "scion-claude:v0.4.0-preview.6")" \
  > "${tmp}/reg/$(reg_key "ghcr.io/homebrew-scion/scion-claude:v0.4.0-preview.6")"
run_retag "$repo_happy" v0.4.0
check_rc "transient inspect 503: retries and exits 0" 0 "$RC"
check_contains "transient inspect 503: logs retry" "transient inspect error on ghcr.io/homebrew-scion/scion-claude:v0.4.0-preview.6" "$OUT"

# 8f. Persistent 503 across all 3 inspect attempts fails fast (exit 1, NOT fallback 3).
reset_registry
seed_tag_images "ghcr.io/homebrew-scion" "v0.4.0-preview.6"
printf 'ERR:ERROR: HTTP 503 Service Unavailable' > "${tmp}/reg/$(reg_key "ghcr.io/homebrew-scion/scion-claude:v0.4.0-preview.6")"
run_retag "$repo_happy" v0.4.0
check_rc "persistent inspect 503: exits 1 (not fallback 3)" 1 "$RC"
check_contains "persistent inspect 503: reports failure" "inspecting ghcr.io/homebrew-scion/scion-claude:v0.4.0-preview.6 failed" "$OUT"

# 8g. Transient 502 during imagetools create retries and succeeds on attempt 2.
reset_registry
seed_tag_images "ghcr.io/homebrew-scion" "v0.4.0-preview.6"
seed_sha_images "ghcr.io/homebrew-scion" "$short_sha" "v0.4.0-preview.6"
printf '1' > "${tmp}/create_transient_rem"
STUB_CREATE_TRANSIENT_FILE="${tmp}/create_transient_rem" \
STUB_CREATE_TRANSIENT_REF="ghcr.io/homebrew-scion/scion-claude:v0.4.0" \
  run_retag "$repo_happy" v0.4.0
check_rc "transient create 502: retries and exits 0" 0 "$RC"
check_contains "transient create 502: logs retry" "transient imagetools create error for ghcr.io/homebrew-scion/scion-claude:v0.4.0" "$OUT"

# 8h. Non-registry buildx/docker errors containing "not found" fail closed (exit 1, NOT fallback 3).
reset_registry
seed_tag_images "ghcr.io/homebrew-scion" "v0.4.0-preview.6"
printf 'ERR:ERROR: builder "missing" not found' \
  > "${tmp}/reg/$(reg_key "ghcr.io/homebrew-scion/scion-claude:v0.4.0-preview.6")"
run_retag "$repo_happy" v0.4.0
check_rc "builder not found: exits 1 (not fallback 3)" 1 "$RC"
check_contains "builder not found: reports inspect failure" 'builder "missing" not found' "$OUT"
check_not_contains "builder not found: zero creates" "imagetools create" "$(cat "${tmp}/docker.log")"

reset_registry
seed_tag_images "ghcr.io/homebrew-scion" "v0.4.0-preview.6"
printf 'ERR:ERROR: context "missing" not found' \
  > "${tmp}/reg/$(reg_key "ghcr.io/homebrew-scion/scion-codex:v0.4.0-preview.6")"
run_retag "$repo_happy" v0.4.0
check_rc "context not found: exits 1 (not fallback 3)" 1 "$RC"
check_contains "context not found: reports inspect failure" 'context "missing" not found' "$OUT"
check_not_contains "context not found: zero creates" "imagetools create" "$(cat "${tmp}/docker.log")"

# ---------------------------------------------------------------------------
# 9. Hard write / catalog errors (exit 1, NOT fallback exit 3)
# ---------------------------------------------------------------------------

# 9a. imagetools create fails partway -> exit 1
reset_registry
seed_tag_images "ghcr.io/homebrew-scion" "v0.4.0-preview.6"
seed_sha_images "ghcr.io/homebrew-scion" "$short_sha" "v0.4.0-preview.6"
STUB_CREATE_FAIL="ghcr.io/homebrew-scion/scion-claude:v0.4.0" run_retag "$repo_happy" v0.4.0
check_rc "create failure: exits 1 (not fallback 3)" 1 "$RC"
check_contains "create failure: reports images retagged so far" "retagged so far: ghcr.io/homebrew-scion/core-base:v0.4.0 ghcr.io/homebrew-scion/scion-base:v0.4.0" "$OUT"

# 9b. Read-back digest mismatch after create -> exit 1
reset_registry
seed_tag_images "ghcr.io/homebrew-scion" "v0.4.0-preview.6"
seed_sha_images "ghcr.io/homebrew-scion" "$short_sha" "v0.4.0-preview.6"
STUB_CREATE_BAD_READBACK="ghcr.io/homebrew-scion/scion-base:v0.4.0" run_retag "$repo_happy" v0.4.0
check_rc "read-back mismatch: exits 1" 1 "$RC"
check_contains "read-back mismatch: error mentions expected digest" "expected $(fake_digest "scion-base:v0.4.0-preview.6")" "$OUT"

# 9c. Empty catalog -> exit 1
repo_empty_cat="${tmp}/repo-empty-cat"
make_fixture_repo "$repo_empty_cat"
printf 'resolve_targets() { :; }\n' > "${repo_empty_cat}/image-build/scripts/lib/targets.sh"
git -C "$repo_empty_cat" add -A
git -C "$repo_empty_cat" commit -q -m "empty catalog"
git -C "$repo_empty_cat" tag v0.4.0-preview.6
git -C "$repo_empty_cat" tag v0.4.0
reset_registry
run_retag "$repo_empty_cat" v0.4.0
check_rc "empty catalog: exits 1" 1 "$RC"
check_contains "empty catalog: error message" "lists no images" "$OUT"

# ---------------------------------------------------------------------------
# 10. --dry-run mode
# ---------------------------------------------------------------------------

reset_registry
seed_tag_images "ghcr.io/homebrew-scion" "v0.4.0-preview.6"
run_retag "$repo_happy" --dry-run v0.4.0
check_rc "dry-run: exits 0" 0 "$RC"
check_contains "dry-run: prints planned tag command" "[dry-run] docker buildx imagetools create -t ghcr.io/homebrew-scion/scion-claude:v0.4.0" "$OUT"
check_contains "dry-run: prints planned missing short-sha command" "[dry-run] docker buildx imagetools create -t ghcr.io/homebrew-scion/scion-claude:${short_sha}" "$OUT"
check_not_contains "dry-run: performs zero imagetools create calls" "imagetools create" "$(cat "${tmp}/docker.log")"
check_contains "dry-run: github_output reports retagged=false" "retagged=false" "$(cat "${tmp}/github_output")"
check_contains "dry-run: github_output preserves selected source_tag" "source_tag=v0.4.0-preview.6" "$(cat "${tmp}/github_output")"
check_eq "dry-run: writes no step summary" "" "$(cat "${tmp}/step_summary")"

# ---------------------------------------------------------------------------
# 11. Workflow gate & wiring contract tests (including ADV-05)
# ---------------------------------------------------------------------------

gate_step="$(awk '
  /- name: Check tag and token/ { on = 1; next }
  on && /^  [^ ]/ { exit }
  on && run { sub(/^          /, ""); print; next }
  on && /run: \|/ { run = 1 }
' "$PUBLISH_HOMEBREW")"
check_contains "workflow gate: extracted Check tag and token step" "is_preview=" "$gate_step"

run_gate() {
  local tag="$1" has_token="$2"
  : > "${tmp}/gate_out"
  set +e
  OUT="$(env -i PATH="$PATH" TAG="$tag" HAS_TOKEN="$has_token" GITHUB_OUTPUT="${tmp}/gate_out" \
    bash -e -c "$gate_step" 2>&1)"
  RC=$?
  set -e
  GATE_OUT="$(cat "${tmp}/gate_out")"
}

run_gate "v0.4.0" "true"
check_rc "workflow gate: v0.4.0 passes" 0 "$RC"
check_contains "workflow gate: v0.4.0 channel=stable" "channel=stable" "$GATE_OUT"
check_contains "workflow gate: v0.4.0 is_preview=false" "is_preview=false" "$GATE_OUT"
check_contains "workflow gate: v0.4.0 publish=true" "publish=true" "$GATE_OUT"

run_gate "v0.4.0-rc.1" "true"
check_rc "workflow gate: v0.4.0-rc.1 passes" 0 "$RC"
check_contains "workflow gate: v0.4.0-rc.1 channel=rc" "channel=rc" "$GATE_OUT"
check_contains "workflow gate: v0.4.0-rc.1 is_preview=false" "is_preview=false" "$GATE_OUT"

run_gate "v0.4.0-preview.6" "true"
check_rc "workflow gate: v0.4.0-preview.6 passes" 0 "$RC"
check_contains "workflow gate: v0.4.0-preview.6 channel=preview" "channel=preview" "$GATE_OUT"
check_contains "workflow gate: v0.4.0-preview.6 is_preview=true" "is_preview=true" "$GATE_OUT"

run_gate "nightly-20261204" "true"
check_rc "workflow gate: nightly rejected" 1 "$RC"

run_gate "v0.4.0-preview.06" "true"
check_rc "workflow gate: leading zero rejected" 1 "$RC"

run_gate "v0.4.0" "false"
check_rc "workflow gate: empty token rejected" 1 "$RC"
check_not_contains "workflow gate: empty token error omits deployment tag rules" "deployment tag rules" "$OUT"

# Formula job MUST gate on is_preview == 'true' AND inputs.publish_formula.
formula_block="$(awk '/^  publish-homebrew-formula:/,0' "$PUBLISH_HOMEBREW")"
check_contains "workflow formula job: gates on is_preview == 'true'" "needs.gate.outputs.is_preview == 'true'" "$formula_block"
check_contains "workflow formula job: gates on inputs.publish_formula" "inputs.publish_formula" "$formula_block"

# build-release.yml caller MUST trigger on preview/rc/stable, pass token by name,
# and set publish_formula only for preview.
caller_block="$(awk '/^  publish-homebrew:/,0' "$BUILD_RELEASE")"
check_contains "build-release caller: triggers on preview" "needs.release.outputs.channel == 'preview'" "$caller_block"
check_contains "build-release caller: triggers on rc" "needs.release.outputs.channel == 'rc'" "$caller_block"
check_contains "build-release caller: triggers on stable" "needs.release.outputs.channel == 'stable'" "$caller_block"
check_contains "build-release caller: passes HOMEBREW_SCION_TOKEN by name" "HOMEBREW_SCION_TOKEN:" "$caller_block"
check_not_contains "build-release caller: does not use secrets: inherit" "secrets: inherit" "$caller_block"
check_contains "build-release caller: publish_formula only for preview" "publish_formula: \${{ needs.release.outputs.channel == 'preview' }}" "$caller_block"

echo ""
echo "${passed} passed, ${failed} failed"
[ "$failed" -eq 0 ]
