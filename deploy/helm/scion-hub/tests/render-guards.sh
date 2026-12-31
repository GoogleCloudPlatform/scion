#!/usr/bin/env bash
# Render-time guard assertions for deploy/helm/scion-hub, other than the
# reserved-flag list (tests/reserved-flags.sh) and the updateStrategy
# derivation (tests/update-strategy.sh). Those two are separate because they
# were separately verified; between the three, every render-time refusal in
# _helpers.tpl has at least one case.
#
# FAILS CLOSED, same contract as its two siblings: it asserts the number of
# assertions EXECUTED against a committed total and exits 2 on a short run,
# distinct from 1 for a real failure. "The harness did not run" and "the chart
# is broken" need different reactions from whoever sees red. Absence of a
# failure is not evidence of a check.
#
# NO CI WIRING, deliberately. Phase 6 owns that and may relocate this file.
#
# WHY SO MANY CASES ASSERT THE MESSAGE AND NOT JUST THE EXIT CODE: several of
# these guards are layered, and a layered guard silently becomes a single point
# of failure the moment you assert only the outcome. Where two independent
# layers refuse the same value, there is one case per layer, and the lower layer
# is reached with --skip-schema-validation - which is how an operator reaches it
# too.
set -u

EXPECTED_TOTAL=591   # 552 (prior) + 39 (auth.oidcLogin first-class OIDC web login positive/negative guards + oauth mode bugfix).
CHART="${CHART:-$(cd "$(dirname "${BASH_SOURCE[0]}")/.." && pwd)}"
HELM="${HELM:-helm}"
# auth.sessionSecret became REQUIRED in the session-secret phase, and it is here for the same
# reason hub.baseUrl is: scion-hub.assertSessionSecret fails the render without it, so every
# BASE render would return an error string instead of manifests and every check below would
# accuse the chart of a fault it does not have. The chart will not default it - a generated
# secret rotates on every helm upgrade, invalidating every session and the JWT signing key.
BASE=(--set image.repository=r --set agents.imageRegistry=example.invalid/agents --set hub.hubId=ci-minimal --set hub.baseUrl=https://ci-minimal.example.invalid --set auth.sessionSecret=harness-not-a-real-secret --set auth.proxy.iap.audience=/projects/123456789012/locations/us-central1/services/probe-tests)   # hub.baseUrl became REQUIRED in Phase 1; see the arm below.

# A COMPLETE WEB CLIENT CREDENTIAL, for the rows that need auth.mode=oauth to
# render at all. Not folded into BASE, because several rows below exist
# specifically to assert that oauth WITHOUT this is refused - putting it in BASE
# would make those rows unwriteable, and worse, would make them look written.
# It replaces --set auth.acknowledgeOAuthUnlanded=true, which is what these rows
# carried while the credentials had no channel.
# The empty audience undoes BASE's: the chart refuses an audience under oauth,
# where it would be silently discarded.
OAUTH_WEB=(--set auth.proxy.iap.audience= --set auth.oauth.web.google.clientId=rg-web-google-id --set auth.oauth.web.google.clientSecret=rg-web-google-secret)

# TOOL-PRESENCE ARM. A MISSING TOOLCHAIN MUST NOT BE REPORTED AS A BROKEN CHART.
# Without this every helm invocation fails, every assertion fails, and the output
# accuses the chart of dropping templates when the truth is that helm is not
# installed. Found by the first person to run this suite who was not its author,
# in a container without helm, in four minutes. A mutation suite inherits its
# author's environment, so the environment is the one variable it cannot mutate
# from the inside - the same shape as axis (d), answerable only from outside.
# "Nothing was analysed" is a THIRD outcome, distinct from clean and from failing,
# and it exits 2 with the other harness errors rather than 1.
#
# 🔴 AND THE PREFLIGHT DESTROYED THE MEASUREMENT THAT AUDITS THE PREFLIGHT.
# Adding it was correct and it stays. But the way to check whether an assertion
# in this file is reason-matched or fail-open is to run it with no toolchain and
# read which lines go green - and after this arm exists, there are no lines to
# read: the run reports ASSERTIONS_EXECUTED=0 and exits before any of them. The
# two vacuous greens at :110 and :184 were found that way; :212 survived because
# by then the probe that would have shown it could no longer be run.
# IMPROVING A MEASUREMENT CAN DESTROY ITS DIAGNOSTIC VALUE.
#
# So: AUDIT=1 bypasses the arm and lets the assertions run against a broken or
# absent toolchain, which is the only way to see which of them go green anyway.
# IT CAN NEVER CERTIFY ANYTHING - an audit run exits 2 unconditionally at the
# bottom, whatever the assertions say, so it cannot be pasted into a review as a
# pass and cannot be wired into run-all.sh by accident.
AUDIT="${AUDIT:-0}"
_missing=""
for _t in "$HELM" sha256sum; do command -v "$_t" >/dev/null 2>&1 || _missing="${_missing} ${_t}"; done
if [ -n "$_missing" ] && [ "$AUDIT" != "1" ]; then
  echo "HARNESS ERROR: required tool(s) not on PATH:${_missing}"
  echo "NOTHING WAS ANALYSED. This is not a passing run, and it is NOT a chart failure."
  echo "  To see WHICH assertions go green anyway - the fail-open audit - re-run with AUDIT=1."
  echo "  That mode exits 2 no matter what it prints. It is an instrument, not a verdict."
  echo "ASSERTIONS_EXECUTED=0"
  exit 2
fi
if [ "$AUDIT" = "1" ]; then
  echo "=================================================================="
  echo "AUDIT MODE. The tool-presence arm is BYPASSED. Missing:${_missing:- (none)}"
  echo "Every 'ok' below is a SUSPECT, not a result: it is an assertion that"
  echo "passed without the toolchain it claims to exercise. This run exits 2."
  echo "=================================================================="
fi

# BASE-VIABILITY ARM, AND IT IS THE SAME ARGUMENT AS THE TOOL-PRESENCE ARM ABOVE
# ONE STEP IN. A missing toolchain makes every render fail; so does a BASE that
# no longer satisfies the chart's required values, and the output is worse,
# because it is not empty - it is every assertion confidently blaming the guard
# it was aimed at. MEASURED: Phase 1 made hub.baseUrl required, and this suite
# emitted 77 failures reading "refused, but NOT by the reserved-flag guard" and
# "rejected with the WRONG message". Every one of those sentences was false. The
# guards were fine; BASE was.
#
# A REQUIRED VALUE ADDED BY A LATER PHASE INVALIDATES EVERY BASE IN THIS SUITE AT
# ONCE, AND NOTHING ABOUT IT IS SPECIFIC TO hub.baseUrl. Adding the flag fixes
# today; this arm is what makes the NEXT one arrive as one honest line instead of
# seventy-seven misleading ones. Exit 2, not 1: an unrenderable BASE means the run
# is not evidence about the chart, in either direction.
if ! _bv="$("$HELM" template t "$CHART" "${BASE[@]}" 2>&1)" || [ -z "$_bv" ]; then
  echo "HARNESS ERROR: BASE alone does not render, so no assertion below tests what it says it tests."
  echo "  This is almost always a newly-REQUIRED value that BASE does not set."
  printf '%s\n' "$_bv" | sed 's/^/  | /' | head -5
  echo "NOTHING WAS ANALYSED. This is not a passing run, and it is NOT a chart failure."
  echo "ASSERTIONS_EXECUTED=0"
  exit 2
fi
unset _bv

executed=0
failed=0

render() { "$HELM" template t "$CHART" "${BASE[@]}" "$@" 2>&1; }

# reject <label> <substring the message MUST contain> <helm args...>
reject() {
  local label="$1" want="$2"; shift 2
  executed=$((executed + 1))
  local out
  if out="$(render "$@")"; then
    echo "FAIL  rendered but must reject: ${label}"; failed=$((failed + 1)); return
  fi
  case "$out" in
    *'%!'*)
       # gd-p1-dev's guard, adopted: a printf verb mismatch in _helpers.tpl
       # renders %!s(<nil>) inside a message whose wording still matches, so the
       # substring check below would go green on a diagnostic that shows the
       # operator nothing. Checked first because it is the more specific failure.
       echo "FAIL  ${label}: the refusal message could not render its own value (%!)"
       echo "        got:  $(printf '%s' "$out" | tr '\n' ' ' | cut -c1-200)"
       failed=$((failed + 1)) ;;
    *"$want"*) echo "ok    rejected: ${label}" ;;
    *) echo "FAIL  ${label}: rejected with the WRONG message"
       echo "        want: ${want}"
       echo "        got:  $(printf '%s' "$out" | tr '\n' ' ' | cut -c1-200)"
       failed=$((failed + 1)) ;;
  esac
}

# accept <label> <helm args...>
accept() {
  local label="$1"; shift
  executed=$((executed + 1))
  local out
  if out="$(render "$@")"; then
    echo "ok    accepted: ${label}"
  else
    echo "FAIL  rejected but must accept: ${label}"
    echo "        $(printf '%s' "$out" | tr '\n' ' ' | cut -c1-200)"
    failed=$((failed + 1))
  fi
}

echo "== credential guard, NAME axis =="
# The round-1 secret check inspected values only, so --admin-token=hunter2 was
# accepted: the value "hunter2" has no credential shape. The name axis is what
# catches it, and this row is the reason the axis exists.
reject "--admin-token=hunter2"    "names credential material" --set hub.args[0]=--admin-token=hunter2
reject "--api-key"                "names credential material" --set hub.args[0]=--api-key=abc
reject "--gh-pat"                 "names credential material" --set hub.args[0]=--gh-pat=abc
reject "--private-key"            "names credential material" --set hub.args[0]=--private-key=abc
reject "--upstream-password"      "names credential material" --set hub.args[0]=--upstream-password=abc
reject "--x-credential"           "names credential material" --set hub.args[0]=--x-credential=abc

echo "== NAME axis: the separator must not decide whether the guard runs =="
# F2. Every one of these was ACCEPTED, and the word list already contained the
# word that should have caught each. The match was anchored to the hyphen alone,
# so a dotted or camelCase convention walked straight through - and dotted flag
# names are exactly where "password" turns up in the wild. The fix normalises the
# separator; the list is still nine words long. Lengthening it would have been
# the same defect with more entries.
reject "--admin.token"            "names credential material" --set hub.args[0]=--admin.token=hunter2
reject "--admin:token"            "names credential material" --set hub.args[0]=--admin:token=hunter2
reject "--adminToken (camelCase)" "names credential material" --set hub.args[0]=--adminToken=hunter2
reject "--adminAPIKey (acronym)"  "names credential material" --set hub.args[0]=--adminAPIKey=hunter2
reject "--spring.datasource.password" "names credential material" --set hub.args[0]=--spring.datasource.password=hunter2
reject "--auth/token"             "names credential material" --set hub.args[0]=--auth/token=hunter2
reject "--db.credential"          "names credential material" --set hub.args[0]=--db.credential=x
# The camelCase split happens before lowering, so it is destroyed by any caller
# that pre-lowers. It WAS: the flag path passed an already-lowered name while the
# positional path passed a raw one, so --adminToken was rejected as a positional
# and accepted as a flag. Both paths are pinned here; a fix to one is not a fix.
reject "adminToken as a positional" "names credential material" --set hub.args[0]=adminToken=hunter2
# POSITIVE TWINS FOR THE NEW SEPARATORS. The trailing-segment anchor is what makes
# the list usable at all: a flag NAMED for a credential carries one, a flag named
# ABOUT one does not. Matching every segment instead of the last would reject all
# of these, and they are the reason the fix is a better tokeniser and not a
# broader match.
accept "--tokenTtl"               --set hub.args[0]=--tokenTtl=5m
accept "--maxTokens"              --set hub.args[0]=--maxTokens=10
accept "--secret.manager.project" --set hub.args[0]=--secret.manager.project=p
accept "--passwordMinLength"      --set hub.args[0]=--passwordMinLength=8

echo "== credential guard, VALUE axis =="
reject "DSN with userinfo"  "embeds credentials in a URL" --set 'hub.args[0]=--upstream=postgres://scion:hunter2@10.0.0.1/scion'

echo "== F3: a / in the password must not silence the URL guard =="
# EVERY ONE OF THESE RENDERED CLEAN before F3, with the password on argv. The old
# password class was [^/@[:space:]]+, so a slash left the regex no path to the
# terminating @ and the guard went quiet. The control below - the same password
# with the slash removed - was refused, which is what made this anti-correlated
# with the mistake: the operator who percent-encodes correctly was protected and
# the one carrying a raw slash was not.
#
# THESE ROWS ARE THE COST OF ANY FUTURE NARROWING OF THAT PATTERN. The disclosed
# residual below is a standing temptation to tighten it; if you do, run these
# first and count how many go quiet.
reject "pw with a slash"        "embeds credentials in a URL" --set 'hub.args[0]=--upstream=postgres://u:a/b@10.0.0.1/scion'
reject "pw slash, empty user"   "embeds credentials in a URL" --set 'hub.args[0]=--upstream=redis://:S3cr3t/Xy@10.0.0.1:6379'
reject "pw with two slashes"    "embeds credentials in a URL" --set 'hub.args[0]=--upstream=mysql://u:p/w/d@host:3306/db'
# THE COMMA IS ESCAPED BECAUSE --set SPLITS ON IT, and the first version of this
# row proved the point the hard way: helm never planted the value at all, failing
# with `key "h2:27017/db" has no value`. That is a REJECTION, so an exit-code-only
# assertion would have gone green on an arm that never reached the chart.
#
# So this row asserts the REDACTED DSN rather than the message wording. It is the
# stronger claim: it can only appear if the comma survived --set, if the URL guard
# was the guard that fired, and if the redactor rewrote the userinfo. If a future
# helm changes its escaping, this goes red instead of quietly degrading into a
# single-host arm that still passes.
reject "mongodb replica set"    'mongodb://REDACTED@h1:27017,h2:27017/db' --set 'hub.args[0]=--upstream=mongodb://u:p/w@h1:27017\,h2:27017/db'
reject "amqp vhost"             "embeds credentials in a URL" --set 'hub.args[0]=--upstream=amqp://u:a/b@rabbit:5672/vhost'
reject "pw ends in a slash"     "embeds credentials in a URL" --set 'hub.args[0]=--upstream=postgres://u:abc/@10.0.0.1/scion'
reject "pw is a single slash"   "embeds credentials in a URL" --set 'hub.args[0]=--upstream=postgres://u:/@10.0.0.1/scion'

# THE OTHER DIRECTION, WHICH IS THE HALF THAT KEEPS GETTING SKIPPED. Widening the
# password class to admit "/" is only safe if the authority-terminator tail holds
# these three quiet. Without that tail, "user:pass@" matched anywhere inside a
# query string and each of these was refused.
accept "DSN with no userinfo"     --set 'hub.args[0]=--upstream=postgres://10.0.0.1:5432/scion'
accept "email in a query string"  --set 'hub.args[0]=--upstream=https://api.example.com/v1/users?filter=a:b@c.com'
accept "explicit port, @ in query" --set 'hub.args[0]=--upstream=https://example.com:8080/path?e=a@b'

# 🔴 KNOWN FALSE POSITIVE, PINNED DELIBERATELY. THIS ROW ASSERTS A DEFECT.
# A URL with an explicit port AND an @ in its path is refused: the port reads as
# the password and the path segment as the host, and no URI grammar distinguishes
# them from userinfo. The pre-F3 pattern accepted this, so it is a real regression
# on this one shape, taken knowingly - 7 silent credential leaks traded for 1 loud
# refusal of an unusual URL.
#
# DO NOT DELETE THIS ROW TO MAKE A FIX GO GREEN. If you narrow the pattern and
# reclaim this arm, this row goes red - that is the row WORKING. Flip it to
# accept() and delete this comment, having first re-run the seven fire rows above.
reject "KNOWN FP: port + @ in path" "embeds credentials in a URL" --set 'hub.args[0]=--upstream=https://example.com:8080/a@b/c'
reject "ghp_ prefix"        "shape of a credential"       --set 'hub.args[0]=--x=ghp_AAAAAAAAAAAAAAAAAAAA'
reject "sk- prefix"         "shape of a credential"       --set 'hub.args[0]=--x=sk-proj-A1b2C3d4E5f6G7h8I9j0'
# 🔴 THE ROW BELOW WAS AN accept FOR MOST OF TODAY AND THAT WAS MY DEFECT, NOT A
# TRADE. In 215a6f85 I added length floors to the credential alternation, which
# made "sk-9A" render clean, and I INVERTED THIS ROW -- a production reject row
# inherited from main, where its witness read "sk-AAAAAAAAAAAA" -- so that my own
# suite would go green on the change. It did. That is precisely the problem: the
# suite could no longer show me the casualty, because I had deleted the row that
# WAS the casualty. Restored to reject by me, gd-p0-dev, 2026-08-17.
#
# RATIFIED BY gd-em AND gke-deploy-lead AFTER I DISCLOSED IT: NOTHING IN THIS
# BRANCH MAY WEAKEN A PRODUCTION reject ROW, and any diff flipping an
# accept/reject verb must list the row in the PR description with a reason.
reject "short sk- string"   "shape of a credential"       --set 'hub.args[0]=--x=sk-9A'
reject "AKIA prefix"        "shape of a credential"       --set 'hub.args[0]=--x=AKIAABCDEFGH1234'
# ORDERING PIN. Both messages are rejections, and asserting WHICH one fires is
# what keeps a guard from taking credit for a catch it did not make. This row
# was "whitespace guard wins" until the credential check moved from a list of
# named subtrees to a walk of the whole of .Values: the walk applies the VALUE
# axis to hub.args before the argv guard runs at all, so the credential axis now
# genuinely makes this catch rather than inheriting it.
#
# Nothing is given up by retargeting it. The walk shadows the VALUE axis ONLY -
# measured, the whitespace and name axes still answer from the argv guard at
# deployment.yaml, which is what the two whitespace rows and the underscore rows
# above pin. Whitespace-on-argv reachability is therefore still asserted; it is
# just no longer asserted through a PEM.
#
# One cost, recorded because it will confuse someone: helm cites the template it
# was rendering when the walk failed, which is serviceaccount.yaml, not the
# Deployment that owns argv. The message names values.hub.args[0] so the PATH is
# right, but the FILE in the citation is not where the operator should look.
reject "PEM header (value axis wins)"       "shape of a credential" --set 'hub.args[0]=--x=-----BEGIN RSA PRIVATE KEY-----'
# Keep both PEM rows. They no longer differ in which guard catches them, but
# they still differ in shape, and the helper is shared: Phase 1 and Phase 3 call
# it on environment values where a multi-line PEM is legal and this is the catch.
reject "PEM in a positional"                "shape of a credential" --set 'hub.args[0]=x=-----BEGIN RSA PRIVATE KEY-----'

echo "== VALUE axis: ONE SCALAR LEAF CAN BE MULTI-LINE =="
# Every other row on this axis plants a BARE scalar, which sits at the start of
# the string and so satisfies "^" for free. That made the whole axis look anchored
# when it was not: a YAML block scalar - which is what annotations carrying an
# embedded config blob look like - hid any prefixed token behind a leading line.
# Worst on "-----BEGIN ", since PEM is multi-line BY DEFINITION.
#
# These use a values FILE, not --set: --set cannot express a newline in a scalar,
# and a fixture that silently plants one line is a row that measures nothing.
MLTMP="$(mktemp -d)"; trap 'rm -rf "$MLTMP"' EXIT
ml() { # ml <file> <block scalar body>
  { printf 'hub:\n  hubId: fixed-id\n  podAnnotations:\n    example.com/blob: |\n'
    printf '%b\n' "$2"; } > "$MLTMP/$1.yaml"
  # PERTURBATION ASSERT: prove the leaf really is multi-line before reading a result.
  local n; n=$(awk '/^      /{c++} END{print c+0}' "$MLTMP/$1.yaml")
  [ "$n" -ge 2 ] || { echo "FAIL  fixture $1 is not multi-line (${n} line(s)) - row measures nothing"; failed=$((failed + 1)); return 1; }
}
ml pem   "      owner: platform-eng\n      -----BEGIN RSA PRIVATE KEY-----\n      MIIEowIBAAKCAQEA\n      -----END RSA PRIVATE KEY-----" \
  && reject "PEM block on a non-first line"  "shape of a credential" -f "$MLTMP/pem.yaml"
ml tokln "      owner: platform-eng\n      ghp_A1b2C3d4E5f6G7h8\n      tier: gold" \
  && reject "R3: credential alone on LINE 2 of a scalar" "shape of a credential" -f "$MLTMP/tokln.yaml"
# These two are why (?m) alone was not enough: the credential is MID-line, after
# "token: ", so a line-start anchor never reaches it. They need the widened class.
ml tokkv "      owner: platform-eng\n      token: ghp_A1b2C3d4E5f6G7h8\n      tier: gold" \
  && reject "token after 'token: ' in a leaf" "shape of a credential" -f "$MLTMP/tokkv.yaml"
ml pemkv "      owner: platform-eng\n      key: -----BEGIN RSA PRIVATE KEY-----" \
  && reject "PEM after 'key: ' in a leaf"     "shape of a credential" -f "$MLTMP/pemkv.yaml"
# R-b: PEM INDENTED, which is how a PEM actually appears when someone pastes one
# under a key in a block scalar. The extra two spaces survive the block's own
# indent stripping, so the header is preceded by whitespace rather than sitting
# at column 0 - a configuration no other row here plants.
ml pemind "      cert:\n        -----BEGIN RSA PRIVATE KEY-----\n        MIIEowIBAAKCAQEA" \
  && reject "PEM indented under a key"        "shape of a credential" -f "$MLTMP/pemind.yaml"

echo "== ANCHOR CLASS: the credential is not at offset 0, and the leaf is ONE LINE =="
# THE DEFECT WAS NEVER MULTI-LINE. "(^|=)" required the credential at offset 0 or
# immediately after "="; ANY other preceding byte silenced the check. Every row
# above plants a bare scalar or a "--flag=" form, so the whole axis sat on the one
# side of the defect where the anchor happens to hold, and reported green.
#
# These rows are SINGLE-LINE on purpose. A multi-line witness makes this look like
# a narrower bug than it is and invites a line-start fix, which closes one of the
# seven known arms and leaves the likeliest one - a plain "token: <secret>" pair -
# still silent.
sl() { # sl <file> <single-line leaf value>, planted as a QUOTED scalar
  { printf 'hub:\n  hubId: fixed-id\n  podAnnotations:\n'
    printf "    example.com/blob: %s\n" "$2"; } > "$MLTMP/$1.yaml"
  # PERTURBATION ASSERT: one line, and the value really reached the file.
  local n; n=$(awk '/example.com\/blob:/{c++} END{print c+0}' "$MLTMP/$1.yaml")
  [ "$n" -eq 1 ] || { echo "FAIL  fixture $1 did not plant a single leaf (${n})"; failed=$((failed + 1)); return 1; }
}
sl a3   "'token: ghp_A1b2C3d4E5f6G7h8I9j0K1l2M3n4O5p6Q7r8'" \
  && reject "single-line 'token: <tok>'"      "shape of a credential" -f "$MLTMP/a3.yaml"
sl a4   "'Authorization: Bearer ghp_A1b2C3d4E5f6G7h8I9j0K1l2M3n4O5p6Q7r8'" \
  && reject "single-line 'Bearer <tok>'"      "shape of a credential" -f "$MLTMP/a4.yaml"
sl a5   "' ghp_A1b2C3d4E5f6G7h8I9j0K1l2M3n4O5p6Q7r8'" \
  && reject "ONE leading space before a token" "shape of a credential" -f "$MLTMP/a5.yaml"
# A quoted credential inside a JSON blob. The preceding byte is a double quote,
# which is neither "=" nor whitespace nor a colon - the configuration that a
# hand-listed set of separators misses and a negated token class catches.
sl aq   "'{\"tok\":\"ghp_A1b2C3d4E5f6G7h8I9j0K1l2M3n4O5p6Q7r8\"}'" \
  && reject "token after a double quote"      "shape of a credential" -f "$MLTMP/aq.yaml"

echo "== the walk checks BOTH SIDES of the colon =="
# A credential written as an annotation KEY rendered clean: the walk recursed on
# values and never inspected names. A key reaches exactly the same readers as a
# value.
{ printf 'hub:\n  hubId: fixed-id\n  podAnnotations:\n'
  printf '    ghp_A1b2C3d4E5f6G7h8I9j0K1l2M3n4O5p6Q7r8: mine\n'; } > "$MLTMP/k1.yaml"
reject "credential as an annotation KEY" "shape of a credential" -f "$MLTMP/k1.yaml"
# AND THE MESSAGE MUST NOT PRINT THE KEY IT CAUGHT. Everywhere else the source
# path interpolates the key so the operator can find the leaf; here the key IS
# the secret, so the path stops at the parent. Asserted, not assumed.
executed=$((executed + 1))
_kout="$(render -f "$MLTMP/k1.yaml")"
case "$_kout" in
  *ghp_A1b2C3d4E5f6G7h8*) echo "FAIL  the key-check message printed the credential it caught"
                          failed=$((failed + 1)) ;;
  *"a map key"*)          echo "ok    key-check message locates the leaf without printing it" ;;
  *) echo "FAIL  key-check message did not name the surface"; failed=$((failed + 1)) ;;
esac
# R2 PAIRING (gd-p3-rev, ratified by gd-em 14:20Z at CRITICAL). The key-position
# reject above only means something beside a VALUE-position row planted in THE
# SAME MAP. Without it, "the key axis fires" and "this fixture shape fires for
# some other reason" are the same observation. Same annotation map, same
# credential, other side of the colon.
{ printf 'hub:\n  hubId: fixed-id\n  podAnnotations:\n'
  printf '    example.com/tok: ghp_A1b2C3d4E5f6G7h8I9j0K1l2M3n4O5p6Q7r8\n'; } > "$MLTMP/k2.yaml"
reject "same credential in VALUE position" "shape of a credential" -f "$MLTMP/k2.yaml"
# ⚠ THE PATH IN THESE MESSAGES DOES NOT ROUND-TRIP, and that is known and not
# fixed here (gd-em 14:27Z §5). "values.hub.nodeSelector.cloud.google.com/pool"
# is ambiguous between a dotted KEY and four nested maps, and dotted keys are
# ordinary in this chart -- "cloud.google.com/gke-spot" is in its own values.
# Still far better than no path. Not a defect this commit undertakes to repair.
# KEYS GET THE VALUE AXIS, NOT THE NAME AXIS, AND THIS IS THE ROW THAT PINS IT.
# The name axis hard-fails on an underscore because pflag rejects one in a flag
# name. Annotation keys are not flags, and underscores are legal in them, so
# routing keys through the name axis would reject an ordinary label.
accept "ordinary key with an underscore" \
  --set 'hub.podAnnotations.app_version=1.2'

echo "== THE READINESS PATH IS /readyz, AND NOTHING ELSE =="
# R6 (gd-p3-rev's sweep, made gd-em's own at 14:20Z). "/readyz" appeared ZERO
# times across all six committed test scripts while two probes in deployment.yaml
# depend on it. It is a hard constraint on this project -- the path is /readyz,
# NOT /api/v1/readyz and NOT the legacy health-z path -- and until the rows below it was protected
# by nothing at all. A constraint that lives only in a brief is not a constraint.
#
# TWO ASSERTIONS, POSITIVE AND EXHAUSTIVE, BECAUSE EITHER ALONE IS WEAK. The
# count row alone passes if a second probe is added pointing somewhere wrong and
# a correct one is deleted. The no-other-path row alone passes VACUOUSLY if the
# probes stop rendering altogether -- zero paths is zero wrong paths. Together
# they pin "exactly two, and both of them /readyz".
# STRUCTURAL, NOT BY VALUE SHAPE. Only a `path:` that is a direct child of an
# `httpGet:` mapping is a probe (or lifecycle-hook) path, so that is the only
# `path:` this section reads. Volume `items` entries (the settings Secret
# projects `path: settings.yaml`) and hostPath volumes are skipped because they
# are not under httpGet, whatever their value looks like. Both quote styles are
# unwrapped, and a relative value is read with a leading slash added, because
# Kubernetes does not require one on an httpGet path and the kubelet adds it
# when it builds the URL. Flow-style `httpGet: {path: ...}` is not parsed; the
# chart renders block style, and the self-test row below pins what is parsed.
_httpget_paths() {
  awk '
    function ind(s) { match(s, /^ */); return RLENGTH }
    /^[[:space:]]*$/ { next }
    inblk && ind($0) <= hind { inblk = 0 }
    inblk && $0 ~ /^[[:space:]]*(- )?path:/ {
      v = $0
      sub(/^[[:space:]]*(- )?path:[[:space:]]*/, "", v)
      sub(/[[:space:]]+#.*$/, "", v); sub(/[[:space:]]+$/, "", v)
      if (v ~ /^".*"$/ || v ~ /^\047.*\047$/) v = substr(v, 2, length(v) - 2)
      if (substr(v, 1, 1) != "/") v = "/" v
      print v
    }
    /^[[:space:]]*(- )?httpGet:[[:space:]]*$/ { inblk = 1; hind = ind($0) }
  '
}
# THE EXTRACTOR'S OWN CHECK. A synthetic manifest with one probe path in each
# form the extractor must read, and two non-probe `path:` lines it must skip.
executed=$((executed + 1))
_synthetic='      livenessProbe:
        httpGet:
          path: "/dq"
          port: http
      startupProbe:
        httpGet:
          path: \047/sq\047
      readinessProbe:
        httpGet:
          path: relative
          httpHeaders:
            - name: X
              value: y
      volumes:
        - name: s
          secret:
            items:
              - key: settings.yaml
                path: settings.yaml
        - name: h
          hostPath:
            path: /var/data'
_synthetic="$(printf '%b' "$_synthetic")"
_synthgot="$(printf '%s\n' "$_synthetic" | _httpget_paths | tr '\n' ' ')"
if [ "$_synthgot" = "/dq /sq /relative " ]; then
  echo "ok    the httpGet path extractor reads double-quoted, single-quoted and relative paths and skips volume paths"
else
  echo "FAIL  the httpGet path extractor read [${_synthgot}] from the synthetic manifest; expected [/dq /sq /relative ]"
  failed=$((failed + 1))
fi
executed=$((executed + 1))
_probeout="$("$HELM" template t "$CHART" "${BASE[@]}" -s templates/deployment.yaml 2>&1)"
_nready=$(printf '%s\n' "$_probeout" | _httpget_paths | grep -cx '/readyz' || true)
if [ "$_nready" -eq 2 ]; then
  echo "ok    both probes point at /readyz (exactly 2)"
else
  echo "FAIL  expected exactly 2 httpGet paths of /readyz in the Deployment, got ${_nready}"
  failed=$((failed + 1))
fi
# Whole chart, not just the Deployment: an httpGet path introduced in any other
# template is in scope for this constraint too.
executed=$((executed + 1))
_nother=$(render | _httpget_paths | grep -cvx '/readyz' || true)
if [ "$_nother" -eq 0 ]; then
  echo "ok    no probe path other than /readyz renders anywhere in the chart"
else
  echo "FAIL  ${_nother} probe path(s) other than /readyz render:"
  render | _httpget_paths | grep -vx '/readyz' | sed 's/^/        /'
  failed=$((failed + 1))
fi

echo "== THE FALSE-POSITIVE SET: prose this pattern REFUSES, pinned as its cost =="
# 🔴 REWRITTEN BY ME, gd-p0-dev, 2026-08-17, REPLACING A COMMENT I ALSO WROTE
# EARLIER TODAY (215a6f85) THAT SAID THE OPPOSITE. The old block introduced these
# as negative controls proving that length floors kept ordinary English
# renderable. The floors are gone -- no floor can separate a 40-character real
# key from a 40-character legitimate string, which is a closed-form result and
# not a tuning failure -- so these values are REFUSED now, and the rows say so.
#
# FLIP, DO NOT DELETE. Every reject row below is a KNOWN FALSE POSITIVE. If you
# narrow the pattern and reclaim one, its row goes red: THAT IS THE ROW WORKING,
# and the repair is to flip it back to accept() with a note, NEVER to delete it.
# A deleted FP row is a cost that has stopped being counted.
#
# FRAME, BECAUSE SIX IS NOT A COVERAGE FIGURE: these are 6 rows from a corpus I
# built by hand. The production aperture is 32 distinct legitimate values over 19
# rendered surfaces (gd-p3-rev, 14:08Z, measured with real helm). THIS IS A
# SAMPLE AND MUST NOT BE READ AS THE FALSE-POSITIVE SET. It exists so the cost is
# visible in the suite at all, not so that it is quantified here.
#
# AND THE COST DID NOT RISE. Against the pattern shipping in main the FP count is
# IDENTICAL -- 608/1368, 32 distinct, before and after -- because dropping "(?i)"
# removes two while the anchor fix adds two. Membership changes; size does not.
# The two rows immediately below are the OUT side of that swap, and they are what
# make it a swap rather than an assertion.
sl h1 "'SK-Hynix-pool'"   && accept "SK-Hynix-pool (an FP under (?i), reclaimed)"  -f "$MLTMP/h1.yaml"
sl h2 "'akia12345678'"    && accept "akia12345678 (an FP under (?i), reclaimed)"   -f "$MLTMP/h2.yaml"
# The IN side. Both are the ANCHOR's price, NOT the prefix list's -- the prefixes
# below are byte-identical to main's. Anyone reaching for the alternation to
# reclaim these is editing the wrong half of the expression.
sl p1 "'sk-learn pipeline'"       && reject "KNOWN FP, FLIP DONT DELETE: prose 'sk-learn pipeline'" "shape of a credential" -f "$MLTMP/p1.yaml"
sl p2 "'xoxb-team'"               && reject "KNOWN FP, FLIP DONT DELETE: prose 'xoxb-team'"         "shape of a credential" -f "$MLTMP/p2.yaml"
sl p3 "'my sk-8 skateboard deck'" && reject "KNOWN FP, FLIP DONT DELETE: prose 'sk-8 skateboard'"   "shape of a credential" -f "$MLTMP/p3.yaml"
sl p4 "'avoid xoxb-style naming'" && reject "KNOWN FP, FLIP DONT DELETE: prose 'xoxb-style naming'" "shape of a credential" -f "$MLTMP/p4.yaml"
sl p5 "'/opt/sk-tools/bin'"       && reject "KNOWN FP, FLIP DONT DELETE: path '/opt/sk-tools/bin'"  "shape of a credential" -f "$MLTMP/p5.yaml"
ml prose "      note: the sk-8 connector is documented\n      tier: gold" \
  && reject "KNOWN FP, FLIP DONT DELETE: prose 'sk-8' in a leaf" "shape of a credential" -f "$MLTMP/prose.yaml"
# 🛑 THIS ONE DID NOT FLIP, AND IT IS THE ONLY ROW IN THE BLOCK THAT
# DISCRIMINATES. "task-force" contains "sk-f", but the byte in front of it is
# "a", which IS in the token class, so the anchor never engages. Measured, not
# reasoned: of the seven prose rows this block used to carry, six refuse and this
# one still renders.
# IF THIS ROW EVER GOES RED, THE ANCHOR CLASS HAS BEEN WIDENED INTO A PLAIN
# SUBSTRING SEARCH and every English word containing a prefix becomes a refusal.
# The six rows above cannot detect that -- they are red either way.
ml task  "      note: owned by a task-force team\n      tier: gold" \
  && accept "mid-word sk- in 'task-force' is NOT matched" -f "$MLTMP/task.yaml"
ml clean "      owner: platform-eng\n      tier: gold" \
  && accept "credential-free multi-line leaf"   -f "$MLTMP/clean.yaml"

echo "== the failure message must not print what it caught =="
# TWO CONDITIONS, AND THE FIRST ONE IS THE POINT. This was a bare negative -
# "the output does not contain hunter2" - which an EMPTY output satisfies
# perfectly. With no helm the render produced nothing, grep found nothing, and
# this printed "ok credential redacted", certifying a redaction guard that had
# not been consulted. Same family as a reject() satisfied by a missing binary,
# found by applying rev-2's rule to my own file rather than to theirs.
# So: establish that the guard actually fired, THEN assert the absence.
executed=$((executed + 1))
_out="$(render --set 'hub.args[0]=--upstream=postgres://scion:hunter2@10.0.0.1/scion')"
case "$_out" in
  *"embeds credentials in a URL"*)
    case "$_out" in
      *hunter2*) echo "FAIL  the credential guard leaked the password into its own error message"; failed=$((failed + 1)) ;;
      *) echo "ok    credential redacted in the failure message" ;;
    esac ;;
  *) echo "FAIL  credential redaction: the guard did not fire, so redaction was never tested"
     echo "        got: $(printf '%s' "$_out" | tr '\n' ' ' | cut -c1-160)"
     failed=$((failed + 1)) ;;
