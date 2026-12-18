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

# Tests for the build-images.sh guards. Pure bash: no docker, no network.
#
# Unlike test-build-release-images.sh, which drives a stub build-images.sh,
# this suite runs the real build-images.sh (with its lib/ and builders/) from
# a copy of image-build/ inside a temp git repository, so VERSION, the short
# SHA and the commit time come from a fixture with a fixed commit date.
# docker, podman and gcloud are stubs that answer `image inspect` /
# `imagetools inspect` from a list of present images and record every call.
# PATH holds only the stub dir and a private toolbin of symlinks.
#
# IMAGE_BUILD_UNDER_TEST=<dir> runs the suite against another copy of
# image-build/ (used for mutation testing).
#
# Usage: bash image-build/scripts/test-build-images.sh

set -euo pipefail

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
IMAGE_BUILD_SRC="${IMAGE_BUILD_UNDER_TEST:-$(cd "${SCRIPT_DIR}/.." && pwd)}"
[ -f "${IMAGE_BUILD_SRC}/scripts/build-images.sh" ] || { echo "build-images.sh not found under ${IMAGE_BUILD_SRC}" >&2; exit 2; }

TMP="$(mktemp -d "${TMPDIR:-/tmp}/test-build-images.XXXXXX")"
trap 'rm -rf -- "${TMP:?}"' EXIT

FAILS=0
PASSES=0
pass() { PASSES=$((PASSES + 1)); echo "ok   - $1"; }
fail() { FAILS=$((FAILS + 1)); echo "FAIL - $1" >&2; }
check_eq() {
  if [ "$2" = "$3" ]; then
    pass "$1"
  else
    fail "$1"
    printf '       want: %s\n       got:  %s\n' "$2" "$3" >&2
  fi
}
check_contains() {
  case "$3" in
    *"$2"*) pass "$1" ;;
    *) fail "$1"; printf '       missing: %s\n       in output:\n%s\n' "$2" "$3" >&2 ;;
  esac
}
check_not_contains() {
  case "$3" in
    *"$2"*) fail "$1"; printf '       unexpected: %s\n' "$2" >&2 ;;
    *) pass "$1" ;;
  esac
}
check_rc() {
  if [ "$2" = "$3" ]; then pass "$1"; else fail "$1 (want rc $2, got rc $3)"; printf '%s\n' "${OUT}" >&2; fi
}

# ---------------------------------------------------------------------------
# Fixture repositories: OFF (HEAD not on a tag) and ON (HEAD tagged v9.9.9)
# ---------------------------------------------------------------------------

export GIT_AUTHOR_NAME="test" GIT_AUTHOR_EMAIL="test@example.com"
export GIT_COMMITTER_NAME="test" GIT_COMMITTER_EMAIL="test@example.com"
export GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1

COMMIT_DATE="2024-01-02T03:04:05Z"
COMMIT_EPOCH="1704164645"

OFF="${TMP}/off"
mkdir -p "${OFF}/harnesses/claude" "${OFF}/harnesses/codex"
cp -R "${IMAGE_BUILD_SRC}" "${OFF}/image-build"
# shellcheck disable=SC2016 # literal file content, not an expansion
printf 'ARG BASE_IMAGE\nFROM ${BASE_IMAGE}\n' > "${OFF}/harnesses/claude/Dockerfile"
cp "${OFF}/harnesses/claude/Dockerfile" "${OFF}/harnesses/codex/Dockerfile"
git -C "${OFF}" init -q -b main
git -C "${OFF}" add -A
GIT_AUTHOR_DATE="2023-06-01T00:00:00Z" GIT_COMMITTER_DATE="${COMMIT_DATE}" git -C "${OFF}" commit -q -m "fixture"
SHA="$(git -C "${OFF}" rev-parse --short HEAD)"
ON="${TMP}/on"
cp -R "${OFF}" "${ON}"
git -C "${ON}" tag v9.9.9
# v* tag first (hack/version.sh's rule): BOTH carries a nightly tag and a v*
# tag on HEAD (lightweight, as the release workflows push them; nightly-*
# sorts first in refname order); ANNOTATED has an annotated nightly next to a
# lightweight v* (plain describe prefers annotated tags); NIGHTLY has only a
# nightly tag; PAST has v9.9.9 one commit behind HEAD (off-tag).
BOTH="${TMP}/both"
cp -R "${OFF}" "${BOTH}"
git -C "${BOTH}" tag nightly-20261106
git -C "${BOTH}" tag v9.9.9
ANNOTATED="${TMP}/annotated"
cp -R "${OFF}" "${ANNOTATED}"
git -C "${ANNOTATED}" tag -a -m nightly nightly-20261106
git -C "${ANNOTATED}" tag v9.9.9
NIGHTLY="${TMP}/nightly"
cp -R "${OFF}" "${NIGHTLY}"
git -C "${NIGHTLY}" tag nightly-20261106
PAST="${TMP}/past"
cp -R "${ON}" "${PAST}"
GIT_AUTHOR_DATE="2023-06-01T00:00:00Z" GIT_COMMITTER_DATE="${COMMIT_DATE}" git -C "${PAST}" commit -q --allow-empty -m "after the tag"

# ---------------------------------------------------------------------------
# Stubs and toolbin
# ---------------------------------------------------------------------------

STUBBIN="${TMP}/stubbin"
mkdir -p "${STUBBIN}"
cat > "${STUBBIN}/docker" <<'STUB'
#!/usr/bin/env bash
me="$(basename "$0")"
printf '%s %s\n' "${me}" "$*" >> "${STUB_CTR_LOG:?}"
ref=""
for a in "$@"; do ref="${a}"; done
# gcloud artifacts docker tags list <image> --format=value(tag): list the
# tags present for <image> (bare names, or full resource names with
# STUB_GCLOUD_FULLNAME=1). An image with no tags at all is NOT_FOUND, or an
# empty list with STUB_GCLOUD_EMPTY_PKG=1.
if [ "${1:-} ${2:-} ${3:-} ${4:-}" = "artifacts docker tags list" ]; then
  image="$5"
  # Like real gcloud: core/user_output_enabled=false prints nothing (rc 0)
  # unless --user-output-enabled is on the command line.
  uoe="false"
  for a in "$@"; do [ "${a}" = "--user-output-enabled" ] && uoe="true"; done
  if [ "${CLOUDSDK_CORE_USER_OUTPUT_ENABLED:-}" = "false" ] && [ "${uoe}" != "true" ]; then
    exit 0
  fi
  verb=""
  for a in "$@"; do case "${a}" in --verbosity=*) verb="${a#--verbosity=}" ;; esac; done
  # emit_err <msg>: an ERROR line as the user's gcloud config would render
  # it (STUB_GCLOUD_USERCFG), unless the probe's overrides are present.
  emit_err() {
    case "${STUB_GCLOUD_USERCFG:-}" in
      structured) if [ "${CLOUDSDK_CORE_SHOW_STRUCTURED_LOGS:-}" != never ]; then printf '{"verbosity": "ERROR", "message": "%s"}\n' "$1" >&2; return; fi ;;
      detailed) if [ "${CLOUDSDK_CORE_CONSOLE_LOG_FORMAT:-}" != standard ]; then echo "2026-11-05 12:00:00,000 ERROR    root            $1" >&2; return; fi ;;
      quiet) if [ "${verb}" != error ]; then return; fi ;;
    esac
    echo "ERROR: $1" >&2
  }
  if grep -q "^gcwarnnf:gcloud:${image}:" "${STUB_PRESENT:?}"; then
    echo "WARNING: mirror answered NOT_FOUND, falling back" >&2
    emit_err "(gcloud.artifacts.docker.tags.list) INVALID_ARGUMENT: Request contains an invalid argument."
    exit 1
  fi
  if grep -q "^gcdenynf:gcloud:${image}:" "${STUB_PRESENT:?}"; then
    emit_err "(gcloud.artifacts.docker.tags.list) PERMISSION_DENIED: Permission 'artifactregistry.tags.list' denied on resource (or it may not exist). NOT_FOUND"
    exit 1
  fi
  if grep -q "^gcmixed:gcloud:${image}:" "${STUB_PRESENT:?}"; then
    emit_err "(gcloud.artifacts.docker.tags.list) NOT_FOUND: Requested entity was not found. (after retry: 503 Service Unavailable)"
    exit 1
  fi
  if [ -n "${STUB_GCLOUD_CRONLY:-}" ]; then
    printf '\r\n\r\n'
    exit 0
  fi
  if [ -n "${STUB_GCLOUD_STDERR_ERROR:-}" ]; then
    echo "ERROR: (gcloud.artifacts.docker.tags.list) unexpected response" >&2
    exit 0
  fi
  if [ -n "${STUB_GCLOUD_WARN:-}" ]; then
    echo "WARNING: Python 3.8 is deprecated" >&2
  fi
  if grep -q "^error:gcloud:${image}:" "${STUB_PRESENT:?}"; then
    echo "ERROR: (gcloud.artifacts.docker.tags.list) PERMISSION_DENIED: Permission 'artifactregistry.tags.list' denied" >&2
    exit 1
  fi
  if grep -q "^gcnet:gcloud:${image}:" "${STUB_PRESENT:?}"; then
    echo "ERROR: gcloud crashed (ConnectionError): HTTPSConnectionPool(host='artifactregistry.googleapis.com'): host not found" >&2
    exit 1
  fi
  if [ -n "${STUB_GCLOUD_BLANK:-}" ]; then
    printf ' \n\t\n'
    exit 0
  fi
  tags="$(sed -n "s|^remote:${image}:||p" "${STUB_PRESENT:?}")"
  if [ -n "${STUB_GCLOUD_NOEOL:-}" ]; then
    printf '%s' "${tags}"
    exit 0
  fi
  if [ -z "${tags}" ] && [ -z "${STUB_GCLOUD_EMPTY_PKG:-}" ]; then
    emit_err "(gcloud.artifacts.docker.tags.list) NOT_FOUND: Requested entity was not found: ${image}"
    exit 1
  fi
  if [ -n "${STUB_GCLOUD_BLANKLINE:-}" ]; then
    echo ""
  fi
  printf '%s\n' "${tags}" | while IFS= read -r t; do
    [ -n "${t}" ] || continue
    cr=""
    if [ -n "${STUB_GCLOUD_CRLF:-}" ]; then cr="$(printf '\r')"; fi
    if [ -n "${STUB_GCLOUD_FULLNAME:-}" ]; then
      echo "projects/p/locations/us/repositories/r/packages/${image##*/}/tags/${t}${cr}"
    else
      echo "${t}${cr}"
    fi
  done
  exit 0
fi
# "error:<tool>:<ref>" in the present list makes that tool's lookup fail
# the way a missing credential does (not a "not found"); "credhelper:..."
# the way docker does when a configured credential helper is not on PATH.
case "$*" in
  "image inspect "*|"buildx imagetools inspect "*|"manifest inspect "*)
    if grep -qxF "error:${me}:${ref}" "${STUB_PRESENT:?}"; then
      echo "ERROR: failed to authorize: 401 Unauthorized (denied: permission denied)" >&2
      exit 1
    fi
    if grep -qxF "neterror:${me}:${ref}" "${STUB_PRESENT:?}"; then
      echo "ERROR: proxyconnect tcp: dial tcp: lookup proxy.corp: host not found" >&2
      exit 1
    fi
    if grep -qxF "credsh:${me}:${ref}" "${STUB_PRESENT:?}"; then
      echo "ERROR: failed to solve: docker-credential-gcloud: not found" >&2
      exit 1
    fi
    if grep -qxF "credhelper:${me}:${ref}" "${STUB_PRESENT:?}"; then
      echo "ERROR: error getting credentials - err: exec: \"docker-credential-gcloud\": executable file not found in \$PATH, out: \`\`" >&2
      exit 1
    fi ;;
esac
# "mixed:<tool>:<ref>": the tool's own not-found text AND an error marker.
case "$*" in
  "image inspect "*)
    if grep -qxF "mixed:${me}:${ref}" "${STUB_PRESENT:?}"; then
      if [ "${me}" = podman ]; then
        echo "Error: ${ref}: image not known (storage: connection refused)" >&2
      else
        echo "Error: No such image: ${ref} (retry: dial tcp 10.0.0.1:443: i/o timeout)" >&2
      fi
      exit 1
    fi ;;
  "manifest inspect "*|"buildx imagetools inspect "*)
    if grep -qxF "mixed:${me}:${ref}" "${STUB_PRESENT:?}"; then
      if [ "${me}" = podman ]; then
        echo "Error: reading manifest ${ref##*:} in ${ref%:*}: manifest unknown; received unexpected HTTP status: 503 Service Unavailable" >&2
      else
        printf 'ERROR: %s: not found\nERROR: 503 Service Unavailable\n' "${ref}" >&2
      fi
      exit 1
    fi ;;
esac
# podman registries.conf mirror aggregation (containers/image):
# "mirrorNNN:podman:<ref>" with NNN = timeout, 503, 429 or nf (primary also
# not found).
case "$*" in
  "manifest inspect "*)
    m="(Mirrors also failed: [mirror.example/x/${ref##*/}: reading manifest ${ref##*:} in mirror.example/x/${ref##*/}: manifest unknown])"
    if grep -qxF "mirrortimeout:${me}:${ref}" "${STUB_PRESENT:?}"; then
      echo "Error: ${m}: ${ref}: pinging container registry ${ref%%/*}: Get \"https://${ref%%/*}/v2/\": dial tcp 10.0.0.1:443: i/o timeout" >&2; exit 1
    fi
    if grep -qxF "mirror503:${me}:${ref}" "${STUB_PRESENT:?}"; then
      echo "Error: ${m}: ${ref}: reading manifest ${ref##*:} in ${ref%:*}: received unexpected HTTP status: 503 Service Unavailable" >&2; exit 1
    fi
    if grep -qxF "mirror429:${me}:${ref}" "${STUB_PRESENT:?}"; then
      echo "Error: ${m}: ${ref}: reading manifest ${ref##*:} in ${ref%:*}: toomanyrequests: You have reached your pull rate limit" >&2; exit 1
    fi
    if grep -qxF "mirrornf:${me}:${ref}" "${STUB_PRESENT:?}"; then
      echo "Error: ${m}: ${ref}: reading manifest ${ref##*:} in ${ref%:*}: manifest unknown" >&2; exit 1
    fi ;;
esac
# "regerror:<tool>:<ref>": only the registry lookup fails (401).
case "$*" in
  "buildx imagetools inspect "*|"manifest inspect "*)
    if grep -qxF "regerror:${me}:${ref}" "${STUB_PRESENT:?}"; then
      echo "ERROR: failed to authorize: 401 Unauthorized" >&2
      exit 1
    fi ;;
