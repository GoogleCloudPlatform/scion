#!/usr/bin/env bash
# Flags authorization checks that live inside an identity-kind guard with no
# compensating deny for the other identity kinds.
#
# This is the regression guard for ptone/scion#591. The bug was that ~24 handler
# sites wrote their authorization gate as:
#
#     if u := GetUserIdentityFromContext(ctx); u != nil {
#         decision := s.authzService.CheckAccess(ctx, u, res, action)
#         if !decision.Allowed { /* 403 */ }
#     }
#     // no else — agents and brokers skip the whole gate, silently
#
# agentIdentityWrapper implements AgentIdentity but not UserIdentity, and
# brokerIdentityImpl implements neither, so GetUserIdentityFromContext returns
# nil for both and the guard is skipped. Use s.authorize()/s.authorizeMsg()
# (pkg/hub/internal/authorize/authorize.go), which is fail-closed for every identity kind.
#
# WHAT THIS CHECKS, AND WHY NOT SOMETHING SIMPLER
#
# It deliberately does NOT flag "uses GetUserIdentityFromContext". Roughly 25
# sites use that getter legitimately, for attribution (CreatedBy/UpdatedBy,
# message sender, list filtering) — see handlers_github_app.go:121. A check that
# fired on all of them would be suppressed within a week.
#
# The signal is the *shape of the guard*, not the name of the getter. A guard is
# reported only when all three hold:
#
#   1. It opens with an identity-kind test, in either syntactic form:
#          if <ident> := GetUserIdentityFromContext(ctx); <ident> != nil {
#          if <ident>, ok := <x>.(UserIdentity); ok {
#   2. Its body performs an authorization decision — authzService.CheckAccess,
#      requireAdmin, or a hand-rolled Role() == / != "admin" comparison.
#   3. Nothing catches the identity kinds that fail the test: the block has no
#      `else`, and it does not end in an unconditional return/continue/break/
#      panic (which would mean the code after the block is the fall-through
#      deny — the shape authorizeProjectImport and handlers_env_secrets.go use).
#
# Attribution guards fail criterion 2. Guards with `} else { Forbidden(w);
# return }` fail criterion 3. Only the bypass shape is reported. (These are the
# numbered criteria above, not exit codes — see EXIT CODES below.)
#
# A third shape is reported unconditionally, because it has no benign reading —
# an explicit allow when the caller is not a user:
#
#     userIdent := GetUserIdentityFromContext(ctx)
#     if userIdent == nil {
#         return true    // "not a user, so allow"
#     }
#
# That was checkBrokerDispatchAccess and canDispatchToBroker before #591.
#
# WHAT IT CANNOT CHECK
#
# A handler with no authorization at all — handleUpdateGitHubApp before #591,
# createProjectAgent, getGroupMember — has no guard to key on and is invisible
# to any lexical rule. That gap is the route-authz manifest, issue #598.
#
# So a green run from this script is NOT a statement that the codebase is
# authorized correctly, and it must not be read as one. It says only that nobody
# has reintroduced the specific mis-shaped-guard idiom below; a route that never
# checks anything in the first place passes silently. Verifying that every route
# has an authorization check is a separate problem and is tracked in #598.
#
# Run `hack/check-authz-guards.sh --self-test` to exercise the classifier
# against a fixture covering every verdict above.
#
# Run `hack/check-authz-guards.sh --self-test-dirs` to prove the scan reaches
# every pkg/hub area directory (ptone/scion#4275): it plants that fixture as
# <tmp>/pkg/hub/<dir>/zz_planted.go for every directory in hack/area-dirs.txt,
# scans <tmp> with --root, and requires exactly the fixture's WANT guards to be
# flagged in every planted file. `--root <dir>` scans <dir> instead of the
# repository; it exists for that self-test. A relative <dir> resolves against
# the caller's working directory.
#
# EXIT CODES
#
#   0  analysed, no violations (self-tests: PASS)
#   1  analysed, violations found — the list is on stderr (self-tests: FAIL)
#   2  RESERVED — never emitted by this script
#   3  COULD NOT ANALYSE: ripgrep (rg) is not installed — nothing was examined
#   4  COULD NOT ANALYSE: no candidate files matched, the --root directory is
#      missing, or hack/area-dirs.txt is unreadable or malformed — nothing was
#      examined
#   5  COULD NOT ANALYSE: usage error (unknown argument, --root without a
#      directory, or --root with --self-test/--self-test-dirs) — nothing was
#      examined
#
# 2 is reserved and deliberately left unused, because it is the one code this
# script cannot own. GNU make flattens every non-zero recipe exit to 2, so
# anything invoked through a makefile — as this check is intended to be —
# reaches its caller as 2 no matter which code it actually returned. Reserving 2
# means a consumer seeing it knows information was lost, rather than confidently
# reporting an empty corpus when the real answer may be 22 violations. A
# meaningful code in that slot would not merely erase the distinction, it would
# assert a specific false one. Read 2 as "ask the log", never as an answer.
#
# 3 and 4 are separate from 1 on purpose. All three fail a build, which is the
# point: a run that examined no source must not be indistinguishable from a
# clean one to anything reading only the exit code, or this check becomes the
# thing it exists to prevent — a guard that never fires. But they mean different
# things to whoever reads the log. 1 is a security finding against named code;
# 3 and 4 accuse nobody.
#
# 3 and 4 are separate from each other because they ask opposite things of
# whoever has to act. 3 is a statement about the runner: the check could not
# run, install ripgrep or run it somewhere that has it, and nothing at all is
# implied about the source. 4 is a statement about the tree: the tools were
# there, the scan ran, and it was pointed at something that holds no code to
# examine — wrong cwd, partial or empty checkout. Collapsing them into one code
# leaves a caller unable to tell a broken image from a broken checkout.
#
# Both refusals print on stdout as well as stderr. Any consumer that keeps the
# exit code while reading only stdout — a CI step summary, a caller that runs
# this under `2>/dev/null` — would otherwise receive the refusal's exit code
# with none of its words, and a refusal nobody can read is barely better than
# the wrong answer it replaces.
#
# The cost, paid knowingly: anything that reads both streams as one — `2>&1`, a
# terminal, a GitHub Actions step log — sees each refusal line twice, and where
# a runner captures the two streams separately before interleaving them the
# copies need not even be adjacent. A duplicated refusal is judged the cheaper
# error than a lost one, because the duplicate is visibly a duplicate and reads
# as noise, while the loss is silent and reads as a pass. Anyone grepping this
# output for a count of refusals should deduplicate, or read one stream only.
#
# Note this differs from the exit-0-on-missing-rg convention in
# hack/check-project-compat-literals.sh; the difference is deliberate, because a
# formatting check that silently skips costs a reformat later, while an
# authorization check that silently skips ships a bypass.
set -euo pipefail