esac

# THE SAME ASSERTION WITH A SLASH IN THE PASSWORD, AND IT IS NOT A DUPLICATE.
# Detection and redaction are TWO DIFFERENT REGEXES in _helpers.tpl. The detector
# carries an authority-terminator tail; the redactor deliberately does not, which
# makes the redactor a strict SUPERSET of the detector. That relationship is the
# only thing guaranteeing every caught string is redactable.
#
# If someone edits one pattern and not the other - the obvious maintenance
# mistake, since they sit on adjacent lines and look interchangeable -
# regexReplaceAll matches nothing, returns the value UNCHANGED, and %q prints the
# whole DSN INCLUDING THE PASSWORD into the CI log. The failure is invisible from
# the exit code: the guard still refuses, still exits 1, still prints a
# correct-sounding message. Only the password's presence in it gives it away.
#
# The slash matters: it is the character the detector was widened for, so this is
# the arm that goes red first if the two patterns drift apart.
executed=$((executed + 1))
_out="$(render --set 'hub.args[0]=--upstream=postgres://scion:S3cr3t/Xy@10.0.0.1/scion')"
case "$_out" in
  *"embeds credentials in a URL"*)
    case "$_out" in
      *"S3cr3t/Xy"*) echo "FAIL  slash-bearing password LEAKED into the guard's own error message"
                     echo "        the detector and the redactor have drifted apart in _helpers.tpl"
                     failed=$((failed + 1)) ;;
      *) echo "ok    slash-bearing credential redacted in the failure message" ;;
    esac ;;
  *) echo "FAIL  slash redaction: the guard did not fire, so redaction was never tested"
     echo "        got: $(printf '%s' "$_out" | tr '\n' ' ' | cut -c1-160)"
     failed=$((failed + 1)) ;;
esac

echo "== underscore reachability =="
# Not input validation. The name pattern needs a hyphen or start-of-string
# before "secret", so SESSION_SECRET passed through unchanged matches NOTHING -
# the guard would render, read as applied, and miss precisely the value it was
# added for. These rows assert it fails loudly instead.
reject "--session_secret" "contains an underscore" --set hub.args[0]=--session_secret=x
reject "--api_key"        "Translate"              --set hub.args[0]=--api_key=x
reject "--pod_namespace"  "contains an underscore" --set hub.args[0]=--pod_namespace=x

echo "== whitespace on argv =="
reject "leading space"  "leading or trailing whitespace" --set 'hub.args[0]= --verbose'
reject "embedded space" "contains whitespace"            --set 'hub.args[0]=--log-level debug'
# THE EMBEDDED-WHITESPACE GUARD IS GATED ON hasPrefix "-" (_helpers.tpl, the
# "contains whitespace" refusal). A POSITIONAL carrying whitespace is not covered
# by it at all. This row pins that boundary so nobody reads the row above as
# "argv rejects whitespace" - it rejects whitespace in FLAGS.
accept "positional with spaces (whitespace guard is flag-only)" \
  --set 'hub.args[0]=plain positional with spaces'

echo "== argv, ANCHOR CLASS, attributed BY MESSAGE TEXT =="
# WHY ATTRIBUTION AND NOT PASS/FAIL. Several prefixed argv forms are refused today
# by the WHITESPACE guard rather than the credential guard - a different guard,
# with a different purpose, that the operator satisfies by not typing a space. A
# harness recording only "did it fail" books those as credential coverage and
# concludes argv is guarded. These rows name the message, so the whitespace axis
# cannot take credit for a catch the value axis did not make.
#
# THE CLEANEST DISCRIMINATOR IS A POSITIONAL, AND THE REASON IS NOT WHAT IT LOOKS
# LIKE. "cert:-----BEGIN RSA PRIVATE KEY-----" was reported as escaping because it
# contains no whitespace. It contains four spaces. It escapes because it does not
# begin with "-", so the whitespace guard above never examines it, which leaves
# the value axis as the only thing standing between a PEM and the manifest.
reject "positional 'cert:<PEM>' (value axis, not whitespace)" \
  "shape of a credential" --set 'hub.args[0]=cert:-----BEGIN RSA PRIVATE KEY-----'
reject "positional 'Authorization: Bearer <tok>'" \
  "shape of a credential" --set 'hub.args[0]=Authorization: Bearer ghp_A1b2C3d4E5f6G7h8I9j0K1l2M3n4O5p6Q7r8'

echo "== POSITIVE TWINS: the false-positive baseline =="
# Without these the suite passes by refusing everything. Each is a near-miss
# chosen to sit just inside a guard's boundary: -token-ttl and -max-tokens
# contain "token", -secret-manager-project contains "secret",
# -password-min-length contains "password", -keycloak-realm is auth-adjacent.
accept "--token-ttl"              --set hub.args[0]=--token-ttl=5m
accept "--max-tokens"             --set hub.args[0]=--max-tokens=100
accept "--secret-manager-project" --set hub.args[0]=--secret-manager-project=p
accept "--keycloak-realm"         --set hub.args[0]=--keycloak-realm=r
accept "--password-min-length"    --set hub.args[0]=--password-min-length=8
accept "--enable-debug"           --set hub.args[0]=--enable-debug
accept "a plain positional"       --set hub.args[0]=extra
accept "no extra args at all"

echo "== hub.hubId =="
reject "hubId empty"      "hubId" --set hub.hubId=""
reject "hubId whitespace" "hubId" --set 'hub.hubId= h '

echo "== two-layer guards: ONE CASE PER LAYER =="
# uid/gid 0 and an empty image.repository are each refused twice, independently.
# The schema fires first; --skip-schema-validation removes that layer and proves
# the helper stands alone. Asserting only the outcome would let either layer be
# deleted with the row still green - which is how a real two-layer guard once got
# "corrected" into a schema-only one here.
reject "runAsUser 0, schema layer"   "greater than or equal to 1" --set hub.securityContext.runAsUser=0
reject "runAsGroup 0, schema layer"  "greater than or equal to 1" --set hub.securityContext.runAsGroup=0
reject "runAsUser 0, helper layer"   "runAsUser may not be 0"     --skip-schema-validation --set hub.securityContext.runAsUser=0
reject "runAsGroup 0, helper layer"  "runAsGroup may not be 0"    --skip-schema-validation --set hub.securityContext.runAsGroup=0
reject "runAsUser negative, helper layer" "runAsUser must be >= 1" --skip-schema-validation --set hub.securityContext.runAsUser=-1
reject "runAsUser non-integer string, helper layer" "must be an integer >= 1 or null" --skip-schema-validation --set-string hub.securityContext.runAsUser=abc
# Real YAML float64 fixtures (not --set, which parses 1.5 as a string) so these
# rows exercise the fractional float64 branch of scion-hub.validatedSecurityContext.
printf 'hub:\n  securityContext:\n    runAsUser: 1.5\n' > "$MLTMP/sc-float-uid.yaml"
printf 'hub:\n  securityContext:\n    runAsGroup: 1.5\n' > "$MLTMP/sc-float-gid.yaml"
reject "runAsUser fractional float, helper layer" "must be an integer >= 1 or null" --skip-schema-validation -f "$MLTMP/sc-float-uid.yaml"
reject "runAsGroup negative, helper layer" "runAsGroup must be >= 1" --skip-schema-validation --set hub.securityContext.runAsGroup=-1
reject "runAsGroup null, helper layer" "runAsGroup is required" --skip-schema-validation --set hub.securityContext.runAsGroup=null
reject "runAsGroup fractional float, helper layer" "runAsGroup must be an integer >= 1" --skip-schema-validation -f "$MLTMP/sc-float-gid.yaml"
reject "runAsUser > MaxInt32, schema layer" "less than or equal to" --set hub.securityContext.runAsUser=2147483648
reject "runAsGroup > MaxInt32, schema layer" "less than or equal to" --set hub.securityContext.runAsGroup=2147483648
reject "runAsUser MaxInt64 overflow, helper layer" "runAsUser must be <= 2147483647" --skip-schema-validation --set hub.securityContext.runAsUser=9223372036854775807
reject "runAsGroup MaxInt64 overflow, helper layer" "runAsGroup must be <= 2147483647" --skip-schema-validation --set hub.securityContext.runAsGroup=9223372036854775807
reject "hub.securityContext non-map scalar, helper layer" "hub.securityContext must be a mapping" --skip-schema-validation --set hub.securityContext=bad
reject "image.repository empty, schema layer" "String length must be greater than or equal to 1" --set image.repository=""
reject "image.repository empty, helper layer" "image.repository is required" --skip-schema-validation --set image.repository=""

echo "== hub.securityContext.runAsUser default omission vs explicit override =="
# By default hub.securityContext.runAsUser is null and MUST be omitted from the
# rendered pod and container securityContexts so kubelet enforces runAsNonRoot
# against the image's own USER directive (failing admission on USER root images
# with CreateContainerConfigError instead of silently overriding UID 0 -> 1000).
# Pod-level runAsGroup MUST also be omitted when runAsUser is null because
# containerd rejects pod sandboxes that set runAsGroup without runAsUser; every
# container still sets runAsGroup at container level.
executed=$((executed + 1))
_sc_def="$(render -s templates/deployment.yaml)"
_sc_def_pod_nonroot="$(printf '%s\n' "$_sc_def" | grep -cE '^        runAsNonRoot: true$' || true)"
_sc_def_ctr_nonroot="$(printf '%s\n' "$_sc_def" | grep -cE '^            runAsNonRoot: true$' || true)"
_sc_def_pod_gid="$(printf '%s\n' "$_sc_def" | grep -cE '^        runAsGroup:' || true)"
_sc_def_ctr_gid="$(printf '%s\n' "$_sc_def" | grep -cE '^            runAsGroup: 1000$' || true)"
if ! printf '%s\n' "$_sc_def" | grep -qE '^kind: Deployment$'; then
  echo "FAIL  default securityContext omission: render produced no Deployment"
  failed=$((failed + 1))
elif [ "$_sc_def_pod_nonroot" -eq 1 ] && [ "$_sc_def_ctr_nonroot" -eq 2 ] \
  && [ "$_sc_def_pod_gid" -eq 0 ] && [ "$_sc_def_ctr_gid" -eq 2 ] \
  && ! printf '%s\n' "$_sc_def" | grep -qE 'runAsUser:'; then
  echo "ok    default render sets runAsNonRoot on pod+containers (init-scion-home + hub), omits runAsUser & pod runAsGroup, keeps container runAsGroup: 1000"
else
  echo "FAIL  default render securityContext shape wrong (pod_nonroot=${_sc_def_pod_nonroot} ctr_nonroot=${_sc_def_ctr_nonroot} pod_gid=${_sc_def_pod_gid} ctr_gid=${_sc_def_ctr_gid})"
  failed=$((failed + 1))
fi
unset _sc_def _sc_def_pod_nonroot _sc_def_ctr_nonroot _sc_def_pod_gid _sc_def_ctr_gid

# Explicit non-zero runAsUser MUST still render both runAsUser and runAsGroup on
# pod and container securityContexts (for operators matching a custom NFS export
# owner or Terraform hub-gke's explicit hub_run_as_uid).
executed=$((executed + 1))
_sc_exp="$(render -s templates/deployment.yaml --set hub.securityContext.runAsUser=2001 --set hub.securityContext.runAsGroup=2002)"
_sc_exp_pod_uid="$(printf '%s\n' "$_sc_exp" | grep -cE '^        runAsUser: 2001$' || true)"
_sc_exp_ctr_uid="$(printf '%s\n' "$_sc_exp" | grep -cE '^            runAsUser: 2001$' || true)"
_sc_exp_pod_gid="$(printf '%s\n' "$_sc_exp" | grep -cE '^        runAsGroup: 2002$' || true)"
_sc_exp_ctr_gid="$(printf '%s\n' "$_sc_exp" | grep -cE '^            runAsGroup: 2002$' || true)"
if ! printf '%s\n' "$_sc_exp" | grep -qE '^kind: Deployment$'; then
  echo "FAIL  explicit runAsUser override: render produced no Deployment"
  failed=$((failed + 1))
elif [ "$_sc_exp_pod_uid" -eq 1 ] && [ "$_sc_exp_ctr_uid" -eq 2 ] \
  && [ "$_sc_exp_pod_gid" -eq 1 ] && [ "$_sc_exp_ctr_gid" -eq 2 ] \
  && printf '%s\n' "$_sc_exp" | grep -qE 'runAsNonRoot: true'; then
  echo "ok    explicit runAsUser=2001, runAsGroup=2002 renders both fields on pod and containers (init-scion-home + hub)"
else
  echo "FAIL  explicit runAsUser=2001, runAsGroup=2002: pod_uid=${_sc_exp_pod_uid} ctr_uid=${_sc_exp_ctr_uid} pod_gid=${_sc_exp_pod_gid} ctr_gid=${_sc_exp_ctr_gid}"
  failed=$((failed + 1))
fi
unset _sc_exp _sc_exp_pod_uid _sc_exp_ctr_uid _sc_exp_pod_gid _sc_exp_ctr_gid

# Explicit null (--set hub.securityContext.runAsUser=null) must behave the same
# as the default and omit runAsUser and pod-level runAsGroup rather than
# rendering runAsUser: 0 or failing.
executed=$((executed + 1))
_sc_null="$(render -s templates/deployment.yaml --set hub.securityContext.runAsUser=null)"
_sc_null_pod_gid="$(printf '%s\n' "$_sc_null" | grep -cE '^        runAsGroup:' || true)"
_sc_null_ctr_gid="$(printf '%s\n' "$_sc_null" | grep -cE '^            runAsGroup: 1000$' || true)"
if ! printf '%s\n' "$_sc_null" | grep -qE '^kind: Deployment$'; then
  echo "FAIL  explicit runAsUser=null: render produced no Deployment"
  failed=$((failed + 1))
elif printf '%s\n' "$_sc_null" | grep -qE 'runAsNonRoot: true' \
  && [ "$_sc_null_pod_gid" -eq 0 ] && [ "$_sc_null_ctr_gid" -eq 2 ] \
  && ! printf '%s\n' "$_sc_null" | grep -qE 'runAsUser:'; then
  echo "ok    explicit hub.securityContext.runAsUser=null matches default pod/container securityContext shape"
else
  echo "FAIL  explicit hub.securityContext.runAsUser=null: pod_gid=${_sc_null_pod_gid} ctr_gid=${_sc_null_ctr_gid} or runAsUser rendered"
  failed=$((failed + 1))
fi
unset _sc_null _sc_null_pod_gid _sc_null_ctr_gid

# Large integer UIDs must format as plain decimals (1000000), never scientific
# notation (1e+06) after round-tripping through validatedSecurityContext's YAML.
executed=$((executed + 1))
_sc_big="$(render -s templates/deployment.yaml --set hub.securityContext.runAsUser=1000000)"
_sc_big_cnt="$(printf '%s\n' "$_sc_big" | grep -cE '^[[:space:]]+runAsUser: 1000000$' || true)"
if ! printf '%s\n' "$_sc_big" | grep -qE '^kind: Deployment$'; then
  echo "FAIL  large runAsUser=1000000: render produced no Deployment"
  failed=$((failed + 1))
elif [ "$_sc_big_cnt" -eq 3 ]; then
  echo "ok    large hub.securityContext.runAsUser=1000000 renders as plain decimal on pod, init-scion-home, and hub"
else
  echo "FAIL  large hub.securityContext.runAsUser=1000000: expected 3 decimal lines, got ${_sc_big_cnt}"
  failed=$((failed + 1))
fi
unset _sc_big _sc_big_cnt

echo "== startup budget: A PRODUCT, WHICH NO PER-FIELD SCHEMA BOUND CAN EXPRESS =="
# Every one of these rendered clean with the schema FULLY ACTIVE before the
# assertion existed. There is no --skip-schema-validation row because there is
# nothing in the schema to skip - that absence is the finding, not an omission.
reject "periodSeconds=1 gives 60s"  "the startup budget is too short" --set probes.startup.periodSeconds=1
reject "2 x 60 gives 120s"          "= 120s"                          --set probes.startup.periodSeconds=2
reject "startup off, liveness on"   "holds the liveness probe off"    --set probes.startup.enabled=false --set probes.liveness.enabled=true
accept "default 5 x 60 = 300s"
accept "startup off AND liveness off"  --set probes.startup.enabled=false
# FIXTURE FOR A REMOVED SCHEMA BOUND. failureThreshold's minimum went from 60 to
# 1 because the old bound rejected SAFE configurations (10 x 30 = 300s) while
# admitting unsafe ones (1 x 60 = 60s) - wrong, not merely weak. Both rows below
# set failureThreshold BELOW 60, which the old bound refused outright, and they
# differ only in the period: the pair can pass only if the guard reads the product.
reject "threshold 30, product 150s" "the startup budget is too short" --set probes.startup.failureThreshold=30
accept "threshold 30, product 300s" --set probes.startup.failureThreshold=30 --set probes.startup.periodSeconds=10
reject "sub-60 threshold is the HELPER's refusal, not a shadow of the old bound" \
       "the startup budget is too short" --skip-schema-validation --set probes.startup.failureThreshold=30

echo "== HA routes under auth.mode proxy: the chart renders what the preflight reads =="
# The routes are isHADeployment's (cmd/server_foreground.go), carried in
# scion-hub.haRoutes; the hub's own tripwire test (cmd/server_ha_preflight_test.go)
# asserts the same three. Under auth.mode proxy the preflight then checks the
# IAP audience's shape and the transport block, and the chart refuses an HA
# render that would fail it. Under oauth those gates are not reached.
#
# EACH NEGATIVE ASSERTS WHICH ROUTE FIRED. The routes overlap - postgres implies
# gcs by schema rule, and gcs plus proxy is route 3 - so each row names its own.
#
# POSTGRES NEEDS THE CLOUD SQL VALUES. --set database.driver=postgres on its own
# is refused because the chart reaches Postgres only through the Cloud SQL Auth
# Proxy; without these the rows below would measure that refusal instead.
CLOUDSQL_SET=(
  --set cloudsql.enabled=true
  --set cloudsql.instanceConnectionName=my-project:us-central1:db-1
  --set database.auth=iam
  --set database.name=scion
  --set serviceAccount.gcpServiceAccount=hub@my-project.iam.gserviceaccount.com
)
# The transport block the proxy preflight requires. Probe strings, not credentials.
TRANSPORT=(
  --set auth.transport.mode=iap
  --set auth.transport.oidcAudience=probe-rg-oauth-client.apps.googleusercontent.com
  --set auth.transport.platformAuthSa=probe-rg@probe-project.iam.gserviceaccount.com
)
GCS=(--set storage.provider=gcs --set storage.bucket=b)
PG=(--set database.driver=postgres "${GCS[@]}" "${CLOUDSQL_SET[@]}")

reject "r1: hub.extraEnv sets K_SERVICE, proxy, no transport" "hub.extraEnv sets K_SERVICE" \
  --set 'hub.extraEnv[0].name=K_SERVICE' --set 'hub.extraEnv[0].value=svc'
reject "r2: postgres + gcs auto-enables server.hub.ha, proxy, no transport" "server.hub.ha is true" \
  "${PG[@]}"
reject "r2b: explicit hub.ha=true, proxy, no transport" "server.hub.ha is true" \
  --set hub.ha=true
reject "r3: gcs storage with proxy auth, no transport" "storage.provider is gcs and auth.mode is proxy" \
  "${GCS[@]}"
reject "an HA proxy refusal names the transport mode it needs" "must be iap - set auth.transport.mode: iap" \
  "${GCS[@]}"
# The preflight reads oidc_audience as TrimRight(TrimSpace(x), "/"), so a value
# of only slashes is empty to it. The render-time check must strip them too.
reject "HA, oidcAudience of only slashes" "oidc_audience is empty once surrounding whitespace and trailing slashes are removed" \
  "${GCS[@]}" --set auth.transport.mode=iap --set-string 'auth.transport.oidcAudience=//' \
  --set auth.transport.platformAuthSa=probe-rg@probe-project.iam.gserviceaccount.com

# POSITIVE TWINS, ONE PER ROUTE: each refusal clears once the values the
# preflight reads are supplied, and by nothing else.
accept "r1 + transport" \
  --set 'hub.extraEnv[0].name=K_SERVICE' --set 'hub.extraEnv[0].value=svc' "${TRANSPORT[@]}"
accept "r2 + transport" "${PG[@]}" "${TRANSPORT[@]}"
accept "r2b: explicit hub.ha=true + transport" --set hub.ha=true "${TRANSPORT[@]}"
accept "r3 + transport" "${GCS[@]}" "${TRANSPORT[@]}"
# Under oauth the IAP gates sit inside `if cfg.Auth.Mode == "proxy"`, so an HA
# oauth shape needs none of them.
accept "postgres + gcs under oauth, no IAP or transport values" \
  "${PG[@]}" --set auth.mode=oauth "${OAUTH_WEB[@]}"
reject "cloudrun_invoker transport on an HA proxy shape" "must be iap" \
  "${GCS[@]}" --set auth.transport.mode=cloudrun_invoker \
  --set auth.transport.platformAuthSa=probe-rg@probe-project.iam.gserviceaccount.com
reject "hub.extraEnv may not set SCION_SERVER_HUB_HA" "SCION_SERVER_HUB_HA" \
  --set 'hub.extraEnv[0].name=SCION_SERVER_HUB_HA' --set 'hub.extraEnv[0].value=true'
reject "config.extra may not flip server.hub.ha" "disagrees with the chart's effective HA setting" \
  --set config.extra.server.hub.ha=true

# THE OVER-TRIGGER DIRECTION. A deployment that is not HA must not be asked for
# transport. K_SERVICE with an empty value is not a route: the hub reads
# os.Getenv != "", so a guard written on the name alone would refuse it.
accept "K_SERVICE present but with an explicit empty value" \
  --set 'hub.extraEnv[0].name=K_SERVICE' --set 'hub.extraEnv[0].value='
accept "an unrelated extraEnv name"       --set 'hub.extraEnv[0].name=NOT_K_SERVICE' --set 'hub.extraEnv[0].value=svc'
accept "sqlite + local storage + oauth"   --set auth.mode=oauth "${OAUTH_WEB[@]}"

# Cloud SQL proxy sidecar securityContext under default runAsUser: null vs
# explicit runAsUser override (pod omits runAsGroup when runAsUser is null;
# both cloud-sql-proxy and hub containers carry runAsGroup: 1000).
executed=$((executed + 1))
_sc_cs_def="$(render -s templates/deployment.yaml "${PG[@]}" "${TRANSPORT[@]}")"
_sc_cs_def_nr="$(printf '%s\n' "$_sc_cs_def" | grep -cE '^[[:space:]]+runAsNonRoot: true$' || true)"
_sc_cs_def_pod_gid="$(printf '%s\n' "$_sc_cs_def" | grep -cE '^        runAsGroup:' || true)"
_sc_cs_def_ctr_gid="$(printf '%s\n' "$_sc_cs_def" | grep -cE '^            runAsGroup: 1000$' || true)"
if ! printf '%s\n' "$_sc_cs_def" | grep -qE 'name: cloud-sql-proxy'; then
  echo "FAIL  cloudsql default securityContext: render produced no cloud-sql-proxy container"
  failed=$((failed + 1))
elif [ "$_sc_cs_def_nr" -eq 4 ] && [ "$_sc_cs_def_pod_gid" -eq 0 ] \
  && [ "$_sc_cs_def_ctr_gid" -eq 3 ] \
  && ! printf '%s\n' "$_sc_cs_def" | grep -qE 'runAsUser:'; then
  echo "ok    cloudsql default render omits runAsUser & pod runAsGroup, sets container runAsGroup: 1000 on init-scion-home + proxy + hub"
else
  echo "FAIL  cloudsql default securityContext: nr=${_sc_cs_def_nr} pod_gid=${_sc_cs_def_pod_gid} ctr_gid=${_sc_cs_def_ctr_gid}"
  failed=$((failed + 1))
fi
unset _sc_cs_def _sc_cs_def_nr _sc_cs_def_pod_gid _sc_cs_def_ctr_gid

executed=$((executed + 1))
_sc_cs_exp="$(render -s templates/deployment.yaml "${PG[@]}" "${TRANSPORT[@]}" --set hub.securityContext.runAsUser=2001)"
_sc_cs_exp_uid="$(printf '%s\n' "$_sc_cs_exp" | grep -cE '^[[:space:]]+runAsUser: 2001$' || true)"
_sc_cs_exp_gid="$(printf '%s\n' "$_sc_cs_exp" | grep -cE '^[[:space:]]+runAsGroup: 1000$' || true)"
if ! printf '%s\n' "$_sc_cs_exp" | grep -qE 'name: cloud-sql-proxy'; then
  echo "FAIL  cloudsql explicit securityContext: render produced no cloud-sql-proxy container"
  failed=$((failed + 1))
elif [ "$_sc_cs_exp_uid" -eq 4 ] && [ "$_sc_cs_exp_gid" -eq 4 ]; then
  echo "ok    cloudsql explicit runAsUser=2001 sets runAsUser and runAsGroup on pod, init-scion-home, proxy, and hub"
else
  echo "FAIL  cloudsql explicit runAsUser=2001: expected 4 uid and 4 gid lines, got uid=${_sc_cs_exp_uid} gid=${_sc_cs_exp_gid}"
  failed=$((failed + 1))
fi
unset _sc_cs_exp _sc_cs_exp_uid _sc_cs_exp_gid
accept "the chart defaults, no route"

echo "== auth.proxy.iap.audience =="
# Required on every proxy render: initHubServer and initWebServer both refuse
# iap with no audience. Its SHAPE is checked only on HA shapes, as the hub
# checks it only in validateHostedHAPreflight. Two layers per case, because
# config.extra and --skip-schema-validation reach the template without the schema.
reject "proxy with no audience, schema layer"   "auth.proxy.iap.audience" \
  --set auth.proxy.iap.audience=
reject "proxy with no audience, template layer" "no IAP audience is set" \
  --skip-schema-validation --set auth.proxy.iap.audience=
reject "whitespace-only audience, template layer" "no IAP audience is set" \
  --skip-schema-validation --set 'auth.proxy.iap.audience=  '
accept "HA, backendServices audience" \
  "${GCS[@]}" "${TRANSPORT[@]}" --set auth.proxy.iap.audience=/projects/123456789012/global/backendServices/5555555555555555555
accept "HA, audience with a trailing slash (the hub trims it)" \
  "${GCS[@]}" "${TRANSPORT[@]}" --set auth.proxy.iap.audience=/projects/123456789012/global/backendServices/5555555555555555555/
reject "HA, malformed audience, schema layer" "auth.proxy.iap.audience" \
  "${GCS[@]}" "${TRANSPORT[@]}" --set auth.proxy.iap.audience=my-iap-audience
reject "HA, malformed audience, template layer" "isSupportedIAPAudience" \
  --skip-schema-validation "${GCS[@]}" "${TRANSPORT[@]}" --set auth.proxy.iap.audience=my-iap-audience
reject "HA, audience with an empty segment, template layer" "isSupportedIAPAudience" \
  --skip-schema-validation "${GCS[@]}" "${TRANSPORT[@]}" --set auth.proxy.iap.audience=/projects//global/backendServices/1
accept "non-HA, malformed audience (the hub checks the shape only on HA)" \
  --set auth.proxy.iap.audience=my-iap-audience
reject "audience set under auth.mode oauth" "but auth.mode is" \
  --set auth.mode=oauth "${OAUTH_WEB[@]}" --set auth.proxy.iap.audience=/projects/123456789012/global/backendServices/5555555555555555555
reject "config.extra overwrites the audience the chart writes" "config.extra overwrites" \
  --set config.extra.server.auth.proxy.iap.audience=/projects/123456789012/global/backendServices/6666666666666666666

echo "== auth.proxy.provider =="
reject "jwt provider, schema layer"   "auth.proxy.provider" --set auth.proxy.provider=jwt
reject "jwt provider, template layer" "config.existingSecret" --skip-schema-validation --set auth.proxy.provider=jwt
reject "header provider, template layer" "initWebServer" --skip-schema-validation --set auth.proxy.provider=header

echo "== auth.transport =="
reject "oidcAudience with no transport mode" "set while auth.transport.mode is" \
  --set auth.transport.oidcAudience=probe-rg-oauth-client.apps.googleusercontent.com
reject "platformAuthSa with mode none" "set while auth.transport.mode is" \
  --set auth.transport.mode=none --set auth.transport.platformAuthSa=probe-rg@probe-project.iam.gserviceaccount.com
reject "unknown transport mode, schema layer" "auth.transport.mode" --set auth.transport.mode=bogus
reject "unknown transport mode, template layer" "must be one of" --skip-schema-validation --set auth.transport.mode=bogus
reject "iap transport with no oidcAudience" "requires auth.transport.oidcAudience" \
  --set auth.transport.mode=iap --set auth.transport.platformAuthSa=probe-rg@probe-project.iam.gserviceaccount.com
reject "cloudrun_invoker with no platformAuthSa" "requires auth.transport.platformAuthSa" \
  --set auth.transport.mode=cloudrun_invoker
accept "cloudrun_invoker with platformAuthSa, non-HA" \
  --set auth.transport.mode=cloudrun_invoker --set auth.transport.platformAuthSa=probe-rg@probe-project.iam.gserviceaccount.com
accept "transport mode none, nothing else" --set auth.transport.mode=none
reject "config.extra camelCase transport key" "That spelling binds nothing" \
  --set config.extra.server.auth.transport.oidcAudience=probe-rg-oauth-client.apps.googleusercontent.com
reject "config.extra camelCase platformAuthSA" "That spelling binds nothing" \
  --set config.extra.server.auth.transport.platformAuthSA=probe-rg@probe-project.iam.gserviceaccount.com

echo "== oauth mode requires a complete web client credential =="
# THIS SECTION REPLACES auth.acknowledgeOAuthUnlanded, and the replacement is not
# like-for-like. The acknowledgement asked the operator to CONFIRM the deployment
# would be unusable; these rows assert the chart REFUSES to render it. An
# acknowledgement is satisfiable by anyone in a hurry, and the thing it guarded
# against - a hub that starts, binds, passes /readyz and refuses every login - is
# not a thing an operator should be able to opt into by typing true.
#
# TWO LAYERS, so two rows per case, per this file's convention. The schema layer
# is what an operator hits; the template layer is what they hit with
# --skip-schema-validation, and it is the one that must hold, because config.extra
# reaches the settings document without passing through the schema at all.
#
# THE SCHEMA ROWS DISCRIMINATE, and that is asserted rather than assumed: the
# id-only row demands the message name clientSecret and the secret-only row
# demands clientId. A schema that listed both halves whatever was missing would
# satisfy a looser pair of substrings while telling the operator nothing.
reject "oauth, no credentials, schema layer"  "clientId" \
  --set auth.mode=oauth --set auth.proxy.iap.audience=
reject "oauth, clientId only, schema layer"   "clientSecret" \
  --set auth.mode=oauth --set auth.proxy.iap.audience= --set auth.oauth.web.google.clientId=rg-id
reject "oauth, clientSecret only, schema layer" "clientId" \
  --set auth.mode=oauth --set auth.proxy.iap.audience= --set auth.oauth.web.google.clientSecret=rg-sec

reject "oauth, no credentials, template layer" "no complete OAuth web client credential is present" \
  --skip-schema-validation --set auth.mode=oauth --set auth.proxy.iap.audience=
reject "oauth, clientId only, template layer"  "google (has client_id, missing client_secret)" \
  --skip-schema-validation --set auth.mode=oauth --set auth.proxy.iap.audience= --set auth.oauth.web.google.clientId=rg-id
reject "oauth, clientSecret only, template layer" "google (has client_secret, missing client_id)" \
  --skip-schema-validation --set auth.mode=oauth --set auth.proxy.iap.audience= --set auth.oauth.web.google.clientSecret=rg-sec

# CLI CREDENTIALS DO NOT SUBSTITUTE FOR WEB ONES, and this row is the reason the
# guard walks the web subtree specifically instead of asking "is server.oauth
# non-empty". The hub keys its login check by client type
# (OAuthService.IsProviderConfiguredForClient, pkg/hub/oauth.go), so a complete cli credential renders, validates, looks like configuration in
# the Secret, and satisfies no browser login. A guard written on presence rather
# than on client type passes this input.
reject "complete cli credential does not satisfy oauth mode" "no complete OAuth web client credential is present" \
  --set auth.mode=oauth --set auth.proxy.iap.audience= \
  --set config.extra.server.oauth.cli.google.client_id=rg-cli-id \
  --set config.extra.server.oauth.cli.google.client_secret=rg-cli-secret

