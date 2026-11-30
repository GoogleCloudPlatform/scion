#!/usr/bin/env bash
# Checks that harnesses/pi/Dockerfile's default ARG PI_VERSION matches the
# pinned @earendil-works/pi-coding-agent version in harnesses/pi/package.json
# and harnesses/pi/package-lock.json, and that the lockfile carries verified
# https://registry.npmjs.org/ tarballs and sha512- integrity hashes while the
# Dockerfile keeps the locked-path guard, npm ci, and --ignore-scripts.
#
# Why: harnesses/pi/Dockerfile only takes the locked `npm ci` path when
# PI_VERSION equals package.json's pinned version; a package-only bump (such
# as a Dependabot PR) silently falls back to an unlocked `npm install -g`
# without integrity verification and leaves the Dockerfile default stale
# (ptone/scion#10184).
#
# Severity: SECURITY-GRADE
#   - Missing required tool (node): exit 3 (nothing analysed)
#   - harnesses/pi or required files missing: exit 4 (nothing analysed)
#   - Usage error: exit 5
#   - Version mismatch or weakened pin/lockfile/Dockerfile: exit 1
#   - Clean: exit 0
#
# Usage: check-pi-harness-version.sh [--self-test]
#
# See hack/LINT-CONVENTIONS.md for conventions.
set -euo pipefail

# shellcheck source=SCRIPTDIR/lib/require-tool.sh
source "$(dirname "$0")/lib/require-tool.sh"

cd "$(dirname "$0")/.."

require_tool node check-pi-harness-version

usage() {
  echo "Usage: $0 [--self-test]" >&2
  exit 5
}

