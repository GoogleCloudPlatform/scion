#!/bin/sh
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

# Step 4a (cleanup-failed-initial-helm):
#   Written in strict POSIX /bin/sh so it runs natively inside alpine/helm.
#
#   Cleans up a never-succeeded initial Helm install (revision 1, status
#   "failed", history length == 1) for both the Hub release (<hub_name>) and
#   the Relay release (<hub_name>-scion-relay) in <hub_name>-system before
#   terraform-apply-hub-gke runs.
#
#   Why this is needed:
#     In hashicorp/terraform-provider-helm v3.3.0 (Helm v3.20.2), a timed-out
#     initial helm_release Create() leaves revision 1 in status "failed" along
#     with partially created Kubernetes objects while returning without writing
#     Terraform state. cleanup_on_fail only applies to Update() (upgrades), and
#     atomic = true is unsafe because automatic rollback on a later failed
#     upgrade could boot an older binary against a migrated schema
#     (DowngradeFloor).
#
#   Safety guard:
#     Uninstalls ONLY when `helm history -o json` returns exactly one revision,
#     revision == 1, and status == "failed". Releases with any deployed or
#     superseded revision, any pending-* status, or history length != 1 are
#     never touched.
#
#   Optional env:
#     DRY_RUN=true  Log what would be uninstalled without running helm uninstall.

set -eu

WORKSPACE_DIR="${WORKSPACE_DIR:-/workspace}"
DRY_RUN="${DRY_RUN:-false}"

GKE_ENDPOINT_FILE="${WORKSPACE_DIR}/.gke-endpoint"
GKE_CA_FILE="${WORKSPACE_DIR}/.gke-ca.crt"
GKE_TOKEN_FILE="${WORKSPACE_DIR}/.gke-token"

cleanup_creds() {
  rm -f -- "${GKE_ENDPOINT_FILE}" "${GKE_CA_FILE}" "${GKE_TOKEN_FILE}"
}
trap cleanup_creds EXIT INT TERM

log_info() {
  printf '[scion-cd] %s\n' "$*"
}

die() {
  printf '[scion-cd] ERROR: %s\n' "$*" >&2
  exit 1
}

if [ -f "${WORKSPACE_DIR}/SKIP_DEPLOY" ]; then
  log_info "Skipping cleanup-failed-initial-helm (SKIP_DEPLOY present)."
  exit 0
fi

case "${DRY_RUN}" in
  true|false) ;;
  *) die "DRY_RUN must be 'true' or 'false' (got '${DRY_RUN}')" ;;
esac

[ -n "${_SHARED_PREFIX:-}" ] || die "_SHARED_PREFIX is required"
[ -n "${_HUB_NAME:-}" ] || die "_HUB_NAME is required"

printf '%s\n' "${_SHARED_PREFIX}" | grep -qE '^[a-z][a-z0-9]{1,7}$' \
  || die "_SHARED_PREFIX ('${_SHARED_PREFIX}') must match ^[a-z][a-z0-9]{1,7}$"
printf '%s\n' "${_HUB_NAME}" | grep -qE '^[a-z][a-z0-9-]{2,15}$' \
  || die "_HUB_NAME ('${_HUB_NAME}') must match ^[a-z][a-z0-9-]{2,15}$"

case "${_HUB_NAME}" in
  "${_SHARED_PREFIX}-"*) ;;
  *) die "_HUB_NAME ('${_HUB_NAME}') must start with '${_SHARED_PREFIX}-'" ;;
esac

# When running in Cloud Build, fetch-hub-tfvars writes short-lived cluster
# credentials under $WORKSPACE_DIR/.gke-*. If the cluster does not exist yet
# (fresh install before shared-infra), those files are absent and this step is
# a clean no-op.
if [ "${HELM_USE_DEFAULT_KUBECONFIG:-false}" != "true" ]; then
  if [ ! -f "${GKE_ENDPOINT_FILE}" ]; then
    log_info "No GKE cluster credentials present (${GKE_ENDPOINT_FILE} absent); skipping pre-apply Helm cleanup."
    exit 0
  fi
  [ -s "${GKE_ENDPOINT_FILE}" ] || die "Empty GKE endpoint file: ${GKE_ENDPOINT_FILE}"
  [ -s "${GKE_CA_FILE}" ] || die "Missing or empty GKE CA file: ${GKE_CA_FILE}"
  [ -s "${GKE_TOKEN_FILE}" ] || die "Missing or empty GKE token file: ${GKE_TOKEN_FILE}"

  HELM_KUBEAPISERVER="$(cat "${GKE_ENDPOINT_FILE}")"
  HELM_KUBECAFILE="${GKE_CA_FILE}"
  HELM_KUBETOKEN="$(cat "${GKE_TOKEN_FILE}")"
  # Remove the token file from disk immediately once loaded into the env var.
  rm -f -- "${GKE_TOKEN_FILE}"

  export HELM_KUBEAPISERVER HELM_KUBECAFILE HELM_KUBETOKEN
