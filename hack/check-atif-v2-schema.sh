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

# Checks that pkg/trajectory/atif/v2/schemas/*.json are valid JSON with the
# expected ATIF-v2.0 canonical $id URIs, validates any golden *.atif.jsonl
# fixtures under pkg/trajectory/convert/ against Harbor's pinned atif==2.0.0
# Python SDK, and cross-validates the vendored Harbor conformance fixtures
# (trajectories/valid, trajectories/invalid, events/valid, events/invalid) so
# Go and Harbor Python agree.
#
# Locally (CI unset), skips with exit 0 and a clear message if python3 (>=3.12),
# venv, or PyPI network access is unavailable. Under CI (CI non-empty), fails hard.

set -euo pipefail

REPO_ROOT="$(cd "$(dirname "$0")/.." && pwd)"
SCHEMAS_DIR="${REPO_ROOT}/pkg/trajectory/atif/v2/schemas"
REQS_PATH="${REPO_ROOT}/pkg/trajectory/atif/v2/requirements-schema.txt"
CONF_DIR="${REPO_ROOT}/pkg/trajectory/atif/v2/testdata/conformance"

skip_or_fail() {
    local msg="$1"
    if [ -n "${CI:-}" ]; then
        echo "ERROR (CI): ${msg}" >&2
        exit 1
    fi
    echo "SKIP (local): ${msg}"
    exit 0
}

if ! command -v python3 >/dev/null 2>&1; then
    skip_or_fail "python3 not found in PATH; cannot run ATIF-v2.0 schema drift check"
fi

if ! python3 -c 'import sys; sys.exit(0 if sys.version_info >= (3, 12) else 1)'; then
    PY_VER="$(python3 --version 2>&1 || echo unknown)"
    skip_or_fail "python3 >= 3.12 is required for atif==2.0.0 (found ${PY_VER})"
fi

# Verify vendored schema files exist and carry canonical ATIF v2.0 $id URIs.
python3 - "${SCHEMAS_DIR}" <<'EOF'
import json, sys
from pathlib import Path

schemas_dir = Path(sys.argv[1])
expected = {
    "atif-record.schema.json": "https://atif.dev/schema/v2.0/atif-record.schema.json",
    "common-defs.schema.json": "https://atif.dev/schema/v2.0/common-defs.schema.json",
    "canonical-actions.schema.json": "https://atif.dev/schema/v2.0/canonical-actions.schema.json",
}
for fname, want_id in expected.items():
    p = schemas_dir / fname
    if not p.is_file():
        print(f"ERROR: missing vendored schema {p}", file=sys.stderr)
        sys.exit(1)
    doc = json.loads(p.read_text(encoding="utf-8"))
    got_id = doc.get("$id")
    if got_id != want_id:
        print(f"ERROR: {p} $id={got_id!r}, want {want_id!r}", file=sys.stderr)
        sys.exit(1)
print("OK: pkg/trajectory/atif/v2/schemas/*.json present with canonical ATIF-v2.0 $id URIs")
EOF

TMPDIR_WORK="$(mktemp -d "${TMPDIR:-/tmp}/atif-v2-schema-check.XXXXXX")"
trap 'rm -rf "${TMPDIR_WORK}"' EXIT

VENV="${TMPDIR_WORK}/venv"
if ! python3 -m venv "${VENV}" 2>"${TMPDIR_WORK}/venv.err"; then
    skip_or_fail "python3 -m venv failed ($(head -n 1 "${TMPDIR_WORK}/venv.err"))"
fi

if ! "${VENV}/bin/pip" install --quiet --disable-pip-version-check \
    --require-hashes --no-deps -r "${REQS_PATH}" 2>"${TMPDIR_WORK}/pip.err"; then
    skip_or_fail "pip install of pinned atif==2.0.0 deps failed (network or PyPI unavailable?): $(tail -n 3 "${TMPDIR_WORK}/pip.err" | tr '\n' ' ')"
fi

# Verify pinned atif==2.0.0 schema version constant.
"${VENV}/bin/python" -c '
import atif, sys
if atif.SCHEMA_VERSION != "ATIF-v2.0":
    print(f"ERROR: atif.SCHEMA_VERSION={atif.SCHEMA_VERSION!r}, want ATIF-v2.0", file=sys.stderr)
    sys.exit(1)
print(f"OK: pinned atif==2.0.0 reports SCHEMA_VERSION={atif.SCHEMA_VERSION}")
'

# Validate any checked-in golden *.atif.jsonl fixtures under pkg/trajectory/convert/.
GOLDEN_FILES=()
if [ -d "${REPO_ROOT}/pkg/trajectory/convert" ]; then
    while IFS= read -r -d '' f; do
        GOLDEN_FILES+=("$f")
    done < <(find "${REPO_ROOT}/pkg/trajectory/convert" -path '*/testdata/*' -name '*.atif.jsonl' -print0 | sort -z)
fi

if [ "${#GOLDEN_FILES[@]}" -gt 0 ]; then
    "${VENV}/bin/python" - "${GOLDEN_FILES[@]}" <<'EOF'
import sys
from pathlib import Path
import atif

failed = 0
for path_str in sys.argv[1:]:
    p = Path(path_str)
    findings = atif.validate(p)
    errors = [f for f in findings if f.severity == atif.Severity.ERROR]
    if errors:
        print(f"FAIL (Harbor atif v2): {p}: {errors}", file=sys.stderr)
        failed += 1
    else:
        print(f"OK (Harbor atif v2): {p}")
if failed:
    sys.exit(1)
EOF
fi

# Cross-validate vendored Harbor conformance fixtures against atif==2.0.0.
if [ -d "${CONF_DIR}" ]; then
    "${VENV}/bin/python" - "${CONF_DIR}" <<'EOF'
import sys
from pathlib import Path
import atif

conf_dir = Path(sys.argv[1])
failed = 0
checked_valid = 0
checked_invalid = 0

for sub, fname in [
    ("trajectories/valid", "input.atif.jsonl"),
    ("events/valid", "input.atif-e.jsonl"),
]:
    d = conf_dir / sub
    if not d.is_dir():
        continue
    for case in sorted(p for p in d.iterdir() if p.is_dir()):
        inp = case / fname
        findings = atif.validate(inp)
        errors = [f for f in findings if f.severity == atif.Severity.ERROR]
        if errors:
            print(f"FAIL (atif==2.0.0 rejected valid {sub}/{case.name}): {errors}", file=sys.stderr)
            failed += 1
        else:
            checked_valid += 1

for sub, fname in [
    ("trajectories/invalid", "input.atif.jsonl"),
    ("events/invalid", "input.atif-e.jsonl"),
]:
    d = conf_dir / sub
    if not d.is_dir():
        continue
    for case in sorted(p for p in d.iterdir() if p.is_dir()):
        inp = case / fname
        findings = atif.validate(inp)
        errors = [f for f in findings if f.severity == atif.Severity.ERROR]
        if not errors:
            print(f"FAIL (atif==2.0.0 unexpectedly accepted invalid {sub}/{case.name})", file=sys.stderr)
            failed += 1
        else:
            checked_invalid += 1

if failed:
    sys.exit(1)
print(f"OK: atif==2.0.0 cross-validated {checked_valid} valid and {checked_invalid} invalid conformance fixtures")
EOF
fi