# THE SPELLING GUARD, WHICH IS THE ONE THAT CAUGHT ME. settings.yaml binds
# client_id/client_secret (V1OAuthProviderConfig, pkg/config/settings_v1.go);
# clientId/clientSecret is the SCION_SERVER_* environment mapper's spelling
# (OAuthProviderConfig, pkg/config/hub_config.go). Measured both directions in
# harness/zz_p3_oauth_settings_probe_test.go: snake_case binds, camelCase leaves
# the field empty with no error from yaml.v3. I wrote the positive case in
# camelCase and expected it to pass.
#
# The first row carries a COMPLETE google credential as well, so the missing- and
# incomplete-credential guards above cannot be what refuses it. Without that, the
# row would go green on the wrong refusal and the spelling guard could be deleted
# without turning anything red.
reject "camelCase via config.extra, oauth mode" "server.oauth.web.github.clientId" \
  --set auth.mode=oauth "${OAUTH_WEB[@]}" \
  --set config.extra.server.oauth.web.github.clientId=rg-camel
# AND IT IS NOT GATED ON auth.mode. A misspelled credential is inert in proxy
# mode too - it just is not load-bearing there yet, which is exactly the state in
# which a wrong spelling gets committed and survives until the mode changes.
reject "camelCase via config.extra, proxy mode" "server.oauth.web.github.clientId" \
  --set auth.mode=proxy \
  --set config.extra.server.oauth.web.github.clientId=rg-camel

accept "oauth with a complete google web credential" --set auth.mode=oauth "${OAUTH_WEB[@]}"
accept "oauth with a complete github web credential" --set auth.mode=oauth --set auth.proxy.iap.audience= \
  --set auth.oauth.web.github.clientId=rg-gh-id --set auth.oauth.web.github.clientSecret=rg-gh-secret
# config.extra IS A FIRST-CLASS WAY TO MEET THE REQUIREMENT, not a bypass of it.
# The guard reads the rendered document, so an operator who supplies
# server.oauth.web themselves has supplied it, and a guard that insisted on
# auth.oauth.web specifically would refuse a correct deployment.
accept "credentials supplied through config.extra in snake_case" --set auth.mode=oauth --set auth.proxy.iap.audience= \
  --set config.extra.server.oauth.web.google.client_id=rg-extra-id \
  --set config.extra.server.oauth.web.google.client_secret=rg-extra-secret
# WITH AN EXTERNAL SETTINGS SECRET THE CHART RENDERS NO SETTINGS DOCUMENT, so
# there is nothing to inspect and nothing to refuse. Asserting this keeps the
# guard from growing into a claim about a file the chart cannot see.
accept "oauth with no credentials but an external settings Secret" \
  --set auth.mode=oauth --set auth.proxy.iap.audience= --set agents.imageRegistry= --set config.existingSecret=operator-owned

# THE POSITIVE TWIN OF THE SPELLING GUARD: the chart's own render must land on
# the side of the guard it enforces. A chart that refused camelCase from
# config.extra while emitting camelCase itself would pass every row above -
# the guard runs on the merged document, so it would refuse its own output, and
# the accept rows would be the ones to fail... unless the guard were ever
# narrowed to config.extra only. This asserts the emitted spelling directly.
executed=$((executed + 1))
_oa="$(render --set auth.mode=oauth "${OAUTH_WEB[@]}")"
if [ -z "$_oa" ] || ! printf '%s\n' "$_oa" | grep -q '^kind: Secret$'; then
  echo "FAIL  rendered oauth credentials: no Secret in the output, so nothing was inspected"
  failed=$((failed + 1))
elif printf '%s\n' "$_oa" | grep -qE '^ +client(Id|Secret):'; then
  echo "FAIL  rendered oauth credentials: the chart emits camelCase, which binds nothing in settings.yaml"
  failed=$((failed + 1))
elif printf '%s\n' "$_oa" | grep -q '^ *client_id: rg-web-google-id$' \
  && printf '%s\n' "$_oa" | grep -q '^ *client_secret: rg-web-google-secret$'; then
  echo "ok    the chart emits client_id/client_secret, the spelling settings.yaml binds"
else
  echo "FAIL  rendered oauth credentials: neither spelling reached the settings document"
  echo "        got: $(printf '%s' "$_oa" | grep -c .) lines, no client_id/client_secret"
  failed=$((failed + 1))
fi
unset _oa

echo "== agents.imageRegistry is required for the in-process broker =="
# The chart always renders --enable-runtime-broker, and the hub then refuses to
# start without a registry (requireImageRegistryForBroker,
# cmd/server_foreground.go). The hub's sources, each accepted here: the
# SCION_IMAGE_REGISTRY environment variable, and image_registry resolved for
# the active profile (profile level, else top level).
# SCION_MAINTENANCE_IMAGE_REGISTRY applies only to maintenance builds
# (ptone/scion#3916) and is refused as the only source, naming the
# replacement. Not checked under config.existingSecret. BASE carries a
# registry, so each row clears it first.
reject "no registry anywhere" "agents.imageRegistry is required" --set agents.imageRegistry=
reject "top-level profiles refused in config.extra" "must not carry top-level profiles" \
  --set agents.imageRegistry= --set config.extra.profiles.other.image_registry=example.invalid/agents
reject "SCION_IMAGE_REGISTRY with an empty value" "to an empty value" \
  --set agents.imageRegistry= --set 'hub.extraEnv[0].name=SCION_IMAGE_REGISTRY' --set-string 'hub.extraEnv[0].value='
accept "agents.imageRegistry set"
accept "top-level image_registry through config.extra" \
  --set agents.imageRegistry= --set config.extra.image_registry=example.invalid/agents
reject "top-level active_profile refused in config.extra" "must not carry top-level active_profile" \
  --set config.extra.active_profile=default
accept "SCION_IMAGE_REGISTRY through hub.extraEnv" \
  --set agents.imageRegistry= --set 'hub.extraEnv[0].name=SCION_IMAGE_REGISTRY' --set 'hub.extraEnv[0].value=example.invalid/agents'
reject "SCION_MAINTENANCE_IMAGE_REGISTRY through hub.extraEnv valueFrom as the only source" "now applies only to maintenance image builds" \
  --set agents.imageRegistry= --set 'hub.extraEnv[0].name=SCION_MAINTENANCE_IMAGE_REGISTRY' \
  --set 'hub.extraEnv[0].valueFrom.configMapKeyRef.name=registry' --set 'hub.extraEnv[0].valueFrom.configMapKeyRef.key=prefix'
accept "SCION_MAINTENANCE_IMAGE_REGISTRY alongside agents.imageRegistry" \
  --set 'hub.extraEnv[0].name=SCION_MAINTENANCE_IMAGE_REGISTRY' --set 'hub.extraEnv[0].value=example.invalid/maintenance'
accept "no registry under config.existingSecret" \
  --set agents.imageRegistry= --set auth.proxy.iap.audience= --set config.existingSecret=operator-owned

echo "== hub.extraEnv entries the koanf env layer applies over settings.yaml =="
# LoadVersionedSettings loads SCION_* variables over settings.yaml, so
# SCION_ACTIVE_PROFILE changes what the registry check above read from the
# file. The chart refuses it rather than modelling env precedence
# (assertExtraEnv).
#
# An empty SCION_IMAGE_REGISTRY or SCION_MAINTENANCE_IMAGE_REGISTRY is not a
# registry source and is refused as a likely mistake.
reject "empty SCION_IMAGE_REGISTRY alongside agents.imageRegistry" "to an empty value" \
  --set 'hub.extraEnv[0].name=SCION_IMAGE_REGISTRY' --set-string 'hub.extraEnv[0].value='
reject "empty SCION_MAINTENANCE_IMAGE_REGISTRY" "to an empty value" \
  --set 'hub.extraEnv[0].name=SCION_MAINTENANCE_IMAGE_REGISTRY' --set-string 'hub.extraEnv[0].value='
reject "SCION_IMAGE_REGISTRY with neither value nor valueFrom" "to an empty value" \
  --set 'hub.extraEnv[0].name=SCION_IMAGE_REGISTRY'
reject "empty SCION_IMAGE_REGISTRY under config.existingSecret" "to an empty value" \
  --set agents.imageRegistry= --set auth.proxy.iap.audience= --set config.existingSecret=operator-owned \
  --set 'hub.extraEnv[0].name=SCION_IMAGE_REGISTRY' --set-string 'hub.extraEnv[0].value='
accept "non-empty SCION_IMAGE_REGISTRY alongside agents.imageRegistry" \
  --set 'hub.extraEnv[0].name=SCION_IMAGE_REGISTRY' --set 'hub.extraEnv[0].value=example.invalid/other'
reject "non-empty literal SCION_MAINTENANCE_IMAGE_REGISTRY as the only source" "Set agents.imageRegistry, image_registry through config.extra, or SCION_IMAGE_REGISTRY" \
  --set agents.imageRegistry= --set 'hub.extraEnv[0].name=SCION_MAINTENANCE_IMAGE_REGISTRY' \
  --set 'hub.extraEnv[0].value=example.invalid/agents'
accept "SCION_IMAGE_REGISTRY valueFrom alongside agents.imageRegistry" \
  --set 'hub.extraEnv[0].name=SCION_IMAGE_REGISTRY' \
  --set 'hub.extraEnv[0].valueFrom.configMapKeyRef.name=registry' --set 'hub.extraEnv[0].valueFrom.configMapKeyRef.key=prefix'
# SCION_ACTIVE_PROFILE is refused in every form because hosted profiles are
# retired in favor of flat server.broker.instances.
reject "SCION_ACTIVE_PROFILE literal with registry cleared" "may not set SCION_ACTIVE_PROFILE" \
  --set agents.imageRegistry= \
  --set 'hub.extraEnv[0].name=SCION_ACTIVE_PROFILE' --set 'hub.extraEnv[0].value=other'
reject "SCION_ACTIVE_PROFILE literal alongside agents.imageRegistry" "may not set SCION_ACTIVE_PROFILE" \
  --set 'hub.extraEnv[0].name=SCION_ACTIVE_PROFILE' --set 'hub.extraEnv[0].value=other'
reject "SCION_ACTIVE_PROFILE through valueFrom" "hosted profiles (active_profile, profiles, runtimes) are retired" \
  --set 'hub.extraEnv[0].name=SCION_ACTIVE_PROFILE' \
  --set 'hub.extraEnv[0].valueFrom.configMapKeyRef.name=profile' --set 'hub.extraEnv[0].valueFrom.configMapKeyRef.key=name'
accept "a name that only begins with SCION_ACTIVE_PROFILE" \
  --set 'hub.extraEnv[0].name=SCION_ACTIVE_PROFILE_NOTE' --set 'hub.extraEnv[0].value=x'

echo "== SCION_SERVER_SECRETS_* through hub.extraEnv =="
# SCION_SERVER_SECRETS_BACKEND binds after settings.yaml and can select gcpsm
# with no project, which the hub only logs; secrets.backend refuses that shape.
reject "SCION_SERVER_SECRETS_BACKEND" "SCION_SERVER_SECRETS_* are refused" \
  --set 'hub.extraEnv[0].name=SCION_SERVER_SECRETS_BACKEND' --set 'hub.extraEnv[0].value=gcpsm'
reject "scion_server_hub_conduit_internal_listen, lower case" "Use conduit.internalTls" \
  --set 'hub.extraEnv[0].name=scion_server_hub_conduit_internal_listen' --set 'hub.extraEnv[0].value=0.0.0.0:9443'

echo "== hub.adminEmails =="
# One address per entry. The hub comma-splits a one-element list only, so a
# comma would mean two admins or one invalid address depending on the list.
reject "adminEmails entry with a comma, schema layer" "hub.adminEmails.0" \
  --set 'hub.adminEmails[0]=a@example.invalid\,b@example.invalid'
reject "adminEmails with config.existingSecret" "inline settings values (hub.adminEmails)" \
  --set agents.imageRegistry= --set auth.proxy.iap.audience= --set config.existingSecret=operator-owned \
  --set 'hub.adminEmails[0]=a@example.invalid'
executed=$((executed + 1))
_ae="$(render --set 'hub.adminEmails={a@example.invalid,b@example.invalid}' --show-only templates/secret-settings.yaml)"
_ad="$(render --show-only templates/secret-settings.yaml)"
if ! printf '%s\n' "$_ae" | grep -q '^kind: Secret$' || ! printf '%s\n' "$_ad" | grep -q '^kind: Secret$'; then
  echo "FAIL  server.hub.admin_emails shape: a render produced no settings Secret, so nothing was inspected"
  failed=$((failed + 1))
elif printf '%s\n' "$_ae" | grep -A2 -E '^ +admin_emails:$' | grep -qE '^ +- a@example.invalid$' \
  && printf '%s\n' "$_ae" | grep -A2 -E '^ +admin_emails:$' | grep -qE '^ +- b@example.invalid$' \
  && ! printf '%s\n' "$_ad" | grep -q 'admin_emails'; then
  echo "ok    hub.adminEmails renders server.hub.admin_emails as a list; empty renders no admin_emails"
else
  echo "FAIL  server.hub.admin_emails shape: the list did not render, or an empty list rendered the key"
  failed=$((failed + 1))
fi
unset _ae _ad

echo "== conduit.internalTls =="
# The relay hop between hub nodes. Opt-in; when on it needs its Secret and a
# free port, and a non-loopback relay listener without TLS is refused on every
# path, config.extra included.
# The hub image is set by digest here, so these rows do not depend on the
# minimum hub release for relay TLS; the version gate has its own rows below.
RT_ON=(--set conduit.internalTls.enabled=true --set conduit.internalTls.existingSecret=rg-relay-cert --set conduit.internalTls.allowUnverifiedImage=true --set image.digest=sha256:0000000000000000000000000000000000000000000000000000000000000000)
reject "internalTls enabled without existingSecret" "requires conduit.internalTls.existingSecret" \
  --set conduit.internalTls.enabled=true
reject "internalTls existingSecret while disabled" "set while the relay hop is off (conduit.internalTls.enabled is false" \
  --set conduit.internalTls.enabled=false --set conduit.internalTls.existingSecret=rg-relay-cert
reject "internalTls allowUnverifiedImage while disabled" "set while the relay hop is off (conduit.internalTls.enabled is false" \
  --set conduit.internalTls.enabled=false --set conduit.internalTls.allowUnverifiedImage=true
reject "internalTls auto at two replicas without a Secret" "turns on TLS for the relay hop between hub nodes above one replica" \
  --set replicaCount=2
accept "internalTls auto at two replicas with a Secret" --set replicaCount=2 "${TRANSPORT[@]}" --set conduit.internalTls.existingSecret=rg-relay-cert --set conduit.internalTls.allowUnverifiedImage=true --set image.digest=sha256:0000000000000000000000000000000000000000000000000000000000000000
accept "internalTls disabled at two replicas" --set replicaCount=2 "${TRANSPORT[@]}" --set conduit.internalTls.enabled=false
accept "internalTls existingSecret under auto at one replica (set ahead of a scale-up)" \
  --set conduit.internalTls.existingSecret=rg-relay-cert
reject "internalTls port on hub.webPort" "is also hub.webPort" "${RT_ON[@]}" --set conduit.internalTls.port=8080
reject "internalTls port on the in-process broker" "is also the hub's in-process runtime broker" "${RT_ON[@]}" --set conduit.internalTls.port=9800
reject "internalTls serverName not a DNS name" "must be a DNS name" "${RT_ON[@]}" --set conduit.internalTls.serverName=Bad_Name
reject "plaintext non-loopback internal_listen through config.extra" "which is not a loopback address" \
  --set-json 'config.extra={"server":{"hub":{"conduit":{"internal_listen":"0.0.0.0:9443"}}}}'
reject "internalTls with config.extra conduit listener" "also sets server.hub.conduit.internal_listen" "${RT_ON[@]}" \
  --set-json 'config.extra={"server":{"hub":{"conduit":{"internal_listen":"0.0.0.0:9555"}}}}'
accept "internalTls with config.existingSecret (Secret mount + allowUnverifiedImage)" \
  --set agents.imageRegistry= --set auth.proxy.iap.audience= --set config.existingSecret=operator-owned "${RT_ON[@]}"
executed=$((executed + 1))
_rt_es="$(render --set agents.imageRegistry= --set auth.proxy.iap.audience= --set config.existingSecret=operator-owned "${RT_ON[@]}" --set conduit.internalTls.caSecret=rg-relay-ca)"
_rt_es_fail=""
for _want in \
  '    scion.dev/relay-tls-image-check: unverified' \
  '                  fieldPath: status.podIP' \
  '              containerPort: 9443' \
  '              mountPath: "/etc/scion/relay-tls"' \
  '              mountPath: "/etc/scion/relay-tls-ca"' \
  '            secretName: operator-owned' \
  '            secretName: rg-relay-cert' \
  '            secretName: rg-relay-ca'; do
  printf '%s\n' "$_rt_es" | grep -qxF -- "$_want" || _rt_es_fail="${_rt_es_fail} [missing: ${_want# *}]"
done
printf '%s\n' "$_rt_es" | grep -q 'secret-settings.yaml' && _rt_es_fail="${_rt_es_fail} [rendered secret-settings.yaml]"
if [ -z "$_rt_es_fail" ] && printf '%s\n' "$_rt_es" | grep -q '^kind: Deployment$'; then
  echo "ok    config.existingSecret + conduit.internalTls mounts TLS Secrets, exposes relay-tls port, sets POD_IP, and omits settings Secret"
else
  echo "FAIL  config.existingSecret + conduit.internalTls shape:${_rt_es_fail:- no Deployment rendered}"
  failed=$((failed + 1))
fi
unset _rt_es _rt_es_fail _want
accept "internalTls auto at two replicas with config.existingSecret and existingSecret" \
  --set agents.imageRegistry= --set auth.proxy.iap.audience= --set config.existingSecret=operator-owned \
  --set replicaCount=2 --set conduit.internalTls.existingSecret=rg-relay-cert \
  --set conduit.internalTls.allowUnverifiedImage=true \
  --set image.digest=sha256:0000000000000000000000000000000000000000000000000000000000000000
executed=$((executed + 1))
_rt_es_auto_on="$(render --set agents.imageRegistry= --set auth.proxy.iap.audience= --set config.existingSecret=operator-owned \
  --set replicaCount=2 --set conduit.internalTls.existingSecret=rg-relay-cert \
  --set conduit.internalTls.allowUnverifiedImage=true \
  --set image.digest=sha256:0000000000000000000000000000000000000000000000000000000000000000 --show-only templates/deployment.yaml)"
_rt_es_auto_off="$(render --set agents.imageRegistry= --set auth.proxy.iap.audience= --set config.existingSecret=operator-owned \
  --set replicaCount=2 --show-only templates/deployment.yaml)"
if printf '%s\n' "$_rt_es_auto_on" | grep -q 'secretName: rg-relay-cert' \
   && printf '%s\n' "$_rt_es_auto_on" | grep -q 'containerPort: 9443' \
   && printf '%s\n' "$_rt_es_auto_on" | grep -q 'fieldPath: status.podIP' \
   && ! printf '%s\n' "$_rt_es_auto_off" | grep -q 'containerPort: 9443' \
   && ! printf '%s\n' "$_rt_es_auto_off" | grep -q 'fieldPath: status.podIP'; then
  echo "ok    internalTls auto at two replicas under config.existingSecret activates with existingSecret and stays off without TLS source"
else
  echo "FAIL  internalTls auto at two replicas under config.existingSecret render shape mismatch"
  failed=$((failed + 1))
fi
unset _rt_es_auto_on _rt_es_auto_off
accept "internalTls auto at two replicas with config.existingSecret and no TLS source" \
  --set agents.imageRegistry= --set auth.proxy.iap.audience= --set config.existingSecret=operator-owned \
  --set replicaCount=2
reject "internalTls auto at two replicas with config.existingSecret and partial caSecret only" \
  "set while the relay hop is off" \
  --set agents.imageRegistry= --set auth.proxy.iap.audience= --set config.existingSecret=operator-owned \
  --set replicaCount=2 --set conduit.internalTls.caSecret=rg-relay-ca
accept "internalTls CSI with config.existingSecret" \
  --set agents.imageRegistry= --set auth.proxy.iap.audience= --set config.existingSecret=operator-owned \
  --set conduit.internalTls.enabled=true --set conduit.internalTls.allowUnverifiedImage=true \
  --set image.digest=sha256:0000000000000000000000000000000000000000000000000000000000000000 \
  --set conduit.internalTls.csi.enabled=true \
  --set-string conduit.internalTls.csi.certSecret=projects/p/secrets/hub-tls/versions/latest \
  --set-string conduit.internalTls.csi.caSecret=projects/p/secrets/ca/versions/latest
executed=$((executed + 1))
_rt_es_csi="$(render --set agents.imageRegistry= --set auth.proxy.iap.audience= --set config.existingSecret=operator-owned \
  --set conduit.internalTls.enabled=true --set conduit.internalTls.allowUnverifiedImage=true \
  --set image.digest=sha256:0000000000000000000000000000000000000000000000000000000000000000 \
  --set conduit.internalTls.csi.enabled=true \
  --set-string conduit.internalTls.csi.certSecret=projects/p/secrets/hub-tls/versions/latest \
  --set-string conduit.internalTls.csi.caSecret=projects/p/secrets/ca/versions/latest)"
if printf '%s\n' "$_rt_es_csi" | grep -q '^kind: SecretProviderClass$' \
   && printf '%s\n' "$_rt_es_csi" | grep -q 'driver: secrets-store.csi.k8s.io' \
   && printf '%s\n' "$_rt_es_csi" | grep -q 'secretName: operator-owned' \
   && ! printf '%s\n' "$_rt_es_csi" | grep -q 'secret-settings.yaml'; then
  echo "ok    config.existingSecret + conduit.internalTls.csi renders SecretProviderClass and CSI volume mount"
else
  echo "FAIL  config.existingSecret + conduit.internalTls.csi shape"
  failed=$((failed + 1))
fi
unset _rt_es_csi
reject "internalTls serverName with config.existingSecret" "inline settings values (conduit.internalTls.serverName)" \
  --set agents.imageRegistry= --set auth.proxy.iap.audience= --set config.existingSecret=operator-owned \
  "${RT_ON[@]}" --set conduit.internalTls.serverName=custom-relay.default.svc
reject "internalTls enabled without Secret/CSI under config.existingSecret" "requires conduit.internalTls.existingSecret" \
  --set agents.imageRegistry= --set auth.proxy.iap.audience= --set config.existingSecret=operator-owned \
  --set conduit.internalTls.enabled=true
reject "internalTls existingSecret while disabled under config.existingSecret" "set while the relay hop is off (conduit.internalTls.enabled is false" \
  --set agents.imageRegistry= --set auth.proxy.iap.audience= --set config.existingSecret=operator-owned \
  --set conduit.internalTls.enabled=false --set conduit.internalTls.existingSecret=rg-relay-cert
reject "cert without key on a non-loopback listener through config.extra" "internal_tls_cert_file and internal_tls_key_file are not both set" \
  --set-json 'config.extra={"server":{"hub":{"conduit":{"internal_listen":"0.0.0.0:9443","internal_tls_cert_file":"/x/tls.crt"}}}}'
reject "cert without key on a loopback listener through config.extra" "must be set together" \
  --set-json 'config.extra={"server":{"hub":{"conduit":{"internal_listen":"127.0.0.1:9443","internal_tls_cert_file":"/x/tls.crt"}}}}'
# Loopback means host:port with a port of 1-65535 and a valid 127.x.y.z,
# [::1], as the hub reads it (a loopback IP literal: [::1] or a valid
# 127.x.y.z, never a name such as localhost); anything else needs TLS.
reject "internal_listen loopback IP without a port" "it must be host:port with a port of 1-65535" \
  --set-json 'config.extra={"server":{"hub":{"conduit":{"internal_listen":"127.0.0.1"}}}}'
reject "internal_listen localhost without a port" "it must be host:port with a port of 1-65535" \
  --set-json 'config.extra={"server":{"hub":{"conduit":{"internal_listen":"localhost"}}}}'
reject "internal_listen localhost:port without TLS (a name is never loopback)" "which is not a loopback address" \
  --set-json 'config.extra={"server":{"hub":{"conduit":{"internal_listen":"localhost:9443"}}}}'
reject "internal_listen 127.x with an out-of-range octet" "which is not a loopback address" \
  --set-json 'config.extra={"server":{"hub":{"conduit":{"internal_listen":"127.300.0.1:9443"}}}}'
reject "internal_listen with leading whitespace" "with leading or trailing whitespace" \
  --set-json 'config.extra={"server":{"hub":{"conduit":{"internal_listen":" 127.0.0.1:9443"}}}}'
reject "internal_listen with trailing whitespace" "with leading or trailing whitespace" \
  --set-json 'config.extra={"server":{"hub":{"conduit":{"internal_listen":"127.0.0.1:9443 "}}}}'
# A whitespace-only listen is refused as whitespace, with TLS files or without.
reject "internal_listen of spaces only" "with leading or trailing whitespace" \
  --set-json 'config.extra={"server":{"hub":{"conduit":{"internal_listen":"   "}}}}'
reject "internal_listen of a tab only" "with leading or trailing whitespace" \
  --set-json 'config.extra={"server":{"hub":{"conduit":{"internal_listen":"\t"}}}}'
reject "internal_listen of spaces only, with TLS files" "with leading or trailing whitespace" --set image.digest=sha256:0000000000000000000000000000000000000000000000000000000000000000 \
  --set-json 'config.extra={"server":{"hub":{"conduit":{"internal_listen":"   ","internal_tls_cert_file":"/x/tls.crt","internal_tls_key_file":"/x/tls.key"}}}}'
reject "internal_listen of a tab only, with TLS files" "with leading or trailing whitespace" --set image.digest=sha256:0000000000000000000000000000000000000000000000000000000000000000 \
  --set-json 'config.extra={"server":{"hub":{"conduit":{"internal_listen":"\t","internal_tls_cert_file":"/x/tls.crt","internal_tls_key_file":"/x/tls.key"}}}}'
reject "internal_listen port 65536" "it must be host:port with a port of 1-65535" \
  --set-json 'config.extra={"server":{"hub":{"conduit":{"internal_listen":"127.0.0.1:65536"}}}}'
reject "internal_listen port 0" "it must be host:port with a port of 1-65535" \
  --set-json 'config.extra={"server":{"hub":{"conduit":{"internal_listen":"127.0.0.1:0"}}}}'
reject "internal_listen without a port, with TLS files" "it must be host:port with a port of 1-65535" \
  --set-json 'config.extra={"server":{"hub":{"conduit":{"internal_listen":"0.0.0.0","internal_tls_cert_file":"/x/tls.crt","internal_tls_key_file":"/x/tls.key"}}}}'
# The TLS files and the server name are checked as the hub reads them.
reject "internal_tls_server_name with a slash through config.extra" "it must be a host name" \
  --set-json 'config.extra={"server":{"hub":{"conduit":{"internal_tls_server_name":"relay/internal"}}}}'
reject "internal_tls_server_name with trailing whitespace through config.extra" "it must be a host name" \
  --set-json 'config.extra={"server":{"hub":{"conduit":{"internal_tls_server_name":"relay.internal "}}}}'
reject "a blank internal_tls_cert_file through config.extra" "which is blank or padded with whitespace" \
  --set-json 'config.extra={"server":{"hub":{"conduit":{"internal_listen":"127.0.0.1:9443","internal_tls_cert_file":"  "}}}}'
reject "a padded internal_tls_key_file through config.extra" "which is blank or padded with whitespace" \
  --set-json 'config.extra={"server":{"hub":{"conduit":{"internal_tls_cert_file":"/x/tls.crt","internal_tls_key_file":" /x/tls.key"}}}}'
reject "a padded internal_tls_ca_file through config.extra" "which is blank or padded with whitespace" \
  --set-json 'config.extra={"server":{"hub":{"conduit":{"internal_tls_ca_file":"/x/ca.crt "}}}}'
accept "loopback internal_listen through config.extra" \
  --set-json 'config.extra={"server":{"hub":{"conduit":{"internal_listen":"127.0.0.1:9443"}}}}'
accept "internalTls enabled" "${RT_ON[@]}"
executed=$((executed + 1))
_rt_on="$(render "${RT_ON[@]}" --set conduit.internalTls.caSecret=rg-relay-ca)"
_rt_off="$(render)"
_rt_fail=""
for _want in \
  '          internal_listen: 0.0.0.0:9443' \
  '          internal_tls_cert_file: /etc/scion/relay-tls/tls.crt' \
  '          internal_tls_key_file: /etc/scion/relay-tls/tls.key' \
  '          internal_tls_ca_file: /etc/scion/relay-tls-ca/ca.crt' \
  '          internal_tls_server_name: t-scion-hub-relay.default.svc' \
  '                  fieldPath: status.podIP' \
  '              containerPort: 9443' \
  '              mountPath: "/etc/scion/relay-tls"' \
  '              mountPath: "/etc/scion/relay-tls-ca"' \
  '            secretName: rg-relay-cert' \
  '            secretName: rg-relay-ca'; do
  printf '%s\n' "$_rt_on" | grep -qxF -- "$_want" || _rt_fail="${_rt_fail} [missing: ${_want# *}]"
done
# Whole-directory mounts (a subPath mount never sees a rotated Secret), no
# relay port on the Service, and nothing at all when disabled.
printf '%s\n' "$_rt_on" | grep -A2 -E 'mountPath: "/etc/scion/relay-tls' | grep -q 'subPath' && _rt_fail="${_rt_fail} [relay mount uses subPath]"
printf '%s\n' "$_rt_on" | sed -n '/^kind: Service$/,/^---$/p' | grep -q '9443' && _rt_fail="${_rt_fail} [relay port on the Service]"
printf '%s\n' "$_rt_off" | grep -qE 'internal_listen|relay-tls|status.podIP' && _rt_fail="${_rt_fail} [disabled render carries relay wiring]"
if [ -z "$_rt_fail" ] && printf '%s\n' "$_rt_on" | grep -q '^kind: Deployment$'; then
  echo "ok    conduit.internalTls renders server.hub.conduit TLS keys, whole-directory Secret mounts, POD_IP and a pod-only port; disabled renders none of it"
else
  echo "FAIL  conduit.internalTls shape:${_rt_fail:- no Deployment rendered}"
  failed=$((failed + 1))
fi
unset _rt_on _rt_off _rt_fail _want
# The relay wiring trusts no forwarded headers: with the relay on, the rendered
# settings carry no server.relay block and no trusted_proxies under
# server.hub.conduit. A relay-level trusted_proxies default stays empty.
executed=$((executed + 1))
_rt_settings="$(render "${RT_ON[@]}" --show-only templates/secret-settings.yaml)"
_rt_conduit="$(printf '%s\n' "$_rt_settings" | sed -n '/^        conduit:$/,/^        [a-z_]*:/p')"
if ! printf '%s\n' "$_rt_conduit" | grep -q 'internal_listen:'; then
  echo "FAIL  relay trusted_proxies pin: no server.hub.conduit block rendered, so nothing was inspected"
  failed=$((failed + 1))
elif printf '%s\n' "$_rt_conduit" | grep -q 'trusted_proxies' || printf '%s\n' "$_rt_settings" | grep -qE '^      relay:$'; then
  echo "FAIL  relay trusted_proxies pin: the relay wiring rendered a trusted_proxies entry or a server.relay block"
  failed=$((failed + 1))
else
  echo "ok    the relay wiring renders no relay-level trusted_proxies and no server.relay block"
fi
unset _rt_settings _rt_conduit RT_ON

echo "== conduit.internalTls minimum hub image =="
# The relay wiring is refused for a hub image older than the first release that
# honours the internal_tls_* settings (scion-hub.relayTlsMinHub). The floor is
# read from the chart, so these rows follow it when it changes.
_rt_min="$(sed -n '/define "scion-hub.relayTlsMinHub"/,/end/p' "$CHART/templates/_helpers.tpl" | sed -n 's/^version: "\(.*\)"$/\1/p')"
_rt_min_n="$(sed -n '/define "scion-hub.relayTlsMinHub"/,/end/p' "$CHART/templates/_helpers.tpl" | sed -n 's/^nightly: "\(.*\)"$/\1/p')"
_rt_vlines="$(sed -n '/define "scion-hub.relayTlsMinHub"/,/end/p' "$CHART/templates/_helpers.tpl" | grep -c '^version: "')"
# The major version, without a leading v (the floor is written v0.3.0-preview.5).
_rt_mv="${_rt_min#v}"
_rt_major="${_rt_mv%%.*}"
RT_TAG=(--set conduit.internalTls.enabled=true --set conduit.internalTls.existingSecret=rg-relay-cert)
# The chart ships a version floor, and semver tags are compared with it. An
# empty version floor (every semver tag refused, the message naming only the
# nightly) is still handled by the template, and one row below covers it by
# rendering a copy of the chart with the floor emptied; an empty floor in the
# chart itself fails this block closed. A tag that passes the check: the
# version floor.
_rt_ok_tag="$_rt_min"; _rt_semver_refusal="is older than ${_rt_min}"
if [ "$_rt_vlines" -ne 1 ] || [ -z "$_rt_min_n" ] || [ -z "$_rt_min" ] || ! [[ "$_rt_major" =~ ^[0-9]+$ ]]; then
  executed=$((executed + 46)); failed=$((failed + 46))
  echo "FAIL  relay image gate: could not read scion-hub.relayTlsMinHub (version lines $_rt_vlines, version '$_rt_min', nightly '$_rt_min_n'); none of its 46 rows ran"
