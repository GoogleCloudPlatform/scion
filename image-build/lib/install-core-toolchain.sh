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
#
# install-core-toolchain.sh — bring an arbitrary Linux base up to the state that
# scion-base expects (see verify-base-contract.sh for the contract itself).
#
# WHY A SCRIPT AND NOT TWO DOCKERFILES
#
# scion-base is built on core-base (Debian, from scratch) or on thick-prep
# (Google Cloud Workstations, Ubuntu, already full of tooling). Those two
# started as independent recipes, drifted, and the drift was invisible: the
# thick chain shipped git 2.43 against a hard 2.47 requirement for as long as
# nobody looked. One script run by both chains makes drift impossible to
# express — there is only one recipe.
#
# RECONCILE, DON'T INSTALL
#
# Every step asks what the base already provides before doing anything:
#
#   * Present and adequate -> leave it alone. The Cloud Workstations base
#     already ships gcloud, kubectl and Go; reinstalling them wastes build time
#     and leaves two copies at different paths for PATH order to arbitrate.
#   * Present but too old  -> replace it, and say so.
#   * Absent               -> install it.
#
# Versions are floors, never equality. These base images are used for far more
# than building scion, so a base that ships a NEWER Go than go.mod declares is
# fine and is deliberately left alone: Go builds a module whose `go` directive
# is older without complaint, and pinning the image down to go.mod would
# degrade every other consumer of the image to serve one of them.
#
# CAPABILITY DETECTION, NOT DISTRO DETECTION
#
# Where the two bases differ (chromium has no apt candidate on Ubuntu) the test
# is for the capability — "does apt offer this package?" — not for the distro
# name. A third base then works without a third branch.
#
# Usage: install-core-toolchain.sh <step> [args]
# Steps are invoked individually by the Dockerfiles rather than via `all` so
# each remains its own cacheable layer.

set -euo pipefail

export DEBIAN_FRONTEND=noninteractive

KEYRING=/usr/share/keyrings/cloud.google.gpg

log() { printf '[toolchain] %s\n' "$*"; }
skip() { printf '[toolchain] skip: %s\n' "$*"; }

# ver_ge <have> <want> — true when <have> >= <want>, numeric-aware.
ver_ge() {
  [ "$(printf '%s\n%s\n' "$2" "$1" | sort -V | head -n1)" = "$2" ]
}

deb_arch() { dpkg --print-architecture; }

# probe_version <cmd> [args...] — print the first line of a tool's version
# output, or nothing if the tool is broken. Never fails, so it is safe under
# `set -euo pipefail`: a binary that exists but cannot run (wrong architecture,
# missing shared library, truncated download) must read as "not usably
# installed" and lead to a reinstall, not abort the build in a version probe.
probe_version() {
  local out
  out="$("$@" 2>/dev/null)" || out=""
  printf '%s\n' "${out%%$'\n'*}"
}

# verify_installed <tool> <expected-path> <expected-version> <version-cmd...>
#
# Post-install check: the tool that PATH resolves is the one just installed,
# and it reports the pinned version. Without it, another copy earlier on PATH
# (left by the base image) would silently win over the one this step put down.
# <version-cmd...> prints the bare version of the binary at <expected-path>;
# it is run through probe_version, so a broken install reads as empty.
verify_installed() {
  local tool="$1" want_path="$2" want_ver="$3"
  shift 3
  local got_path got_ver
  got_path="$(command -v "$tool" 2>/dev/null || true)"
  got_ver="$(probe_version "$@")"
  if [ "$got_path" != "$want_path" ]; then
    echo "FAIL: $tool resolves to '${got_path:-<not on PATH>}' after installing $want_ver to $want_path." >&2
    echo "      Another copy is earlier on PATH; remove it or reorder PATH." >&2
    exit 1
  fi
  if [ "$got_ver" != "$want_ver" ]; then
    echo "FAIL: $want_path reports version '${got_ver:-<none: the binary does not run>}', expected $want_ver." >&2
    exit 1
  fi
  log "verified $tool $want_ver at $want_path"
}

# Two different questions get asked about apt packages here, they have two
# different answers, and using one helper for both produced a bug in each
# direction during development. Keep them separate and named for what they ask.

# apt_installable <package> — will `apt-get install <package>` succeed?
#
# Asks apt's own resolver, which is the only thing that agrees with the install
# by construction. `apt-cache policy` does not: trixie's `dnsutils` is a pure
# virtual package provided solely by bind9-dnsutils, so policy reports
# "Candidate: (none)" while `apt-get install dnsutils` installs it happily. Use
# this when the question is literally "can I install this name".
apt_installable() {
  apt-get install -s --no-install-recommends "$1" >/dev/null 2>&1
}

# apt_ships_real_package <package> — is there a concrete package of exactly this
# name with an installation candidate?
#
# Use this when the package *name* is standing in for "this distro ships this
# software itself", because virtual names must answer no. Ubuntu's `chromium`
# is the case in point: it is a virtual name satisfied by `chromium-browser`, a
# transitional shim whose actual payload is a snap. apt_installable says yes,
# apt reports a successful install, and no `chromium` binary ever appears —
# so asking the installable question there silently produces a browserless
# image. Debian, which ships a real chromium deb, must still answer yes.
apt_ships_real_package() {
  apt-cache policy "$1" 2>/dev/null | awk '/Candidate:/ {print $2}' | grep -qv '(none)'
}

