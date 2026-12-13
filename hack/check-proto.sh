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

# Verify that generated Go protobuf code under proto/ matches the .proto
# sources, or regenerate it (--generate).
#
# Explicitly excludes the vendored third_party/ateapipb client, which is copied
# from upstream and never regenerated here.
#
# Severity: security/correctness-grade (no-candidates exits 4).
# Exit codes (see hack/LINT-CONVENTIONS.md):
#   0  Generated protobuf code is up to date (or regenerated with --generate).
#   1  Generated protobuf code is out of date, or an un-excluded .proto file
#      was found outside proto/.
#   3  COULD NOT ANALYSE: required tool missing, wrong version, or protoc failed
#      (not drift).
#   4  COULD NOT ANALYSE: no .proto files found under proto/.
#   5  COULD NOT ANALYSE: usage error.

set -euo pipefail

# Track temporary directories for reliable cleanup on normal exit and set -e aborts.
CLEANUP_DIRS=()
cleanup() {
  if [[ "${#CLEANUP_DIRS[@]}" -gt 0 ]]; then
    rm -rf "${CLEANUP_DIRS[@]}"
  fi
}
trap cleanup EXIT

SCRIPT_DIR="$(cd "$(dirname "${BASH_SOURCE[0]}")" && pwd)"
DEFAULT_REPO_ROOT="$(cd "$SCRIPT_DIR/.." && pwd)"

# shellcheck source=SCRIPTDIR/proto-tools.sh
source "$SCRIPT_DIR/proto-tools.sh"

MODULE_PATH="github.com/GoogleCloudPlatform/scion"

# Explicitly excluded vendored protobuf trees (copied from upstream, never
# regenerated here).
EXCLUDED_PROTO_DIRS=(
  "third_party/ateapipb"
)

check_tools() {
  local tools_dir="$1"
  if [[ -d "$tools_dir/bin" ]]; then
    export PATH="$tools_dir/bin:$PATH"
  fi

  local missing=0
  for tool in protoc protoc-gen-go protoc-gen-go-grpc; do
    if ! command -v "$tool" >/dev/null 2>&1; then
      echo "check-proto: $tool not found (not drift) — run './hack/proto-tools.sh' to install pinned protobuf tools" >&2
      missing=1
    fi
  done
  if [[ "$missing" -ne 0 ]]; then
    return 3
  fi

  local got_protoc want_protoc got_gen_go want_gen_go got_gen_grpc want_gen_grpc
  got_protoc="$(protoc --version 2>/dev/null || true)"
  want_protoc="$(proto_tools_expected_protoc)"
  if [[ "$got_protoc" != "$want_protoc" ]]; then
    echo "check-proto: protoc version mismatch (not drift): got '${got_protoc}', want '${want_protoc}' — run './hack/proto-tools.sh'" >&2
    return 3
  fi

  got_gen_go="$(protoc-gen-go --version 2>/dev/null || true)"
  want_gen_go="$(proto_tools_expected_gen_go)"
  if [[ "$got_gen_go" != "$want_gen_go" ]]; then
    echo "check-proto: protoc-gen-go version mismatch (not drift): got '${got_gen_go}', want '${want_gen_go}' — run './hack/proto-tools.sh'" >&2
    return 3
  fi

  got_gen_grpc="$(protoc-gen-go-grpc --version 2>/dev/null || true)"
  want_gen_grpc="$(proto_tools_expected_gen_go_grpc)"
  if [[ "$got_gen_grpc" != "$want_gen_grpc" ]]; then
    echo "check-proto: protoc-gen-go-grpc version mismatch (not drift): got '${got_gen_grpc}', want '${want_gen_grpc}' — run './hack/proto-tools.sh'" >&2
    return 3
  fi
}

is_excluded_proto() {
  local path="$1" dir
  for dir in "${EXCLUDED_PROTO_DIRS[@]}"; do
    if [[ "$path" == "$dir/"* ]]; then
      return 0
    fi
  done
  return 1
}