esac
case "$*" in
  "image inspect "*)
    if ! grep -qxF "local:${ref}" "${STUB_PRESENT:?}"; then
      if [ "${me}" = podman ]; then echo "Error: ${ref}: image not known" >&2; else echo "Error: No such image: ${ref}" >&2; fi
      exit 1
    fi ;;
  "manifest inspect "*)
    grep -qxF "remote:${ref}" "${STUB_PRESENT:?}" || { echo "Error: reading manifest ${ref##*:} in ${ref%:*}: manifest unknown" >&2; exit 1; } ;;
  "buildx imagetools inspect "*)
    grep -qxF "remote:${ref}" "${STUB_PRESENT:?}" || { echo "ERROR: ${ref}: not found" >&2; exit 1; } ;;
  "buildx build "*|"build "*)
    printf 'SOURCE_DATE_EPOCH=%s\n' "${SOURCE_DATE_EPOCH-<unset>}" >> "${STUB_ENV_LOG:?}"
    if [ -n "${STUB_CHECK_FD3_CLOSED:-}" ]; then
      if { true >&3; } 2>/dev/null; then
        echo "stub ${me}: fd 3 was unexpectedly open" >&2
        exit 99
      fi
    fi
    if [ -n "${STUB_BUILD_SIGNAL:-}" ]; then
      for _f in "${TMPDIR:-/tmp}"/build-images-step.*; do
        if [ -e "${_f}" ]; then
          printf 'seen\n' > "${STUB_BUILD_SIGNAL_SEEN_FILE:?}"
          break
        fi
      done
      kill "-${STUB_BUILD_SIGNAL}" "$(cat "${STUB_BUILD_SIGNAL_PID_FILE:?}")"
      exit 1
    fi
    if [ -n "${STUB_BUILD_FAIL_STDERR:-}" ]; then
      should_fail="true"
      if [ -n "${STUB_BUILD_FAIL_TARGET:-}" ]; then
        should_fail="false"
        case "$*" in
          *"-t ${STUB_BUILD_FAIL_TARGET}:"*|*"-t "*"/${STUB_BUILD_FAIL_TARGET}:"*) should_fail="true" ;;
        esac
      fi
      if [ "${should_fail}" = "true" ]; then
        printf '%s\n' "${STUB_BUILD_FAIL_STDERR}" >&2
        exit "${STUB_BUILD_FAIL_RC:-1}"
      fi
    fi ;;
  "config get-value project")
    echo "stub-project" ;;
esac
exit 0
STUB
chmod +x "${STUBBIN}/docker"
cp "${STUBBIN}/docker" "${STUBBIN}/podman"
cp "${STUBBIN}/docker" "${STUBBIN}/gcloud"
# The same stubs without docker, for the cloud-build gcloud fallback.
NODOCKER="${TMP}/stubbin-nodocker"
mkdir -p "${NODOCKER}"
cp "${STUBBIN}/gcloud" "${NODOCKER}/gcloud"

TOOLBIN="${TMP}/toolbin"
mkdir -p "${TOOLBIN}"
for tool in git bash sed grep awk date mktemp dirname basename find sort cat tr head rm mkdir cut env tee; do
  p="$(command -v "${tool}")" || { echo "required tool missing: ${tool}" >&2; exit 2; }
  ln -s "${p}" "${TOOLBIN}/${tool}"
done

# A date that behaves like BSD (macOS) date: no -d, and -r <epoch>.
BSDDATE="${TMP}/stubbin-bsddate"
mkdir -p "${BSDDATE}"
cat > "${BSDDATE}/date" <<STUB
#!/usr/bin/env bash
for a in "\$@"; do
  case "\${a}" in -d|-d*) echo "date: illegal option -- d" >&2; exit 1 ;; esac
done
if [ "\${1:-}" = "-u" ] && [ "\${2:-}" = "-r" ]; then
  epoch="\$3"; shift 3
  exec "$(command -v date)" -u -d "@\${epoch}" "\$@"
fi
exec "$(command -v date)" "\$@"
STUB
chmod +x "${BSDDATE}/date"
cp "${STUBBIN}/docker" "${STUBBIN}/podman" "${STUBBIN}/gcloud" "${BSDDATE}/"

OUT=""
RC=0
RUN_ENV=()
RUN_PATH=""
# run_bi <repo> <build-images.sh args...>: fresh logs; sets OUT and RC.
run_bi() {
  local repo="$1"
  shift
  : > "${TMP}/ctr.log"
  : > "${TMP}/env.log"
  touch "${TMP}/present"
  set +e
  OUT="$(cd "${TMP}" && env -i PATH="${RUN_PATH:-${STUBBIN}}:${TOOLBIN}" HOME="${TMP}/home" TMPDIR="${TMP}" \
    GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1 GCLOUD_PROJECT=p \
    STUB_CTR_LOG="${TMP}/ctr.log" STUB_PRESENT="${TMP}/present" STUB_ENV_LOG="${TMP}/env.log" \
    ${RUN_ENV[@]+"${RUN_ENV[@]}"} \
    bash "${repo}/image-build/scripts/build-images.sh" "$@" 2>&1)"
  RC=$?
  set -e
}
ctr() { cat "${TMP}/ctr.log"; }
present() { printf '%s\n' "$@" > "${TMP}/present"; }
# line_for <image>: the dry-run builder command line that builds <image>.
line_for() { printf '%s\n' "${OUT}" | grep '^\[dry-run\] docker buildx build' | grep -- "-t $1:" | head -n 1 || true; }

# ---------------------------------------------------------------------------
# Base guard: refusal, opt-out, found, dry-run warning
# ---------------------------------------------------------------------------

present
run_bi "${OFF}" --target common
check_rc "guard: common without core-base: exit 1" 1 "${RC}"
check_contains "guard: common without core-base: names the image" "Error: --target common stacks on core-base:latest, which was not found in the local image store." "${OUT}"
check_contains "guard: common without core-base: says how to fix" "Build core-base first (--target core-base --tag latest)" "${OUT}"
check_not_contains "guard: common without core-base: nothing built" "buildx build" "$(ctr)"
check_contains "guard: common without core-base: local store was checked" "docker image inspect core-base:latest" "$(ctr)"

run_bi "${OFF}" --target common --allow-stale-base
check_rc "opt-out: --allow-stale-base: exit 0" 0 "${RC}"
check_contains "opt-out: --allow-stale-base: reported as not checked" "Base:     core-base:latest (not checked: --allow-stale-base)" "${OUT}"
check_not_contains "opt-out: --allow-stale-base: no lookup at all" "inspect" "$(ctr)"
check_contains "opt-out: --allow-stale-base: builds" "docker buildx build" "$(ctr)"
check_not_contains "opt-out: --allow-stale-base: no error" "Error:" "${OUT}"

present local:core-base:latest
run_bi "${OFF}" --target common
check_rc "guard: core-base present locally: exit 0" 0 "${RC}"
check_contains "guard: core-base present locally: reported" "Base:     core-base:latest (found)" "${OUT}"
check_not_contains "guard: core-base present locally: no warning" "stacks on" "${OUT}"

present
run_bi "${OFF}" --target common --dry-run
check_rc "dry-run: missing base: exit 0" 0 "${RC}"
check_contains "dry-run: missing base: warning" "Warning: --target common stacks on core-base:latest, which was not found in the local image store." "${OUT}"
check_contains "dry-run: missing base: says a real build stops" "A real build would stop here." "${OUT}"
check_not_contains "dry-run: missing base: no error" "Error:" "${OUT}"
check_contains "dry-run: missing base: commands still printed" "[dry-run] docker buildx build" "${OUT}"

# Required base per target.
for case_ in "harnesses:scion-base" "hub:scion-base" "omni:scion-base" "scion-claude:scion-base" "scion-hub-dev:scion-base" "scion-base:core-base"; do
  t="${case_%%:*}"
  b="${case_#*:}"
  present
  run_bi "${OFF}" --target "${t}"
  check_rc "guard: --target ${t} without ${b}: exit 1" 1 "${RC}"
  check_contains "guard: --target ${t} needs ${b}" "stacks on ${b}:latest" "${OUT}"
done
for t in all core-base thick-prep thick; do
  present
  run_bi "${OFF}" --target "${t}"
  check_rc "guard: --target ${t} builds its own base: exit 0" 0 "${RC}"
  check_not_contains "guard: --target ${t}: no base check" "stacks on" "${OUT}"
  check_not_contains "guard: --target ${t}: no base lookup" "inspect" "$(ctr)"
done

present
RUN_ENV=(THICK_BUILD=true)
run_bi "${OFF}" --target scion-base
RUN_ENV=()
check_contains "guard: THICK_BUILD scion-base needs thick-prep" "stacks on thick-prep:latest" "${OUT}"

# Single steps follow step_parent (R1-F3); target mode follows the yamls.
RUN_ENV=(OMNI_BUILD=true)
run_bi "${OFF}" --target scion-omni
check_contains "guard: OMNI_BUILD scion-omni needs scion-grok-build" "stacks on scion-grok-build:latest" "${OUT}"
run_bi "${OFF}" --target scion-claude
check_contains "guard: OMNI_BUILD scion-claude needs scion-base" "stacks on scion-base:latest" "${OUT}"
RUN_ENV=()
run_bi "${OFF}" --target scion-omni
check_contains "guard: scion-omni needs scion-base" "stacks on scion-base:latest" "${OUT}"
present
RUN_ENV=(THICK_BUILD=true)
run_bi "${OFF}" --builder cloud-build --target scion-base --registry reg.example/x --dry-run
RUN_ENV=()
check_contains "cloud-build: THICK_BUILD scion-base still checks core-base (yaml)" "stacks on reg.example/x/core-base:latest" "${OUT}"
RUN_ENV=(OMNI_BUILD=true)
run_bi "${OFF}" --target scion-codex
check_contains "guard: OMNI_BUILD scion-codex needs scion-claude" "stacks on scion-claude:latest" "${OUT}"
run_bi "${OFF}" --builder cloud-build --target scion-codex --registry reg.example/x --dry-run
RUN_ENV=()
check_contains "cloud-build: OMNI_BUILD single harness checks scion-base (generated config)" "stacks on reg.example/x/scion-base:latest" "${OUT}"

# Registry: the base may live only in the registry; the tag is --tag.
present remote:reg.example/x/scion-base:v1
run_bi "${OFF}" --target harnesses --registry reg.example/x --push --tag v1
check_rc "guard: base only in the registry: exit 0" 0 "${RC}"
check_contains "guard: base only in the registry: found" "Base:     reg.example/x/scion-base:v1 (found)" "${OUT}"
check_contains "guard: base only in the registry: imagetools used" "docker buildx imagetools inspect reg.example/x/scion-base:v1" "$(ctr)"
present remote:reg.example/x/scion-base:latest
run_bi "${OFF}" --target harnesses --registry reg.example/x --push --tag v1
check_rc "guard: registry has :latest but not :v1: exit 1" 1 "${RC}"
check_contains "guard: registry message" "which was not found in registry reg.example/x." "${OUT}"

# --push (and auto-promoted multi-platform) builds pull the base from the
# registry, so a local copy does not count (R1-F1).
present local:reg.example/x/core-base:latest
run_bi "${OFF}" --target common --registry reg.example/x --push
check_rc "push: local-only base: exit 1" 1 "${RC}"
check_contains "push: local-only base: registry named" "which was not found in registry reg.example/x." "${OUT}"
check_contains "push: registry probed" "docker buildx imagetools inspect reg.example/x/core-base:latest" "$(ctr)"
check_not_contains "push: local store not consulted" "image inspect reg.example" "$(ctr | grep -v imagetools || true)"
run_bi "${OFF}" --target common --registry reg.example/x --platform all
check_rc "multi-platform: local-only base: exit 1" 1 "${RC}"
check_not_contains "multi-platform: nothing built" "buildx build" "$(ctr)"
run_bi "${OFF}" --target common --registry reg.example/x
check_rc "local build with registry prefix: local copy counts" 0 "${RC}"
present
run_bi "${OFF}" --target common --registry reg.example/x
check_contains "local build with registry: both places named" "which was not found locally or in registry reg.example/x." "${OUT}"

# Lookup errors are not "not found": warn and go ahead (R2-F1), unless
# --strict-base.
present error:docker:core-base:latest
run_bi "${OFF}" --target common
check_rc "lookup error: exit 0 (warn, go ahead)" 0 "${RC}"
check_contains "lookup error: names tool and error" "Warning: --target common stacks on core-base:latest, which could not be checked (docker: ERROR: failed to authorize" "${OUT}"
check_contains "lookup error: says it goes ahead" "Going ahead: the builder resolves core-base:latest itself" "${OUT}"
check_contains "lookup error: points at --strict-base" "Pass --strict-base to stop on lookup failures." "${OUT}"
check_not_contains "lookup error: not reported as missing" "was not found" "${OUT}"
check_contains "lookup error: builds" "docker buildx build" "$(ctr)"
run_bi "${OFF}" --target common --strict-base
check_rc "lookup error, --strict-base: exit 1" 1 "${RC}"
check_contains "lookup error, --strict-base: error" "Error: --target common stacks on core-base:latest, which could not be checked (docker:" "${OUT}"
check_contains "lookup error, --strict-base: says how to relax" "or drop --strict-base to warn and go ahead." "${OUT}"
check_not_contains "lookup error, --strict-base: nothing built" "buildx build" "$(ctr)"
run_bi "${OFF}" --target common --dry-run
check_rc "lookup error, dry run, not strict: exit 0" 0 "${RC}"
check_contains "lookup error, dry run, not strict: goes ahead" "Going ahead: the builder resolves core-base:latest itself" "${OUT}"
check_not_contains "lookup error, dry run, not strict: no 'would stop'" "would stop here" "${OUT}"
run_bi "${OFF}" --target common --strict-base --dry-run
check_rc "lookup error, --strict-base, dry run: exit 0" 0 "${RC}"
check_contains "lookup error, --strict-base, dry run: warns a real build stops" "A real build would stop here (--strict-base)." "${OUT}"
run_bi "${OFF}" --target common --strict-base --allow-stale-base
check_rc "lookup error, --strict-base + --allow-stale-base: exit 0" 0 "${RC}"
present
run_bi "${OFF}" --target common --strict-base
check_rc "--strict-base, definite not-found: still exit 1" 1 "${RC}"
present local:core-base:latest
run_bi "${OFF}" --target common --strict-base
check_rc "--strict-base, base found: exit 0" 0 "${RC}"

# R2-F2(a): a credential-helper failure saying "executable file not found"
# is a lookup error, not a missing image.
present credhelper:docker:reg.example/x/core-base:latest
run_bi "${OFF}" --target common --registry reg.example/x --push
check_rc "credential helper missing, --push: exit 0 (C2)" 0 "${RC}"
check_contains "credential helper missing, --push: lookup error named" "could not be checked (docker: ERROR: error getting credentials" "${OUT}"
check_not_contains "credential helper missing, --push: not reported as missing" "was not found" "${OUT}"
run_bi "${OFF}" --target common --registry reg.example/x --push --strict-base
check_rc "credential helper missing, --push, --strict-base: exit 1" 1 "${RC}"
# A network error that says "host not found" is not a missing image.
present neterror:docker:reg.example/x/core-base:latest
run_bi "${OFF}" --target common --registry reg.example/x --push
check_rc "network error, --push: exit 0" 0 "${RC}"
check_contains "network error, --push: lookup error named" "could not be checked (docker: ERROR: proxyconnect tcp: dial tcp: lookup proxy.corp: host not found)" "${OUT}"
check_contains "network error, --push: builds" "docker buildx build" "$(ctr)"
# A shell-style "docker-credential-gcloud: not found" is a credential failure.
present credsh:docker:reg.example/x/core-base:latest
run_bi "${OFF}" --target common --registry reg.example/x --push
check_rc "credential helper not found (shell form), --push: exit 0" 0 "${RC}"
check_not_contains "credential helper not found (shell form): not reported as missing" "was not found" "${OUT}"
# R2-F2(b): a local miss plus a registry error is unknown, not missing (D).
present regerror:docker:reg.example/x/core-base:latest
run_bi "${OFF}" --target common --registry reg.example/x
check_rc "local miss + registry error: exit 0 (D)" 0 "${RC}"
check_contains "local miss + registry error: lookup error named" "could not be checked (docker: ERROR: failed to authorize: 401 Unauthorized)" "${OUT}"
check_contains "local miss + registry error: local store was asked" "docker image inspect reg.example/x/core-base:latest" "$(ctr)"
check_not_contains "local miss + registry error: not reported as missing" "was not found" "${OUT}"
present
run_bi "${OFF}" --target common --registry reg.example/x
check_rc "local miss + registry not-found: exit 1" 1 "${RC}"