ensure_google_keyring() {
  [ -s "$KEYRING" ] && return 0
  log "installing Google apt signing key"
  apt-get update -qq
  apt-get install -y --no-install-recommends ca-certificates curl gnupg >/dev/null
  curl -fsSL https://packages.cloud.google.com/apt/doc/apt-key.gpg | gpg --dearmor -o "$KEYRING"
}

# ---------------------------------------------------------------------------

# The package set shared by every scion base. chromium is deliberately absent —
# it is the one package whose availability differs between the two bases, and
# it gets its own step so that difference is visible rather than buried in a
# 30-line install list that fails as a unit.
#
# tzdata is listed explicitly even though python3 pulls it in on the current
# suites (libpython3.x-stdlib depends on it): a configured agent TZ only takes
# effect if /usr/share/zoneinfo exists, and glibc silently treats an unknown
# zone as UTC, so losing it to a dependency change would fail without a trace.
#
# ffmpeg backs Playwright video recording (VP8/VP9 WebM) and post-processing
# (MP4/GIF/voice-over) without a runtime download (step_playwright_ffmpeg wires
# Playwright's browser registry to it). Its codec graph largely overlaps
# chromium and playwright-deps, so --no-install-recommends adds ~3 MiB on
# core-base.
#
# The shellcheck linter checks shell scripts locally in agent containers
# (matching CI's shellcheck job) without rootless downloads or CI round-trips;
# it adds 0 new transitive dependencies on Debian trixie (~34 MiB installed on
# amd64).
COMMON_PACKAGES="
  tmux ca-certificates libexpat1 zlib1g python3 python3-venv make g++ man-db
  curl wget dnsutils less jq bc unzip rsync ripgrep procps psmisc lsof socat
  sudo fzf zsh gnupg2 iptables ipset iproute2 aggregate nano vim openssh-client
  lsb-release dbus-x11 gnome-keyring libsecret-1-0 libsecret-tools tzdata
  ffmpeg shellcheck
"

step_apt_common() {
  ensure_apt_updated
  # libcurl4t64 on suites that did the 64-bit time_t transition (noble, trixie),
  # libcurl4 elsewhere. The vendored git's HTTPS helper links against
  # libcurl.so.4; without it git-remote-https dies at load time with
  # "error while loading shared libraries: libcurl.so.4".
  local curl_pkg=libcurl4t64
  apt_installable libcurl4t64 || curl_pkg=libcurl4

  # Pre-flight. Without it, one unavailable package fails the whole apt-get with
  # a message that does not obviously name the culprit — which is exactly how
  # chromium-on-Ubuntu presents. Simulate the set in one shot (cheap, and the
  # normal case), and only fall back to the per-package loop to name names.
  # shellcheck disable=SC2086
  if ! apt-get install -s --no-install-recommends $COMMON_PACKAGES "$curl_pkg" >/dev/null 2>&1; then
    local missing=""
    local p
    for p in $COMMON_PACKAGES $curl_pkg; do
      apt_installable "$p" || missing="$missing $p"
    done
    . /etc/os-release
    echo "FAIL: apt cannot install these on ${ID} ${VERSION_CODENAME}:${missing:- (set resolves individually but not together)}" >&2
    echo "      Either the suite lacks them (enable the component), they were" >&2
    echo "      renamed between suites, or they need a dedicated step here with" >&2
    echo "      a capability test — as chromium and libcurl4t64 do." >&2
    exit 1
  fi

  log "installing common packages"
  # shellcheck disable=SC2086
  apt-get install -y --no-install-recommends $COMMON_PACKAGES "$curl_pkg"
  apt_cleanup
}

# chromium. On Debian it is a real apt package. On Ubuntu it is snap-only, so we
# install Google Chrome from Google's own apt repository and put it on PATH
# under the name chromium. The hub test
# TestSuspendedPage_HeadlessBrowser_ZeroFanOut
# (pkg/hub/suspended_page_browser_test.go) needs a headless browser: it looks
# for chromium, then google-chrome, and skips if neither is found. The chromium
# name on PATH is kept as part of the base-image contract, for templates that
# run a service called chromium.
#
# The apt route is both predicted and verified, and both halves earn their keep:
#   * predicted, so that Ubuntu's `chromium` virtual name — a shim that depends
#     on snapd — is never installed at all;
#   * verified, because the whole point of this file is to stop trusting that a
#     thing happened. `apt-get install` exiting 0 is not evidence that a browser
#     exists. Falling back on the postcondition means a future suite that
#     invents a new flavour of transitional package still yields a working
#     image instead of a silently browserless one.
step_chromium() {
  if command -v chromium >/dev/null 2>&1; then
    skip "chromium already present ($(command -v chromium))"
    return 0
  fi
  ensure_apt_updated

  if apt_ships_real_package chromium; then
    log "installing chromium from apt"
    apt-get install -y --no-install-recommends chromium
    if command -v chromium >/dev/null 2>&1; then
      apt_cleanup
      return 0
    fi
    log "apt reported success but produced no chromium binary; falling back"
    apt-get purge -y chromium >/dev/null 2>&1 || true
    apt-get autoremove -y >/dev/null 2>&1 || true
    ensure_apt_updated
  fi

  log "no usable chromium from apt; installing google-chrome-stable instead"
  apt-get install -y --no-install-recommends ca-certificates curl gnupg >/dev/null
  curl -fsSL https://dl.google.com/linux/linux_signing_key.pub |
    gpg --dearmor -o /usr/share/keyrings/google-chrome.gpg
  echo "deb [arch=$(deb_arch) signed-by=/usr/share/keyrings/google-chrome.gpg] https://dl.google.com/linux/chrome/deb/ stable main" \
    >/etc/apt/sources.list.d/google-chrome.list
  apt-get update -qq
  apt-get install -y --no-install-recommends google-chrome-stable
  ln -sf /usr/bin/google-chrome-stable /usr/bin/chromium
  apt_cleanup
}