self="$(cd "$(dirname "$0")" && pwd)/$(basename "$0")"
repo="$(dirname "$(dirname "$self")")"

# refuse <code> <message>: a could-not-analyse exit, on both streams (see above).
refuse() {
  echo "check-authz-guards: $2"
  echo "check-authz-guards: $2" >&2
  exit "$1"
}

# parse_args <args...>: sets mode, root and root_set; on a usage error sets
# usage_err and returns 5. The self-test calls it in a subshell, so each
# refusal has a check that fails if the refusal is removed.
parse_args() {
  mode=scan
  root="$repo"
  root_set=0
  usage_err=""
  while [[ $# -gt 0 ]]; do
    case "$1" in
      --self-test) mode="self-test" ;;
      --self-test-dirs) mode="self-test-dirs" ;;
      --root)
        if [[ $# -lt 2 || -z "$2" ]]; then
          usage_err="--root needs a directory"
          return 5
        fi
        root="$2"
        root_set=1
        shift
        ;;
      *)
        usage_err="unknown argument $1"
        return 5
        ;;
    esac
    shift
  done
  if [[ "$mode" != scan && $root_set -eq 1 ]]; then
    usage_err="--root does not combine with --self-test or --self-test-dirs"
    return 5
  fi
  return 0
}
parse_args "$@" || refuse 5 "$usage_err — NOTHING WAS ANALYSED"