# local-podman uses podman's store and podman manifest inspect.
present local:core-base:latest
run_bi "${OFF}" --builder local-podman --target scion-base
check_rc "guard: local-podman base present: exit 0" 0 "${RC}"
check_contains "guard: local-podman checks podman's store" "podman image inspect core-base:latest" "$(ctr)"
check_not_contains "guard: local-podman never asks docker" "docker " "$(ctr)"
present remote:reg.example/x/core-base:latest
run_bi "${OFF}" --builder local-podman --target scion-base --registry reg.example/x --dry-run
check_contains "guard: local-podman registry probe" "podman manifest inspect reg.example/x/core-base:latest" "$(ctr)"
check_contains "guard: local-podman registry base found" "Base:     reg.example/x/core-base:latest (found)" "${OUT}"
# local-podman outcomes, with podman's own messages (R3-F1).
present
run_bi "${OFF}" --builder local-podman --target scion-base
check_rc "podman: store miss (image not known), no registry: exit 1" 1 "${RC}"
check_contains "podman: store miss: message" "which was not found in the local image store." "${OUT}"
check_not_contains "podman: store miss: nothing built" "podman build" "$(ctr)"
present error:podman:core-base:latest
run_bi "${OFF}" --builder local-podman --target scion-base
check_rc "podman: store lookup error: exit 0" 0 "${RC}"
check_contains "podman: store lookup error: named" "could not be checked (podman: ERROR: failed to authorize" "${OUT}"
check_contains "podman: store lookup error: builds" "podman build" "$(ctr)"
run_bi "${OFF}" --builder local-podman --target scion-base --strict-base
check_rc "podman: store lookup error, --strict-base: exit 1" 1 "${RC}"
check_not_contains "podman: store lookup error, --strict-base: nothing built" "podman build" "$(ctr)"
present regerror:podman:reg.example/x/core-base:latest
run_bi "${OFF}" --builder local-podman --target scion-base --registry reg.example/x
check_rc "podman: local miss + registry error: exit 0" 0 "${RC}"
check_contains "podman: local miss + registry error: named" "could not be checked (podman: ERROR: failed to authorize: 401 Unauthorized)" "${OUT}"
present
run_bi "${OFF}" --builder local-podman --target scion-base --registry reg.example/x
check_rc "podman: registry not-found (manifest unknown): exit 1" 1 "${RC}"
check_contains "podman: registry not-found: message" "which was not found locally or in registry reg.example/x." "${OUT}"
present credhelper:podman:reg.example/x/core-base:latest
run_bi "${OFF}" --builder local-podman --target scion-base --registry reg.example/x --push
check_rc "podman: --push credential error: exit 0" 0 "${RC}"
check_not_contains "podman: --push credential error: not reported as missing" "was not found" "${OUT}"
check_not_contains "podman: --push: local store not consulted" "podman image inspect" "$(ctr)"

# cloud-build: only the registry counts; omni's config builds scion-base.
present local:reg.example/x/core-base:latest
run_bi "${OFF}" --builder cloud-build --target common --registry reg.example/x --dry-run
check_contains "cloud-build: a local base does not count" "which was not found in registry reg.example/x." "${OUT}"
check_not_contains "cloud-build: local store not consulted" "image inspect" "$(ctr)"
present remote:reg.example/x/core-base:latest
run_bi "${OFF}" --builder cloud-build --target common --registry reg.example/x --dry-run
check_contains "cloud-build: registry base found" "Base:     reg.example/x/core-base:latest (found)" "${OUT}"
present
run_bi "${OFF}" --builder cloud-build --target omni --registry reg.example/x --dry-run
check_not_contains "cloud-build: omni config builds scion-base, no check" "stacks on" "${OUT}"
run_bi "${OFF}" --builder cloud-build --target harnesses --registry reg.example/x
check_rc "cloud-build: harnesses without scion-base: exit 1" 1 "${RC}"
check_not_contains "cloud-build: refused before submitting" "builds submit" "$(ctr)"
# cloud-build asks gcloud first (R1-F2).
present remote:reg.example/x/scion-base:latest
run_bi "${OFF}" --builder cloud-build --target harnesses --registry reg.example/x
check_rc "cloud-build: gcloud finds the base: exit 0" 0 "${RC}"
check_eq "cloud-build: gcloud asked first, docker not needed" "gcloud artifacts docker tags list reg.example/x/scion-base --format=value(tag) --user-output-enabled --verbosity=error" "$(ctr | grep -E 'tags list|imagetools' || true)"
present remote:reg.example/x/scion-base:latest error:gcloud:reg.example/x/scion-base:latest
run_bi "${OFF}" --builder cloud-build --target harnesses --registry reg.example/x
check_rc "cloud-build: gcloud errors, docker finds: exit 0" 0 "${RC}"
present error:docker:reg.example/x/scion-base:latest
run_bi "${OFF}" --builder cloud-build --target harnesses --registry reg.example/x
check_rc "cloud-build: gcloud not-found, docker unauthenticated: exit 1" 1 "${RC}"
check_contains "cloud-build: gcloud's not-found is definite" "which was not found in registry reg.example/x." "${OUT}"
present error:gcloud:reg.example/x/scion-base:latest error:docker:reg.example/x/scion-base:latest
run_bi "${OFF}" --builder cloud-build --target harnesses --registry reg.example/x
check_rc "cloud-build: both lookups error: exit 0 (warn, go ahead)" 0 "${RC}"
check_contains "cloud-build: both lookups error: reasons named" "could not be checked (gcloud: ERROR: (gcloud.artifacts.docker.tags.list) PERMISSION_DENIED: Permission 'artifactregistry.tags.list' denied; docker: ERROR:" "${OUT}"
check_not_contains "cloud-build: both lookups error: not reported as missing" "was not found" "${OUT}"
check_contains "cloud-build: both lookups error: submitted" "builds submit" "$(ctr)"
run_bi "${OFF}" --builder cloud-build --target harnesses --registry reg.example/x --strict-base
check_rc "cloud-build: both lookups error, --strict-base: exit 1" 1 "${RC}"
check_not_contains "cloud-build: both lookups error, --strict-base: nothing submitted" "builds submit" "$(ctr)"
# gcloud denied plus docker's credential helper missing (C).
present error:gcloud:reg.example/x/scion-base:latest credhelper:docker:reg.example/x/scion-base:latest
run_bi "${OFF}" --builder cloud-build --target harnesses --registry reg.example/x
check_rc "cloud-build: gcloud denied + docker credential helper missing: exit 0 (C)" 0 "${RC}"
check_not_contains "cloud-build: (C) not reported as missing" "was not found" "${OUT}"
check_contains "cloud-build: (C) submitted" "builds submit" "$(ctr)"
run_bi "${OFF}" --builder cloud-build --target harnesses --registry reg.example/x --allow-stale-base
check_rc "cloud-build: lookup error with --allow-stale-base: exit 0" 0 "${RC}"
check_contains "cloud-build: lookup error with --allow-stale-base: submitted" "builds submit" "$(ctr)"
present error:gcloud:reg.example/x/scion-base:latest
RUN_PATH="${NODOCKER}"
run_bi "${OFF}" --builder cloud-build --target harnesses --registry reg.example/x
RUN_PATH=""
check_rc "cloud-build without docker: gcloud error: exit 0 (A)" 0 "${RC}"
check_contains "cloud-build without docker: gcloud error named" "could not be checked (gcloud: ERROR: (gcloud.artifacts.docker.tags.list) PERMISSION_DENIED" "${OUT}"
check_contains "cloud-build without docker: gcloud error: submitted" "builds submit" "$(ctr)"
# R2-F3: the ERROR line is shown, not a leading WARNING line.
RUN_PATH="${NODOCKER}"
RUN_ENV=(STUB_GCLOUD_WARN=1)
run_bi "${OFF}" --builder cloud-build --target harnesses --registry reg.example/x
RUN_ENV=()
RUN_PATH=""
check_contains "gcloud WARNING first: the ERROR line is shown" "could not be checked (gcloud: ERROR: (gcloud.artifacts.docker.tags.list) PERMISSION_DENIED" "${OUT}"
check_not_contains "gcloud WARNING first: the WARNING line is not shown" "gcloud: WARNING" "${OUT}"
present remote:reg.example/x/scion-base:latest
RUN_PATH="${NODOCKER}"
run_bi "${OFF}" --builder cloud-build --target harnesses --registry reg.example/x --dry-run
RUN_PATH=""
check_contains "cloud-build without docker: gcloud fallback" "gcloud artifacts docker tags list reg.example/x/scion-base --format=value(tag) --user-output-enabled --verbosity=error" "$(ctr)"
check_contains "cloud-build without docker: base found" "Base:     reg.example/x/scion-base:latest (found)" "${OUT}"

# gcloud tags list: exact tag match only (EM-P2-1).
RUN_PATH="${NODOCKER}"
present remote:reg.example/x/scion-base:latest-old remote:reg.example/x/scion-base:v10 remote:reg.example/x/scion-base:xlatest
run_bi "${OFF}" --builder cloud-build --target harnesses --registry reg.example/x
check_rc "gcloud: only latest-old/xlatest listed: :latest not found" 1 "${RC}"
check_contains "gcloud: other tags listed is a definite not-found" "which was not found in registry reg.example/x." "${OUT}"
run_bi "${OFF}" --builder cloud-build --target harnesses --registry reg.example/x --tag v1
check_rc "gcloud: :v10 does not satisfy :v1" 1 "${RC}"
present remote:reg.example/x/scion-base:v10 remote:reg.example/x/scion-base:v1
run_bi "${OFF}" --builder cloud-build --target harnesses --registry reg.example/x --tag v1
check_rc "gcloud: exact :v1 listed: found" 0 "${RC}"
RUN_ENV=(STUB_GCLOUD_FULLNAME=1)
run_bi "${OFF}" --builder cloud-build --target harnesses --registry reg.example/x --tag v1
check_rc "gcloud: full tag resource names: found" 0 "${RC}"
present remote:reg.example/x/scion-base:v10
run_bi "${OFF}" --builder cloud-build --target harnesses --registry reg.example/x --tag v1
check_rc "gcloud: full resource names, :v10 does not satisfy :v1" 1 "${RC}"
RUN_ENV=(STUB_GCLOUD_EMPTY_PKG=1)
present
run_bi "${OFF}" --builder cloud-build --target harnesses --registry reg.example/x
check_rc "gcloud: empty tag list (rc 0): not found" 1 "${RC}"
check_contains "gcloud: empty tag list is a definite not-found" "which was not found in registry reg.example/x." "${OUT}"
run_bi "${OFF}" --builder cloud-build --target harnesses --registry reg.example/x --tag ''
check_rc "gcloud: empty tag list with --tag '': not found (R2-F4)" 1 "${RC}"
# R3-F4: output with only blank lines is a lookup error; no output at all
# (above) is a definite not-found.
RUN_ENV=(STUB_GCLOUD_BLANK=1)
run_bi "${OFF}" --builder cloud-build --target harnesses --registry reg.example/x
check_rc "gcloud: only blank lines (rc 0): exit 0 (lookup error)" 0 "${RC}"
check_contains "gcloud: only blank lines: named" "could not be checked (gcloud: tags list printed only blank lines for reg.example/x/scion-base)" "${OUT}"
run_bi "${OFF}" --builder cloud-build --target harnesses --registry reg.example/x --strict-base
check_rc "gcloud: only blank lines, --strict-base: exit 1" 1 "${RC}"
RUN_ENV=(STUB_GCLOUD_BLANKLINE=1)
present remote:reg.example/x/scion-base:v1
run_bi "${OFF}" --builder cloud-build --target harnesses --registry reg.example/x --tag ''
check_rc "gcloud: a blank line among real tags does not match --tag ''" 1 "${RC}"
run_bi "${OFF}" --builder cloud-build --target harnesses --registry reg.example/x --tag v1
check_rc "gcloud: a blank line among real tags: :v1 still found" 0 "${RC}"
RUN_ENV=(STUB_GCLOUD_NOEOL=1)
present remote:reg.example/x/scion-base:latest
run_bi "${OFF}" --builder cloud-build --target harnesses --registry reg.example/x
check_rc "gcloud: last line without newline: found" 0 "${RC}"
RUN_ENV=()
# R3-F3(a): a gcloud error saying "not found" without NOT_FOUND is an error.
present gcnet:gcloud:reg.example/x/scion-base:x
run_bi "${OFF}" --builder cloud-build --target harnesses --registry reg.example/x
check_rc "gcloud: crash saying 'host not found': exit 0" 0 "${RC}"
check_contains "gcloud: crash saying 'host not found': lookup error" "could not be checked (gcloud: ERROR: gcloud crashed (ConnectionError)" "${OUT}"
# R4-F1: user output disabled must not read as "no tags".
present remote:reg.example/x/scion-base:latest
RUN_ENV=(CLOUDSDK_CORE_USER_OUTPUT_ENABLED=false)
run_bi "${OFF}" --builder cloud-build --target harnesses --registry reg.example/x
check_rc "gcloud: CLOUDSDK_CORE_USER_OUTPUT_ENABLED=false: base still found" 0 "${RC}"
check_contains "gcloud: --user-output-enabled passed" "--user-output-enabled --verbosity=error" "$(ctr | grep 'tags list' || true)"
# R4-F4: rc 0, empty stdout, ERROR on stderr is a lookup error.
RUN_ENV=(STUB_GCLOUD_STDERR_ERROR=1)
run_bi "${OFF}" --builder cloud-build --target harnesses --registry reg.example/x
check_rc "gcloud: rc 0 + empty stdout + stderr ERROR: exit 0 (lookup error)" 0 "${RC}"
check_contains "gcloud: rc 0 + stderr ERROR: named" "could not be checked (gcloud: ERROR: (gcloud.artifacts.docker.tags.list) unexpected response)" "${OUT}"
run_bi "${OFF}" --builder cloud-build --target harnesses --registry reg.example/x --strict-base
check_rc "gcloud: rc 0 + stderr ERROR, --strict-base: exit 1" 1 "${RC}"
# R4-F2: CRLF tag lines.
present remote:reg.example/x/scion-base:v1 remote:reg.example/x/scion-base:latest
RUN_ENV=(STUB_GCLOUD_CRLF=1)
run_bi "${OFF}" --builder cloud-build --target harnesses --registry reg.example/x
check_rc "gcloud: CRLF lines: found" 0 "${RC}"
RUN_ENV=(STUB_GCLOUD_CRLF=1 STUB_GCLOUD_FULLNAME=1)
run_bi "${OFF}" --builder cloud-build --target harnesses --registry reg.example/x --tag v1
check_rc "gcloud: CRLF full resource names: found" 0 "${RC}"
RUN_ENV=(STUB_GCLOUD_CRLF=1)
run_bi "${OFF}" --builder cloud-build --target harnesses --registry reg.example/x --tag v2
check_rc "gcloud: CRLF lines, absent tag: not found" 1 "${RC}"
# R4-F3 (M05): a glob-looking --tag matches literally only.
present remote:reg.example/x/scion-base:v1
RUN_ENV=()
run_bi "${OFF}" --builder cloud-build --target harnesses --registry reg.example/x --tag 'v*'
check_rc "gcloud: --tag 'v*' does not glob-match :v1" 1 "${RC}"
# R4-F3 (M18): no probe temp files are left behind.
check_eq "gcloud: no probe temp files leak" "" "$(find "${TMP}" -maxdepth 1 -name 'build-images-probe.*' 2>/dev/null)"
RUN_ENV=()
present
run_bi "${OFF}" --builder cloud-build --target harnesses --registry reg.example/x
check_rc "gcloud: NOT_FOUND package: not found" 1 "${RC}"
check_contains "gcloud: NOT_FOUND package is a definite not-found" "which was not found in registry reg.example/x." "${OUT}"
present remote:reg.example:5000/x/scion-base:latest
run_bi "${OFF}" --builder cloud-build --target harnesses --registry reg.example:5000/x
check_rc "gcloud: registry with a port: found" 0 "${RC}"
check_contains "gcloud: registry with a port: image path keeps the port" "gcloud artifacts docker tags list reg.example:5000/x/scion-base --format=value(tag) --user-output-enabled --verbosity=error" "$(ctr)"
RUN_PATH=""