# Playwright WebKit and Firefox system libraries. Agents run as non-root and
# cannot apt-install, so `npx playwright install webkit firefox` only yields a
# browser that starts if the libraries are already in the image. The browsers
# themselves are not baked in: their revision follows each project's own
# Playwright version.
#
# This step deliberately keys on the distro release, unlike the capability
# tests elsewhere in this file: the list is Playwright's own, and Playwright
# publishes it per release. A suite with no list here is skipped, so a base
# without one (thick-prep's Ubuntu) is left unchanged rather than half-served.
#
# Derived from npm playwright-core@1.62.1 (webkit revision 2336, firefox 1538),
# lib/coreBundle.js, the bundled
# packages/playwright-core/src/server/registry/nativeDeps.ts entries
# deps["debian13-x64"].tools + .webkit + .firefox, de-duplicated in that order.
# deps["debian13-arm64"] reuses the same arrays. "tools" is included because
# `playwright install-deps <browser>` always adds that group. Regenerate from
# the published package (no docker or apt needed), then apply the libasound2
# rename below and update the version named above:
#   npm pack playwright-core@<version> && tar xzf playwright-core-<version>.tgz
#   node -e 'const s=require("fs").readFileSync(process.argv[1],"utf8");
#     const b=s.slice(s.indexOf("\"debian13-x64\": {"));
#     const g=k=>JSON.parse(b.match(new RegExp(k+": (\\[[^\\]]*\\])"))[1]);
#     console.log([...new Set(["tools","webkit","firefox"].flatMap(g))].join(" "))' \
#     package/lib/coreBundle.js
# (`install-deps --dry-run` is not a substitute: it prints only the packages
# missing on the host it runs on, after apt's transitive resolution.)
#
# One divergence from Playwright's list: it names libasound2 (firefox group),
# which trixie no longer ships as a real package; libasound2t64 replaces it.
# It is listed here by its real name instead of relying on apt's choice of a
# provider for the virtual name.
PLAYWRIGHT_DEPS_DEBIAN13="
  xvfb fonts-noto-color-emoji fonts-unifont libfontconfig1 libfreetype6
  xfonts-scalable fonts-liberation fonts-ipafont-gothic fonts-wqy-zenhei
  fonts-tlwg-loma-otf fonts-freefont-ttf
  libsoup-3.0-0 gstreamer1.0-libav gstreamer1.0-plugins-bad
  gstreamer1.0-plugins-base gstreamer1.0-plugins-good libatk-bridge2.0-0t64
  libatk1.0-0t64 libcairo2 libdbus-1-3 libdrm2 libegl1 libenchant-2-2
  libepoxy0 libevdev2 libgbm1 libgdk-pixbuf-2.0-0 libgles2 libglib2.0-0t64
  libglx0 libgstreamer-gl1.0-0 libgstreamer-plugins-base1.0-0
  libgstreamer1.0-0 libgtk-4-1 libgudev-1.0-0 libharfbuzz-icu0 libharfbuzz0b
  libhyphen0 libicu76 libjpeg62-turbo liblcms2-2 libmanette-0.2-0 libnotify4
  libopengl0 libopenjp2-7 libopus0 libpango-1.0-0 libpng16-16t64 libproxy1v5
  libsecret-1-0 libwayland-client0 libwayland-egl1 libwayland-server0 libwebp7
  libwebpdemux2 libwoff1 libx11-6 libxcomposite1 libxdamage1 libxkbcommon0
  libxml2 libxslt1.1 libatomic1 libevent-2.1-7t64 libavif16
  libasound2t64 libavcodec61 libcairo-gobject2 libdbus-glib-1-2
  libgtk-3-0t64 libpangocairo-1.0-0 libx11-xcb1 libxcb-shm0 libxcb1
  libxcursor1 libxext6 libxfixes3 libxi6 libxrandr2 libxrender1 libxtst6
"

# Overridable so the hermetic test can present a different distro.
OS_RELEASE_FILE="${OS_RELEASE_FILE:-/etc/os-release}"