mode="check"
if [[ $# -gt 1 ]]; then
  usage
elif [[ $# -eq 1 ]]; then
  case "$1" in
    --self-test) mode="self-test" ;;
    *) usage ;;
  esac
fi

# scan DIR: verifies DIR/Dockerfile, DIR/package.json, DIR/package-lock.json.
# Returns 0 on clean, 1 on violations, 4 if DIR or required files are missing.
scan() {
  local dir="$1"
  local dockerfile="$dir/Dockerfile"
  local pkgjson="$dir/package.json"
  local lockfile="$dir/package-lock.json"

  if [[ ! -d "$dir" || ! -f "$dockerfile" || ! -f "$pkgjson" || ! -f "$lockfile" ]]; then
    echo "check-pi-harness-version: required file(s) missing under $dir (expected Dockerfile, package.json, package-lock.json)" >&2
    return 4
  fi

  node - "$dockerfile" "$pkgjson" "$lockfile" <<'EOF'
const fs = require('node:fs');

const [dockerfilePath, pkgPath, lockPath] = process.argv.slice(2);
const PKG_NAME = '@earendil-works/pi-coding-agent';
const SEMVER_RE = /^\d+\.\d+\.\d+$/;
const errors = [];

const dockerfile = fs.readFileSync(dockerfilePath, 'utf8');
const code = dockerfile
  .split(/\r?\n/)
  .filter((l) => !/^\s*#/.test(l))
  .join('\n')
  .replace(/\\\n/g, ' ');

const declMatches = [...code.matchAll(/^[ \t]*(?:ARG|ENV)\b[^\n]*\bPI_VERSION\b/gim)];
const argMatches = [...code.matchAll(/^[ \t]*ARG[ \t]+PI_VERSION=([^\s#]+)/gim)];
let dockerVer = null;
if (argMatches.length === 0) {
  errors.push(`${dockerfilePath}: missing "ARG PI_VERSION=<X.Y.Z>"`);
} else if (declMatches.length !== 1 || argMatches.length !== 1) {
  errors.push(`${dockerfilePath}: multiple ARG/ENV PI_VERSION declarations found (${Math.max(declMatches.length, argMatches.length)})`);
} else {
  dockerVer = argMatches[0][1];
  if (!SEMVER_RE.test(dockerVer)) {
    errors.push(`${dockerfilePath}: ARG PI_VERSION=${dockerVer} must be an exact X.Y.Z semver pin (no floating tags or ranges)`);
  }
}

if (/@latest|:latest|PI_VERSION=latest/i.test(code)) {
  errors.push(`${dockerfilePath}: floating "latest" tag is forbidden`);
}
if (!/\bif\s+\[\s*"\$\{PI_VERSION\}"\s*=\s*"\$\{locked_ver\}"\s*\]/.test(code)) {
  errors.push(`${dockerfilePath}: missing locked-path guard 'if [ "\${PI_VERSION}" = "\${locked_ver}" ]'`);
}
if (!/\bnpm ci\b[^;&|\n]*--ignore-scripts/.test(code)) {
  errors.push(`${dockerfilePath}: npm ci must use --ignore-scripts`);
}
if (!/\bnpm install -g\b[^;&|\n]*--ignore-scripts/.test(code)) {
  errors.push(`${dockerfilePath}: npm install -g must use --ignore-scripts`);
}
if (!code.includes(`${PKG_NAME}@\${PI_VERSION}`)) {
  errors.push(`${dockerfilePath}: missing "${PKG_NAME}@\${PI_VERSION}" reference`);
}

let pkg;
try {
  pkg = JSON.parse(fs.readFileSync(pkgPath, 'utf8'));
} catch (err) {
  errors.push(`${pkgPath}: invalid JSON (${err.message})`);
}

let pkgVer = null;
if (pkg) {
  pkgVer = pkg.dependencies && pkg.dependencies[PKG_NAME];
  if (typeof pkgVer !== 'string' || !SEMVER_RE.test(pkgVer)) {
    errors.push(`${pkgPath}: dependencies["${PKG_NAME}"] must be an exact X.Y.Z semver pin (got ${JSON.stringify(pkgVer)})`);
  }
  if (dockerVer && SEMVER_RE.test(dockerVer) && pkgVer && pkgVer !== dockerVer) {
    errors.push(
      `version mismatch: ${dockerfilePath} has ARG PI_VERSION=${dockerVer}, but ${pkgPath} pins ${PKG_NAME}@${pkgVer}. ` +
      `Bump ARG PI_VERSION in harnesses/pi/Dockerfile, regenerate harnesses/pi/package-lock.json (npm install --package-lock-only --ignore-scripts), and update docs together.`
    );
  }
}

let lock;
try {
  lock = JSON.parse(fs.readFileSync(lockPath, 'utf8'));
} catch (err) {
  errors.push(`${lockPath}: invalid JSON (${err.message})`);
}

if (lock) {
  const packages = lock.packages && typeof lock.packages === 'object' ? lock.packages : null;
  if (!packages) {
    errors.push(`${lockPath}: missing top-level "packages" map`);
  } else {
    const rootDep = packages[''] && packages[''].dependencies && packages[''].dependencies[PKG_NAME];
    if (dockerVer && SEMVER_RE.test(dockerVer) && rootDep !== dockerVer) {
      errors.push(`${lockPath}: packages[""].dependencies["${PKG_NAME}"] is ${JSON.stringify(rootDep)}, expected ${JSON.stringify(dockerVer)}`);
    }

    const lockedEntry = packages[`node_modules/${PKG_NAME}`];
    if (!lockedEntry) {
      errors.push(`${lockPath}: missing "node_modules/${PKG_NAME}" entry`);
    } else {
      if (dockerVer && SEMVER_RE.test(dockerVer) && lockedEntry.version !== dockerVer) {
        errors.push(`${lockPath}: node_modules/${PKG_NAME} resolved version is ${JSON.stringify(lockedEntry.version)}, expected ${JSON.stringify(dockerVer)}`);
      }
      if (typeof lockedEntry.integrity !== 'string' || !lockedEntry.integrity.startsWith('sha512-')) {
        errors.push(`${lockPath}: node_modules/${PKG_NAME} missing sha512- integrity hash`);
      }
    }

    for (const [entryPath, entry] of Object.entries(packages)) {
      if (entryPath === '') continue;
      if (!entry || typeof entry.resolved !== 'string' || !entry.resolved.startsWith('https://registry.npmjs.org/')) {
        errors.push(`${lockPath}: ${entryPath} resolved URL must start with https://registry.npmjs.org/`);
      }
      if (!entry || typeof entry.integrity !== 'string' || !entry.integrity.startsWith('sha512-')) {
        errors.push(`${lockPath}: ${entryPath} missing sha512- integrity hash`);
      }
    }
  }
}

if (errors.length > 0) {
  for (const e of errors) {
    console.error(`  ${e}`);
  }
  process.exit(1);
}

console.log(`  harnesses/pi pinned consistently to ${PKG_NAME}@${dockerVer}`);
EOF
}

SELF_TEST_TMP=""

self_test() {
  SELF_TEST_TMP="$(mktemp -d)"
  trap 'rm -rf "${SELF_TEST_TMP:-}"' EXIT
  local tmp="$SELF_TEST_TMP"

  write_fixture() {
    local name="$1" dver="$2" pver="$3" lroot="$4" lver="$5" linteg="$6" lres="$7" extra_flags="${8:-ok}"
    local dir="$tmp/$name"
    mkdir -p "$dir"

    local arg_lines="ARG PI_VERSION=${dver}"
    local guard_line="if [ \"\${PI_VERSION}\" = \"\${locked_ver}\" ]; then"
    local ci_line="     npm ci --prefix /opt/scion-pi --omit=dev --ignore-scripts --no-audit --no-fund"
    local global_line="     npm install -g --ignore-scripts --no-audit --no-fund \"@earendil-works/pi-coding-agent@\${PI_VERSION}\";"

    case "$extra_flags" in
      ok) ;;
      no-arg)
        arg_lines=""
        ;;
      lowercase-arg-override)
        arg_lines=$'ARG PI_VERSION='"${dver}"$'\narg PI_VERSION=1.3.0'
        ;;
      env-override)
        arg_lines=$'ARG PI_VERSION='"${dver}"$'\nENV PI_VERSION=1.3.0'
        ;;
      no-ignore-scripts-ci)
        ci_line="     npm ci --prefix /opt/scion-pi --omit=dev --no-audit --no-fund"
        ;;
      no-ignore-scripts-global)
        global_line="     npm install -g --no-audit --no-fund \"@earendil-works/pi-coding-agent@\${PI_VERSION}\";"
        ;;
      no-npm-ci)
        ci_line="     npm install --prefix /opt/scion-pi --omit=dev --ignore-scripts --no-audit --no-fund"
        ;;
      broken-if-guard)
        guard_line="if false; then"
        ;;
      multiline-ci-ignore-scripts)
        ci_line=$'     npm ci --prefix /opt/scion-pi --omit=dev \\\n       --ignore-scripts --no-audit --no-fund'
        ;;
      *)
        echo "self-test internal error: unknown extra_flags=$extra_flags" >&2
        return 1
        ;;
    esac

    cat >"$dir/Dockerfile" <<DOCKER