# Nothing to check with (dry run on a host without the tools).
present
RUN_PATH="${TMP}/empty-bin"
mkdir -p "${RUN_PATH}"
run_bi "${OFF}" --target hub --dry-run
RUN_PATH=""
check_rc "no tools, dry run: exit 0" 0 "${RC}"
check_contains "no tools, dry run: says it could not check" "could not be checked (no docker, podman or gcloud on PATH)" "${OUT}"

# ---------------------------------------------------------------------------
# Version tag warning
# ---------------------------------------------------------------------------

present local:core-base:latest
run_bi "${ON}" --dry-run --target all
check_contains "tag warning: HEAD on v9.9.9, --tag not given" "Warning: HEAD is exactly on tag v9.9.9, but --tag was not given," "${OUT}"
check_contains "tag warning: suggests --tag" "re-run with: --tag v9.9.9" "${OUT}"
check_contains "tag warning: default tag unchanged" "Tag:      latest (+ :${SHA})" "${OUT}"
run_bi "${ON}" --dry-run --target all --tag latest
check_not_contains "tag warning: explicit --tag latest silences it" "HEAD is exactly on tag" "${OUT}"
run_bi "${ON}" --dry-run --target all --tag v9.9.9
check_not_contains "tag warning: --tag v9.9.9 silences it" "HEAD is exactly on tag" "${OUT}"
run_bi "${OFF}" --dry-run --target all
check_not_contains "tag warning: HEAD not on a tag: none" "HEAD is exactly on tag" "${OUT}"

# ---------------------------------------------------------------------------
# VERSION: a v* tag wins over a nightly tag on the same commit
# ---------------------------------------------------------------------------

run_bi "${BOTH}" --dry-run --target all --tag v9.9.9
check_contains "v* first: nightly + v* on HEAD: banner names v*" "Version:  v9.9.9" "${OUT}"
check_contains "v* first: nightly + v* on HEAD: VERSION build-arg is v*" "--build-arg VERSION=v9.9.9" "$(line_for scion-base)"
check_not_contains "v* first: nightly + v* on HEAD: nightly not used" "nightly-20261106" "${OUT}"
run_bi "${BOTH}" --dry-run --target all
check_contains "v* first: nightly + v* on HEAD: warning names v*" "Warning: HEAD is exactly on tag v9.9.9, but --tag was not given," "${OUT}"
check_contains "v* first: nightly + v* on HEAD: warning suggests --tag v*" "re-run with: --tag v9.9.9" "${OUT}"
check_not_contains "v* first: nightly + v* on HEAD: warning does not name the nightly" "nightly-20261106" "${OUT}"
run_bi "${BOTH}" --dry-run --target all --builder cloud-build --registry reg.example/x --tag v9.9.9
check_contains "v* first: nightly + v* on HEAD: cloud-build gets v*" "_VERSION=v9.9.9" "${OUT}"
run_bi "${ANNOTATED}" --dry-run --target all --tag v9.9.9
check_contains "v* first: annotated nightly + lightweight v*: banner names v*" "Version:  v9.9.9" "${OUT}"
run_bi "${NIGHTLY}" --dry-run --target all --tag nightly-20261106
check_contains "v* first: only a nightly tag: banner names it" "Version:  nightly-20261106" "${OUT}"
check_contains "v* first: only a nightly tag: VERSION build-arg is the nightly" "--build-arg VERSION=nightly-20261106" "$(line_for scion-base)"
run_bi "${NIGHTLY}" --dry-run --target all
check_contains "v* first: only a nightly tag: warning names it" "Warning: HEAD is exactly on tag nightly-20261106, but --tag was not given," "${OUT}"
run_bi "${PAST}" --dry-run --target all
check_contains "v* first: v* one commit behind HEAD: off-tag banner" "Version:  <none" "${OUT}"
check_not_contains "v* first: v* one commit behind HEAD: no VERSION build-arg" "VERSION=" "$(line_for scion-base)"
check_not_contains "v* first: v* one commit behind HEAD: no warning" "HEAD is exactly on tag" "${OUT}"

# ---------------------------------------------------------------------------
# VERSION accepts only release tag forms (build-images.sh and hack/version.sh)
# ---------------------------------------------------------------------------

HACK_VERSION="${HACK_VERSION_UNDER_TEST:-${SCRIPT_DIR}/../../hack/version.sh}"
PUBLISH_HOMEBREW="${SCRIPT_DIR}/../../.github/workflows/publish-homebrew.yml"

# One rule, textually identical in both scripts.
rule_of() { sed -n '/^# BEGIN release-tag rule/,/^# END release-tag rule/p' "$1"; }
rule_bi="$(rule_of "${IMAGE_BUILD_SRC}/scripts/build-images.sh")"
rule_hv="$(rule_of "${HACK_VERSION}")"
check_not_contains "release-tag rule: present in build-images.sh" "<empty>" "${rule_bi:-<empty>}"
check_eq "release-tag rule: hack/version.sh is identical to build-images.sh" "${rule_bi}" "${rule_hv}"

# tagged_repo <name> <tag>: a copy of OFF with <tag> on HEAD.
tagged_repo() {
  cp -R "${OFF}" "${TMP}/tag-$1"
  git -C "${TMP}/tag-$1" tag "$2"
}
# run_hv <repo>: hack/version.sh in <repo>; sets HV_OUT, HV_ERR and RC.
run_hv() {
  set +e
  HV_OUT="$(cd "$1" && env -i PATH="${TOOLBIN}" HOME="${TMP}/home" GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1 \
    bash "${HACK_VERSION}" scionpkg 2>"${TMP}/hv.err")"
  RC=$?
  set -e
  HV_ERR="$(cat "${TMP}/hv.err")"
}

n=0
for t in v1.2.3 v1.2.3-preview.4 v1.2.3-rc.1 v10.0.0 nightly-20261106; do
  n=$((n + 1))
  tagged_repo "ok${n}" "${t}"
  r="${TMP}/tag-ok${n}"
  run_bi "${r}" --dry-run --target all --tag "${t}"
  check_contains "release tag ${t}: banner" "Version:  ${t}" "${OUT}"
  check_contains "release tag ${t}: VERSION build-arg" "--build-arg VERSION=${t}" "$(line_for scion-base)"
  check_not_contains "release tag ${t}: no warning" "not a release tag form" "${OUT}"
  run_bi "${r}" --dry-run --target all --builder cloud-build --registry reg.example/x --tag "${t}"
  check_contains "release tag ${t}: cloud-build _VERSION" "_VERSION=${t}" "${OUT}"
  run_hv "${r}"
  check_contains "release tag ${t}: hack/version.sh stamps it" " -X scionpkg.Version=${t}" "${HV_OUT}"
  check_eq "release tag ${t}: hack/version.sh no warning" "" "${HV_ERR}"
done

# Rejected: <tag>|<named in the warning: yes or no>. git refuses a space in a
# tag name, so ';' stands in for other punctuation.
n=0
for c in 'v1.2.3,_TAG=x|no' 'v1.2.3;x|no' 'v1.2|yes' 'v1.2.3-beta.1|yes' 'v01.2.3|yes' 'nightly-2026110|yes' 'latest|yes'; do
  n=$((n + 1))
  t="${c%|*}"
  named="${c#*|}"
  tagged_repo "bad${n}" "${t}"
  r="${TMP}/tag-bad${n}"
  if [ "${named}" = "yes" ]; then
    want_warn="Warning: tag ${t} is not a release tag form; VERSION is left empty and the binaries report \"dev\"."
  else
    want_warn="Warning: a tag with unexpected characters is not a release tag form; VERSION is left empty and the binaries report \"dev\"."
  fi
  run_bi "${r}" --dry-run --target all
  check_rc "non-release tag ${t}: exit 0 (not a build failure)" 0 "${RC}"
  check_contains "non-release tag ${t}: off-tag banner" "Version:  <none" "${OUT}"
  check_not_contains "non-release tag ${t}: no VERSION build-arg" "VERSION=" "$(line_for scion-base)"
  check_contains "non-release tag ${t}: warning" "${want_warn}" "${OUT}"
  check_not_contains "non-release tag ${t}: no HEAD-on-tag warning" "HEAD is exactly on tag" "${OUT}"
  if [ "${named}" = "no" ]; then
    check_not_contains "non-release tag ${t}: tag not printed" "${t}" "${OUT}"
  fi
  run_bi "${r}" --dry-run --target all --builder cloud-build --registry reg.example/x
  check_rc "non-release tag ${t}: cloud-build exit 0" 0 "${RC}"
  check_not_contains "non-release tag ${t}: no _VERSION substitution" "_VERSION=" "${OUT}"
  check_not_contains "non-release tag ${t}: tag not in the substitutions" "${t}," "${OUT}"
  run_hv "${r}"
  check_rc "non-release tag ${t}: hack/version.sh exit 0" 0 "${RC}"
  check_not_contains "non-release tag ${t}: hack/version.sh stamps no Version" "Version=" "${HV_OUT}"
  check_contains "non-release tag ${t}: hack/version.sh still stamps Commit" "-X scionpkg.Commit=" "${HV_OUT}"
  check_eq "non-release tag ${t}: hack/version.sh warning" "${want_warn}" "${HV_ERR}"
done

# v* first still holds: a valid v* tag wins over a valid nightly (BOTH), and
# hack/version.sh agrees; off-tag stamps nothing and warns nothing.
run_hv "${BOTH}"
check_contains "hack/version.sh: nightly + v* on HEAD: stamps v*" " -X scionpkg.Version=v9.9.9" "${HV_OUT}"
run_hv "${OFF}"
check_not_contains "hack/version.sh: off-tag: no Version" "Version=" "${HV_OUT}"
check_eq "hack/version.sh: off-tag: no warning" "" "${HV_ERR}"

# publish-homebrew.yml's "Verify checkout is the release tag" step, run as
# written against a checkout of the tag: it passes for a release tag and
# fails for a tag its gate admits but hack/version.sh does not stamp.
verify_step="$(awk '
  /- name: Verify checkout is the release tag/ { on = 1; next }
  on && /^      - name:/ { exit }
  on && run { sub(/^          /, ""); print; next }
  on && /run: \|/ { run = 1 }
' "${PUBLISH_HOMEBREW}")"
check_contains "publish-homebrew verify step: extracted" "hack/version.sh" "${verify_step}"
# run_verify <repo> <tag>: sets OUT and RC.
run_verify() {
  mkdir -p "$1/hack"
  cp "${HACK_VERSION}" "$1/hack/version.sh"
  set +e
  OUT="$(cd "$1" && env -i PATH="${TOOLBIN}" HOME="${TMP}/home" GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1 \
    TAG="$2" bash -e -c "${verify_step}" 2>&1)"
  RC=$?
  set -e
}
tagged_repo pv-ok v1.2.3-preview.4
run_verify "${TMP}/tag-pv-ok" v1.2.3-preview.4
check_rc "publish-homebrew verify: v1.2.3-preview.4 passes" 0 "${RC}"
tagged_repo pv-bad v1.2.3-preview.04
run_verify "${TMP}/tag-pv-bad" v1.2.3-preview.04
check_rc "publish-homebrew verify: v1.2.3-preview.04 fails" 1 "${RC}"
check_contains "publish-homebrew verify: v1.2.3-preview.04 message" "::error::hack/version.sh does not stamp v1.2.3-preview.04" "${OUT}"

# publish-homebrew.yml's "Check images are anonymously pullable" step, run as
# written in a fixture checkout against a stub curl. The stub answers ghcr's
# token and manifest URLs from files in STUB_GHCR (default: 200, and a token
# for the token URL) and logs each URL, the method, the timeouts and the -K
# config it read on stdin. It requires -q first and rejects any other option.
pull_step="$(awk '
  /- name: Check images are anonymously pullable/ { on = 1; next }
  on && /^      - name:/ { exit }
  on && /^  [^ ]/ { exit }
  on && run { sub(/^          /, ""); print; next }
  on && /run: \|/ { run = 1 }
' "${PUBLISH_HOMEBREW}")"
check_contains "publish-homebrew pull step: extracted" "resolve_targets all" "${pull_step}"
check_not_contains "publish-homebrew pull step: no secret" "secrets." "${pull_step}"
check_not_contains "publish-homebrew pull step: no GITHUB_TOKEN" "GITHUB_TOKEN" "${pull_step}"
CURLSTUB="${TMP}/stubbin-curl"
mkdir -p "${CURLSTUB}"
cat > "${CURLSTUB}/curl" <<'STUB'
#!/usr/bin/env bash
if [ "${1:-}" != "-q" ]; then echo "stub curl: -q is not the first argument" >&2; exit 2; fi
shift
out="" fmt="" url="" method="GET" ct="" mt="" retry="" cfg="none"
while [ "$#" -gt 0 ]; do
  case "$1" in
    -o) out="$2"; shift 2 ;;
    -w) fmt="$2"; shift 2 ;;
    -K)
      if [ "$2" != "-" ]; then echo "stub curl: -K takes only -" >&2; exit 2; fi
      cfg="$(tr '\n' '|' | sed 's/|$//')"
      shift 2
      ;;
    --head|-I) method="HEAD"; shift ;;
    --connect-timeout) ct="$2"; shift 2 ;;
    --max-time) mt="$2"; shift 2 ;;
    --retry) retry="$2"; shift 2 ;;
    -sS) shift ;;
    -*) echo "stub curl: unexpected option $1" >&2; exit 2 ;;
    *)
      if [ -n "${url}" ]; then echo "stub curl: a second URL" >&2; exit 2; fi
      url="$1"
      shift
      ;;
  esac
done
echo "${url} method=${method} ct=${ct} mt=${mt} retry=${retry} cfg=${cfg}" >> "${STUB_CURL_LOG}"
body=""
case "${url}" in
  "https://ghcr.io/token?scope=repository:homebrew-scion/"*":pull&service=ghcr.io")
    img="${url#*homebrew-scion/}"; img="${img%%:*}"; kind="token"
    body='{"token":"anon-test-token"}'
    ;;
  "https://ghcr.io/v2/homebrew-scion/"*"/manifests/"*)
    img="${url#https://ghcr.io/v2/homebrew-scion/}"; img="${img%%/manifests/*}"; kind="manifest"
    ;;
  *) echo "stub curl: unexpected URL" >&2; exit 2 ;;
esac
code=200
if [ -f "${STUB_GHCR}/${kind}.${img}.code" ]; then code="$(cat "${STUB_GHCR}/${kind}.${img}.code")"; fi
if [ -f "${STUB_GHCR}/${kind}.${img}.body" ]; then body="$(cat "${STUB_GHCR}/${kind}.${img}.body")"; fi
if [ "${code}" = "fail" ]; then
  echo "curl: (7) Failed to connect" >&2
  printf '000'
  exit 7