# playwright_deps_for_os — print the package list for this distro release, or
# nothing when there is none. verify-base-contract.sh keys its sentinel check
# on the same ID/VERSION_ID pair; keep the two in step.
playwright_deps_for_os() {
  local id version_id
  # shellcheck source=/dev/null
  id="$(. "$OS_RELEASE_FILE" 2>/dev/null && printf '%s' "${ID:-}")" || id=""
  # shellcheck source=/dev/null
  version_id="$(. "$OS_RELEASE_FILE" 2>/dev/null && printf '%s' "${VERSION_ID:-}")" || version_id=""
  case "${id}${version_id}" in
  debian13) printf '%s\n' "$PLAYWRIGHT_DEPS_DEBIAN13" ;;
  esac
}

step_playwright_deps() {
  local pkgs
  pkgs="$(playwright_deps_for_os)"
  if [ -z "${pkgs//[[:space:]]/}" ]; then
    local pretty
    # shellcheck source=/dev/null
    pretty="$(. "$OS_RELEASE_FILE" 2>/dev/null && printf '%s' "${PRETTY_NAME:-unknown}")" || pretty=unknown
    skip "no Playwright WebKit/Firefox library list for ${pretty:-unknown}"
    return 0
  fi
  ensure_apt_updated

  # Same pre-flight as apt-common: a package renamed between suites fails the
  # build with its name, not as an anonymous resolver error.
  # shellcheck disable=SC2086
  if ! apt-get install -s --no-install-recommends $pkgs >/dev/null 2>&1; then
    local missing="" p
    for p in $pkgs; do
      apt_installable "$p" || missing="$missing $p"
    done
    echo "FAIL: apt cannot install these Playwright libraries:${missing:- (set resolves individually but not together)}" >&2
    echo "      Regenerate the list from the Playwright version named above step_playwright_deps." >&2
    exit 1
  fi

  log "installing Playwright WebKit and Firefox system libraries"
  # shellcheck disable=SC2086
  apt-get install -y --no-install-recommends $pkgs
  apt_cleanup
}

# Go. Floor, not pin: a base shipping something newer keeps it. Only install
# when Go is absent or older than the floor.
step_go() {
  local min="${1:?usage: go <min-version> <pin-version>}"
  local pin="${2:?usage: go <min-version> <pin-version>}"

  if command -v go >/dev/null 2>&1; then
    local have
    have="$(go_version_of go)"
    if [ -n "$have" ] && ver_ge "$have" "$min"; then
      skip "go $have already satisfies the >= $min floor (not downgrading to $pin)"
      return 0
    fi
    if [ -n "$have" ]; then
      log "go $have is below the $min floor; installing $pin"
    else
      log "go at $(command -v go) does not run; installing $pin"
    fi
  else
    log "go absent; installing $pin"
  fi

  local go_arch
  case "$(deb_arch)" in
  amd64) go_arch=linux-amd64 ;;
  arm64) go_arch=linux-arm64 ;;
  *)
    echo "FAIL: unsupported architecture $(deb_arch) for the Go toolchain" >&2
    exit 1
    ;;
  esac
  curl -fsSL "https://go.dev/dl/go${pin}.${go_arch}.tar.gz" -o /tmp/go.tar.gz
  rm -rf /usr/local/go
  tar -C /usr/local -xzf /tmp/go.tar.gz
  rm -f /tmp/go.tar.gz

  # The Dockerfiles put /usr/local/go/bin on PATH with an ENV line that comes
  # after this step (core-base), so check with it prepended, as it will be in
  # the finished image.
  PATH="/usr/local/go/bin:$PATH" verify_installed go /usr/local/go/bin/go "$pin" go_version_of /usr/local/go/bin/go
}

# go_version_of <go binary> — "1.26.1" from `go version`, or nothing if the
# binary does not run.
go_version_of() {
  probe_version "$1" version | awk '{print $3}' | sed 's/^go//'
}

step_gcsfuse() {
  if command -v gcsfuse >/dev/null 2>&1; then
    skip "gcsfuse already present"
    return 0
  fi
  ensure_google_keyring
  # The repo component is derived from the suite codename (gcsfuse-trixie,
  # gcsfuse-noble, ...). Verified to exist for both bases in use.
  . /etc/os-release
  log "adding gcsfuse-${VERSION_CODENAME} repository"
  echo "deb [signed-by=${KEYRING}] https://packages.cloud.google.com/apt gcsfuse-${VERSION_CODENAME} main" \
    >/etc/apt/sources.list.d/gcsfuse.list
  apt-get update -qq
  if ! apt_installable gcsfuse; then
    echo "FAIL: gcsfuse has no candidate in gcsfuse-${VERSION_CODENAME}." >&2
    echo "      That suite likely does not exist yet for this base." >&2
    exit 1
  fi
  apt-get install -y --no-install-recommends gcsfuse
  apt_cleanup
}

# Overridable so hermetic tests can verify repo setup without root.
GOOGLE_CLOUD_SDK_LIST="${GOOGLE_CLOUD_SDK_LIST:-/etc/apt/sources.list.d/google-cloud-sdk.list}"

