#!/usr/bin/env bash
# Flags new scion.io/ annotation keys introduced outside the existing constants
# and compatibility surfaces. The annotation prefix is migrating from scion.io/
# to scion.dev/ (see ptone/scion#1188). New code must use scion.dev/ keys; this
# check ensures no new scion.io/ references are added without explicit intent.
#
# Severity: FORMATTING-GRADE
#   - Missing rg: exit 3 (nothing analysed; see hack/lib/require-tool.sh)
#   - No candidates: exit 0
#   - Violations found: exit 1
#   - Clean: exit 0
#
# See hack/LINT-CONVENTIONS.md for conventions.
set -euo pipefail

cd "$(dirname "$0")/.."

# --- Provenance ---
sha="$(git rev-parse --short HEAD)"
if [[ -n "$(git status --porcelain 2>/dev/null)" ]]; then
  sha="${sha}-dirty"
fi

# --- Dependency check (exit 3 if missing, at every severity level) ---
# shellcheck source=SCRIPTDIR/lib/require-tool.sh
source hack/lib/require-tool.sh
require_tool rg check-annotation-prefix "ripgrep (rg)"

# --- Pre-filter: find candidate files ---
tmp="$(mktemp)"
trap 'rm -f "$tmp"' EXIT

# The explicit "." matters: with no path argument, rg searches stdin whenever
# stdin is a pipe (as it is for a CI step), finds nothing, and the check
# passes vacuously. With "." rg prints paths as ./pkg/...; the sed strips that
# prefix so the anchored allowlist patterns below still match.
{ rg -n 'scion\.io/' . \
  --glob '*.go' \
  --glob '*.yaml' \
  --glob '*.yml' \
  --glob '*.tpl' \
  --glob '!*_test.go' \
  --glob '!pkg/ent/**' \
  --glob '!hack/**' \
  --glob '!docs/**' \
  --glob '!docs-site/**' \
  --glob '!docs-repo/**' \
  --glob '!reviews/**' \
  --glob '!web/**' \
  --glob '!scratch/**' || true; } | sed 's|^\./||' >"$tmp"

if [[ ! -s "$tmp" ]]; then
  echo "check-annotation-prefix: analysed ${sha}, no scion.io/ references found" >&2
  exit 0
fi