fi
if [ -n "${out}" ]; then printf '%s' "${body}" > "${out}"; fi
if [ "${fmt}" = '%{http_code}' ]; then printf '%s' "${code}"; fi
STUB
chmod +x "${CURLSTUB}/curl"
# The catalog's image list for a repository, from targets.sh itself.
catalog_of() {
  (REPO_ROOT="$1"; set +eu; source "$1/image-build/scripts/lib/targets.sh"; resolve_targets all)
}
# images_queried <prefix>: the image names of the logged URLs with <prefix>.
images_queried() {
  sed -n "s|^$1\([^/:]*\).*|\1|p" "${TMP}/curl.log"
}
# logged <url-pattern> <sed-expr>: the sed-expr applied to the matching log lines, deduplicated.
logged() {
  grep -e "$1" "${TMP}/curl.log" | sed "$2" | LC_ALL=C sort -u
}
PULL_TAG="v1.2.3-preview.4"
PULL_ACCEPT="application/vnd.oci.image.index.v1+json, application/vnd.docker.distribution.manifest.list.v2+json, application/vnd.oci.image.manifest.v1+json, application/vnd.docker.distribution.manifest.v2+json"
# run_pull <repo> [<file>=<content>...]: fresh STUB_GHCR; sets OUT and RC.
run_pull() {
  local repo="$1" kv
  shift
  rm -rf "${TMP}/ghcr"
  mkdir -p "${TMP}/ghcr"
  for kv in "$@"; do printf '%s' "${kv#*=}" > "${TMP}/ghcr/${kv%%=*}"; done
  : > "${TMP}/curl.log"
  : > "${TMP}/summary"
  set +e
  OUT="$(cd "${repo}" && env -i PATH="${CURLSTUB}:${TOOLBIN}" HOME="${TMP}/home" TMPDIR="${TMP}" \
    GITHUB_STEP_SUMMARY="${TMP}/summary" TAG="${PULL_TAG}" \
    STUB_GHCR="${TMP}/ghcr" STUB_CURL_LOG="${TMP}/curl.log" \
    bash -e -c "${pull_step}" 2>&1)"
  RC=$?
  set -e
}

want_images="$(catalog_of "${OFF}")"
check_eq "publish-homebrew pull: fixture catalog" "$(printf '%s\n' core-base scion-base scion-claude scion-codex scion-hub-dev)" "${want_images}"

run_pull "${OFF}"
check_rc "publish-homebrew pull: all pullable at the tag passes" 0 "${RC}"
check_eq "publish-homebrew pull: token requested for each catalog image" "${want_images}" \
  "$(images_queried 'https://ghcr.io/token?scope=repository:homebrew-scion/')"
check_eq "publish-homebrew pull: each catalog image queried at exactly /manifests/<tag>" \
  "$(for img in ${want_images}; do echo "https://ghcr.io/v2/homebrew-scion/${img}/manifests/${PULL_TAG}"; done)" \
  "$(sed -n 's|^\(https://ghcr.io/v2/[^ ]*\) .*|\1|p' "${TMP}/curl.log")"
check_eq "publish-homebrew pull: manifest requests are HEAD" "method=HEAD" "$(logged '/manifests/' 's/^[^ ]* \(method=[^ ]*\) .*/\1/')"
check_eq "publish-homebrew pull: every request has connect and total timeouts" "ct=10 mt=30" \
  "$(logged '^https://' 's/^.* \(ct=[^ ]* mt=[^ ]*\) .*/\1/')"
check_eq "publish-homebrew pull: manifest config is the anonymous token and the Accept list only" \
  "header = \"Authorization: Bearer anon-test-token\"|header = \"Accept: ${PULL_ACCEPT}\"" \
  "$(logged '/manifests/' 's/^.* cfg=//')"
check_contains "publish-homebrew pull: Accept carries the OCI index type" "application/vnd.oci.image.index.v1+json" \
  "$(logged '/manifests/' 's/^.* cfg=//')"
check_contains "publish-homebrew pull: Accept carries the docker manifest list type" "application/vnd.docker.distribution.manifest.list.v2+json" \
  "$(logged '/manifests/' 's/^.* cfg=//')"
check_eq "publish-homebrew pull: token request carries no credential" "cfg=none" "$(logged '/token?' 's/^.* \(cfg=.*\)$/\1/')"
for img in ${want_images}; do
  check_contains "publish-homebrew pull: ${img} reported" "${img}: HTTP 200, tag ${PULL_TAG} found" "${OUT}"
done
check_not_contains "publish-homebrew pull: token never printed" "anon-test-token" "${OUT}"
check_contains "publish-homebrew pull: summary" "All 5 images are anonymously pullable at ${PULL_TAG}" "$(cat "${TMP}/summary")"

# A harness added to the catalog is checked without editing the workflow.
cp -R "${OFF}" "${TMP}/pull-extra"
mkdir -p "${TMP}/pull-extra/harnesses/zeta"
cp "${OFF}/harnesses/claude/Dockerfile" "${TMP}/pull-extra/harnesses/zeta/Dockerfile"
run_pull "${TMP}/pull-extra"
check_rc "publish-homebrew pull: new catalog harness passes" 0 "${RC}"
check_eq "publish-homebrew pull: new catalog harness is checked" "$(catalog_of "${TMP}/pull-extra")" \
  "$(images_queried 'https://ghcr.io/v2/homebrew-scion/')"
check_contains "publish-homebrew pull: new catalog harness reported" "scion-zeta: HTTP 200, tag ${PULL_TAG} found" "${OUT}"

run_pull "${OFF}" manifest.scion-codex.code=401
check_rc "publish-homebrew pull: one 401 fails" 1 "${RC}"
check_contains "publish-homebrew pull: 401 message" "::error::scion-codex: HTTP 401 (manifest): not anonymously pullable; make the package public in the homebrew-scion organization" "${OUT}"
check_contains "publish-homebrew pull: 401 still checks the rest" "scion-hub-dev: HTTP 200, tag ${PULL_TAG} found" "${OUT}"
check_contains "publish-homebrew pull: 401 final error" "::error::not every image is anonymously pullable at ${PULL_TAG}" "${OUT}"
check_eq "publish-homebrew pull: 401 writes no success summary" "" "$(cat "${TMP}/summary")"

run_pull "${OFF}" manifest.scion-claude.code=403
check_rc "publish-homebrew pull: one 403 fails" 1 "${RC}"
check_contains "publish-homebrew pull: 403 message" "::error::scion-claude: HTTP 403 (manifest): not anonymously pullable" "${OUT}"

run_pull "${OFF}" manifest.scion-hub-dev.code=404
check_rc "publish-homebrew pull: one 404 fails" 1 "${RC}"
check_contains "publish-homebrew pull: 404 message" "::error::scion-hub-dev: HTTP 404 (manifest): tag ${PULL_TAG} not found (or no such package)" "${OUT}"

run_pull "${OFF}" token.scion-base.code=401
check_rc "publish-homebrew pull: token 401 fails" 1 "${RC}"
check_contains "publish-homebrew pull: token 401 message" "::error::scion-base: HTTP 401 (token): not anonymously pullable" "${OUT}"
check_not_contains "publish-homebrew pull: token 401 skips the manifest" "/v2/homebrew-scion/scion-base/" "$(cat "${TMP}/curl.log")"

run_pull "${OFF}" 'token.scion-base.body={"errors":[]}'
check_rc "publish-homebrew pull: 200 without a token fails" 1 "${RC}"
check_contains "publish-homebrew pull: no token message" "::error::scion-base: HTTP 200 without a token (token): could not confirm an anonymous pull" "${OUT}"

# A token outside the charset never reaches the quoted -K config. The token
# sed stops at a double quote, so an escaped quote in the body parses as a
# token ending in a backslash.
# shellcheck disable=SC2016 # literal token bodies, nothing expands
for c in 'backslash|{"token":"anon-test-token\\x"}' \
  'trailing backslash (escaped quote in the body)|{"token":"anon-test-token\"x"}' \
  'space|{"token":"anon-test-token x"}' 'dollar sign|{"token":"anon-test-token$x"}' \
  "newline|$(printf '{"token":"anon-test-token"}\n{"token":"x"}')"; do
  name="${c%%|*}"
  run_pull "${OFF}" "token.scion-claude.body=${c#*|}"
  check_rc "publish-homebrew pull: token with a ${name} fails" 1 "${RC}"
  check_contains "publish-homebrew pull: token with a ${name}: message" "::error::scion-claude: HTTP 200 with a malformed token (token): could not confirm an anonymous pull" "${OUT}"
  check_not_contains "publish-homebrew pull: token with a ${name}: no manifest request" "/v2/homebrew-scion/scion-claude/" "$(cat "${TMP}/curl.log")"
  check_not_contains "publish-homebrew pull: token with a ${name}: value not printed" "anon-test-token" "${OUT}"
  check_contains "publish-homebrew pull: token with a ${name}: the rest still checked" "scion-hub-dev: HTTP 200, tag ${PULL_TAG} found" "${OUT}"
done

run_pull "${OFF}" manifest.scion-claude.code=fail
check_rc "publish-homebrew pull: curl failure fails" 1 "${RC}"
check_contains "publish-homebrew pull: curl failure message" "::error::scion-claude: HTTP 000 (manifest): could not confirm an anonymous pull" "${OUT}"
check_contains "publish-homebrew pull: curl failure still checks the rest" "scion-hub-dev: HTTP 200, tag ${PULL_TAG} found" "${OUT}"
check_not_contains "publish-homebrew pull: token never printed on failure" "anon-test-token" "${OUT}"

run_pull "${OFF}" token.scion-codex.code=fail
check_rc "publish-homebrew pull: token curl failure fails" 1 "${RC}"
check_contains "publish-homebrew pull: token curl failure message" "::error::scion-codex: HTTP 000 (token): could not confirm an anonymous pull" "${OUT}"
check_not_contains "publish-homebrew pull: token curl failure skips the manifest" "/v2/homebrew-scion/scion-codex/" "$(cat "${TMP}/curl.log")"
check_contains "publish-homebrew pull: token curl failure still checks the rest" "scion-hub-dev: HTTP 200, tag ${PULL_TAG} found" "${OUT}"

# A catalog that lists nothing fails with its message; a catalog that fails
# stops the step. Neither sends a request.
cp -R "${OFF}" "${TMP}/pull-empty"
printf 'resolve_targets() { :; }\n' > "${TMP}/pull-empty/image-build/scripts/lib/targets.sh"
run_pull "${TMP}/pull-empty"
check_rc "publish-homebrew pull: empty catalog fails" 1 "${RC}"
check_contains "publish-homebrew pull: empty catalog message" "::error::the image catalog lists no images for --target all" "${OUT}"
check_eq "publish-homebrew pull: empty catalog sends no request" "" "$(cat "${TMP}/curl.log")"
cp -R "${OFF}" "${TMP}/pull-broken"
printf 'resolve_targets() { echo core-base; return 1; }\n' > "${TMP}/pull-broken/image-build/scripts/lib/targets.sh"
run_pull "${TMP}/pull-broken"
check_rc "publish-homebrew pull: failing catalog stops the step" 1 "${RC}"
check_eq "publish-homebrew pull: failing catalog sends no request" "" "$(cat "${TMP}/curl.log")"

# ---------------------------------------------------------------------------
# BUILD_TIME / SOURCE_DATE_EPOCH from the commit time
# ---------------------------------------------------------------------------

run_bi "${OFF}" --dry-run --target all
first="${OUT}"
check_contains "build time: banner shows the commit time" "Built at: ${COMMIT_DATE} (SOURCE_DATE_EPOCH=${COMMIT_EPOCH})" "${OUT}"
check_contains "build time: scion-base gets BUILD_TIME" "--build-arg BUILD_TIME=${COMMIT_DATE}" "$(line_for scion-base)"
check_not_contains "build time: core-base gets no BUILD_TIME" "BUILD_TIME" "$(line_for core-base)"
check_not_contains "build time: harness gets no BUILD_TIME" "BUILD_TIME" "$(line_for scion-claude)"
run_bi "${OFF}" --dry-run --target all
check_eq "build time: two runs print identical commands" "${first}" "${OUT}"
run_bi "${OFF}" --dry-run --target scion-omni --allow-stale-base
check_contains "build time: scion-omni gets BUILD_TIME" "--build-arg BUILD_TIME=${COMMIT_DATE}" "$(line_for scion-omni)"

run_bi "${OFF}" --target all
check_eq "build time: SOURCE_DATE_EPOCH exported to the builder" "SOURCE_DATE_EPOCH=${COMMIT_EPOCH}" "$(head -n 1 "${TMP}/env.log")"

RUN_ENV=(SOURCE_DATE_EPOCH=1000000000)
run_bi "${OFF}" --dry-run --target all
RUN_ENV=()
check_contains "build time: explicit SOURCE_DATE_EPOCH wins" "--build-arg BUILD_TIME=2001-09-09T01:46:40Z" "$(line_for scion-base)"
RUN_PATH="${BSDDATE}"
run_bi "${OFF}" --dry-run --target all
RUN_PATH=""
check_contains "build time: BSD date (-r) fallback gives the commit time" "--build-arg BUILD_TIME=${COMMIT_DATE}" "$(line_for scion-base)"
RUN_ENV=(SOURCE_DATE_EPOCH=yesterday)
run_bi "${OFF}" --dry-run --target all
RUN_ENV=()
check_rc "build time: non-numeric SOURCE_DATE_EPOCH: exit 1" 1 "${RC}"
check_contains "build time: non-numeric SOURCE_DATE_EPOCH: message" "SOURCE_DATE_EPOCH must be a Unix timestamp" "${OUT}"

run_bi "${ON}" --dry-run --target all --builder cloud-build --registry reg.example/x
check_contains "build time: cloud-build passes _BUILD_TIME" "_BUILD_TIME=${COMMIT_DATE}" "${OUT}"
run_bi "${OFF}" --dry-run --target scion-claude --builder cloud-build --registry reg.example/x --allow-stale-base
check_not_contains "build time: single-harness cloud config gets no _BUILD_TIME" "_BUILD_TIME" "${OUT}"

# Every Cloud Build config that builds scion-base, scion-omni, or
# scion-trajectory-converter passes BUILD_TIME and defaults _BUILD_TIME to empty.
for f in cloudbuild.yaml cloudbuild-common.yaml cloudbuild-scion-base.yaml cloudbuild-thick.yaml cloudbuild-omni.yaml cloudbuild-trajectory-converter.yaml; do
  y="${IMAGE_BUILD_SRC}/${f}"
  want="$(grep -cE "image-build/(scion-base|omni|trajectory-converter)/Dockerfile" "${y}" || true)"
  # shellcheck disable=SC2016 # a literal yaml line, not an expansion
  got="$(grep -c 'BUILD_TIME=\$_BUILD_TIME' "${y}" || true)"
  check_eq "cloudbuild: ${f} passes BUILD_TIME to each of its ${want} scion-base/omni/trajectory-converter builds" "${want}" "${got}"
  check_contains "cloudbuild: ${f} defaults _BUILD_TIME" "_BUILD_TIME: ''" "$(cat "${y}")"
done

# ---------------------------------------------------------------------------
# OCI version label
# ---------------------------------------------------------------------------

run_bi "${ON}" --dry-run --target all --tag v9.9.9
check_contains "version: banner" "Version:  v9.9.9" "${OUT}"
check_contains "version label: scion-base build carries VERSION" "--build-arg VERSION=v9.9.9" "$(line_for scion-base)"
check_contains "version label: scion-base build carries GIT_COMMIT" "--build-arg GIT_COMMIT=" "$(line_for scion-base)"
run_bi "${OFF}" --dry-run --target all
check_not_contains "version label: off-tag build passes no VERSION" "VERSION=" "$(line_for scion-base)"
check_contains "version: off-tag banner" "Version:  <none" "${OUT}"

# The label itself: final stage of scion-base, next to the revision label,
# fed by a stage-scoped ARG VERSION.
final_stage="$(awk '/^FROM /{buf=""} {buf=buf $0 "\n"} END{printf "%s", buf}' "${IMAGE_BUILD_SRC}/scion-base/Dockerfile")"
# shellcheck disable=SC2016 # literal Dockerfile lines, not expansions
check_contains "version label: revision label in the final stage" 'LABEL org.opencontainers.image.revision="${GIT_COMMIT}"' "${final_stage}"
# shellcheck disable=SC2016 # literal Dockerfile lines, not expansions
check_contains "version label: version label in the final stage" 'LABEL org.opencontainers.image.version="${VERSION}"' "${final_stage}"
check_eq "version label: ARG VERSION re-declared in the final stage" "1" "$(printf '%s' "${final_stage}" | grep -c '^ARG VERSION$' || true)"