fi

NAMESPACE="${_HUB_NAME}-system"
HUB_RELEASE="${_HUB_NAME}"
RELAY_RELEASE="${_HUB_NAME}-scion-relay"

# Parse `helm history --output json` (a JSON array of flat releaseInfo objects)
# with a character-level POSIX awk scanner that respects JSON strings and
# backslash escapes, so arbitrary text inside `description` cannot spoof
# `revision`, `status`, or the object count.
#
# Prints one line on stdout:
#   EMPTY
#   SINGLE <revision> <status>
#   MULTI <count> <last_revision> <last_status>
# Exits non-zero on malformed JSON.
parse_helm_history_json() {
  awk '
    BEGIN {
      buf = ""
    }
    {
      buf = buf $0 "\n"
    }
    END {
      n = length(buf)
      pos = 1

      # Skip leading whitespace
      while (pos <= n && substr(buf, pos, 1) ~ /[ \t\r\n]/) pos++
      if (pos > n || substr(buf, pos, 1) != "[") {
        print "PARSE_ERROR: expected [" > "/dev/stderr"
        exit 1
      }
      pos++

      obj_count = 0
      last_rev = ""
      last_status = ""

      while (1) {
        while (pos <= n && substr(buf, pos, 1) ~ /[ \t\r\n]/) pos++
        if (pos > n) {
          print "PARSE_ERROR: unexpected EOF in array" > "/dev/stderr"
          exit 1
        }
        ch = substr(buf, pos, 1)
        if (ch == "]") {
          pos++
          break
        }
        if (obj_count > 0) {
          if (ch != ",") {
            print "PARSE_ERROR: expected comma between objects" > "/dev/stderr"
            exit 1
          }
          pos++
          while (pos <= n && substr(buf, pos, 1) ~ /[ \t\r\n]/) pos++
          if (pos > n) {
            print "PARSE_ERROR: unexpected EOF after comma" > "/dev/stderr"
            exit 1
          }
          ch = substr(buf, pos, 1)
        }
        if (ch != "{") {
          print "PARSE_ERROR: expected object {" > "/dev/stderr"
          exit 1
        }
        pos++
        obj_count++
        cur_rev = ""
        cur_status = ""

        # Parse flat key/value pairs inside this object
        while (1) {
          while (pos <= n && substr(buf, pos, 1) ~ /[ \t\r\n]/) pos++
          if (pos > n) {
            print "PARSE_ERROR: unexpected EOF in object" > "/dev/stderr"
            exit 1
          }
          ch = substr(buf, pos, 1)
          if (ch == "}") {
            pos++
            break
          }
          if (ch == ",") {
            pos++
            continue
          }
          if (ch != "\"") {
            print "PARSE_ERROR: expected string key" > "/dev/stderr"
            exit 1
          }

          # Read key string
          pos++
          key = ""
          while (pos <= n) {
            c = substr(buf, pos, 1)
            if (c == "\\") {
              pos += 2
              continue
            }
            if (c == "\"") {
              pos++
              break
            }
            key = key c
            pos++
          }

          while (pos <= n && substr(buf, pos, 1) ~ /[ \t\r\n]/) pos++
          if (pos > n || substr(buf, pos, 1) != ":") {
            print "PARSE_ERROR: expected colon after key" > "/dev/stderr"
            exit 1
          }
          pos++
          while (pos <= n && substr(buf, pos, 1) ~ /[ \t\r\n]/) pos++
          if (pos > n) {
            print "PARSE_ERROR: unexpected EOF before value" > "/dev/stderr"
            exit 1
          }

          vc = substr(buf, pos, 1)
          if (vc == "\"") {
            # String value
            pos++
            val = ""
            while (pos <= n) {
              c = substr(buf, pos, 1)
              if (c == "\\") {
                if (pos + 1 <= n) {
                  val = val substr(buf, pos + 1, 1)
                }
                pos += 2
                continue
              }
              if (c == "\"") {
                pos++
                break
              }
              val = val c
              pos++
            }
            if (key == "status") cur_status = val
          } else if (vc == "{" || vc == "[") {
            # Skip nested object/array cleanly
            open_c = vc
            close_c = (vc == "{") ? "}" : "]"
            d = 1
            pos++
            in_s = 0
            while (pos <= n && d > 0) {
              c = substr(buf, pos, 1)
              if (in_s) {
                if (c == "\\") {
                  pos += 2
                  continue
                }
                if (c == "\"") in_s = 0
              } else {
                if (c == "\"") in_s = 1
                else if (c == open_c) d++
                else if (c == close_c) d--
              }
              pos++
            }
            if (d != 0) {
              print "PARSE_ERROR: unterminated nested value" > "/dev/stderr"
              exit 1
            }
          } else {
            # Bare scalar (number, true, false, null)
            val = ""
            while (pos <= n && substr(buf, pos, 1) !~ /[,} \t\r\n]/) {
              val = val substr(buf, pos, 1)
              pos++
            }
            if (key == "revision") cur_rev = val
          }
        }

        if (cur_rev !~ /^[0-9]+$/) {
          print "PARSE_ERROR: invalid revision value" > "/dev/stderr"
          exit 1
        }
        if (cur_status !~ /^(unknown|deployed|uninstalled|superseded|failed|uninstalling|pending-install|pending-upgrade|pending-rollback)$/) {
          print "PARSE_ERROR: unexpected release status" > "/dev/stderr"
          exit 1
        }

        last_rev = cur_rev
        last_status = cur_status
      }

      # Ensure only trailing whitespace remains after closing ]
      while (pos <= n && substr(buf, pos, 1) ~ /[ \t\r\n]/) pos++
      if (pos <= n) {
        print "PARSE_ERROR: trailing content after ]" > "/dev/stderr"
        exit 1
      }

      if (obj_count == 0) {
        print "EMPTY"
      } else if (obj_count == 1) {
        printf "SINGLE %s %s\n", last_rev, last_status
      } else {
        printf "MULTI %d %s %s\n", obj_count, last_rev, last_status
      }
    }
  '
}