# Classifier. Walks each candidate guard with a brace-depth counter so the
# verdict depends on the block's real extent rather than on a fixed indentation
# level, and so composite literals in the body (Resource{...}) do not confuse it.
read -r -d '' classifier <<'AWK' || true
function is_opener(line) {
  return (line ~ /^[[:space:]]*(\} else )?if [A-Za-z_][A-Za-z0-9_]* := GetUserIdentityFromContext\(.*\); [A-Za-z_][A-Za-z0-9_]* != nil \{[[:space:]]*$/ ||
          line ~ /^[[:space:]]*(\} else )?if [A-Za-z_][A-Za-z0-9_]*, ok := [^;]*\.\(UserIdentity\); ok \{[[:space:]]*$/)
}
function open_block(line) {
  in_block = 1
  start = FNR
  opener = line
  sub(/^[[:space:]]+/, "", opener)
  depth = 1
  has_authz = 0
  last_body = ""
}
function count(line, re,   tmp) { tmp = line; return gsub(re, "&", tmp) }

FNR == 1 { in_block = 0; in_nil_block = 0; nil_var = ""; cur_func = "?" }

# Track the enclosing top-level function so findings can be named rather than
# merely located. Line numbers move whenever anything above them is edited; a
# function name does not, which makes both the allowlist entries and the
# reviewer checklist stable across unrelated changes. Only column-0 `func`
# matches, so closures inside a body do not clobber the name.
/^func / {
  fname = $0
  sub(/^func[[:space:]]+/, "", fname)
  sub(/^\([^)]*\)[[:space:]]*/, "", fname)
  sub(/[[:space:]]*\(.*$/, "", fname)
  cur_func = fname
}

