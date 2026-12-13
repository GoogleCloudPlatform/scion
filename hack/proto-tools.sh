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

# Single source of truth for pinned protobuf compiler and Go plugin versions,
# and installer for local and CI use.
#
# Usage:
#   ./hack/proto-tools.sh [dest-dir]
#
# Installs pinned protoc, protoc-gen-go, and protoc-gen-go-grpc into
# <dest-dir>/bin (and protoc's well-known types into <dest-dir>/include).
# Defaults to <repo-root>/.build/proto-tools (or $PROTO_TOOLS_DIR if set).
# Exits immediately without network calls if the exact pinned versions are
# already present in <dest-dir>.

set -euo pipefail

# --- Pinned versions (the single source) --------------------------------------
PROTOC_VERSION="28.3"
PROTOC_GEN_GO_VERSION="v1.36.11"
PROTOC_GEN_GO_GRPC_VERSION="v1.6.2"

# https://github.com/protocolbuffers/protobuf/releases/tag/v28.3
PROTOC_SHA256_LINUX_X86_64="0ad949f04a6a174da83cdcbdb36dee0a4925272a5b6d83f79a6bf9852076d53f"
PROTOC_SHA256_LINUX_AARCH_64="1de522032a8b194002fe35cab86d747848238b5e4de4f99648372079f5b46f9a"
PROTOC_SHA256_OSX_UNIVERSAL="52df502b263da20f3311b23b5c6553d10cc25c6ebb85df381d80a2806b6a698b"
# ------------------------------------------------------------------------------

proto_tools_expected_protoc() {
  printf 'libprotoc %s' "$PROTOC_VERSION"
}

proto_tools_expected_gen_go() {
  printf 'protoc-gen-go %s' "$PROTOC_GEN_GO_VERSION"
}

proto_tools_expected_gen_go_grpc() {
  # protoc-gen-go-grpc --version omits the leading 'v' (e.g. "protoc-gen-go-grpc 1.6.2").
  printf 'protoc-gen-go-grpc %s' "${PROTOC_GEN_GO_GRPC_VERSION#v}"
}

proto_tools_verify_dir() {
  local dir="$1"
  [[ -x "$dir/bin/protoc" ]] || return 1
  [[ -x "$dir/bin/protoc-gen-go" ]] || return 1
  [[ -x "$dir/bin/protoc-gen-go-grpc" ]] || return 1
  [[ -d "$dir/include/google/protobuf" ]] || return 1
  [[ "$("$dir/bin/protoc" --version 2>/dev/null || true)" == "$(proto_tools_expected_protoc)" ]] || return 1
  [[ "$("$dir/bin/protoc-gen-go" --version 2>/dev/null || true)" == "$(proto_tools_expected_gen_go)" ]] || return 1
  [[ "$("$dir/bin/protoc-gen-go-grpc" --version 2>/dev/null || true)" == "$(proto_tools_expected_gen_go_grpc)" ]] || return 1
}

proto_tools_sha256_check() {
  local expected="$1" file="$2"
  if command -v sha256sum >/dev/null 2>&1; then
    printf '%s  %s\n' "$expected" "$file" | sha256sum -c - >/dev/null
  elif command -v shasum >/dev/null 2>&1; then
    printf '%s  %s\n' "$expected" "$file" | shasum -a 256 -c - >/dev/null
  else
    echo "proto-tools: neither sha256sum nor shasum found" >&2
    return 1
  fi
}

_PROTO_TOOLS_TMP=""
_proto_tools_cleanup() {
  if [[ -n "${_PROTO_TOOLS_TMP:-}" ]]; then
    rm -rf "$_PROTO_TOOLS_TMP"
    _PROTO_TOOLS_TMP=""
  fi
}

proto_tools_install() {
  local repo_root dest os arch platform sha256 url
  repo_root="$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)"
  dest="${1:-${PROTO_TOOLS_DIR:-$repo_root/.build/proto-tools}}"

  if proto_tools_verify_dir "$dest"; then
    echo "proto-tools: pinned tools already installed in $dest" >&2
    return 0
  fi

  os="$(uname -s)"
  arch="$(uname -m)"
  case "${os}:${arch}" in
    Linux:x86_64 | Linux:amd64)
      platform="linux-x86_64"
      sha256="$PROTOC_SHA256_LINUX_X86_64"
      ;;
    Linux:aarch64 | Linux:arm64)
      platform="linux-aarch_64"
      sha256="$PROTOC_SHA256_LINUX_AARCH_64"
      ;;
    Darwin:*)
      platform="osx-universal_binary"
      sha256="$PROTOC_SHA256_OSX_UNIVERSAL"
      ;;
    *)
      echo "proto-tools: unsupported platform ${os}/${arch}" >&2
      return 1
      ;;
  esac

  for cmd in curl unzip go; do
    if ! command -v "$cmd" >/dev/null 2>&1; then
      echo "proto-tools: required command '$cmd' not found" >&2
      return 1
    fi
  done

  mkdir -p "$dest/bin" "$dest/include"
  _PROTO_TOOLS_TMP="$(mktemp -d)"
  trap '_proto_tools_cleanup' EXIT

  url="https://github.com/protocolbuffers/protobuf/releases/download/v${PROTOC_VERSION}/protoc-${PROTOC_VERSION}-${platform}.zip"
  echo "proto-tools: downloading protoc v${PROTOC_VERSION} (${platform})..." >&2
  curl -fsSL -o "$_PROTO_TOOLS_TMP/protoc.zip" "$url"
  proto_tools_sha256_check "$sha256" "$_PROTO_TOOLS_TMP/protoc.zip"
  unzip -q -o "$_PROTO_TOOLS_TMP/protoc.zip" -d "$_PROTO_TOOLS_TMP/protoc"
  install -m 0755 "$_PROTO_TOOLS_TMP/protoc/bin/protoc" "$dest/bin/protoc"
  rm -rf "$dest/include/google"
  cp -R "$_PROTO_TOOLS_TMP/protoc/include/google" "$dest/include/google"
  _proto_tools_cleanup

  echo "proto-tools: installing protoc-gen-go ${PROTOC_GEN_GO_VERSION} and protoc-gen-go-grpc ${PROTOC_GEN_GO_GRPC_VERSION}..." >&2
  GOBIN="$dest/bin" go install "google.golang.org/protobuf/cmd/protoc-gen-go@${PROTOC_GEN_GO_VERSION}"
  GOBIN="$dest/bin" go install "google.golang.org/grpc/cmd/protoc-gen-go-grpc@${PROTOC_GEN_GO_GRPC_VERSION}"

  if ! proto_tools_verify_dir "$dest"; then
    echo "proto-tools: installed tool versions did not match pinned expectations in $dest" >&2
    return 1
  fi
  echo "proto-tools: installed pinned tools in $dest" >&2
}

if [[ "${BASH_SOURCE[0]}" == "$0" ]]; then
  proto_tools_install "${1:-}"
fi