inspect_and_cleanup_release() {
  rel="$1"
  ns="$2"

  hist_out_file="$(mktemp "${TMPDIR:-/tmp}/helm-hist-out.XXXXXX")"
  hist_err_file="$(mktemp "${TMPDIR:-/tmp}/helm-hist-err.XXXXXX")"

  hist_rc=0
  helm history -n "${ns}" --output json -- "${rel}" >"${hist_out_file}" 2>"${hist_err_file}" || hist_rc=$?

  if [ "${hist_rc}" -ne 0 ]; then
    hist_err="$(cat "${hist_err_file}")"
    rm -f -- "${hist_out_file}" "${hist_err_file}"
    if printf '%s\n' "${hist_err}" | grep -qiE 'release: not found|namespaces "[^"]*" not found'; then
      log_info "Helm release '${rel}' in namespace '${ns}' not found; nothing to clean up."
      return 0
    fi
    die "helm history failed for '${rel}' in namespace '${ns}' (exit ${hist_rc}): ${hist_err}"
  fi

  hist_json="$(cat "${hist_out_file}")"
  rm -f -- "${hist_out_file}" "${hist_err_file}"

  parsed=""
  if ! parsed="$(printf '%s\n' "${hist_json}" | parse_helm_history_json)"; then
    die "Failed to parse helm history JSON for '${rel}' in namespace '${ns}'."
  fi

  # Word-split validated summary tokens with pathname expansion disabled.
  set -f
  # shellcheck disable=SC2086
  set -- ${parsed}
  set +f
  kind="${1:-}"

  case "${kind}" in
    EMPTY)
      [ "$#" -eq 1 ] || die "Unexpected parsed helm history state '${parsed}' for '${rel}' in namespace '${ns}'."
      log_info "Helm release '${rel}' in namespace '${ns}' has empty history; leaving untouched."
      return 0
      ;;
    SINGLE)
      [ "$#" -eq 3 ] || die "Unexpected parsed helm history state '${parsed}' for '${rel}' in namespace '${ns}'."
      rev="${2:-}"
      status="${3:-}"
      log_info "Inspected Helm release '${rel}' in namespace '${ns}': revisions=1, revision=${rev}, status=${status}."
      if [ "${rev}" = "1" ] && [ "${status}" = "failed" ]; then
        if [ "${DRY_RUN}" = "true" ]; then
          log_info "DRY_RUN=true: would run 'helm uninstall -n ${ns} --wait -- ${rel}' for failed initial install (revision 1)."
          return 0
        fi
        log_info "Uninstalling failed initial Helm release '${rel}' in namespace '${ns}' (revision 1, status=failed)..."
        if ! helm uninstall -n "${ns}" --wait -- "${rel}"; then
          die "helm uninstall failed for '${rel}' in namespace '${ns}'."
        fi
        log_info "Removed failed initial Helm release '${rel}' in namespace '${ns}'."
      else
        log_info "Leaving Helm release '${rel}' in namespace '${ns}' untouched (guard requires exactly revision 1 with status=failed)."
      fi
      ;;
    MULTI)
      [ "$#" -eq 4 ] || die "Unexpected parsed helm history state '${parsed}' for '${rel}' in namespace '${ns}'."
      cnt="${2:-}"
      last_rev="${3:-}"
      last_status="${4:-}"
      log_info "Inspected Helm release '${rel}' in namespace '${ns}': revisions=${cnt}, latest_revision=${last_rev}, latest_status=${last_status}; leaving untouched (history > 1)."
      ;;
    *)
      die "Unexpected parsed helm history state '${parsed}' for '${rel}' in namespace '${ns}'."
      ;;
  esac
}

inspect_and_cleanup_release "${HUB_RELEASE}" "${NAMESPACE}"
inspect_and_cleanup_release "${RELAY_RELEASE}" "${NAMESPACE}"