# ensure_google_cloud_sdk_repo <pkg...> — make sure apt can resolve the
# requested Google Cloud SDK packages. If the base image already configured
# the cloud-sdk apt source (under any filename or deb822 .sources file),
# reuse it instead of writing a second entry that could conflict on Signed-By.
ensure_google_cloud_sdk_repo() {
  ensure_apt_updated
  if apt-get install -s --no-install-recommends "$@" >/dev/null 2>&1; then
    return 0
  fi
  ensure_google_keyring
  echo "deb [signed-by=${KEYRING}] https://packages.cloud.google.com/apt cloud-sdk main" \
    >"$GOOGLE_CLOUD_SDK_LIST"
  apt-get update -qq
}

# Reconcile both gcloud and gke-gcloud-auth-plugin independently: bases such as
# Cloud Workstations (thick-prep) already ship /usr/bin/gcloud without
# gke-gcloud-auth-plugin, so skipping google-cloud-cli must not skip the auth
# plugin that GKE 1.26+ kubeconfigs require.
step_gcloud() {
  local pkgs=()
  if command -v gcloud >/dev/null 2>&1; then
    skip "gcloud already present ($(command -v gcloud)) — not installing a second copy"
  else
    pkgs+=(google-cloud-cli)
  fi

  if command -v gke-gcloud-auth-plugin >/dev/null 2>&1; then
    skip "gke-gcloud-auth-plugin already present ($(command -v gke-gcloud-auth-plugin))"
  else
    pkgs+=(google-cloud-cli-gke-gcloud-auth-plugin)
  fi

  if [ "${#pkgs[@]}" -eq 0 ]; then
    return 0
  fi

  ensure_google_cloud_sdk_repo "${pkgs[@]}"
  log "installing ${pkgs[*]}"
  apt-get install -y --no-install-recommends "${pkgs[@]}"
  apt_cleanup
}

step_kubectl() {
  if [ -n "${KUBECTL_VERSION:-}${KUBECTL_SHA256_AMD64:-}${KUBECTL_SHA256_ARM64:-}" ]; then
    local want="${KUBECTL_VERSION:-}" sha
    case "$(deb_arch)" in
    amd64) sha="${KUBECTL_SHA256_AMD64:-}" ;;
    arm64) sha="${KUBECTL_SHA256_ARM64:-}" ;;
    *) echo "FAIL: unsupported architecture for pinned kubectl" >&2; return 1 ;;
    esac
    install_pinned_tool kubectl "$want" "$sha" \
      "https://dl.k8s.io/release/v${want}/bin/linux/$(deb_arch)/kubectl" ""
    return
  fi
  if command -v kubectl >/dev/null 2>&1; then
    skip "kubectl already present ($(command -v kubectl))"
    return 0
  fi
  log "installing kubectl"
  local stable
  stable="$(curl -fsSL https://dl.k8s.io/release/stable.txt)"
  curl -fsSLo /tmp/kubectl "https://dl.k8s.io/release/${stable}/bin/linux/$(deb_arch)/kubectl"
  install -o root -g root -m 0755 /tmp/kubectl /usr/local/bin/kubectl
  rm -f /tmp/kubectl
}

# gh. Installed to /usr/bin/gh, not /usr/local/bin/gh, and that is load-bearing:
# scion-base only installs its GitHub-App-token-injecting wrapper when
# /usr/bin/gh exists (image-build/scion-base/Dockerfile). gh living anywhere
# else means no wrapper and no token, silently.
#
# The tar.gz release is used rather than apt (stale: 2.23.0) or the .deb (leaves
# dpkg in a broken state, because the vendored git is not dpkg-tracked and the
# package depends on git).
step_gh() {
  local want="${1:?usage: gh <version>}"
  if command -v gh >/dev/null 2>&1; then
    local have
    have="$(gh_version_of gh)"
    if [ -n "$have" ] && ver_ge "$have" "$want"; then
      skip "gh $have already satisfies the >= $want floor"
      # Still enforce the path contract even when we keep the existing binary.
      [ -x /usr/bin/gh ] || ln -sf "$(command -v gh)" /usr/bin/gh
      return 0
    fi
    if [ -n "$have" ]; then
      log "gh $have is below $want; replacing"
    else
      log "gh at $(command -v gh) does not run; replacing"
    fi
  fi
  log "installing gh $want"
  local arch tarball
  arch="$(deb_arch)"
  tarball="gh_${want}_linux_${arch}"
  curl -fsSL "https://github.com/cli/cli/releases/download/v${want}/${tarball}.tar.gz" -o /tmp/gh.tar.gz
  tar -xzf /tmp/gh.tar.gz -C /tmp
  install -o root -g root -m 0755 "/tmp/${tarball}/bin/gh" /usr/bin/gh
  rm -rf /tmp/gh.tar.gz "/tmp/${tarball}"
  verify_installed gh /usr/bin/gh "$want" gh_version_of /usr/bin/gh
}

# gh_version_of <gh binary> — "2.100.0" from `gh --version`, or nothing if the
# binary does not run.
gh_version_of() {
  probe_version "$1" --version | awk '{print $3}'
}