# ---------------------------------------------------------------------------
# The P1 driver's detections still hold for this tree
# ---------------------------------------------------------------------------

DRIVER="${IMAGE_BUILD_SRC}/scripts/build-release-images.sh"
if [ -f "${DRIVER}" ]; then
  fns="$(sed -n '/^tree_is_stamped() {/,/^}/p; /^tree_has_step_targets() {/,/^}/p' "${DRIVER}")"
  if [ -n "${fns}" ] && eval "${fns}"; then
    if tree_is_stamped "${OFF}"; then pass "driver: tree_is_stamped"; else fail "driver: tree_is_stamped"; fi
    if tree_has_step_targets "${OFF}"; then pass "driver: tree_has_step_targets"; else fail "driver: tree_has_step_targets"; fi
  else
    fail "driver: could not load its detections"
  fi
fi

# ---------------------------------------------------------------------------
# Error-first precedence (R5-F1 + coordinator-2 addendum): a not-found
# marker next to ANY error marker is a lookup error, for every backend.
# ---------------------------------------------------------------------------

# Direct classifier calls, loaded from the build-images.sh under test.
cls_fns="$(sed -n "/^PROBE_ERROR_MARKERS=/p; /^probe_detail() {/,/^}/p; /^mask_ref() {/,/^}/p; /^classify_probe_failure() {/,/^}/p" "${IMAGE_BUILD_SRC}/scripts/build-images.sh")"
if [ -n "${cls_fns}" ] && eval "${cls_fns}"; then
  cls() { local rc=0; classify_probe_failure "$1" "$2" "${3:-}" || rc=$?; echo "${rc}"; }
  for row in \
    "docker-store|Error: No such image: core-base:latest|Error: No such image: core-base:latest (retry: dial tcp 10.0.0.1:443: i/o timeout)" \
    "podman-store|Error: core-base:latest: image not known|Error: core-base:latest: image not known (storage: connection refused)" \
    "docker-registry|ERROR: r/x/core-base:latest: not found|ERROR: r/x/core-base:latest: not found; 429 Too Many Requests" \
    "podman-registry|Error: reading manifest latest in r/x/core-base: manifest unknown|Error: (Mirrors also failed: [m/x/core-base:latest: reading manifest latest in m/x/core-base: manifest unknown]): r/x/core-base:latest: received unexpected HTTP status: 502 Bad Gateway" \
    "gcloud|ERROR: (gcloud.artifacts.docker.tags.list) NOT_FOUND: Requested entity was not found.|ERROR: (gcloud.artifacts.docker.tags.list) NOT_FOUND: Requested entity was not found. gcloud crashed (ConnectionError)"; do
    k="${row%%|*}"; rest="${row#*|}"; nf="${rest%%|*}"; mixed="${rest#*|}"
    check_eq "classifier ${k}: pure not-found is definite (1)" "1" "$(cls "${k}" "${nf}")"
    check_eq "classifier ${k}: not-found + error marker is a lookup error (2)" "2" "$(cls "${k}" "${mixed}")"
  done
  check_eq "classifier: markers match in any case (I/O TIMEOUT)" "2" "$(cls docker-registry "ERROR: manifest unknown; I/O TIMEOUT")"
  check_eq "classifier: a buildx tool error with 'not found' mid-line is a lookup error" "2" "$(cls docker-registry "ERROR: failed to get current builder: builder not found in this context")"
  # R6-F3: one string per PROBE_ERROR_MARKERS alternative, each holding
  # only that marker, so dropping any single alternative fails a check.
  # shellcheck disable=SC2016 # literal tool messages, nothing expands
  for marker in \
    'exec: "helper": executable file not found in $PATH' 'sh: helper: command not found' 'error getting credentials' \
    '401 Unauthorized' 'requested access to the resource is denied' '403 Forbidden' 'insufficient permission' \
    '(Mirrors also failed: [m.example/x: x])' 'i/o timeout' 'operation timed out' 'context deadline exceeded' \
    'toomanyrequests: slow down' 'too many requests' 'you have reached your pull rate limit' 'HTTP 429 ' 'status: 429' \
    'status: 504 Gateway Time-out' '500 Internal Server Error' 'Service Unavailable' 'Bad Gateway' \
    'connection refused' 'connection reset by peer' 'network is unreachable' 'lookup reg: no such host' \
    'dial tcp 1.2.3.4:443' 'remote error: tls handshake failure' 'x509: unknown authority' 'bad certificate' \
    'unexpected EOF' 'gcloud crashed (ValueError)' 'Traceback (most recent call last)' \
    'Cannot connect to the Docker daemon at unix:///var/run/docker.sock' 'Cannot connect to Podman. Please verify' \
    'Is the docker daemon running?'; do
    check_eq "classifier: isolated marker '${marker}' beats 'manifest unknown'" "2" "$(cls docker-registry "ERROR: manifest unknown; ${marker}")"
  done
  # R6-F2: the looked-up ref is masked before the marker check.
  check_eq "classifier: tag 'permission-fix' in a pure not-found is definite" "1" "$(cls docker-registry "ERROR: r/x/core-base:permission-fix: not found" r/x/core-base:permission-fix)"
  check_eq "classifier: tag 'timeout-fix' in podman's not-found is definite" "1" "$(cls podman-registry "Error: reading manifest timeout-fix in r/x/core-base: manifest unknown" r/x/core-base:timeout-fix)"
  check_eq "classifier: path 'credentials-prod' in a not-found is definite" "1" "$(cls docker-registry "ERROR: r/credentials-prod/core-base:latest: not found" r/credentials-prod/core-base:latest)"
  check_eq "classifier: tag 'certificate-rotation' in a store miss is definite" "1" "$(cls docker-store "Error: No such image: core-base:certificate-rotation" core-base:certificate-rotation)"
  check_eq "classifier: gcloud image path 'credentials-prod' is masked" "1" "$(cls gcloud "ERROR: (gcloud.artifacts.docker.tags.list) NOT_FOUND: Requested entity was not found: r/credentials-prod/core-base" r/credentials-prod/core-base)"
  check_eq "classifier: masked tag, real marker still wins" "2" "$(cls docker-registry "ERROR: r/x/core-base:timeout-fix: not found; i/o timeout" r/x/core-base:timeout-fix)"
  check_eq "classifier: tag named 'timeout', real i/o timeout still wins" "2" "$(cls docker-registry "ERROR: r/x/core-base:timeout: dial failed: i/o timeout" r/x/core-base:timeout)"
  check_eq "classifier: tag named 'timeout' next to a not-found, real marker still wins" "2" "$(cls docker-registry "ERROR: r/x/core-base:timeout: manifest unknown (i/o timeout)" r/x/core-base:timeout)"
  check_eq "classifier: registry port is not taken for a tag" "1" "$(cls docker-registry "ERROR: reg:5000/x/core-base:latest: not found" reg:5000/x/core-base:latest)"
  for marker in "denied" "permission" "i/o timeout" "status: 429" "503 Service Unavailable" "500 Internal Server Error" "connection refused" "no such host" "x509: certificate" "Mirrors also failed" "gcloud crashed" "Cannot connect to the Docker daemon"; do
    check_eq "classifier: '${marker}' beats 'manifest unknown'" "2" "$(cls docker-registry "ERROR: manifest unknown; ${marker}")"
  done
else
  fail "classifier: could not load classify_probe_failure from build-images.sh"
fi

# The same through the guard, one backend each: warn and go ahead.
present mixed:docker:core-base:latest
run_bi "${OFF}" --target common
check_rc "mixed docker store message: exit 0" 0 "${RC}"
check_contains "mixed docker store message: lookup error" "which could not be checked (docker:" "${OUT}"
present mixed:docker:reg.example/x/core-base:latest
run_bi "${OFF}" --target common --registry reg.example/x --push
check_rc "mixed docker registry message: exit 0" 0 "${RC}"
check_contains "mixed docker registry message: lookup error" "which could not be checked (docker:" "${OUT}"
present mixed:podman:core-base:latest
run_bi "${OFF}" --builder local-podman --target scion-base
check_rc "mixed podman store message: exit 0" 0 "${RC}"
check_contains "mixed podman store message: lookup error" "which could not be checked (podman:" "${OUT}"
present mixed:podman:reg.example/x/core-base:latest
run_bi "${OFF}" --builder local-podman --target scion-base --registry reg.example/x --push
check_rc "mixed podman registry message: exit 0" 0 "${RC}"
check_contains "mixed podman registry message: lookup error" "which could not be checked (podman:" "${OUT}"
present gcmixed:gcloud:reg.example/x/scion-base:x
RUN_PATH="${NODOCKER}"
run_bi "${OFF}" --builder cloud-build --target harnesses --registry reg.example/x
check_rc "mixed gcloud message: exit 0" 0 "${RC}"
check_contains "mixed gcloud message: lookup error" "which could not be checked (gcloud:" "${OUT}"

# R3-F3/R20: PERMISSION_DENIED next to NOT_FOUND is a lookup error.
present gcdenynf:gcloud:reg.example/x/scion-base:x
run_bi "${OFF}" --builder cloud-build --target harnesses --registry reg.example/x
check_rc "gcloud PERMISSION_DENIED + NOT_FOUND: exit 0" 0 "${RC}"
check_contains "gcloud PERMISSION_DENIED + NOT_FOUND: lookup error" "which could not be checked (gcloud: ERROR:" "${OUT}"
# R12: NOT_FOUND outside the ERROR line does not count.
present gcwarnnf:gcloud:reg.example/x/scion-base:x
run_bi "${OFF}" --builder cloud-build --target harnesses --registry reg.example/x
check_rc "gcloud NOT_FOUND only in a WARNING line: exit 0 (lookup error)" 0 "${RC}"
check_contains "gcloud NOT_FOUND only in a WARNING line: the ERROR line is named" "could not be checked (gcloud: ERROR: (gcloud.artifacts.docker.tags.list) INVALID_ARGUMENT" "${OUT}"
# R14: CR-only output is the blank-only lookup error.
present remote:reg.example/x/scion-base:latest
RUN_ENV=(STUB_GCLOUD_CRONLY=1)
run_bi "${OFF}" --builder cloud-build --target harnesses --registry reg.example/x
check_rc "gcloud CR-only output: exit 0 (lookup error)" 0 "${RC}"
check_contains "gcloud CR-only output: blank-only error" "tags list printed only blank lines" "${OUT}"
# R5-F2: the user's gcloud log config cannot hide a real NOT_FOUND.
present
for cfg in structured detailed quiet; do
  RUN_ENV=(STUB_GCLOUD_USERCFG="${cfg}")
  run_bi "${OFF}" --builder cloud-build --target harnesses --registry reg.example/x
  check_rc "gcloud user config '${cfg}': NOT_FOUND still definite (exit 1)" 1 "${RC}"
done
RUN_ENV=()
RUN_PATH=""

# R5-F1: podman registries.conf mirror aggregation.
for shape in timeout 503 429; do
  present "mirror${shape}:podman:reg.example/x/core-base:latest"
  run_bi "${OFF}" --builder local-podman --target scion-base --registry reg.example/x --push
  check_rc "podman mirror miss + primary ${shape}: exit 0 (lookup error)" 0 "${RC}"
  check_contains "podman mirror miss + primary ${shape}: named" "which could not be checked (podman: Error: (Mirrors also failed:" "${OUT}"
  check_contains "podman mirror miss + primary ${shape}: builds" "podman build" "$(ctr)"
done
present mirrortimeout:podman:reg.example/x/core-base:latest
run_bi "${OFF}" --builder local-podman --target scion-base --registry reg.example/x --push --strict-base
check_rc "podman mirror miss + primary timeout, --strict-base: exit 1" 1 "${RC}"
# Rule: a mirror message whose primary also says not found is still a
# lookup error (multi-source output is never a definite answer).
present mirrornf:podman:reg.example/x/core-base:latest
run_bi "${OFF}" --builder local-podman --target scion-base --registry reg.example/x --push
check_rc "podman mirror miss + primary not found: exit 0 (lookup error)" 0 "${RC}"
check_contains "podman mirror miss + primary not found: named" "which could not be checked (podman: Error: (Mirrors also failed:" "${OUT}"

# R6-F2 through the guard: a marker word in the tag is not an error marker.
present
run_bi "${OFF}" --target common --registry reg.example/x --push --tag permission-fix
check_rc "tag permission-fix, registry not-found: exit 1 (definite)" 1 "${RC}"
check_contains "tag permission-fix: reported as missing" "which was not found in registry reg.example/x." "${OUT}"
run_bi "${OFF}" --builder local-podman --target scion-base --registry reg.example/x --push --tag timeout-fix
check_rc "podman tag timeout-fix, registry not-found: exit 1 (definite)" 1 "${RC}"
run_bi "${OFF}" --target common --registry reg.example/credentials-prod --push
check_rc "registry path credentials-prod, not-found: exit 1 (definite)" 1 "${RC}"
RUN_PATH="${NODOCKER}"
run_bi "${OFF}" --builder cloud-build --target harnesses --registry reg.example/credentials-prod
RUN_PATH=""
check_rc "gcloud, registry path credentials-prod, NOT_FOUND: exit 1 (definite)" 1 "${RC}"

# ---------------------------------------------------------------------------
# R6-F1 + sweep: git log is immune to log.showSignature and color.ui=always;
# a git-derived non-integer falls back to the build clock.
# ---------------------------------------------------------------------------

GITSHIM="${TMP}/stubbin-gitshim"
mkdir -p "${GITSHIM}"
cat > "${GITSHIM}/git" <<STUB
#!/usr/bin/env bash
# git as a user with log.showSignature=true and color.ui=always would see
# it, unless the call opts out per command.
real="$(command -v git)"
is_log=""; nosig=""; nocolor=""
for a in "\$@"; do
  case "\${a}" in
    log) is_log=1 ;;
    --no-show-signature) nosig=1 ;;
    --no-color) nocolor=1 ;;
  esac
done
if [ -n "\${is_log}" ]; then
  if [ -n "\${STUB_GIT_GARBAGE:-}" ]; then
    echo "warning: refname 'HEAD' is ambiguous."
    exit 0
  fi
  if [ -z "\${nosig}" ]; then
    echo "gpg: Signature made Tue 02 Jan 2024 03:04:05 AM UTC"
    echo "No signature"
  fi
  if [ -z "\${nocolor}" ]; then
    printf '\033[33m'
    "\${real}" "\$@"
    rc=\$?
    printf '\033[m'
    exit "\${rc}"
  fi
fi
exec "\${real}" "\$@"
STUB
chmod +x "${GITSHIM}/git"
cp "${STUBBIN}/docker" "${STUBBIN}/podman" "${STUBBIN}/gcloud" "${GITSHIM}/"