{
  # Shape 3: an explicit "not a user, so allow" early return. Tracked separately
  # because it is a statement pair, not a guarded block.
  if (!in_block && !in_nil_block) {
    if ($0 ~ /^[[:space:]]*[A-Za-z_][A-Za-z0-9_]*[[:space:]]*:?=[[:space:]]*GetUserIdentityFromContext\(/) {
      nil_var = $0
      sub(/^[[:space:]]*/, "", nil_var)
      sub(/[[:space:]]*:?=.*$/, "", nil_var)
      next
    }
    if (nil_var != "") {
      # Tolerate blank lines and comments between the assignment and the test.
      if ($0 ~ /^[[:space:]]*$/ || $0 ~ /^[[:space:]]*\/\//) next
      if ($0 ~ ("^[[:space:]]*if[[:space:]]+" nil_var "[[:space:]]*==[[:space:]]*nil[[:space:]]*\\{[[:space:]]*$")) {
        pending_nil = nil_var
        pending_nil_line = FNR
        nil_var = ""
        in_nil_block = 1
        nil_depth = 1
        nil_last = ""
        next
      }
      nil_var = ""
    }
  }

  if (in_nil_block) {
    nil_depth += count($0, "\\{") - count($0, "\\}")
    if (nil_depth <= 0) {
      if (nil_last ~ /^[[:space:]]*return[[:space:]]+true[[:space:]]*$/) {
        printf "%s:%d: %s(): if %s == nil { ... return true } (fail-open on non-user caller)\n",
          FILENAME, pending_nil_line, cur_func, pending_nil
      }
      in_nil_block = 0
      next
    }
    if ($0 !~ /^[[:space:]]*$/ && $0 !~ /^[[:space:]]*\/\//) nil_last = $0
    next
  }

  if (in_block) {
    depth += count($0, "\\{") - count($0, "\\}")
    if (depth <= 0) {
      # This line closes the guard. Report only if an authorization decision was
      # made inside and nothing catches the other identity kinds.
      if (has_authz &&
          $0 !~ /\}[[:space:]]*else\b/ &&
          last_body !~ /^[[:space:]]*(return|continue|break|panic\()/) {
        printf "%s:%d: %s(): %s\n", FILENAME, start, cur_func, opener
      }
      in_block = 0
      # A `} else if <ident>, ok := ...` line closes one guard and opens the
      # next, so fall through to opener detection rather than skipping the line.
      if (is_opener($0)) open_block($0)
      next
    }
    if ($0 ~ /authzService\.CheckAccess/ ||
        $0 ~ /requireAdmin\(/ ||
        $0 ~ /\.Role\(\)[[:space:]]*[!=]=[[:space:]]*"admin"/) {
      has_authz = 1
    }
    if ($0 !~ /^[[:space:]]*$/ && $0 !~ /^[[:space:]]*\/\//) last_body = $0
    next
  }

  if (is_opener($0)) open_block($0)
}
AWK

# --------------------------------------------------------------------------
# Self-test: every verdict the classifier is responsible for, in one fixture.
# A `// WANT` marker sits on the line directly above a guard that must be
# flagged; `// WANT-NOT` above one that must not be. The attribution case is the
# canonical pair with the first case — same getter, opposite verdict — because
# keying on the getter name instead of the guard shape is the specific way this
# check would go wrong.
# --------------------------------------------------------------------------
# write_fixture <path>: writes the fixture to <path>.
write_fixture() {
  cat >"$1" <<'FIXTURE'
package fixture

// Authorization gate inside an identity-kind guard, no else. The #591 shape.
func (s *Server) gate(w http.ResponseWriter, r *http.Request) {
	// WANT
	if user := GetUserIdentityFromContext(ctx); user != nil {
		decision := s.authzService.CheckAccess(ctx, user, agentResource(a), ActionRead)
		if !decision.Allowed {
			Forbidden(w)
			return
		}
	}
	doTheThing()
}

// Attribution only — handlers_github_app.go:121. Same getter as the gate above,
// but it makes no authorization decision. Flagging this is the failure mode
// this check exists to avoid.
func (s *Server) attribution(w http.ResponseWriter, r *http.Request) {
	userID := ""
	// WANT-NOT
	if user := GetUserIdentityFromContext(ctx); user != nil {
		userID = user.ID()
	}
	s.setGitHubAppSecret(ctx, key, value, desc, userID)
}

// Type-assertion form of the same gate (idiom 2), no else. The composite
// literal in the body must not confuse the brace counter.
func (s *Server) assertGate(w http.ResponseWriter, r *http.Request) {
	// WANT
	if userIdent, ok := identity.(UserIdentity); ok {
		decision := s.authzService.CheckAccess(ctx, userIdent, Resource{
			Type: "project",
			ID:   project.ID,
		}, ActionRead)
		if !decision.Allowed {
			Forbidden(w)
			return
		}
	}
	writeJSON(w, http.StatusOK, body)
}

// Compensated by an else branch.
func (s *Server) withElse(w http.ResponseWriter, r *http.Request) {
	// WANT-NOT
	if userIdent, ok := identity.(UserIdentity); ok {
		decision := s.authzService.CheckAccess(ctx, userIdent, res, ActionRead)
		if !decision.Allowed {
			Forbidden(w)
			return
		}
	} else {
		Forbidden(w)
		return
	}
	doTheThing()
}

// Compensated by a fall-through deny after an unconditional return — the
// authorizeProjectImport / handlers_env_secrets.go shape.
func (s *Server) fallThrough(w http.ResponseWriter, r *http.Request) bool {
	// WANT-NOT
	if userIdent, ok := identity.(UserIdentity); ok {
		decision := s.authzService.CheckAccess(ctx, userIdent, res, ActionRead)
		if !decision.Allowed {
			Forbidden(w)
			return false
		}
		return true
	}
	Forbidden(w)
	return false
}

// Hand-rolled admin comparison rather than CheckAccess, no else.
func (s *Server) handRolled(w http.ResponseWriter, r *http.Request) {
	// WANT
	if userIdent := GetUserIdentityFromContext(ctx); userIdent != nil {
		if userIdent.Role() != "admin" && broker.CreatedBy != userIdent.ID() {
			Forbidden(w)
			return
		}
	}
	doTheThing()
}

// Shape 3 — explicit allow for non-user callers.
func (s *Server) failOpen(ctx context.Context) bool {
	userIdent := GetUserIdentityFromContext(ctx)
	// WANT
	if userIdent == nil {
		return true
	}
	return s.authzService.CheckAccess(ctx, userIdent, res, ActionRead).Allowed
}

// Same shape, but fail-closed.
func (s *Server) failClosed(ctx context.Context) bool {
	userIdent := GetUserIdentityFromContext(ctx)
	// WANT-NOT
	if userIdent == nil {
		return false
	}
	return s.authzService.CheckAccess(ctx, userIdent, res, ActionRead).Allowed
}

// Shape 3 with a comment between the assignment and the nil test. Still the
// same fail-open; the classifier must not be shaken off by the gap.
func (s *Server) failOpenCommented(ctx context.Context) bool {
	userIdent := GetUserIdentityFromContext(ctx)

	// Brokers and agents do not carry a user identity.
	// WANT
	if userIdent == nil {
		return true
	}
	return s.authzService.CheckAccess(ctx, userIdent, res, ActionRead).Allowed
}

// Nil branch mentions `return true` but does not end in an unconditional one:
// the block's own last statement denies. Not the fail-open shape.
func (s *Server) failClosedAfterBranch(ctx context.Context) bool {
	userIdent := GetUserIdentityFromContext(ctx)
	// WANT-NOT
	if userIdent == nil {
		if isInternalCaller(ctx) {
			return true
		}
		return false
	}
	return s.authzService.CheckAccess(ctx, userIdent, res, ActionRead).Allowed
}
FIXTURE
}

# fixture_want <path>: the line numbers the classifier must flag in the
# fixture at <path>, one per line: each line just below a `// WANT` marker.
fixture_want() {
  grep -n '^[[:space:]]*// WANT$' "$1" | cut -d: -f1 | awk '{print $1 + 1}'
}

if [[ "$mode" == self-test ]]; then
  fixture_dir="$(mktemp -d)"
  fixture="$fixture_dir/fixture.go"
  write_fixture "$fixture"

  want="$(fixture_want "$fixture")"
  got="$(awk "$classifier" "$fixture" | cut -d: -f2 || true)"

  if [[ "$want" == "$got" ]]; then
    echo "check-authz-guards self-test: PASS ($(grep -c '// WANT$' "$fixture") flagged, $(grep -c '// WANT-NOT$' "$fixture") correctly ignored)"
    rm -rf "$fixture_dir"
    exit 0
  fi
  echo "check-authz-guards self-test: FAIL" >&2
  echo "expected flagged lines:" >&2
  echo "$want" >&2
  echo "actual flagged lines:" >&2
  echo "$got" >&2
  rm -rf "$fixture_dir"
  exit 1
fi

# --------------------------------------------------------------------------
# Self-test over the area directories (ptone/scion#4275): the scan must
# reach every directory in hack/area-dirs.txt. The fixture is planted in each
# one under a temporary root, the real scan path runs over that root, and every
# planted file must yield exactly the fixture's WANT lines, so a directory the
# scan skipped (or a classifier that stopped firing) fails the self-test.
# --------------------------------------------------------------------------
if [[ "$mode" == self-test-dirs ]]; then
  # shellcheck source=SCRIPTDIR/lib/area-dirs.sh
  source "$repo/hack/lib/area-dirs.sh"
  list="$(read_area_dirs "$repo/hack/area-dirs.txt")" ||
    refuse 4 "self-test-dirs: hack/area-dirs.txt is unreadable or malformed — NOTHING WAS ANALYSED"
  mapfile -t areas <<<"$list"

  plant_root="$(mktemp -d)"
  trap 'rm -rf "$plant_root"' EXIT
  write_fixture "$plant_root/reference.go"
  want="$(fixture_want "$plant_root/reference.go")"
  want_n="$(printf '%s\n' "$want" | grep -c .)"
  [[ "$want_n" -gt 0 ]] || refuse 4 "self-test-dirs: the fixture has no WANT marker — NOTHING WAS ANALYSED"
  for d in "${areas[@]}"; do
    mkdir -p "$plant_root/pkg/hub/$d"
    write_fixture "$plant_root/pkg/hub/$d/zz_planted.go"
  done

  rc=0
  out="$("$self" --root "$plant_root" 2>&1)" || rc=$?
  failed=0
  if [[ $rc -ne 1 ]]; then
    echo "check-authz-guards self-test-dirs: FAIL: scan of the planted root exited $rc (want 1, violations found)" >&2
    failed=1
  fi
  for d in "${areas[@]}"; do
    got="$(printf '%s\n' "$out" | awk -v p="pkg/hub/$d/zz_planted.go:" 'index($0, p) == 1' | cut -d: -f2)"
    if [[ "$got" != "$want" ]]; then
      echo "check-authz-guards self-test-dirs: FAIL: pkg/hub/$d/zz_planted.go: flagged lines [${got//$'\n'/ }], want [${want//$'\n'/ }]" >&2
      failed=1
    fi
  done
  # Nothing but the planted guards may be reported.
  flagged="$(printf '%s\n' "$out" | grep -cE '^[^[:space:]]+\.go:[0-9]+: ' || true)"
  if [[ "$flagged" -ne $((${#areas[@]} * want_n)) ]]; then
    echo "check-authz-guards self-test-dirs: FAIL: $flagged findings reported, want $((${#areas[@]} * want_n)) (${#areas[@]} dirs x $want_n)" >&2
    failed=1
  fi
  # Usage refusals (exit 5): end to end for the two that cannot recurse, and
  # through parse_args in a subshell for every refusal, with a control.
  for a in --bogus --root; do
    rc=0; "$self" "$a" >/dev/null 2>&1 || rc=$?
    [[ $rc -eq 5 ]] || { echo "check-authz-guards self-test-dirs: FAIL: '$a' exited $rc (want 5)" >&2; failed=1; }
  done
  expect_parse() {
    local want=$1 rc=0; shift
    ( parse_args "$@" ) >/dev/null 2>&1 || rc=$?
    [[ $rc -eq $want ]] || { echo "check-authz-guards self-test-dirs: FAIL: parse_args $* returned $rc (want $want)" >&2; failed=1; }
  }
  expect_parse 5 --bogus
  expect_parse 5 --root
  expect_parse 5 --self-test --root /x
  expect_parse 5 --self-test-dirs --root /x
  expect_parse 5 --root /x --self-test-dirs
  expect_parse 0 --root /x
  if [[ $failed -ne 0 ]]; then
    echo "scan output:" >&2
    echo "$out" >&2
    exit 1
  fi
  echo "check-authz-guards self-test-dirs: PASS (${#areas[@]} dirs from hack/area-dirs.txt, $want_n planted guards flagged in each: ${areas[*]})"
  exit 0
fi

cd "$root" 2>/dev/null || refuse 4 "scan root $root is missing — NOTHING WAS ANALYSED"

# Report which tree was actually analysed, on every path.
#
# A stale checkout runs the tip's script against old source and produces output
# that is well-formed, plausible, and wrong — over-reporting looks exactly like a
# developer having missed work, and under-reporting looks like a clean build.
# Neither is detectable from the output itself, so the output has to carry its
# own provenance. Deciding whether this sha is the branch tip stays with the
# person acting on it: comparing against a remote would need either network I/O
# or a possibly-stale ref, which relocates the same lie somewhere harder to see.
provenance() {
  local sha
  if ! sha="$(git rev-parse --short HEAD 2>/dev/null)"; then
    # Covers both "not a worktree" and "git is not on PATH" — the caller cannot
    # tell those apart from here, so do not claim to.
    printf '(git unavailable or not a worktree)'
    return
  fi
  if [[ -n "$(git status --porcelain 2>/dev/null)" ]]; then
    printf '%s-dirty' "$sha"
  else
    printf '%s' "$sha"
  fi
}

if ! command -v rg >/dev/null 2>&1; then
  # 3, not 4: this says nothing about the tree, only that the instrument this
  # check measures with is absent from the runner. Printed on both streams so a
  # consumer reading either one sees why the build failed.
  msg="check-authz-guards: ripgrep (rg) not found — NOTHING WAS ANALYSED (skipped, not clean)"
  echo "$msg"
  echo "$msg" >&2
  exit 3
fi

# Narrow to files that mention the getter or the assertion at all. The
# classifier does the real work; this just keeps it off the other ~1500 Go files.
mapfile -t candidate_files < <(
  rg -l --glob '*.go' --glob '!**/*_test.go' \
    -e 'GetUserIdentityFromContext\(' \
    -e '\.\(UserIdentity\); ok \{' \
    cmd pkg extras 2>/dev/null || true
)

if [[ ${#candidate_files[@]} -eq 0 ]]; then
  # 4, not 3: the tools were there but the tree held nothing to examine.
  #
  # In this repo the getter always matches something: ~25 attribution sites use
  # it legitimately and are deliberately not being converted. Zero candidates
  # therefore means the scan ran somewhere unexpected — wrong cwd, empty or
  # partial checkout — not that the codebase is clean. If every last caller is
  # ever removed for real, fix this script deliberately rather than silencing it.
  msg="check-authz-guards: analysed $(provenance) — no candidate files matched, NOTHING WAS ANALYSED (skipped, not clean)"
  echo "$msg"
  echo "$msg" >&2
  exit 4
fi

tmp="$(mktemp)"
trap 'rm -f "$tmp"' EXIT

awk "$classifier" "${candidate_files[@]}" >"$tmp" || true

if [[ ! -s "$tmp" ]]; then
  echo "check-authz-guards: analysed $(provenance), no violations"
  exit 0
fi

# Anchored allowlist. Every entry must carry a comment stating why the guard is
# safe despite its shape. An empty allowlist is the acceptance criterion for
# #591 Part 1 — do not add entries to make a red build green. A new hit is
# either a real bypass (fix the call site with s.authorize) or a classifier
# false positive (fix this script, and extend the self-test fixture above).
#
# If an entry ever does become necessary, anchor it on file + enclosing function
# + guard shape, NOT on the line number. Line numbers move whenever anything
# above them is edited, and a stale line-anchored entry fails in the dangerous
# direction: it can drift onto an unrelated site and mask a real bypass that was
# never reviewed. Findings are printed as `file:line: function(): guard` for
# exactly this reason. Note that a function may contain more than one guard of
# the same shape (addGroupMember does), so file + function is not always unique;
# where it is not, say so in the entry's comment rather than assuming it pins
# one site.
allowed_paths=(
  # (intentionally empty)
  "^$"
)

allowlist="$(printf '%s\n' "${allowed_paths[@]}" | sed 's/\$$/:/' | paste -sd '|' -)"

violations="$(grep -Ev "$allowlist" "$tmp" || true)"
if [[ -n "$violations" ]]; then
  echo "check-authz-guards: analysed $(provenance) — confirm this is the branch tip before acting on the list below" >&2
  echo >&2
  echo "Authorization check inside an identity-kind guard with no fail-closed branch:" >&2
  echo "$violations" >&2
  echo >&2
  echo "These guards are skipped entirely for agent and broker callers, which is" >&2
  echo "the bypass class of ptone/scion#591. Replace the guard with the fail-closed" >&2
  echo "helper:" >&2
  echo >&2
  echo "    if !s.authorize(w, r, agentResource(agent), ActionDelete) { return }" >&2
  echo >&2
  echo "See pkg/hub/internal/authorize/authorize.go. If a guard is genuinely safe in this shape, add" >&2
  echo "it to allowed_paths in this script with a comment explaining why." >&2
  exit 1
fi

echo "check-authz-guards: analysed $(provenance), no violations"