# helm. An exact pin with a checksum per architecture, not a floor: chart work
# (deploy/helm/scion-hub) regenerates golden output, and two helm versions can
# render different manifests. Keep the version in step with chart CI
# (.github/workflows/chart-ci.yml). The sha256 values are the tarball checksums
# published at https://get.helm.sh/helm-v<ver>-linux-<arch>.tar.gz.sha256sum.
step_helm() {
  local want="${1:?usage: helm <version> <sha256-amd64> <sha256-arm64>}"
  local sha_amd64="${2:?usage: helm <version> <sha256-amd64> <sha256-arm64>}"
  local sha_arm64="${3:?usage: helm <version> <sha256-amd64> <sha256-arm64>}"
  want="${want#v}"

  if command -v helm >/dev/null 2>&1; then
    local have
    have="$(helm_version_of helm)"
    if [ "$have" = "$want" ]; then
      skip "helm $have already present ($(command -v helm))"
      return 0
    fi
    if [ -n "$have" ]; then
      log "helm $have is not the pinned $want; installing $want to /usr/local/bin"
    else
      log "helm at $(command -v helm) does not run; installing $want to /usr/local/bin"
    fi
  fi

  local arch sha tarball
  arch="$(deb_arch)"
  case "$arch" in
  amd64) sha="$sha_amd64" ;;
  arm64) sha="$sha_arm64" ;;
  *)
    echo "FAIL: unsupported architecture $arch for helm" >&2
    exit 1
    ;;
  esac
  tarball="helm-v${want}-linux-${arch}.tar.gz"
  log "installing helm $want"
  curl -fsSL "https://get.helm.sh/${tarball}" -o /tmp/helm.tar.gz
  if ! echo "${sha}  /tmp/helm.tar.gz" | sha256sum -c - >/dev/null; then
    echo "FAIL: sha256 mismatch for ${tarball}" >&2
    echo "      expected ${sha}" >&2
    echo "      got      $(sha256sum /tmp/helm.tar.gz | awk '{print $1}')" >&2
    rm -f /tmp/helm.tar.gz
    exit 1
  fi
  tar -xzf /tmp/helm.tar.gz -C /tmp
  install -o root -g root -m 0755 "/tmp/linux-${arch}/helm" /usr/local/bin/helm
  rm -rf /tmp/helm.tar.gz "/tmp/linux-${arch}"
  verify_installed helm /usr/local/bin/helm "$want" helm_version_of /usr/local/bin/helm
}

# helm_version_of <helm binary> — "3.17.3" from `helm version`, or nothing if
# the binary does not run.
helm_version_of() {
  probe_version "$1" version --template '{{.Version}}' | sed 's/^v//'
}

step_golangci_lint() {
  if [ -n "${GOLANGCI_LINT_VERSION:-}${GOLANGCI_LINT_SHA256_AMD64:-}${GOLANGCI_LINT_SHA256_ARM64:-}" ]; then
    local want="${GOLANGCI_LINT_VERSION:-}" sha arch
    arch="$(deb_arch)"
    case "$arch" in
    amd64) sha="${GOLANGCI_LINT_SHA256_AMD64:-}" ;;
    arm64) sha="${GOLANGCI_LINT_SHA256_ARM64:-}" ;;
    *) echo "FAIL: unsupported architecture for pinned golangci-lint" >&2; return 1 ;;
    esac
    install_pinned_tool golangci-lint "$want" "$sha" \
      "https://github.com/golangci/golangci-lint/releases/download/v${want}/golangci-lint-${want}-linux-${arch}.tar.gz" \
      "golangci-lint-${want}-linux-${arch}/golangci-lint"
    return
  fi
  if command -v golangci-lint >/dev/null 2>&1; then
    skip "golangci-lint already present"
    return 0
  fi
  log "installing golangci-lint"
  curl -sSfL https://raw.githubusercontent.com/golangci/golangci-lint/HEAD/install.sh |
    sh -s -- -b /usr/local/bin
}

# Optional manifest-derived pins are exact, even if another version is present.
install_pinned_tool() {
  local name="$1" want="$2" sha="$3" url="$4" member="$5" download_dir source
  if [[ ! "$want" =~ ^[0-9]+\.[0-9]+\.[0-9]+$ ]] || [[ ! "$sha" =~ ^[a-f0-9]{64}$ ]]; then
    echo "FAIL: pinned $name requires a concrete version and architecture SHA256" >&2
    return 1
  fi
  download_dir="$(mktemp -d)"
  source="$download_dir/download"
  if ! curl -fsSL "$url" -o "$source" ||
    ! printf '%s  %s\n' "$sha" "$source" | sha256sum -c - >/dev/null; then
    echo "FAIL: download or SHA256 verification failed for pinned $name $want" >&2
    rm -r "$download_dir"
    return 1
  fi
  if [ -n "$member" ]; then
    if ! tar -xzf "$source" -C "$download_dir" "$member"; then
      echo "FAIL: extracting pinned $name $want" >&2
      rm -r "$download_dir"
      return 1
    fi
    source="$download_dir/$member"
  fi
  if ! install -o root -g root -m 0755 "$source" "/usr/local/bin/$name"; then
    echo "FAIL: installing pinned $name $want" >&2
    rm -r "$download_dir"
    return 1
  fi
  rm -r "$download_dir"
}

step_npm_global() {
  log "creating npm global prefix"
  mkdir -p /usr/local/share/npm-global
}