RUN_PATH="${GITSHIM}"
run_bi "${OFF}" --dry-run --target all
check_rc "git showSignature/color: exit 0" 0 "${RC}"
check_contains "git showSignature/color: commit time still read" "Built at: ${COMMIT_DATE} (SOURCE_DATE_EPOCH=${COMMIT_EPOCH})" "${OUT}"
check_contains "git showSignature/color: BUILD_TIME is the commit time" "--build-arg BUILD_TIME=${COMMIT_DATE}" "$(line_for scion-base)"
check_not_contains "git showSignature/color: no fallback warning" "could not read the commit time" "${OUT}"
RUN_ENV=(STUB_GIT_GARBAGE=1)
run_bi "${OFF}" --dry-run --target all
check_rc "git log garbage: exit 0" 0 "${RC}"
check_contains "git log garbage: warns and falls back" "Warning: could not read the commit time (git log printed 'warning: refname 'HEAD' is ambiguous.'); using the build clock." "${OUT}"
check_contains "git log garbage: banner shows the build clock" "Built at: <build host clock>" "${OUT}"
check_not_contains "git log garbage: no BUILD_TIME build-arg" "BUILD_TIME" "$(line_for scion-base)"
run_bi "${OFF}" --target all
check_rc "git log garbage, real run: exit 0" 0 "${RC}"
check_eq "git log garbage: SOURCE_DATE_EPOCH not exported" "SOURCE_DATE_EPOCH=<unset>" "$(head -n 1 "${TMP}/env.log")"
RUN_ENV=(STUB_GIT_GARBAGE=1 SOURCE_DATE_EPOCH=abc)
run_bi "${OFF}" --dry-run --target all
check_rc "explicit SOURCE_DATE_EPOCH=abc: still exit 1" 1 "${RC}"
check_contains "explicit SOURCE_DATE_EPOCH=abc: error" "Error: SOURCE_DATE_EPOCH must be a Unix timestamp in seconds, got 'abc'" "${OUT}"
RUN_ENV=(SOURCE_DATE_EPOCH=1000000000)
run_bi "${OFF}" --dry-run --target all
check_contains "explicit SOURCE_DATE_EPOCH with the git shim: wins" "--build-arg BUILD_TIME=2001-09-09T01:46:40Z" "$(line_for scion-base)"
RUN_ENV=()
RUN_PATH=""

# ---------------------------------------------------------------------------
# --binaries source|release option, tag/checkout checks, and builder emission
# ---------------------------------------------------------------------------

# Usage text documents --binaries
run_bi "${OFF}" --help
check_rc "binaries: --help exit 0" 0 "${RC}"
check_contains "binaries: --help documents --binaries" "--binaries <mode>" "${OUT}"

# Invalid --binaries values rejected with usage error
run_bi "${OFF}" --binaries bogus --dry-run
check_rc "binaries: invalid value exits 1" 1 "${RC}"
check_contains "binaries: invalid value error" "Error: unknown --binaries 'bogus'" "${OUT}"
check_contains "binaries: invalid value prints usage" "Usage: build-images.sh" "${OUT}"

run_bi "${OFF}" --binaries
check_rc "binaries: missing value exits 1" 1 "${RC}"
check_contains "binaries: missing value error" "--binaries requires an argument" "${OUT}"

# Release tag validation in release mode
run_bi "${ON}" --binaries release --dry-run --target scion-base --allow-stale-base
check_rc "binaries release: default tag 'latest' rejected" 1 "${RC}"
check_contains "binaries release: explains release tag form" "requires --tag to be a release tag" "${OUT}"
check_contains "binaries release: explains checkout and labels" "image labels (VERSION, GIT_COMMIT)" "${OUT}"

run_bi "${ON}" --binaries release --tag dev-123 --dry-run --target scion-base --allow-stale-base
check_rc "binaries release: non-release tag 'dev-123' rejected" 1 "${RC}"
check_contains "binaries release: names bad tag" "got 'dev-123'" "${OUT}"

run_bi "${ON}" --binaries release --tag v01.2.3 --dry-run --target scion-base --allow-stale-base
check_rc "binaries release: leading-zero tag 'v01.2.3' rejected" 1 "${RC}"
check_contains "binaries release: leading-zero tag error" "requires --tag to be a release tag" "${OUT}"

# Checkout exact-match validation in release mode
run_bi "${OFF}" --binaries release --tag v9.9.9 --dry-run --target scion-base --allow-stale-base
check_rc "binaries release: off-tag checkout rejected" 1 "${RC}"
check_contains "binaries release: off-tag error names tag" "requires the checkout to be exactly at tag 'v9.9.9'" "${OUT}"
check_contains "binaries release: off-tag error explains labels" "image labels (VERSION, GIT_COMMIT)" "${OUT}"
check_contains "binaries release: off-tag error notes v* precedence over nightly" "prefers v*" "${OUT}"

run_bi "${PAST}" --binaries release --tag v9.9.9 --dry-run --target scion-base --allow-stale-base
check_rc "binaries release: commit past tag rejected" 1 "${RC}"
check_contains "binaries release: commit past tag error" "exact_tag_version resolved '<none>'" "${OUT}"

run_bi "${ON}" --binaries release --tag v9.9.8 --dry-run --target scion-base --allow-stale-base
check_rc "binaries release: mismatched tag on HEAD rejected" 1 "${RC}"
check_contains "binaries release: mismatched tag shows resolved VERSION" "exact_tag_version resolved 'v9.9.9'" "${OUT}"

# Valid release tags: stable (v9.9.9), preview, rc, nightly
PREVIEW="${TMP}/preview"
cp -R "${OFF}" "${PREVIEW}"
git -C "${PREVIEW}" tag v0.4.0-preview.3
RC_REPO="${TMP}/rc_repo"
cp -R "${OFF}" "${RC_REPO}"
git -C "${RC_REPO}" tag v1.0.0-rc.2

for row in "${ON}|v9.9.9" "${PREVIEW}|v0.4.0-preview.3" "${RC_REPO}|v1.0.0-rc.2" "${NIGHTLY}|nightly-20261106"; do
  r="${row%%|*}"; t="${row#*|}"
  run_bi "${r}" --binaries release --tag "${t}" --dry-run --target all
  check_rc "binaries release (${t}): local-docker dry-run exit 0" 0 "${RC}"
  check_contains "binaries release (${t}): banner shows release" "Binaries: release (${t})" "${OUT}"
  check_contains "binaries release (${t}): scion-base gets SCION_BINARIES=release" "--build-arg SCION_BINARIES=release" "$(line_for scion-base)"
  check_contains "binaries release (${t}): scion-base gets SCION_RELEASE_TAG" "--build-arg SCION_RELEASE_TAG=${t}" "$(line_for scion-base)"
  check_not_contains "binaries release (${t}): core-base does not get SCION_BINARIES" "SCION_BINARIES" "$(line_for core-base)"
  check_not_contains "binaries release (${t}): scion-hub-dev does not get SCION_BINARIES" "SCION_BINARIES" "$(line_for scion-hub-dev)"
done

# Default source mode emits no SCION_BINARIES / SCION_RELEASE_TAG build-args
run_bi "${ON}" --tag v9.9.9 --dry-run --target all
check_rc "binaries source (default): exit 0" 0 "${RC}"
check_contains "binaries source (default): banner shows source" "Binaries: source" "${OUT}"
check_not_contains "binaries source (default): scion-base omits SCION_BINARIES" "SCION_BINARIES" "$(line_for scion-base)"
check_not_contains "binaries source (default): scion-base omits SCION_RELEASE_TAG" "SCION_RELEASE_TAG" "$(line_for scion-base)"

# Explicit --binaries source works off-tag with :latest
run_bi "${OFF}" --binaries source --dry-run --target all
check_rc "binaries source (explicit): exit 0" 0 "${RC}"
check_not_contains "binaries source (explicit): scion-base omits SCION_BINARIES" "SCION_BINARIES" "$(line_for scion-base)"

# Omni target emits SCION_BINARIES and SCION_RELEASE_TAG in release mode, omits in source mode
run_bi "${ON}" --binaries release --tag v9.9.9 --dry-run --target scion-omni --allow-stale-base
check_rc "binaries release: scion-omni local-docker exit 0" 0 "${RC}"
check_contains "binaries release: scion-omni gets SCION_BINARIES=release" "--build-arg SCION_BINARIES=release" "$(line_for scion-omni)"
check_contains "binaries release: scion-omni gets SCION_RELEASE_TAG=v9.9.9" "--build-arg SCION_RELEASE_TAG=v9.9.9" "$(line_for scion-omni)"

run_bi "${ON}" --binaries source --tag v9.9.9 --dry-run --target scion-omni --allow-stale-base
check_rc "binaries source: scion-omni local-docker exit 0" 0 "${RC}"
check_not_contains "binaries source: scion-omni omits SCION_BINARIES" "SCION_BINARIES" "$(line_for scion-omni)"

# local-podman builder emits build-args in release mode and omits in source mode
podman_line_for() { printf '%s\n' "${OUT}" | grep '^\[dry-run\] podman build' | grep -- "-t $1:" | head -n 1 || true; }
run_bi "${ON}" --builder local-podman --binaries release --tag v9.9.9 --dry-run --target scion-base --allow-stale-base
check_rc "binaries release: local-podman exit 0" 0 "${RC}"
check_contains "binaries release: local-podman gets SCION_BINARIES=release" "--build-arg SCION_BINARIES=release" "$(podman_line_for scion-base)"
check_contains "binaries release: local-podman gets SCION_RELEASE_TAG=v9.9.9" "--build-arg SCION_RELEASE_TAG=v9.9.9" "$(podman_line_for scion-base)"

run_bi "${ON}" --builder local-podman --binaries source --tag v9.9.9 --dry-run --target scion-base --allow-stale-base
check_rc "binaries source: local-podman exit 0" 0 "${RC}"
check_not_contains "binaries source: local-podman omits SCION_BINARIES" "SCION_BINARIES" "$(podman_line_for scion-base)"

# cloud-build builder substitutions in release mode vs source mode
for cb_target in all common scion-base thick omni; do
  run_bi "${ON}" --builder cloud-build --registry reg.example/x --binaries release --tag v9.9.9 --dry-run --target "${cb_target}" --allow-stale-base
  check_rc "binaries release: cloud-build ${cb_target} exit 0" 0 "${RC}"
  check_contains "binaries release: cloud-build ${cb_target} passes _SCION_BINARIES=release" "_SCION_BINARIES=release" "${OUT}"
  check_contains "binaries release: cloud-build ${cb_target} passes _SCION_RELEASE_TAG=v9.9.9" "_SCION_RELEASE_TAG=v9.9.9" "${OUT}"

  run_bi "${ON}" --builder cloud-build --registry reg.example/x --binaries source --tag v9.9.9 --dry-run --target "${cb_target}" --allow-stale-base
  check_rc "binaries source: cloud-build ${cb_target} exit 0" 0 "${RC}"
  check_not_contains "binaries source: cloud-build ${cb_target} omits _SCION_BINARIES" "_SCION_BINARIES" "${OUT}"
  check_not_contains "binaries source: cloud-build ${cb_target} omits _SCION_RELEASE_TAG" "_SCION_RELEASE_TAG" "${OUT}"
done

# cloud-build targets that do NOT build scion-base/omni never receive _SCION_BINARIES
for cb_target in core-base harnesses hub scion-claude; do
  run_bi "${ON}" --builder cloud-build --registry reg.example/x --binaries release --tag v9.9.9 --dry-run --target "${cb_target}" --allow-stale-base
  check_rc "binaries release: cloud-build ${cb_target} exit 0" 0 "${RC}"
  check_not_contains "binaries release: cloud-build ${cb_target} omits _SCION_BINARIES" "_SCION_BINARIES" "${OUT}"
  check_not_contains "binaries release: cloud-build ${cb_target} omits _SCION_RELEASE_TAG" "_SCION_RELEASE_TAG" "${OUT}"
done

# Every Cloud Build config that builds scion-base or scion-omni passes
# SCION_BINARIES and SCION_RELEASE_TAG and defaults them.
for f in cloudbuild.yaml cloudbuild-common.yaml cloudbuild-scion-base.yaml cloudbuild-thick.yaml cloudbuild-omni.yaml; do
  y="${IMAGE_BUILD_SRC}/${f}"
  want="$(grep -cE "image-build/(scion-base|omni)/Dockerfile" "${y}" || true)"
  # shellcheck disable=SC2016 # literal yaml lines, not expansions
  got_bin="$(grep -c 'SCION_BINARIES=\$_SCION_BINARIES' "${y}" || true)"
  # shellcheck disable=SC2016
  got_tag="$(grep -c 'SCION_RELEASE_TAG=\$_SCION_RELEASE_TAG' "${y}" || true)"
  check_eq "cloudbuild: ${f} passes SCION_BINARIES to each of its ${want} scion-base/omni builds" "${want}" "${got_bin}"
  check_eq "cloudbuild: ${f} passes SCION_RELEASE_TAG to each of its ${want} scion-base/omni builds" "${want}" "${got_tag}"
  check_contains "cloudbuild: ${f} defaults _SCION_BINARIES to source" "_SCION_BINARIES: 'source'" "$(cat "${y}")"
  check_contains "cloudbuild: ${f} defaults _SCION_RELEASE_TAG to empty" "_SCION_RELEASE_TAG: ''" "$(cat "${y}")"
done

# ---------------------------------------------------------------------------
# Runtime-stopped failure hints (ptone/scion#7444)
# ---------------------------------------------------------------------------

# 1. Exact issue #7444 BuildKit gRPC EOF mid-build on a multi-step target:
#    hint names Docker and the failed step, gives the exact rerun command,
#    preserves original error output and exact exit status.
present
RUN_ENV=(
  "STUB_BUILD_FAIL_TARGET=scion-base"
  "STUB_BUILD_FAIL_STDERR=ERROR: failed to build: failed to receive status: rpc error: code = Unavailable desc = error reading from server: EOF"
  "STUB_BUILD_FAIL_RC=42"
)
run_bi "${OFF}" --target all --tag v1.2.3
RUN_ENV=()
check_rc "runtime-stopped (buildkit EOF): exit status preserved" 42 "${RC}"
check_contains "runtime-stopped (buildkit EOF): original error visible" "rpc error: code = Unavailable desc = error reading from server: EOF" "${OUT}"
check_contains "runtime-stopped (buildkit EOF): hint mentions Docker and step" "Hint: the container runtime (Docker) appears to have stopped or restarted while building 'scion-base'." "${OUT}"
check_contains "runtime-stopped (buildkit EOF): hint gives rerun command with step and flags" "build-images.sh --target scion-base --tag v1.2.3" "${OUT}"

# 2. Other Docker / BuildKit runtime-stopped signatures trigger the hint.
for msg in \
  'ERROR: failed to build: rpc error: code = Unavailable desc = transport is closing' \
  'ERROR: failed to solve: rpc error: code = Unavailable desc = connection error: desc = "transport: Error while dialing: dial unix /var/run/docker.sock: connect: connection refused"' \
  'ERROR: Cannot connect to the Docker daemon at unix:///var/run/docker.sock. Is the docker daemon running?' \
  'ERROR: failed to connect to the docker API at unix:///Users/dev/.docker/run/docker.sock; check if the path is correct and if the daemon is running' \
  'ERROR: error during connect: Head "http://%2Fvar%2Frun%2Fdocker.sock/_ping": EOF'; do
  present
  RUN_ENV=(
    "STUB_BUILD_FAIL_STDERR=${msg}"
    "STUB_BUILD_FAIL_RC=1"
  )
  run_bi "${OFF}" --target core-base
  RUN_ENV=()
  check_rc "runtime-stopped (docker: ${msg:0:45}): exit 1" 1 "${RC}"
  check_contains "runtime-stopped (docker: ${msg:0:45}): original error visible" "${msg}" "${OUT}"
  check_contains "runtime-stopped (docker: ${msg:0:45}): hint printed" "Hint: the container runtime (Docker) appears to have stopped or restarted while building 'core-base'." "${OUT}"
done