FROM \${BASE_IMAGE}
${arg_lines}
# --ignore-scripts: install no lifecycle scripts from the dependency tree.
# Default builds (matching package.json) install via \`npm ci\` from the committed
# package-lock.json so every transitive dependency is pinned to a verified
RUN locked_ver="\$(node -p "require('/opt/scion-pi/package.json').dependencies['@earendil-works/pi-coding-agent']")" \\
  && ${guard_line} \\
  ${ci_line} \\
     && ln -sf /opt/scion-pi/node_modules/.bin/pi /usr/local/bin/pi; \\
   else \\
  ${global_line} \\
   fi
DOCKER

    cat >"$dir/package.json" <<PKG
{
  "name": "scion-pi-image",
  "private": true,
  "dependencies": {
    "@earendil-works/pi-coding-agent": "${pver}"
  }
}
PKG

    cat >"$dir/package-lock.json" <<LOCK
{
  "name": "scion-pi-image",
  "lockfileVersion": 3,
  "packages": {
    "": {
      "dependencies": {
        "@earendil-works/pi-coding-agent": "${lroot}"
      }
    },
    "node_modules/@earendil-works/pi-coding-agent": {
      "version": "${lver}",
      "resolved": "${lres}",
      "integrity": "${linteg}"
    }
  }
}
LOCK
  }

  local ok_integ="sha512-AAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAAA=="
  local ok_res="https://registry.npmjs.org/@earendil-works/pi-coding-agent/-/pi-coding-agent-1.6.1.tgz"

  # name|dver|pver|lroot|lver|linteg|lres|extra_flags|want_exit
  local cases=(
    "clean|1.6.1|1.6.1|1.6.1|1.6.1|${ok_integ}|${ok_res}|ok|0"
    "dependabot-dockerfile-stale|1.3.0|1.6.1|1.6.1|1.6.1|${ok_integ}|${ok_res}|ok|1"
    "package-json-stale|1.6.1|1.3.0|1.6.1|1.6.1|${ok_integ}|${ok_res}|ok|1"
    "lock-resolved-stale|1.6.1|1.6.1|1.6.1|1.3.0|${ok_integ}|${ok_res}|ok|1"
    "lock-root-dep-stale|1.6.1|1.6.1|1.3.0|1.6.1|${ok_integ}|${ok_res}|ok|1"
    "caret-range-in-pkg|1.6.1|^1.6.1|1.6.1|1.6.1|${ok_integ}|${ok_res}|ok|1"
    "floating-latest-arg|latest|1.6.1|1.6.1|1.6.1|${ok_integ}|${ok_res}|ok|1"
    "missing-integrity|1.6.1|1.6.1|1.6.1|1.6.1||${ok_res}|ok|1"
    "insecure-http-resolved|1.6.1|1.6.1|1.6.1|1.6.1|${ok_integ}|http://example.com/pi.tgz|ok|1"
    "non-npmjs-resolved|1.6.1|1.6.1|1.6.1|1.6.1|${ok_integ}|https://evil.example/pi.tgz|ok|1"
    "weak-sha1-integrity|1.6.1|1.6.1|1.6.1|1.6.1|sha1-AAAAAAAAAAAAAAAAAAAAAAAAAAA=|${ok_res}|ok|1"
    "missing-arg|1.6.1|1.6.1|1.6.1|1.6.1|${ok_integ}|${ok_res}|no-arg|1"
    "lowercase-arg-override|1.6.1|1.6.1|1.6.1|1.6.1|${ok_integ}|${ok_res}|lowercase-arg-override|1"
    "env-override|1.6.1|1.6.1|1.6.1|1.6.1|${ok_integ}|${ok_res}|env-override|1"
    "missing-ignore-scripts-ci|1.6.1|1.6.1|1.6.1|1.6.1|${ok_integ}|${ok_res}|no-ignore-scripts-ci|1"
    "missing-ignore-scripts-global|1.6.1|1.6.1|1.6.1|1.6.1|${ok_integ}|${ok_res}|no-ignore-scripts-global|1"
    "missing-npm-ci|1.6.1|1.6.1|1.6.1|1.6.1|${ok_integ}|${ok_res}|no-npm-ci|1"
    "broken-locked-if-guard|1.6.1|1.6.1|1.6.1|1.6.1|${ok_integ}|${ok_res}|broken-if-guard|1"
    "multiline-ci-ignore-scripts|1.6.1|1.6.1|1.6.1|1.6.1|${ok_integ}|${ok_res}|multiline-ci-ignore-scripts|0"
  )

  local c name dver pver lroot lver linteg lres extra want got failed=0
  for c in "${cases[@]}"; do
    IFS='|' read -r name dver pver lroot lver linteg lres extra want <<<"$c"
    write_fixture "$name" "$dver" "$pver" "$lroot" "$lver" "$linteg" "$lres" "$extra"
    got=0
    scan "$tmp/$name" >/dev/null 2>&1 || got=$?
    if [[ "$got" != "$want" ]]; then
      echo "self-test FAIL: $name: exit $got, want $want" >&2
      failed=1
    fi
  done

  # Missing directory must exit 4 (security-grade fail-closed).
  got=0
  scan "$tmp/nonexistent" >/dev/null 2>&1 || got=$?
  if [[ "$got" != 4 ]]; then
    echo "self-test FAIL: missing-dir: exit $got, want 4" >&2
    failed=1
  fi

  if [[ "$failed" != 0 ]]; then
    return 1
  fi
  echo "check-pi-harness-version: self-test passed ($(( ${#cases[@]} + 1 )) cases)"
}

if [[ "$mode" == "self-test" ]]; then
  self_test
  exit $?
fi

sha="$(git rev-parse --short HEAD 2>/dev/null || echo "unknown")"
if [[ "$sha" != "unknown" && -n "$(git status --porcelain 2>/dev/null)" ]]; then
  sha="${sha}-dirty"
fi

echo "check-pi-harness-version: analysed ${sha}"
rc=0
scan "$PWD/harnesses/pi" || rc=$?
if [[ "$rc" -eq 4 ]]; then
  echo "check-pi-harness-version: analysed ${sha}: harnesses/pi files missing, nothing analysed" >&2
  exit 4
elif [[ "$rc" -ne 0 ]]; then
  echo "check-pi-harness-version: FAIL (exit $rc)" >&2
  exit 1
fi
echo "check-pi-harness-version: OK"