# Pinned @playwright/cli version and the Playwright major.minor line it targets.
# @playwright/cli uses its own 0.1.x release series (not Playwright's 1.x.y);
# 0.1.17 is the latest release whose playwright/playwright-core dependency
# tracks the 1.62 line pinned in web/package-lock.json (1.62.1).
# Keep PLAYWRIGHT_CLI_PLAYWRIGHT_MINOR in sync with web/package-lock.json
# (enforced by TestToolchainPlaywrightCLIPin in cmd/toolchain_script_contract_test.go).
PLAYWRIGHT_CLI_VERSION="${PLAYWRIGHT_CLI_VERSION-0.1.17}"
# shellcheck disable=SC2034 # verified against web/package-lock.json by TestToolchainPlaywrightCLIPin
PLAYWRIGHT_CLI_PLAYWRIGHT_MINOR="${PLAYWRIGHT_CLI_PLAYWRIGHT_MINOR-1.62}"

# resolve_playwright_cli_version [ver] — validate and print the pinned
# @playwright/cli semver version. Fails clearly on empty, floating (e.g.
# "latest", "next"), or non-semver values rather than falling back to @latest.
resolve_playwright_cli_version() {
  local ver
  if [ "$#" -gt 0 ]; then
    ver="$1"
  else
    ver="${PLAYWRIGHT_CLI_VERSION:-}"
  fi
  if [ -z "$ver" ]; then
    echo "FAIL: @playwright/cli version is not set (set PLAYWRIGHT_CLI_VERSION to a concrete semver like 0.1.17)." >&2
    return 1
  fi
  if [[ ! "$ver" =~ ^[0-9]+\.[0-9]+\.[0-9]+(-[0-9A-Za-z.-]+)?$ ]]; then
    echo "FAIL: @playwright/cli version '${ver}' must be a concrete semver pin (not a floating tag like 'latest')." >&2
    return 1
  fi
  printf '%s\n' "$ver"
}

# Global npm tooling. NPM_CONFIG_PREFIX must already be exported by the
# Dockerfile (ENV cannot be set from here) or these land in the wrong place.
step_npm_tools() {
  local pw_cli_ver
  if [ "$#" -gt 0 ]; then
    pw_cli_ver="$(resolve_playwright_cli_version "$1")" || return 1
  else
    pw_cli_ver="$(resolve_playwright_cli_version)" || return 1
  fi
  log "installing global npm tooling (@playwright/cli@${pw_cli_ver})"
  npm install -g chrome-devtools-mcp "@playwright/cli@${pw_cli_ver}"
}

# Baseline Playwright ffmpeg registry revisions: covers Playwright 1.40 (1009)
# through 1.66 (1013), including web/package-lock.json (1.62 -> 1011) and
# newer Playwright lines (1.66 -> 1013). step_playwright_ffmpeg also inspects
# the installed @playwright/cli browsers.json so a bumped @playwright/cli
# revision is wired automatically at image-build time.
PLAYWRIGHT_FFMPEG_REVISIONS="1009 1010 1011 1012 1013"

# Seed an immutable 0755 root:root Playwright ffmpeg tree at
# /usr/local/share/scion-playwright-ffmpeg.
#
# Playwright's VideoRecorder does not consult PATH or an ffmpeg-specific env
# var; it resolves <registry>/ffmpeg-<rev>/ffmpeg-linux on both linux-x64 and
# linux-arm64. Agent images intentionally leave PLAYWRIGHT_BROWSERS_PATH unset
# so runtime browser downloads (`npx playwright install webkit firefox`) land in
# the persistent agent home (~/.cache/ms-playwright) rather than the ephemeral
# container layer. Because /home/scion is bind-mounted at container start, the
# image bakes the read-only ffmpeg-<rev> directories here and `sciontool init`
# symlinks them (plus .links/scion-ffmpeg-<rev> GC back-references) into the
# persistent home registry on every container start and resume.
step_playwright_ffmpeg() {
  local ffmpeg_bin ffmpeg_ver
  ffmpeg_bin="$(command -v ffmpeg 2>/dev/null || true)"
  if [ -z "$ffmpeg_bin" ]; then
    echo "FAIL: ffmpeg not found on PATH; run apt-common before playwright-ffmpeg." >&2
    exit 1
  fi
  ffmpeg_ver="$(probe_version "$ffmpeg_bin" -version)"
  if [ -z "$ffmpeg_ver" ]; then
    echo "FAIL: ffmpeg at $ffmpeg_bin does not run ('ffmpeg -version' failed)." >&2
    exit 1
  fi

  local seed_dir="${SCION_PLAYWRIGHT_FFMPEG_SEED_DIR:-/usr/local/share/scion-playwright-ffmpeg}"
  local npm_prefix="${NPM_CONFIG_PREFIX:-/usr/local/share/npm-global}"
  local cli_browsers="${npm_prefix}/lib/node_modules/@playwright/cli/node_modules/playwright-core/browsers.json"

  local extra_revs=""
  if [ -f "$cli_browsers" ]; then
    if command -v jq >/dev/null 2>&1; then
      extra_revs="$(jq -r '.browsers[]? | select(.name == "ffmpeg") | .revision // empty' "$cli_browsers" 2>/dev/null || true)"
    elif command -v node >/dev/null 2>&1; then
      extra_revs="$(node -e '
        const b = require(process.argv[1]).browsers || [];
        for (const x of b) if (x.name === "ffmpeg" && x.revision) console.log(x.revision);
      ' "$cli_browsers" 2>/dev/null || true)"
    fi
  fi

  local unique_revs="" rev
  for rev in $PLAYWRIGHT_FFMPEG_REVISIONS $extra_revs; do
    case "$rev" in
    '' | *[!0-9]*) continue ;;
    esac
    case " $unique_revs " in
    *" $rev "*) ;;
    *) unique_revs="${unique_revs:+$unique_revs }$rev" ;;
    esac
  done

  log "seeding Playwright ffmpeg (${ffmpeg_bin}, revisions: ${unique_revs}) in ${seed_dir}"
  mkdir -p "${seed_dir}"
  chmod 0755 "${seed_dir}"

  local rev_dir
  for rev in $unique_revs; do
    rev_dir="${seed_dir}/ffmpeg-${rev}"
    mkdir -p "$rev_dir"
    chmod 0755 "$rev_dir"
    ln -sf "$ffmpeg_bin" "${rev_dir}/ffmpeg-linux"
    : >"${rev_dir}/INSTALLATION_COMPLETE"
    : >"${rev_dir}/DEPENDENCIES_VALIDATED"
    printf '{"browsers":[{"name":"ffmpeg","revision":"%s"}]}\n' "$rev" >"${rev_dir}/browsers.json"
    printf '{"name":"scion-system-ffmpeg","version":"0.0.0"}\n' >"${rev_dir}/package.json"
    chmod 0644 \
      "${rev_dir}/INSTALLATION_COMPLETE" \
      "${rev_dir}/DEPENDENCIES_VALIDATED" \
      "${rev_dir}/browsers.json" \
      "${rev_dir}/package.json"
  done
}