run_proto_check() {
  local repo_root="$1"
  local mode="$2" # "check" or "generate"
  local tools_dir="${PROTO_TOOLS_DIR:-$repo_root/.build/proto-tools}"

  local rc=0
  check_tools "$tools_dir" || rc=$?
  if [[ "$rc" -ne 0 ]]; then
    return "$rc"
  fi

  local protos=()
  local unexpected=()
  local rel
  while IFS= read -r rel; do
    rel="${rel#./}"
    if [[ "$rel" == proto/* ]]; then
      protos+=("$rel")
    elif is_excluded_proto "$rel"; then
      continue
    else
      unexpected+=("$rel")
    fi
  done < <(
    cd "$repo_root" && find . -type f -name '*.proto' \
      -not -path './.git/*' \
      -not -path './vendor/*' \
      -not -path '*/vendor/*' \
      -not -path '*/node_modules/*' \
      -not -path './.build/*' \
      | sort
  )

  if [[ "${#unexpected[@]}" -gt 0 ]]; then
    echo "check-proto: found .proto file(s) outside proto/ and excluded vendored directories:" >&2
    printf '  %s\n' "${unexpected[@]}" >&2
    echo "Move them under proto/ or explicitly exclude vendored trees in hack/check-proto.sh." >&2
    return 1
  fi

  if [[ "${#protos[@]}" -eq 0 ]]; then
    echo "check-proto: no .proto files found under proto/ — NOTHING WAS ANALYSED" >&2
    return 4
  fi

  if [[ "$mode" == "generate" ]]; then
    echo "Generating protobuf Go code..."
    if ! (
      cd "$repo_root" && protoc \
        --proto_path=proto \
        --go_out=. --go_opt="module=${MODULE_PATH}" \
        --go-grpc_out=. --go-grpc_opt="module=${MODULE_PATH}" \
        "${protos[@]}"
    ); then
      echo "check-proto: protoc generation failed (not drift)" >&2
      return 3
    fi
    echo "Proto generation done."
    return 0
  fi

  echo "Checking protobuf generated code is up to date..."
  local tmp_root tmp_gen tmp_orig
  tmp_root="$(mktemp -d)"
  CLEANUP_DIRS+=("$tmp_root")
  tmp_gen="$tmp_root/gen"
  tmp_orig="$tmp_root/orig"
  mkdir -p "$tmp_gen/proto" "$tmp_orig/proto"

  if ! (
    cd "$repo_root" && protoc \
      --proto_path=proto \
      --go_out="$tmp_gen" --go_opt="module=${MODULE_PATH}" \
      --go-grpc_out="$tmp_gen" --go-grpc_opt="module=${MODULE_PATH}" \
      "${protos[@]}"
  ); then
    echo "check-proto: protoc failed (not drift)" >&2
    return 3
  fi

  local pb
  while IFS= read -r pb; do
    pb="${pb#./}"
    mkdir -p "$tmp_orig/$(dirname "$pb")"
    cp "$repo_root/$pb" "$tmp_orig/$pb"
  done < <(cd "$repo_root" && find ./proto -type f -name '*.pb.go' | sort)

  if ! diff -ru "$tmp_orig/proto" "$tmp_gen/proto"; then
    echo "Proto generated code is out of date. Run 'make proto' to regenerate." >&2
    return 1
  fi

  echo "Proto generated code is up to date."
  rm -rf "$tmp_root"
  return 0
}

run_self_test() {
  local tools_dir="${PROTO_TOOLS_DIR:-$DEFAULT_REPO_ROOT/.build/proto-tools}"
  local rc=0
  check_tools "$tools_dir" || rc=$?
  if [[ "$rc" -ne 0 ]]; then
    echo "check-proto --self-test: required pinned tools unavailable (exit $rc)" >&2
    return "$rc"
  fi

  local st_root
  st_root="$(mktemp -d)"
  CLEANUP_DIRS+=("$st_root")

  # Fixture repository with one owned proto under proto/ and a deliberately
  # stale vendored proto under third_party/ateapipb/.
  mkdir -p "$st_root/repo/proto/sample/v1" "$st_root/repo/third_party/ateapipb"
  cat >"$st_root/repo/proto/sample/v1/sample.proto" <<'EOF'
syntax = "proto3";
package scion.sample.v1;
option go_package = "github.com/GoogleCloudPlatform/scion/proto/sample/v1;samplev1";
message Ping {
  string id = 1;
}
EOF
  cat >"$st_root/repo/third_party/ateapipb/ateapi.proto" <<'EOF'
syntax = "proto3";
package vendored.ateapi;
message VendoredOnly {
  string ignored = 1;
}
EOF
  printf '// stale vendored file that must never be checked\n' >"$st_root/repo/third_party/ateapipb/ateapi.pb.go"

  # 1. Generate and verify clean pass (with third_party/ateapipb excluded).
  PROTO_TOOLS_DIR="$tools_dir" run_proto_check "$st_root/repo" generate >/dev/null
  if [[ ! -f "$st_root/repo/proto/sample/v1/sample.pb.go" ]]; then
    echo "check-proto --self-test: FAIL: generate did not create sample.pb.go" >&2
    return 1
  fi
  if ! PROTO_TOOLS_DIR="$tools_dir" run_proto_check "$st_root/repo" check >/dev/null; then
    echo "check-proto --self-test: FAIL: clean fixture with excluded third_party/ateapipb did not pass" >&2
    return 1
  fi

  # 2. Modified generated file -> exit 1 (drift).
  printf '\n// drifted\n' >>"$st_root/repo/proto/sample/v1/sample.pb.go"
  rc=0
  PROTO_TOOLS_DIR="$tools_dir" run_proto_check "$st_root/repo" check >/dev/null 2>&1 || rc=$?
  if [[ "$rc" -ne 1 ]]; then
    echo "check-proto --self-test: FAIL: modified .pb.go exited $rc, want 1" >&2
    return 1
  fi
  PROTO_TOOLS_DIR="$tools_dir" run_proto_check "$st_root/repo" generate >/dev/null

  # 3. Orphaned generated file -> exit 1 (drift).
  printf 'package samplev1\n' >"$st_root/repo/proto/sample/v1/orphan.pb.go"
  rc=0
  PROTO_TOOLS_DIR="$tools_dir" run_proto_check "$st_root/repo" check >/dev/null 2>&1 || rc=$?
  if [[ "$rc" -ne 1 ]]; then
    echo "check-proto --self-test: FAIL: orphaned .pb.go exited $rc, want 1" >&2
    return 1
  fi
  rm -f "$st_root/repo/proto/sample/v1/orphan.pb.go"

  # 4. Missing tool -> exit 3 (not drift).
  rc=0
  (
    PATH="/nonexistent" PROTO_TOOLS_DIR="$st_root/empty-tools" \
      run_proto_check "$st_root/repo" check
  ) >/dev/null 2>&1 || rc=$?
  if [[ "$rc" -ne 3 ]]; then
    echo "check-proto --self-test: FAIL: missing tool exited $rc, want 3" >&2
    return 1
  fi

  # 5. Wrong protoc version -> exit 3 (not drift) with version mismatch message.
  mkdir -p "$st_root/wrong-tools/bin"
  cat >"$st_root/wrong-tools/bin/protoc" <<'EOF'
#!/bin/sh
echo "libprotoc 99.0"
EOF
  cat >"$st_root/wrong-tools/bin/protoc-gen-go" <<'EOF'
#!/bin/sh
echo "protoc-gen-go v1.36.11"
EOF
  cat >"$st_root/wrong-tools/bin/protoc-gen-go-grpc" <<'EOF'
#!/bin/sh
echo "protoc-gen-go-grpc 1.6.2"
EOF
  chmod +x "$st_root/wrong-tools/bin/"*
  local err_out
  rc=0
  err_out="$(
    PATH="$st_root/wrong-tools/bin:/usr/bin:/bin" PROTO_TOOLS_DIR="$st_root/wrong-tools" \
      run_proto_check "$st_root/repo" check 2>&1
  )" || rc=$?
  if [[ "$rc" -ne 3 ]] || [[ "$err_out" != *"got 'libprotoc 99.0'"* ]]; then
    echo "check-proto --self-test: FAIL: wrong protoc version exited $rc (output: $err_out), want 3 with version mismatch" >&2
    return 1
  fi

  # 6. Unexpected .proto outside proto/ and excluded third_party/ateapipb -> exit 1.
  mkdir -p "$st_root/repo/other"
  printf 'syntax = "proto3";\n' >"$st_root/repo/other/rogue.proto"
  rc=0
  PROTO_TOOLS_DIR="$tools_dir" run_proto_check "$st_root/repo" check >/dev/null 2>&1 || rc=$?
  if [[ "$rc" -ne 1 ]]; then
    echo "check-proto --self-test: FAIL: unexpected .proto outside proto/ exited $rc, want 1" >&2
    return 1
  fi
  rm -rf "$st_root/repo/other"

  echo "check-proto --self-test: PASS"
  return 0
}

main() {
  case "${1:-}" in
    "")
      run_proto_check "$DEFAULT_REPO_ROOT" check
      ;;
    --generate)
      if [[ $# -ne 1 ]]; then
        echo "Usage: $0 [--generate|--self-test]" >&2
        exit 5
      fi
      run_proto_check "$DEFAULT_REPO_ROOT" generate
      ;;
    --self-test)
      if [[ $# -ne 1 ]]; then
        echo "Usage: $0 [--generate|--self-test]" >&2
        exit 5
      fi
      run_self_test
      ;;
    *)
      echo "check-proto: unknown argument '$1' (expected --generate or --self-test)" >&2
      exit 5
      ;;
  esac
}

main "$@"