else
  reject "relay wiring with an older semver tag" "$_rt_semver_refusal" "${RT_TAG[@]}" --set-string image.tag=0.0.1
  accept "relay wiring with the minimum semver tag" "${RT_TAG[@]}" --set-string "image.tag=${_rt_min}"
  accept "relay wiring with a newer semver tag" "${RT_TAG[@]}" --set-string "image.tag=v$((_rt_major + 1)).0.0"
  # The shipped floor, v0.3.0-preview.5 and nightly-20261029, by literal tag:
  # these rows change only when the floor does.
  reject "floor: v0.3.0-preview.4 is refused, naming the nightly and the release floor" \
    "Use nightly-20261029 or later or a release at or after v0.3.0-preview.5," "${RT_TAG[@]}" --set-string image.tag=v0.3.0-preview.4
  accept "floor: v0.3.0-preview.5" "${RT_TAG[@]}" --set-string image.tag=v0.3.0-preview.5
  # Numeric pre-release identifiers compare as numbers (10 > 5), not as text.
  accept "floor: v0.3.0-preview.10" "${RT_TAG[@]}" --set-string image.tag=v0.3.0-preview.10
  accept "floor: v0.3.0" "${RT_TAG[@]}" --set-string image.tag=v0.3.0
  accept "floor: v0.3.1-preview.1" "${RT_TAG[@]}" --set-string image.tag=v0.3.1-preview.1
  reject "floor: v0.2.99 is refused" "is older than v0.3.0-preview.5" "${RT_TAG[@]}" --set-string image.tag=v0.2.99
  reject "floor: nightly-20261028 is refused" "is older than nightly-20261029" "${RT_TAG[@]}" --set-string image.tag=nightly-20261028
  accept "floor: nightly-20261029" "${RT_TAG[@]}" --set-string image.tag=nightly-20261029
  reject "floor: the default tag (appVersion) refusal offers a release at or after v0.3.0-preview.5" \
    "set image.tag to nightly-20261029 or later or a release at or after v0.3.0-preview.5," "${RT_TAG[@]}"
  # An empty version floor, in a copy of the chart. All three empty-floor
  # branches of the template are covered: a version tag at any height, the
  # default tag (appVersion) and a malformed version tag are each refused with a
  # nightly-only message, and no refusal names a version floor.
  _rt_ph="$(mktemp -d)"
  _rt_ph_ok=0
  # An empty _rt_ph (mktemp failed) must not copy to /c; the rows then FAIL.
  if [ -n "$_rt_ph" ] && cp -r "$CHART" "$_rt_ph/c" \
    && sed '/define "scion-hub.relayTlsMinHub"/,/end/s/^version: ".*"$/version: ""/' "$_rt_ph/c/templates/_helpers.tpl" > "$_rt_ph/c/templates/_helpers.tpl.new" \
    && mv "$_rt_ph/c/templates/_helpers.tpl.new" "$_rt_ph/c/templates/_helpers.tpl"; then
    _rt_ph_ok=1
  fi
  # rt_empty_floor NAME EXPECTED_SUBSTRING [helm args...]: one row. The render
  # must fail with EXPECTED_SUBSTRING, name the nightly and name no version floor.
  rt_empty_floor() {
    local name="$1" want="$2" out=""; shift 2
    executed=$((executed + 1))
    if [ "$_rt_ph_ok" -ne 1 ]; then
      echo "FAIL  relay image gate: ${name}: the chart copy with an empty floor could not be made"; failed=$((failed + 1))
    elif out="$("$HELM" template t "$_rt_ph/c" "${BASE[@]}" "${RT_TAG[@]}" "$@" 2>&1)"; then
      echo "FAIL  relay image gate: ${name}: the render was accepted"; failed=$((failed + 1))
    elif printf '%s\n' "$out" | grep -qF "$want" && printf '%s\n' "$out" | grep -qF "nightly-${_rt_min_n} or later" \
      && ! printf '%s\n' "$out" | grep -qE 'a release at or after|is older than|Use a valid version tag'; then
      echo "ok    ${name}"
    else
      echo "FAIL  relay image gate: ${name}: wrong refusal: $(printf '%s' "$out" | tr '\n' ' ' | cut -c1-200)"; failed=$((failed + 1))
    fi
  }
  rt_empty_floor "an empty version floor refuses v100.0.0, naming the nightly and no version floor" \
    "no versioned hub release serves the relay hop" --set-string image.tag=v100.0.0
  rt_empty_floor "an empty version floor refuses the default tag (appVersion), naming the nightly and no version floor" \
    "image.tag is not set, so the tag is the chart's appVersion"
  rt_empty_floor "an empty version floor refuses a malformed version tag, naming the nightly and no version floor" \
    "is not a valid semantic version, and no versioned hub release serves the relay hop" --set-string image.tag=1.2.0-01
  unset -f rt_empty_floor
  [ -n "$_rt_ph" ] && [ -d "$_rt_ph" ] && rm -rf "$_rt_ph"
  unset _rt_ph _rt_ph_ok
  # The semver refusal names the version floor.
  executed=$((executed + 1))
  _rt_sv="$(render "${RT_TAG[@]}" --set-string image.tag=0.0.1)"
  if printf '%s\n' "$_rt_sv" | grep -qF "$_rt_min"; then
    echo "ok    the semver refusal names the version floor ${_rt_min}"
  else
    echo "FAIL  relay image gate: the semver refusal does not name the version floor: $(printf '%s' "$_rt_sv" | tr '\n' ' ' | cut -c1-200)"; failed=$((failed + 1))
  fi
  unset _rt_sv
  # The malformed-version refusal advises a valid version tag (a version floor
  # exists).
  executed=$((executed + 1))
  _rt_mf="$(render "${RT_TAG[@]}" --set-string image.tag=1.2.0-01)"
  if ! printf '%s\n' "$_rt_mf" | grep -qF 'is not a valid semantic version'; then
    echo "FAIL  relay image gate: no malformed-version refusal for 1.2.0-01"; failed=$((failed + 1))
  elif printf '%s\n' "$_rt_mf" | grep -qF 'Use a valid version tag'; then
    echo "ok    the malformed-version refusal advises a valid version tag (a version floor exists)"
  else
    echo "FAIL  relay image gate: the malformed-version remedy is wrong: $(printf '%s' "$_rt_mf" | tr '\n' ' ' | cut -c1-200)"; failed=$((failed + 1))
  fi
  unset _rt_mf
  # On the config.extra path (wiring off), the off-remedy is to remove that
  # listener, not to turn off conduit.internalTls.
  executed=$((executed + 1))
  _rt_xr="$(render --set-string image.tag=0.1.0 --set-json 'config.extra={"server":{"hub":{"conduit":{"internal_listen":"0.0.0.0:9443","internal_tls_cert_file":"/x/tls.crt","internal_tls_key_file":"/x/tls.key"}}}}')"
  if printf '%s\n' "$_rt_xr" | grep -qF 'remove the config.extra internal_listen' && ! printf '%s\n' "$_rt_xr" | grep -qF 'conduit.internalTls.enabled: false'; then
    echo "ok    the config.extra path names removing that internal_listen as the off-remedy"
  else
    echo "FAIL  relay image gate: the config.extra path's remedy is wrong: $(printf '%s' "$_rt_xr" | tr '\n' ' ' | cut -c1-200)"; failed=$((failed + 1))
  fi
  unset _rt_xr
  reject "relay wiring with an older nightly tag" "is older than nightly-${_rt_min_n}" "${RT_TAG[@]}" --set-string image.tag=nightly-20000101
  accept "relay wiring with the minimum nightly tag" "${RT_TAG[@]}" --set-string "image.tag=nightly-${_rt_min_n}"
  accept "relay off with an older tag (no gate)" --set-string image.tag=0.0.1
  accept "relay off with an image digest (no gate)" --set image.digest=sha256:0000000000000000000000000000000000000000000000000000000000000000
  accept "relay off with an unparseable tag latest (no gate)" --set-string image.tag=latest
  reject "relay wiring with an older semver tag is still refused with allowUnverifiedImage=true" "$_rt_semver_refusal" \
    "${RT_TAG[@]}" --set conduit.internalTls.allowUnverifiedImage=true --set-string image.tag=0.0.1
  accept "relay wiring with a verified tag and allowUnverifiedImage=true" \
    "${RT_TAG[@]}" --set conduit.internalTls.allowUnverifiedImage=true --set-string "image.tag=${_rt_ok_tag}"
  # With image.tag unset the tag is the chart's appVersion, which stays below
  # the floor (versioned images are not published per release); the refusal must
  # tell the operator to set image.tag or image.digest.
  reject "relay wiring on the default tag (appVersion) names image.tag and image.digest" "image.tag is not set, so the tag is the chart's appVersion" "${RT_TAG[@]}"
  # Build metadata does not change precedence (an earlier pre-release sorting
  # below the floor is the v0.3.0-preview.4 row above); a tag that starts like
  # a version but is not one gets the chart's own refusal.
  reject "relay wiring with an older tag carrying build metadata" "$_rt_semver_refusal" "${RT_TAG[@]}" --set-string image.tag=0.0.1+build
  accept "relay wiring with the minimum tag carrying build metadata" "${RT_TAG[@]}" --set-string "image.tag=${_rt_min}+build.1"
  reject "relay wiring with a malformed version tag" "is not a valid semantic version" "${RT_TAG[@]}" --set-string image.tag=1.2.0-01
  reject "relay wiring with an overflowing version number" "is not a valid semantic version" "${RT_TAG[@]}" --set-string image.tag=99999999999999999999.0.0
  # Rows that do not lean on appVersion being below the floor.
  _rt_core="${_rt_min%%[-+]*}"
  _rt_patch="${_rt_core##*.}"
  accept "relay wiring with a newer pre-release (patch+1, -preview.10)" "${RT_TAG[@]}" --set-string "image.tag=${_rt_core%.*}.$((_rt_patch + 1))-preview.10"
  accept "relay wiring with a newer tag carrying build metadata" "${RT_TAG[@]}" --set-string "image.tag=v$((_rt_major + 1)).0.0+meta.1"
  accept "config.extra loopback relay listener on an older tag (loopback is not gated)" --set-string image.tag=0.0.1 \
    --set-json 'config.extra={"server":{"hub":{"conduit":{"internal_listen":"127.0.0.1:9443","internal_tls_cert_file":"/x/tls.crt","internal_tls_key_file":"/x/tls.key"}}}}'
  unset _rt_core _rt_patch
  # A non-loopback relay listener from config.extra, with the wiring off, is held
  # to the same floor: an older hub would serve it in plaintext.
  reject "config.extra non-loopback relay listener on an older tag" "$_rt_semver_refusal" --set-string image.tag=0.1.0 \
    --set-json 'config.extra={"server":{"hub":{"conduit":{"internal_listen":"0.0.0.0:9443","internal_tls_cert_file":"/x/tls.crt","internal_tls_key_file":"/x/tls.key"}}}}'
  # Unverifiable images (image.digest or non-version tags such as latest) are
  # refused unless conduit.internalTls.allowUnverifiedImage=true is set, on both
  # the conduit.internalTls wiring path and the config.extra non-loopback path.
  reject "relay wiring on an image digest without acknowledgement is refused" "conduit.internalTls.allowUnverifiedImage" \
    "${RT_TAG[@]}" --set image.digest=sha256:0000000000000000000000000000000000000000000000000000000000000000
  reject "relay wiring on an unparseable tag (latest) without acknowledgement is refused" "conduit.internalTls.allowUnverifiedImage" \
    "${RT_TAG[@]}" --set-string image.tag=latest
  reject "config.extra non-loopback relay listener on a digest without acknowledgement is refused" "conduit.internalTls.allowUnverifiedImage" \
    --set image.digest=sha256:0000000000000000000000000000000000000000000000000000000000000000 \
    --set-json 'config.extra={"server":{"hub":{"conduit":{"internal_listen":"0.0.0.0:9443","internal_tls_cert_file":"/x/tls.crt","internal_tls_key_file":"/x/tls.key"}}}}'
  reject "config.extra non-loopback relay listener on tag latest without acknowledgement is refused" "conduit.internalTls.allowUnverifiedImage" \
    --set-string image.tag=latest \
    --set-json 'config.extra={"server":{"hub":{"conduit":{"internal_listen":"0.0.0.0:9443","internal_tls_cert_file":"/x/tls.crt","internal_tls_key_file":"/x/tls.key"}}}}'
  accept "config.extra non-loopback relay listener on tag latest with enabled=false and allowUnverifiedImage=true" \
    --set conduit.internalTls.enabled=false --set conduit.internalTls.allowUnverifiedImage=true --set-string image.tag=latest \
    --set-json 'config.extra={"server":{"hub":{"conduit":{"internal_listen":"0.0.0.0:9443","internal_tls_cert_file":"/x/tls.crt","internal_tls_key_file":"/x/tls.key"}}}}'
  executed=$((executed + 1))
  _rt_xd="$(render --set conduit.internalTls.allowUnverifiedImage=true --set image.digest=sha256:0000000000000000000000000000000000000000000000000000000000000000 --set-json 'config.extra={"server":{"hub":{"conduit":{"internal_listen":"0.0.0.0:9443","internal_tls_cert_file":"/x/tls.crt","internal_tls_key_file":"/x/tls.key"}}}}' --show-only templates/deployment.yaml)"
  if printf '%s\n' "$_rt_xd" | grep -qxF '    scion.dev/relay-tls-image-check: unverified'; then
    echo "ok    a config.extra non-loopback relay listener on a digest with allowUnverifiedImage=true renders with the unverified annotation"
  else
    echo "FAIL  relay image gate: config.extra listener on a digest with allowUnverifiedImage=true did not render the unverified annotation"; failed=$((failed + 1))
  fi
  executed=$((executed + 1))
  _rt_dg="$(render "${RT_TAG[@]}" --set conduit.internalTls.allowUnverifiedImage=true --set image.digest=sha256:0000000000000000000000000000000000000000000000000000000000000000 --show-only templates/deployment.yaml)"
  if printf '%s\n' "$_rt_dg" | grep -qxF '    scion.dev/relay-tls-image-check: unverified'; then
    echo "ok    the relay wiring on an image digest with allowUnverifiedImage=true renders with the unverified annotation"
  else
    echo "FAIL  relay image gate: the relay wiring on a digest with allowUnverifiedImage=true did not render the unverified annotation"; failed=$((failed + 1))
  fi
  unset _rt_xd _rt_dg
  executed=$((executed + 1))
  _rt_latest="$(render "${RT_TAG[@]}" --set conduit.internalTls.allowUnverifiedImage=true --set-string image.tag=latest --show-only templates/deployment.yaml)"
  if printf '%s\n' "$_rt_latest" | grep -qxF '    scion.dev/relay-tls-image-check: unverified'; then
    echo "ok    an unparseable tag (latest) with allowUnverifiedImage=true is allowed and the Deployment is annotated unverified"
  else
    echo "FAIL  relay image gate: tag latest with allowUnverifiedImage=true did not render with the unverified annotation"; failed=$((failed + 1))
  fi
  executed=$((executed + 1))
  _rt_ok="$(render "${RT_TAG[@]}" --set-string "image.tag=${_rt_ok_tag}" --show-only templates/deployment.yaml)"
  if printf '%s\n' "$_rt_ok" | grep -q '^kind: Deployment$' && ! printf '%s\n' "$_rt_ok" | grep -q 'relay-tls-image-check'; then
    echo "ok    a checked tag renders no unverified annotation"
  else
    echo "FAIL  relay image gate: a checked tag rendered the unverified annotation, or no Deployment"; failed=$((failed + 1))
  fi
  # NOTES.txt is rendered through a copy whose NOTES is renamed to a manifest and
  # shown with --debug, as chart-integrity.sh E11 does (helm template does not
  # print NOTES, and exits non-zero on the prose). Both renders must carry the
  # unconditional SCHEMA_VERSION anchor, so an empty probe cannot pass.
  executed=$((executed + 1))
  _rt_tmp="$(mktemp -d)"
  _rt_warn='RELAY TLS: THE HUB IMAGE VERSION COULD NOT BE CHECKED'
  _rt_notes() { "$HELM" template t "$_rt_tmp/c" --debug "${BASE[@]}" "${RT_TAG[@]}" "$@" --show-only templates/zz-notes-probe.txt 2>/dev/null \
    | sed -n '/^# Source: .*zz-notes-probe\.txt$/,$p'; }
  # If the copy cannot be made (including an empty _rt_tmp when mktemp fails),
  # the probes stay empty and every NOTES row below FAILs on the missing anchor.
  _rt_n_latest="" _rt_n_ok="" _rt_n_extra="" _rt_n_extra_digest=""
  if [ -n "$_rt_tmp" ] && cp -r "$CHART" "$_rt_tmp/c" && mv "$_rt_tmp/c/templates/NOTES.txt" "$_rt_tmp/c/templates/zz-notes-probe.txt"; then
    _rt_n_latest="$(_rt_notes --set conduit.internalTls.allowUnverifiedImage=true --set-string image.tag=latest)"
    _rt_n_ok="$(_rt_notes --set-string "image.tag=${_rt_ok_tag}")"
    # The config.extra path (wiring off), on a tag and on a digest: rendered
    # without RT_TAG.
    _rt_notes_extra() {
      "$HELM" template t "$_rt_tmp/c" --debug "${BASE[@]}" "$@" \
        --set-json 'config.extra={"server":{"hub":{"conduit":{"internal_listen":"0.0.0.0:9443","internal_tls_cert_file":"/x/tls.crt","internal_tls_key_file":"/x/tls.key"}}}}' \
        --show-only templates/zz-notes-probe.txt 2>/dev/null | sed -n '/^# Source: .*zz-notes-probe\.txt$/,$p'
    }
    _rt_n_extra="$(_rt_notes_extra --set conduit.internalTls.allowUnverifiedImage=true --set-string image.tag=latest)"
    _rt_n_extra_digest="$(_rt_notes_extra --set conduit.internalTls.allowUnverifiedImage=true --set image.digest=sha256:0000000000000000000000000000000000000000000000000000000000000000)"
  fi
  if printf '%s\n' "$_rt_n_latest" | grep -qF 'SCHEMA_VERSION IS LOAD-BEARING' && printf '%s\n' "$_rt_n_ok" | grep -qF 'SCHEMA_VERSION IS LOAD-BEARING' \
    && printf '%s\n' "$_rt_n_latest" | grep -qF "$_rt_warn" && ! printf '%s\n' "$_rt_n_ok" | grep -qF "$_rt_warn"; then
    echo "ok    NOTES.txt warns when the hub image version could not be checked, and not when it was"
  else
    echo "FAIL  relay image gate: the NOTES warning is missing for tag latest, present for a checked tag, or the NOTES probe rendered nothing"; failed=$((failed + 1))
  fi
  # On the config.extra path the NOTES warning names removing that listener (or
  # binding it to loopback), not turning off conduit.internalTls: for tag latest
  # and for an image.digest.
  for _rt_case in "tag latest:$_rt_n_extra" "image.digest:$_rt_n_extra_digest"; do
    _rt_label="${_rt_case%%:*}"; _rt_out="${_rt_case#*:}"
    executed=$((executed + 1))
    if printf '%s\n' "$_rt_out" | grep -qF 'SCHEMA_VERSION IS LOAD-BEARING' && printf '%s\n' "$_rt_out" | grep -qF "$_rt_warn" \
      && printf '%s\n' "$_rt_out" | grep -qF 'remove the config.extra internal_listen (or bind it to loopback)' \
      && ! printf '%s\n' "$_rt_out" | grep -qF 'conduit.internalTls.enabled: false'; then
      echo "ok    NOTES.txt on the config.extra path ($_rt_label) names removing that listener, not conduit.internalTls.enabled: false"
    else
      echo "FAIL  relay image gate: the NOTES remedy on the config.extra path ($_rt_label) is wrong, or the probe rendered nothing"; failed=$((failed + 1))
    fi
  done
  [ -n "$_rt_tmp" ] && [ -d "$_rt_tmp" ] && rm -rf "$_rt_tmp"
  unset -f _rt_notes _rt_notes_extra; unset _rt_n_latest _rt_n_ok _rt_n_extra _rt_n_extra_digest _rt_warn _rt_case _rt_label _rt_out
fi
unset _rt_min _rt_min_n _rt_mv _rt_major _rt_latest _rt_ok _rt_tmp RT_TAG _rt_vlines _rt_ok_tag _rt_semver_refusal

echo "== secrets.backend =="
# local renders nothing; gcpsm renders server.secrets and needs a project. The
# hub only WARNS when gcpsm has no project (NewGCPBackend's error is logged by
# cmd/server_foreground.go and the hub runs with no secret backend), so the
# chart refuses it. gcpsm values under local reach nothing and are refused too.
reject "gcpsm with no projectId" "requires secrets.gcpsm.projectId" --set secrets.backend=gcpsm
reject "projectId under backend local" "set while secrets.backend is local" \
  --set secrets.gcpsm.projectId=rg-project
reject "replicationLocations under backend local" "set while secrets.backend is local" \
  --set 'secrets.gcpsm.replicationLocations={us-central1}'
reject "unknown backend, schema layer" "secrets.backend" --set secrets.backend=vault
reject "gcpsm alongside config.existingSecret" "secrets.backend" \
  --set config.existingSecret=rg-settings --set auth.proxy.iap.audience= \
  --set secrets.backend=gcpsm --set secrets.gcpsm.projectId=rg-project
accept "gcpsm with projectId" --set secrets.backend=gcpsm --set secrets.gcpsm.projectId=rg-project
# The rendered shape: snake_case keys V1SecretsConfig binds, under server.secrets,
# and absent entirely under the default backend.
executed=$((executed + 1))
_sb="$(render --set secrets.backend=gcpsm --set secrets.gcpsm.projectId=rg-project \
  --set 'secrets.gcpsm.replicationLocations={us-central1,us-east1}' --show-only templates/secret-settings.yaml)"
_sd="$(render --show-only templates/secret-settings.yaml)"
if ! printf '%s\n' "$_sb" | grep -q '^kind: Secret$' || ! printf '%s\n' "$_sd" | grep -q '^kind: Secret$'; then
  echo "FAIL  server.secrets shape: a render produced no settings Secret, so nothing was inspected"
  failed=$((failed + 1))
elif printf '%s\n' "$_sb" | grep -qE '^      secrets:$' \
  && printf '%s\n' "$_sb" | grep -qE '^        backend: gcpsm$' \
  && printf '%s\n' "$_sb" | grep -qE '^        gcp_project_id: rg-project$' \
  && printf '%s\n' "$_sb" | grep -A2 -E '^        gcp_replication_locations:$' | grep -qE '^        - us-east1$' \
  && ! printf '%s\n' "$_sd" | grep -qE '^      secrets:$'; then
  echo "ok    gcpsm renders server.secrets.{backend,gcp_project_id,gcp_replication_locations}; local renders no server.secrets"
else
  echo "FAIL  server.secrets shape: gcpsm did not render the snake_case keys, or local rendered a secrets block"
  failed=$((failed + 1))
fi
unset _sb _sd

echo "== workspaceStorage.nfs =="
# One value drives both server.project_storage and the hub pod's NFS mount,
# because with backend nfs the hub's /readyz fails unless
# <mount_root>/<shares[0].id> is a mounted volume in the hub container. These
# rows pin the guards in scion-hub.nfsWorkspace and the shape the two consumers
# render. NFS is the minimum that enables it; placeholders only (RFC 5737 IP).
NFS=(--set workspaceStorage.nfs.enabled=true --set-string workspaceStorage.nfs.server=192.0.2.10
  --set-string workspaceStorage.nfs.export=/rg_share --set-string workspaceStorage.nfs.shareId=rg-share
  --set-string workspaceStorage.nfs.pvName=rg-pv)
reject "enabled without server" "requires workspaceStorage.nfs.server" "${NFS[@]}" --set-string workspaceStorage.nfs.server=
reject "enabled without export" "requires workspaceStorage.nfs.export" "${NFS[@]}" --set-string workspaceStorage.nfs.export=
reject "enabled without shareId" "requires workspaceStorage.nfs.shareId" "${NFS[@]}" --set-string workspaceStorage.nfs.shareId=
accept "enabled without pvName (agent pods mount the share inline)" "${NFS[@]}" --set-string workspaceStorage.nfs.pvName=
reject "pvName that is not an object name" "workspaceStorage.nfs.pvName is" "${NFS[@]}" --set-string workspaceStorage.nfs.pvName=Bad_Name
reject "enabled with config.extra.server.workspace_storage" "config.extra also sets server.workspace_storage" \
  "${NFS[@]}" --set-string config.extra.server.workspace_storage.backend=local
reject "enabled with config.extra.server.project_storage" "config.extra also sets server.project_storage" \
  "${NFS[@]}" --set-string config.extra.server.project_storage.backend=local
reject "enabled with config.extra.server.shared_dir_storage" "config.extra also sets server.shared_dir_storage" \
  "${NFS[@]}" --set-string config.extra.server.shared_dir_storage.backend=local
reject "enabled with config.existingSecret" "inline settings values (workspaceStorage.nfs.enabled, workspaceStorage.nfs.server, workspaceStorage.nfs.export, workspaceStorage.nfs.shareId, workspaceStorage.nfs.pvName)" \
  --set agents.imageRegistry= --set auth.proxy.iap.audience= --set config.existingSecret=operator-owned "${NFS[@]}"
reject "share field set while disabled" "workspaceStorage.nfs.server set while workspaceStorage.nfs.enabled is false" \
  --set-string workspaceStorage.nfs.server=192.0.2.10
reject "shareId with a slash" "workspaceStorage.nfs.shareId is" "${NFS[@]}" --set-string workspaceStorage.nfs.shareId=a/b
reject "relative mountRoot" "workspaceStorage.nfs.mountRoot is" "${NFS[@]}" --set-string workspaceStorage.nfs.mountRoot=mnt/nfs
reject "subpathRoot escaping with .." "workspaceStorage.nfs.subpathRoot is" "${NFS[@]}" --set-string workspaceStorage.nfs.subpathRoot=../escape
reject "relative export" "workspaceStorage.nfs.export is" "${NFS[@]}" --set-string workspaceStorage.nfs.export=rg_share
reject "homes: nfs without pvName" "requires workspaceStorage.nfs.pvName" "${NFS[@]}" --set-string workspaceStorage.nfs.pvName= --set-string workspaceStorage.nfs.homes=nfs
reject "homes: nfs while disabled" "workspaceStorage.nfs.homes set while workspaceStorage.nfs.enabled is false" --set-string workspaceStorage.nfs.homes=nfs
reject "homesOptions.leaf while homes is local" "workspaceStorage.nfs.homesOptions.leaf set while workspaceStorage.nfs.homes is local" "${NFS[@]}" --set-string workspaceStorage.nfs.homesOptions.leaf=broker
reject "invalid homes value (template guard)" "workspaceStorage.nfs.homes is" --skip-schema-validation "${NFS[@]}" --set-string workspaceStorage.nfs.homes=gcs
reject "invalid homesOptions.leaf (template guard)" "workspaceStorage.nfs.homesOptions.leaf is" --skip-schema-validation "${NFS[@]}" --set-string workspaceStorage.nfs.homes=nfs --set-string workspaceStorage.nfs.homesOptions.leaf=node
reject "negative homesOptions.stopGraceSeconds (template guard)" "workspaceStorage.nfs.homesOptions.stopGraceSeconds is" --skip-schema-validation "${NFS[@]}" --set-string workspaceStorage.nfs.homes=nfs --set workspaceStorage.nfs.homesOptions.stopGraceSeconds=-1
reject "homes: nfs with config.existingSecret" "workspaceStorage.nfs.homes" \
  --set agents.imageRegistry= --set auth.proxy.iap.audience= --set config.existingSecret=operator-owned "${NFS[@]}" --set-string workspaceStorage.nfs.homes=nfs
accept "the minimal enabled set" "${NFS[@]}"
accept "homes: nfs with pvName" "${NFS[@]}" --set-string workspaceStorage.nfs.homes=nfs

# THE POSITIVE SHAPE, and the one assertion the runtime owner asked for: the hub
# container's mountPath must equal the RENDERED mount_root + "/" + shares[0].id,
# both read back out of the manifest - not compared against the values that were
# set, which would pass for a template that hardcoded the same literal twice.
# Non-default mountRoot and shareId so a default leaking into either side shows.
# uid/gid are not values: they must render as the non-default securityContext.
executed=$((executed + 1))
_nf="$(render "${NFS[@]}" --set-string workspaceStorage.nfs.mountRoot=/srv/rg-root \
  --set-string workspaceStorage.nfs.shareId=rg-other --set-string workspaceStorage.nfs.subpathRoot=team/projects \
  --set hub.securityContext.runAsUser=2001 --set hub.securityContext.runAsGroup=2002)"
_nf_root="$(printf '%s\n' "$_nf" | sed -n 's/^          mount_root: //p')"
_nf_id="$(printf '%s\n' "$_nf" | sed -n 's/^            id: //p')"
_nf_mount="$(printf '%s\n' "$_nf" | grep -A1 -E '^            - name: workspace-nfs$' | sed -n 's/^              mountPath: "\(.*\)"$/\1/p')"
_nf_vol="$(printf '%s\n' "$_nf" | grep -A4 -E '^        - name: workspace-nfs$')"
if ! printf '%s\n' "$_nf" | grep -qE '^kind: Deployment$'; then
  echo "FAIL  NFS shape: the render produced no Deployment, so nothing was inspected"
  printf '        got: %s\n' "$(printf '%s' "$_nf" | tr '\n' ' ' | cut -c1-200)"
  failed=$((failed + 1))
elif [ -n "$_nf_root" ] && [ -n "$_nf_id" ] && [ "$_nf_mount" = "${_nf_root}/${_nf_id}" ] \
  && [ "$_nf_mount" = "/srv/rg-root/rg-other" ] \
  && printf '%s\n' "$_nf" | grep -qE '^      project_storage:$' \
  && ! printf '%s\n' "$_nf" | grep -qE '^      workspace_storage:$' \
  && printf '%s\n' "$_nf" | grep -qE '^        backend: nfs$' \
  && printf '%s\n' "$_nf" | grep -qE '^          subpath_root: team/projects$' \
  && printf '%s\n' "$_nf" | grep -qE '^          uid: 2001$' \
  && printf '%s\n' "$_nf" | grep -qE '^          gid: 2002$' \
  && printf '%s\n' "$_nf" | grep -qE '^            pv_name: rg-pv$' \
  && printf '%s\n' "$_nf" | grep -qE '^            server: 192\.0\.2\.10$' \
  && printf '%s\n' "$_nf" | grep -qE '^          - export: /rg_share$' \
  && printf '%s\n' "$_nf_vol" | grep -qE '^          nfs:$' \
  && printf '%s\n' "$_nf_vol" | grep -qE '^            server: "192\.0\.2\.10"$' \
  && printf '%s\n' "$_nf_vol" | grep -qE '^            path: "/rg_share"$' \
  && printf '%s\n' "$_nf_vol" | grep -qE '^            readOnly: false$'; then
  echo "ok    NFS renders server.project_storage and an inline nfs volume mounted at mount_root/shares[0].id (${_nf_mount})"
else
  echo "FAIL  NFS shape: mountPath=${_nf_mount:-<none>} mount_root=${_nf_root:-<none>} shares[0].id=${_nf_id:-<none>}, or a settings or volume field is missing"
  failed=$((failed + 1))
fi
unset _nf _nf_root _nf_id _nf_mount _nf_vol
# Without pvName the settings carry no pv_name (agent pods mount the share
# inline) and the hub pod still mounts the export at mount_root/shares[0].id.
# When hub.securityContext.runAsUser is null (default), server.project_storage.nfs.uid
# defaults to 1000 (matching hub-gke's USER 1000:1000), never 0.
executed=$((executed + 1))
_ni="$(render "${NFS[@]}" --set-string workspaceStorage.nfs.pvName=)"
_ni_mount="$(printf '%s\n' "$_ni" | grep -A1 -E '^            - name: workspace-nfs$' | sed -n 's/^              mountPath: "\(.*\)"$/\1/p')"
if ! printf '%s\n' "$_ni" | grep -qE '^kind: Deployment$'; then
  echo "FAIL  NFS without pvName: the render produced no Deployment, so nothing was inspected"
  failed=$((failed + 1))
elif printf '%s\n' "$_ni" | grep -qE '^      project_storage:$' \
  && ! printf '%s\n' "$_ni" | grep -qE 'pv_name' \
  && printf '%s\n' "$_ni" | grep -qE '^          uid: 1000$' \
  && printf '%s\n' "$_ni" | grep -qE '^          gid: 1000$' \
  && printf '%s\n' "$_ni" | grep -qE '^            server: 192\.0\.2\.10$' \
  && printf '%s\n' "$_ni" | grep -qE '^          - export: /rg_share$' \
  && [ "$_ni_mount" = "/mnt/scion-nfs/rg-share" ]; then
  echo "ok    NFS without pvName renders shares[0] with no pv_name, default uid/gid 1000, and keeps the hub mount (${_ni_mount})"
else
  echo "FAIL  NFS without pvName: mountPath=${_ni_mount:-<none>}, or pv_name rendered, or uid/gid != 1000, or a settings field is missing"
  failed=$((failed + 1))
fi
unset _ni _ni_mount
# Standalone secret-settings.yaml render with NFS must still validate
# hub.securityContext via scion-hub.validatedSecurityContext (never leaking an
# unvalidated negative uid into server.project_storage.nfs.uid).
reject "NFS standalone settings render rejects negative runAsUser, helper layer" "runAsUser must be >= 1" \
  --skip-schema-validation "${NFS[@]}" --set hub.securityContext.runAsUser=-1 -s templates/secret-settings.yaml

# External relay Deployment uses scion-hub.nonRootPodSecurityContext on pod and
# scion-hub.nonRootSecurityContext on container: verify ONLY the relay Deployment
# document for both default (runAsUser: null) and explicit override.
_SC_REL_ARGS=("${PG[@]}" "${TRANSPORT[@]}" --set relay.enabled=true --set-string conduit.existingPeerSecret=rg-peer
  --set conduit.internalTls.enabled=true --set-string conduit.internalTls.existingSecret=rg-relay
  --set conduit.internalTls.allowUnverifiedImage=true
  --set image.digest=sha256:0000000000000000000000000000000000000000000000000000000000000000)
executed=$((executed + 1))
_sc_rel="$(render -s templates/relay-deployment.yaml "${_SC_REL_ARGS[@]}")"
_sc_rel_pod_nr="$(printf '%s\n' "$_sc_rel" | grep -cE '^        runAsNonRoot: true$' || true)"
_sc_rel_ctr_nr="$(printf '%s\n' "$_sc_rel" | grep -cE '^            runAsNonRoot: true$' || true)"
_sc_rel_pod_gid="$(printf '%s\n' "$_sc_rel" | grep -cE '^        runAsGroup:' || true)"
_sc_rel_ctr_gid="$(printf '%s\n' "$_sc_rel" | grep -cE '^            runAsGroup: 1000$' || true)"
if ! printf '%s\n' "$_sc_rel" | grep -qE '^  name: t-scion-hub-relay$'; then
  echo "FAIL  relay default securityContext: render produced no relay Deployment"
  failed=$((failed + 1))
elif [ "$_sc_rel_pod_nr" -eq 1 ] && [ "$_sc_rel_ctr_nr" -eq 3 ] \
  && [ "$_sc_rel_pod_gid" -eq 0 ] && [ "$_sc_rel_ctr_gid" -eq 3 ] \
  && ! printf '%s\n' "$_sc_rel" | grep -qE 'runAsUser:'; then
  echo "ok    relay Deployment default sets runAsNonRoot on pod+containers (init-scion-home + proxy + relay), omits runAsUser & pod runAsGroup, keeps container runAsGroup: 1000"
else
  echo "FAIL  relay Deployment default securityContext: pod_nr=${_sc_rel_pod_nr} ctr_nr=${_sc_rel_ctr_nr} pod_gid=${_sc_rel_pod_gid} ctr_gid=${_sc_rel_ctr_gid}"
  failed=$((failed + 1))
fi
unset _sc_rel _sc_rel_pod_nr _sc_rel_ctr_nr _sc_rel_pod_gid _sc_rel_ctr_gid