# Free uid 1000 for the scion user that scion-base creates. Matched by uid
# rather than by name: node:24 names it `node`, Cloud Workstations names it
# `ubuntu`, and the next base will pick a third name.
step_free_uid_1000() {
  local occupant
  occupant="$(getent passwd 1000 | cut -d: -f1 || true)"
  if [ -z "$occupant" ]; then
    skip "uid 1000 already free"
    return 0
  fi

  log "removing user '$occupant' to free uid 1000 for scion"
  # Ignore the exit status of every removal, then check the postcondition.
  #
  # `userdel -r` exits 12 for "could not remove home directory or mail spool"
  # *after* it has already removed the passwd entry — the uid is free and the
  # only casualty is a leftover file. Chaining a plain `userdel` onto that
  # failure then fails with "user does not exist", and under `set -e` that
  # aborts the whole build over a stale file in /var/mail.
  #
  # The inverse is just as bad: `|| true` on its own can't fail, so a uid that
  # genuinely stayed occupied would sail through this step and surface much
  # later. Neither exit status answers the question that matters, so ask the
  # question directly.
  userdel -r "$occupant" 2>/dev/null || userdel "$occupant" 2>/dev/null || true
  groupdel "$occupant" 2>/dev/null || true

  if getent passwd 1000 >/dev/null 2>&1; then
    echo "FAIL: uid 1000 is still held by '$(getent passwd 1000 | cut -d: -f1)'" >&2
    echo "      after trying to remove '$occupant'. scion-base runs" >&2
    echo "      'useradd -u 1000 scion' and will fail with 'UID 1000 is not unique'." >&2
    exit 1
  fi
}

# ---------------------------------------------------------------------------

_APT_UPDATED=0
ensure_apt_updated() {
  [ "$_APT_UPDATED" -eq 1 ] && return 0
  apt-get update -qq
  _APT_UPDATED=1
}

apt_cleanup() {
  apt-get clean
  rm -rf /var/lib/apt/lists/*
  _APT_UPDATED=0
}

main() {
  local step="${1:?usage: install-core-toolchain.sh <step> [args]}"
  shift || true
  case "$step" in
  apt-common) step_apt_common "$@" ;;
  chromium) step_chromium "$@" ;;
  playwright-deps) step_playwright_deps "$@" ;;
  go) step_go "$@" ;;
  gcsfuse) step_gcsfuse "$@" ;;
  gcloud) step_gcloud "$@" ;;
  kubectl) step_kubectl "$@" ;;
  gh) step_gh "$@" ;;
  helm) step_helm "$@" ;;
  golangci-lint) step_golangci_lint "$@" ;;
  npm-global) step_npm_global "$@" ;;
  npm-tools) step_npm_tools "$@" ;;
  playwright-ffmpeg) step_playwright_ffmpeg "$@" ;;
  free-uid-1000) step_free_uid_1000 "$@" ;;
  *)
    echo "unknown step: $step" >&2
    echo "steps: apt-common chromium playwright-deps go gcsfuse gcloud kubectl gh helm golangci-lint npm-global npm-tools playwright-ffmpeg free-uid-1000" >&2
    exit 2
    ;;
  esac
}

# Run only when executed, not when sourced (the helpers are exercised by a
# hermetic test that sources this file: cmd/toolchain_script_contract_test.go).
if [ "${BASH_SOURCE[0]}" = "$0" ]; then
  main "$@"
fi