# --- Allowlist ---
# Every entry must have a comment explaining why it is allowed.
# Anchored on file path (relative to repo root), grouped by package.
allowed_paths=(
  # --- cmd/ ---
  # Embedded broker bootstrap: sets scion.io/system, scion.io/global, and
  # scion.io/broker-role labels on the built-in Global project broker.
  "^cmd/server_broker.go$"

  # Foreground server: sets scion.io/plugin label on plugin-backed brokers.
  "^cmd/server_foreground.go$"

  # Remote broker registration: sets scion.io/broker-role label.
  "^cmd/broker.go$"
  # Identity default CLI (ptone/scion#4020): a read-only consumer of two
  # hub-owned project setting annotations, scion.io/default-gcp-identity-mode
  # and scion.io/default-gcp-identity-service-account-id. It looks them up in
  # the GET /settings/resolved response, which is keyed by annotation key,
  # and never writes them as annotations. No new key is introduced.
  "^cmd/project_identity_default.go$"

  # --- pkg/store/ ---
  # Store interface: documents scion.io/template and scion.io/broker-role
  # label conventions used for filtering brokers and templates.
  "^pkg/store/store.go$"

  # Ent adapter: queries brokers by scion.io/broker-role label.
  "^pkg/store/entadapter/project_store.go$"

  # Model constants: defines LabelTemplate = "scion.io/template", the
  # shared project members group marker keys (canonical
  # scion.io/project-members-group and the read-only legacy
  # scion.io/system-project-members-group, ptone/scion#2556) and the project
  # agents group marker scion.io/project-agents-group, so pkg/hub and
  # pkg/store/entadapter import one definition. Also the project
  # activeProfile annotation key scion.io/active-profile, for readers outside
  # pkg/hub (the rebuild preflight; ptone/scion#5057). Also the existing
  # global-project label keys (scion.io/system, scion.io/global) used by the
  # Hub's embedded flat registration; cmd/server_broker.go still spells them
  # as literals.
  "^pkg/store/models.go$"

  # --- pkg/hub/ ---
  # Broker auth: sets default scion.io/broker-type label on registration.
  "^pkg/hub/brokerauth.go$"

  # Runtime broker handlers: filters by scion.io/plugin label.
  "^pkg/hub/handlers_runtime_brokers.go$"

  # Reincarnate move target resolution: excludes scion.io/plugin-labelled brokers.
  "^pkg/hub/reincarnate_move.go$"

  # Agent creation helpers: references scion.io/default-harness-config in
  # design comment.
  "^pkg/hub/handlers_agent_create_helpers.go$"

  # Resolved project settings: documents annotation key format in comment.
  "^pkg/hub/project_settings_resolved.go$"

  # Project clone: skips scion.io/* system labels during project cloning.
  "^pkg/hub/project_clone.go$"

  # Project PATCH labels (ptone/scion#1531): protects server-owned scion.io/*
  # system labels from being added, modified, or deleted via project PATCH.
  # Introduces no new scion.io/ keys.
  "^pkg/hub/project_labels_patch.go$"

  # Harness config handlers: checks scion.io/plugin label on brokers.
  "^pkg/hub/harness_config_handlers.go$"

  # Project settings handlers: defines the authoritative list of scion.io/*
  # annotation keys (projectSettingDefaultTemplate, etc.). This is the
  # canonical registry of all project-level scion.io/ keys.
  "^pkg/hub/project_settings_handlers.go$"

  # Project transfer settings portability table: classifies the existing
  # hub-owned scion.io/* project setting keys (enforced 1:1 against
  # pkg/hub/project_settings_handlers.go by TestProjectSettingPortability_MatchesProjectSettingKeys)
  # for bundle export/import. No new scion.io/ keys are introduced.
  "^pkg/hub/projecttransfer/settings_portability.go$"

  # Project template bundle export/import (ptone/scion#10270, design-1174.md):
  # - pkg/projectbundle/yaml.go & pkg/hub/projecttransfer/collector.go strip/reject
  #   scion.io/* system labels from portable bundles.
  # - pkg/hub/project_transfer_adapters.go defines the server-managed
  #   scion.io/bundle-* provenance and bundle-requirements annotations (§4.6, §4.11.1).
  # - pkg/hub/handlers_projects_core.go protects scion.io/bundle-* on Project PATCH (AC-S8).
  "^pkg/projectbundle/yaml.go$"
  "^pkg/hub/projecttransfer/collector.go$"
  "^pkg/hub/project_transfer_adapters.go$"
  "^pkg/hub/handlers_projects_core.go$"

  # --- pkg/hubclient/ ---
  # Client types: documents scion.io/ annotation key format in comment.
  "^pkg/hubclient/types.go$"

  # --- pkg/store/entadapter/ ---
  # Composite adapter: defines the adoption-review-required annotation
  # constant (the agents-group and members-group keys live in
  # pkg/store/models.go).
  "^pkg/store/entadapter/composite.go$"

  # --- pkg/hub/ (additional) ---
  # Passthrough gate: checks scion.io/broker-role label on embedded brokers.
  "^pkg/hub/passthrough_gate.go$"

  # Default GCP identity: documents that identity resolution does not trust
  # the scion.io/broker-role label, since broker labels are writable.
  "^pkg/hub/gcp/default_gcp_identity.go$"

  # --- pkg/brokerownership/ ---
  # Backfill attribution: defines LabelBrokerRole = "scion.io/broker-role" to
  # exclude operator-owned (embedded) brokers from CreatedBy attribution.
  "^pkg/brokerownership/backfill.go$"

  # --- pkg/telemetrycontract/ ---
  # Shared trajectory-capture policy contract: mirrors the existing hub-owned
  # project setting annotation key scion.io/trajectory-capture (registered in
  # pkg/hub/project_settings_handlers.go) so pkg/hub and pkg/store/entadapter
  # share one key constant and policy resolver. No new key is introduced.
  "^pkg/telemetrycontract/trajectory_notice.go$"

  # --- deploy/helm/ ---
  # Helm chart templates and values: uses scion.io/* pod/deployment annotations
  # (hub-id, conduit-peer-checksum, relay-tls-image-check) consistently across
  # scion-hub and scion-relay (#7318). Golden test files mirror the rendered output.
  "^deploy/helm/scion-hub/templates/deployment.yaml$"
  "^deploy/helm/scion-hub/templates/relay-deployment.yaml$"
  "^deploy/helm/scion-hub/values.yaml$"
  "^deploy/helm/scion-hub/golden/.*\.yaml$"
  "^deploy/helm/scion-relay/templates/deployment.yaml$"
  "^deploy/helm/scion-relay/values.yaml$"
)

# Build a combined regex from the allowlist: join with | for grep -E.
# Each path pattern gets ':' appended to match the rg output format (file:line:match).
allowlist="$(printf '%s\n' "${allowed_paths[@]}" | sed 's/\$$/:/' | paste -sd '|' -)"

# --- Classify: filter out allowed files ---
violations="$(grep -Ev "$allowlist" "$tmp" || true)"

# --- Report ---
if [[ -n "$violations" ]]; then
  echo "check-annotation-prefix: analysed ${sha}, violations found" >&2
  echo "" >&2
  echo "New scion.io/ annotation keys found outside the allowlist:" >&2
  echo "$violations" >&2
  echo "" >&2
  echo "The annotation prefix is migrating from scion.io/ to scion.dev/ (see #1188)." >&2
  echo "Use scion.dev/ for new annotation keys, or add to the allowlist in" >&2
  echo "hack/check-annotation-prefix.sh with a comment if this is intentional." >&2
  exit 1
fi

count="$(wc -l < "$tmp" | tr -d ' ')"
echo "check-annotation-prefix: analysed ${sha}, ${count} scion.io/ references — all allowlisted" >&2