# 3. Podman runtime-stopped signatures trigger the Podman hint with --builder local-podman.
for msg in \
  'Cannot connect to Podman. Please verify your connection to the Linux system using podman system connection list, or try podman machine init and podman machine start to manage a new Linux VM' \
  'Error: unable to connect to Podman socket: Get "http://d/v4.0.0/libpod/_ping": dial unix /run/user/1000/podman/podman.sock: connect: connection refused' \
  'Error: Post "http://d/v4.0.0/libpod/build": read unix @->/run/user/1000/podman/podman.sock: EOF'; do
  present
  RUN_ENV=(
    "STUB_BUILD_FAIL_STDERR=${msg}"
    "STUB_BUILD_FAIL_RC=125"
  )
  run_bi "${OFF}" --builder local-podman --target core-base
  RUN_ENV=()
  check_rc "runtime-stopped (podman: ${msg:0:45}): exit 125 preserved" 125 "${RC}"
  check_contains "runtime-stopped (podman: ${msg:0:45}): original error visible" "${msg}" "${OUT}"
  check_contains "runtime-stopped (podman: ${msg:0:45}): hint names Podman" "Hint: the container runtime (Podman) appears to have stopped or restarted while building 'core-base'." "${OUT}"
  check_contains "runtime-stopped (podman: ${msg:0:45}): rerun command keeps --builder local-podman" "build-images.sh --builder local-podman --target core-base" "${OUT}"
done

# 4. --continue-on-error still prints the hint for the failed step and continues.
present
RUN_ENV=(
  "STUB_BUILD_FAIL_TARGET=core-base"
  "STUB_BUILD_FAIL_STDERR=ERROR: failed to build: failed to receive status: rpc error: code = Unavailable desc = error reading from server: EOF"
  "STUB_BUILD_FAIL_RC=1"
)
run_bi "${OFF}" --target all --continue-on-error
RUN_ENV=()
check_rc "runtime-stopped (--continue-on-error): exit 1" 1 "${RC}"
check_contains "runtime-stopped (--continue-on-error): hint printed" "Hint: the container runtime (Docker) appears to have stopped or restarted while building 'core-base'." "${OUT}"
check_contains "runtime-stopped (--continue-on-error): continued to later steps" "Error: step 'core-base' failed (exit 1). Continuing..." "${OUT}"
check_contains "runtime-stopped (--continue-on-error): summary lists failed step" "  - core-base" "${OUT}"

# 5. Unrelated build failures MUST NOT trigger the runtime-stopped hint.
for msg in \
  'ERROR: failed to solve: process "/bin/sh -c apt-get install -y missing" did not complete successfully: exit code: 100' \
  'ERROR: failed to solve: ghcr.io/org/scion-base:latest: failed to resolve source metadata: 401 Unauthorized' \
  '#7 12.34 curl: (56) Recv failure: Connection reset by peer
#7 12.34 gzip: stdin: unexpected EOF
ERROR: failed to solve: process "/bin/sh -c curl -fsSL https://example.com/foo.tgz | tar xz" did not complete successfully: exit code: 1' \
  'ERROR: failed to solve: received unexpected HTTP status: 503 Service Unavailable'; do
  present
  RUN_ENV=(
    "STUB_BUILD_FAIL_STDERR=${msg}"
    "STUB_BUILD_FAIL_RC=7"
  )
  run_bi "${OFF}" --target core-base
  RUN_ENV=()
  check_rc "unrelated failure (docker: ${msg:0:45}): exit 7 preserved" 7 "${RC}"
  check_contains "unrelated failure (docker: ${msg:0:45}): original error visible" "${msg}" "${OUT}"
  check_not_contains "unrelated failure (docker: ${msg:0:45}): no runtime-stopped hint" "Hint: the container runtime" "${OUT}"
done

# Unrelated Podman failure does not trigger the hint either.
present
RUN_ENV=(
  'STUB_BUILD_FAIL_STDERR=Error: building at STEP "RUN exit 1": while running runtime: exit status 1'
  "STUB_BUILD_FAIL_RC=1"
)
run_bi "${OFF}" --builder local-podman --target core-base
RUN_ENV=()
check_rc "unrelated failure (podman): exit 1 preserved" 1 "${RC}"
check_contains "unrelated failure (podman): original error visible" 'Error: building at STEP "RUN exit 1"' "${OUT}"
check_not_contains "unrelated failure (podman): no runtime-stopped hint" "Hint: the container runtime" "${OUT}"

# 6. Failure under --target thick preserves THICK_BUILD=true in the rerun command.
present
RUN_ENV=(
  "STUB_BUILD_FAIL_TARGET=scion-base"
  "STUB_BUILD_FAIL_STDERR=ERROR: failed to build: failed to receive status: rpc error: code = Unavailable desc = error reading from server: EOF"
  "STUB_BUILD_FAIL_RC=42"
)
run_bi "${OFF}" --target thick --tag v1.2.3
RUN_ENV=()
check_rc "runtime-stopped (--target thick): exit status preserved" 42 "${RC}"
check_contains "runtime-stopped (--target thick): hint mentions Docker and step" "Hint: the container runtime (Docker) appears to have stopped or restarted while building 'scion-base'." "${OUT}"
check_contains "runtime-stopped (--target thick): rerun command preserves THICK_BUILD=true" "THICK_BUILD=true ${OFF}/image-build/scripts/build-images.sh --target scion-base --tag v1.2.3" "${OUT}"
check_not_contains "runtime-stopped (--target thick): rerun command omits OMNI_BUILD" "OMNI_BUILD=true" "${OUT}"

# 7. Failure under --target omni preserves THICK_BUILD=true OMNI_BUILD=true in the rerun command.
present "local:scion-base:v1.2.3" "local:scion-base:${SHA}"
RUN_ENV=(
  "STUB_BUILD_FAIL_TARGET=scion-codex"
  "STUB_BUILD_FAIL_STDERR=ERROR: failed to build: failed to receive status: rpc error: code = Unavailable desc = error reading from server: EOF"
  "STUB_BUILD_FAIL_RC=42"
)
run_bi "${OFF}" --target omni --tag v1.2.3
RUN_ENV=()
check_rc "runtime-stopped (--target omni): exit status preserved" 42 "${RC}"
check_contains "runtime-stopped (--target omni): hint mentions Docker and step" "Hint: the container runtime (Docker) appears to have stopped or restarted while building 'scion-codex'." "${OUT}"
check_contains "runtime-stopped (--target omni): rerun command preserves THICK_BUILD=true OMNI_BUILD=true" "THICK_BUILD=true OMNI_BUILD=true ${OFF}/image-build/scripts/build-images.sh --target scion-codex --tag v1.2.3" "${OUT}"

# 8. Helper FD 3 is closed inside the builder_build subshell (not leaked to docker/podman).
present
RUN_ENV=("STUB_CHECK_FD3_CLOSED=1")
run_bi "${OFF}" --target core-base
RUN_ENV=()
check_rc "fd3 closed: docker build succeeds without inherited fd 3" 0 "${RC}"
check_contains "fd3 closed: normal stdout preserved" "Done." "${OUT}"

# 9. Step-log temp file is cleaned up on SIGINT and SIGTERM with conventional exit codes.
# Non-interactive background runners (e.g. nohup / '&') start children with
# SIGINT ignored, which survives exec and makes bash's INT trap a no-op.
# Probe GNU coreutils env --default-signal=INT (matching hack/ci/hangwatch.sh)
# so the child restores default SIGINT delivery when supported.
sigreset=(env "--default-signal=INT")
if ! "${sigreset[@]}" true >/dev/null 2>&1; then
  sigreset=()
fi
for sig_case in "INT:130" "TERM:143"; do
  sig_name="${sig_case%%:*}"
  sig_want_rc="${sig_case#*:}"
  sig_tmp="${TMP}/sig-${sig_name}"
  mkdir -p "${sig_tmp}"
  present
  set +e
  # shellcheck disable=SC2016 # inner bash -c expands $$, $1, "$@"
  OUT="$(cd "${TMP}" && ${sigreset[@]+"${sigreset[@]}"} bash -c 'echo "$$" > "$1"; shift; exec "$@"' _ "${sig_tmp}/bi.pid" \
    env -i PATH="${STUBBIN}:${TOOLBIN}" HOME="${TMP}/home" TMPDIR="${sig_tmp}" \
    GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1 GCLOUD_PROJECT=p \
    STUB_CTR_LOG="${TMP}/ctr.log" STUB_PRESENT="${TMP}/present" STUB_ENV_LOG="${TMP}/env.log" \
    STUB_BUILD_SIGNAL="${sig_name}" STUB_BUILD_SIGNAL_PID_FILE="${sig_tmp}/bi.pid" \
    STUB_BUILD_SIGNAL_SEEN_FILE="${sig_tmp}/seen" \
    bash "${OFF}/image-build/scripts/build-images.sh" --target core-base 2>&1)"
  RC=$?
  set -e
  check_rc "step-log cleanup on SIG${sig_name}: exit ${sig_want_rc}" "${sig_want_rc}" "${RC}"
  check_eq "step-log cleanup on SIG${sig_name}: step log existed before signal" "seen" "$(cat "${sig_tmp}/seen" 2>/dev/null || true)"
  leftover="$(find "${sig_tmp}" -maxdepth 1 -name 'build-images-step.*' -print)"
  check_eq "step-log cleanup on SIG${sig_name}: no temp file left behind" "" "${leftover}"
done

# ---------------------------------------------------------------------------
# cloud-build unlisted-images warning (ptone/scion#4565)
# ---------------------------------------------------------------------------

# Separate stdout/stderr helper to verify the warning goes to stderr only.
OUT_STDOUT=""
OUT_STDERR=""
run_bi_split() {
  local repo="$1"
  shift
  : > "${TMP}/ctr.log"
  : > "${TMP}/env.log"
  touch "${TMP}/present"
  set +e
  (
    cd "${TMP}" && env -i PATH="${RUN_PATH:-${STUBBIN}}:${TOOLBIN}" HOME="${TMP}/home" TMPDIR="${TMP}" \
      GIT_CONFIG_GLOBAL=/dev/null GIT_CONFIG_NOSYSTEM=1 GCLOUD_PROJECT=p \
      STUB_CTR_LOG="${TMP}/ctr.log" STUB_PRESENT="${TMP}/present" STUB_ENV_LOG="${TMP}/env.log" \
      ${RUN_ENV[@]+"${RUN_ENV[@]}"} \
      bash "${repo}/image-build/scripts/build-images.sh" "$@"
  ) >"${TMP}/split.out" 2>"${TMP}/split.err"
  RC=$?
  set -e
  OUT_STDOUT="$(cat "${TMP}/split.out")"
  OUT_STDERR="$(cat "${TMP}/split.err")"
}

# 1. Extra images in config warn on stderr (non-fatal, stdout unchanged).
present
run_bi_split "${OFF}" --builder cloud-build --target thick-prep --registry reg.example/p --dry-run
check_rc "unlisted-images: cloud-build thick-prep exit 0" 0 "${RC}"
check_contains "unlisted-images: thick-prep warns on stderr" "Warning: image-build/cloudbuild-thick.yaml for --target thick-prep also builds image(s) not in the per-image step list:" "${OUT_STDERR}"
check_contains "unlisted-images: thick-prep names scion-base" "scion-base" "${OUT_STDERR}"
check_contains "unlisted-images: thick-prep names scion-hub-dev" "scion-hub-dev" "${OUT_STDERR}"
check_not_contains "unlisted-images: thick-prep warning not on stdout" "also builds image(s) not in the per-image step list" "${OUT_STDOUT}"

run_bi_split "${OFF}" --builder cloud-build --target omni --registry reg.example/p --dry-run
check_rc "unlisted-images: cloud-build omni exit 0" 0 "${RC}"
check_contains "unlisted-images: omni warns naming thick-prep and scion-base" "Warning: image-build/cloudbuild-omni.yaml for --target omni also builds image(s) not in the per-image step list: thick-prep scion-base" "${OUT_STDERR}"
check_not_contains "unlisted-images: omni warning not on stdout" "also builds image(s) not in the per-image step list" "${OUT_STDOUT}"

run_bi_split "${OFF}" --builder cloud-build --target all --registry reg.example/p --dry-run
check_rc "unlisted-images: cloud-build all exit 0" 0 "${RC}"
check_contains "unlisted-images: all warns naming scion-trajectory-converter" "scion-trajectory-converter" "${OUT_STDERR}"
check_not_contains "unlisted-images: all warning not on stdout" "also builds image(s) not in the per-image step list" "${OUT_STDOUT}"

# 2. Matching lists do NOT warn.
for cb_match_target in core-base scion-base hub trajectory-converter scion-claude; do
  run_bi_split "${OFF}" --builder cloud-build --target "${cb_match_target}" --registry reg.example/p --dry-run --allow-stale-base
  check_rc "unlisted-images: cloud-build ${cb_match_target} exit 0" 0 "${RC}"
  check_not_contains "unlisted-images: cloud-build ${cb_match_target} no unlisted warning" "also builds image(s) not in the per-image step list" "${OUT_STDERR}"
done

# 3. Non-cloud-build builders are unaffected.
run_bi_split "${OFF}" --builder local-docker --target thick-prep --dry-run
check_rc "unlisted-images: local-docker thick-prep exit 0" 0 "${RC}"
check_not_contains "unlisted-images: local-docker thick-prep no unlisted warning" "also builds image(s) not in the per-image step list" "${OUT_STDERR}"

run_bi_split "${OFF}" --builder local-podman --target thick-prep --dry-run
check_rc "unlisted-images: local-podman thick-prep exit 0" 0 "${RC}"
check_not_contains "unlisted-images: local-podman thick-prep no unlisted warning" "also builds image(s) not in the per-image step list" "${OUT_STDERR}"

# 4. Robust YAML parsing: handles zero-indented steps, double/unquoted scalars,
#    block and multi-line flow args, --tag= form, comments, non-build -t, and
#    BASE_IMAGE reads without false positives.
CB_FMT="${TMP}/cb-fmt"
cp -R "${OFF}" "${CB_FMT}"
cat > "${CB_FMT}/image-build/cloudbuild-core-base.yaml" <<'YAML'
steps:
- name: "gcr.io/cloud-builders/gcloud"
  id: verify-registry # unquoted id with comment
  args: ["compute", "instances", "list", "-t", "not-an-image"]

- name: "gcr.io/cloud-builders/docker"
  id: "build-core-base"
  args:
    - "buildx"
    - "build"
    - "--build-arg"
    - "BASE_IMAGE=$_REGISTRY/read-only-base:$_TAG"
    # - '-t'
    # - '$_REGISTRY/commented-out:$_TAG'
    - '-t' # inline comment
    - '$_REGISTRY/core-base:$_TAG'
    - '.'

- name: gcr.io/cloud-builders/docker
  id: prep-step # id does not start with build-
  args:
    - build
    - --tag=$_REGISTRY/prep-extra:$_TAG
    - .

- name: 'gcr.io/cloud-builders/docker'
  id: 'flow-step'
  args: [
    'buildx', 'build', # comment in flow args
    '-t', "$_REGISTRY/extra-flow:$_SHORT_SHA",
    '-t', "$_REGISTRY/extra-flow:$_TAG",
    '.'
  ]

substitutions:
  _REGISTRY: 'us-central1-docker.pkg.dev/${PROJECT_ID}/public-docker'
  _TAG: 'latest'
YAML
run_bi_split "${CB_FMT}" --builder cloud-build --target core-base --registry reg.example/p --dry-run
check_rc "unlisted-images: formatted YAML exit 0" 0 "${RC}"
check_contains "unlisted-images: formatted YAML warns with exact extra images" "Warning: image-build/cloudbuild-core-base.yaml for --target core-base also builds image(s) not in the per-image step list: prep-extra extra-flow" "${OUT_STDERR}"
check_not_contains "unlisted-images: formatted YAML ignores BASE_IMAGE read" "read-only-base" "${OUT_STDERR}"
check_not_contains "unlisted-images: formatted YAML ignores commented-out tag" "commented-out" "${OUT_STDERR}"
check_not_contains "unlisted-images: formatted YAML ignores non-build -t" "not-an-image" "${OUT_STDERR}"

echo ""
echo "${PASSES} passed, ${FAILS} failed"
[ "${FAILS}" -eq 0 ]