executed=$((executed + 1))
_sc_rel_exp="$(render -s templates/relay-deployment.yaml "${_SC_REL_ARGS[@]}" --set hub.securityContext.runAsUser=2001)"
_sc_rel_exp_uid="$(printf '%s\n' "$_sc_rel_exp" | grep -cE '^[[:space:]]+runAsUser: 2001$' || true)"
_sc_rel_exp_gid="$(printf '%s\n' "$_sc_rel_exp" | grep -cE '^[[:space:]]+runAsGroup: 1000$' || true)"
if ! printf '%s\n' "$_sc_rel_exp" | grep -qE '^  name: t-scion-hub-relay$'; then
  echo "FAIL  relay explicit securityContext: render produced no relay Deployment"
  failed=$((failed + 1))
elif [ "$_sc_rel_exp_uid" -eq 4 ] && [ "$_sc_rel_exp_gid" -eq 4 ]; then
  echo "ok    relay Deployment explicit runAsUser=2001 renders runAsUser and runAsGroup on pod, init-scion-home, proxy, and relay"
else
  echo "FAIL  relay Deployment explicit runAsUser=2001: expected 4 uid and 4 gid lines, got uid=${_sc_rel_exp_uid} gid=${_sc_rel_exp_gid}"
  failed=$((failed + 1))
fi
unset _sc_rel_exp _sc_rel_exp_uid _sc_rel_exp_gid _SC_REL_ARGS
# Disabled (the default) renders neither half.
executed=$((executed + 1))
_nh="$(render "${NFS[@]}" --set-string workspaceStorage.nfs.homes=nfs \
  --set-string workspaceStorage.nfs.homesOptions.leaf=broker \
  --set workspaceStorage.nfs.homesOptions.stopGraceSeconds=40 \
  --set workspaceStorage.nfs.homesOptions.terminationWaitSeconds=20 \
  --set workspaceStorage.nfs.homesOptions.skeletonMaxBytes=134217728)"
if ! printf '%s\n' "$_nh" | grep -qE '^kind: Deployment$'; then
  echo "FAIL  NFS homes shape: the render produced no Deployment, so nothing was inspected"
  failed=$((failed + 1))
elif printf '%s\n' "$_nh" | grep -qE '^        homes: nfs$' \
  && printf '%s\n' "$_nh" | grep -qE '^        homes_options:$' \
  && printf '%s\n' "$_nh" | grep -qE '^          leaf: broker$' \
  && printf '%s\n' "$_nh" | grep -qE '^          stop_grace_seconds: 40$' \
  && printf '%s\n' "$_nh" | grep -qE '^          termination_wait_seconds: 20$' \
  && printf '%s\n' "$_nh" | grep -qE '^          skeleton_max_bytes: 134217728$'; then
  echo "ok    NFS homes: nfs renders server.project_storage.homes and homes_options"
else
  echo "FAIL  NFS homes shape: homes or homes_options fields missing in rendered settings"
  failed=$((failed + 1))
fi
unset _nh
executed=$((executed + 1))
_nd="$(render)"
if ! printf '%s\n' "$_nd" | grep -qE '^kind: Deployment$'; then
  echo "FAIL  NFS disabled: the render produced no Deployment, so nothing was inspected"
  failed=$((failed + 1))
elif ! printf '%s\n' "$_nd" | grep -qE 'project_storage:|workspace_storage:|workspace-nfs|^ +nfs:$'; then
  echo "ok    NFS disabled renders no storage block and no NFS volume or mount"
else
  echo "FAIL  NFS disabled still rendered a storage block or an NFS volume"
  failed=$((failed + 1))
fi
unset _nd

echo "== runtime.gke =="
# server.broker.instances[0].runtime_target.gke defaults to true and can be set
# to false via runtime.gke; retired top-level runtimes in config.extra is refused.
reject "config.extra setting retired top-level runtimes" "must not carry top-level runtimes" \
  --set config.extra.runtimes.kubernetes.gke=false
reject "gke false with config.existingSecret" "inline settings values (runtime.gke)" \
  --set agents.imageRegistry= --set auth.proxy.iap.audience= --set config.existingSecret=operator-owned --set runtime.gke=false
reject "gke string \"false\" with config.existingSecret, schema skipped" "inline settings values (runtime.gke)" \
  --skip-schema-validation --set agents.imageRegistry= --set auth.proxy.iap.audience= \
  --set config.existingSecret=operator-owned --set-string runtime.gke=false
reject "gke not a boolean, schema layer" "runtime.gke" --set-string runtime.gke=false
reject "gke not a boolean, template layer" "runtime.gke is \"false\"; it must be a boolean" \
  --skip-schema-validation --set-string runtime.gke=false
executed=$((executed + 1))
_gf="$(render --set runtime.gke=false --show-only templates/secret-settings.yaml)"
_gt="$(render --show-only templates/secret-settings.yaml)"
if ! printf '%s\n' "$_gf" | grep -q '^kind: Secret$' || ! printf '%s\n' "$_gt" | grep -q '^kind: Secret$'; then
  echo "FAIL  runtime.gke shape: a render produced no settings Secret, so nothing was inspected"
  failed=$((failed + 1))
elif printf '%s\n' "$_gf" | grep -A3 -E '^          runtime_target:$' | grep -qE '^            gke: false$' \
  && printf '%s\n' "$_gt" | grep -A3 -E '^          runtime_target:$' | grep -qE '^            gke: true$'; then
  echo "ok    runtime.gke=false renders server.broker.instances[0].runtime_target.gke: false; the default renders true"
else
  echo "FAIL  runtime.gke shape: false did not render gke: false, or the default did not render gke: true"
  failed=$((failed + 1))
fi
unset _gf _gt

echo "== Deployment selector labels are a contract =="
# CONTRACT, NOT STYLE. A Terraform-owned NEG Service selects the hub's pods by
# exactly these two labels, app.kubernetes.io/name and app.kubernetes.io/instance,
# with values derived from the chart name (or nameOverride) and the release
# name. Change the set or the derivation and that Service selects nothing:
# the load balancer's backends drain, nothing in this chart goes red, and
# Kubernetes reports the Deployment healthy. spec.selector is also immutable on
# an existing Deployment, so a change here cannot be rolled out in place.
# If you must change these labels, change the Terraform selector in the same
# release and plan for a Deployment replacement.
#
# Each row pins spec.selector.matchLabels to EXACTLY the two keys (no more, no
# fewer) and checks the pod template carries both with the same values.
# _matchlabels <release> <helm args...> prints "key=value" lines from the
# Deployment's spec.selector.matchLabels, sorted.
_matchlabels() {
  local rel="$1"; shift
  "$HELM" template "$rel" "$CHART" "${BASE[@]}" "$@" --show-only templates/deployment.yaml 2>&1 \
    | awk '/^  selector:$/ {s=1; next}
           s==1 && /^    matchLabels:$/ {s=2; next}
           s==2 && /^      [^ ]/ {sub(/^      /, ""); sub(/: /, "="); gsub(/"/, ""); print; next}
           s==2 {exit}' | sort
}
_podlabels() {
  local rel="$1"; shift
  "$HELM" template "$rel" "$CHART" "${BASE[@]}" "$@" --show-only templates/deployment.yaml 2>&1 \
    | awk '/^  template:$/ {s=1; next}
           s==1 && /^      labels:$/ {s=2; next}
           s==2 && /^        [^ ]/ {sub(/^        /, ""); sub(/: /, "="); gsub(/"/, ""); print; next}
           s==2 {exit}' | sort
}
_selector_row() { # _selector_row <label> <release> <expected name> <helm args...>
  local label="$1" rel="$2" name="$3"; shift 3
  executed=$((executed + 1))
  local want got pod
  want="$(printf 'app.kubernetes.io/instance=%s\napp.kubernetes.io/name=%s\n' "$rel" "$name")"
  got="$(_matchlabels "$rel" "$@")"
  pod="$(_podlabels "$rel" "$@")"
  if [ "$got" != "$want" ]; then
    echo "FAIL  selector contract, ${label}: matchLabels is not exactly name=${name}, instance=${rel}"
    echo "        got: $(printf '%s' "$got" | tr '\n' ' ')"
    failed=$((failed + 1))
  elif ! printf '%s\n' "$pod" | grep -qxF "app.kubernetes.io/name=${name}" \
    || ! printf '%s\n' "$pod" | grep -qxF "app.kubernetes.io/instance=${rel}"; then
    echo "FAIL  selector contract, ${label}: the pod template does not carry the selector labels"
    echo "        got: $(printf '%s' "$pod" | tr '\n' ' ')"
    failed=$((failed + 1))
  else
    echo "ok    selector contract, ${label}: matchLabels is exactly name=${name}, instance=${rel}"
  fi
}
_selector_row "chart name, release t" t scion-hub
_selector_row "chart name, another release" scion-prod scion-hub
_selector_row "nameOverride" scion-prod hub-override --set nameOverride=hub-override
_selector_row "fullnameOverride does not reach the selector" t scion-hub --set fullnameOverride=something-else
unset -f _matchlabels _podlabels _selector_row

echo "== scion-hub.fullname injectivity and upgrade compatibility =="
# Extract sorted "<Kind>/<metadata.name>" lines from a rendered manifest stream.
_kind_names() {
  awk '
    /^---$/      { k=""; m=0; next }
    /^kind: /    { k=$2; next }
    /^metadata:/ { m=1; next }
    m && /^[^ ]/ { m=0 }
    m && /^  name: / && k != "" { print k "/" $2; m=0 }
  ' | sort
}
_deploy_name() {
  local rel="$1"; shift
  local out rc
  out="$("$HELM" template "$rel" "$CHART" "${BASE[@]}" -n scion-system "$@" 2>&1)"; rc=$?
  [ "$rc" -eq 0 ] || return 1
  printf '%s\n' "$out" | awk '
    /^---$/      { k=""; m=0; next }
    /^kind: /    { k=$2; next }
    /^metadata:/ { m=1; next }
    m && /^[^ ]/ { m=0 }
    k == "Deployment" && m && /^  name: / { print $2; exit }
  '
}

# 1. Two installs in one namespace ('prod' and 'prod-scion-hub'): all 8 rendered
#    manifests have distinct names and zero overlapping Kind/name pairs.
executed=$((executed + 1))
_fn_a="$("$HELM" template prod "$CHART" "${BASE[@]}" -n scion-system 2>&1)"; _rc_fn_a=$?
_fn_b="$("$HELM" template prod-scion-hub "$CHART" "${BASE[@]}" -n scion-system 2>&1)"; _rc_fn_b=$?
_kn_a="$(printf '%s\n' "$_fn_a" | _kind_names)"
_kn_b="$(printf '%s\n' "$_fn_b" | _kind_names)"
_kn_a_n="$(printf '%s\n' "$_kn_a" | grep -c '/' || true)"
_kn_b_n="$(printf '%s\n' "$_kn_b" | grep -c '/' || true)"
_kn_union_n="$(printf '%s\n%s\n' "$_kn_a" "$_kn_b" | grep '/' | sort -u | wc -l | tr -d ' ')"
if [ "$_rc_fn_a" -ne 0 ] || [ "$_rc_fn_b" -ne 0 ] || [ "$_kn_a_n" -ne 10 ] || [ "$_kn_b_n" -ne 10 ]; then
  echo "FAIL  fullname two-release render failed or missed manifests (rc=${_rc_fn_a}/${_rc_fn_b}, counts=${_kn_a_n}/${_kn_b_n})"
  failed=$((failed + 1))
elif [ "$_kn_union_n" -eq 20 ] \
     && printf '%s\n' "$_kn_a" | grep -qxF "Deployment/prod-scion-hub" \
     && printf '%s\n' "$_kn_a" | grep -qxF "Secret/prod-scion-hub-session" \
     && printf '%s\n' "$_kn_b" | grep -qxF "Deployment/prod-scion-hub-scion-hub" \
     && printf '%s\n' "$_kn_b" | grep -qxF "Secret/prod-scion-hub-scion-hub-session"; then
  echo "ok    fullname: 'prod' and 'prod-scion-hub' in one namespace render 20/20 disjoint Kind/name pairs"
else
  echo "FAIL  fullname: 'prod' and 'prod-scion-hub' share object names (distinct=${_kn_union_n}/20)"
  failed=$((failed + 1))
fi

# 2. Chained suffix pair ('prod-scion-hub' vs 'prod-scion-hub-scion-hub') stays distinct.
executed=$((executed + 1))
_ch_a="$(_deploy_name prod-scion-hub)" || _ch_a=""
_ch_b="$(_deploy_name prod-scion-hub-scion-hub)" || _ch_b=""
if [ "$_ch_a" = "prod-scion-hub-scion-hub" ] && [ "$_ch_b" = "prod-scion-hub-scion-hub-scion-hub" ]; then
  echo "ok    fullname: chained '-scion-hub' suffix releases stay distinct (${_ch_a} vs ${_ch_b})"
else
  echo "FAIL  fullname: chained suffix pair got '${_ch_a}' vs '${_ch_b}'"
  failed=$((failed + 1))
fi

# 3-7. Documented 'scion-hub' release and common non-colliding shapes keep exact pre-fix names.
_fullname_row() { # _fullname_row <label> <release> <want> [extra helm args...]
  local label="$1" rel="$2" want="$3"; shift 3
  executed=$((executed + 1))
  local got
  got="$(_deploy_name "$rel" "$@")" || got=""
  if [ -n "$got" ] && [ "$got" = "$want" ]; then
    echo "ok    fullname preserved (${label}): release '${rel}' -> '${got}'"
  else
    echo "FAIL  fullname preserved (${label}): release '${rel}' got '${got}', want '${want}'"
    failed=$((failed + 1))
  fi
}
_fullname_row "documented install name" scion-hub scion-hub
_fullname_row "chart-name prefix" scion-hub-prod scion-hub-prod
_fullname_row "chart-name infix" my-scion-hub-1 my-scion-hub-1
_fullname_row "plain short release" myhub myhub-scion-hub
_fullname_row "terraform hub-gke shape" tfha-gke-h3 tfha-gke-h3-scion-hub

# 8. nameOverride suffix collision is separated while exact match is preserved.
executed=$((executed + 1))
_no_a="$(_deploy_name prod --set nameOverride=custom)" || _no_a=""
_no_b="$(_deploy_name prod-custom --set nameOverride=custom)" || _no_b=""
_no_c="$(_deploy_name custom --set nameOverride=custom)" || _no_c=""
if [ "$_no_a" = "prod-custom" ] && [ "$_no_b" = "prod-custom-custom" ] && [ "$_no_c" = "custom" ]; then
  echo "ok    fullname with nameOverride=custom: prod->${_no_a}, prod-custom->${_no_b}, custom->${_no_c}"
else
  echo "FAIL  fullname with nameOverride=custom: got '${_no_a}', '${_no_b}', '${_no_c}'"
  failed=$((failed + 1))
fi

# 9. Conditional digest for >63 chars under a long periodic nameOverride where
#    plain 'trunc 63 | trimSuffix "-"' merges both releases onto one 62-char name.
executed=$((executed + 1))
_long_r1="rrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrrr"
_long_r2="${_long_r1}-x"
_long_no="x-x-x-x-x-x-x-x-x-x-x-x-x-x"
_dg_a="$(_deploy_name "$_long_r1" --set nameOverride="$_long_no")" || _dg_a=""
_dg_b="$(_deploy_name "$_long_r2" --set nameOverride="$_long_no")" || _dg_b=""
if [ -n "$_dg_a" ] && [ -n "$_dg_b" ] \
   && [ "$_dg_a" != "$_dg_b" ] \
   && [ "${#_dg_a}" -le 63 ] && [ "${#_dg_b}" -le 63 ] \
   && printf '%s\n' "$_dg_a" | grep -Eq '^[a-z]([-a-z0-9]*[a-z0-9])?-[0-9a-f]{10}$' \
   && printf '%s\n' "$_dg_b" | grep -Eq '^[a-z]([-a-z0-9]*[a-z0-9])?-[0-9a-f]{10}$'; then
  echo "ok    fullname >63 digest under long nameOverride separates shared-prefix releases (${_dg_a##*-} vs ${_dg_b##*-})"
else
  echo "FAIL  fullname >63 digest under long nameOverride: got '${_dg_a}' (${#_dg_a}) and '${_dg_b}' (${#_dg_b})"
  failed=$((failed + 1))
fi

# 10. fullnameOverride preserves pre-fix object names for an existing '-scion-hub' release.
executed=$((executed + 1))
_fo_out="$("$HELM" template prod-scion-hub "$CHART" "${BASE[@]}" -n scion-system --set fullnameOverride=prod-scion-hub 2>&1)"; _fo_rc=$?
_fo_kn="$(printf '%s\n' "$_fo_out" | _kind_names)"
if [ "$_fo_rc" -eq 0 ] && [ "$_fo_kn" = "$_kn_a" ] && [ "$_kn_a_n" -eq 10 ]; then
  echo "ok    fullnameOverride=prod-scion-hub keeps every pre-fix object name on upgrade"
else
  echo "FAIL  fullnameOverride=prod-scion-hub did not preserve pre-fix object names (rc=${_fo_rc})"
  failed=$((failed + 1))
fi

# 11-12. NOTES.txt upgrade notice & Workload Identity rebind note fire iff fullname moved.
_fn_notes_tmp="$(mktemp -d 2>/dev/null || true)"
if [ -n "$_fn_notes_tmp" ] && cp -r "$CHART" "$_fn_notes_tmp/c" 2>/dev/null \
   && { printf '{{- define "probe.notes" -}}\n'
        cat "$CHART/templates/NOTES.txt"
        printf '{{- end -}}\napiVersion: v1\nkind: ConfigMap\nmetadata:\n  name: notes-probe\ndata:\n  notes: |\n'
        printf '{{ include "probe.notes" . | indent 4 }}\n'
      } >"$_fn_notes_tmp/c/templates/zz-notes-probe.yaml" 2>/dev/null; then
  _render_fn_notes() {
    local rel="$1"; shift
    "$HELM" template "$rel" "$_fn_notes_tmp/c" "${BASE[@]}" -n scion-system \
      --set serviceAccount.gcpServiceAccount=hub@proj.iam.gserviceaccount.com \
      --show-only templates/zz-notes-probe.yaml "$@" 2>&1
  }
  executed=$((executed + 1))
  _n_ren="$(_render_fn_notes prod-scion-hub)"; _rc_n_ren=$?
  if [ "$_rc_n_ren" -eq 0 ] \
     && printf '%s' "$_n_ren" | grep -qF "Scion hub prod-scion-hub-scion-hub installed" \
     && printf '%s' "$_n_ren" | grep -qF "fullnameOverride: prod-scion-hub" \
     && printf '%s' "$_n_ren" | grep -qF "roles/iam.workloadIdentityUser" \
     && printf '%s' "$_n_ren" | grep -qF "scion-system/prod-scion-hub-scion-hub"; then
    echo "ok    NOTES.txt prints fullnameOverride upgrade path and Workload Identity rebind note when fullname moved"
  else
    echo "FAIL  NOTES.txt missing fullnameOverride upgrade path or Workload Identity rebind note for prod-scion-hub (rc=${_rc_n_ren})"
    failed=$((failed + 1))
  fi

  executed=$((executed + 1))
  _n_sh="$(_render_fn_notes scion-hub)"; _rc_n_sh=$?
  _n_pr="$(_render_fn_notes prod)"; _rc_n_pr=$?
  _n_fo="$(_render_fn_notes prod-scion-hub --set fullnameOverride=prod-scion-hub)"; _rc_n_fo=$?
  if [ "$_rc_n_sh" -eq 0 ] && [ "$_rc_n_pr" -eq 0 ] && [ "$_rc_n_fo" -eq 0 ] \
     && printf '%s' "$_n_sh" | grep -qF "Scion hub scion-hub installed" \
     && printf '%s' "$_n_pr" | grep -qF "Scion hub prod-scion-hub installed" \
     && printf '%s' "$_n_fo" | grep -qF "Scion hub prod-scion-hub installed" \
     && ! printf '%s\n%s\n%s' "$_n_sh" "$_n_pr" "$_n_fo" | grep -qF "UPGRADE NOTICE: THIS RELEASE'S FULL NAME HAS CHANGED"; then
    echo "ok    NOTES.txt omits the fullname-rename notice when fullname did not move"
  else
    echo "FAIL  NOTES.txt falsely printed the fullname-rename notice or failed to render on unchanged releases"
    failed=$((failed + 1))
  fi
else
  executed=$((executed + 2))
  echo "FAIL  could not set up NOTES probe for fullname checks"
  echo "FAIL  could not set up NOTES probe for fullname silence checks"
  failed=$((failed + 2))
fi
[ -n "$_fn_notes_tmp" ] && rm -rf "$_fn_notes_tmp"
unset -f _kind_names _deploy_name _fullname_row _render_fn_notes

echo "== hub identity is stable across upgrade and independent of the release name =="
# hub.hubId must be used verbatim and must never be derived from anything Helm
# regenerates. A chart that interpolated .Release.Name or .Release.Revision would
# pass every case above and still re-scope the hub's storage on upgrade.
# ESTABLISH THAT THERE IS A RENDER BEFORE COMPARING RENDERS. Comparing two
# hashes is a bare negative wearing a positive's clothes: two failed renders
# agree, and this printed "ok render is identical for install and upgrade" on a
# machine where nothing rendered at all. It is the strongest false pass in this
# file, because the assertion it fakes - that hub identity survives an upgrade -
# is the one the whole hubId design exists for.
#
# 🔴 THE FIRST FIX FOR THAT WAS INCOMPLETE AND SHIPPED, AND THE REASON IS WORTH
# MORE THAN THE FIX. It tested `[ -z "$_a" ]`. But the defect was never "the
# output was empty" - it was "nothing rendered, and the check could not tell."
# Emptiness was the symptom in the world it was found in: no helm, so nothing
# on stdout. `render()` ends `2>&1`, so when helm IS present and the render
# fails, the output is not empty - it is the error message, and the two error
# messages are identical. Measured at 8cc8d9b with `hub.baseUrl` added to the
# schema's required list (helm v3.16.3+gcfd0749, /tmp/linux-amd64/helm):
#
#   install rc=1 bytes=127   upgrade rc=1 bytes=127   -z fires? NO   shas equal? YES
#   -> "ok    render is identical for install and upgrade"
#
# Found by gd-p0-rev-2 and gd-p0-rev-3 independently, from different containers,
# byte-identical. THE REMEDY ARRIVED CARRYING THE DEFECT IT WAS WRITTEN TO
# REMOVE, because it was written against the description of the bug rather than
# against its mechanism. So this now gates on what is actually claimed - that
# helm SUCCEEDED and produced the manifest whose identity is under test - and
# keeps `-z` as well, which costs nothing and is not the load-bearing arm.
executed=$((executed + 1))
_a="$(render)"; _rc_a=$?
_b="$(render --is-upgrade)"; _rc_b=$?
if [ "$_rc_a" -ne 0 ] || [ "$_rc_b" -ne 0 ]; then
  echo "FAIL  install/upgrade comparison: helm EXITED NON-ZERO (install=${_rc_a} upgrade=${_rc_b}), so nothing was compared"
  echo "        got: $(printf '%s' "$_a" | tr '\n' ' ' | cut -c1-160)"
  failed=$((failed + 1))
elif [ -z "$_a" ] || [ -z "$_b" ]; then
  echo "FAIL  install/upgrade comparison: one or both renders were EMPTY, so nothing was compared"
  failed=$((failed + 1))
elif ! printf '%s\n' "$_a" | grep -qE '^kind: Deployment$' \
  || ! printf '%s\n' "$_b" | grep -qE '^kind: Deployment$'; then
  echo "FAIL  install/upgrade comparison: helm exited 0 but the output carries no Deployment, so the compared strings are not the manifest"
  failed=$((failed + 1))
elif [ "$(printf '%s' "$_a" | sha256sum)" = "$(printf '%s' "$_b" | sha256sum)" ]; then
  echo "ok    render is identical for install and upgrade"
else
  echo "FAIL  render differs between install and upgrade"; failed=$((failed + 1))
fi
for rel in t other-release t2; do
  executed=$((executed + 1))
  got="$("$HELM" template "$rel" "$CHART" "${BASE[@]}" | grep -oE 'scion\.dev/hub-id: .*' | sort -u)"
  if [ "$got" = 'scion.dev/hub-id: "ci-minimal"' ]; then
    echo "ok    hub-id verbatim under release name '${rel}'"
  else
    echo "FAIL  hub-id under release '${rel}': ${got}"; failed=$((failed + 1))
  fi
done

echo "== hub.pdb, hub.topologySpreadConstraints, conduit.relayMode=external and relay role =="
reject "hub.pdb with both minAvailable and maxUnavailable" "never both" \
  --set hub.pdb.enabled=true --set hub.pdb.minAvailable=1 --set hub.pdb.maxUnavailable=1
reject "hub.pdb with malformed minAvailable" "must be a non-negative integer or a percentage" \
  --skip-schema-validation --set hub.pdb.enabled=true --set-string hub.pdb.minAvailable=abc
reject "hub.topologySpreadConstraints embedding a credential" "has the shape of a credential" \
  --set 'hub.topologySpreadConstraints[0].maxSkew=1' \
  --set-string 'hub.topologySpreadConstraints[0].topologyKey=ghp_A1b2C3d4E5f6G7h8I9j0K1l2M3n4O5p6Q7r8'
accept "hub.pdb default maxUnavailable=1" --set hub.pdb.enabled=true
executed=$((executed + 1))
_pdb_def="$(render --set hub.pdb.enabled=true -s templates/pdb.yaml)"
if printf '%s\n' "$_pdb_def" | grep -qxF '  maxUnavailable: 1'; then
  echo "ok    hub.pdb defaults to maxUnavailable: 1 (drain-safe on 1 replica, N-1 on >= 2 replicas)"
else
  echo "FAIL  hub.pdb default budget did not render maxUnavailable: 1"; failed=$((failed + 1))
fi
unset _pdb_def
accept "hub.pdb percentage maxUnavailable" --set hub.pdb.enabled=true --set-string hub.pdb.maxUnavailable="50%"
executed=$((executed + 1))
_pdb_out="$(render --set hub.pdb.enabled=true --set-string hub.pdb.maxUnavailable="50%" \
  --set 'hub.topologySpreadConstraints[0].maxSkew=1' \
  --set-string 'hub.topologySpreadConstraints[0].topologyKey=topology.kubernetes.io/zone' \
  --set-string 'hub.topologySpreadConstraints[0].whenUnsatisfiable=ScheduleAnyway')"
if printf '%s\n' "$_pdb_out" | grep -qxF 'kind: PodDisruptionBudget' \
  && printf '%s\n' "$_pdb_out" | grep -qxF '  maxUnavailable: "50%"' \
  && printf '%s\n' "$_pdb_out" | grep -qxF '      topologySpreadConstraints:'; then
  echo "ok    hub.pdb and hub.topologySpreadConstraints render expected PDB and pod scheduling blocks"
else
  echo "FAIL  hub.pdb / hub.topologySpreadConstraints shape did not match"; failed=$((failed + 1))
fi
unset _pdb_out

EXT_TLS_SQLITE=(--set image.digest=sha256:0000000000000000000000000000000000000000000000000000000000000000 --set conduit.internalTls.existingSecret=rg-conduit-tls --set conduit.internalTls.allowUnverifiedImage=true)
EXT_TLS=("${PG[@]}" "${TRANSPORT[@]}" "${EXT_TLS_SQLITE[@]}")

# External Conduit Relay (conduit.relayMode=external or relay.enabled=true)
# requires a shared PostgreSQL database across Hub and Relay pods even at
# replicaCount=1. Two layers per case (schema + --skip-schema-validation),
# plus config.extra and config.existingSecret interaction checks.
reject "conduit.relayMode=external with database.driver=sqlite, schema layer" \
  'database.driver does not match: "postgres"' \
  "${EXT_TLS_SQLITE[@]}" --set replicaCount=1 --set database.driver=sqlite \
  --set conduit.relayMode=external --set conduit.existingPeerSecret=rg-peer
reject "conduit.relayMode=external with database.driver=sqlite and config.existingSecret=null, schema layer" \
  'database.driver does not match: "postgres"' \
  "${EXT_TLS_SQLITE[@]}" --set replicaCount=1 --set config.existingSecret=null --set database.driver=sqlite \
  --set conduit.relayMode=external --set conduit.existingPeerSecret=rg-peer
reject "conduit.relayMode=external with database.driver=sqlite, template layer" \
  "requires a shared PostgreSQL database" \
  --skip-schema-validation "${EXT_TLS_SQLITE[@]}" --set replicaCount=1 --set database.driver=sqlite \
  --set conduit.relayMode=external --set conduit.existingPeerSecret=rg-peer
reject "conduit.relayMode=external + relay.enabled=false with sqlite, schema layer" \
  'database.driver does not match: "postgres"' \
  "${EXT_TLS_SQLITE[@]}" --set replicaCount=1 --set database.driver=sqlite \
  --set conduit.relayMode=external --set relay.enabled=false --set conduit.existingPeerSecret=rg-peer
reject "conduit.relayMode=external + relay.enabled=false with sqlite, template layer" \
  "requires a shared PostgreSQL database" \
  --skip-schema-validation "${EXT_TLS_SQLITE[@]}" --set replicaCount=1 --set database.driver=sqlite \
  --set conduit.relayMode=external --set relay.enabled=false --set conduit.existingPeerSecret=rg-peer
reject "relay.enabled=true (in_process) with database.driver=sqlite, schema layer" \
  'database.driver does not match: "postgres"' \
  "${EXT_TLS_SQLITE[@]}" --set replicaCount=1 --set database.driver=sqlite \
  --set conduit.internalTls.enabled=true --set relay.enabled=true --set conduit.existingPeerSecret=rg-peer
reject "relay.enabled=true (in_process) with database.driver=sqlite, template layer" \
  "requires a shared PostgreSQL database" \
  --skip-schema-validation "${EXT_TLS_SQLITE[@]}" --set replicaCount=1 --set database.driver=sqlite \
  --set conduit.internalTls.enabled=true --set relay.enabled=true --set conduit.existingPeerSecret=rg-peer
reject "config.extra server.hub.conduit.relay_mode=external with sqlite" \
  "requires a shared PostgreSQL database" \
  --set database.driver=sqlite --set config.extra.server.hub.conduit.relay_mode=external
accept "conduit.relayMode=external at replicaCount=1 with database.driver=postgres" \
  "${EXT_TLS[@]}" --set replicaCount=1 --set conduit.relayMode=external --set conduit.existingPeerSecret=rg-peer
accept "relay.enabled=true (in_process) at replicaCount=1 with database.driver=postgres" \
  "${EXT_TLS[@]}" --set replicaCount=1 --set conduit.internalTls.enabled=true \
  --set relay.enabled=true --set conduit.existingPeerSecret=rg-peer
accept "config.existingSecret with default sqlite driver is not blocked by external relay guard" \
  --set agents.imageRegistry= --set auth.proxy.iap.audience= \
  --set config.existingSecret=operator-pg-settings
accept "config.existingSecret with postgres + cloudsql (schema skipped) is not blocked" \
  --skip-schema-validation \
  --set agents.imageRegistry= --set auth.proxy.iap.audience= \
  --set config.existingSecret=operator-pg-settings \
  --set database.driver=postgres --set database.auth=iam \
  --set cloudsql.enabled=true --set cloudsql.instanceConnectionName=my-project:us-central1:db-1 \
  --set serviceAccount.gcpServiceAccount=hub@my-project.iam.gserviceaccount.com \
  --set storage.provider=gcs
reject "config.existingSecret + conduit.relayMode=external still refused by assertConfigSource" \
  "inline settings values (conduit.relayMode)" \
  --set agents.imageRegistry= --set auth.proxy.iap.audience= \
  --set config.existingSecret=operator-pg-settings \
  --set conduit.relayMode=external
reject "config.existingSecret + relay.enabled=true still refused by assertConfigSource" \
  "inline settings values (relay.enabled)" \
  --set agents.imageRegistry= --set auth.proxy.iap.audience= \
  --set config.existingSecret=operator-pg-settings \
  --set relay.enabled=true

reject "conduit.relayMode=external without internalTls existingSecret (auto turns TLS on)" \
  "Set conduit.internalTls.existingSecret" \
  "${PG[@]}" "${TRANSPORT[@]}" \
  --set image.digest=sha256:0000000000000000000000000000000000000000000000000000000000000000 \
  --set conduit.relayMode=external --set conduit.existingPeerSecret=rg-peer
reject "conduit.relayMode=external without peerSecret or existingPeerSecret" \
  "requires a shared relay-peer secret" \
  "${EXT_TLS[@]}" --set conduit.relayMode=external
reject "conduit.peerSecret and conduit.existingPeerSecret both set" \
  "conduit.peerSecret and conduit.existingPeerSecret are both set" \
  "${EXT_TLS[@]}" --set conduit.relayMode=external \
  --set conduit.existingPeerSecret=rg-peer \
  --set-string conduit.peerSecret=peer-secret-valid-0123456789abcdef012345
reject "conduit.existingPeerSecretKey without existingPeerSecret" \
  "conduit.existingPeerSecretKey is set but conduit.existingPeerSecret is not" \
  --set-string conduit.existingPeerSecretKey=CUSTOM_KEY
reject "conduit.peerSecret shorter than 32 octets" "shorter than 32 octets" \
  "${EXT_TLS[@]}" --set conduit.relayMode=external --set-string conduit.peerSecret=too-short-secret
reject "conduit.peerSecret fewer than 16 distinct characters" "fewer than 16 distinct" \
  "${EXT_TLS[@]}" --set conduit.relayMode=external --set-string conduit.peerSecret=aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa
reject "conduit.peerSecret equal to auth.sessionSecret" "must differ from auth.sessionSecret" \
  "${EXT_TLS[@]}" --set conduit.relayMode=external \
  --set-string auth.sessionSecret=shared-collision-secret-0123456789abcdef \
  --set-string conduit.peerSecret=shared-collision-secret-0123456789abcdef
reject "conduit.relayMode=external with internalTls explicitly false" \
  "requires server.hub.conduit.internal_listen" \
  "${PG[@]}" "${TRANSPORT[@]}" \
  --set conduit.relayMode=external --set conduit.internalTls.enabled=false \
  --set conduit.existingPeerSecret=rg-peer --set relay.enabled=false
reject "conduit.relayMode=external with conduit.peerAuth=oidc under proxy ingress" \
  "ingress_requires_hmac" \
  "${EXT_TLS[@]}" --set conduit.relayMode=external --set conduit.peerAuth=oidc \
  --set conduit.existingPeerSecret=rg-peer
reject "hub.extraEnv setting SCION_SERVER_HUB_CONDUIT_PEERSECRET" \
  "hub.extraEnv may not set SCION_SERVER_HUB_CONDUIT_PEERSECRET" \
  --set 'hub.extraEnv[0].name=SCION_SERVER_HUB_CONDUIT_PEERSECRET' \
  --set 'hub.extraEnv[0].valueFrom.secretKeyRef.name=s' \
  --set 'hub.extraEnv[0].valueFrom.secretKeyRef.key=k'

EXT_BASE=("${EXT_TLS[@]}" --set conduit.relayMode=external --set conduit.peerAuth=hmac --set conduit.existingPeerSecret=rg-peer)
reject "relay.args setting --enable-hub" "relay.args may not set --enable-hub" \
  "${EXT_BASE[@]}" --set 'relay.args[0]=--enable-hub'
reject "relay.args setting --session-secret" "relay.args may not set --session-secret" \
  "${EXT_BASE[@]}" --set 'relay.args[0]=--session-secret=foo'
reject "relay.extraEnv setting SCION_SERVER_SESSION_SECRET" \
  "relay.extraEnv may not set SCION_SERVER_SESSION_SECRET" \
  "${EXT_BASE[@]}" \
  --set 'relay.extraEnv[0].name=SCION_SERVER_SESSION_SECRET' \
  --set 'relay.extraEnv[0].valueFrom.secretKeyRef.name=s' \
  --set 'relay.extraEnv[0].valueFrom.secretKeyRef.key=k'
reject "relay.extraEnv setting canonical SCION_SERVER_OIDCLOGIN_ENABLED" \
  "relay.extraEnv may not set SCION_SERVER_OIDCLOGIN_ENABLED" \
  "${EXT_BASE[@]}" \
  --set 'relay.extraEnv[0].name=SCION_SERVER_OIDCLOGIN_ENABLED' \
  --set 'relay.extraEnv[0].value=true'
reject "relay.extraEnv setting mixed-case SCION_SERVER_database_driver" \
  "relay.extraEnv may not set SCION_SERVER_database_driver" \
  "${EXT_BASE[@]}" \
  --set 'relay.extraEnv[0].name=SCION_SERVER_database_driver' \
  --set 'relay.extraEnv[0].value=sqlite'
reject "relay.pdb with both minAvailable and maxUnavailable" "never both" \
  "${EXT_BASE[@]}" --set relay.pdb.enabled=true --set relay.pdb.minAvailable=1 --set relay.pdb.maxUnavailable=1
reject "relay.port colliding with conduit.internalTls.port" \
  "claimed by both relay.port and conduit.internalTls.port" \
  "${EXT_BASE[@]}" --set relay.port=9443

executed=$((executed + 1))
_relay_health_path="/health""z"
_ha_ext="$("$HELM" template t "$CHART" -f "$CHART/ci/values-terraform-hub-gke.yaml" \
  --set replicaCount=2 --set hub.pdb.enabled=true \
  --set conduit.relayMode=external --set conduit.peerAuth=hmac \
  --set conduit.existingPeerSecret=scion-conduit-peer \
  --set conduit.internalTls.existingSecret=scion-conduit-tls \
  --set conduit.internalTls.allowUnverifiedImage=true \
  --set relay.pdb.enabled=true \
  --set-string relay.serviceAccount.gcpServiceAccount=tfha-gke-h3-relay@my-project.iam.gserviceaccount.com 2>&1)"
_ha_relay_dep="$("$HELM" template t "$CHART" -f "$CHART/ci/values-terraform-hub-gke.yaml" \
  --set conduit.relayMode=external --set conduit.peerAuth=hmac \
  --set conduit.existingPeerSecret=scion-conduit-peer \
  --set conduit.internalTls.existingSecret=scion-conduit-tls \
  --set conduit.internalTls.allowUnverifiedImage=true \
  -s templates/relay-deployment.yaml 2>&1)"
_ha_relay_sec="$("$HELM" template t "$CHART" -f "$CHART/ci/values-terraform-hub-gke.yaml" \
  --set conduit.relayMode=external --set conduit.peerAuth=hmac \
  --set conduit.existingPeerSecret=scion-conduit-peer \
  --set conduit.internalTls.existingSecret=scion-conduit-tls \
  --set conduit.internalTls.allowUnverifiedImage=true \
  -s templates/relay-secret-settings.yaml 2>&1)"
_ha_fail=""
for _w in \
  '  name: t-scion-hub-relay' \
  '      targetPort: relay-tls' \
  '          relay_mode: external' \
  '          peer_auth: hmac' \
  '            - name: SCION_SERVER_HUB_CONDUIT_PEERSECRET' \
  '            - "--role"' \
  '            - "relay"' \
  '        - name: cloud-sql-proxy' \
  '        hub_internal_url: https://t-scion-hub-relay.default.svc:9443' \
  '        public_url: https://tfha-gke-h3.example.com' \
  '      trusted_proxies: []' \
  '    iam.gke.io/gcp-service-account: "tfha-gke-h3-relay@my-project.iam.gserviceaccount.com"'; do
  printf '%s\n' "$_ha_ext" | grep -qxF -- "$_w" || _ha_fail="${_ha_fail} [missing: ${_w# *}]"
done
_r_hp="$(printf '%s\n' "$_ha_relay_dep" | _httpget_paths | grep -cxF "$_relay_health_path" || true)"
_r_rp="$(printf '%s\n' "$_ha_relay_dep" | _httpget_paths | grep -cxF '/readyz' || true)"
[ "$_r_hp" -eq 2 ] || _ha_fail="${_ha_fail} [relay healthz probes=${_r_hp}, want 2]"
[ "$_r_rp" -eq 0 ] || _ha_fail="${_ha_fail} [relay readyz probes=${_r_rp}, want 0]"
printf '%s\n' "$_ha_relay_dep" | grep -q 'SESSION_SECRET' && _ha_fail="${_ha_fail} [SESSION_SECRET in relay Deployment]"
printf '%s\n' "$_ha_relay_sec" | grep -qE '^      (oauth|storage|secrets|broker):' && _ha_fail="${_ha_fail} [hub-only section in relay settings]"
[ "$(printf '%s\n' "$_ha_ext" | grep -cx 'kind: PodDisruptionBudget')" -eq 2 ] || _ha_fail="${_ha_fail} [expected 2 PDBs]"
if [ -z "$_ha_fail" ]; then
  echo "ok    external relay HA renders internal Service, --role relay Deployment with Cloud SQL sidecar and healthz probes, isolated relay settings and 2 PDBs"
else
  echo "FAIL  external relay HA shape:${_ha_fail}"; failed=$((failed + 1))
fi

executed=$((executed + 1))
_r_init_fail=""
_r_init_blk="$(printf '%s\n' "$_ha_relay_dep" | awk '/^      initContainers:$/{in_init=1;next} /^      containers:$/{in_init=0;f=0} in_init && /^        - name: init-scion-home$/{f=1} in_init && /^        - name: / && !/^        - name: init-scion-home$/{f=0} f')"
_r_main_blk="$(printf '%s\n' "$_ha_relay_dep" | awk '/^      containers:$/{f=1;next} /^      volumes:$/{f=0} f')"
for _w in \
  '        - name: init-scion-home' \
  '            - mkdir -p /scion-home/state && chmod 0700 /scion-home/state && chmod g-s /scion-home/state' \
  '            runAsNonRoot: true' \
  '            allowPrivilegeEscalation: false' \
  '            readOnlyRootFilesystem: true' \
  '                - ALL' \
  '              mountPath: /scion-home'; do
  printf '%s\n' "$_r_init_blk" | grep -qxF -- "$_w" || _r_init_fail="${_r_init_fail} [init missing: ${_w# *}]"
done
printf '%s\n' "$_r_init_blk" | grep -qE 'relay-settings|relay-tls|conduit-peer' && _r_init_fail="${_r_init_fail} [init references secrets]"
printf '%s\n' "$_r_main_blk" | grep -A2 -F 'mountPath: "/home/scion/.scion"' | grep -qF 'subPath: state' || _r_init_fail="${_r_init_fail} [relay missing subPath: state]"
printf '%s\n' "$_ha_relay_dep" | grep -qF 'fsGroup' && _r_init_fail="${_r_init_fail} [relay sets fsGroup]"
if [ -z "$_r_init_fail" ]; then
  echo "ok    relay-deployment prepares non-root /scion-home/state via init-scion-home and mounts subPath: state without fsGroup"
else
  echo "FAIL  relay-deployment scion-home ownership:${_r_init_fail}"; failed=$((failed + 1))
fi

executed=$((executed + 1))
_ha_relay_custom_home="$("$HELM" template t "$CHART" -f "$CHART/ci/values-terraform-hub-gke.yaml" \
  --set hub.home=/srv/hub \
  --set conduit.relayMode=external --set conduit.peerAuth=hmac \
  --set conduit.existingPeerSecret=scion-conduit-peer \
  --set conduit.internalTls.existingSecret=scion-conduit-tls \
  --set conduit.internalTls.allowUnverifiedImage=true \
  -s templates/relay-deployment.yaml 2>&1)"
if printf '%s\n' "$_ha_relay_custom_home" | grep -A2 -F 'mountPath: "/srv/hub/.scion"' | grep -qF 'subPath: state' \
   && printf '%s\n' "$_ha_relay_custom_home" | grep -qF 'mountPath: "/srv/hub/.scion/settings.yaml"'; then
  echo "ok    relay-deployment derives custom hub.home mount path with subPath: state"
else
  echo "FAIL  relay-deployment did not derive custom hub.home=/srv/hub with subPath: state"; failed=$((failed + 1))
fi
unset _ha_ext _ha_relay_dep _ha_relay_sec _ha_fail _w _r_hp _r_rp _relay_health_path _r_init_fail _r_init_blk _r_main_blk _ha_relay_custom_home

executed=$((executed + 1))
_ps_a="$(render "${EXT_TLS[@]}" --set conduit.relayMode=external --set-string conduit.peerSecret=peer-secret-alpha-0123456789abcdef0123)"
_ps_b="$(render "${EXT_TLS[@]}" --set conduit.relayMode=external --set-string conduit.peerSecret=peer-secret-bravo-fedcba98765432109876)"
_ps_c="$(render "${EXT_TLS[@]}" --set conduit.relayMode=external --set-string conduit.peerSecret=peer-secret-bravo-fedcba98765432109876 --set relay.port=8090)"
_hub_ck_a="$(printf '%s\n' "$_ps_a" | awk '/checksum\/settings:/{print $2}')"
_hub_ck_b="$(printf '%s\n' "$_ps_b" | awk '/checksum\/settings:/{print $2}')"
_rel_ck_a="$(printf '%s\n' "$_ps_a" | awk '/checksum\/relay-settings:/{print $2}')"
_rel_ck_b="$(printf '%s\n' "$_ps_b" | awk '/checksum\/relay-settings:/{print $2}')"
_rel_ck_c="$(printf '%s\n' "$_ps_c" | awk '/checksum\/relay-settings:/{print $2}')"
if [ -n "$_hub_ck_a" ] && [ -n "$_rel_ck_a" ] \
  && [ "$_hub_ck_a" = "$_hub_ck_b" ] \
  && [ "$_rel_ck_a" = "$_rel_ck_b" ] \
  && [ "$_rel_ck_b" != "$_rel_ck_c" ] \
  && [ "$(printf '%s\n' "$_ps_a" | grep -cxF '          peer_auth: hmac')" -eq 2 ]; then
  echo "ok    conduit.peerSecret is redacted from both checksums and conduit.peerAuth=auto resolves to hmac in external mode"
else
  echo "FAIL  conduit.peerSecret checksum redaction (hub: $_hub_ck_a vs $_hub_ck_b; relay: $_rel_ck_a vs $_rel_ck_b vs $_rel_ck_c)"
  failed=$((failed + 1))
fi
unset _ps_a _ps_b _ps_c _hub_ck_a _hub_ck_b _rel_ck_a _rel_ck_b _rel_ck_c EXT_TLS EXT_TLS_SQLITE EXT_BASE

echo "== hub.trustedProxies =="
executed=$((executed + 1))
_tp_def="$(render --show-only templates/secret-settings.yaml)"
if ! printf '%s\n' "$_tp_def" | grep -q 'trusted_proxies'; then
  echo "ok    default renders no trusted_proxies in Hub settings Secret"
else
  echo "FAIL  default rendered trusted_proxies in Hub settings Secret"
  failed=$((failed + 1))
fi

executed=$((executed + 1))
_tp_set="$(render --set 'hub.trustedProxies={10.0.0.0/8,35.191.0.0/16}' --show-only templates/secret-settings.yaml)"
if printf '%s\n' "$_tp_set" | grep -qF '      trusted_proxies:' \
  && printf '%s\n' "$_tp_set" | grep -qF '      - 10.0.0.0/8' \
  && printf '%s\n' "$_tp_set" | grep -qF '      - 35.191.0.0/16'; then
  echo "ok    hub.trustedProxies renders server.trusted_proxies list in Hub settings Secret"
else
  echo "FAIL  hub.trustedProxies did not render expected server.trusted_proxies list"
  failed=$((failed + 1))
fi

reject "hub.trustedProxies credential-shaped entry" "hub.trustedProxies" \
  --set 'hub.trustedProxies={ghp_0123456789abcdef0123456789abcdef0123}'

reject "hub.trustedProxies with config.existingSecret" "inline settings values (hub.trustedProxies)" \
  --set agents.imageRegistry= --set auth.proxy.iap.audience= \
  --set config.existingSecret=my-settings \
  --set 'hub.trustedProxies={10.0.0.0/8}'

reject "hub.trustedProxies catch-all 0.0.0.0/0" "hub.trustedProxies may not contain catch-all range" \
  --set 'hub.trustedProxies={0.0.0.0/0}'

reject "hub.extraEnv SCION_SERVER_TRUSTEDPROXIES when hub.trustedProxies is set" "hub.extraEnv may not set SCION_SERVER_TRUSTEDPROXIES" \
  --set 'hub.trustedProxies={10.0.0.0/8}' \
  --set 'hub.extraEnv[0].name=SCION_SERVER_TRUSTEDPROXIES' \
  --set 'hub.extraEnv[0].value=10.0.0.0/8'

executed=$((executed + 1))
_tp_rel="$(render \
  "${PG[@]}" "${TRANSPORT[@]}" \
  --set conduit.internalTls.enabled=true \
  --set conduit.internalTls.existingSecret=relay-tls \
  --set conduit.internalTls.allowUnverifiedImage=true \
  --set image.digest=sha256:0000000000000000000000000000000000000000000000000000000000000000 \
  --set conduit.existingPeerSecret=peer-secret \
  --set conduit.relayMode=external \
  --set relay.enabled=true \
  --set relay.publicUrl=https://relay.example.com \
  --set 'hub.trustedProxies={35.191.0.0/16}' \
  --set 'relay.trustedProxies={10.20.0.0/16}' \
  --show-only templates/relay-secret-settings.yaml)"
if printf '%s\n' "$_tp_rel" | grep -qF '10.20.0.0/16' \
  && ! printf '%s\n' "$_tp_rel" | grep -qF '35.191.0.0/16'; then
  echo "ok    relay Secret is unaffected by hub.trustedProxies"
else
  echo "FAIL  relay Secret was affected by hub.trustedProxies"
  failed=$((failed + 1))
fi
unset _tp_def _tp_set _tp_rel

executed=$((executed + 1))
_ha_rel="$(render \
  "${PG[@]}" "${TRANSPORT[@]}" \
  --set hub.ha=true \
  --set conduit.internalTls.enabled=true \
  --set conduit.internalTls.existingSecret=relay-tls \
  --set conduit.internalTls.allowUnverifiedImage=true \
  --set image.digest=sha256:0000000000000000000000000000000000000000000000000000000000000000 \
  --set conduit.existingPeerSecret=peer-secret \
  --set conduit.relayMode=external \
  --set relay.enabled=true \
  --set relay.publicUrl=https://relay.example.com \
  --show-only templates/relay-secret-settings.yaml)"
if printf '%s\n' "$_ha_rel" | grep -qE '^[[:space:]]+ha:[[:space:]]+true$'; then
  echo "ok    relay Secret propagates server.hub.ha: true under HA"
else
  echo "FAIL  relay Secret did not propagate server.hub.ha: true under HA"
  failed=$((failed + 1))
fi

executed=$((executed + 1))
_noha_rel="$(render \
  "${PG[@]}" "${TRANSPORT[@]}" \
  --set hub.ha=false \
  --set conduit.internalTls.enabled=true \
  --set conduit.internalTls.existingSecret=relay-tls \
  --set conduit.internalTls.allowUnverifiedImage=true \
  --set image.digest=sha256:0000000000000000000000000000000000000000000000000000000000000000 \
  --set conduit.existingPeerSecret=peer-secret \
  --set conduit.relayMode=external \
  --set relay.enabled=true \
  --set relay.publicUrl=https://relay.example.com \
  --show-only templates/relay-secret-settings.yaml)"
if ! printf '%s\n' "$_noha_rel" | grep -qE '^[[:space:]]+ha:[[:space:]]'; then
  echo "ok    relay Secret omits server.hub.ha outside HA"
else
  echo "FAIL  relay Secret emitted server.hub.ha outside HA"
  failed=$((failed + 1))
fi
unset _ha_rel _noha_rel

echo "== hub.publicIngress =="
executed=$((executed + 1))
_pi_def="$(render --show-only templates/secret-settings.yaml)"
if ! printf '%s\n' "$_pi_def" | grep -q 'public_ingress'; then
  echo "ok    default renders no public_ingress in Hub settings Secret"
else
  echo "FAIL  default rendered public_ingress in Hub settings Secret"
  failed=$((failed + 1))
fi

executed=$((executed + 1))
_pi_set="$(render \
  --set-string 'hub.publicIngress.url=https://public.example.com' \
  --set 'hub.publicIngress.disabledCategories={oidc}' \
  --show-only templates/secret-settings.yaml)"
if printf '%s\n' "$_pi_set" | grep -qF '        public_ingress:' \
  && printf '%s\n' "$_pi_set" | grep -qF '          url: https://public.example.com' \
  && printf '%s\n' "$_pi_set" | grep -qF '          disabled_categories:' \
  && printf '%s\n' "$_pi_set" | grep -qF '          - oidc'; then
  echo "ok    hub.publicIngress renders server.hub.public_ingress.url and disabled_categories"
else
  echo "FAIL  hub.publicIngress did not render expected server.hub.public_ingress keys"
  failed=$((failed + 1))
fi

executed=$((executed + 1))
_pi_svc="$(render \
  --set-string 'hub.publicIngress.url=https://public.example.com' \
  --show-only templates/service.yaml)"
_pi_dep="$(render \
  --set-string 'hub.publicIngress.url=https://public.example.com' \
  --show-only templates/deployment.yaml)"
if [ "$(printf '%s\n' "$_pi_svc" | grep -c 'targetPort:')" -eq 1 ] \
  && [ "$(printf '%s\n' "$_pi_dep" | grep -c 'containerPort:')" -eq 1 ] \
  && printf '%s\n' "$_pi_dep" | grep -qF 'containerPort: 8080'; then
  echo "ok    hub.publicIngress keeps single :8080 container and Service port"
else
  echo "FAIL  hub.publicIngress altered container or Service ports"
  failed=$((failed + 1))
fi

reject "hub.publicIngress.url matching hub.baseUrl host" "must use a distinct host from hub.baseUrl" \
  --set-string 'hub.publicIngress.url=https://ci-minimal.example.invalid'

reject "http:// hub.baseUrl with matching hub.publicIngress.url host rejected" "hub.baseUrl must start with https://" \
  --skip-schema-validation \
  --set-string 'hub.baseUrl=http://public.example.com' \
  --set-string 'hub.publicIngress.url=https://public.example.com'

reject "hub.publicIngress.url matching path-bearing hub.baseUrl host case-insensitively" "must use a distinct host from hub.baseUrl" \
  --set-string 'hub.baseUrl=https://ci-minimal.example.invalid/app' \
  --set-string 'hub.publicIngress.url=https://CI-MINIMAL.EXAMPLE.INVALID'

reject "hub.publicIngress.url with path rejected by schema" "Does not match pattern" \
  --set-string 'hub.publicIngress.url=https://public.example.com/webhooks'

reject "hub.publicIngress.disabledCategories unknown category rejected by schema" "must be one of the following" \
  --set 'hub.publicIngress.disabledCategories={invalid}'

reject "hub.publicIngress.deniedMode rejected by schema" "Additional property deniedMode is not allowed" \
  --set-string 'hub.publicIngress.deniedMode=static'

reject "hub.publicIngress.url with config.existingSecret" "inline settings values (hub.publicIngress.url)" \
  --set agents.imageRegistry= --set auth.proxy.iap.audience= \
  --set config.existingSecret=my-settings \
  --set-string 'hub.publicIngress.url=https://public.example.com'

reject "hub.publicIngress.disabledCategories with config.existingSecret" "inline settings values (hub.publicIngress.disabledCategories)" \
  --set agents.imageRegistry= --set auth.proxy.iap.audience= \
  --set config.existingSecret=my-settings \
  --set 'hub.publicIngress.disabledCategories={oidc}'

unset _pi_def _pi_set _pi_svc _pi_dep

echo "== conduit Secret Manager CSI mode =="
CSI_TLS_ON=(
  --set conduit.internalTls.enabled=true
  --set conduit.internalTls.allowUnverifiedImage=true
  --set image.digest=sha256:0000000000000000000000000000000000000000000000000000000000000000
  --set conduit.internalTls.csi.enabled=true
  --set-string conduit.internalTls.csi.certSecret=projects/p/secrets/hub-tls/versions/latest
  --set-string conduit.internalTls.csi.caSecret=projects/p/secrets/ca/versions/latest
)
CSI_PEER_ON=(
  --set conduit.peerSecretCsi.enabled=true
  --set-string conduit.peerSecretCsi.secret=projects/p/secrets/peer/versions/latest
  --set-string conduit.peerSecretCsi.secretName=hub-conduit-peer
)
accept "internalTls CSI mode allows omitting existingSecret" "${CSI_TLS_ON[@]}"
accept "external relay with TLS CSI and peerSecretCsi allows omitting existingPeerSecret" \
  "${PG[@]}" "${TRANSPORT[@]}" \
  --set conduit.relayMode=external --set relay.enabled=false "${CSI_TLS_ON[@]}" "${CSI_PEER_ON[@]}"
reject "internalTls CSI mutually exclusive with existingSecret" "mutually exclusive" \
  "${CSI_TLS_ON[@]}" --set conduit.internalTls.existingSecret=rg-relay-cert
reject "internalTls CSI requires certSecret" "conduit.internalTls.csi.certSecret" \
  --set conduit.internalTls.enabled=true \
  --set conduit.internalTls.allowUnverifiedImage=true \
  --set image.digest=sha256:0000000000000000000000000000000000000000000000000000000000000000 \
  --set conduit.internalTls.csi.enabled=true \
  --set-string conduit.internalTls.csi.caSecret=projects/p/secrets/ca/versions/latest
reject "internalTls CSI requires caSecret" "conduit.internalTls.csi.caSecret" \
  --set conduit.internalTls.enabled=true \
  --set conduit.internalTls.allowUnverifiedImage=true \
  --set image.digest=sha256:0000000000000000000000000000000000000000000000000000000000000000 \
  --set conduit.internalTls.csi.enabled=true \
  --set-string conduit.internalTls.csi.certSecret=projects/p/secrets/hub-tls/versions/latest
reject "peerSecretCsi mutually exclusive with existingPeerSecret" "mutually exclusive" \
  "${CSI_PEER_ON[@]}" --set conduit.existingPeerSecret=other-peer
reject "peerSecretCsi requires secret" "conduit.peerSecretCsi.secret" \
  --set conduit.peerSecretCsi.enabled=true
reject "internalTls CSI unknown key rejected by schema" "Additional property unknownKey is not allowed" \
  --set conduit.internalTls.csi.unknownKey=true
reject "peerSecretCsi unknown key rejected by schema" "Additional property unknownKey is not allowed" \
  --set conduit.peerSecretCsi.unknownKey=true

executed=$((executed + 1))
_csi_out="$(render "${PG[@]}" "${TRANSPORT[@]}" --set conduit.relayMode=external --set relay.enabled=false "${CSI_TLS_ON[@]}" "${CSI_PEER_ON[@]}")"
_csi_fail=""
for _want in \
  'apiVersion: secrets-store.csi.x-k8s.io/v1' \
  'kind: SecretProviderClass' \
  '  provider: gcp' \
  '      - resourceName: "projects/p/secrets/hub-tls/versions/latest"' \
  '        path: "tls.crt"' \
  '        path: "tls.key"' \
  '      - resourceName: "projects/p/secrets/ca/versions/latest"' \
  '        path: "ca.crt"' \
  '      - resourceName: "projects/p/secrets/peer/versions/latest"' \
  '        path: "peer-secret"' \
  '    - secretName: hub-conduit-peer' \
  '            driver: secrets-store.csi.k8s.io' \
  '          internal_tls_ca_file: /etc/scion/relay-tls/ca.crt'; do
  printf '%s\n' "$_csi_out" | grep -qxF -- "$_want" || _csi_fail="${_csi_fail} [missing: ${_want# *}]"
done
if [ -z "$_csi_fail" ]; then
  echo "ok    SecretProviderClass renders GCP CSI TLS mount and peer secretObjects"
else
  echo "FAIL  SecretProviderClass shape:${_csi_fail}"
  failed=$((failed + 1))
fi
unset _csi_out _csi_fail _want CSI_TLS_ON CSI_PEER_ON

echo "== S3-compatible object storage =="
S3=(--set storage.provider=s3 --set storage.bucket=b)
PG_S3=(--set database.driver=postgres "${S3[@]}" "${CLOUDSQL_SET[@]}")
reject "s3 storage without bucket" "storage.bucket is required when storage.provider is s3" \
  --set storage.provider=s3 --set auth.mode=oauth "${OAUTH_WEB[@]}"
reject "r3-s3: s3 storage with proxy auth, no transport" "storage.provider is s3 and auth.mode is proxy" \
  "${S3[@]}"
accept "r3-s3 + transport" "${S3[@]}" "${TRANSPORT[@]}"
accept "postgres + s3 under oauth, no IAP or transport values" \
  "${PG_S3[@]}" --set auth.mode=oauth "${OAUTH_WEB[@]}"

executed=$((executed + 1))
_s3_out=$(helm template s3-check "$CHART" "${BASE[@]}" \
  --set auth.mode=oauth "${OAUTH_WEB[@]}" \
  --set storage.provider=s3 \
  --set storage.bucket=scion-s3-bkt \
  --set storage.region=us-west-2 \
  --set storage.endpoint=https://minio.internal:9000 \
  --set storage.forcePathStyle=true \
  --set storage.s3.existingSecret=my-s3-secret 2>&1) || _s3_out=""
_s3_fail=""
for _want in \
  '        provider: s3' \
  '        bucket: scion-s3-bkt' \
  '        region: us-west-2' \
  '        endpoint: https://minio.internal:9000' \
  '        force_path_style: true' \
  '            - name: AWS_ACCESS_KEY_ID' \
  '                  name: my-s3-secret' \
  '                  key: AWS_ACCESS_KEY_ID' \
  '            - name: AWS_SECRET_ACCESS_KEY' \
  '                  key: AWS_SECRET_ACCESS_KEY'; do
  printf '%s\n' "$_s3_out" | grep -qxF -- "$_want" || _s3_fail="${_s3_fail} [missing: ${_want# *}]"
done
if [ -z "$_s3_fail" ]; then
  echo "ok    S3 storage renders settings.yaml fields and secretKeyRef env vars"
else
  echo "FAIL  S3 storage render shape:${_s3_fail}"
  failed=$((failed + 1))
fi
unset _s3_out _s3_fail _want S3 PG_S3

echo "== runtime.sharedDirStorageClass and default_scratchpad =="
reject "sharedDirStorageClass with config.existingSecret" "inline settings values (runtime.sharedDirStorageClass)" \
  --set agents.imageRegistry= --set auth.proxy.iap.audience= \
  --set config.existingSecret=operator-owned --set-string runtime.sharedDirStorageClass=standard-rwx
reject "sharedDirStorageClass false with config.existingSecret, schema skipped" "inline settings values (runtime.sharedDirStorageClass)" \
  --skip-schema-validation --set agents.imageRegistry= --set auth.proxy.iap.audience= \
  --set config.existingSecret=operator-owned --set runtime.sharedDirStorageClass=false
reject "sharedDirStorageClass invalid name, schema layer" "runtime.sharedDirStorageClass" \
  --set-string runtime.sharedDirStorageClass=Bad_Name
reject "sharedDirStorageClass invalid name, template layer" "not a valid Kubernetes StorageClass name" \
  --skip-schema-validation --set-string runtime.sharedDirStorageClass=Bad_Name
reject "sharedDirStorageClass non-string, template layer" 'runtime.sharedDirStorageClass is "123"; it must be a string' \
  --skip-schema-validation --set runtime.sharedDirStorageClass=123
reject "config.extra setting retired top-level runtimes alongside runtime.sharedDirStorageClass" \
  "must not carry top-level runtimes" \
  --set-string runtime.sharedDirStorageClass=standard-rwx \
  --set-string config.extra.runtimes.kubernetes.shared_dir_storage_class=other-rwx

executed=$((executed + 1))
_sd_def="$(render --show-only templates/secret-settings.yaml)"
if ! printf '%s\n' "$_sd_def" | grep -qE '^kind: Secret$'; then
  echo "FAIL  default_scratchpad default shape: default render produced no settings Secret"
  failed=$((failed + 1))
elif printf '%s\n' "$_sd_def" | grep -A1 -E '^    project_defaults:$' | grep -qE '^      default_scratchpad: false$' \
  && ! printf '%s\n' "$_sd_def" | grep -qF 'shared_dir_storage_class:'; then
  echo "ok    default K8s render without NFS or sharedDirStorageClass sets project_defaults.default_scratchpad: false"
else
  echo "FAIL  default K8s render without NFS or sharedDirStorageClass did not set default_scratchpad: false"
  failed=$((failed + 1))
fi

executed=$((executed + 1))
_sd_sc="$(render --set-string runtime.sharedDirStorageClass=standard-rwx --show-only templates/secret-settings.yaml)"
if ! printf '%s\n' "$_sd_sc" | grep -qE '^kind: Secret$'; then
  echo "FAIL  runtime.sharedDirStorageClass shape: render produced no settings Secret"
  failed=$((failed + 1))
elif printf '%s\n' "$_sd_sc" | grep -A5 -E '^          runtime_target:$' | grep -qE '^            shared_dir_storage_class: standard-rwx$' \
  && ! printf '%s\n' "$_sd_sc" | grep -qF 'default_scratchpad:'; then
  echo "ok    runtime.sharedDirStorageClass renders server.broker.instances[0].runtime_target.shared_dir_storage_class and omits default_scratchpad: false"
else
  echo "FAIL  runtime.sharedDirStorageClass did not render shared_dir_storage_class or still emitted default_scratchpad"
  failed=$((failed + 1))
fi

echo "== runtime.gcpServiceAccount =="
reject "runtime.gcpServiceAccount with config.existingSecret" "inline settings values (runtime.gcpServiceAccount)" \
  --set agents.imageRegistry= --set auth.proxy.iap.audience= \
  --set config.existingSecret=operator-owned --set-string runtime.gcpServiceAccount=tfha-gke-h3-agent@example-project.iam.gserviceaccount.com
reject "runtime.gcpServiceAccount compute default, schema layer" "runtime.gcpServiceAccount" \
  --set-string runtime.gcpServiceAccount=123456789012-compute@developer.gserviceaccount.com
reject "runtime.gcpServiceAccount compute default, template layer" "project default service account" \
  --skip-schema-validation --set-string runtime.gcpServiceAccount=123456789012-compute@developer.gserviceaccount.com
reject "runtime.gcpServiceAccount appspot default, template layer" "project default service account" \
  --skip-schema-validation --set-string runtime.gcpServiceAccount=example-project@appspot.gserviceaccount.com
reject "runtime.gcpServiceAccount malformed, template layer" "user-managed custom IAM service account" \
  --skip-schema-validation --set-string runtime.gcpServiceAccount=dev@example.com
reject "runtime.gcpServiceAccount non-string, template layer" 'runtime.gcpServiceAccount is "123"; it must be a string' \
  --skip-schema-validation --set runtime.gcpServiceAccount=123
reject "runtime.gcpServiceAccount equal to Hub serviceAccount.gcpServiceAccount" "must not match serviceAccount.gcpServiceAccount" \
  --set-string serviceAccount.gcpServiceAccount=tfha-gke-h3-hub@example-project.iam.gserviceaccount.com \
  --set-string runtime.gcpServiceAccount=tfha-gke-h3-hub@example-project.iam.gserviceaccount.com

executed=$((executed + 1))
_rt_gsa="$(render --set-string serviceAccount.gcpServiceAccount=tfha-gke-h3-hub@example-project.iam.gserviceaccount.com \
  --set-string runtime.gcpServiceAccount=tfha-gke-h3-agent@example-project.iam.gserviceaccount.com \
  --show-only templates/secret-settings.yaml)"
if ! printf '%s\n' "$_rt_gsa" | grep -qE '^kind: Secret$'; then
  echo "FAIL  runtime.gcpServiceAccount shape: render produced no settings Secret"
  failed=$((failed + 1))
elif printf '%s\n' "$_rt_gsa" | grep -A6 -E '^          runtime_target:$' | grep -qE '^            gcp_service_account: tfha-gke-h3-agent@example-project\.iam\.gserviceaccount\.com$'; then
  echo "ok    runtime.gcpServiceAccount renders server.broker.instances[0].runtime_target.gcp_service_account"
else
  echo "FAIL  runtime.gcpServiceAccount did not render server.broker.instances[0].runtime_target.gcp_service_account"
  failed=$((failed + 1))
fi

executed=$((executed + 1))
_sd_nfs="$(render --set workspaceStorage.nfs.enabled=true --set-string workspaceStorage.nfs.server=10.0.0.1 \
  --set-string workspaceStorage.nfs.export=/vol --set-string workspaceStorage.nfs.shareId=s1 \
  --show-only templates/secret-settings.yaml)"
if ! printf '%s\n' "$_sd_nfs" | grep -qE '^kind: Secret$'; then
  echo "FAIL  NFS default_scratchpad shape: render produced no settings Secret"
  failed=$((failed + 1))
elif printf '%s\n' "$_sd_nfs" | grep -qE '^        backend: nfs$' \
  && ! printf '%s\n' "$_sd_nfs" | grep -qF 'default_scratchpad:'; then
  echo "ok    workspaceStorage.nfs.enabled omits project_defaults.default_scratchpad: false"
else
  echo "FAIL  workspaceStorage.nfs.enabled unexpectedly emitted default_scratchpad or dropped nfs backend"
  failed=$((failed + 1))
fi

executed=$((executed + 1))
_sd_extra_ps="$(render --set-string config.extra.server.project_storage.backend=nfs --show-only templates/secret-settings.yaml)"
_sd_extra_sds="$(render --set-string config.extra.server.shared_dir_storage.backend=nfs --show-only templates/secret-settings.yaml)"
if ! printf '%s\n' "$_sd_extra_ps" | grep -qE '^kind: Secret$' || ! printf '%s\n' "$_sd_extra_sds" | grep -qE '^kind: Secret$'; then
  echo "FAIL  config.extra shared storage shape: a render produced no settings Secret"
  failed=$((failed + 1))
elif printf '%s\n' "$_sd_extra_ps" | grep -qE '^        backend: nfs$' \
  && ! printf '%s\n' "$_sd_extra_ps" | grep -qF 'default_scratchpad:' \
  && printf '%s\n' "$_sd_extra_sds" | grep -qE '^        backend: nfs$' \
  && ! printf '%s\n' "$_sd_extra_sds" | grep -qF 'default_scratchpad:'; then
  echo "ok    config.extra shared storage (project_storage or shared_dir_storage) omits default_scratchpad: false"
else
  echo "FAIL  config.extra shared storage still emitted default_scratchpad or dropped backend"
  failed=$((failed + 1))
fi

executed=$((executed + 1))
_sd_override="$(render --set config.extra.project_defaults.default_scratchpad=true --show-only templates/secret-settings.yaml)"
if ! printf '%s\n' "$_sd_override" | grep -qE '^kind: Secret$'; then
  echo "FAIL  config.extra.project_defaults.default_scratchpad=true shape: render produced no settings Secret"
  failed=$((failed + 1))
elif printf '%s\n' "$_sd_override" | grep -A1 -E '^    project_defaults:$' | grep -qE '^      default_scratchpad: true$'; then
  echo "ok    config.extra.project_defaults.default_scratchpad=true overrides cleanly without collision"
else
  echo "FAIL  config.extra.project_defaults.default_scratchpad=true did not render default_scratchpad: true"
  failed=$((failed + 1))
fi

executed=$((executed + 1))
_sd_empty_pd="$(render --set-json 'config.extra={"project_defaults":{}}' --show-only templates/secret-settings.yaml)"
if printf '%s\n' "$_sd_empty_pd" | grep -qE '^kind: Secret$'; then
  echo "ok    config.extra.project_defaults={} renders without collision"
else
  echo "FAIL  config.extra.project_defaults={} failed to render: ${_sd_empty_pd}"
  failed=$((failed + 1))
fi

executed=$((executed + 1))
_sd_false_sc="$(render --set-string config.extra.server.shared_dir_storage.backend=local --show-only templates/secret-settings.yaml)"
if ! printf '%s\n' "$_sd_false_sc" | grep -qE '^kind: Secret$'; then
  echo "FAIL  config.extra local shared_dir_storage shape: render produced no settings Secret"
  failed=$((failed + 1))
elif printf '%s\n' "$_sd_false_sc" | grep -A1 -E '^    project_defaults:$' | grep -qE '^      default_scratchpad: false$'; then
  echo "ok    non-nfs config.extra shared_dir_storage does not suppress default_scratchpad: false"
else
  echo "FAIL  non-string config.extra shared_dir_storage_class suppressed default_scratchpad: false"
  failed=$((failed + 1))
fi
unset _sd_def _sd_sc _sd_nfs _sd_extra_rt _sd_extra_prof _sd_override _sd_empty_pd _sd_false_sc

echo "== RBAC serviceaccounts and secretproviderclasses parity =="
reject "rbac.create not a boolean, template layer" "rbac.create is \"false\"; it must be a boolean" \
  --skip-schema-validation --set-string rbac.create=false
reject "runtime.listAllNamespaces not a boolean, template layer" "runtime.listAllNamespaces is \"false\"; it must be a boolean" \
  --skip-schema-validation --set-string runtime.listAllNamespaces=false
reject "rbac.createServiceAccounts not a boolean, schema layer" "Invalid type. Expected: boolean" \
  --set-string rbac.createServiceAccounts=true
reject "rbac.createServiceAccounts not a boolean, template layer" "rbac.createServiceAccounts is \"true\"; it must be a boolean" \
  --skip-schema-validation --set-string rbac.createServiceAccounts=true
reject "rbac.createServiceAccounts=true with rbac.create=false, schema layer" "rbac.createServiceAccounts does not match: false" \
  --set rbac.create=false --set rbac.createServiceAccounts=true
reject "rbac.createServiceAccounts=true with rbac.create=false, template layer" "rbac.createServiceAccounts is true while rbac.create is false" \
  --skip-schema-validation --set rbac.create=false --set rbac.createServiceAccounts=true
reject "rbac.createServiceAccounts not a boolean with rbac.create=false, template layer" "rbac.createServiceAccounts is \"true\"; it must be a boolean" \
  --skip-schema-validation --set rbac.create=false --set-string rbac.createServiceAccounts=true
reject "rbac.createServiceAccounts=true with runtime.listAllNamespaces=true, schema layer" "rbac.createServiceAccounts does not match: false" \
  --set runtime.listAllNamespaces=true --set rbac.createServiceAccounts=true
reject "rbac.createServiceAccounts=true with runtime.listAllNamespaces=true, template layer" "rbac.createServiceAccounts is true while runtime.listAllNamespaces is true" \
  --skip-schema-validation --set runtime.listAllNamespaces=true --set rbac.createServiceAccounts=true

executed=$((executed + 1))
_rbac_def="$(render --show-only templates/rbac-role.yaml)"
if printf '%s\n' "$_rbac_def" | grep -qE '^kind: Role$' \
  && printf '%s\n' "$_rbac_def" | grep -B1 -A1 -F 'resources: ["pods/exec"]' | grep -qF 'apiGroups: [""]' \
  && ! printf '%s\n' "$_rbac_def" | grep -qE 'configmaps|pods/attach|pods/portforward' \
  && printf '%s\n' "$_rbac_def" | grep -B1 -A1 -F 'resources: ["serviceaccounts"]' | grep -qF 'apiGroups: [""]' \
  && printf '%s\n' "$_rbac_def" | grep -A1 -F 'resources: ["serviceaccounts"]' | grep -qF 'verbs: ["get", "list"]' \
  && printf '%s\n' "$_rbac_def" | grep -A2 -F 'apiGroups: ["secrets-store.csi.x-k8s.io"]' | grep -qF 'resources: ["secretproviderclasses"]' \
  && printf '%s\n' "$_rbac_def" | grep -A2 -F 'apiGroups: ["secrets-store.csi.x-k8s.io"]' | grep -qF 'verbs: ["get", "list", "create", "delete"]'; then
  echo "ok    default Role (runtime.gke=true) grants pods/exec, serviceaccounts get/list, and secretproviderclasses CRUD without unused configmaps/attach/portforward"
else
  echo "FAIL  default Role missing expected RBAC rules or still grants unused configmaps/attach/portforward"
  failed=$((failed + 1))
fi

executed=$((executed + 1))
_rbac_nogke="$(render --set runtime.gke=false --show-only templates/rbac-role.yaml)"
if printf '%s\n' "$_rbac_nogke" | grep -qE '^kind: Role$' \
  && printf '%s\n' "$_rbac_nogke" | grep -B1 -A1 -F 'resources: ["serviceaccounts"]' | grep -qF 'apiGroups: [""]' \
  && printf '%s\n' "$_rbac_nogke" | grep -A1 -F 'resources: ["serviceaccounts"]' | grep -qF 'verbs: ["get", "list"]' \
  && ! printf '%s\n' "$_rbac_nogke" | grep -qF 'secretproviderclasses' \
  && ! printf '%s\n' "$_rbac_nogke" | grep -qF 'secrets-store.csi.x-k8s.io'; then
  echo "ok    runtime.gke=false Role keeps serviceaccounts get/list and omits secretproviderclasses"
else
  echo "FAIL  runtime.gke=false Role did not omit secretproviderclasses or lost serviceaccounts"
  failed=$((failed + 1))
fi

executed=$((executed + 1))
_rbac_csa="$(render --set rbac.createServiceAccounts=true --show-only templates/rbac-role.yaml)"
if printf '%s\n' "$_rbac_csa" | grep -qE '^kind: Role$' \
  && printf '%s\n' "$_rbac_csa" | grep -B1 -A1 -F 'resources: ["serviceaccounts"]' | grep -qF 'apiGroups: [""]' \
  && printf '%s\n' "$_rbac_csa" | grep -A1 -F 'resources: ["serviceaccounts"]' | grep -qF 'verbs: ["get", "list", "create"]' \
  && ! printf '%s\n' "$_rbac_csa" | grep -A1 -F 'resources: ["serviceaccounts"]' | grep -qE '"update"|"patch"|"delete"'; then
  echo "ok    rbac.createServiceAccounts=true Role grants serviceaccounts get/list/create (no update/patch/delete)"
else
  echo "FAIL  rbac.createServiceAccounts=true Role did not grant expected serviceaccounts verbs"
  failed=$((failed + 1))
fi

executed=$((executed + 1))
_rbac_null="$(render --set rbac.createServiceAccounts=null --show-only templates/rbac-role.yaml)"
if printf '%s\n' "$_rbac_null" | grep -qE '^kind: Role$' \
  && printf '%s\n' "$_rbac_null" | grep -B1 -A1 -F 'resources: ["serviceaccounts"]' | grep -qF 'apiGroups: [""]' \
  && printf '%s\n' "$_rbac_null" | grep -A1 -F 'resources: ["serviceaccounts"]' | grep -qF 'verbs: ["get", "list"]'; then
  echo "ok    rbac.createServiceAccounts=null falls back to read-only serviceaccounts get/list"
else
  echo "FAIL  rbac.createServiceAccounts=null did not fall back to read-only serviceaccounts get/list"
  failed=$((failed + 1))
fi

executed=$((executed + 1))
_rbac_cr_min="$(render --set runtime.listAllNamespaces=false --show-only templates/rbac-clusterrole.yaml)"
if printf '%s\n' "$_rbac_cr_min" | grep -qE '^kind: ClusterRole$' \
  && printf '%s\n' "$_rbac_cr_min" | grep -A3 -F 'apiGroups: [""]' | grep -qF 'resources: ["namespaces"]' \
  && printf '%s\n' "$_rbac_cr_min" | grep -A3 -F 'apiGroups: [""]' | grep -qF 'resourceNames: ["kube-system"]' \
  && printf '%s\n' "$_rbac_cr_min" | grep -A3 -F 'apiGroups: [""]' | grep -qF 'verbs: ["get"]' \
  && ! printf '%s\n' "$_rbac_cr_min" | grep -qE 'pods|secrets|persistentvolumeclaims|serviceaccounts|secretproviderclasses'; then
  echo "ok    ClusterRole with runtime.listAllNamespaces=false grants only least-privilege get on namespaces/kube-system"
else
  echo "FAIL  ClusterRole with runtime.listAllNamespaces=false did not match minimal kube-system rule"
  failed=$((failed + 1))
fi

executed=$((executed + 1))
_rbac_cr="$(render --set runtime.listAllNamespaces=true --show-only templates/rbac-clusterrole.yaml)"
if printf '%s\n' "$_rbac_cr" | grep -qE '^kind: ClusterRole$' \
  && printf '%s\n' "$_rbac_cr" | grep -A3 -F 'resources: ["namespaces"]' | grep -qF 'resourceNames: ["kube-system"]' \
  && printf '%s\n' "$_rbac_cr" | grep -B1 -A1 -F 'resources: ["pods/exec"]' | grep -qF 'apiGroups: [""]' \
  && ! printf '%s\n' "$_rbac_cr" | grep -qE 'configmaps|pods/attach|pods/portforward' \
  && printf '%s\n' "$_rbac_cr" | grep -B1 -A1 -F 'resources: ["serviceaccounts"]' | grep -qF 'apiGroups: [""]' \
  && printf '%s\n' "$_rbac_cr" | grep -A1 -F 'resources: ["serviceaccounts"]' | grep -qF 'verbs: ["get", "list"]' \
  && printf '%s\n' "$_rbac_cr" | grep -A2 -F 'apiGroups: ["secrets-store.csi.x-k8s.io"]' | grep -qF 'resources: ["secretproviderclasses"]' \
  && printf '%s\n' "$_rbac_cr" | grep -A2 -F 'apiGroups: ["secrets-store.csi.x-k8s.io"]' | grep -qF 'verbs: ["get", "list", "create", "delete"]'; then
  echo "ok    ClusterRole shares scion-hub.rbacRules plus kube-system get (read-only serviceaccounts, secretproviderclasses, no unused verbs)"
else
  echo "FAIL  ClusterRole missing expected RBAC rules or still grants unused verbs"
  failed=$((failed + 1))
fi

executed=$((executed + 1))
_rbac_cr_nogke="$(render --set runtime.listAllNamespaces=true --set runtime.gke=false --show-only templates/rbac-clusterrole.yaml)"
if printf '%s\n' "$_rbac_cr_nogke" | grep -qE '^kind: ClusterRole$' \
  && printf '%s\n' "$_rbac_cr_nogke" | grep -B1 -A1 -F 'resources: ["serviceaccounts"]' | grep -qF 'apiGroups: [""]' \
  && printf '%s\n' "$_rbac_cr_nogke" | grep -A1 -F 'resources: ["serviceaccounts"]' | grep -qF 'verbs: ["get", "list"]' \
  && ! printf '%s\n' "$_rbac_cr_nogke" | grep -qF 'secretproviderclasses'; then
  echo "ok    ClusterRole with runtime.gke=false omits secretproviderclasses and keeps read-only serviceaccounts"
else
  echo "FAIL  ClusterRole with runtime.gke=false did not omit secretproviderclasses or lost serviceaccounts"
  failed=$((failed + 1))
fi
unset _rbac_def _rbac_nogke _rbac_csa _rbac_null _rbac_cr_min _rbac_cr _rbac_cr_nogke

echo "== external / in-cluster PostgreSQL (database.existingSecret) =="
EXT_PG=(
  --set database.driver=postgres
  --set database.existingSecret=rg-pg-dsn
  --set cloudsql.enabled=false
  "${GCS[@]}"
  "${TRANSPORT[@]}"
)
accept "external Postgres via database.existingSecret with cloudsql.enabled=false" "${EXT_PG[@]}"
executed=$((executed + 1))
_epg_out="$(render "${EXT_PG[@]}" --show-only templates/deployment.yaml --show-only templates/secret-settings.yaml)"
_epg_d="$(mktemp -d)"
cp -a "$CHART" "$_epg_d/c"
mv "$_epg_d/c/templates/NOTES.txt" "$_epg_d/c/templates/zz-notes-probe.txt"
_epg_notes="$("$HELM" template t "$_epg_d/c" "${BASE[@]}" "${EXT_PG[@]}" --debug --show-only templates/zz-notes-probe.txt 2>/dev/null \
  | sed -n '/^# Source: .*zz-notes-probe\.txt$/,$p')"
rm -rf "$_epg_d"
_epg_fail=""
for _want in \
  '            - name: SCION_SERVER_DATABASE_URL' \
  '                  name: "rg-pg-dsn"' \
  '                  key: "SCION_SERVER_DATABASE_URL"' \
  '        driver: postgres'; do
  printf '%s\n' "$_epg_out" | grep -qxF -- "$_want" || _epg_fail="${_epg_fail} [missing: ${_want# *}]"
done
printf '%s\n' "$_epg_out" | grep -q 'cloud-sql-proxy' && _epg_fail="${_epg_fail} [rendered cloud-sql-proxy]"
printf '%s\n' "$_epg_out" | grep -qE '^        url:' && _epg_fail="${_epg_fail} [rendered server.database.url in settings]"
printf '%s\n' "$_epg_notes" | grep -qF 'SCHEMA_VERSION IS LOAD-BEARING' || _epg_fail="${_epg_fail} [NOTES probe empty]"
printf '%s\n' "$_epg_notes" | grep -qF 'EXTERNAL POSTGRESQL' || _epg_fail="${_epg_fail} [NOTES missing EXTERNAL POSTGRESQL]"
printf '%s\n' "$_epg_notes" | grep -qF 'CLOUD SQL' && _epg_fail="${_epg_fail} [NOTES printed CLOUD SQL]"
if [ -z "$_epg_fail" ]; then
  echo "ok    external Postgres injects SCION_SERVER_DATABASE_URL secretKeyRef, omits cloud-sql-proxy and settings url, and prints EXTERNAL POSTGRESQL NOTES"
else
  echo "FAIL  external Postgres shape:${_epg_fail}"
  failed=$((failed + 1))
fi
unset _epg_out _epg_d _epg_notes _epg_fail _want

accept "external Postgres with custom database.existingSecretKey" \
  "${EXT_PG[@]}" --set database.existingSecretKey=CUSTOM_PG_DSN
executed=$((executed + 1))
_epg_key="$(render "${EXT_PG[@]}" --set database.existingSecretKey=CUSTOM_PG_DSN --show-only templates/deployment.yaml)"
if printf '%s\n' "$_epg_key" | grep -qxF -- '                  key: "CUSTOM_PG_DSN"'; then
  echo "ok    database.existingSecretKey overrides secretKeyRef key"
else
  echo "FAIL  database.existingSecretKey did not reach secretKeyRef"
  failed=$((failed + 1))
fi
unset _epg_key

accept "external Postgres + multi-replica internalTls (no Cloud SQL)" \
  "${EXT_PG[@]}" --set replicaCount=2 \
  --set conduit.internalTls.existingSecret=rg-relay-cert \
  --set conduit.internalTls.allowUnverifiedImage=true \
  --set image.digest=sha256:0000000000000000000000000000000000000000000000000000000000000000

accept "external Postgres + inline external relay inheriting database.existingSecret" \
  "${EXT_PG[@]}" --set conduit.relayMode=external --set relay.enabled=true \
  --set conduit.existingPeerSecret=rg-peer \
  --set conduit.internalTls.existingSecret=rg-relay-cert \
  --set conduit.internalTls.allowUnverifiedImage=true \
  --set image.digest=sha256:0000000000000000000000000000000000000000000000000000000000000000

accept "external Postgres + dedicated relay.database.existingSecret + database.relayRole" \
  "${EXT_PG[@]}" --set conduit.relayMode=external --set relay.enabled=true \
  --set database.relayRole=scion_relay \
  --set relay.database.existingSecret=rg-relay-pg \
  --set relay.database.existingSecretKey=RELAY_DSN \
  --set conduit.existingPeerSecret=rg-peer \
  --set conduit.internalTls.existingSecret=rg-relay-cert \
  --set conduit.internalTls.allowUnverifiedImage=true \
  --set image.digest=sha256:0000000000000000000000000000000000000000000000000000000000000000

executed=$((executed + 1))
_epg_rel="$(render "${EXT_PG[@]}" --set conduit.relayMode=external --set relay.enabled=true \
  --set database.relayRole=scion_relay \
  --set relay.database.existingSecret=rg-relay-pg \
  --set relay.database.existingSecretKey=RELAY_DSN \
  --set conduit.existingPeerSecret=rg-peer \
  --set conduit.internalTls.existingSecret=rg-relay-cert \
  --set conduit.internalTls.allowUnverifiedImage=true \
  --set image.digest=sha256:0000000000000000000000000000000000000000000000000000000000000000)"
_epg_rel_fail=""
for _want in \
  '        relay_role: scion_relay' \
  '                  name: "rg-relay-pg"' \
  '                  key: "RELAY_DSN"'; do
  printf '%s\n' "$_epg_rel" | grep -qxF -- "$_want" || _epg_rel_fail="${_epg_rel_fail} [missing: ${_want# *}]"
done
printf '%s\n' "$_epg_rel" | grep -q 'cloud-sql-proxy' && _epg_rel_fail="${_epg_rel_fail} [rendered cloud-sql-proxy]"
printf '%s\n' "$_epg_rel" | grep -qE '^        url:' && _epg_rel_fail="${_epg_rel_fail} [rendered server.database.url]"
if [ -z "$_epg_rel_fail" ]; then
  echo "ok    external Postgres inline relay sets relay_role on Hub, injects relay SCION_SERVER_DATABASE_URL, and omits cloud-sql-proxy"
else
  echo "FAIL  external Postgres inline relay shape:${_epg_rel_fail}"
  failed=$((failed + 1))
fi
unset _epg_rel _epg_rel_fail _want

accept "database.existingSecret alongside config.existingSecret" \
  --set agents.imageRegistry= --set auth.proxy.iap.audience= \
  --set config.existingSecret=operator-owned \
  --set database.existingSecret=rg-pg-dsn

reject "postgres with cloudsql.enabled=false and no existingSecret, schema layer" \
  "existingSecret" \
  --set database.driver=postgres --set database.auth=password --set database.name=scion \
  --set database.user=u --set database.password=pw --set cloudsql.enabled=false "${GCS[@]}" "${TRANSPORT[@]}"
reject "postgres with cloudsql.enabled=false and no existingSecret, template layer" \
  "which requires database.existingSecret" \
  --skip-schema-validation --set database.driver=postgres --set database.auth=password --set database.name=scion \
  --set database.user=u --set database.password=pw --set cloudsql.enabled=false "${GCS[@]}" "${TRANSPORT[@]}"

reject "database.existingSecret mutually exclusive with cloudsql.enabled=true, schema layer" \
  "cloudsql.enabled" \
  "${EXT_PG[@]}" --set cloudsql.enabled=true --set cloudsql.instanceConnectionName=my-project:us-central1:db-1
reject "database.existingSecret mutually exclusive with cloudsql.enabled=true, template layer" \
  "database.existingSecret and cloudsql.enabled are mutually exclusive" \
  --skip-schema-validation "${EXT_PG[@]}" --set cloudsql.enabled=true --set cloudsql.instanceConnectionName=my-project:us-central1:db-1

reject "database.existingSecret with sqlite driver, schema layer" \
  "database.driver" \
  --set database.driver=sqlite --set database.existingSecret=rg-pg-dsn
reject "database.existingSecret with sqlite driver, template layer" \
  "External database DSN injection applies only to PostgreSQL" \
  --skip-schema-validation --set database.driver=sqlite --set database.existingSecret=rg-pg-dsn

reject "database.existingSecretKey without database.existingSecret, schema layer" \
  "existingSecret" \
  --set database.existingSecretKey=CUSTOM_KEY
reject "database.existingSecretKey without database.existingSecret, template layer" \
  "database.existingSecretKey is set but database.existingSecret is not" \
  --skip-schema-validation --set database.existingSecretKey=CUSTOM_KEY

reject "database.existingSecret with database.auth, schema layer" \
  "database" \
  "${EXT_PG[@]}" --set database.auth=password
reject "database.existingSecret with database.name/user/password, template layer" \
  "database.existingSecret is set together with Cloud SQL DSN fields" \
  --skip-schema-validation "${EXT_PG[@]}" --set database.name=scion --set database.user=u --set database.password=pw

reject "database.existingSecret with config.extra server.database.url" \
  "config.extra also sets server.database.url" \
  "${EXT_PG[@]}" --set-json 'config.extra={"server":{"database":{"url":"postgres://pg.db.svc:5432/scion"}}}'
reject "database.existingSecret with config.extra empty server.database.url" \
  "config.extra also sets server.database.url" \
  "${EXT_PG[@]}" --set-json 'config.extra={"server":{"database":{"url":""}}}'
reject "database.existingSecret with cloudsql.instanceConnectionName, schema layer" \
  "instanceConnectionName" \
  "${EXT_PG[@]}" --set cloudsql.instanceConnectionName=my-project:us-central1:db-1
reject "database.existingSecret with cloudsql.instanceConnectionName, template layer" \
  "cloudsql.instanceConnectionName" \
  --skip-schema-validation "${EXT_PG[@]}" --set cloudsql.instanceConnectionName=my-project:us-central1:db-1
reject "hub.extraEnv mixed-case SCION_SERVER_database_url refused" \
  "SCION_SERVER_DATABASE_*" \
  "${EXT_PG[@]}" --set-json 'hub.extraEnv=[{"name":"SCION_SERVER_database_url","valueFrom":{"secretKeyRef":{"name":"other","key":"url"}}}]'

reject "database.existingSecret invalid Kubernetes Secret name, schema layer" \
  "pattern" \
  "${EXT_PG[@]}" --set database.existingSecret=BAD_SECRET_NAME
reject "database.existingSecret invalid Kubernetes Secret name, template layer" \
  "must be a Kubernetes Secret name" \
  --skip-schema-validation "${EXT_PG[@]}" --set database.existingSecret=a..b
reject "database.existingSecret whitespace-only rejected, schema layer" \
  "pattern" \
  --set agents.imageRegistry= --set auth.proxy.iap.audience= --set config.existingSecret=operator-owned \
  --set-string 'database.existingSecret=   '
reject "database.existingSecret whitespace-only rejected, template layer" \
  "must be a Kubernetes Secret name" \
  --skip-schema-validation --set agents.imageRegistry= --set auth.proxy.iap.audience= --set config.existingSecret=operator-owned \
  --set-string 'database.existingSecret=   '
reject "database.existingSecretKey invalid Secret data key, schema layer" \
  "pattern" \
  "${EXT_PG[@]}" --set database.existingSecretKey=bad/key
reject "database.existingSecretKey dot-dot rejected, template layer" \
  "must be a Secret data key" \
  --skip-schema-validation "${EXT_PG[@]}" --set database.existingSecretKey=..

reject "relay.database.existingSecret mutually exclusive with cloudsql.enabled=true, schema layer" \
  "cloudsql.enabled" \
  "${PG[@]}" "${TRANSPORT[@]}" --set relay.database.existingSecret=rg-relay-pg
reject "relay.database.existingSecret mutually exclusive with cloudsql.enabled=true, template layer" \
  "relay.database.existingSecret and cloudsql.enabled are mutually exclusive" \
  --skip-schema-validation "${PG[@]}" "${TRANSPORT[@]}" --set relay.database.existingSecret=rg-relay-pg
reject "relay.database.existingSecretKey without relay.database.existingSecret, schema layer" \
  "existingSecret" \
  "${EXT_PG[@]}" --set relay.database.existingSecretKey=RELAY_DSN
reject "relay.database.existingSecret with relay.database.user, template layer" \
  "relay.database.existingSecret is set together with Cloud SQL relay DSN fields" \
  --skip-schema-validation "${EXT_PG[@]}" --set relay.database.existingSecret=rg-relay-pg --set relay.database.user=ruser
reject "inherited database.existingSecret with relay.database.user, schema layer" \
  "relay.database.user" \
  "${EXT_PG[@]}" --set relay.database.user=ruser
reject "inherited database.existingSecret with relay.database.user, template layer" \
  "database.existingSecret is set together with Cloud SQL relay DSN fields" \
  --skip-schema-validation "${EXT_PG[@]}" --set relay.database.user=ruser
reject "relay.database.existingSecret with sqlite driver, schema layer" \
  "database.driver" \
  --set database.driver=sqlite --set relay.database.existingSecret=rg-relay-pg
reject "relay.database.existingSecret with config.existingSecret" \
  "inline settings values (relay.database.existingSecret)" \
  --set agents.imageRegistry= --set auth.proxy.iap.audience= \
  --set config.existingSecret=operator-owned --set relay.database.existingSecret=rg-relay-pg
reject "relay.database.existingSecretKey with config.existingSecret" \
  "inline settings values (relay.database.existingSecretKey)" \
  --skip-schema-validation \
  --set agents.imageRegistry= --set auth.proxy.iap.audience= \
  --set config.existingSecret=operator-owned --set relay.database.existingSecretKey=RELAY_DSN
executed=$((executed + 1))
_epg_long_d="$(mktemp -d)"
cp -a "$CHART" "$_epg_long_d/c"
mv "$_epg_long_d/c/templates/NOTES.txt" "$_epg_long_d/c/templates/zz-notes-probe.txt"
_epg_long_rel="aaaaaaaaa-bbbbbbbbb-ccccccccc-ddddddddd-eeeeeeeee-fff"
_epg_long_dep="$("$HELM" template "$_epg_long_rel" "$CHART" "${BASE[@]}" "${EXT_PG[@]}" \
  --set conduit.relayMode=external --set relay.enabled=true \
  --set conduit.existingPeerSecret=rg-peer --set conduit.internalTls.existingSecret=rg-relay-cert \
  --set conduit.internalTls.allowUnverifiedImage=true \
  --set image.digest=sha256:0000000000000000000000000000000000000000000000000000000000000000 \
  --show-only templates/relay-deployment.yaml 2>&1 \
  | awk '/^metadata:/{m=1;next} m && /^  name: /{print $2; exit}')"
_epg_long_notes="$("$HELM" template "$_epg_long_rel" "$_epg_long_d/c" "${BASE[@]}" "${EXT_PG[@]}" \
  --set conduit.relayMode=external --set relay.enabled=true \
  --set conduit.existingPeerSecret=rg-peer --set conduit.internalTls.existingSecret=rg-relay-cert \
  --set conduit.internalTls.allowUnverifiedImage=true \
  --set image.digest=sha256:0000000000000000000000000000000000000000000000000000000000000000 \
  --debug --show-only templates/zz-notes-probe.txt 2>/dev/null \
  | sed -n '/^# Source: .*zz-notes-probe\.txt$/,$p')"
rm -rf "$_epg_long_d"
if [ -n "$_epg_long_dep" ] && printf '%s\n' "$_epg_long_notes" | grep -qF "kubectl rollout restart deploy/${_epg_long_dep} "; then
  echo "ok    external Postgres NOTES uses hashed scion-hub.relayFullname (${_epg_long_dep}) for long release names"
else
  echo "FAIL  external Postgres NOTES relay restart command did not match Deployment name '${_epg_long_dep}'"
  failed=$((failed + 1))
fi
unset _epg_long_d _epg_long_rel _epg_long_dep _epg_long_notes
executed=$((executed + 1))
_epg_q="$(render "${EXT_PG[@]}" --set-string database.existingSecret=123456 --set-string database.existingSecretKey=true --show-only templates/deployment.yaml)"
if printf '%s\n' "$_epg_q" | grep -qxF -- '                  name: "123456"' \
   && printf '%s\n' "$_epg_q" | grep -qxF -- '                  key: "true"'; then
  echo "ok    numeric/boolean database.existingSecret and existingSecretKey are YAML-quoted in secretKeyRef"
else
  echo "FAIL  numeric/boolean database.existingSecret / existingSecretKey were not quoted in secretKeyRef"
  failed=$((failed + 1))
fi
unset _epg_q
unset EXT_PG

echo "== scion.dev/* annotation parity, NOTES.txt config.extra, NetworkPolicy, and pdb.enabled: auto =="
_HA_TR=(--set auth.transport.mode=iap --set auth.transport.oidcAudience=rg-aud --set auth.transport.platformAuthSa=rg@proj.iam.gserviceaccount.com)
_NP_EXT=("${PG[@]}" "${TRANSPORT[@]}" --set image.digest=sha256:0000000000000000000000000000000000000000000000000000000000000000 --set conduit.internalTls.existingSecret=rg-conduit-tls --set conduit.internalTls.allowUnverifiedImage=true --set conduit.relayMode=external --set conduit.peerAuth=hmac --set conduit.existingPeerSecret=rg-peer)

reject "hub.podAnnotations setting scion.dev/hub-id" "hub.podAnnotations may not set scion.dev/hub-id" \
  --set-string 'hub.podAnnotations.scion\.dev/hub-id=override'
reject "relay.podAnnotations setting scion.dev/hub-id" "relay.podAnnotations may not set scion.dev/hub-id" \
  "${_NP_EXT[@]}" --set-string 'relay.podAnnotations.scion\.dev/hub-id=override'

# Both Hub and inline Relay deployments emit scion.dev/hub-id and scion.dev/relay-tls-image-check (zero scion.io/*).
executed=$((executed + 1))
if _ann_out="$(render "${_NP_EXT[@]}")" \
  && [ "$(printf '%s\n' "$_ann_out" | grep -cF 'scion.dev/hub-id: "ci-minimal"')" -eq 2 ] \
  && [ "$(printf '%s\n' "$_ann_out" | grep -cF 'scion.dev/relay-tls-image-check: unverified')" -eq 2 ] \
  && ! printf '%s\n' "$_ann_out" | grep -qF 'scion.io/'; then
  echo "ok    Hub and inline Relay deployments both emit scion.dev/hub-id and scion.dev/relay-tls-image-check with zero scion.io/*"
else
  echo "FAIL  Hub and inline Relay annotation parity failed"; failed=$((failed + 1))
fi
unset _ann_out

# NOTES.txt must reference config.extra (never nonexistent settings.extra) and must not claim SCION_SERVER_DATABASE_MAX_OPEN_CONNS is discarded.
executed=$((executed + 1))
_notes_tmp="$(mktemp -d)"
if [ -n "$_notes_tmp" ] && cp -a "$CHART" "$_notes_tmp/c" && mv "$_notes_tmp/c/templates/NOTES.txt" "$_notes_tmp/c/templates/zz-notes-probe.txt"; then
  _notes_pg="$("$HELM" template t "$_notes_tmp/c" --debug -f "$CHART/ci/values-terraform-hub-gke.yaml" --show-only templates/zz-notes-probe.txt 2>/dev/null \
    | sed -n '/^# Source: .*zz-notes-probe\.txt$/,$p')"
  if printf '%s\n' "$_notes_pg" | grep -qF 'Override either through config.extra if you need a' \
    && ! printf '%s\n' "$_notes_pg" | grep -qF 'settings.extra' \
    && printf '%s\n' "$_notes_pg" | grep -qF 'SCION_SERVER_DATABASE_MAX_OPEN_CONNS' \
    && ! printf '%s\n' "$_notes_pg" | grep -qF 'SCION_SERVER_DATABASE_MAX_OPEN_CONNS is discarded'; then
    echo "ok    NOTES.txt advises config.extra and reflects server_env_table.go for SCION_SERVER_DATABASE_MAX_OPEN_CONNS"
  else
    echo "FAIL  NOTES.txt still contains settings.extra or stale MAX_OPEN_CONNS wording"; failed=$((failed + 1))
  fi
else
  echo "FAIL  could not prepare NOTES.txt probe"; failed=$((failed + 1))
fi
[ -n "$_notes_tmp" ] && rm -rf "$_notes_tmp"
unset _notes_tmp _notes_pg

# pdb.enabled: auto behavior on hub.pdb and relay.pdb.
executed=$((executed + 1))
if _hub_pdb_1="$(render)" \
  && printf '%s\n' "$_hub_pdb_1" | grep -qxF 'kind: Deployment' \
  && ! printf '%s\n' "$_hub_pdb_1" | grep -qxF 'kind: PodDisruptionBudget'; then
  echo "ok    hub.pdb.enabled=auto omits PDB when replicaCount=1"
else
  echo "FAIL  hub.pdb.enabled=auto unexpectedly rendered PDB (or failed) at replicaCount=1"; failed=$((failed + 1))
fi
unset _hub_pdb_1

executed=$((executed + 1))
if _hub_pdb_2="$(render "${_HA_TR[@]}" --set replicaCount=2 --set conduit.internalTls.enabled=false)" \
  && printf '%s\n' "$_hub_pdb_2" | grep -qxF 'kind: PodDisruptionBudget' \
  && printf '%s\n' "$_hub_pdb_2" | grep -qxF '  maxUnavailable: 1'; then
  echo "ok    hub.pdb.enabled=auto renders PDB (maxUnavailable: 1) when replicaCount=2"
else
  echo "FAIL  hub.pdb.enabled=auto did not render PDB at replicaCount=2"; failed=$((failed + 1))
fi
unset _hub_pdb_2

executed=$((executed + 1))
if _hub_pdb_2_off="$(render "${_HA_TR[@]}" --set replicaCount=2 --set conduit.internalTls.enabled=false --set hub.pdb.enabled=false)" \
  && printf '%s\n' "$_hub_pdb_2_off" | grep -qxF 'kind: Deployment' \
  && ! printf '%s\n' "$_hub_pdb_2_off" | grep -qxF 'kind: PodDisruptionBudget'; then
  echo "ok    hub.pdb.enabled=false suppresses PDB even when replicaCount=2"
else
  echo "FAIL  hub.pdb.enabled=false rendered PDB (or failed) at replicaCount=2"; failed=$((failed + 1))
fi
unset _hub_pdb_2_off

executed=$((executed + 1))
if _relay_pdb_auto="$(render "${_NP_EXT[@]}")" \
  && printf '%s\n' "$_relay_pdb_auto" | grep -qxF 'kind: PodDisruptionBudget' \
  && printf '%s\n' "$_relay_pdb_auto" | grep -qxF '  name: t-scion-hub-relay'; then
  echo "ok    relay.pdb.enabled=auto renders relay PDB when inline relay defaults to 2 replicas"
else
  echo "FAIL  relay.pdb.enabled=auto did not render relay PDB at default relay.replicaCount=2"; failed=$((failed + 1))
fi
unset _relay_pdb_auto

executed=$((executed + 1))
if _relay_pdb_1="$(render "${_NP_EXT[@]}" --set relay.replicaCount=1)" \
  && printf '%s\n' "$_relay_pdb_1" | grep -qxF 'kind: Deployment' \
  && ! printf '%s\n' "$_relay_pdb_1" | grep -qxF 'kind: PodDisruptionBudget'; then
  echo "ok    relay.pdb.enabled=auto omits relay PDB when relay.replicaCount=1"
else
  echo "FAIL  relay.pdb.enabled=auto rendered relay PDB (or failed) at relay.replicaCount=1"; failed=$((failed + 1))
fi
unset _relay_pdb_1

executed=$((executed + 1))
if _relay_pdb_off="$(render "${_NP_EXT[@]}" --set relay.pdb.enabled=false)" \
  && printf '%s\n' "$_relay_pdb_off" | grep -qxF 'kind: Deployment' \
  && ! printf '%s\n' "$_relay_pdb_off" | grep -qxF 'kind: PodDisruptionBudget'; then
  echo "ok    relay.pdb.enabled=false suppresses relay PDB at relay.replicaCount=2"
else
  echo "FAIL  relay.pdb.enabled=false rendered relay PDB (or failed)"; failed=$((failed + 1))
fi
unset _relay_pdb_off

reject "hub.pdb.enabled invalid string rejected by schema" "values don't meet the specifications of the schema" \
  --set-string hub.pdb.enabled=invalid
reject "hub.pdb.enabled invalid string rejected by template guard" 'hub.pdb.enabled is "invalid"' \
  --skip-schema-validation --set-string hub.pdb.enabled=invalid

# NetworkPolicy (opt-in, default false).
executed=$((executed + 1))
if _np_off="$(render)" \
  && printf '%s\n' "$_np_off" | grep -qxF 'kind: Deployment' \
  && ! printf '%s\n' "$_np_off" | grep -qxF 'kind: NetworkPolicy'; then
  echo "ok    networkPolicy.enabled=false omits NetworkPolicy by default"
else
  echo "FAIL  NetworkPolicy rendered when networkPolicy.enabled=false (or render failed)"; failed=$((failed + 1))
fi
unset _np_off

executed=$((executed + 1))
if _np_http="$(render --set networkPolicy.enabled=true -s templates/networkpolicy.yaml)" \
  && printf '%s\n' "$_np_http" | grep -qxF 'kind: NetworkPolicy' \
  && printf '%s\n' "$_np_http" | grep -qxF '          port: 8080' \
  && ! printf '%s\n' "$_np_http" | grep -qF 'port: 9443'; then
  echo "ok    networkPolicy.enabled=true without relayTls allows hub.webPort (8080) and omits 9443"
else
  echo "FAIL  networkPolicy without relayTls did not match expected shape"; failed=$((failed + 1))
fi
unset _np_http

executed=$((executed + 1))
if _np_inline="$(render "${_NP_EXT[@]}" --set networkPolicy.enabled=true -s templates/networkpolicy.yaml)" \
  && printf '%s\n' "$_np_inline" | grep -qxF 'kind: NetworkPolicy' \
  && printf '%s\n' "$_np_inline" | grep -qxF '          port: 8080' \
  && printf '%s\n' "$_np_inline" | grep -qxF '          port: 9443' \
  && printf '%s\n' "$_np_inline" | grep -qxF '              app.kubernetes.io/name: scion-hub' \
  && printf '%s\n' "$_np_inline" | grep -qxF '              app.kubernetes.io/name: scion-hub-relay'; then
  echo "ok    networkPolicy.enabled=true with inline relay restricts TCP 9443 to Hub and inline Relay pods"
else
  echo "FAIL  networkPolicy with inline relay did not match expected shape"; failed=$((failed + 1))
fi
unset _np_inline

executed=$((executed + 1))
if _np_split="$(render "${_NP_EXT[@]}" --set relay.enabled=false --set networkPolicy.enabled=true -s templates/networkpolicy.yaml)" \
  && printf '%s\n' "$_np_split" | grep -qxF 'kind: NetworkPolicy' \
  && printf '%s\n' "$_np_split" | grep -qxF '          port: 9443' \
  && printf '%s\n' "$_np_split" | grep -qxF '              app.kubernetes.io/name: scion-relay' \
  && printf '%s\n' "$_np_split" | grep -qxF '              app.kubernetes.io/instance: "ci-minimal-scion-relay"'; then
  echo "ok    networkPolicy.enabled=true with split relay restricts TCP 9443 to Hub and split scion-relay pods"
else
  echo "FAIL  networkPolicy with split relay did not match expected shape"; failed=$((failed + 1))
fi
unset _np_split

executed=$((executed + 1))
if _np_custom="$(render "${_NP_EXT[@]}" --set networkPolicy.enabled=true \
  --set 'networkPolicy.allowHttpFrom[0].ipBlock.cidr=10.0.0.0/8' \
  --set 'networkPolicy.relaySelectorLabels.app=custom-relay' \
  -s templates/networkpolicy.yaml)" \
  && printf '%s\n' "$_np_custom" | grep -qxF '            cidr: 10.0.0.0/8' \
  && printf '%s\n' "$_np_custom" | grep -qxF '              app: custom-relay'; then
  echo "ok    networkPolicy supports custom allowHttpFrom and relaySelectorLabels"
else
  echo "FAIL  networkPolicy custom allowHttpFrom / relaySelectorLabels failed"; failed=$((failed + 1))
fi
unset _np_custom

executed=$((executed + 1))
if _np_es="$(render --set agents.imageRegistry= --set auth.proxy.iap.audience= \
  --set config.existingSecret=external-settings \
  --set networkPolicy.enabled=true \
  --set 'networkPolicy.relaySelectorLabels.app=es-relay' \
  -s templates/networkpolicy.yaml)" \
  && printf '%s\n' "$_np_es" | grep -qxF 'kind: NetworkPolicy' \
  && printf '%s\n' "$_np_es" | grep -qxF '          port: 9443' \
  && printf '%s\n' "$_np_es" | grep -qxF '              app: es-relay'; then
  echo "ok    networkPolicy.relaySelectorLabels remains live under config.existingSecret"
else
  echo "FAIL  networkPolicy.relaySelectorLabels did not render 9443 under config.existingSecret"; failed=$((failed + 1))
fi
unset _np_es

executed=$((executed + 1))
if _np_es_ha="$(render --set agents.imageRegistry= --set auth.proxy.iap.audience= \
  --set config.existingSecret=external-settings \
  --set replicaCount=2 \
  --set networkPolicy.enabled=true \
  -s templates/networkpolicy.yaml)" \
  && printf '%s\n' "$_np_es_ha" | grep -qxF 'kind: NetworkPolicy' \
  && printf '%s\n' "$_np_es_ha" | grep -qxF '          port: 9443' \
  && printf '%s\n' "$_np_es_ha" | grep -qxF '              app.kubernetes.io/name: scion-hub'; then
  echo "ok    networkPolicy emits Hub-to-Hub 9443 under config.existingSecret when replicaCount > 1"
else
  echo "FAIL  networkPolicy omitted Hub-to-Hub 9443 under config.existingSecret at replicaCount=2"; failed=$((failed + 1))
fi
unset _np_es_ha

reject "networkPolicy split-relay rejects non-label hub.hubId without relaySelectorLabels" \
  "set networkPolicy.relaySelectorLabels explicitly" \
  "${_NP_EXT[@]}" --set relay.enabled=false --set hub.hubId='bad:hub/id' --set networkPolicy.enabled=true -s templates/networkpolicy.yaml

accept "networkPolicy split-relay accepts non-label hub.hubId when relaySelectorLabels is set" \
  "${_NP_EXT[@]}" --set relay.enabled=false --set hub.hubId='bad:hub/id' --set networkPolicy.enabled=true \
  --set 'networkPolicy.relaySelectorLabels.app=explicit-relay' -s templates/networkpolicy.yaml
unset _NP_EXT _HA_TR

reject "networkPolicy unknown key rejected by schema" "Additional property unknownField is not allowed" \
  --set networkPolicy.unknownField=true
reject "networkPolicy.allowHttpFrom unknown peer key rejected by schema" "Additional property ipblock is not allowed" \
  --set networkPolicy.enabled=true --set 'networkPolicy.allowHttpFrom[0].ipblock.cidr=10.0.0.0/8'
reject "networkPolicy.allowHttpFrom empty peer rejected by schema" "values don't meet the specifications of the schema" \
  --set networkPolicy.enabled=true --set-json 'networkPolicy.allowHttpFrom=[{}]'
reject "networkPolicy.allowHttpFrom combining ipBlock and podSelector rejected by schema" "values don't meet the specifications of the schema" \
  --set networkPolicy.enabled=true --set 'networkPolicy.allowHttpFrom[0].ipBlock.cidr=10.0.0.0/8' \
  --set 'networkPolicy.allowHttpFrom[0].podSelector.matchLabels.app=gw'
reject "networkPolicy.allowHttpFrom embedding credential rejected" "shape of a credential" \
  --set networkPolicy.enabled=true --set 'networkPolicy.allowHttpFrom[0].ipBlock.cidr=ghp_A1b2C3d4E5f6G7h8I9j0K1l2M3n4O5p6Q7r8'
reject "networkPolicy.relaySelectorLabels embedding credential rejected" "shape of a credential" \
  --set networkPolicy.enabled=true --set 'networkPolicy.relaySelectorLabels.x=ghp_A1b2C3d4E5f6G7h8I9j0K1l2M3n4O5p6Q7r8'

# Canonical SCION_SERVER_OIDCLOGIN_* and mixed-case SCION_SERVER_* guards, plus
# collapsed credential suffixes (ptone/scion#11887).
reject "hub.extraEnv canonical SCION_SERVER_OIDCLOGIN_ENABLED refused" \
  "SCION_SERVER_OIDCLOGIN_*" \
  --set-json 'hub.extraEnv=[{"name":"SCION_SERVER_OIDCLOGIN_ENABLED","value":"true"}]'
reject "hub.extraEnv canonical SCION_SERVER_OIDCLOGIN_CLIENTSECRET via secretKeyRef refused" \
  "SCION_SERVER_OIDCLOGIN_*" \
  --set-json 'hub.extraEnv=[{"name":"SCION_SERVER_OIDCLOGIN_CLIENTSECRET","valueFrom":{"secretKeyRef":{"name":"s","key":"k"}}}]'
reject "hub.extraEnv mixed-case SCION_SERVER_OidcLogin_IssuerUrl refused" \
  "SCION_SERVER_OIDCLOGIN_*" \
  --set-json 'hub.extraEnv=[{"name":"SCION_SERVER_OidcLogin_IssuerUrl","value":"https://idp.example.invalid"}]'
reject "hub.extraEnv mixed-case SCION_SERVER_database_driver refused" \
  "SCION_SERVER_DATABASE_*" \
  --set-json 'hub.extraEnv=[{"name":"SCION_SERVER_database_driver","value":"sqlite"}]'
reject "hub.extraEnv mixed-case SCION_SERVER_Secrets_Backend refused" \
  "SCION_SERVER_SECRETS_*" \
  --set-json 'hub.extraEnv=[{"name":"SCION_SERVER_Secrets_Backend","value":"gcpsm"}]'
reject "hub.extraEnv collapsed credential suffix MY_CLIENTSECRET refused" \
  "names credential material" \
  --set-json 'hub.extraEnv=[{"name":"MY_CLIENTSECRET","value":"not-secret"}]'
reject "hub.extraEnv collapsed credential suffix MY_DEVTOKEN refused" \
  "names credential material" \
  --set-json 'hub.extraEnv=[{"name":"MY_DEVTOKEN","value":"not-secret"}]'
accept "hub.extraEnv allowed SCION_SERVER_LOG_LEVEL passes" \
  --set-json 'hub.extraEnv=[{"name":"SCION_SERVER_LOG_LEVEL","value":"debug"}]'
accept "hub.extraEnv non-credential MY_COMPAT passes" \
  --set-json 'hub.extraEnv=[{"name":"MY_COMPAT","value":"v1"}]'
accept "hub.extraEnv non-credential MY_TURNKEY passes" \
  --set-json 'hub.extraEnv=[{"name":"MY_TURNKEY","value":"enabled"}]'

# Unconditional refusal of SCION_SERVER_SESSION_SECRET and SESSION_SECRET in
# hub.extraEnv (ptone/scion#12015).
reject "hub.extraEnv SCION_SERVER_SESSION_SECRET via secretKeyRef refused (auth.sessionSecret)" \
  "hub.extraEnv may not set SCION_SERVER_SESSION_SECRET: configure the hub session secret through auth.sessionSecret or auth.existingSecret instead." \
  --set-json 'hub.extraEnv=[{"name":"SCION_SERVER_SESSION_SECRET","valueFrom":{"secretKeyRef":{"name":"s","key":"k"}}}]'
reject "hub.extraEnv SCION_SERVER_SESSION_SECRET via configMapKeyRef refused (auth.sessionSecret)" \
  "hub.extraEnv may not set SCION_SERVER_SESSION_SECRET: configure the hub session secret through auth.sessionSecret or auth.existingSecret instead." \
  --set-json 'hub.extraEnv=[{"name":"SCION_SERVER_SESSION_SECRET","valueFrom":{"configMapKeyRef":{"name":"cm","key":"k"}}}]'
reject "hub.extraEnv SESSION_SECRET via secretKeyRef refused (auth.sessionSecret)" \
  "hub.extraEnv may not set SESSION_SECRET: configure the hub session secret through auth.sessionSecret or auth.existingSecret instead." \
  --set-json 'hub.extraEnv=[{"name":"SESSION_SECRET","valueFrom":{"secretKeyRef":{"name":"s","key":"k"}}}]'
reject "hub.extraEnv SESSION_SECRET via fieldRef refused (auth.sessionSecret)" \
  "hub.extraEnv may not set SESSION_SECRET: configure the hub session secret through auth.sessionSecret or auth.existingSecret instead." \
  --set-json 'hub.extraEnv=[{"name":"SESSION_SECRET","valueFrom":{"fieldRef":{"fieldPath":"metadata.name"}}}]'
reject "hub.extraEnv SCION_SERVER_SESSION_SECRET via secretKeyRef refused (auth.existingSecret)" \
  "hub.extraEnv may not set SCION_SERVER_SESSION_SECRET: configure the hub session secret through auth.sessionSecret or auth.existingSecret instead." \
  --set auth.sessionSecret= --set auth.existingSecret=my-session-secret \
  --set-json 'hub.extraEnv=[{"name":"SCION_SERVER_SESSION_SECRET","valueFrom":{"secretKeyRef":{"name":"s","key":"k"}}}]'
reject "hub.extraEnv SESSION_SECRET via secretKeyRef refused (auth.existingSecret)" \
  "hub.extraEnv may not set SESSION_SECRET: configure the hub session secret through auth.sessionSecret or auth.existingSecret instead." \
  --set auth.sessionSecret= --set auth.existingSecret=my-session-secret \
  --set-json 'hub.extraEnv=[{"name":"SESSION_SECRET","valueFrom":{"secretKeyRef":{"name":"s","key":"k"}}}]'
reject "hub.extraEnv mixed-case scion_server_session_secret via secretKeyRef refused" \
  "hub.extraEnv may not set scion_server_session_secret: configure the hub session secret through auth.sessionSecret or auth.existingSecret instead." \
  --set-json 'hub.extraEnv=[{"name":"scion_server_session_secret","valueFrom":{"secretKeyRef":{"name":"s","key":"k"}}}]'
reject "hub.extraEnv mixed-case session_secret via secretKeyRef refused" \
  "hub.extraEnv may not set session_secret: configure the hub session secret through auth.sessionSecret or auth.existingSecret instead." \
  --set-json 'hub.extraEnv=[{"name":"session_secret","valueFrom":{"secretKeyRef":{"name":"s","key":"k"}}}]'
accept "hub.extraEnv other *_SECRET via secretKeyRef passes" \
  --set-json 'hub.extraEnv=[{"name":"MY_OTHER_SECRET","valueFrom":{"secretKeyRef":{"name":"s","key":"k"}}}]'

echo "== auth.oidcLogin (external OIDC web login) =="
OIDC_LOGIN_BASE=(--set auth.mode=oauth --set auth.proxy.iap.audience= --set auth.oidcLogin.enabled=true --set-string auth.oidcLogin.issuerUrl=https://login.microsoftonline.com/00000000-0000-0000-0000-000000000000/v2.0 --set-string auth.oidcLogin.clientId=rg-oidc-client-id)

# Positive paths: OIDC login satisfies auth.mode=oauth without Google/GitHub auth.oauth.web
accept "oauth with first-class auth.oidcLogin confidential client only (Entra ID)" \
  "${OIDC_LOGIN_BASE[@]}" --set-string auth.oidcLogin.displayName=Microsoft --set-string auth.oidcLogin.clientSecret=rg-oidc-secret-val --set 'auth.oidcLogin.scopes={openid,email,profile}'
accept "oauth with first-class auth.oidcLogin public client (no clientSecret/displayName/scopes)" \
  "${OIDC_LOGIN_BASE[@]}"
accept "oauth with auth.oidcLogin http://localhost issuerUrl" \
  --set auth.mode=oauth --set auth.proxy.iap.audience= --set auth.oidcLogin.enabled=true \
  --set-string auth.oidcLogin.issuerUrl=http://localhost:8080 --set-string auth.oidcLogin.clientId=rg-oidc-local
accept "oauth with auth.oidcLogin http://127.0.0.1 issuerUrl" \
  --set auth.mode=oauth --set auth.proxy.iap.audience= --set auth.oidcLogin.enabled=true \
  --set-string auth.oidcLogin.issuerUrl=http://127.0.0.1:9090/realms/dev --set-string auth.oidcLogin.clientId=rg-oidc-loopback
accept "oauth with both auth.oidcLogin and auth.oauth.web.google" \
  "${OIDC_LOGIN_BASE[@]}" --set-string auth.oauth.web.google.clientId=rg-web-google-id --set-string auth.oauth.web.google.clientSecret=rg-web-google-secret
accept "oauth with config.extra.server.oidc_login only (no auth.oauth.web)" \
  --set auth.mode=oauth --set auth.proxy.iap.audience= \
  --set config.extra.server.oidc_login.enabled=true \
  --set-string config.extra.server.oidc_login.issuer_url=https://idp.example.com \
  --set-string config.extra.server.oidc_login.client_id=rg-extra-oidc-id

# Positive twin: rendered YAML shape for confidential and public OIDC clients
executed=$((executed + 1))
_oidc_full="$(render "${OIDC_LOGIN_BASE[@]}" --set-string auth.oidcLogin.displayName=Microsoft --set-string auth.oidcLogin.clientSecret=rg-oidc-secret-val --set 'auth.oidcLogin.scopes={openid,email,profile}')"
if [ -z "$_oidc_full" ] || ! printf '%s\n' "$_oidc_full" | grep -q '^kind: Secret$'; then
  echo "FAIL  rendered auth.oidcLogin (full): no Secret in output"
  failed=$((failed + 1))
elif printf '%s\n' "$_oidc_full" | grep -qE '^ +(displayName|issuerUrl|clientId|clientSecret):'; then
  echo "FAIL  rendered auth.oidcLogin (full): chart emitted camelCase keys"
  failed=$((failed + 1))
elif printf '%s\n' "$_oidc_full" | grep -q '^      oidc_login:$' \
  && printf '%s\n' "$_oidc_full" | grep -q '^        enabled: true$' \
  && printf '%s\n' "$_oidc_full" | grep -q '^        display_name: Microsoft$' \
  && printf '%s\n' "$_oidc_full" | grep -q '^        issuer_url: https://login.microsoftonline.com/00000000-0000-0000-0000-000000000000/v2.0$' \
  && printf '%s\n' "$_oidc_full" | grep -q '^        client_id: rg-oidc-client-id$' \
  && printf '%s\n' "$_oidc_full" | grep -q '^        client_secret: rg-oidc-secret-val$' \
  && printf '%s\n' "$_oidc_full" | grep -q '^        scopes:$' \
  && printf '%s\n' "$_oidc_full" | grep -q '^        - openid$'; then
  echo "ok    auth.oidcLogin (full) renders snake_case server.oidc_login with all fields"
else
  echo "FAIL  rendered auth.oidcLogin (full): missing expected server.oidc_login snake_case keys"
  failed=$((failed + 1))
fi
unset _oidc_full

executed=$((executed + 1))
_oidc_pub="$(render "${OIDC_LOGIN_BASE[@]}")"
if [ -z "$_oidc_pub" ] || ! printf '%s\n' "$_oidc_pub" | grep -q '^kind: Secret$'; then
  echo "FAIL  rendered auth.oidcLogin (public): no Secret in output"
  failed=$((failed + 1))
elif printf '%s\n' "$_oidc_pub" | grep -qE '^        (display_name|client_secret|scopes):'; then
  echo "FAIL  rendered auth.oidcLogin (public): optional empty fields were not omitted"
  failed=$((failed + 1))
elif printf '%s\n' "$_oidc_pub" | grep -q '^      oidc_login:$' \
  && printf '%s\n' "$_oidc_pub" | grep -q '^        enabled: true$' \
  && printf '%s\n' "$_oidc_pub" | grep -q '^        issuer_url: https://login.microsoftonline.com/00000000-0000-0000-0000-000000000000/v2.0$' \
  && printf '%s\n' "$_oidc_pub" | grep -q '^        client_id: rg-oidc-client-id$'; then
  echo "ok    auth.oidcLogin (public) omits empty display_name, client_secret, and scopes"
else
  echo "FAIL  rendered auth.oidcLogin (public): missing required server.oidc_login keys"
  failed=$((failed + 1))
fi
unset _oidc_pub

# Missing required fields (schema layer + template layer) and disabled OIDC under oauth
reject "auth.oidcLogin enabled without issuerUrl, schema layer" "issuerUrl" \
  --set auth.mode=oauth --set auth.proxy.iap.audience= --set auth.oidcLogin.enabled=true --set-string auth.oidcLogin.clientId=rg-oidc-id
reject "auth.oidcLogin enabled without clientId, schema layer" "clientId" \
  --set auth.mode=oauth --set auth.proxy.iap.audience= --set auth.oidcLogin.enabled=true --set-string auth.oidcLogin.issuerUrl=https://idp.example.com
reject "auth.oidcLogin enabled without issuerUrl, template layer" "auth.oidcLogin.issuerUrl" \
  --skip-schema-validation --set auth.mode=oauth --set auth.proxy.iap.audience= --set auth.oidcLogin.enabled=true --set-string auth.oidcLogin.clientId=rg-oidc-id
reject "auth.oidcLogin enabled without clientId, template layer" "auth.oidcLogin.clientId" \
  --skip-schema-validation --set auth.mode=oauth --set auth.proxy.iap.audience= --set auth.oidcLogin.enabled=true --set-string auth.oidcLogin.issuerUrl=https://idp.example.com
reject "config.extra server.oidc_login enabled without issuer_url" "server.oidc_login.issuer_url" \
  --set auth.mode=oauth --set auth.proxy.iap.audience= --set config.extra.server.oidc_login.enabled=true --set-string config.extra.server.oidc_login.client_id=rg-extra-id
reject "config.extra server.oidc_login enabled without client_id" "server.oidc_login.client_id" \
  --set auth.mode=oauth --set auth.proxy.iap.audience= --set config.extra.server.oidc_login.enabled=true --set-string config.extra.server.oidc_login.issuer_url=https://idp.example.com
reject "config.extra server.oidc_login disabled does not satisfy oauth mode" "no complete OAuth web client credential is present" \
  --set auth.mode=oauth --set auth.proxy.iap.audience= \
  --set config.extra.server.oidc_login.enabled=false \
  --set-string config.extra.server.oidc_login.issuer_url=https://idp.example.com \
  --set-string config.extra.server.oidc_login.client_id=rg-extra-id

# Issuer URL validation parity with validateOIDCLoginConfig
reject "auth.oidcLogin non-HTTPS issuerUrl refused" "https://" \
  --set auth.mode=oauth --set auth.proxy.iap.audience= --set auth.oidcLogin.enabled=true \
  --set-string auth.oidcLogin.issuerUrl=http://idp.example.com --set-string auth.oidcLogin.clientId=rg-oidc-id
reject "auth.oidcLogin spoofed localhost issuerUrl refused" "https://" \
  --set auth.mode=oauth --set auth.proxy.iap.audience= --set auth.oidcLogin.enabled=true \
  --set-string auth.oidcLogin.issuerUrl=http://localhost.evil.com --set-string auth.oidcLogin.clientId=rg-oidc-id
reject "auth.oidcLogin issuerUrl with query parameters refused" "query parameters" \
  --set auth.mode=oauth --set auth.proxy.iap.audience= --set auth.oidcLogin.enabled=true \
  --set-string 'auth.oidcLogin.issuerUrl=https://idp.example.com?foo=bar' --set-string auth.oidcLogin.clientId=rg-oidc-id
reject "auth.oidcLogin issuerUrl with fragment refused" "fragment" \
  --set auth.mode=oauth --set auth.proxy.iap.audience= --set auth.oidcLogin.enabled=true \
  --set-string 'auth.oidcLogin.issuerUrl=https://idp.example.com#frag' --set-string auth.oidcLogin.clientId=rg-oidc-id
reject "auth.oidcLogin issuerUrl with embedded credentials refused" "embeds credentials in a URL" \
  --set auth.mode=oauth --set auth.proxy.iap.audience= --set auth.oidcLogin.enabled=true \
  --set-string auth.oidcLogin.issuerUrl=https://user:pass@idp.example.com --set-string auth.oidcLogin.clientId=rg-oidc-id
reject "config.extra server.oidc_login non-HTTPS issuer_url refused" "https://" \
  --set auth.mode=oauth --set auth.proxy.iap.audience= \
  --set config.extra.server.oidc_login.enabled=true \
  --set-string config.extra.server.oidc_login.issuer_url=http://idp.example.com \
  --set-string config.extra.server.oidc_login.client_id=rg-extra-id
reject "config.extra server.oidc_login issuer_url with query parameters refused" "query parameters" \
  --set auth.mode=oauth --set auth.proxy.iap.audience= \
  --set config.extra.server.oidc_login.enabled=true \
  --set-string 'config.extra.server.oidc_login.issuer_url=https://idp.example.com?foo=bar' \
  --set-string config.extra.server.oidc_login.client_id=rg-extra-id
reject "config.extra server.oidc_login issuer_url with fragment refused" "fragment" \
  --set auth.mode=oauth --set auth.proxy.iap.audience= \
  --set config.extra.server.oidc_login.enabled=true \
  --set-string 'config.extra.server.oidc_login.issuer_url=https://idp.example.com#frag' \
  --set-string config.extra.server.oidc_login.client_id=rg-extra-id

# Inert values refused when enabled=false or auth.mode=proxy
reject "auth.oidcLogin.issuerUrl refused when enabled=false" "auth.oidcLogin.enabled is false" \
  --set auth.mode=oauth "${OAUTH_WEB[@]}" --set-string auth.oidcLogin.issuerUrl=https://idp.example.com
reject "auth.oidcLogin.clientSecret refused when enabled=false" "auth.oidcLogin.enabled is false" \
  --set auth.mode=oauth "${OAUTH_WEB[@]}" --set-string auth.oidcLogin.clientSecret=rg-inert-secret
reject "auth.oidcLogin.scopes refused when enabled=false" "auth.oidcLogin.enabled is false" \
  --set auth.mode=oauth "${OAUTH_WEB[@]}" --set 'auth.oidcLogin.scopes={openid,email}'
reject "auth.oidcLogin.enabled=true refused under auth.mode=proxy" 'auth.mode is "proxy"' \
  --set auth.mode=proxy --set auth.oidcLogin.enabled=true \
  --set-string auth.oidcLogin.issuerUrl=https://idp.example.com --set-string auth.oidcLogin.clientId=rg-oidc-id
reject "auth.oidcLogin.displayName refused under auth.mode=proxy" 'auth.mode is "proxy"' \
  --set auth.mode=proxy --set-string auth.oidcLogin.displayName=Microsoft

# config.existingSecret refusals and duplicate conflict with config.extra
reject "auth.oidcLogin.enabled with config.existingSecret refused" "inline settings values (auth.oidcLogin.enabled)" \
  --set agents.imageRegistry= --set auth.proxy.iap.audience= --set config.existingSecret=operator-owned \
  --set auth.oidcLogin.enabled=true
reject "auth.oidcLogin.clientSecret with config.existingSecret refused" "inline settings values (auth.oidcLogin.clientSecret)" \
  --set agents.imageRegistry= --set auth.proxy.iap.audience= --set config.existingSecret=operator-owned \
  --set-string auth.oidcLogin.clientSecret=rg-es-secret
reject "auth.oidcLogin.enabled=true conflicts with config.extra.server.oidc_login" "config.extra also sets server.oidc_login" \
  "${OIDC_LOGIN_BASE[@]}" --set-string config.extra.server.oidc_login.display_name=Duplicate

# camelCase trap guard on config.extra.server.oidc_login (both oauth and proxy modes)
reject "camelCase server.oidc_login.issuerUrl via config.extra, oauth mode" "server.oidc_login.issuerUrl" \
  --set auth.mode=oauth "${OAUTH_WEB[@]}" --set-string config.extra.server.oidc_login.issuerUrl=https://idp.example.com
reject "camelCase server.oidc_login.clientId via config.extra, proxy mode" "server.oidc_login.clientId" \
  --set auth.mode=proxy --set-string config.extra.server.oidc_login.clientId=rg-camel
reject "camelCase server.oidc_login.clientSecret via config.extra, proxy mode" "server.oidc_login.clientSecret" \
  --set auth.mode=proxy --set-string config.extra.server.oidc_login.clientSecret=rg-camel
reject "camelCase server.oidc_login.displayName via config.extra, proxy mode" "server.oidc_login.displayName" \
  --set auth.mode=proxy --set-string config.extra.server.oidc_login.displayName=Microsoft

# Type/schema guards on scopes & enabled, and partial auth.oauth.web still refused alongside auth.oidcLogin
reject "auth.oidcLogin.scopes empty item refused, schema layer" "auth.oidcLogin.scopes.0" \
  "${OIDC_LOGIN_BASE[@]}" --set-json 'auth.oidcLogin.scopes=[""]'
reject "auth.oidcLogin.scopes empty item refused, template layer" "non-empty strings" \
  --skip-schema-validation "${OIDC_LOGIN_BASE[@]}" --set-json 'auth.oidcLogin.scopes=[""]'
reject "auth.oidcLogin.enabled non-boolean refused, template layer" "must be a boolean" \
  --skip-schema-validation --set auth.mode=oauth --set auth.proxy.iap.audience= --set-string auth.oidcLogin.enabled=true \
  --set-string auth.oidcLogin.issuerUrl=https://idp.example.com --set-string auth.oidcLogin.clientId=rg-oidc-id
reject "partial auth.oauth.web.google still refused even when auth.oidcLogin is enabled" "google (has client_id, missing client_secret)" \
  "${OIDC_LOGIN_BASE[@]}" --set-string auth.oauth.web.google.clientId=rg-partial-id

echo "---"
echo "executed=${executed} expected=${EXPECTED_TOTAL} failed=${failed}"
# Emitted unconditionally, on every exit path, so run-all.sh can sum what
# actually ran even when this script is reporting a failure. The count check must
# not be silenced by the outcome it is meant to qualify.
echo "ASSERTIONS_EXECUTED=${executed}"

# THE AUDIT EXIT, PLACED BEFORE EVERY OTHER VERDICT SO NOTHING CAN OVERTAKE IT.
# An audit run is an observation of a deliberately broken world. It has no
# passing form, so it does not get one.
if [ "$AUDIT" = "1" ]; then
  echo "AUDIT MODE: ${executed} assertions ran, ${failed} failed, so $((executed - failed)) went GREEN WITHOUT A WORKING TOOLCHAIN."
  echo "Each of those is a candidate fail-open assertion. This is not a pass."
  exit 2
fi

if [ "$executed" -ne "$EXPECTED_TOTAL" ]; then
  # INEQUALITY, NOT A FLOOR. A short run is a failed run; a LONG run means
  # assertions were added without committing the number, which is the same
  # defect facing the other way. Where a check counts anything, the number is
  # committed and both directions fail.
  echo "HARNESS ERROR: executed ${executed} assertions, expected exactly ${EXPECTED_TOTAL}."
  exit 2
fi
[ "$failed" -eq 0 ] || exit 1
echo "PASS ${executed}/${EXPECTED_TOTAL}"
