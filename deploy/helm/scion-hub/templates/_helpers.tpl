{{/*
Copyright 2026 Google LLC

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/}}

{{/* Chart name, overridable. */}}
{{- define "scion-hub.name" -}}
{{- default .Chart.Name .Values.nameOverride | trunc 63 | trimSuffix "-" }}
{{- end }}

{{/*
Fully qualified release name.

When fullnameOverride is set, it is used directly (capped at 63 characters).
Otherwise $name defaults to .Chart.Name ("scion-hub"), overridable with
nameOverride.

When .Release.Name already contains $name AND does not end in "-<name>",
.Release.Name is returned unchanged: this preserves the documented
"helm upgrade --install scion-hub" name as well as "scion-hub-*" names, while
never ending in "-<name>". Every other release renders "<release>-<name>",
which always ends in "-<name>" (or a 10-hex SHA-256 digest over
"<release>/<name>" when a long nameOverride pushes "<release>-<name>" past 63
characters). Because the two branches have disjoint output ranges and each
branch is injective in .Release.Name, distinct releases in one namespace
cannot share a default fullname (fixes C4).
*/}}
{{- define "scion-hub.fullname" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- $suffix := printf "-%s" $name }}
{{- if and (contains $name .Release.Name) (not (hasSuffix $suffix .Release.Name)) }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $candidate := printf "%s-%s" .Release.Name $name }}
{{- if le (len $candidate) 63 }}
{{- $candidate | trimSuffix "-" }}
{{- else }}
{{- $digest := sha256sum (printf "%s/%s" .Release.Name $name) | trunc 10 }}
{{- printf "%s-%s" ($candidate | trunc 52 | trimSuffix "-") $digest }}
{{- end }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Pre-C4 fullname (chart <= 0.1.0). Called ONLY by NOTES.txt and
scion-hub.clusterRoleNameLegacy so upgrade disclosures can name pre-fix
objects for releases whose fullname moved. DO NOT USE IT TO NAME AN OBJECT.
*/}}
{{- define "scion-hub.fullnameLegacy" -}}
{{- if .Values.fullnameOverride }}
{{- .Values.fullnameOverride | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- $name := default .Chart.Name .Values.nameOverride }}
{{- if contains $name .Release.Name }}
{{- .Release.Name | trunc 63 | trimSuffix "-" }}
{{- else }}
{{- printf "%s-%s" .Release.Name $name | trunc 63 | trimSuffix "-" }}
{{- end }}
{{- end }}
{{- end }}

{{- define "scion-hub.chart" -}}
{{- printf "%s-%s" .Chart.Name .Chart.Version | replace "+" "_" | trunc 63 | trimSuffix "-" }}
{{- end }}

{{- define "scion-hub.labels" -}}
helm.sh/chart: {{ include "scion-hub.chart" . }}
{{ include "scion-hub.selectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/managed-by: {{ .Release.Service }}
app.kubernetes.io/part-of: scion
{{- end }}

{{- /*
CONTRACT: a Terraform-owned NEG Service selects hub pods by exactly these two
labels. Changing the keys or their derivation leaves that Service with no
endpoints and breaks the load balancer without any error here. Pinned by
tests/render-guards.sh ("Deployment selector labels are a contract").
*/}}
{{- define "scion-hub.selectorLabels" -}}
app.kubernetes.io/name: {{ include "scion-hub.name" . }}
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{- define "scion-hub.serviceAccountName" -}}
{{- if .Values.serviceAccount.create }}
{{- default (include "scion-hub.fullname" .) .Values.serviceAccount.name }}
{{- else if .Values.serviceAccount.name }}
{{- .Values.serviceAccount.name }}
{{- else }}
{{- fail "serviceAccount.create is false but serviceAccount.name is empty. The usual Helm fallback here is the namespace's \"default\" ServiceAccount, and this chart will not do that: the RoleBinding grants pods create/delete, pods/exec create and secrets get/list/create/delete, so binding it to \"default\" would hand agent-management authority to every pod in the namespace that does not name a ServiceAccount. Set serviceAccount.name to an existing ServiceAccount, or leave serviceAccount.create true." }}
{{- end }}
{{- end }}

{{/*
Name for the cluster-scoped RBAC pair. Rewritten 2026-08-17 by gd-p3-dev; the
previous version of this comment is quoted below because it is evidence.

WHY THE NAMESPACE IS IN THE NAME. scion-hub.fullname is a function of the
release name only, so two installs of the same release name in different
namespaces - a per-team or per-environment layout, which is normal - would
collide on one cluster-scoped object. Under helm install that is an ownership
error and survivable. Under helm template piped to kubectl apply, or a GitOps
pipeline, there is no ownership check: by the Kubernetes API's documented
behaviour an apply of a ClusterRoleBinding that already exists updates it in
place, so the second release's subject replaces the first's and cluster-wide
pods/exec and secrets authority points at another namespace's ServiceAccount.
NOBODY ON THIS PROJECT HAS RUN THAT SECOND APPLY - it is documented API
behaviour, not our measurement. The COLLISION below is measured.

THE COMMENT THAT USED TO BE HERE ENDED: "Including the namespace makes that
unrepresentable." The line under it was:

    printf "%s-%s-agents" (include "scion-hub.fullname" .) .Release.Namespace | trunc 63 | trimSuffix "-"

TRUNCATION DISCARDS THE NAMESPACE, WHICH IS THE ONLY PART MAKING THE NAME
UNIQUE. The guarantee was never enforced - not prose that fell behind the code,
unenforced from the first commit. Filed as C1 by gd-regmis-rev, graded Critical
by gke-deploy-lead, reproduced at merged main by gd-consumer.

  ns=team-alpha-production   CR and CRB  ...-scion-hub-team-alpha (62)  subject ns=team-alpha-production
  ns=team-alpha-staging      CR and CRB  ...-scion-hub-team-alpha (62)  subject ns=team-alpha-staging

trimSuffix PARTICIPATED IN THE COLLISION rather than breaking it: the cut lands
on a hyphen, the hyphen is removed, and the two names are still identical at 62
characters. A test asserting a 63-character name misses exactly these cases.

WHEN IT COLLIDES, AS A RULE AND NOT AS A THRESHOLD:

    collide  <=>  len(fullname) + 1 + sharedPrefix(ns1+S, ns2+S)  >=  63

        where S is the literal suffix the object's name ends in.

S IS A PARAMETER AND NOT A CONSTANT, even though it has exactly one value here.
S = "-agents" for both cluster-scoped objects in this chart, which is the whole
population: of the seven kinds this chart emits, only ClusterRole and
ClusterRoleBinding are cluster-scoped, and both take their name - and the
binding its roleRef - from this one helper. Namespaced objects cannot collide
ACROSS namespaces, because the namespace scopes them - but read the next
paragraph before taking any comfort from that. A NEW
CLUSTER-SCOPED OBJECT WITH A DIFFERENT SUFFIX NEEDS ITS OWN S AND IS NOT
COVERED BY THE NUMBERS BELOW. The parameter is here because every grid run
today held the suffix constant, so no measurement anyone has taken could have
told us whether it mattered (gd-em, 14:29).

🛑 "NAMESPACED OBJECTS CANNOT COLLIDE" IS TRUE ONLY OF THE ACROSS-NAMESPACE
CASE, AND THE SENTENCE ABOVE USED TO STOP THERE. Qualified 2026-08-17. Two
installs IN ONE NAMESPACE collide on every namespaced object the chart emits
whenever their fullnames agree - which C4 makes reachable with two ordinary
release names, "prod" and "prod-scion-hub". That is not hypothetical here:
Phase 3's session Secret is a namespaced object, both installs render it under
the same name, and the Deployment consumes it by envFrom secretRef, so the
second install's session key silently replaces the first's for BOTH. Upstream's
pkg/hub/signing_key_shared_test.go is explicit that a shared session secret
makes two processes accept each other's tokens. THE SCOPING PROPERTY THAT MAKES
NAMESPACED OBJECTS SAFE IS THE NAMESPACE, AND IT DOES NOTHING WHEN THE NAMESPACE
IS THE SAME.

  AND THERE IS NO BENIGN BRANCH (gd-em, 15:32). The session secret is always
  operator-supplied - the chart fails the render rather than generating one - so
  two colliding installs fall into exactly two cases and both are Critical:

      SAME value      -> ONE SHARED JWT SIGNING KEY -> cross-install token
                         forgery. Silent. No error, no event, no log line.
      DIFFERENT value -> two secrets, one object name -> MUTUAL CLOBBER. Each
                         apply overwrites the other; sessions invalidate on a
                         schedule nobody controls, and the settings Secret and
                         the OAuth client secret go with it.

  ANYONE ARGUING THIS COLLISION IS RARE ENOUGH TO IGNORE MUST ARGUE BOTH
  BRANCHES AWAY, NOT ONE.

THE "-agents" TERM IS LOAD-BEARING AND WAS MISSING FOR MOST OF A DAY. The rule
was first published without it, taking sharedPrefix over the bare namespaces. In
that form it agreed with gd-consumer over 40 rendered cells and with gd-p3-dev
over 360, and it is WRONG: when one namespace is a proper prefix of the other,
the hyphen beginning "-agents" continues the match past the end of the shorter
namespace. gd-regmis-rev found it over 16,994,448 exhaustive cases (2,214
under-predictions, 0 over-predictions) and named one decisive cell; gd-p3-dev
and gd-p3-rev independently rendered it on real helm:

    release 41 x "r",  ns team-alpha  vs  team-alpha-staging
      bare-namespace rule:  51 + 1 + 10 = 62  ->  predicts DISTINCT
      helm:                 ...-scion-hub-team-alpha (62) BOTH  ->  COLLIDES

    the same pair at release length 40 renders DISTINCT, and the two names
    differ in the LAST of their 63 characters: "a" from "-agents" against the
    "s" of "staging". The suffix does the matching; that is the mechanism, in
    rendered bytes rather than in argument.

BECAUSE THE ERROR WAS ALL IN ONE DIRECTION - 0 over-predictions - the corrected
rule only ever GROWS the collision set. Nothing established under the old form
was withdrawn, and neither the severity nor this fix moved when it was
corrected. Recorded because the two grids that missed it were not careless: 400
renders across two rigs, and NOT ONE PAIR IN EITHER had one namespace as a
proper prefix of the other, so no input existed that could make the model say
the other thing. 400 agreements measured the pair set, not the rule.

IT IS A BUCKET, NOT A PAIR (gd-p3-rev). Both statements of the rule take two
namespaces and ask whether those two collide, which is correct arithmetic and
under-describes the object. Every namespace truncating to the same bytes lands
on ONE ClusterRole and ONE ClusterRoleBinding - rendered, at release length 41,
team-alpha and team-alpha-staging and team-alpha-production all produce
...-scion-hub-team-alpha. A reader told "two namespaces can collide" will check
their two namespaces; the question is how many namespaces are in the bucket.

THE FIRST COLLIDING RELEASE-NAME LENGTH IS NOT A PROPERTY OF THIS CHART. It
moves with the namespaces:

    shared prefix 31   platform-team-alpha-production-{east,west}   release length 21
    shared prefix 11   team-alpha-production / team-alpha-staging   release length 41
    shared prefix  5   prod-a / prod-b                              release length 47
    shared prefix  0   a / b                                        release length 52

AND len(fullname) IS NOT len(release): the helm idiom skips appending the chart
name when the release already contains it, so two release names of the same
length can differ by ten characters of fullname and only one of them collides.
scion-hub-prod-eu-01 in platform-team-alpha-production-{east,west} is an
ordinary thing for an operator to type, and it collides.

THERE IS NO RELEASE-NAME-LENGTH FLOOR AT ALL (gd-p3-rev, rendered).
scion-hub.fullname returns fullnameOverride DIRECTLY, so an operator setting it
severs the release-to-fullname relationship: a 31-character fullnameOverride
collides at a ONE-CHARACTER release name across the 31-prefix namespace pair.
Any statement of this defect in terms of release length is therefore a
description of the default naming path only. THIS IS ALSO THE TRAP FOR THE FIX:
gating "does this need a digest" on release-name length would let
fullnameOverride walk straight past the gate. The gate below is
len($readable) > 63 - the truncation actually happening, which is the condition
the defect is made of, and the only one that sees every path into it.

THE FIX, AND WHY THIS ONE. Three options were on the table: (A) raise the 63 cap
to 253, (B) suffix a digest, (C) refuse to render and make the operator shorten
the name. A IS RULED OUT because the 253 is an inference from the word "most" in
the Kubernetes documentation, which does not name ClusterRole, and nobody here
has a cluster to confirm it against. A security fix does not rest on the word
"most". C IS NOT TAKEN because the chart cannot enumerate other releases, so it
can only refuse on TRUNCATION, not on COLLISION - it would refuse installs that
are unique and safe, and above a 46-character namespace it would refuse every
release name there is, leaving those operators no name they could choose.

So B, CONDITIONALLY. When the readable name fits it is emitted BYTE-IDENTICAL to
what this chart has always produced - no existing install is renamed, which is
half of the regression fixture and not a courtesy. Only when it would truncate
is the readable part cut back and a digest appended.

THE DIGEST IS TAKEN OVER A SEPARATOR THAT CANNOT OCCUR IN EITHER INPUT, and that
is deliberate. Hashing the assembled name would inherit its ambiguity: fullname
"a-b" in namespace "c" and fullname "a" in namespace "b-c" both assemble to
"a-b-c-agents". A slash is legal in neither a fullname nor a namespace, so
"fullname/namespace" is injective ON THE PAIR IT IS GIVEN where the assembled
string is not.

  🛑 AND THE PAIR IT IS GIVEN IS NOT THE IDENTITY THAT MATTERS. CORRECTED
  2026-08-17 - the sentence above used to end "injective where the assembled
  string is not", full stop, and that full stop was doing work it had not
  earned.

  The security-relevant identity is (Release.Name, Namespace): two installs are
  two installs because they were installed under different release names or into
  different namespaces. What this digest actually consumes is (fullname,
  Namespace). Those are not the same tuple, and the map between them is not
  injective:

      scion-hub.fullname is MANY-TO-ONE IN THE RELEASE NAME. The helm idiom
      skips appending the chart name when the release already contains it, so
      release "prod" and release "prod-scion-hub" BOTH yield fullname
      "prod-scion-hub". Same fullname, same namespace, same digest input, same
      digest. Filed as C4.

  So the join is injective, the COMPOSITION is not, and injectivity of the last
  step in a pipeline says nothing about the pipeline. A separator argument can
  only ever be as strong as the operands it separates.

  AND THERE ARE THREE STAGES, NOT TWO. I named the derivation and the join and
  stopped one short; gd-consumer measured the third and it is the one this
  helper actually applies:

      1. DERIVATION of each component   <- fullname loses the release name (C4)
      2. THE JOIN                       <- "-" is legal in both operands (C5)
      3. THE LENGTH CAP AFTER THE JOIN  <- trunc 63 discards what survived 1-2

  AN INJECTIVE JOIN DOES NOT MAKE AN INJECTIVE NAME. EVERY STAGE THE IDENTITY
  PASSES THROUGH MUST PRESERVE THE DISTINCTION, AND A FIX AIMED AT ONE STAGE
  TESTS GREEN WHILE ANOTHER STAGE STILL DISCARDS IT.

  Measured, C1's pair with the release length varied, under a corrected
  colon-on-release join: distinct at 40, 45 and 50, and COLLIDING AGAIN AT 53 -
  which is helm's own maximum release name length - because trunc 63 then cuts
  below the point where the two differ. FIXING THE JOIN ONLY MOVES THE LENGTH AT
  WHICH C1 COMES BACK. That is why the digest below is applied at the cap rather
  than the join being merely repaired: stage 3 is where this helper does its
  damage, and a prettier separator alone would leave it there.

  🛑 A NOTE ON THE 63 ITSELF, AND IT IS THE STRONGEST ARGUMENT AGAINST THE FIX
  BELOW, RECORDED HERE RATHER THAN OMITTED. The 63 is a DNS-1123 LABEL bound
  applied to a name that is not a DNS label: ValidateRBACName goes to
  IsValidPathSegmentName, which is why "system:masters" is legal, and gd-p3-rev
  measured 70 characters accepted under apimachinery v0.29.0.

  Put gd-p3-rev's result beside gd-consumer's and they compose into something
  neither states alone. TRUNCATION IS C1'S NECESSARY CONDITION - untruncated,
  the namespace is already in the name and the bucket does not collide at all.
  So:

      A CLASS WHOSE NECESSARY CONDITION IS AN AVOIDABLE IMPLEMENTATION CHOICE
      IS CLOSED BY REMOVING THE CHOICE, NOT BY DISAMBIGUATING ITS MEMBERS.

  Which decomposes the whole problem differently from how this file has been
  treating it, and the two halves have different warrants:

      C1        RAISE THE CAP. Nothing else is needed.
      C4 and C5 a join taking .Release.Name - fullname has already collapsed
                the difference, so joining fullname to anything cannot help.

  AND THE CAP CHANGE IS CONFINED, MEASURED RATHER THAN ASSUMED (gd-consumer).
  Three use sites: rbac-clusterrole.yaml:20 metadata.name,
  rbac-clusterrolebinding.yaml:20 metadata.name and :26 roleRef.name. THE NAME
  IS NEVER A LABEL VALUE - a label value is hard-capped at 63 and would have
  killed the idea outright. Positive control on the search: scion-hub.fullname
  matches 6 files, so the grep had aperture and three sites is a real scope
  rather than a broken query.

  NOT DONE IN THIS COMMIT, AND THE REASON IS NOT THAT IT IS WRONG. The true
  ceiling is unconfirmed - 253 is read off a boundary control flipping at
  253/254, NOT measured against apimachinery - and a security fix does not rest
  on a number nobody has checked, which is the same objection that ruled out
  option A above and it has not weakened. Raising the cap also renames nothing,
  so it does not carry the migration risk the digest does; if the ceiling is
  ever measured, THIS IS THE BETTER FIX FOR C1 AND THIS COMMENT SHOULD BE READ
  AS SAYING SO. Filed, not fixed, and not fixed for a reason that is itself a
  measurement someone can go and take.

  A SECOND, WEAKER LEG OF THE OLD SENTENCE ALSO FAILS AND IS WORTH NAMING
  BECAUSE IT IS THE MORE TEMPTING KIND OF WRONG. It said "both being DNS names".
  The namespace is one. The first operand is a FULLNAME, and via
  fullnameOverride it is an arbitrary operator-supplied string that this chart
  never validates - the API server would reject a slash in it, but the digest is
  computed at RENDER time, before anything validates anything. The premise was
  asserted about the inputs and only ever held of one of them.

WHAT THIS DOES NOT PROMISE, because the comment above this one made an absolute
it could not keep. Distinct identities now produce distinct names UNLESS they
collide in the first 10 hex characters of SHA-256, which is a 40-bit space: not
impossible, and not something this chart can rule out by construction, because
any fixed-length name over unbounded input has collisions by pigeonhole. The
case that would defeat this fix is two identities sharing a truncated readable
prefix; tests/rbac-collision.sh renders exactly that case and shows the digests
diverging.

🛑 WHAT INCLUDING THE NAMESPACE ACTUALLY BUYS. REWRITTEN 2026-08-17. The
sentence here used to read "What is now unrepresentable is a SILENT collision
from truncation alone, which is what C1 was." That is narrower than it sounds
and it was still the wrong shape of claim, so it is replaced by the true one:

    PUTTING THE NAMESPACE IN THE NAME REDUCES THE COLLISION SURFACE. IT DOES
    NOT ELIMINATE IT. THE (fullname, namespace) PAIR IS NOT A SECURITY
    BOUNDARY AND MUST NOT BE RELIED ON AS ONE.

Two collision classes were DECLARED RESIDUALS when the C1 truncation digest
landed; C4 is now closed in scion-hub.fullname and C5 remains open:

  C4  (FIXED in scion-hub.fullname) fullname used to skip "-<name>" whenever
      .Release.Name contained $name, collapsing (R, R-scion-hub) in one
      namespace onto one fullname. scion-hub.fullname now appends "-<name>"
      whenever .Release.Name ends in "-<name>".
  C5  (OPEN) the "-" this helper joins with is LEGAL INSIDE BOTH OPERANDS, so
      the readable branch is an ambiguous concatenation: fullname "a-b" in
      namespace "c" and fullname "a" in namespace "b-c" both render
      "a-b-c-agents".

🔴 C5 DOES NOT TRUNCATE, AND THIS HELPER'S DIGEST IS GATED ON TRUNCATION. The
gate is len($readable) > 63. C5 renders at ordinary lengths - C5's example is
33 bytes against a bound of 63 - so the digest branch never executes on its
inputs and the identical names are emitted unchanged. Do not read a green
tests/rbac-collision.sh as "all cluster-scoped collisions are handled"; arm (q)
PINS C5 AS PRESENT and goes red when it is fixed.

What this commit does close is the class needing a LONG name: a silent collision
arising FROM TRUNCATION, which is what C1 was. That is one class of three.

THE PRIOR VERSION OF THE PARAGRAPH BELOW ALSO UNDERSTATED ITS OWN SUBJECT and is
corrected rather than deleted, because the understatement is the instructive
part. It read: "fullnameOverride can reach the 'a-b'/'c' versus 'a'/'b-c'
ambiguity in the readable branch [...] It needs fullnameOverride set to a
colliding shape." IT NEEDS NOTHING OF THE KIND. Fullname "a-b" is what release
"a-b" produces by default. The precondition named was a sufficient one presented
as a necessary one, which turned a defect reachable by typing an ordinary
hyphenated release name into one requiring a deliberate override - and a reader
triaging their own install against that sentence would have cleared themselves.
A PRECONDITION THAT IS ONLY SUFFICIENT, WRITTEN AS THOUGH IT WERE NECESSARY, IS
AN UNDER-REPORT OF SEVERITY DRESSED AS A DETAIL.

THE DIGEST IS PART OF THE INTERFACE, NOT AN IMPLEMENTATION DETAIL. Pinned here
and in tests/rbac-collision.sh:

    algorithm  sha256sum, first 10 hex characters
    input      printf "%s/%s" <fullname> <.Release.Namespace>, UNTRUNCATED
    layout     printf "%s-%s" (<readable> | trunc 52 | trimSuffix "-") <digest>

CHANGING EITHER THE INPUT OR THE ALGORITHM RENAMES EVERY AFFECTED INSTALL AND
ORPHANS A SECOND CLUSTER-SCOPED OBJECT - and silently, because the operator read
the NOTES disclosure once and will not expect it twice. The fixture asserts one
specific rendered name, so such a change is a red test rather than a second
incident. If you are here because that test is red: you have not broken a test,
you have proposed a migration.

    release platform-hub-production-release in namespace team-alpha-production
      -> platform-hub-production-release-scion-hub-team-alpha-aa14af2e08

The input is UNTRUNCATED on purpose: it is the full identity, so two installs
whose readable parts truncate to the same 52 bytes still differ in the digest.
That is what makes the fix work at all, and it is why the digest cannot be taken
over the already-truncated string.
*/}}
{{- define "scion-hub.clusterRoleName" -}}
{{- $full := include "scion-hub.fullname" . -}}
{{- $readable := printf "%s-%s-agents" $full .Release.Namespace -}}
{{- if le (len $readable) 63 -}}
{{- $readable -}}
{{- else -}}
{{- $digest := sha256sum (printf "%s/%s" $full .Release.Namespace) | trunc 10 -}}
{{- printf "%s-%s" ($readable | trunc 52 | trimSuffix "-") $digest -}}
{{- end -}}
{{- end }}

{{/*
THE PRE-FIX NAME. This is the C1 defect, preserved deliberately and called by
exactly one thing: the orphan disclosure in NOTES.txt. DO NOT USE IT TO NAME AN
OBJECT.

It exists because the fix does not remediate anyone who already has the defect -
it only stops new ones. An install that was colliding gets a NEW cluster-scoped
name on upgrade, and under the template-piped-to-apply path there is nothing to
delete the object under the OLD name, which keeps its cluster-wide secrets and
pods/exec grant pointed at whichever ServiceAccount applied last. To tell the
operator which object to look at, NOTES has to be able to NAME it, and the name
is only computable with the algorithm that produced it. Replacing the helper in
place would leave NOTES able to say no more than "a previous object may remain",
which is information rather than an instruction (gd-consumer, 14:22).

WHEN THIS CAN BE DELETED: when no supported upgrade path starts from a chart
version at or before 0.1.0. Delete the NOTES block with it, not before.
*/}}
{{- define "scion-hub.clusterRoleNameLegacy" -}}
{{- printf "%s-%s-agents" (include "scion-hub.fullnameLegacy" .) .Release.Namespace | trunc 63 | trimSuffix "-" -}}
{{- end }}

{{/*
The hub ID, emitted verbatim.

There is deliberately no generator, no default and no derivation here. The value
the operator supplied is the value that is rendered: nothing is appended,
trimmed, hashed or substituted, and nothing in this chart may make the hub ID a
function of anything Helm recomputes between renders - not the release revision,
not the release name, not a random or UUID generator, not the pod hostname. Two
renders that differ only in release revision must produce a byte-identical hub
ID, and CI greps this chart for the generator functions by name, so do not
reintroduce one even in a comment.
*/}}
{{- define "scion-hub.hubId" -}}
{{- $id := required "hub.hubId is required: set it to an explicit, stable hub ID. The chart never generates one - without an explicit value the hub derives its ID from its hostname, which is random per pod." .Values.hub.hubId | toString }}
{{- if ne $id (trim $id) }}
{{- fail "hub.hubId must not have leading or trailing whitespace: the value is used verbatim." }}
{{- end }}
{{- $id }}
{{- end }}

{{/* Namespace agent pods are created in, and the namespace RBAC is scoped to. */}}
{{- define "scion-hub.agentNamespace" -}}
{{- $rbacNs := .Values.rbac.agentNamespace | default "" }}
{{- $runtimeNs := .Values.runtime.namespace | default "" }}
{{- if and $rbacNs $runtimeNs (ne $rbacNs $runtimeNs) }}
{{- fail (printf "rbac.agentNamespace (%s) and runtime.namespace (%s) disagree. They name the same namespace; set one, or set both to the same value." $rbacNs $runtimeNs) }}
{{- end }}
{{- coalesce $rbacNs $runtimeNs .Release.Namespace }}
{{- end }}

{{/*
Validate hub.securityContext once for every caller (pod securityContext,
container securityContext, and scion-hub.nfsWorkspace) so schema-skipped renders
and standalone template renders enforce the same non-root invariants.

runAsUser may be null/omitted (the default, so kubelet evaluates runAsNonRoot
against the image's own USER directive) or an integer >= 1. runAsGroup is
required and must be an integer >= 1. Zero is rejected here as well as in
values.schema.json, so relaxing or skipping the schema cannot reopen the hole.
THE TWO ZEROES ARE REFUSED FOR DIFFERENT REASONS AND ONLY ONE OF THEM BITES
TODAY; the fail messages below say which is which rather than sharing one
justification.

Returns a YAML map:
  hasUid:       bool  - true iff hub.securityContext.runAsUser was explicitly set
  uid:          int   - explicit runAsUser when hasUid is true (0 otherwise)
  effectiveUid: int   - explicit runAsUser when set, or 1000 matching hub-gke's USER 1000:1000
  gid:          int   - validated hub.securityContext.runAsGroup (>= 1)
*/}}
{{- define "scion-hub.validatedSecurityContext" -}}
{{- $rawSc := .Values.hub.securityContext }}
{{- if kindIs "invalid" $rawSc }}
{{- $rawSc = dict }}
{{- end }}
{{- if not (kindIs "map" $rawSc) }}
{{- fail (printf "hub.securityContext must be a mapping, got %s." (include "scion-hub.diagValue" $rawSc)) }}
{{- end }}
{{- $sc := $rawSc }}
{{- $hasUid := and (hasKey $sc "runAsUser") (not (kindIs "invalid" $sc.runAsUser)) }}
{{- $uid := 0 }}
{{- $effectiveUid := 1000 }}
{{- if $hasUid }}
{{- if not (or (kindIs "int" $sc.runAsUser) (kindIs "int64" $sc.runAsUser) (kindIs "float64" $sc.runAsUser)) }}
{{- fail (printf "hub.securityContext.runAsUser must be an integer >= 1 or null, got %s." (include "scion-hub.diagValue" $sc.runAsUser)) }}
{{- end }}
{{- $uid = int $sc.runAsUser }}
{{- if ne (float64 $sc.runAsUser) (float64 $uid) }}
{{- fail (printf "hub.securityContext.runAsUser must be an integer >= 1 or null, got %s." (include "scion-hub.diagValue" $sc.runAsUser)) }}
{{- end }}
{{- if eq $uid 0 }}
{{- fail "hub.securityContext.runAsUser may not be 0: the hub always runs with runAsNonRoot, so uid 0 would fail pod admission rather than grant root." }}
{{- end }}
{{- if lt $uid 0 }}
{{- fail (printf "hub.securityContext.runAsUser must be >= 1, got %d." $uid) }}
{{- end }}
{{- if gt $uid 2147483647 }}
{{- fail (printf "hub.securityContext.runAsUser must be <= 2147483647, got %d." $uid) }}
{{- end }}
{{- $effectiveUid = $uid }}
{{- end }}
{{- $hasGid := and (hasKey $sc "runAsGroup") (not (kindIs "invalid" $sc.runAsGroup)) }}
{{- if not $hasGid }}
{{- fail "hub.securityContext.runAsGroup is required and must be an integer >= 1." }}
{{- end }}
{{- if not (or (kindIs "int" $sc.runAsGroup) (kindIs "int64" $sc.runAsGroup) (kindIs "float64" $sc.runAsGroup)) }}
{{- fail (printf "hub.securityContext.runAsGroup must be an integer >= 1, got %s." (include "scion-hub.diagValue" $sc.runAsGroup)) }}
{{- end }}
{{- $gid := int $sc.runAsGroup }}
{{- if ne (float64 $sc.runAsGroup) (float64 $gid) }}
{{- fail (printf "hub.securityContext.runAsGroup must be an integer >= 1, got %s." (include "scion-hub.diagValue" $sc.runAsGroup)) }}
{{- end }}
{{- if eq $gid 0 }}
{{- fail "hub.securityContext.runAsGroup may not be 0: that makes the hub's primary group root. Once workspaceStorage.nfs mounts the workspace share, files the hub writes there would land as group 0 and be unwritable by agents running as gid 1000. It is refused even without a share because the value outlives the release: a 0 set now stays in the values file through the upgrade that enables the share, and would then surface as unwritable agent workspaces days later instead of as this message." }}
{{- end }}
{{- if lt $gid 0 }}
{{- fail (printf "hub.securityContext.runAsGroup must be >= 1, got %d." $gid) }}
{{- end }}
{{- if gt $gid 2147483647 }}
{{- fail (printf "hub.securityContext.runAsGroup must be <= 2147483647, got %d." $gid) }}
{{- end }}
{{- $out := dict "hasUid" $hasUid "uid" $uid "effectiveUid" $effectiveUid "gid" $gid }}
{{- toYaml $out }}
{{- end }}

{{/*
Pod-level identity fields of the security context.

runAsNonRoot is a literal true. It is not read from a value, there is no knob
for it, and hub.securityContext rejects unknown properties so it cannot be
reintroduced as an override. The point is not hardening in the abstract: the
artifact this project publishes under the name "scion-hub-dev" (formerly
"scion-hub") runs as root, and an operator who reasons from the artifact name
will eventually point the chart at it. With a loose security context that image
runs as root, and once workspaceStorage.nfs mounts a shared workspace it writes
root-owned files into a share that agents running as uid 1000 cannot write - a
failure that surfaces days later and looks like a storage problem.

runAsUser is OMITTED BY DEFAULT (hub.securityContext.runAsUser: null) on
purpose. In Kubernetes, runAsNonRoot: true only rejects a USER root / unset
USER image with CreateContainerConfigError when runAsUser is not explicitly set
to a non-zero UID; setting runAsUser: 1000 causes kubelet to override USER root
to UID 1000 and start the wrong image instead of rejecting it at admission.

POD-LEVEL runAsGroup IS ALSO OMITTED WHEN runAsUser IS NULL, ON PURPOSE.
containerd rejects pod sandbox creation with
  "failed to generate user string: user group \"1000\" is specified without user"
whenever a pod-level securityContext sets runAsGroup without runAsUser, which
stalls every pod (root and non-root alike) in ContainerCreating before kubelet
ever evaluates runAsNonRoot. Every container in this chart sets runAsGroup
directly via scion-hub.nonRootSecurityContext, so container-level runAsGroup
still enforces the configured primary GID on hub, relay, and cloud-sql-proxy
without blocking sandbox creation. When hub.securityContext.runAsUser IS
explicitly set, both runAsUser and runAsGroup are rendered at pod and container
level.
*/}}
{{- define "scion-hub.nonRootPodSecurityContext" -}}
{{- $sc := include "scion-hub.validatedSecurityContext" . | fromYaml -}}
runAsNonRoot: true
{{- if $sc.hasUid }}
runAsUser: {{ int $sc.uid }}
runAsGroup: {{ int $sc.gid }}
{{- end }}
{{- end }}

{{/*
Container-level identity fields of the security context (hub, relay, and
cloud-sql-proxy containers).

Always sets runAsNonRoot: true and runAsGroup from hub.securityContext.runAsGroup.
Omits runAsUser when hub.securityContext.runAsUser is null (the default) so
kubelet validates each container image's own USER directive against runAsNonRoot
and rejects root images with CreateContainerConfigError.
*/}}
{{- define "scion-hub.nonRootSecurityContext" -}}
{{- $sc := include "scion-hub.validatedSecurityContext" . | fromYaml -}}
runAsNonRoot: true
{{- if $sc.hasUid }}
runAsUser: {{ int $sc.uid }}
{{- end }}
runAsGroup: {{ int $sc.gid }}
{{- end }}

{{/*
Validates RBAC values unconditionally, including when rbac.create is false so
neither the template-layer boolean checks nor the inert-flag refusal can be
silenced by disabling Role rendering.
*/}}
{{- define "scion-hub.assertRbac" -}}
{{- $rbac := .Values.rbac | default (dict) }}
{{- $runtime := .Values.runtime | default (dict) }}
{{- if hasKey $rbac "create" }}
{{- if not (kindIs "bool" $rbac.create) }}
{{- fail (printf "rbac.create is %s; it must be a boolean (true or false)." (include "scion-hub.diagValue" $rbac.create)) }}
{{- end }}
{{- end }}
{{- if hasKey $runtime "listAllNamespaces" }}
{{- if not (kindIs "bool" $runtime.listAllNamespaces) }}
{{- fail (printf "runtime.listAllNamespaces is %s; it must be a boolean (true or false)." (include "scion-hub.diagValue" $runtime.listAllNamespaces)) }}
{{- end }}
{{- end }}
{{- if hasKey $rbac "createServiceAccounts" }}
{{- if not (kindIs "bool" $rbac.createServiceAccounts) }}
{{- fail (printf "rbac.createServiceAccounts is %s; it must be a boolean (true or false)." (include "scion-hub.diagValue" $rbac.createServiceAccounts)) }}
{{- end }}
{{- if and $rbac.createServiceAccounts (not $rbac.create) }}
{{- fail "rbac.createServiceAccounts is true while rbac.create is false: the chart renders no Role or ClusterRole when rbac.create is false, so ServiceAccount creation RBAC would reach nothing. Set rbac.create=true, or leave rbac.createServiceAccounts=false and grant create on serviceaccounts on your external Role." }}
{{- end }}
{{- if and $rbac.createServiceAccounts $runtime.listAllNamespaces }}
{{- fail "rbac.createServiceAccounts is true while runtime.listAllNamespaces is true: granting cluster-wide create on serviceaccounts across all namespaces is refused. Scope the hub to a dedicated agent namespace (runtime.listAllNamespaces=false) or leave rbac.createServiceAccounts=false." }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Permissions the hub needs to run agent pods. One definition, shared by the
namespaced Role and the ClusterRole, so the two cannot drift.

persistentvolumeclaims is load-bearing: on the local workspace backend the hub
creates a ReadWriteMany PVC per shared directory, and every project gets one by
default. Without these verbs that path fails with a permission error.

serviceaccounts grants read-only get/list by default for broker heartbeat
annotation discovery (pkg/k8s/serviceaccount_discovery.go) and resolved
identity reporting (pkg/runtime/k8s_identity.go). create is opt-in via
rbac.createServiceAccounts for brokers with create_service_accounts: true
(pkg/k8s/serviceaccount_create.go never updates, patches, or deletes existing
ServiceAccounts).

secretproviderclasses (secrets-store.csi.x-k8s.io) is gated on runtime.gke:
when true (default), GKEMode creates/lists/gets/deletes per-agent
SecretProviderClass objects; when false, resolved secrets use Kubernetes
Secrets instead and the CRD rule is omitted.
*/}}
{{- define "scion-hub.rbacRules" -}}
{{- /*
Run assertConfigSource first so config.existingSecret + non-boolean runtime.gke
under --skip-schema-validation always fails with the config-source refusal
regardless of Helm's template evaluation order.
*/}}
{{- include "scion-hub.assertConfigSource" . }}
{{- include "scion-hub.assertRbac" . }}
{{- $runtime := .Values.runtime | default (dict) }}
{{- $gke := true }}
{{- if hasKey $runtime "gke" }}
{{- if not (kindIs "bool" $runtime.gke) }}
{{- fail (printf "runtime.gke is %s; it must be a boolean (true or false)." (include "scion-hub.diagValue" $runtime.gke)) }}
{{- end }}
{{- $gke = $runtime.gke }}
{{- end }}
{{- $rbac := .Values.rbac | default (dict) }}
{{- $createSA := false }}
{{- if hasKey $rbac "createServiceAccounts" }}
{{- $createSA = $rbac.createServiceAccounts }}
{{- end -}}
- apiGroups: [""]
  resources: ["pods"]
  verbs: ["get", "list", "watch", "create", "delete"]
- apiGroups: [""]
  resources: ["pods/exec"]
  verbs: ["create"]
- apiGroups: [""]
  resources: ["pods/log"]
  verbs: ["get"]
- apiGroups: [""]
  resources: ["persistentvolumeclaims"]
  verbs: ["create", "get", "list", "delete"]
- apiGroups: [""]
  resources: ["secrets"]
  verbs: ["get", "list", "create", "delete"]
- apiGroups: [""]
  resources: ["events"]
  verbs: ["get", "list", "watch"]
- apiGroups: [""]
  resources: ["serviceaccounts"]
  verbs: {{ if $createSA }}["get", "list", "create"]{{ else }}["get", "list"]{{ end }}
{{- if $gke }}
- apiGroups: ["secrets-store.csi.x-k8s.io"]
  resources: ["secretproviderclasses"]
  verbs: ["get", "list", "create", "delete"]
{{- end }}
{{- end }}

{{/*
Container image reference. digest wins; tag defaults to the chart appVersion.

image.repository is required HERE as well as in the schema, and the second layer
is the point. With the schema layer removed - deleted, or skipped with
helm template --skip-schema-validation, which is a real flag - an empty
repository used to render

    image: ":ci"

which is a well-formed manifest. It passes helm template, and it passes
kubeconform -strict at 5 valid, 0 skipped, so BOTH of this chart's static gates
report green on a reference that cannot resolve. The failure arrives at pod
creation as an invalid-reference error naming neither the chart, the value, nor
the schema, and the operator starts debugging a registry problem they do not
have.

hub.hubId already had this second layer. This one did not, and the difference was
invisible to a test that asserted only that a bad value was rejected - the schema
answered first every time, so the missing layer behind it could not be seen. Both
layers are now asserted separately in the guard table.
*/}}
{{- define "scion-hub.image" -}}
{{- $repository := required "image.repository is required: set it to a hub image built from the root Dockerfile with --target hub-gke (image-build/cloudbuild-hub-gke.yaml builds and pushes it as scion-hub-gke). The chart has no default and cannot have one - it has no canonical registry to point at, and the published artifact named scion-hub-dev (formerly scion-hub) is NOT it: it runs as root (the USER root directive in image-build/hub/Dockerfile), which this chart's runAsNonRoot refuses, and it is built with -tags no_embed_web (the go build step in image-build/scion-base/Dockerfile), so --enable-web has nothing to serve." .Values.image.repository }}
{{- if and .Values.image.tag .Values.image.digest }}
{{- fail "image.tag and image.digest are mutually exclusive: set image.digest (preferred) or image.tag, not both." }}
{{- end }}
{{- if .Values.image.digest }}
{{- printf "%s@%s" $repository .Values.image.digest }}
{{- else }}
{{- printf "%s:%s" $repository (default .Chart.AppVersion .Values.image.tag) }}
{{- end }}
{{- end }}

{{/*
The startup budget, asserted as a DURATION rather than as a threshold count.

periodSeconds x failureThreshold is the time the hub gets to become ready before
the kubelet starts killing it. The schema pins each factor separately and cannot
pin the product, so both of these passed with the schema fully active:

  probes.startup.periodSeconds=1   -> 60 x 1s  = 60s, not 300s
  probes.startup.enabled=false     -> no startupProbe at all

Both rendered clean and passed kubeconform -strict, while the schema's own
description stated the safety property as though it were enforced. A guard whose
stated contract is wider than what it enforces is worse than no guard, because it
stops the reader thinking: an operator lowering periodSeconds for faster
readiness detection reads "at least 60", sees failureThreshold: 60 untouched, and
has cut the first-boot budget by 80% with nothing to tell them.

WHY 300 SECONDS. THE HARM HAS TWO HALVES AND ONLY ONE OF THEM IS PRESENT-TENSE ON
THIS CHART. Each is written in its own tense, because an earlier version of this
paragraph gave the Cloud SQL half as the live justification and the round-4
axis-(d) sweep caught it: the number was being defended by a mechanism this chart
never reaches.

  PRESENT TENSE, ON THIS CHART, TODAY - THE ORDERED SEQUENCE. First boot runs a
  sequence of schema and data migration steps before the listener binds, and a
  kill lands BETWEEN two of them. "Partially applied" is not an inference from the
  word migration: CompositeStore.Migrate (pkg/store/entadapter/composite.go)
  is a null-scope_id backfill, a dedup, entc.AutoMigrate, an allowlist-to-invited
  data migration, a verification-status backfill and a seed, with in-source
  comments on its backfill and dedup steps stating that the order matters and why. The
  retry then starts from a different state than the attempt before it, and the
  failure stops being reproducible. THIS HALF RUNS ON SQLITE: migrateStore
  (cmd/server_foreground.go) delegates to CompositeStore.MigrateWithSchemaLock
  (pkg/store/entadapter/migrate_lock.go), which calls Migrate directly for every
  dialect that is not postgres, and this chart's driver IS sqlite - it renders no
  --db, so the sqlite default in DefaultGlobalConfig (pkg/config/hub_config.go)
  stands.

  THE CLOUD SQL PHASE, NOT THIS ONE - THE BLOCKING LOCK. pg_advisory_lock is not
  taken here and cannot be. The postgres branch of MigrateWithSchemaLock is its only
  caller, pkg/provision/provision.go's Locker is documented as "on SQLite it's a
  no-op (single-writer serializes already)", and MigrateWithSchemaLock's own doc
  comment says the same thing from the other side. When the Cloud SQL values land the lock becomes
  real, the wait becomes unbounded in the way a lock is unbounded, and 300s stops
  being a margin and starts being a bound. RE-DERIVE IT THERE.

  This is the same treatment updateStrategyType gets below, for the same reason: a
  harm that arrives with a later phase is written in that phase's tense, or it is
  read as a present-tense claim and audited as false.

SO WHAT IS THE 300 ITSELF? A MARGIN, NOT A MEASUREMENT, and it says so rather than
being left to look like one. Nothing in this tree derives 300s from a timed SQLite
migration, and on an empty SQLite database the sequence above is fast. The number
is sized for the case the chart is being built toward - a first boot against a
cold Cloud SQL instance, behind that lock - and it costs the SQLite case nothing,
because a healthy hub passes the startup probe on the first or second check and
never approaches the budget. What the guard buys today is that nobody shrinks the
budget quietly while the phases that will need it are still being added.

DISABLING THE STARTUP PROBE IS PERMITTED ONLY WHILE THE LIVENESS PROBE IS OFF,
which is a real distinction and not a loophole. A startup probe's job is to hold
the liveness probe off until the container is up. With liveness disabled - the
default - nothing can kill the pod during the migration; readiness simply stays
false and the pod stays out of the Service, which is correct. With liveness
enabled and no startup probe, the liveness probe begins immediately and kills the
hub mid-migration, which is the exact failure the budget exists to prevent.
*/}}
{{- define "scion-hub.assertStartupBudget" -}}
{{- $startup := .Values.probes.startup }}
{{- $liveness := .Values.probes.liveness }}
{{- if $startup.enabled }}
{{- $budget := mul (int $startup.periodSeconds) (int $startup.failureThreshold) }}
{{- if lt $budget 300 }}
{{- fail (printf "the startup budget is too short: probes.startup.periodSeconds (%d) x probes.startup.failureThreshold (%d) = %ds, and the minimum is 300s. The budget is the PRODUCT, so raising one factor or the other is equally valid - the schema can only bound each separately, which is why this is checked here. First boot runs an ordered sequence of schema and data migration steps before the listener binds (CompositeStore.Migrate), so a pod killed part-way through leaves a partially applied migration and the retry starts from a different state than this attempt did. The 300s itself is a margin rather than a measurement: it is sized for a first boot against Cloud SQL behind the schema-migration advisory lock, which a later phase adds. On this chart's SQLite default a healthy hub is ready long before the budget matters, so shortening it buys nothing and removes the margin." (int $startup.periodSeconds) (int $startup.failureThreshold) (int $budget)) }}
{{- end }}
{{- else if $liveness.enabled }}
{{- fail "probes.startup.enabled is false while probes.liveness.enabled is true. The startup probe is what holds the liveness probe off until the hub is up, so this combination points a killing probe at a hub that is still running its first-boot schema migration. Either leave the startup probe enabled, or disable the liveness probe - with liveness off, no probe can kill the pod and readiness simply stays false until the migration finishes." }}
{{- end }}
{{- end }}

{{/*
Deployment update strategy: Recreate at one replica, RollingUpdate above it.

A DEFAULT MAY ENCODE A PREFERENCE; A REFUSAL MUST ENCODE A HARM. This helper is
the record of that distinction, because it briefly got it wrong.

The default is a preference and owes nobody a justification: at one replica
Recreate is the simpler upgrade, and it is what VALIDATION.md scenario 20 is
written against (a short outage, with PTY sessions, port tunnels and in-memory
presence lost). An operator who would rather keep those across an upgrade sets
RollingUpdate and accepts a window with two pods. That is an ordinary Kubernetes
trade and the chart takes no position on it.

There WAS a fail here refusing explicit RollingUpdate at replicaCount 1, added
during round-2 review and removed in round 3. It is worth knowing why, because
the mechanism was sound and only the justification was invented:

  - THE SUBJECT IS WHAT THIS CHART RENDERS, NOT WHAT THE PROJECT IS BUILDING
    TOWARD. Every wrong answer below came from substituting the second for the
    first. What it renders by default: an emptyDir at the hub's state
    directory, a read-only settings.yaml projected into it, and no --db on argv.
    Both volumes are pod-local and one of them cannot be written, so replicas
    share no mutable volume. workspaceStorage.nfs adds one - the NFS share -
    and the "stated harm" bullet below says what that changes and what it
    does not.
  - isHADeployment IS TRUE HERE AND WAS FALSE AT PHASE 0, BY TWO INDEPENDENT
    ROUTES. This bullet used to say the chart mounted no volumes and that
    isHADeployment (cmd/server_foreground.go) was false at every replica
    count. Both halves were true while the chart rendered no settings file. Now
    a rendered server.database.driver of postgres satisfies its postgres-driver test,
    and server.storage.provider gcs together with server.auth.mode proxy
    satisfies its gcs-plus-proxy test. GKE does not set K_SERVICE, but hub.extraEnv can
    and it renders - measured - so that route is reachable from this chart too,
    and scion-hub.haRoutes transcribes all three rather than two.
    hostedHAGuardsRequired is therefore satisfied and
    the hosted HA preflight DOES run - which is why this chart renders the five
    Block-1 keys in both auth modes rather than leaving them to the hub.
  - The stated harm - "two hubs writing the same RWX workspace share" - is not
    a thing this chart produces BY DEFAULT: with workspaceStorage.nfs disabled
    there is no shared volume and no workspace_storage section, nothing two
    pods can both write. With it enabled, every replica mounts the same NFS
    export and the hub renders server.project_storage, so two pods - the two
    replicas of a RollingUpdate included - CAN write the same share. That is the
    case the next bullet anticipated, and the answer there still holds:
    concurrency on the share is the hub's to coordinate (Postgres advisory
    locks), not this chart's, and a refusal here would still need a harm found
    in that tree. Nothing found so far is specific to replicaCount 1.
  - The replacement harm - "the upgrade transiently enters HA mode" - has to be
    stated more carefully than it was. HA DETECTION is on, at one replica and at
    ten, so "it is off" is no longer the answer. The answer is that entering the
    hub's HA mode costs nothing here, because every consequence of it is about
    shared mutable state and there is none to share. The refusal was wrong for
    the reason above, not for this one.
  - LATER PHASES CHANGE THIS AGAIN, WHICH IS WHY IT IS WRITTEN DOWN RATHER THAN
    LEFT AS AN ABSENCE. Cloud SQL supplies the database URL behind the postgres
    driver this chart already renders; workspaceStorage.nfs lands the RWX
    volume.
    Concurrency correctness becomes a live question at that point, and it is
    answered there by the hub and the provisioner, not by this chart: the hub
    start claim (ClaimAgentStart), which admits one start of an agent at a
    time across replicas; the .scion-provision.lock file lock
    (acquireProvisionLock in pkg/provision), which serializes workspace
    provisioning on the shared volume; and the blocking pg_advisory_lock on
    store.LockSchemaMigration taken by migrateStore. If a refusal is ever warranted here, it will be warranted
    then, and it will need a harm found in that tree.
    CITED BY SYMBOL, NOT BY OFFSET, AND THE REASON IS THAT BOTH OFFSETS THIS
    PARAGRAPH ORIGINALLY CARRIED HAD ALREADY EXPIRED. It said provision.go
    :109-116, which is now :110-117; and server_foreground.go:1168-1200 for
    migrateStore, which is not close - migrateStore begins at :1226 and takes
    the lock at :1241, while :1168-1200 is the database/sql driver-open switch.
    Only the first was reported. The second was found by checking the citation
    that had not been questioned, which is the general lesson: A STALE LINE
    NUMBER IS EVIDENCE ABOUT THE OTHER LINE NUMBERS BESIDE IT, because they
    aged in the same tree at the same rate. A grep for the symbol survives the
    next refactor; a range does not.
  - And no third candidate can rescue it, without anyone having to look for
    one. The refusal triggered only when replicaCount <= 1. Any harm from
    CONCURRENCY is strictly worse at two replicas - permanent instead of
    bounded by one startup - and the chart accepts two replicas without a word.
    A refusal whose trigger is "only one replica" cannot be discriminating on
    concurrency, whatever the harm turns out to be.
  - On the one axis where concurrency IS documented to cost something - more
    than one replica breaks the web terminal and exec for (N-1)/N of requests,
    see replicaCount in values.yaml - the refusal was backwards: it forced
    Recreate, which loses every session with certainty.

The shape that found it is still a good heuristic and it is still worth running:
an enum on one field, a minimum on another, and the property about the pair. It
is how probes.startup's budget was found, and that one was real. But the shape
tells you where to LOOK. The harm has to be found in source before anything is
refused, and that is the half all three of us skipped here. Recorded in
verification/p0-product-invariant-sweep.md as a benign shape-match, next to the
instance that was not.
*/}}
{{- define "scion-hub.updateStrategyType" -}}
{{- $explicit := (.Values.updateStrategy | default dict).type | default "" }}
{{- if $explicit }}
{{- $explicit }}
{{- else if gt (int .Values.replicaCount) 1 }}
{{- "RollingUpdate" }}
{{- else }}
{{- "Recreate" }}
{{- end }}
{{- end }}

{{/*
Assert that a flag or variable NAME does not announce credential material.

Call as:
  {{- include "scion-hub.assertNoCredentialName" (dict "name" $n "source" "hub.args flag") }}

THIS IS NOT REDUNDANT WITH THE VALUE CHECK BELOW, and the next person to read
both will suspect that it is. It is not, for one reason: a credential value is
not distinguishable by inspection. --admin-token=hunter2 is caught here and
cannot be caught there, because "hunter2" has no shape - no scheme, no prefix,
nothing to match on. It is an ordinary word. The value axis reads what the value
looks like; the name axis reads what the operator called it, and when the value
is unremarkable the name is the only signal left.

This is not hypothetical. An earlier revision of this guard dropped the name
axis in favour of value shapes, on the reasoning that names are what produce
false positives. That regressed exactly this case, and it did so while looking
like a security improvement. Do not remove either axis.

The rule is position, not substring, and the distinction is the whole reason this
is not a naive contains-check. A credential noun at the END of a flag name says
what the value IS: --admin-token, --api-key, --session-secret, --gh-pat. The same
noun at the START says what the flag is ABOUT, and the value is then a duration,
a count or a project name: --token-ttl, --secret-manager-project. A plural is
also about, not is: --max-tokens is a limit.

So this matches a credential noun only as a whole trailing segment, or as the
entire name. Substring matching was tried first and rejected: it fired on
--max-tokens, --token-ttl and --secret-manager-project, and because hub.args is
append-only with no override, a false positive there is unusable rather than
merely annoying.

THE SEGMENT SEPARATOR IS THE HYPHEN, AND A CALLER WHOSE NAMES USE ANY OTHER
SEPARATOR MUST TRANSLATE BEFORE CALLING. That is argv semantics and it is
deliberate; it is also a trap, because environment variable names separate with
underscores. Passed SESSION_SECRET unchanged, the pattern above matches nothing:
it needs a hyphen or start-of-string before "secret", and "session_secret"
offers neither. The guard would render, appear in the diff, read as applied, and
catch precisely the value it was added for. A reviewer asking "is this guard
correct" finds a correct guard; the question that finds this is "is it reachable
in the state it guards against".

So the underscore check below is not input validation, it is the reachability
check, and it fails loudly rather than letting the caller proceed with an inert
guard. Translate at the call site - "_" to "-" - and call this unchanged. The
alternative, widening the class to (^|[-_]), was rejected: the hyphen rule is
correct for argv, and the caller with the other convention is the one that
should adapt. Do one or the other, never both.

An underscore in a flag name is also a real error on the argv path: no flag on
`server start` uses one, so pflag would reject it and the hub would crash-loop.
Failing here says so at render time.
*/}}
{{- define "scion-hub.assertNoCredentialName" -}}
{{- $raw := toString .name }}
{{- $n := lower $raw }}
{{- if contains "_" $n }}
{{- fail (printf "%s %q contains an underscore, and this check separates segments on the hyphen. Translate \"_\" to \"-\" before calling (environment variable names need this; flag names do not, and no flag on `server start` has an underscore). Called with the name as-is, the check matches nothing and silently protects nothing." .source $n) }}
{{- end }}
{{- /*
   NORMALISE THE SEPARATOR BEFORE MATCHING. The word list below is NOT the part
   that was wrong, and lengthening it would have been the same defect with more
   entries. What was wrong is that the match was anchored to ONE separator
   convention, the hyphen, so every one of these walked straight through while
   the list already contained the exact word that should have caught it:

       --admin.token=                 --adminToken=
       --spring.datasource.password=  --admin:token=

   THE PROTECTION WAS ANTI-CORRELATED WITH THE CONVENTION. A Java or Spring
   operator, whose flags are dotted by habit, got no guard at all -- and dotted
   flag names are where `password` most often appears in the wild.

   So: split camelCase, then collapse any run of non-alphanumerics to a hyphen,
   then match. Two passes for the camel, because ([a-z0-9])([A-Z]) alone leaves
   APIKey intact and it must become api-key.

   THE UNDERSCORE IS DELIBERATELY NOT NORMALISED HERE, and the line is
   principled rather than historical: normalise the separators that are LEGAL on
   argv, hard-fail the one that is not. pflag rejects an underscore in a flag
   name, so --pod_namespace is a crash-loop at render time whether or not it
   names a credential, and turning it into a hyphen would convert a certain
   failure into a silent pass. That check stays above, and stays first.

   The trailing-word anchor is load-bearing and survives untouched. A flag named
   for a credential CARRIES one; a flag named ABOUT one does not. --token-ttl,
   --max-tokens, --password-min-length and --secret-manager-project are all
   accepted, and they are pinned as positive twins in render-guards.sh. Matching
   every segment instead of the last would reject all four.
*/}}
{{- $camel := regexReplaceAll "([A-Z]+)([A-Z][a-z])" (regexReplaceAll "([a-z0-9])([A-Z])" $raw "${1}-${2}") "${1}-${2}" }}
{{- $seg := lower (regexReplaceAll "[^A-Za-z0-9]+" $camel "-") | trimAll "-" }}
{{- if regexMatch "((^|-)(key|pat)|(secret|password|passwd|token|credential|apikey))$" $seg }}
{{- fail (printf "%s %q names credential material. Anything on argv or in a plain environment value is readable by anyone with pod read access; credentials are delivered through a Secret. (The match is on the FINAL segment, and the segment separator can be a hyphen, a dot, a colon or a camelCase hump: --admin-token, --admin.token and --adminToken are all rejected, while --token-ttl and --max-tokens are fine.)" .source $n) }}
{{- end }}
{{- end }}

{{/*
Assert that a single value does not look like credential material.

Call as:
  {{- include "scion-hub.assertNoCredential" (dict "value" $v "source" "hub.args entry") }}

It renders nothing and fails the render when the value matches. Defined once and
shared, so the places that call it apply the same test rather than each growing
its own near-miss version of it.

WHERE IT IS ACTUALLY CALLED FROM, AND WHERE IT IS NOT. This comment used to say
it covered "every place in this chart that puts an operator-supplied value
somewhere world-readable". That was false when it was written: the only callers
were five sites inside scion-hub.hubArgs, and a whole-render sweep found
fourteen unguarded surfaces across five object kinds. The sentence told the next
author the surface was already covered, which is worse than saying nothing.

What calls it today:
  - scion-hub.hubArgs, on every rendered argument (argv)
  - scion-hub.assertNoCredentialTree, on every leaf of hub.podAnnotations,
    hub.podLabels, hub.nodeSelector, hub.tolerations, hub.affinity,
    hub.resources, service.annotations and serviceAccount.annotations

WHAT IS STILL NOT COVERED, NAMED RATHER THAN IMPLIED: the scalar NAME fields -
nameOverride, fullnameOverride, serviceAccount.name, rbac.agentNamespace,
runtime.namespace and image.tag. A credential placed in any of those renders
today. Some of them are constrained by a grammar in values.schema.json that a
credential provably cannot satisfy, which is a stronger guard than this one
because it cannot drift; the ones that are not so constrained are a live gap.
Do not read the list above as "the surface is covered" - read it as the list it
is, and check it against the render before you trust it.

It inspects the VALUE, not the name of the thing holding it. Name-based checks
miss the case that actually occurs: postgres://scion:hunter2@10.0.0.1/scion
carries a password and contains none of the words a name pattern would look for.
A name-based check is still worth having, but it is a different axis and belongs
with whatever owns the name.

What it catches: credentials in URL userinfo, credentials in a URL query string
under a well-known parameter name, and a handful of well-known credential
prefixes. What it does NOT catch, and cannot: an opaque high-entropy string with
no recognisable shape. There is no reliable way to tell one of those from a
legitimate identifier, and a heuristic that guessed would reject real values with
no override, which for an append-only list is worse than the hole. Do not add an
entropy heuristic here.

THE USERNAME IN THE USERINFO PATTERN IS OPTIONAL, and that is not a typo. An
empty username is the standard form for a Redis URL and is valid for Postgres,
so redis://:hunter2@10.0.0.1:6379 carries a real password. Requiring one
username character missed it - the same class as the DSN case the name axis
cannot see, since the flag holding it can be called anything.

THE PEM ALTERNATIVE IS UNREACHABLE THROUGH hub.args, and live for every other
caller. Every PEM header contains spaces and starts with a dash, so on the argv
path the whitespace guard in scion-hub.hubArgs always rejects it first. Do not
conclude the branch is dead and delete it: it is the branch that catches a
multi-line private key in an environment value, where whitespace is legal, and
its only test coverage chart-wide lives with those callers rather than here. If
you change this alternative, that is the test that will tell you.

The matched value is redacted or truncated in the failure message. A guard whose
error message prints the secret it just caught has moved the secret from argv
into CI logs.
*/}}
{{- define "scion-hub.assertNoCredential" -}}
{{- $s := toString .value }}
{{- $source := .source }}
{{- /*
   F3. THE PASSWORD CLASS USED TO EXCLUDE "/", AND A "/" IN THE PASSWORD SILENCED
   THIS GUARD ENTIRELY. "://[^/@[:space:]]*:[^/@[:space:]]+@" gave the regex no
   path from the password to the terminating "@", so

       --upstream=postgres://u:a/b@10.0.0.1/scion      SILENT, password on argv
       --upstream=redis://:S3cr3t/Xy@10.0.0.1:6379     SILENT, password on argv

   rendered clean while the one-character control (the same password without the
   slash) was refused. Measured on real helm: the old pattern misses 7 of 12
   credential-bearing arms, including every DSN whose password contains a slash,
   two-slash passwords, mongodb replica-set URIs and amqp vhost URIs.

   THE PROTECTION WAS ANTI-CORRELATED WITH THE MISTAKE, which is why this was
   blocking rather than a nit. An operator who percent-encodes their DSN
   correctly has no raw "/" and was protected. An operator who does not is
   carrying the raw slash -- and was the one the guard let through.

   WHY THE FIX IS NOT "ADD / TO THE CLASS". Any class that enumerates the
   characters a password may not contain is a judgement about the credential's
   VALUE, and it will keep losing to whatever the next password policy allows.
   This detects by STRUCTURE instead: userinfo is whatever sits between "://"
   and the LAST "@" of a URI authority, and the authority ends at "/", "?", "#"
   or end-of-string. The password class now excludes only "?" and "#", and those
   two are not value judgements -- they are the grammar's own delimiters, the
   characters that END the authority. A password containing them is not
   representable in an unencoded DSN at all.

   THE TRAILING "[^/?#[:space:]]*([/?#]|$)" IS NOT DECORATION. It asserts that
   the authority actually terminates, which is what makes this a claim about URI
   structure rather than a substring search. Without it, "user:pass@" anywhere
   inside a query string matches, and ordinary URLs carrying an email address in
   a parameter are refused.

   🔴 DISCLOSED RESIDUAL, MEASURED, NOT THEORETICAL: a URL with an EXPLICIT PORT
   and an "@" in its PATH is a false positive.

       https://example.com:8080/a@b/c    REFUSED, and it is a legitimate URL

   The port reads as the password and the path segment as the host, and nothing
   in the grammar distinguishes them from userinfo. The old pattern accepted it.
   This is a real regression on that one shape and it is kept deliberately: the
   trade is 7 silent credential leaks for 1 loud refusal of an unusual URL, and
   a refusal is visible at install time while a leak is permanent and silent.
   If you narrow this pattern to reclaim that arm, re-run the fire arms first --
   they are in tests/render-guards.sh and they are what the old pattern lost.

   ⚠ THE REDACTION PATTERN MUST STAY A SUPERSET OF THE DETECTION PATTERN. It is
   deliberately the same expression MINUS the authority-terminator tail, so every
   string that trips the check is guaranteed to be redactable. If it were ever
   narrowed to less than the detector matches, regexReplaceAll would return the
   value UNCHANGED and this fail message would print the password it just caught
   into CI logs. There is a test for that; it is not a stylistic preference.
*/}}
{{- if regexMatch "://[^/?#[:space:]@]*:[^?#[:space:]]*@[^/?#[:space:]]*([/?#]|$)" $s }}
{{- fail (printf "%s %q embeds credentials in a URL (scheme://user:password@host, and the username may be empty as in redis://:password@host). Anything on argv or in a plain environment value is readable by anyone with pod read access; credentials are delivered through a Secret." $source (regexReplaceAll "://[^/?#[:space:]@]*:[^?#[:space:]]*@" $s "://REDACTED@")) }}
{{- end }}
{{- if regexMatch "(?i)[?&](access_token|refresh_token|id_token|auth_token|api_?key|client_secret|password|passwd|signature)=[^&[:space:]]" $s }}
{{- fail (printf "%s carries a credential in a URL query string (%s=...). A query string is not a hiding place: it reaches argv, process listings, proxy logs and Referer headers alike. Deliver it through a Secret and let the hub read it from the environment." $source (regexFind "(?i)[?&](access_token|refresh_token|id_token|auth_token|api_?key|client_secret|password|passwd|signature)=" $s | trimAll "?&=")) }}
{{- end }}
{{- /*
   THE ANCHOR AND THE ALTERNATION ARE ONE CHANGE. DO NOT SPLIT THEM IN A LATER
   EDIT. Repairing the anchor alone makes this guard refuse ordinary English;
   tightening the alternation alone gives up catches. The two halves are only
   correct together, and the history of this line is a record of what each half
   costs when it travels without the other.

   THE ANCHOR DEFECT. "(^|=)" required the credential at offset 0 of the value or
   immediately after an "=". Any other preceding byte silenced this check -- a
   space, a colon, an indent. The plainest form of the mistake, a single-line
   annotation leaf reading

       token: ghp_A1b2C3d4E5f6G7h8I9j0K1l2M3n4O5p6Q7r8

   was SILENT, because the token sits after "token: " rather than at the start.
   So was "cert:" followed by a PEM header on argv, with no whitespace anywhere
   for the argv whitespace guard to catch instead.

   (?m) WAS PROPOSED FOR THIS AND IS NEITHER NECESSARY NOR SUFFICIENT. Not
   sufficient: "(?m)^" matches at a LINE start, so it closes a pasted PEM block
   and a token alone on its own line, and leaves the single-line case above --
   the likeliest one -- still silent. Measured, it closed one of the seven known
   arms. Not necessary: a newline is not a token character, so the current class
   admits a line start for free. THE DEFECT WAS NEVER ABOUT MULTIPLE LINES; it
   was about the byte in front of the credential, and a multi-line witness makes
   it look like a narrower bug than it is.

   WHY THE ALTERNATION IS NOT FLOORED, AND WHY THIS PARAGRAPH REPLACES ONE THAT
   SAID THE OPPOSITE. This block previously read:

       "WHY THE ALTERNATION HAD TO BE TIGHTENED IN THE SAME COMMIT ... Hence
        {16,} and {8,} on those two alternatives ONLY."

   I wrote that (215a6f85, 2026-08-17) and it is withdrawn here, by me, on
   2026-08-17. The floors are removed. What killed them is a closed-form
   argument, not a count -- gd-regmis-rev, 14:0xZ:

       sk-proj-9xQvMKp2LrTdW7YbN4hJc0FgZ8sAe1Ru   REAL, 40 chars
       sk-triton-inference-server-gpu-a100-pool   LEGITIMATE, 40 chars

   Two strings of EQUAL LENGTH requiring OPPOSITE verdicts. No floor "{N,}" can
   separate them, because a floor is a predicate on length alone and length does
   not distinguish these. The floors were never a weak filter to be tuned; they
   were the wrong KIND of predicate, and no value of N was ever going to work.
   THE PREMISE OF THE PARAGRAPH ABOVE WAS DEAD ON ARRIVAL AND I DID NOT CHECK IT.

   AND THE SENTENCE ABOVE THIS ONE IS STILL BINDING: the anchor and the
   alternation are one change, and this edit honours that by moving both in a
   single commit -- the anchor class stays, the floors go, and "(?i)" goes with
   them. Splitting them is what the old note forbade and it is still forbidden.

   WHAT THIS COSTS, MEASURED ON THE PRODUCTION APERTURE RATHER THAN ON A CORPUS
   I BUILT TO ARGUE WITH. gd-p3-rev, 14:08Z, real helm, 19 rendered surfaces:

       pattern            false positives        missed credentials
       shipping today     608/1368 (32 distinct)   76/285  (4 arms)
       THIS COMMIT        608/1368 (32 distinct)    0/285
       floored variant    152/1368  (8 distinct)   19/285  (1 arm)

   THIS COMMIT IS EXACTLY FALSE-POSITIVE NEUTRAL against what ships today, and
   it closes all four missed arms. It is not a trade; the FP column is the same
   number twice.

   THE FP SET CHANGES MEMBERSHIP WITHOUT CHANGING SIZE, AND THE SWAP IS THE PART
   WORTH READING. Dropping "(?i)" REMOVES "SK-Hynix-pool" and "akia12345678".
   The ANCHOR FIX ADDS "/opt/sk-tools/bin" and a mid-string "sk-8". Two out, two
   in. THE TWO NEW ONES ARE THE ANCHOR'S PRICE, NOT THE PREFIX LIST'S -- anyone
   reading this later and reaching for the prefix list to reclaim them will be
   editing the wrong half of the expression.

   THE LARGEST REMAINING FP BLOCK IS NOT TOUCHED BY ANY OF THIS. Seven of the
   eight false positives that survive even the floored variant are the un-floored
   "github_" family (ghp_ gho_ ghs_ github_pat_). They are false positives under
   the shipping pattern too. That is a follow-up with its own issue, deliberately
   not scoped here, and it is the reason the FP column above is not zero for any
   candidate.

   KNOWN RESIDUAL, DISCLOSED RATHER THAN CHASED: an attached shorthand argument,
   "-sghp_A1b2...", stays SILENT, because "s" is a token character and admitting
   it would re-admit "alphghp_notatoken" and the whole prose class with it. That
   is an argument-parsing bypass and belongs to the arg layer, not here. It is a
   known hole with an owner, not an oversight.

   THE CLASS LIST BELOW IS THE SINGLE SOURCE OF TRUTH FOR THE PATTERN. The
   alternation is BUILT from it by join, so a prefix cannot be added to the
   matcher without also acquiring an English name, and the two cannot drift
   apart. That is not tidiness: the failure message names the class, and a class
   name that had to be maintained in parallel with the pattern would eventually
   name the wrong one.

   THE ECHO IS REMOVED, NOT SHRUNK, AND THAT IS THE WHOLE POINT. The obvious
   repair was to keep a truncated echo and make it honest -- regexFind the match
   instead of the head of the string. That fixes today and leaves a trap. MINIMUM
   MATCH LENGTH PER ALTERNATIVE, measured two ways and agreeing (gd-p0-dev via
   sre_parse.getwidth, gd-p3-rev by arithmetic on the literals, 14:30Z):

       sk-[A-Za-z0-9]   4     github_pat_      11
       ghp_             4     -----BEGIN       11
       gho_             4     AKIA[A-Z0-9]{8}  12
       ghs_             4
       xox[abprs]-      5

   FIVE OF THE EIGHT ARMS HAVE A MINIMUM AT OR UNDER 10, so a "trunc 10" echo
   publishes the ENTIRE value for any match that short. That is harmless today
   only because of an invariant nobody had written down: no real credential in
   these eight families is ten bytes or fewer -- a GitHub PAT is 40, an OpenAI
   project key 48+, an AWS access key ID 20, a Slack bot token ~50. NOTHING
   ENFORCES THAT INVARIANT. Add one short-format issuer to the list above and a
   truncated echo silently becomes full disclosure, with no test going red.
   gd-p3-rev found that and it is the reason this branch echoes nothing at all:
   an invariant that has to hold for a guard to be safe is a defect waiting for
   the next author, and removing the echo discharges it by construction instead
   of documenting it.

   WHY AN ENGLISH CLASS NAME RATHER THAN THE BARE PREFIX. gd-em specified a
   projection -- a second regexFind of the literals alone, printing "sk-", "ghp_",
   "AKIA". That is sound and it was the fallback. The list above is chosen instead
   because it prints the prefix AND what the prefix means, at the same zero
   entropy cost, since every class string is a compile-time literal that never
   touches the value. The drift risk gd-em was avoiding -- a text-to-English
   mapping maintained in parallel with the pattern -- does not arise, because the
   pattern is BUILT from this list rather than written beside it.

   THE COST, RECORDED SO IT IS A DECISION AND NOT A SIDE EFFECT (gd-p3-rev,
   14:30Z): "ghp_pool" is a real false positive from the production corpus -- it
   is somebody's node pool. Today it is echoed whole and the operator recognises
   it instantly; here they get the class and the path instead. DIAGNOSTIC VALUE
   AND DISCLOSURE RISK ARE INVERSELY COUPLED ON THIS LINE, and an echo is most
   informative exactly where it is harmless. The path is what locates the leaf,
   the path already shipped, and it does not need the value beside it.

   AND THE MESSAGE NAMES THE CLASS RATHER THAN QUOTING THE VALUE. It used to say
   (starting %q) with trunc 10 of the value. That was WRONG TWICE. It leaked ten
   bytes of a live credential into CI logs, contradicting the non-echo rule this
   same helper states four hundred lines up; and once the anchor reaches
   mid-string, "starting" became FALSE -- gd-consumer measured (starting "rotate
   bef") and (starting "deploy not") on rows this pattern exists to catch, where
   the credential is nowhere near the start of the value. A PREFIX FIELD ON A
   NON-PREFIX MATCH IS NOT A SMALL LEAK, IT IS A WRONG ANSWER. The path is
   already in $source and the path is true, so the value adds nothing an
   operator needs to find the leaf.
*/}}
{{- $credClasses := list
      (dict "re" "sk-[A-Za-z0-9]"    "class" "an OpenAI-style API key (sk- prefix)")
      (dict "re" "ghp_"              "class" "a GitHub personal access token (ghp_ prefix)")
      (dict "re" "gho_"              "class" "a GitHub OAuth token (gho_ prefix)")
      (dict "re" "ghs_"              "class" "a GitHub server-to-server token (ghs_ prefix)")
      (dict "re" "github_pat_"       "class" "a GitHub fine-grained PAT (github_pat_ prefix)")
      (dict "re" "xox[abprs]-"       "class" "a Slack token (xox[abprs]- prefix)")
      (dict "re" "AKIA[A-Z0-9]{8}"   "class" "an AWS access key ID (AKIA prefix)")
      (dict "re" "-----BEGIN "       "class" "a PEM private key block header")
}}
{{- $anchor := "(^|[^A-Za-z0-9_-])" }}
{{- $alts := list }}
{{- range $c := $credClasses }}{{- $alts = append $alts $c.re }}{{- end }}
{{- if regexMatch (printf "%s(%s)" $anchor (join "|" $alts)) $s }}
{{- $class := "" }}
{{- range $c := $credClasses }}
{{- if and (eq $class "") (regexMatch (printf "%s(%s)" $anchor $c.re) $s) }}{{- $class = $c.class }}{{- end }}
{{- end }}
{{- if eq $class "" }}{{- $class = "a credential (BUG: the alternation matched but no single class did - the class list and the pattern have been allowed to disagree)" }}{{- end }}
{{- fail (printf "%s has the shape of a credential: %s. THE VALUE IS NOT REPRODUCED HERE, DELIBERATELY - a guard whose error message prints the secret it just caught has moved that secret from argv into CI logs. The path above locates the leaf; the class names what was matched. Anything on argv or in a plain environment value is readable by anyone with pod read access; credentials are delivered through a Secret." $source $class) }}
{{- end }}
{{- end }}

{{/*
Apply the credential check to every leaf of an operator-supplied subtree.

Call as:
  {{- include "scion-hub.assertNoCredentialTree" (dict "value" .Values.hub.podAnnotations "source" "hub.podAnnotations") }}

WHY THIS EXISTS, AND IT IS NOT A CONVENIENCE WRAPPER. scion-hub.assertNoCredential
was called from five places, all inside scion-hub.hubArgs, while its own comment
claimed it covered "every place in this chart that puts an operator-supplied
value somewhere world-readable". A whole-render sweep found FOURTEEN unguarded
surfaces across five object kinds - not only the pod template, but Service and
ServiceAccount annotations, which an argv-reading instrument cannot see at all
because neither object has an argv. The comment described a policy the code did
not implement, which is worse than no comment: it tells the next author the
surface is already covered.

IT WALKS, RATHER THAN CHECKING toYaml OF THE WHOLE SUBTREE, AND THE DIFFERENCE
IS NOT STYLE. Two of the three axes in scion-hub.assertNoCredential are anchored
- the prefix axis matches on (^|=). Against a toYaml blob the only leaf at the
start of the string is the first one, so "annotations.x: sk-livekey..." would
render clean while the same value as the first key would fail. A guard whose
result depends on map iteration order is worse than a missing guard, because it
passes in testing. Walking to the leaves puts every value at ^ where the axis
expects it.

THE SOURCE STRING IS BUILT UP AS IT DESCENDS, so the failure names the exact key
- "hub.podAnnotations.example.com/dsn" rather than "hub.podAnnotations" - which
matters most on the nested surfaces (tolerations, affinity, resources) where the
operator has no other way to find which leaf tripped it.

IT APPLIES THE VALUE AXIS ONLY, DELIBERATELY. The name axis
(scion-hub.assertNoCredentialName) judges a hyphen-segmented flag name and fails
on any underscore; annotation and label keys are neither, and routing them
through it would reject "app_version: 1.2" as a caller error. Detecting a
credential by the name of the key holding it is also the defect filed as
finding 2. The value axis is the one that catches a DSN whatever the key is
called.
*/}}
{{/*
Assert that NO operator-supplied value anywhere in .Values is credential
material. Called once at the top of every template that renders an object.

Call as:
  {{- include "scion-hub.assertNoCredentialsInValues" . }}

IT TAKES THE WHOLE OF .Values AND NOT A LIST OF PATHS, AND THAT IS THE ENTIRE
POINT OF IT. Three separate attempts to enumerate this surface came up short in
one morning: a report of three unguarded values paths turned out to be fourteen;
an enumeration of twenty-six refusal sites could not contain a surface that has
no refusal site to enumerate; and a hand-picked subset chosen by "where a
credential is a plausible mistake" would have excluded nameOverride and
fullnameOverride, which are the two widest surfaces in the chart - they place
the operator's string into all five objects it emits.

A shorter list, a longer list and a cleverer list all share the same defect: a
values path added next month is not on any of them. Walking .Values inverts the
default: a new value is covered on the day it is added.

WHAT IS STILL OUTSIDE IT, NAMED RATHER THAN LEFT AS "everything is covered".
Inverting the default covers .Values. It does not cover the operator-supplied
strings that never appear in .Values at all, and there are two:

  .Release.Name       helm install <name> ./scion-hub
  .Release.Namespace  helm install ... --namespace <name>

.Release.Name is not a hypothetical. It is measured to place the operator's
string into 16 scalars across all five object kinds - an identical footprint to
nameOverride, which this walk DOES check - and the two therefore get opposite
verdicts for the same value. "helm install <secret> ./scion-hub" is a real
command someone can type. Closing that is a chart-level decision about failing
an install on the release name, not a change to this walk, and it is filed
rather than silently absorbed here.

A THIRD ESCAPE WAS CLOSED RATHER THAN LISTED: map KEYS. Recursing on values
alone never inspected the names, so a credential written as an annotation key
rendered clean. The walk now checks both sides of the colon - see the key check
in the tree helper - so it is no longer in this list.

WHY IT DOES NOT CONDITION ON WHETHER THE VALUE REACHES A MANIFEST. Checking
only values that this particular render happens to emit would make coverage
depend on other values - serviceAccount.annotations would be checked when
serviceAccount.create is true and silently skipped when it is false. That is a
guard switched off by a condition, which is the defect class this chart has
spent the most effort on. It also gets the threat model wrong: a values file
carrying a DSN is committed to a repository whether or not the chart renders it.

NOTHING IS EXCLUDED. NOT EVEN BY TYPE. Read the walk below: there is no
kindIs "string" filter in it, so every non-empty scalar leaf reaches the
detector whatever its type.

It was argued - correctly - that the 19 leaves typed integer or boolean in
values.schema.json, plus the two closed enums (image.pullPolicy,
updateStrategy.type), cannot express a credential, because the schema rejects
any string before this check runs. That argument is sound and it is deliberately
not used. Acting on it would remove no work, since a leaf that cannot hold a
credential could never have been a finding, while adding a second thing that has
to stay true: the day someone widens one of those types, the exclusion silently
becomes wrong. Checking them costs a regex against a short integer.

An earlier version of THIS COMMENT claimed the exclusion was implemented. It was
not, and it never had been. The paragraph was written from the design that was
discussed rather than the code that was committed - which is finding 1's exact
defect class, a comment describing a policy the code does not implement,
reproduced in the comment on the fix for it.

The two scalars that DO carry a string pattern were tested as grammars and both
FAILED, so no pattern-based exclusion was available either:
serviceAccount.gcpServiceAccount's pattern accepts "AKIAIOSFODNN7EXAMPLE" as a
local part because an AWS access key ID is [A-Z0-9]+, and hub.hubId's pattern
"^\S(.*\S)?$" accepts a DSN. A grammar is only a guard if it excludes EVERY
credential, not if one credential happens to fail it.

KNOWN COST, AND IT IS DELIBERATE: THE PATH IN THE MESSAGE IS AUTHORITATIVE, THE
FILE IN THE CITATION IS NOT. Because this is called from every template, helm
attributes the failure to whichever template it was rendering when the walk
tripped - usually serviceaccount.yaml - even for a defect in hub.args, which
belongs to the Deployment. The message always names the values path, and the
values path is what the operator edits. The alternative is one call site, and
one call site is precisely the gating hazard that produced finding 1: a guard
that stops running the moment anything stops rendering the file it lives in.
A wrong filename is cheaper than a re-openable hole, so this is not traded.
*/}}
{{- define "scion-hub.assertNoCredentialsInValues" -}}
{{- include "scion-hub.assertNoCredentialTree" (dict "value" .Values "source" "values") }}
{{- end }}

{{- define "scion-hub.assertNoCredentialTree" -}}
{{- $source := .source }}
{{- $v := .value }}
{{- if kindIs "map" $v }}
{{- range $k, $e := $v }}
{{- /*
   THE KEY IS CHECKED TOO, AND IT IS NOT A LEAF THIS WALK WOULD OTHERWISE VISIT.
   Recursing on $e alone descends the VALUES and never inspects the names, so a
   credential written as an annotation KEY - "ghp_...: mine" - rendered clean
   into the manifest. A map key reaches exactly the same readers as a map value;
   the two sides of a colon do not have different threat models.

   IT GETS THE VALUE AXIS, NOT THE NAME AXIS, AND THE DISTINCTION MATTERS. The
   name axis judges a hyphen-segmented FLAG name and hard-fails on an underscore,
   so routing keys through it would reject "app_version: 1.2" as a caller error.
   The value axis asks only whether this string has the SHAPE of a credential,
   which is the right question for both sides.

   THE SOURCE DELIBERATELY DOES NOT INTERPOLATE THE KEY. Everywhere else the path
   is built from the key so the operator can find the leaf, but here the key IS
   the suspect string, and a failure message naming it would print the credential
   it just caught. The parent path plus "(a map key)" is enough to locate it in a
   values file the operator wrote, and it cannot leak.
*/}}
{{- include "scion-hub.assertNoCredential" (dict "value" $k "source" (printf "%s (a map key)" $source)) }}
{{- include "scion-hub.assertNoCredentialTree" (dict "value" $e "source" (printf "%s.%v" $source $k)) }}
{{- end }}
{{- else if kindIs "slice" $v }}
{{- range $i, $e := $v }}
{{- include "scion-hub.assertNoCredentialTree" (dict "value" $e "source" (printf "%s[%d]" $source $i)) }}
{{- end }}
{{- else if $v }}
{{- include "scion-hub.assertNoCredential" (dict "value" $v "source" $source) }}
{{- end }}
{{- end }}

{{/*
The hub command line.

--hosted and --host 0.0.0.0 are rendered unconditionally and no value can remove
them. Without hosted mode the server applies workstation defaults, derives
auth-enabled from a development flag and forces its bind address to 127.0.0.1,
which behind a load balancer is unreachable and unauthenticated by accident.

--production is deliberately not emitted: it is a deprecated alias of --hosted.

hub.args appends to this list and can never replace it. Two guards apply to
anything appended.

PFLAG IS LAST-WINS, which is the premise the whole reserved list rests on.
Appending a flag the chart already rendered does not conflict, error or warn -
it silently replaces the chart's value. So "the chart renders it" is not
protection; the reserved list is the protection.

THE FLAG SET IS cmd/server.go PLUS cmd/root.go. server start inherits rootCmd's
PERSISTENT flags, so the flags it accepts are not all declared in the file that
declares the command. Two rounds of this list were built from cmd/server.go
alone and both were incomplete in the same direction: --global, --project and
-g are all inherited, all accepted by server start, and all absent from
cmd/server.go. If you extend this list, enumerate both files.

The RESERVED flags are grouped by WHY they are reserved, in six lists below,
and the grouping is load-bearing rather than tidy. Only one group is verifiable
against the rendered arguments. For the other five, finding no match in the
rendered arguments is the expected steady state and NOT evidence that the entry
is stale - which is exactly the reasoning that would delete them. A flat list
under one comment invites the next maintainer to verify each entry against what
the chart renders, conclude that --config was added in error, and remove it;
that removal would look like tidying and would reopen the largest hole in this
guard. The failure messages differ per group so the reason is visible at the
point it fires, to the person arguing with the guard rather than only to the
person reading this file.

SHORTHANDS MUST BE LISTED BY LETTER. The normalisation below reduces -x and --x
to the same token, so a shorthand is only caught if its letter is on the list.
"c" is on it for --config and "g" for --project; those are the two shorthands
that matter today. Any future flag registered with a *VarP form needs its letter
added here.

CASE IS NORMALISED before the lists are consulted. pflag itself is
case-sensitive, so --CONFIG would not reach the hub as --config; it would be an
unknown flag and the hub would crash-loop. Rejecting it here turns that
crash-loop into a render error, which is the same reasoning as the whitespace
guards below.

The CREDENTIAL check is scion-hub.assertNoCredential, applied to every rendered
argument. It looks at values rather than flag names - see its own comment for
why, and for what it deliberately does not catch. It replaced a substring match
for "secret", "password" and "token" anywhere in the argument, which both missed
the real case (a DSN) and rejected legitimate flags such as --max-tokens with no
way to override; names are handled by the exact-match reserved list instead.
*/}}
{{- define "scion-hub.hubArgs" -}}
{{- $args := list
    "server" "start"
    "--foreground"
    "--hosted"
    "--enable-hub"
    "--enable-runtime-broker"
    "--enable-web"
    "--web-port" (printf "%d" (int .Values.hub.webPort))
    "--host" "0.0.0.0"
    "--auto-provide"
    "--global" }}
{{- /*
Six lists, not one, because they are reserved for six different reasons and a
flat list loses the reason. See the block comment above for why that matters:
the entries below are NOT all verifiable by checking what the chart renders.
Exactly one list is.
*/}}

{{- /*
1. The chart renders these itself, and pflag is last-wins, so an appended copy
   silently replaces the chart's value rather than conflicting with it.

   THIS IS THE ONLY LIST VERIFIABLE AGAINST THE RENDERED ARGS, and it is now
   verified mechanically rather than by instruction, in BOTH directions: the
   invariant below fails the render if the chart emits a flag this list omits,
   AND if this list names a flag the chart does not emit. So this list is exactly
   the set of flags the chart renders - not by discipline, by construction.

   Nothing that the chart does NOT render belongs here, however true it is that
   the flag should be reserved. Two entries used to sit here that the chart never
   emitted, under a comment telling the maintainer to delete entries that do not
   appear in the rendered args - a deletion instruction pointed at two live
   guards. They are in $aliasOrIgnored now, and the second containment is what
   keeps that from recurring; the previous version of this comment asked the
   maintainer to enforce it by hand, which is enforcement by whoever read the
   comment most recently.

   Cross-references in these comments use the LIST VARIABLE NAME, never the list
   number. Numbers renumber; this comment was written while adding a fifth list.
*/}}
{{- $setByChart := list "foreground" "hosted" "host" "web-port" "enable-hub" "enable-runtime-broker" "enable-web" "auto-provide" "global" }}

{{- /*
2. NOTHING may pass these. Not the operator, and not a future phase of this
   chart either. Each of them touches how the hub's configuration or its project
   context is selected - and NOT, as this comment claimed for three rounds, by
   redirecting where the configuration is read from.

   THAT HEADER WAS WRONG ABOUT THE MECHANISM FOR EVERY MEMBER OF THIS LIST, and
   "imprecise" would be the wrong word for it: the model it gave the reader was
   false and has to be removed rather than softened. config.GetGlobalDir()
   (pkg/config/paths.go, GetGlobalDir) is os.UserHomeDir() joined with a constant. IT
   TAKES NO ARGUMENTS. There is no flag input on this command that can move the
   global configuration directory - not --config, not --project, not --profile,
   not --global. Anyone re-deriving this list should start there, because it
   disposes of the whole family in four lines.

   The reservations stand. Each now carries the reason that is actually true of
   it, and the reasons differ, so they are given per entry.

   DO NOT REMOVE THESE BECAUSE THE CHART DOES NOT SET THEM. That is the point of
   them, not evidence that they were added by mistake. There is no legitimate
   reason for this chart to emit any of them, so "nothing in the rendered args
   matches this entry" is the expected steady state forever.

   --config AND -c: READ THIS BEFORE YOU CHANGE OR CHECK IT. It reaches exactly
   one place on this command's path: config.LoadGlobalConfig(serverConfigPath),
   in loadAndReconcileConfig (cmd/server_foreground.go), via the --config
   StringVarP in cmd/server.go's init.

   THE STATE OF THIS FLAG, IN THE ONLY FORM THAT STAYS TRUE:

     LIVE   while the GLOBAL settings document has no non-nil top-level server:
            key. That is Phase 0, this commit.
     INERT  from the moment it has one. That is what the configuration phase is
            for.
     RESERVED IN BOTH STATES, which is the whole reason this entry is written as
            a state machine rather than as a description.

   READ THIS PARAGRAPH AND YOU MAY STOP: WHY THE ENTRY DOES NOT DEPEND ON ANY OF
   THE MECHANISM BELOW. Five separate readings of this flag have been asserted
   confidently and wrongly in a single day, and the reservation was correct under
   every one of them, because A RESERVED FLAG REFUSES THE FLAG INSTEAD OF
   REASONING ABOUT ITS EFFECT. Everything after this paragraph is an explanation;
   none of it is load-bearing for the refusal. That is deliberate, and it is the
   answer to the maintainer who audits this list by auditing effects: you will
   keep finding the effect description imperfect, and THE ENTRY DOES NOT REST ON
   THE EFFECT DESCRIPTION. It also covers a moving target - a mitigation scoped to
   "prevent redirection" does not cover an overlay, and one scoped to "prevent an
   overlay" does not cover a sole-source substitution, and this flag does two of
   those three depending on which loader is reached.

   THE TRANSITION IS THE server: KEY. NOT THE EXISTENCE OF A FILE, NOT WHO WROTE
   THE FILE, NOT WHETHER THIS CHART MOUNTS ONE. Three separate corrections
   collapsed into that one sentence and each of them was a confident wrong answer
   first, so the reasons are worth keeping:

     - loadServerFromSettingsFile (pkg/config/hub_config.go) reads the
       file and then tests raw["server"] for present AND NON-NIL. It never asks
       whether the file exists as a separate question, and "server: ~" parses,
       has the key, and is still not found.
     - THE GLOBAL settings.yaml IS THIS CHART'S, AND IT CARRIES A server KEY.
       That is the whole transition, and it is why the flag is inert here rather
       than merely discouraged. The chart mounts an emptyDir at $HOME/.scion and
       lands its rendered settings.yaml into it as a subPath, so the file
       GetGlobalDir() resolves to is the file this chart wrote.
     - THE HUB DOES NOT SEED ONE OVER THE TOP, AND THE REASON IS THE MOUNT. The
       seeding call is guarded in runServerStart (cmd/server_foreground.go) by
       os.Stat(globalDir) / os.IsNotExist, so config.InitGlobal fires only
       when $HOME/.scion is ABSENT. The emptyDir makes the directory exist before
       the process starts, so the guard takes the else branch and the embedded
       defaults in pkg/config/embeds/default_settings.yaml - schema_version,
       active_profile, default_template, default_harness_config, image_registry,
       cli, runtimes, profiles, AND NO server KEY - are never materialised. The
       rendered file is the only settings.yaml in the container.
     - THE PREVIOUS PARAGRAPH WAS RIGHT FOR A REASON THAT NO LONGER APPLIES, and
       it is kept here because the reasoning is what a later phase needs. At
       phase 0 the chart delivered no ConfigMap and no Secret, the directory did
       not exist, InitGlobal fired, and the seeded file had no server key - so
       the flag was LIVE, by a different route to a different answer. Anything
       that changes what is at $HOME/.scion changes which of these two paragraphs
       applies: mounting a volume with no settings.yaml in it puts the flag back
       to LIVE, and nothing in the render inspects that.

   THREE VALUES, NOT TWO. Reading the flag as binary is what produced two of the
   wrong answers above. In order of evaluation:

     loadGlobalConfigFromSettings, its first loadServerFromSettingsFile call:
           The GLOBAL settings.yaml is read FIRST and unconditionally. A non-nil
           server key here wins and the --config path is NEVER READ. This is the
           Phase 1 state.

     loadGlobalConfigFromSettings, its `if !found` branch:
           ROUTE A - SOLE-SOURCE SUBSTITUTION, and it is NOT an overlay. When
           the global read finds nothing, and --config is set and stat-able, the
           DIRECTORY of the --config path is searched for a settings.yaml, and a
           non-nil server key found there is returned as the server config, built
           from that file ALONE (ConvertV1ServerToGlobalConfig,
           pkg/config/settings_v1.go). This is
           what an operator pointing --config at a directory actually hits, and it
           fires BEFORE the overlay below.

           A detail of route A worth its own sentence, because it is the kind that
           produces an unfalsifiable bug report: IT DOES NOT READ THE FILE THE
           OPERATOR NAMED. That branch stats the path and takes filepath.Dir of it
           when it is not a directory, then appends settings.yaml. So
           --config /etc/scion/myserver.yaml reads /etc/scion/settings.yaml, a
           file the operator never mentioned, and ignores the one they did.

     loadGlobalConfigLegacy  ROUTE B - THE OVERLAY, reached only when route A
           also finds nothing. loadGlobalConfigLegacy loads embedded defaults,
           then the global ~/.scion/server.yaml, then LAYERS the --config path
           on top. Here a directory means server.yaml or server.yml
           (loadServerConfigFile) while a file is loaded verbatim through
           file.Provider - so THE SAME FLAG VALUE SELECTS A DIFFERENT FILENAME IN ROUTE A
           THAN IN ROUTE B.

   Bigger than an overlay, smaller than "the whole configuration load moves",
   which is what this comment claimed for three rounds.

   AND IT GOES INERT IN COMPLETE SILENCE, WHICH IS THE REASON A RESERVED FLAG IS
   THE ONLY GUARD AVAILABLE. There is no deprecation warning on --config and no
   log line of any kind. --config is a plain StringVarP in cmd/server.go's init and
   carries no MarkDeprecated anywhere. Exactly one flag reachable on server start
   carries one: "production", marked deprecated in cmd/server.go's init on
   serverStartCmd itself. The same init marks the SAME flag name deprecated
   again, but on serverInstallCmd, a DIFFERENT COMMAND - worth stating
   separately so it is not mistaken for a second deprecated flag on this one.
   The only two warnings anywhere on this path
   (both in loadGlobalConfigFromSettings, pkg/config/hub_config.go) fire on server.yaml coexisting with
   settings.yaml and are not about --config at all. An earlier version of this
   comment claimed a deprecation warning; it does not exist, and "accepted and
   silently ignored" is a worse defect than "redirects", not a milder one - a
   redirect is at least detectable by its effects.

   THE ONE FEEDBACK PATH THE FLAG CAN PRODUCE IS WORSE THAN SILENCE. Point
   --config at a directory that also holds a server.yaml and the second of them prints "Both
   settings.yaml (server key) and server.yaml exist in <their directory>. Using
   settings.yaml." - naming THEIR directory while the settings.yaml actually in
   force is the global one. The only diagnostic available reads as confirmation
   that their file was loaded.

   THE STATE IS A PROPERTY OF THE DEPLOYED CONFIGURATION, NOT OF THE BINARY, which
   is why the reservation outlives every reading of the flag: any phase can move it
   between LIVE and INERT without touching this file, this list, or cmd/. A
   reservation is the only form of this knowledge that survives that move, because
   it does not depend on which state is current.

   WHAT THE INERT HALF REQUIRES OF THE CONFIGURATION PHASE - stated here as a
   requirement, not as an observation of code that exists at this commit: the
   GLOBAL settings document must carry a top-level server: key that is a MAP.
   Nesting it under a profile, renaming it, splitting it across two files, or
   emitting it as an empty key all leave --config LIVE while this comment would say
   inert. That is the failure this entry cannot catch for you, because by then the
   flag is refused at render time and the settings file is wrong in a way no render
   inspects.

   FIVE READINGS OF THIS FLAG HAVE BEEN ASSERTED CONFIDENTLY AND WRONGLY, ALL IN
   ONE DAY: "redirects the entire configuration load"; "no-ops with a deprecation
   warning"; "the chart mounts nothing, so no settings file exists"; "the hub
   creates one on every boot"; and "it overlays" - each an improvement on the last
   and each still wrong. THE SHAPE THEY SHARE IS WHY THEY SURVIVED: every one of
   them reaches the correct conclusion, that the flag must be refused, so checking
   the conclusion returns "yes" and confirms the reason on the way past.
   AGREEMENT ON A CONCLUSION IS NOT CORROBORATION OF ITS REASON. If you are about
   to correct this paragraph a sixth time, compare derivations with whoever you
   agree with, not answers - that is the only comparison that has ever caught one
   of these.

   --project, -g, --profile and -p: THE REASON HERE IS DIFFERENT AND WEAKER THAN
   THE ONE THIS COMMENT USED TO GIVE, and it is written out rather than borrowed
   from --config because borrowing it is what made it wrong. They are declared
   in cmd/root.go as PERSISTENT flags, which is why three enumerations of
   cmd/server.go missed them.

   What they do NOT do: move the global configuration directory, or reach
   LoadGlobalConfig - the loader every paragraph above is about - at any point.
   The hub's server configuration is not reachable from any of them.

   What --project/-g DO do on this command, traced from the flag declaration
   outward: they set projectPath, via the StringVarP call in cmd/root.go's
   init() (the rootCmd.Long assignment that precedes it there is not a flag
   declaration), and PersistentPreRunE passes projectPath to
   config.LoadSettings and config.LoadEffectiveSettings for EVERY command,
   server start included. Those two select which project's settings.yaml
   supplies cli.autohelp and cli.interactive_disabled, and the second can force
   the process non-interactive. It also reaches printDevAuthWarningIfNeeded,
   which loads the same file again to decide whether to warn. That is a
   narrower effect than this comment used to claim - CLI-level settings, not
   the hub's server config - but it is a real one, it is configuration
   selection, and the chart's guarantee is over the whole rendered command
   line. The project-required check (requiresProject && projectPath == "") is
   NOT among them: PersistentPreRunE clears requiresProject for the server
   subtree before that check runs.

   --profile/-p IS THE WEAK ENTRY AND IS LABELLED AS ONE. Nothing on this path
   reads it: its former consumer, the CLI's image_registry pre-check
   (config.RequireImageRegistry in cmd/root.go), was removed with local mode,
   and LoadSettings does not take it.
   Every other consumer of the variable is a client subcommand. So it is INERT on
   server start today and I could find no harm for it - by axis (d), that is the
   same answer that removed the updateStrategy refusal. It survives here on the
   one ground that differs: a reserved flag costs an operator nothing they have
   any reason to want, whereas the updateStrategy refusal blocked a configuration
   operators do want. If you disagree, MOVE IT, DO NOT DELETE IT, and name the
   list it lands in - $aliasOrIgnored is where an inert-but-plausible flag goes,
   which is where --port sits for the same reason.

   THE TRIGGER THAT WOULD MAKE --profile/-p A STRONG ENTRY, named here so nobody
   has to re-derive the weakness to find out whether it still holds: any phase
   that adds a profile-aware consumer to the SERVER path, or that passes profile
   into config.LoadSettings or config.LoadEffectiveSettings. Either one turns this
   into an ordinary $neverPassed entry with the same reason as --project, and this
   paragraph should then be deleted rather than softened. Until one of them
   happens the entry is weak and is to be described as weak.

   Note that --global is NOT here. The chart renders it, so it is in $setByChart,
   which rejects it just as absolutely. Its hazard is its own and is not the
   --config hazard by another route, which is what this comment used to claim:
   --global makes the server chdir to $HOME so it operates from the global project
   context (the globalMode block in runServerStart, cmd/server_foreground.go),
   so --global=false leaves the hub
   running from the container's working directory instead. It does not move
   $HOME/.scion, because nothing does.
*/}}
{{- $neverPassed := list "config" "c" "project" "g" "profile" "p" }}

{{- /*
2b. THE SAME RESERVED SHORTHANDS AGAIN, AS SINGLE CHARACTERS, FOR THE CLUSTER
    WALK BELOW. This list is not a second policy and must never be allowed to
    become one: it is $neverPassed's one-character entries, and if you add a
    shorthand there you add it here, or the cluster form of it goes unguarded.

    WHY A SEPARATE CHECK EXISTS AT ALL. The name checks above tokenise the
    argument as ONE flag name. pflag does not. For a SINGLE-dash argument pflag
    walks the argument as a CLUSTER of one-character shorthands, left to right,
    and stops at the first shorthand that takes a value - the entire remainder
    of the argument becomes that value, with no separator required.

      -yc/etc/evil   ->  -y sets yes=true, THEN c takes "/etc/evil"
                         => --config=/etc/evil, silently, from an argument whose
                            first token is a harmless boolean.
      -cy/etc/evil   ->  c takes "y/etc/evil"  => --config=y/etc/evil
      -project-id    ->  p takes "roject-id"   => --profile=roject-id
      -ctx           ->  c takes "tx"          => --config=tx

    ALL FOUR REACH A RESERVED FLAG AND ALL FOUR PASS THE NAME CHECKS ABOVE,
    because "yc/etc/evil" is not a member of any list. The first is the bypass:
    it defeats a tokeniser that reads only the FIRST character, which is the
    repair this guard was originally going to ship.

    MEASURED, not read off the documentation: github.com/spf13/pflag at the
    version this repo pins in go.mod, v1.0.10, and independently at v1.0.5.
    The behaviour is the '-farg' branch of pflag's parseShortArgs.

    PROVENANCE OF THE SET, BY FILE AND DECLARING FUNCTION, because a shorthand
    that is not registered cannot be clustered and one that is registered
    elsewhere would not appear here. cmd/root.go entries are cited by symbol,
    not line number, so this table does not rot as that file grows:

      -c  --config   cmd/server.go's init()  (StringVarP, local to `server start`)
      -g  --project  cmd/root.go's init()    (StringVarP, persistent)
      -p  --profile  cmd/root.go's init()    (StringVarP, persistent)
      -y  --yes      cmd/root.go's init()    (BoolVarP,   persistent)  <- NOT reserved

    THE COMPLETE SET OF SHORTHANDS REACHABLE ON `server start` HAS EXACTLY FOUR
    MEMBERS, and that number is the point rather than a detail: it is why the
    negative fixture below can be exhaustive. Obtained by walking the real cobra
    command tree in a throwaway test in package cmd, NOT from `--help`, which in
    an agent container prints the ROOT help after an "unknown command" error and
    will hand you a plausible flag list for the wrong command. Three of the four
    are reserved, so THE SET OF SHORTHANDS THAT MUST STILL BE ACCEPTED HAS
    EXACTLY ONE MEMBER: -y. The fixture asserts that one, and asserting it is
    what stops this guard from degenerating into "refuse every single-dash arg".

    --global HAS NO SHORTHAND (cmd/root.go's init() registers it via BoolVar,
    not BoolVarP), so there is no -G to cluster and none is listed. It is
    reserved by name in $setByChart and that is the only axis it can be
    reached on.

    CASE. THIS AXIS IS CASE-SENSITIVE AND THE NAME AXIS ABOVE IS NOT. That is a
    deliberate divergence from the lowercase-both-sides rule that governs the
    name lists, and the reason is that the rule's justification does not hold
    here. On the name axis, --CONFIG is an unknown flag that would crash-loop,
    so folding it into --config turns a crash into a render error and the
    message stays true. On the shorthand axis, -C IS NOT -c: pflag shorthands
    are distinct by case, measured at v1.0.10 (-C reaches a different flag
    entirely when one is registered). Folding case here would refuse -C with a
    message claiming it redirects the config load, which is false - no -C is
    registered on this command, so -C is simply unknown. A GUARD THAT FIRES FOR
    A TRUE REASON AND PRINTS A FALSE ONE IS WORSE THAN NO GUARD, because the
    operator acts on the reason. If an uppercase shorthand is ever registered,
    add the character to this list; do not add `lower`.

    WHAT THIS GUARD DOES NOT CATCH, STATED SO NOBODY READS THE FIXTURE AS
    COVERAGE: -C/x is ACCEPTED here and still crash-loops the pod, because -C is
    an UNKNOWN shorthand and pflag rejects the whole argument at startup.
    Refusing unknown shorthands would need the CLI's complete registered flag
    table, which this chart does not own and cannot see. The question this check
    answers is "does this cluster reach a flag we have a stated reason to
    refuse" - NOT "is this a valid argument". The reserved lists have always
    been a deliberately partial guard over a surface owned by another component,
    and the fixture below commits -C/x as an ACCEPT row to record that boundary
    rather than leave it as an untested absence.
*/}}
{{- $neverPassedShorthand := list "c" "g" "p" }}

{{- /*
    Shorthands that CONSUME the rest of the cluster as their value. Everything
    after one of these is a VALUE, not a flag, and must not be scanned: -cgp is
    --config=gp, and it contains no -g and no -p. A boolean shorthand consumes
    nothing and the walk continues past it, which is exactly why -yc/etc/evil
    reaches -c at all.

    Today every member of this list is also reserved, so the walk fails before it
    can stop and the stop is unreachable. IT IS WRITTEN ANYWAY, and this is not
    defensive coding for its own sake: the moment a value-taking shorthand is
    registered that is NOT reserved, its value would start being scanned as flags
    and this guard would refuse arguments that are entirely legitimate - the
    over-fire would arrive silently and look like the guard working. Deleting the
    stop makes today's tests pass and breaks that future day quietly.
*/}}
{{- $valueTakingShorthand := list "c" "g" "p" }}

{{- /*
3. THE FLAG NO LONGER EXISTS AT ALL, WHICH IS A DIFFERENT REASON FROM EVERY
   OTHER LIST ON THIS PAGE. Every list above and below guards a flag server
   start still accepts; this one does not. cmd/root.go declares no --grove flag
   any more, so it does not alias --project and it does not reach projectPath,
   which is why it is not part of the --project/-g/--profile/-p paragraph above.

   IT STAYS RESERVED ANYWAY, TO TURN A CRASH LOOP INTO A RENDER ERROR. Every
   spelling this entry matches is refused by pflag itself as an unknown flag
   or an unknown shorthand, and the CLI only reports that after the pod has
   already started. This entry catches the same argument at render time
   instead, before anything is deployed, with a message that says the flag no
   longer exists rather than describing what it used to do - the same trade
   the case-folding of --CONFIG makes above for a spelling mismatch instead
   of a removal.

   CHECKED AFTER THE CLUSTER WALK. Single-dash -grove is a -g CLUSTER that
   pflag reads as -g rove, silently setting the project; the walk below
   refuses it first and names -g. Every other spelling - --grove, --GROVE,
   and single-dash forms such as -GROVE that start with no registered
   shorthand - reaches this entry instead, which is why it is placed after
   the walk rather than restricted to the double-dash form: a dash-count
   guard here would let -GROVE and -Grove through unrefused, and pflag would
   crash-loop the hub on the unknown shorthand rather than this chart
   refusing the render.
*/}}
{{- $removedFlags := list "grove" }}

{{- /*
4. Not the lever they appear to be. Each of these is a flag an operator could
   reasonably reach for, which either aliases something the chart controls or is
   silently ignored in the configuration this chart renders. NOT verifiable
   against the rendered args - the chart emits neither - and that is why they are
   not in $setByChart, whose comment would instruct their deletion.

   Per-entry, because the two are here for different failures:

   --production binds the SAME VARIABLE as --hosted (both declared in
   cmd/server.go's init; --production is a deprecated alias). So --production=false disables hosted mode - the first
   hazard this guard was ever written for - while the operator believes they
   passed a no-op about a deprecated spelling.

   --port is the hub API port for standalone mode and is IGNORED whenever
   --enable-web is set (the --port help text in cmd/server.go's init), which this chart always sets. An
   operator moving the port with it changes nothing at all: the listener stays on
   --web-port, the probes still pass, and the flag they set has no effect they can
   observe. A silent no-op that looks like a change is worth a render error.
*/}}
{{- $aliasOrIgnored := list "production" "port" }}

{{- /*
5. THESE ARE DELIVERED THROUGH A CHANNEL OTHER THAN argv, AND argv WINS OVER IT
   SILENTLY. Four of the five are delivered by this chart and one is not, and
   that split is the paragraph. It was one claim about five flags until the
   settings rendering landed, and it is two claims now.

   DELIVERED HERE. argv is a second source for these today:

     base-url        SCION_SERVER_BASE_URL, templates/configmap-env.yaml:57,
                     reaching the container by envFrom at
                     templates/deployment.yaml:147-148.
     storage-bucket  server.storage.bucket in the rendered settings.yaml.
     db              server.database.url in the rendered settings.yaml, under
                     postgres. Landed with Cloud SQL.
     admin-emails    server.hub.admin_emails in the rendered settings.yaml, from
                     hub.adminEmails. parseAdminEmails
                     (cmd/server_foreground.go) reads argv first and consults
                     the settings file only when argv is empty.

   NOT DELIVERED HERE. Live on argv, nothing to disagree with, would simply take
   effect if passed:

     storage-dir     cfg.Storage.LocalPath, loadAndReconcileConfig
                     (cmd/server_foreground.go).
                     Arrives with the workspace share.

   THIS HEADER WAS CORRECT AND STOPPED BEING CORRECT WITHOUT THE FILE BEING
   EDITED. It read "there is no second source yet for anything to disagree with"
   and "none of them lands anywhere", which were true while the chart rendered no
   ConfigMap, no Secret and no volumes, and false the moment it rendered all
   three. The refusal at the bottom of this file went stale in the same instant
   and for the same reason, which is why they are fixed together: this header is
   that refusal's justification, and fixing one alone leaves the file arguing
   with itself. An unchanged file is not evidence that its claims about the rest
   of the chart still hold - it is how they go stale unnoticed.

   ALL FIVE STAY RESERVED, AND NOT BY INERTIA. Before removing an entry, name
   where it lands instead. For base-url, storage-bucket, db (since the Cloud SQL
   phase) and admin-emails (since hub.adminEmails), that is the first list
   above, and the answer is still not argv. For storage-dir it is nowhere yet. None of
   the five is rendered as an argument ($setByChart), none selects
   which configuration is loaded ($neverPassed), none is a flag that no longer
   exists ($removedFlags), none is inert or misnamed ($aliasOrIgnored), none
   weakens authentication ($unsafeToPass), and none is refused by the server in
   hosted mode ($refusedWhenHosted).

   The harm is present for four of the five and scheduled for the fifth.
   Passing -base-url, -storage-bucket, -db or -admin-emails today makes argv the
   silent winner over a value this chart rendered, and nothing logs the
   disagreement. -db joined that group when the Cloud SQL phase started
   rendering server.database.url, and -admin-emails when hub.adminEmails started
   rendering server.hub.admin_emails; both moves were forced rather than
   remembered: hack/verify.sh carries the delivery state as a committed number
   per flag and goes red when a channel appears without this paragraph being
   re-tensed in the same diff. Passing storage-dir today changes a setting
   nothing else sets; the same silent overriding starts the day its channel
   lands, with no edit here to mark it. The
   asymmetry is what decides it - reserving costs an operator a flag they have no
   reason to want, un-reserving is a deliberate act with a place to record itself
   (see the closing paragraph), and reserving after the fact requires somebody to
   notice.

   Not verifiable against the rendered arguments, by construction - the rendered
   argument list is where these must NOT appear. Check them against the channel,
   which hack/verify.sh now does: it asserts the first list against the render and
   the second against its absence, so moving an entry between the two lists
   without moving the code, or the reverse, is a red test rather than a paragraph
   nobody re-reads.

   NAME THE CHANNEL WHEN YOU ADD AN ENTRY, because it is not the same channel for
   every entry and the precedence differs. admin-emails, db, storage-bucket and
   storage-dir belong to the settings file; base-url belongs to the
   SCION_SERVER_BASE_URL environment variable.

   Precedence for base-url, read from the hub rather than assumed, because "two
   sources" only matters if one of them silently loses (see the server config
   reference, "Web Base URL" and "Hub Endpoint Resolution", for the full rules):

     cmd/server_web_base_url.go, resolveWebBaseURL (the OAuth redirect base)
       --base-url, else SCION_SERVER_BASE_URL, else SCION_SERVER_HUB_ENDPOINT,
       else server.hub.public_url from the global settings file, else (hosted,
       Cloud Run IAP audience) the IAP-derived URL, else
       http://localhost:<web-port>
     cmd/server_foreground.go, resolveHubEndpointFrom (the URL agents dial)
       --base-url, else SCION_SERVER_HUB_ENDPOINT, else SCION_SERVER_BASE_URL,
       else server.hub.public_url from the settings file, else the fallbacks

   ARGV BEATS THE ENVIRONMENT AT BOTH SITES, and the environment variable is
   one this chart renders, so an argv --base-url shadows a live value rather
   than a hypothetical one, with no error and, unless
   --debug is on, no log line either. The two sites also rank
   SCION_SERVER_BASE_URL and SCION_SERVER_HUB_ENDPOINT in opposite orders, so
   setting both (for example through hub.extraEnv) can give the OAuth redirect
   and the agent endpoint two different base URLs in one process, each correct
   by its own rule.

   That is why this entry is reserved rather than merely discouraged. A later
   phase may still choose argv as the delivery channel for base-url, and this
   list is where it says so: move the entry, do not add a second emitter beside
   the existing one. --config is the one flag that CANNOT be promoted this way,
   which is why it sits in $neverPassed instead: the condition under which
   --config stops being read is a non-nil top-level server: key in the global
   settings document, and that key is exactly what the configuration phase
   delivers (see the $neverPassed comment). Choosing --config as a delivery
   channel would disable it.
*/}}
{{- $ownedByConfig := list "admin-emails" "base-url" "db" "storage-bucket" "storage-dir" }}

{{- /*
6. These weaken authentication or place credentials where they can be read.

   PER-ENTRY, WITH THE EFFECT TRACED, because "unsafe" was the entire stated
   reason for four flags until round 4 and an unexplained reservation is the kind
   that gets deleted by whoever first wants the flag. All four are declared on
   serverStartCmd, so all four reach this command.

   ALL FOUR ARE LIVE AT THIS HEAD. Unlike $ownedByConfig above, nothing here is
   forward-looking: each of these takes effect today, on this chart, as rendered.

   --session-secret (cmd/server.go, init) is the signing key for the web session
   cookie store and the hub's JWT signing keys. Two harms, not one. It is a
   credential on argv, readable by anyone who can read the pod spec - which the
   credential guard below would also catch, but only if the operator's value
   happens to look like a credential, and a passphrase does not. And it PRE-EMPTS
   the delivery channel: resolveSessionSecret (cmd/server_foreground.go)
   takes the flag first and only falls back to SCION_SERVER_SESSION_SECRET, so an
   argv value silently outranks the Secret-backed environment variable the
   session-secret phase mounts. THAT CHANNEL IS NOT THE SECRET THIS CHART ALREADY
   RENDERS, and the distinction is worth the sentence: this chart renders a Secret
   holding settings.yaml, and the settings file has no session-secret key at all:
   there is no such field anywhere in V1ServerConfig, and resolveSessionSecret
   reads exactly three sources in order - the flag, SCION_SERVER_SESSION_SECRET,
   then bare SESSION_SECRET for compatibility - none of which is a file. So the
   presence of a Secret in the rendered output says nothing about
   this claim, which stays forward-tensed until SCION_SERVER_SESSION_SECRET is
   emitted. Measured at this head: zero occurrences of SESSION_SECRET in every
   permutation's render.

   --dev-auth (cmd/server.go, init) IS A DIRECT WRITE TO cfg.Auth.Enabled IN
   loadAndReconcileConfig (cmd/server_foreground.go), AND THE DANGEROUS DIRECTION IS TRUE, NOT
   FALSE. Worth stating explicitly because the natural reading is backwards. The
   workstation defaults that would turn dev auth on (applyWorkstationDefaults,
   cmd/server_config.go, and the cfg.Auth.Enabled assignment beside its call in
   loadAndReconcileConfig) are BOTH inside an if !hostedMode block, and this chart renders --hosted, so they
   do not run: cfg.Auth.Enabled is false here and --dev-auth=false merely restates
   the default. Passing --dev-auth (or =true) is what changes something - it
   satisfies the cfg.Auth.Enabled gate in runServerStart and initialises dev-token authentication in a hosted
   deployment, standing an auto-generated static token up beside the real identity
   path. That one is not silent (the same block logs a warning in hosted mode), but a
   warning in a log nobody reads is not a control, and a render error is.

   --enable-test-login (cmd/server.go, init) is wired to the web server in
   initWebServer (cmd/server_foreground.go) and gates POST /api/v1/auth/test-login
   (registered in WebServer.registerRoutes, pkg/hub/web.go). The route is always mounted and the flag is the gate:
   WebServer.handleTestLogin (pkg/hub/handlers_test_login.go) returns 403 unless it is set, after which
   the handler mints a user session behind a challenge token rather than the
   configured identity provider. Also warned about in initWebServer, and the same
   answer applies.

   --test-mode=<level>:<hub id> (cmd/server_test_admin_gate.go) selects the
   hub-issued test identity level of a designated test hub (ptone/scion#4240):
   off, member, admin or super-admin. It is never accepted through hub.args. The
   ONE way this chart sets it is the dedicated value hub.testIdentities.enabled
   (default false), which renders exactly --test-mode=member:<hub.hubId> and
   nothing else, so no chart value can render an admin level (gate condition
   G9): Helm deployments are the hosted path, and the admin levels are for
   dedicated test hubs only. The member level also needs server.hub.class: test
   (hub.hubClass) and a test infrastructure marker written offline by an
   operator with `scion server test-infra mark`; the binary refuses to start
   without them. See the conditional beside $setByChart below.

   --enable-test-identities, --enable-test-admin-identities and
   --enable-test-super-admin-identities are the flags --test-mode replaced. The
   binary refuses them at startup; they stay here so the render refuses them
   first.

   --web-assets-dir (cmd/server.go, init) replaces the embedded web UI with a
   directory served straight off the container filesystem: NewWebServer (pkg/hub/web.go)
   stores it and WebServer.serveStaticAsset hands it to
   http.FileServer(http.Dir(...)). It is here
   rather than in $ownedByConfig because the hazard is not a second source for a
   value - it is that the served asset tree stops being the audited one that was
   built into the image.
*/}}
{{- $unsafeToPass := list "session-secret" "dev-auth" "enable-test-login" "web-assets-dir" "test-mode" "enable-test-identities" "enable-test-admin-identities" "enable-test-super-admin-identities" }}

{{- /*
REFUSED BY THE SERVER IN HOSTED MODE ($refusedWhenHosted).

   --enable-debug-endpoints (cmd/server.go, init) is for local development only.
   loadAndReconcileConfig (cmd/server_foreground.go) refuses it in hosted mode,
   and this chart always renders --hosted, so passing it would only fail the pod
   at startup. Refusing it here reports the same problem at render time instead.
*/}}
{{- $refusedWhenHosted := list "enable-debug-endpoints" }}

{{- /*
ADJUDICATED AND DELIBERATELY NOT RESERVED. The six lists above say what is
refused; a reader auditing them for COMPLETENESS needs to know which flags were
considered and let through, or they re-derive the same six every time. Round 4
raised these by name. None is reserved, and the ground is given per flag rather
than as one blanket sentence, because a blanket sentence is what would survive a
change that falsified it.

  --no-auto-migrate (cmd/server.go, init). RAISED AS THE ONE MOST LIKELY TO
    INTERACT WITH THE STARTUP BUDGET. IT DOES NOT, and that is the finding, not
    an absence of one: it gates only the in-process upgrade of a LEGACY raw-SQL
    hub.db to the Ent schema (maybeMigrateLegacySQLite, cmd/server_foreground.go,
    which errors out
    when it finds one and the flag is set). CompositeStore.Migrate - the ordered
    sequence assertStartupBudget is written against - is not behind it and runs
    either way. A fresh GKE pod has no legacy hub.db, so the flag is inert here.
  --debug (cmd/server.go, init). Logging verbosity. Note it SHADOWS the persistent
    --debug registered in cmd/root.go's init(): a local flag of the same name
    wins, so this sets enableDebug and not debugMode. Harmless either way, and
    recorded only so the duplicate is not mistaken for a finding later.
  --runtime-broker-port (cmd/server.go, init). Sets cfg.RuntimeBroker.Port
    (loadAndReconcileConfig, cmd/server_foreground.go). The chart renders --enable-runtime-broker but
    no port, exposes no broker port on the Service and points no probe at one, so
    moving it stays internally consistent inside the pod.
  --template-cache-dir, --template-cache-max (cmd/server.go, init). Cache
    location and size. No auth, config-selection or credential surface.
  --simulate-remote-broker (cmd/server.go, init). Test-path selector that skips
    co-located optimisations. Degrades performance, weakens nothing.

IF YOU ARE ADDING TO THIS BLOCK, the bar is the one axis (d) sets: a flag stays
off the reserved lists when no harm was FOUND, not when none was looked for. Say
which it was.
*/}}

{{- /*
THE INVARIANT THAT MAKES $setByChart SELF-CHECKING, IN BOTH DIRECTIONS.

$setByChart and the flags rendered above must be the SAME SET. Two containments,
four lines, and they catch opposite mistakes:

  A. rendered is a subset of $setByChart - catches a flag the chart passes that
     nobody reserved. The list was incomplete twice this way: six flags the chart
     itself renders (foreground, enable-hub, enable-runtime-broker, enable-web,
     auto-provide, global) were missing, and because pflag is last-wins an
     operator could append --enable-runtime-broker=false and get a hub that stays
     Ready, keeps its RBAC, and can never launch an agent.

  B. $setByChart is a subset of rendered - catches a member the chart claims to
     set and does not. Two entries sat here that the chart never emitted, under
     the comment above telling the maintainer to delete entries not present in
     the rendered args: a deletion instruction pointed at two live guards, one of
     them --production, whose removal reopens disable-hosted-mode because it
     binds the same variable as --hosted. They are in $aliasOrIgnored now, and
     direction B is what keeps them out rather than the comment.

A alone was implemented first and would not have caught B's case at all. Both
mistakes are the same mistake - the list and the render drifting - and one
containment only ever sees one direction of drift.

DIRECTION B IS MEANINGFUL FOR $setByChart AND FOR NO OTHER LIST. The other five
are reserved precisely BECAUSE the chart does not render them, so for them the
empty intersection is the expected steady state forever. That is what the split
into reasons bought beyond documentation: it isolated the one group whose
membership is a checkable claim about this file, and made it checkable.

Both run against the chart's own arguments only, before hub.args is appended, so
they assert a property of THIS FILE rather than of operator input.

IF A LATER PHASE RENDERS A FLAG CONDITIONALLY, BUILD $setByChart BESIDE THE
RENDER - append to both inside the same if - rather than weakening either
containment. I had argued for keeping A one-directional on the grounds that B
would fire on a legitimate conditional flag; that was the wrong trade. It buys a
future convenience with a present hole, and the convenience is available anyway
by keeping the list and the command in step, which is the thing being asserted.

CONSIDERED AND REJECTED: deriving $setByChart from $args. It would make both
containments true by construction and delete this block, and that is precisely
the objection - DERIVING ONE SIDE OF A COMPARISON FROM THE OTHER PRODUCES A CHECK
THAT CANNOT FAIL. Both directions become tautologies over a set defined as the
thing they are compared against, and the render stays green forever whatever the
command does.

That is a different move from removing a coupling, though the two look identical
in a diff. service.port and hub.webPort need no assertion because targetPort: http
means there is no longer anything to violate - the INVARIANT is gone. Deriving
this list would leave the invariant exactly as breachable as it is now and delete
only the CHECK. Prefer the first; refuse the second.

A second and lesser objection, kept because it is independently true: the
derivation silently expands the operator-facing reserved set every time a
maintainer adds a flag to the command, which is a contract change with nothing
announcing it.

The explicit list is the statement; these two checks are what keep the statement
true.

KNOWN LIMIT OF THE SCAN BELOW: it classifies an element as a flag by a leading
"-", so a flag whose VALUE is in the next element and itself starts with "-"
would be counted as a flag of its own, and direction A would report a chart
defect naming something that is not a flag. Nothing the chart renders today
looks like that - every space-separated value is an address, a port or a path -
and the failure is loud, immediate and names the offending token, so it cannot
ship silently. THE REMEDY IF IT EVER FIRES: walk $args pairwise, remembering
whether the previous element was a flag that takes a separate value, instead of
testing each element independently. Written down rather than pre-implemented,
because the pairwise walk needs a list of which flags take values, and that list
would be a third thing to keep in step with the command.
*/}}
{{- /*
CONDITIONAL CHART FLAG: hub.testIdentities.enabled renders
--test-mode=member:<hub.hubId> and nothing else. The level is the literal
"member": no value reaches it, so the chart cannot render admin or super-admin.
Appended to $args and $setByChart inside the same if, as the block above asks, so
both containments keep holding. hub.args can never carry it: it is in
$unsafeToPass, and when the chart renders it it is in $setByChart too. Only a
real boolean true enables it (the schema types the value as boolean). Unless
config.existingSecret supplies the settings file, it also needs
hub.hubClass: test (rendered as server.hub.class), because the binary refuses
--test-mode=member on a hub whose class is not test; the render fails first
rather than shipping a crash-looping Deployment.
*/}}
{{- if eq (toString (dig "testIdentities" "enabled" false .Values.hub)) "true" }}
{{- if and (not .Values.config.existingSecret) (ne (toString (dig "hubClass" "" .Values.hub)) "test") }}
{{- fail "hub.testIdentities.enabled=true requires hub.hubClass: test. The hub refuses --test-mode=member unless server.hub.class is test (and a test infrastructure marker for this hub id is in the database, written offline by an operator with `scion server test-infra mark`)." }}
{{- end }}
{{- $args = append $args (printf "--test-mode=member:%s" (include "scion-hub.hubId" .)) }}
{{- $setByChart = append $setByChart "test-mode" }}
{{- end }}
{{- $renderedFlags := list }}
{{- range $chartArg := $args }}
{{- if hasPrefix "-" $chartArg }}
{{- $chartFlag := lower (trimPrefix "-" (trimPrefix "--" (first (splitList "=" $chartArg)))) }}
{{- $renderedFlags = append $renderedFlags $chartFlag }}
{{- if not (has $chartFlag $setByChart) }}
{{- fail (printf "chart defect, not a values error: scion-hub.hubArgs renders -%s but $setByChart does not list it, so hub.args could append a second copy and pflag - which is last-wins - would silently take the operator's value over the chart's. Add %q to $setByChart in _helpers.tpl." $chartFlag $chartFlag) }}
{{- end }}
{{- end }}
{{- end }}
{{- range $listed := $setByChart }}
{{- if not (has $listed $renderedFlags) }}
{{- fail (printf "chart defect, not a values error: $setByChart lists %q but scion-hub.hubArgs does not render it, and that list's stated reason for reserving a flag is that the chart sets it. Do NOT fix this by deleting the entry - a reserved flag the chart does not render may still be dangerous to accept, and deleting it would silently reopen whatever it was guarding. Move it to the list whose reason actually applies ($neverPassed, $removedFlags, $aliasOrIgnored, $ownedByConfig, $unsafeToPass or $refusedWhenHosted), or render it. If a later phase renders it conditionally, append to $setByChart inside the same conditional." $listed) }}
{{- end }}
{{- end }}
{{- range $raw := .Values.hub.args }}
{{- $arg := toString $raw }}
{{- if ne $arg (trim $arg) }}
{{- fail (printf "hub.args entry %q has leading or trailing whitespace. pflag would read it as a positional argument rather than a flag, and the hub would crash-loop instead of failing here." $arg) }}
{{- end }}
{{- if and (hasPrefix "-" $arg) (regexMatch "[[:space:]]" $arg) }}
{{- fail (printf "hub.args entry %q contains whitespace. Pass a flag and its value as two separate array elements. If the VALUE itself contains whitespace - a PEM block, a multi-line banner - splitting will not help: it does not belong on argv at all, where it is readable by anyone with pod read access, and a later phase delivers values like that through a Secret or an environment value instead." $arg) }}
{{- end }}
{{- /*
Lowercased before the lists are consulted: pflag is case-sensitive, so --CONFIG
would crash-loop as an unknown flag rather than reach either loader. This turns
that crash-loop into a render error. The name axis lowercases too, and did before
this did, which is how the inconsistency was found.

"Rather than reach either loader" is doing deliberate work and replaced "rather
than redirect the config load". The old wording used the one verb the $neverPassed
comment 260 lines above spends four paragraphs establishing is wrong, so the file
contradicted itself and the next reader would have resolved it in whichever
direction was less work. Naming the routes instead of picking a verb is the fix
that stays correct: --config reaches a sole-source substitution on one path and an
overlay on the other, and no single verb covers both.
*/}}
{{- if hasPrefix "-" $arg }}
{{- $flagRaw := trimPrefix "-" (trimPrefix "--" (first (splitList "=" $arg))) }}
{{- $flag := lower $flagRaw }}
{{- if has $flag $setByChart }}
{{- fail (printf "hub.args may not contain -%s: the chart renders it, and pflag is last-wins, so this would silently replace the chart's value rather than conflict with it - disabling hosted mode, unbinding the listener, taking the daemon fork so PID 1 exits, leaving /readyz unregistered, or leaving the runtime broker off in a pod that still reports Ready and can never launch an agent." $flag) }}
{{- end }}
{{- if has $flag $neverPassed }}
{{- fail (printf "hub.args may not contain -%s: it changes which configuration the hub selects, and the chart's guarantee is that the configuration in force is the configuration it rendered. -config and -c either replace the hub's whole server section with one read from the directory they name - not from the file named on the flag - or layer a file over it, depending on which loader is reached; and once the global settings document carries a non-nil top-level server: key, the same flag is accepted and ignored instead. That key is the trigger, not the existence of any file. All three outcomes are silent: no warning, no log line, nothing observable from the running pod. -project and -g change which project's settings supply the CLI's own behaviour, including whether it runs non-interactively. -profile has no effect on this command today and is reserved against acquiring one. In every case the rendered values keep reporting the operator's intent while the process may not be following it." $flag) }}
{{- end }}
{{- if has $flag $aliasOrIgnored }}
{{- fail (printf "hub.args may not contain -%s: it is not the lever it looks like. -production is a deprecated alias bound to the same variable as -hosted, so passing it can disable hosted mode; -port is ignored whenever -enable-web is set, which this chart always sets, so passing it changes nothing observable. The chart renders neither, which is why this is a separate reservation and not a stale entry." $flag) }}
{{- end }}
{{- if has $flag $ownedByConfig }}
{{- fail (printf "hub.args may not contain -%s: this setting has a delivery channel other than argv - the settings file, or for base-url the SCION_SERVER_BASE_URL environment variable - and argv silently wins over both, so an argv copy is a second and invisible source for one value, with nothing reporting the disagreement. Four of the five are live in this release: -base-url is shadowed onto the SCION_SERVER_BASE_URL this chart renders, and -storage-bucket, -db and -admin-emails onto server.storage.bucket, server.database.url and server.hub.admin_emails in the settings file it renders, so passing any of them makes argv the winner over a value set here. The fifth, -storage-dir, has no second source in this release and would simply take effect; it stays reserved because the channel arrives on a schedule and reserving after the fact requires somebody to notice." $flag) }}
{{- end }}
{{- if has $flag $unsafeToPass }}
{{- fail (printf "hub.args may not contain -%s: it weakens authentication or places credential material where anyone with pod read access can read it." $flag) }}
{{- end }}
{{- if has $flag $refusedWhenHosted }}
{{- fail (printf "hub.args may not contain -%s: the server refuses it in hosted mode, which this chart always renders." $flag) }}
{{- end }}
{{- /*
   THE CLUSTER WALK. See the $neverPassedShorthand comment for the pflag
   behaviour, the measured rows, the flag-table provenance and the case rule.

   ONLY for a SINGLE-dash argument: `--yc` is a long flag named "yc" and pflag
   does not cluster it, so applying this to `--` forms would refuse names that
   merely happen to contain a reserved letter. $flagRaw is already the cluster -
   its `--` trim is a no-op here and its `-` trim removes the one dash - and it
   is the ORIGINAL case, which this axis requires.

   The walk carries its own stop flag in a dict because a Helm range cannot
   break. $scan is scoped to this argument.
*/}}
{{- if not (hasPrefix "--" $arg) }}
{{- $scan := dict "stopped" false }}
{{- range $ch := splitList "" $flagRaw }}
{{- if not $scan.stopped }}
{{- if has $ch $neverPassedShorthand }}
{{- fail (printf "hub.args entry %q may not be passed: pflag reads a single-dash argument as a CLUSTER of one-character shorthands, and the character %q in it is the reserved shorthand -%s. THE CLUSTER IS THE REASON THIS IS REFUSED - the argument does not have to start with the reserved character, and it does not have to look like a flag name at all. pflag walks the cluster left to right and the first shorthand that takes a value consumes the ENTIRE remainder as its value, with no = and no space required: -yc/etc/evil sets yes AND then --config=/etc/evil. See the reserved-flag comment for why -%s is reserved; the hazard is that one and this entry reaches it by a spelling the name checks cannot see. If you need the boolean shorthands, pass them as separate array elements: -y on its own is accepted." $arg $ch $ch $ch) }}
{{- end }}
{{- if has $ch $valueTakingShorthand }}
{{- $_ := set $scan "stopped" true }}
{{- end }}
{{- end }}
{{- end }}
{{- end }}
{{- if has $flag $removedFlags }}
{{- fail (printf "hub.args may not contain -%s: scion server start no longer has this flag, so the hub would exit with an unknown-flag error and the pod would crash-loop. Remove it from hub.args." $flag) }}
{{- end }}
{{- /*
   $flagRaw, NOT $flag. The reserved-name lists above are matched case-insensitively
   and need the lowered form; this check needs the ORIGINAL case, because it splits
   camelCase humps to find the final segment and $flag has already flattened
   adminToken to admintoken. Passing $flag here left --adminToken accepted while the
   positional path one branch below rejected it -- the guard was switched off by its
   caller, which is the defect class this file exists to prevent, reached by handing
   a helper a pre-normalised argument. Measured before and after.
*/}}
{{- include "scion-hub.assertNoCredentialName" (dict "name" $flagRaw "source" "hub.args flag") }}
{{- else if contains "=" $arg }}
{{- /*
A POSITIONAL IS IGNORED BY pflag, BUT ITS TEXT IS STILL ON argv.

The reserved-list checks above are deliberately flag-only: pflag does not read a
positional as a flag, so `global` or `c` alone cannot replace anything the chart
set, and failing the render on them was a false positive that blocked legitimate
values. That reasoning is sound for the BARE word, and the bare word is the
benign member of the class.

It does not extend to `name=value`. Nothing is SET - pflag still ignores it - but
`session-secret=hunter2` puts the secret in the pod spec and in /proc/1/cmdline,
readable by anyone with pod read access. That is the same harm $unsafeToPass and
the value axis below exist to prevent, reached by a spelling that skips both.

So the name axis, and only the name axis, runs on the left of the `=`. It judges
the NAME, so it stays silent on `global=y` and `token-ttl=5m` and fires on names
whose trailing hyphen-separated word says the value is credential material. No
list is consulted here on purpose: a positional cannot misconfigure the hub, it
can only expose, so exposure is the only thing worth failing on.

That is the whole of what this catches, and the limit is worth stating because
the axis it leans on is narrow. It does NOT catch a credential passed with no
name at all - a bare positional `hunter2` - and it cannot: there is no sound way
to recognise an arbitrary high-entropy string without failing renders that are
fine. The value axis below is not a backstop for that either. It matches URL and
query-string credentials and known prefixes, so it is silent on any secret whose
shape is unremarkable, and separately on any secret containing a character the
userinfo encoder rewrites - which is most of what a password policy would call
strong. Detect by structure, never by matching the value.

The name is trimmed before it is judged. `regexMatch` is anchored, so a derived
name that kept a trailing space could not match the credential pattern and
`session-secret =hunter2` rendered clean with the secret on argv. Neither
whitespace guard above reaches that spelling: the trim check at the top compares
the whole entry and this one's ends are ordinary characters, and the whitespace
check is flag-only, which a positional never enters.

Do not "simplify" this by moving it back inside the hasPrefix block. It exists
precisely because that block does not run for this spelling.

The underscore is translated rather than passed through, which the name axis
asks every caller to decide and which the FLAG path above deliberately does not
do. The two answers differ because the reasons differ. On the flag path an
underscore is a real error - no flag on `server start` has one, so pflag would
reject --some_var and the hub would crash-loop - and failing says so at render
time. A positional is never parsed as a flag, so there is no crash-loop to warn
about and that reason does not transfer. Passing `some_var=value` through
untranslated failed the render with a message telling the operator to translate
before calling, which is advice addressed to this line, not to them: a false
positive of exactly the kind the hasPrefix fix was written to remove. Translated,
`some_var=value` renders and `session_secret=hunter2` fails for its real reason.
*/}}
{{- /*
   NOT lowered here, deliberately. The helper lowers for itself, and it now
   splits camelCase humps BEFORE lowering -- pre-lowering would flatten
   adminToken to admintoken and hand the helper a name with no boundary left to
   find. The "_" to "-" translation stays: this is the env-var-shaped path, and
   the helper treats a raw underscore as a caller error rather than a separator.
*/}}
{{- include "scion-hub.assertNoCredentialName" (dict "name" (replace "_" "-" (trim (first (splitList "=" $arg)))) "source" "hub.args positional") }}
{{- end }}
{{- $args = append $args $arg }}
{{- end }}
{{- range $arg := $args }}
{{- include "scion-hub.assertNoCredential" (dict "value" $arg "source" "hub.args entry") }}
{{- end }}
{{- toYaml $args }}
{{- end }}

{{/*
=============================================================================
Configuration intake: the rendered settings.yaml
=============================================================================

The hub is configured by a settings.yaml file, not by SCION_SERVER_* environment
variables. That is not a style preference.

THE RULE, MEASURED. On the path this chart uses, loadGlobalConfigFromSettings
calls applyEnvOverrides (pkg/config/hub_config.go), which resolves Layer-0
SCION_SERVER_* names through the server env mapping table
(pkg/config/server_env_table.go) via envKeyToConfigKey. That table maps both
canonical collapsed spellings and legacy underscored aliases to the same
GlobalConfig field:

  SCION_SERVER_DATABASE_DRIVER          -> database.driver          BINDS
  SCION_SERVER_DATABASE_URL             -> database.url             BINDS
  SCION_SERVER_DATABASE_MAXOPENCONNS    -> database.max_open_conns  BINDS (canonical)
  SCION_SERVER_DATABASE_MAX_OPEN_CONNS  -> database.max_open_conns  BINDS (alias)
  SCION_SERVER_OIDC_LOGIN_ISSUER_URL    -> oidcLogin.issuerUrl      BINDS (alias)

Unmatched SCION_SERVER_* names do not bind and are warned at startup
(WarnUnmatchedSettingsEnv, pkg/config/unmatched_env.go). Bound Layer-0 names
are applied AFTER settings.yaml and win, so the hub runs a configuration this
chart never rendered and its guards never saw.
*/}}

{{/* Name of the Secret holding the rendered settings.yaml. */}}
{{- define "scion-hub.settingsSecretName" -}}
{{- if .Values.config.existingSecret }}
{{- .Values.config.existingSecret }}
{{- else }}
{{- printf "%s-settings" (include "scion-hub.fullname" .) }}
{{- end }}
{{- end }}

{{/*
The hub's state directory: hub.home plus /.scion.

Not configurable independently, and there is no lever that separates the config
file from the rest of it. The path is os.UserHomeDir() + "/.scion", hardcoded -
there is no SCION_HOME and no config-path flag - and settings.yaml, storage/,
templates/ and scion-token all live in it. That is why the directory is backed
by a writable emptyDir and only the one file inside it is read-only.
*/}}
{{- define "scion-hub.scionDir" -}}
{{- printf "%s/.scion" (trimSuffix "/" .Values.hub.home) }}
{{- end }}

{{/* Name of the ConfigMap holding the process environment. */}}
{{- define "scion-hub.envConfigMapName" -}}
{{- printf "%s-env" (include "scion-hub.fullname" .) }}
{{- end }}

{{/*
The externally reachable hub URL, as SCION_SERVER_BASE_URL.

Required, and required to be https://. Absence only warns: the hub falls back to
http://localhost:<port>, which agents cannot reach, and - because the session
cookie's Secure attribute is literally strings.HasPrefix(baseURL, "https://") -
an http:// value silently serves session cookies without Secure.

The design conditions the https:// requirement on ingress.enabled. Ingress does
not exist in this chart yet, and there is no plaintext deployment of it, so the
requirement is unconditional here. If a non-TLS path is ever added, relax it
then, deliberately.
*/}}
{{- define "scion-hub.baseUrl" -}}
{{- $url := required "hub.baseUrl is required: the externally reachable URL of the hub, e.g. https://hub.example.com. Without it the hub falls back to http://localhost:<port>, which agents cannot reach." .Values.hub.baseUrl }}
{{- if not (hasPrefix "https://" $url) }}
{{- fail (printf "hub.baseUrl must start with https://, got %q. The session cookie's Secure attribute is derived from this prefix, so a plaintext base URL silently ships session cookies without Secure." $url) }}
{{- end }}
{{- $url }}
{{- end }}

{{/*
Reject any operator-supplied environment variable that would desynchronise the
chart's guards from the hub's configuration.

THE REASON CHANGED AND THE REFUSAL DID NOT. This guard used to be defended on the
grounds that SCION_SERVER_DATABASE_* and SCION_SERVER_OIDC_* are "unreachable by
any spelling". That is FALSE - see the intake section above - and a guard
defended by a false premise gets deleted the moment somebody checks the premise.
gd-p2-dev and gd-p3-dev checked it, from opposite ends, against a passing test in
the repo.

THE HARM, MEASURED THROUGH THE HUB. applyEnvOverrides runs AFTER settings.yaml is
loaded (its call in loadGlobalConfigFromSettings, pkg/config/hub_config.go)
and wins, so a bound SCION_SERVER_DATABASE_
variable silently overrides the file this chart renders. Measured: minimal's
settings.yaml says driver: sqlite; with SCION_SERVER_DATABASE_DRIVER=postgres in
the environment, config.LoadGlobalConfig reports driver "postgres",
isHADeployment (cmd/server_foreground.go) flips to TRUE, and the hub aborts
at the hosted HA preflight - from a release whose HA checks never ran, because
scion-hub.haRoutes reads .Values.database.driver, which still says sqlite.

That is the harm and it is specific to this chart: the chart's guards reason
about the configuration the chart RENDERED, and this variable changes the
configuration the hub RUNS. Every premise those guards rest on stops being true,
and nothing anywhere reports it.

The chart's own templates emit no such variable; hub.extraEnv is the one place an
operator could add one, and these two prefixes are the most likely mistake
because they are the settings a chart most wants to deliver.
*/}}
{{- define "scion-hub.assertExtraEnv" -}}
{{- /*
THE SHADOW LIST IS READ OUT OF THE RENDERED ConfigMap, NOT WRITTEN DOWN HERE.
It was written down here, and it was already wrong: it named four variables while
configmap-env.yaml emitted six, so SCION_SERVER_ADMIN_MODE and
SCION_SERVER_MAINTENANCE_MESSAGE could be shadowed silently - the two that are
emitted conditionally, which is to say the two a hand-maintained list was always
going to miss.

Rendering the ConfigMap and taking its keys makes the two lists the same list.
Adding a variable to the ConfigMap without adding it to this guard stops being
expressible, which is the only version of "keep these in sync" that is a
mechanism rather than a request. It also gets the conditional keys exactly
right: when hub.adminMode is unset the chart emits nothing to shadow, and an
extraEnv entry of that name is legitimately allowed.

POD_NAMESPACE is the one literal, and it has to be. It is not in the ConfigMap -
it is a fieldRef in the container's env list, which cannot be rendered from here
without the Deployment rendering itself. hack/verify.sh closes that by reading
the shadowable names back out of the rendered manifest, ConfigMap keys and
container env entries alike, and asserting this guard refuses every one of them.

POD_NAME is the deliberate exception. The chart sets it from metadata.name only
when hub.extraEnv does not (templates/deployment.yaml), because hub.extraEnv was
the documented way to provide it before the chart did, and refusing it here
would fail the upgrade of every release that followed that advice. Nothing is
shadowed: the operator's entry replaces the chart's rather than duplicating it.
hack/verify.sh pins both cases.
*/}}
{{- $envDoc := fromYaml (include (print .Template.BasePath "/configmap-env.yaml") .) }}
{{- $shadowable := concat (keys (default dict $envDoc.data)) (list "POD_NAMESPACE") }}
{{- if trim (toString ((.Values.conduit | default (dict)).existingPeerSecret | default "")) }}
{{- $shadowable = append $shadowable "SCION_SERVER_HUB_CONDUIT_PEERSECRET" }}
{{- end }}
{{- if lt (len $shadowable) 5 }}
{{- fail (printf "the environment ConfigMap rendered %d keys, which is fewer than the chart is known to emit unconditionally - hub.extraEnv's shadow guard derives its list from those keys and would be checking almost nothing." (len (default dict $envDoc.data))) }}
{{- end }}
{{- range $entry := .Values.hub.extraEnv }}
{{- $name := toString (dig "name" "" $entry) }}
{{- if regexMatch "^SCION_SERVER_(DATABASE|OIDC|OIDCLOGIN|SECRETS)_" (upper $name) }}
{{- fail (printf "hub.extraEnv may not set %s (SCION_SERVER_DATABASE_*, SCION_SERVER_OIDC_*, SCION_SERVER_OIDCLOGIN_* and SCION_SERVER_SECRETS_* are refused). SCION_SERVER_* variables are resolved through the server env mapping table (pkg/config/server_env_table.go), which binds canonical names and legacy underscored aliases alike (for example SCION_SERVER_DATABASE_DRIVER, SCION_SERVER_DATABASE_URL, SCION_SERVER_DATABASE_MAXOPENCONNS, and its alias SCION_SERVER_DATABASE_MAX_OPEN_CONNS). Bound Layer-0 variables are applied AFTER settings.yaml is loaded (applyEnvOverrides, pkg/config/hub_config.go) and win, so the hub runs a configuration this chart did not render and this chart's guards did not see: set the driver to postgres this way and the chart's Cloud SQL, GCS, and effective-HA checks never run, leaving the hub with an unvalidated database configuration at startup. Configure the database through the chart's database.* values or config.extra (rendered into settings.yaml at server.database) instead. The same holds for SCION_SERVER_SECRETS_BACKEND, which binds to server.secrets.backend after settings.yaml and can select gcpsm with no project, a hub that only logs the backend error and runs with no secret backend; configure it through secrets.backend and secrets.gcpsm, which render server.secrets." $name) }}
{{- end }}
{{- /*
TWO NAMES THAT REACH THE SETTINGS DOCUMENT THROUGH THE KOANF ENV LAYER, refused
here rather than modelled. LoadVersionedSettings (pkg/config/settings_v1.go)
loads SCION_* environment variables on top of settings.yaml, so these do more
than the registry check in scion-hub.settings can see from the rendered file:

  SCION_ACTIVE_PROFILE overrides active_profile, so the profile whose
  image_registry the hub resolves is not the one the chart read. Refused in
  every form, literal or valueFrom. Set active_profile through config.extra -
  which assertNoExtraCollision refuses today, because the chart writes it - or
  not at all.

  SCION_IMAGE_REGISTRY or SCION_MAINTENANCE_IMAGE_REGISTRY with an empty literal
  value. An empty variable is not a registry: SCION_IMAGE_REGISTRY is read
  directly as the node env layer and an empty value sets nothing, and
  SCION_MAINTENANCE_IMAGE_REGISTRY applies only to maintenance builds. An
  empty entry is almost always a mistake, so it is refused rather than
  ignored, and the two names follow one rule. An entry with no value and no
  valueFrom is the same empty string to Kubernetes and is refused too. A
  non-empty SCION_IMAGE_REGISTRY is accepted and counts as a registry source;
  a valueFrom is accepted unread.

Applied here, in the extraEnv guard, so that it also holds under
config.existingSecret, where the settings file is the operator's but the
environment is still the chart's.
*/}}
{{- if eq $name "SCION_ACTIVE_PROFILE" }}
{{- fail "hub.extraEnv may not set SCION_ACTIVE_PROFILE: hosted profiles (active_profile, profiles, runtimes) are retired in favor of flat server.broker.instances, and SCION_ACTIVE_PROFILE would override settings.yaml past the chart's settings validation." }}
{{- end }}
{{- /*
SCION_SERVER_HUB_CONDUIT_INTERNAL* (internal_listen, internal_advertise and the
internal_tls_* files and server name) binds over the rendered settings.yaml, so
it would set the relay listener or its TLS past this chart's relay checks.
Refused in every form, matched case-insensitively.
*/}}
{{- if hasPrefix "SCION_SERVER_HUB_CONDUIT_INTERNAL" (upper $name) }}
{{- fail (printf "hub.extraEnv may not set %s: it would override the relay listener or its TLS settings (server.hub.conduit.internal_*) over the rendered settings.yaml, bypassing the chart's relay checks. Use conduit.internalTls (or config.extra, or your own settings file under config.existingSecret)." $name) }}
{{- end }}
{{- if has (upper $name) (list "SCION_SERVER_HUB_CONDUIT_RELAYMODE" "SCION_SERVER_HUB_CONDUIT_RELAY_MODE" "SCION_SERVER_HUB_CONDUIT_PEERAUTH" "SCION_SERVER_HUB_CONDUIT_PEER_AUTH" "SCION_SERVER_HUB_CONDUIT_PEERSECRET" "SCION_SERVER_HUB_CONDUIT_PEER_SECRET") }}
{{- fail (printf "hub.extraEnv may not set %s: it would override server.hub.conduit relay mode or peer authentication past the chart's conduit checks. Use conduit.relayMode, conduit.peerAuth, conduit.existingPeerSecret or conduit.peerSecret instead." $name) }}
{{- end }}
{{- /*
SCION_SERVER_HUB_CLASS binds to server.hub.class through the same env layer, over
the rendered settings.yaml. The class is an input of the hub's --test-mode gate
and comes from hub.hubClass only (config.extra is refused for the same reason in
assertSettings); under config.existingSecret it belongs in the operator's file.
Refused in every form, literal or valueFrom, matched case-insensitively.
*/}}
{{- if eq (upper $name) "SCION_SERVER_HUB_CLASS" }}
{{- fail "hub.extraEnv may not set SCION_SERVER_HUB_CLASS: it would override server.hub.class, an input of the hub's --test-mode gate, without the chart seeing it. Set the hub class with hub.hubClass (or in your own settings file under config.existingSecret)." }}
{{- end }}
{{- if eq (upper $name) "SCION_SERVER_HUB_HA" }}
{{- fail "hub.extraEnv may not set SCION_SERVER_HUB_HA: it would override server.hub.ha, an input of isHADeployment, without the chart seeing it. Set hub.ha instead (or configure it in your own settings file under config.existingSecret)." }}
{{- end }}
{{- if has (upper $name) (list "SCION_SERVER_SESSION_SECRET" "SESSION_SECRET") }}
{{- fail (printf "hub.extraEnv may not set %s: configure the hub session secret through auth.sessionSecret or auth.existingSecret instead." $name) }}
{{- end }}
{{- if and $.Values.hub.trustedProxies (has (upper $name) (list "SCION_SERVER_TRUSTEDPROXIES" "SCION_SERVER_TRUSTED_PROXIES")) }}
{{- fail (printf "hub.extraEnv may not set %s when hub.trustedProxies is set: configure trusted proxies in one place (hub.trustedProxies)." $name) }}
{{- end }}
{{- if and (has $name (list "SCION_IMAGE_REGISTRY" "SCION_MAINTENANCE_IMAGE_REGISTRY")) (not (dig "valueFrom" "" $entry)) (eq (toString (dig "value" "" $entry)) "") }}
{{- fail (printf "hub.extraEnv may not set %s to an empty value. An empty value is not a registry source: requireImageRegistryForBroker (cmd/server_foreground.go) skips it, and SCION_MAINTENANCE_IMAGE_REGISTRY applies only to maintenance image builds. Remove the entry, or give it a non-empty value or a valueFrom (for agent images, set SCION_IMAGE_REGISTRY or agents.imageRegistry)." $name) }}
{{- end }}
{{- if has $name $shadowable }}
{{- fail (printf "hub.extraEnv may not set %s: the chart sets it, and hub.extraEnv is appended to the container's env list, which wins twice over - a container env entry takes precedence over the same name from envFrom, and a later entry in the list takes precedence over an earlier one. Either way the chart's value is replaced with no error and nothing in the manifest that reads as a conflict." $name) }}
{{- end }}
{{- /*
The same two rules the argument guard applies to argv, applied to env, through
the same two shared helpers rather than a second near-miss copy of them. A
literal value here is stored in the Deployment and readable by anyone who can
read the object - which is a wider set of people than can read a Secret, and a
set that grows every time somebody is granted "just read access to the
workloads". valueFrom.secretKeyRef is untouched by both checks: it carries a
reference, not the material, so neither a name nor a value test has anything to
say about it.

Both are conditioned on the entry actually carrying a literal, for that reason.

THE UNDERSCORE IS WHY $name IS TRANSLATED BEFORE THE NAME CHECK.
scion-hub.assertNoCredentialName matches a credential noun as a whole trailing
SEGMENT, and its segment separator is the hyphen, because it was written for
flag names. Environment variable names separate with underscores, so passing
SESSION_SECRET to it unchanged matches nothing at all: the guard renders, reads
as applied, and is inert. Translating _ to - puts the name into the alphabet the
helper's positional rule is expressed in, and the rule then means the same thing
on both axes - SESSION_SECRET is caught, TOKEN_TTL_SECONDS and MAX_TOKENS are
not. verify.sh asserts the catch and both non-catches, so a regression here
cannot pass as "no false positives".

Do not "simplify" this by widening the shared helper's character class instead.
The translation belongs to the caller whose names use underscores; the helper is
shared with argv, where the hyphen rule is the correct one.
*/}}
{{- if hasKey $entry "value" }}
{{- include "scion-hub.assertNoCredentialName" (dict "name" (replace "_" "-" $name) "source" (printf "hub.extraEnv entry %s: the name" $name)) }}
{{- include "scion-hub.assertNoCredential" (dict "value" (dig "value" "" $entry) "source" (printf "hub.extraEnv value of %s" $name)) }}
{{- end }}
{{- end }}
{{- end }}

{{/*
THE VALUES THAT REACH settings.yaml AND ONLY settings.yaml, AND WHAT THEY WRITE.
The single source for that list. NOTES.txt renders it, values.yaml repeats it in
prose at config.existingSecret, and hack/verify.sh checks all three against the
render rather than against each other.

Under config.existingSecret the chart writes no settings.yaml, so each of these
values silently does nothing and the operator's own file has to carry the key on
the right. That is the whole content of the list: what you now owe.

WHY THESE ARE DOCUMENTED AND THE THREE BELOW ARE REFUSED, WHICH IS NOT A
JUDGEMENT ABOUT WHICH MATTER MORE. It is about what a template can see. Helm
hands a template the MERGED values and no way to ask which of them the operator
actually wrote, so intent is only legible where the chart's default is empty:
config.extra, storage.bucket and agents.imageRegistry are empty by default, so a
non-empty one was typed by someone and can be refused. Every value here has a
non-empty default - auth.mode is "proxy", hub.name is "Scion Hub",
database.maxOpenConns is 25 - and a guard on truthiness would fire on a values
file that never mentioned them. There is no third option: a literal copy of the
default inside the guard is a second source of truth for the default, and it
goes stale in exactly the direction that turns the guard off.

So this list is not a weaker refusal. It is the part of the same problem that a
refusal cannot express, and it is checked to the same standard: hack/verify.sh
mutates every leaf of values.yaml, renders, and requires each value whose only
effect is on the settings document to be EITHER refused by the guard below OR
named here with the settings key its mutation actually moved. A value in neither
place fails the suite, and so does an entry here that no longer moves the key it
claims. The pairs below were produced by that probe, not written from memory.

Both columns are load-bearing. The left tells an operator which of their values
went nowhere; the right tells them what to write instead, which is the only half
they can act on, and it is not guessable from the left - hub.name becomes
server.hub.hub_name, and rbac.agentNamespace and runtime.namespace both become
the same runtimes.kubernetes.namespace.
*/}}
{{- define "scion-hub.existingSecretTransfers" -}}
  auth.mode                          ->  server.auth.mode
  auth.mode                          ->  server.auth.proxy.provider
  conduit.internalTls.csi.enabled    ->  server.hub.conduit.internal_tls_ca_file
  conduit.internalTls.enabled        ->  server.hub.conduit.internal_listen
  conduit.internalTls.enabled        ->  server.hub.conduit.internal_tls_ca_file
  conduit.internalTls.enabled        ->  server.hub.conduit.internal_tls_cert_file
  conduit.internalTls.enabled        ->  server.hub.conduit.internal_tls_key_file
  conduit.internalTls.enabled        ->  server.hub.conduit.internal_tls_server_name
  conduit.internalTls.port           ->  server.hub.conduit.internal_listen
  database.connMaxIdleTime           ->  server.database.conn_max_idle_time
  database.connMaxLifetime           ->  server.database.conn_max_lifetime
  database.maxIdleConns              ->  server.database.max_idle_conns
  database.maxOpenConns              ->  server.database.max_open_conns
  hub.hubId                          ->  server.hub.hub_id
  hub.name                           ->  server.hub.hub_name
  hub.preStopSleepSeconds            ->  server.hub.conduit.shutdown_grace
  hub.terminationGracePeriodSeconds  ->  server.hub.conduit.shutdown_grace
  rbac.agentNamespace                ->  server.broker.instances.runtime_target.namespace
  replicaCount                       ->  server.hub.ha
  runtime.namespace                  ->  server.broker.instances.runtime_target.namespace
{{- end }}

{{/*
The other half of the same partition: the settings values that are REFUSED
alongside config.existingSecret rather than transferred. One define, because
NOTES.txt prints this list to operators and scion-hub.assertConfigSource
enforces it, and a second hand-written copy is how the two stop agreeing.

hack/verify.sh checks these names against the leaves its values walk observed
being refused BY NAME - not merely refused, which is the vacuity gd-p2-rev found
as R4. Order is the order the guard appends them in, so the refusal message and
this list read the same way.
*/}}
{{- define "scion-hub.existingSecretRefusals" -}}
config.extra, storage.bucket, storage.region, storage.endpoint, storage.forcePathStyle, agents.imageRegistry, hub.adminEmails, hub.trustedProxies, hub.publicIngress.url, hub.publicIngress.disabledCategories, hub.hubClass, hub.ha, secrets.backend, secrets.gcpsm.projectId, secrets.gcpsm.replicationLocations, database.name, database.user, database.password, auth.oauth.web.github.clientId, auth.oauth.web.github.clientSecret, auth.oauth.web.google.clientId, auth.oauth.web.google.clientSecret, auth.oidcLogin.enabled, auth.oidcLogin.displayName, auth.oidcLogin.issuerUrl, auth.oidcLogin.clientId, auth.oidcLogin.clientSecret, auth.oidcLogin.scopes, auth.proxy.iap.audience, auth.transport.mode, auth.transport.oidcAudience, auth.transport.platformAuthSa, runtime.gke, runtime.sharedDirStorageClass, runtime.gcpServiceAccount, workspaceStorage.nfs.enabled, workspaceStorage.nfs.server, workspaceStorage.nfs.export, workspaceStorage.nfs.mountRoot, workspaceStorage.nfs.shareId, workspaceStorage.nfs.pvName, workspaceStorage.nfs.subpathRoot, workspaceStorage.nfs.homes, workspaceStorage.nfs.homesOptions.leaf, workspaceStorage.nfs.homesOptions.stopGraceSeconds, workspaceStorage.nfs.homesOptions.terminationWaitSeconds, workspaceStorage.nfs.homesOptions.skeletonMaxBytes, conduit.relayMode, conduit.peerAuth, conduit.peerSecret, conduit.internalTls.serverName, relay.enabled, relay.replicaCount, relay.port, relay.publicUrl, relay.hubInternalUrl, relay.trustedProxies, relay.args, relay.extraEnv, relay.resources.requests.cpu, relay.resources.requests.memory, relay.resources.limits.memory, relay.podAnnotations, relay.podLabels, relay.nodeSelector, relay.tolerations, relay.affinity, relay.topologySpreadConstraints, relay.terminationGracePeriodSeconds, relay.preStopSleepSeconds, relay.probes.startup.enabled, relay.probes.startup.periodSeconds, relay.probes.startup.failureThreshold, relay.probes.startup.timeoutSeconds, relay.probes.readiness.periodSeconds, relay.probes.readiness.timeoutSeconds, relay.probes.readiness.failureThreshold, relay.probes.liveness.enabled, relay.probes.liveness.periodSeconds, relay.probes.liveness.failureThreshold, relay.probes.liveness.timeoutSeconds, relay.serviceAccount.create, relay.serviceAccount.name, relay.serviceAccount.gcpServiceAccount, relay.serviceAccount.annotations, relay.pdb.enabled, relay.pdb.minAvailable, relay.pdb.maxUnavailable, relay.database.auth, relay.database.user, relay.database.password, relay.database.existingSecret, relay.database.existingSecretKey, relay.database.maxOpenConns, relay.database.maxIdleConns, relay.database.connMaxLifetime, relay.database.connMaxIdleTime
{{- end }}

{{/*
config.existingSecret means "I supply the whole settings.yaml myself", so the
chart renders none - and every value whose only effect is on the file it did not
render becomes inert. An inert value is the same silent no-op this whole design
exists to avoid, so supplying both is an error rather than a precedence rule.

The names below are the settings values with an empty default, which is what
makes them refusable at all; the reasoning is in the comment above the transfer
list, and the two lists are checked together as one partition of the values
tree. Later phases append their own inline values here as they are introduced
(the database password, the session secret).

THE OAUTH WEB CLIENT CREDENTIALS ARE THE FIRST OF THOSE APPENDED, and they were
appended here rather than added to the transfer list because they qualify: both
halves default to empty, so a non-empty one was typed. That makes the stronger
answer available, and where it is available it is the one to take - the transfer
list tells an operator afterwards that their credential went nowhere, whereas
this refuses the release. A credential silently discarded is the shape of
failure this chart is least able to make visible later: the hub starts, passes
its probes, and refuses every login.

THE SAME NAMES ARE PRINTED TO OPERATORS, so they come from one define rather
than from a second hand-written copy in NOTES.txt. hack/verify.sh checks that
define against the leaves its values walk observed being refused BY NAME, so a
leaf added here and not there - or there and not here - goes red.

Two settings values are missing from the list on purpose and are covered anyway.
storage.provider and database.driver have non-empty defaults, so neither can be
refused on truthiness - but the only other value each can take (gcs, postgres)
is one the chart already requires storage.bucket alongside, so any render that
moves either of them is refused for the bucket. hack/verify.sh proves that by
mutation rather than by argument; if a later phase makes either reachable
without a bucket, that check goes red rather than the pair going quiet.

MUST be called from a template that always renders. Calling it only from
scion-hub.settings does not work, and does not look broken: the settings
template is reached through secret-settings.yaml, which is itself skipped when
config.existingSecret is set - so the one configuration this check exists to
reject is the one configuration in which it never runs. deployment.yaml calls
it; keep that call.
*/}}
{{- define "scion-hub.assertConfigSource" -}}
{{- if .Values.config.existingSecret }}
{{- $inline := list }}
{{- if .Values.config.extra }}{{- $inline = append $inline "config.extra" }}{{- end }}
{{- if .Values.storage.bucket }}{{- $inline = append $inline "storage.bucket" }}{{- end }}
{{- if .Values.storage.region }}{{- $inline = append $inline "storage.region" }}{{- end }}
{{- if .Values.storage.endpoint }}{{- $inline = append $inline "storage.endpoint" }}{{- end }}
{{- if .Values.storage.forcePathStyle }}{{- $inline = append $inline "storage.forcePathStyle" }}{{- end }}
{{- if .Values.agents.imageRegistry }}{{- $inline = append $inline "agents.imageRegistry" }}{{- end }}
{{- if .Values.hub.adminEmails }}{{- $inline = append $inline "hub.adminEmails" }}{{- end }}
{{- if .Values.hub.trustedProxies }}{{- $inline = append $inline "hub.trustedProxies" }}{{- end }}
{{- $piInline := .Values.hub.publicIngress | default (dict) }}
{{- if $piInline.url }}{{- $inline = append $inline "hub.publicIngress.url" }}{{- end }}
{{- if $piInline.disabledCategories }}{{- $inline = append $inline "hub.publicIngress.disabledCategories" }}{{- end }}
{{- if (dig "hubClass" "" .Values.hub) }}{{- $inline = append $inline "hub.hubClass" }}{{- end }}
{{- if and (hasKey .Values.hub "ha") (not (kindIs "invalid" .Values.hub.ha)) }}{{- $inline = append $inline "hub.ha" }}{{- end }}
{{- /*
secrets.backend has a non-empty default, but local is also what renders nothing,
so any other value was typed. The gcpsm leaves default empty.
*/}}
{{- $secretsInline := .Values.secrets | default (dict) }}
{{- $gcpsmInline := $secretsInline.gcpsm | default (dict) }}
{{- if ne (toString ($secretsInline.backend | default "local")) "local" }}{{- $inline = append $inline "secrets.backend" }}{{- end }}
{{- if $gcpsmInline.projectId }}{{- $inline = append $inline "secrets.gcpsm.projectId" }}{{- end }}
{{- if $gcpsmInline.replicationLocations }}{{- $inline = append $inline "secrets.gcpsm.replicationLocations" }}{{- end }}
{{- /*
PHASE 2 DELTA. The three database leaves below are the append this comment asked
later phases for, and phase 2 owed it: phase 2 is what introduced the database
credential. gd-p2-rev found the omission as R3 and measured it - existingSecret
plus database.password rendered BYTE-IDENTICAL manifests for two different
passwords, zero occurrences of either in the output and no warning anywhere. An
operator got a green upgrade and a hub authenticating with whatever their own
Secret happened to hold.

THREE, NOT THE FOUR THE REVIEW ASKED FOR, and the fourth is the interesting one.
database.auth is NOT refused here because it is not inert: it selects the
proxy's --auto-iam-authn flag, and the proxy is rendered under
config.existingSecret like every other container. Measured, existingSecret +
cloudsql + postgres, iam against password:

  212d211
  <             - "--auto-iam-authn"

Refusing it would break a coherent install - "I supply my own settings.yaml AND
I use IAM authentication" - by forbidding the only value that tells the proxy
so. It is half-inert instead: the proxy half lands, the DSN half is the
operator's own file to write, and NOTES.txt says that rather than this pretending
to refuse it.

The three below all have an empty default, which is what makes them refusable on
truthiness. database.driver does not, and is covered by the storage.bucket
companion instead; that pair is explained above.
*/}}
{{- if .Values.database.name }}{{- $inline = append $inline "database.name" }}{{- end }}
{{- if .Values.database.user }}{{- $inline = append $inline "database.user" }}{{- end }}
{{- if .Values.database.password }}{{- $inline = append $inline "database.password" }}{{- end }}
{{- $auth := .Values.auth | default (dict) }}
{{- $authOauth := $auth.oauth | default (dict) }}
{{- $web := $authOauth.web | default (dict) }}
{{- range $provider := list "github" "google" }}
{{- $creds := index $web $provider | default (dict) }}
{{- if $creds.clientId }}{{- $inline = append $inline (printf "auth.oauth.web.%s.clientId" $provider) }}{{- end }}
{{- if $creds.clientSecret }}{{- $inline = append $inline (printf "auth.oauth.web.%s.clientSecret" $provider) }}{{- end }}
{{- end }}
{{- $oidcLoginInline := $auth.oidcLogin | default (dict) }}
{{- if $oidcLoginInline.enabled }}{{- $inline = append $inline "auth.oidcLogin.enabled" }}{{- end }}
{{- range $f := list "displayName" "issuerUrl" "clientId" "clientSecret" }}
{{- if toString (index $oidcLoginInline $f | default "") }}{{- $inline = append $inline (printf "auth.oidcLogin.%s" $f) }}{{- end }}
{{- end }}
{{- if $oidcLoginInline.scopes }}{{- $inline = append $inline "auth.oidcLogin.scopes" }}{{- end }}
{{- /*
The IAP audience and the transport values: empty defaults, so a non-empty one
was typed, and under config.existingSecret it reaches nothing. auth.proxy.provider
is not here: its only legal value is its default, so it is indistinguishable
from unset - the operator's file must carry server.auth.proxy.provider: iap,
which NOTES.txt and values.yaml say.
*/}}
{{- $proxyValues := $auth.proxy | default (dict) }}
{{- $iapValues := $proxyValues.iap | default (dict) }}
{{- if $iapValues.audience }}{{- $inline = append $inline "auth.proxy.iap.audience" }}{{- end }}
{{- $transportValues := $auth.transport | default (dict) }}
{{- if $transportValues.mode }}{{- $inline = append $inline "auth.transport.mode" }}{{- end }}
{{- if $transportValues.oidcAudience }}{{- $inline = append $inline "auth.transport.oidcAudience" }}{{- end }}
{{- if $transportValues.platformAuthSa }}{{- $inline = append $inline "auth.transport.platformAuthSa" }}{{- end }}
{{- /*
runtime.gke defaults to true, the value runtimes.kubernetes.gke had while the
chart hardcoded it, so false was typed - the secrets.backend argument. Under
config.existingSecret it is refused rather than half-honoured: the chart would
still gate the secretproviderclasses RBAC rule on it while the operator's own
settings.yaml controls runtimes.kubernetes.gke, splitting the two. Anything
other than the boolean true is refused, not just false: under
--skip-schema-validation a string "false" is truthy, and neither
scion-hub.settings nor scion-hub.rbacRules (when rbac.create is false) runs its
boolean check here.

workspaceStorage.nfs is refused rather than half-honoured: the chart would
still mount the share, but the settings half would be the operator's own file,
and the two must come from one value or readiness can pass on a path the
settings do not describe. config.existingSecret discards the whole block, so it
is refused leaf by leaf, each leaf named under its own name: enabled when true,
the empty-default fields when non-empty, and mountRoot and subpathRoot only when
they differ from their values.yaml defaults (the secrets.backend precedent), so
the refusal never names a value the operator did not type. The two literal
defaults below repeat values.yaml's workspaceStorage.nfs.mountRoot and
subpathRoot; change both together.
*/}}
{{- $runtimeInline := .Values.runtime | default (dict) }}
{{- if and (hasKey $runtimeInline "gke") (not (and (kindIs "bool" $runtimeInline.gke) $runtimeInline.gke)) }}{{- $inline = append $inline "runtime.gke" }}{{- end }}
{{- if and (hasKey $runtimeInline "sharedDirStorageClass") (not (and (kindIs "string" $runtimeInline.sharedDirStorageClass) (eq $runtimeInline.sharedDirStorageClass ""))) }}{{- $inline = append $inline "runtime.sharedDirStorageClass" }}{{- end }}
{{- if and (hasKey $runtimeInline "gcpServiceAccount") (not (and (kindIs "string" $runtimeInline.gcpServiceAccount) (eq $runtimeInline.gcpServiceAccount ""))) }}{{- $inline = append $inline "runtime.gcpServiceAccount" }}{{- end }}
{{- $wsInline := .Values.workspaceStorage | default (dict) }}
{{- $nfsInline := $wsInline.nfs | default (dict) }}
{{- if $nfsInline.enabled }}{{- $inline = append $inline "workspaceStorage.nfs.enabled" }}{{- end }}
{{- range $f := list "server" "export" }}
{{- if trim (toString (index $nfsInline $f | default "")) }}{{- $inline = append $inline (printf "workspaceStorage.nfs.%s" $f) }}{{- end }}
{{- end }}
{{- if ne (trim (toString ($nfsInline.mountRoot | default "/mnt/scion-nfs"))) "/mnt/scion-nfs" }}{{- $inline = append $inline "workspaceStorage.nfs.mountRoot" }}{{- end }}
{{- range $f := list "shareId" "pvName" }}
{{- if trim (toString (index $nfsInline $f | default "")) }}{{- $inline = append $inline (printf "workspaceStorage.nfs.%s" $f) }}{{- end }}
{{- end }}
{{- if ne (trim (toString ($nfsInline.subpathRoot | default "projects"))) "projects" }}{{- $inline = append $inline "workspaceStorage.nfs.subpathRoot" }}{{- end }}
{{- if ne (trim (toString ($nfsInline.homes | default "local"))) "local" }}{{- $inline = append $inline "workspaceStorage.nfs.homes" }}{{- end }}
{{- $nfsHomesOptsInline := $nfsInline.homesOptions | default (dict) }}
{{- if trim (toString ($nfsHomesOptsInline.leaf | default "")) }}{{- $inline = append $inline "workspaceStorage.nfs.homesOptions.leaf" }}{{- end }}
{{- if ne (int ($nfsHomesOptsInline.stopGraceSeconds | default 0)) 0 }}{{- $inline = append $inline "workspaceStorage.nfs.homesOptions.stopGraceSeconds" }}{{- end }}
{{- if ne (int ($nfsHomesOptsInline.terminationWaitSeconds | default 0)) 0 }}{{- $inline = append $inline "workspaceStorage.nfs.homesOptions.terminationWaitSeconds" }}{{- end }}
{{- if ne (int ($nfsHomesOptsInline.skeletonMaxBytes | default 0)) 0 }}{{- $inline = append $inline "workspaceStorage.nfs.homesOptions.skeletonMaxBytes" }}{{- end }}
{{- $conduitInline := .Values.conduit | default (dict) }}
{{- if ne (trim (toString ($conduitInline.relayMode | default "in_process"))) "in_process" }}{{- $inline = append $inline "conduit.relayMode" }}{{- end }}
{{- if ne (trim (toString ($conduitInline.peerAuth | default "auto"))) "auto" }}{{- $inline = append $inline "conduit.peerAuth" }}{{- end }}
{{- if toString ($conduitInline.peerSecret | default "") }}{{- $inline = append $inline "conduit.peerSecret" }}{{- end }}
{{- /*
conduit.internalTls pod-mount, port, CSI, and image-check values remain live
under config.existingSecret: they mount the TLS Secret or SecretProviderClass
onto Hub pods, expose containerPort relay-tls, inject POD_IP, and run the
minimum hub-image check. Only conduit.internalTls.serverName writes exclusively
to settings.yaml (server.hub.conduit.internal_tls_server_name) and is inert
here, so only it is refused.
*/}}
{{- $relayInline := $conduitInline.internalTls | default (dict) }}
{{- if trim (toString ($relayInline.serverName | default "")) }}{{- $inline = append $inline "conduit.internalTls.serverName" }}{{- end }}
{{- $rInline := .Values.relay | default (dict) }}
{{- $rEnabledStr := toString (ternary "auto" $rInline.enabled (eq (toString $rInline.enabled) "<nil>")) }}
{{- if ne $rEnabledStr "auto" }}{{- $inline = append $inline "relay.enabled" }}{{- end }}
{{- if ne (int ($rInline.replicaCount | default 2)) 2 }}{{- $inline = append $inline "relay.replicaCount" }}{{- end }}
{{- if ne (int ($rInline.port | default 8080)) 8080 }}{{- $inline = append $inline "relay.port" }}{{- end }}
{{- if trim (toString ($rInline.publicUrl | default "")) }}{{- $inline = append $inline "relay.publicUrl" }}{{- end }}
{{- if trim (toString ($rInline.hubInternalUrl | default "")) }}{{- $inline = append $inline "relay.hubInternalUrl" }}{{- end }}
{{- if $rInline.trustedProxies }}{{- $inline = append $inline "relay.trustedProxies" }}{{- end }}
{{- if $rInline.args }}{{- $inline = append $inline "relay.args" }}{{- end }}
{{- if $rInline.extraEnv }}{{- $inline = append $inline "relay.extraEnv" }}{{- end }}
{{- if ne (toString (dig "resources" "requests" "cpu" "250m" $rInline)) "250m" }}{{- $inline = append $inline "relay.resources.requests.cpu" }}{{- end }}
{{- if ne (toString (dig "resources" "requests" "memory" "512Mi" $rInline)) "512Mi" }}{{- $inline = append $inline "relay.resources.requests.memory" }}{{- end }}
{{- if ne (toString (dig "resources" "limits" "memory" "1Gi" $rInline)) "1Gi" }}{{- $inline = append $inline "relay.resources.limits.memory" }}{{- end }}
{{- if $rInline.podAnnotations }}{{- $inline = append $inline "relay.podAnnotations" }}{{- end }}
{{- if $rInline.podLabels }}{{- $inline = append $inline "relay.podLabels" }}{{- end }}
{{- if $rInline.nodeSelector }}{{- $inline = append $inline "relay.nodeSelector" }}{{- end }}
{{- if $rInline.tolerations }}{{- $inline = append $inline "relay.tolerations" }}{{- end }}
{{- if $rInline.affinity }}{{- $inline = append $inline "relay.affinity" }}{{- end }}
{{- if $rInline.topologySpreadConstraints }}{{- $inline = append $inline "relay.topologySpreadConstraints" }}{{- end }}
{{- if ne (int ($rInline.terminationGracePeriodSeconds | default 45)) 45 }}{{- $inline = append $inline "relay.terminationGracePeriodSeconds" }}{{- end }}
{{- $rPreStopRaw := index $rInline "preStopSleepSeconds" }}
{{- if and (hasKey $rInline "preStopSleepSeconds") (not (kindIs "invalid" $rPreStopRaw)) }}
{{- $rPreStopIsDefault := false }}
{{- if or (kindIs "int" $rPreStopRaw) (kindIs "int64" $rPreStopRaw) (kindIs "float64" $rPreStopRaw) }}
{{- if and (eq (float64 (int $rPreStopRaw)) (float64 $rPreStopRaw)) (eq (int $rPreStopRaw) 5) }}
{{- $rPreStopIsDefault = true }}
{{- end }}
{{- end }}
{{- if not $rPreStopIsDefault }}{{- $inline = append $inline "relay.preStopSleepSeconds" }}{{- end }}
{{- end }}
{{- $rProbes := $rInline.probes | default (dict) }}
{{- $rStartup := $rProbes.startup | default (dict) }}
{{- if and (hasKey $rStartup "enabled") (not (and (kindIs "bool" $rStartup.enabled) $rStartup.enabled)) }}{{- $inline = append $inline "relay.probes.startup.enabled" }}{{- end }}
{{- if ne (int ($rStartup.periodSeconds | default 5)) 5 }}{{- $inline = append $inline "relay.probes.startup.periodSeconds" }}{{- end }}
{{- if ne (int ($rStartup.failureThreshold | default 60)) 60 }}{{- $inline = append $inline "relay.probes.startup.failureThreshold" }}{{- end }}
{{- if ne (int ($rStartup.timeoutSeconds | default 3)) 3 }}{{- $inline = append $inline "relay.probes.startup.timeoutSeconds" }}{{- end }}
{{- $rReadiness := $rProbes.readiness | default (dict) }}
{{- if ne (int ($rReadiness.periodSeconds | default 10)) 10 }}{{- $inline = append $inline "relay.probes.readiness.periodSeconds" }}{{- end }}
{{- if ne (int ($rReadiness.timeoutSeconds | default 3)) 3 }}{{- $inline = append $inline "relay.probes.readiness.timeoutSeconds" }}{{- end }}
{{- if ne (int ($rReadiness.failureThreshold | default 3)) 3 }}{{- $inline = append $inline "relay.probes.readiness.failureThreshold" }}{{- end }}
{{- $rLiveness := $rProbes.liveness | default (dict) }}
{{- if $rLiveness.enabled }}{{- $inline = append $inline "relay.probes.liveness.enabled" }}{{- end }}
{{- if ne (int ($rLiveness.periodSeconds | default 15)) 15 }}{{- $inline = append $inline "relay.probes.liveness.periodSeconds" }}{{- end }}
{{- if ne (int ($rLiveness.failureThreshold | default 3)) 3 }}{{- $inline = append $inline "relay.probes.liveness.failureThreshold" }}{{- end }}
{{- if ne (int ($rLiveness.timeoutSeconds | default 3)) 3 }}{{- $inline = append $inline "relay.probes.liveness.timeoutSeconds" }}{{- end }}
{{- $rSa := $rInline.serviceAccount | default (dict) }}
{{- if and (hasKey $rSa "create") (not (and (kindIs "bool" $rSa.create) $rSa.create)) }}{{- $inline = append $inline "relay.serviceAccount.create" }}{{- end }}
{{- if trim (toString ($rSa.name | default "")) }}{{- $inline = append $inline "relay.serviceAccount.name" }}{{- end }}
{{- if trim (toString ($rSa.gcpServiceAccount | default "")) }}{{- $inline = append $inline "relay.serviceAccount.gcpServiceAccount" }}{{- end }}
{{- if $rSa.annotations }}{{- $inline = append $inline "relay.serviceAccount.annotations" }}{{- end }}
{{- $rPdb := $rInline.pdb | default (dict) }}
{{- $rPdbEnabledStr := toString (ternary "auto" $rPdb.enabled (eq (toString $rPdb.enabled) "<nil>")) }}
{{- if ne $rPdbEnabledStr "auto" }}{{- $inline = append $inline "relay.pdb.enabled" }}{{- end }}
{{- if ne (trim (toString ($rPdb.minAvailable | default ""))) "" }}{{- $inline = append $inline "relay.pdb.minAvailable" }}{{- end }}
{{- if ne (trim (toString ($rPdb.maxUnavailable | default ""))) "" }}{{- $inline = append $inline "relay.pdb.maxUnavailable" }}{{- end }}
{{- $rDb := $rInline.database | default (dict) }}
{{- if trim (toString ($rDb.auth | default "")) }}{{- $inline = append $inline "relay.database.auth" }}{{- end }}
{{- if trim (toString ($rDb.user | default "")) }}{{- $inline = append $inline "relay.database.user" }}{{- end }}
{{- if toString ($rDb.password | default "") }}{{- $inline = append $inline "relay.database.password" }}{{- end }}
{{- if toString ($rDb.existingSecret | default "") }}{{- $inline = append $inline "relay.database.existingSecret" }}{{- end }}
{{- if toString ($rDb.existingSecretKey | default "") }}{{- $inline = append $inline "relay.database.existingSecretKey" }}{{- end }}
{{- if ne (int ($rDb.maxOpenConns | default 10)) 10 }}{{- $inline = append $inline "relay.database.maxOpenConns" }}{{- end }}
{{- if ne (int ($rDb.maxIdleConns | default 5)) 5 }}{{- $inline = append $inline "relay.database.maxIdleConns" }}{{- end }}
{{- if ne (trim (toString ($rDb.connMaxLifetime | default "30m"))) "30m" }}{{- $inline = append $inline "relay.database.connMaxLifetime" }}{{- end }}
{{- if ne (trim (toString ($rDb.connMaxIdleTime | default "5m"))) "5m" }}{{- $inline = append $inline "relay.database.connMaxIdleTime" }}{{- end }}
{{- if $inline }}
{{- fail (printf "config.existingSecret is set together with inline settings values (%s). With config.existingSecret the chart renders no settings.yaml, so those values would be silently discarded. Set one or the other: either supply the whole file yourself, or let the chart render it. Note that these are only the settings values the chart can PROVE you set, because their default is empty. Others - auth.mode, hub.name, the database pool sizes, the hub ID and the agent namespace - are just as inert here and cannot be refused, because a default-valued setting is indistinguishable from an unset one; they are listed with the settings keys your own file must carry in NOTES.txt and in values.yaml at config.existingSecret." (join ", " $inline)) }}
{{- end }}
{{- end }}
{{- end }}

{{/*
THE ROUTE SET, transcribed from the hub's isHADeployment
(cmd/server_foreground.go), once, so the HA guard in assertSettings and NOTES.txt
cannot disagree about whether this release is on one. Emits the routes joined by
" and ", or the empty string when there are none - which is falsey, so callers
test it directly. cmd/server_ha_preflight_test.go pins the hub's side.

Route 1 is K_SERVICE, and it is NOT dead here. GKE does not set it, but
hub.extraEnv does - measured, it renders - so an operator can turn HA detection
on through a channel that looks unrelated to the database. The hub tests
os.Getenv("K_SERVICE") != "", so an explicit empty value is not the route; a
valueFrom is counted, because the chart cannot read it and under-triggering
renders an HA config without the HA checks.

Routes 2 and 3 use lower-cased comparison because the hub uses strings.EqualFold,
while auth.mode is compared exactly, as the hub compares it. The schema already
enums all three to lower case, which makes the difference unobservable today -
transcribed faithfully anyway.

NOT EVALUATED UNDER config.existingSecret: the chart renders no settings.yaml in
that shape, so it cannot see the driver, the storage provider or the auth mode.
Route 1 is still checked, because extraEnv is the chart's own value either way.
*/}}
{{- /*
The shape isSupportedIAPAudience (cmd/server_foreground.go) accepts, as a
regular expression over the NORMALISED audience (see the HA check in
scion-hub.assertSettings for the normalisation). One line, no
surrounding whitespace: TestHelmChartIAPAudiencePattern reads it out of this
file verbatim and checks it against the hub function.
*/}}
{{- define "scion-hub.iapAudiencePattern" -}}
^/projects/[^/]+/(locations/[^/]+/services|global/backendServices)/[^/]+$
{{- end }}

{{- define "scion-hub.effectiveHA" -}}
{{- if and (hasKey .Values.hub "ha") (not (kindIs "invalid" .Values.hub.ha)) -}}
{{- if .Values.hub.ha }}true{{- end -}}
{{- else if or (gt (int .Values.replicaCount) 1) (and (eq (lower (toString .Values.database.driver)) "postgres") (has (lower (toString .Values.storage.provider)) (list "gcs" "s3"))) -}}
true
{{- end -}}
{{- end }}

{{- define "scion-hub.haRoutes" -}}
{{- $routes := list }}
{{- range .Values.hub.extraEnv }}
{{- if eq .name "K_SERVICE" }}
{{- if or .value .valueFrom }}
{{- $routes = append $routes "hub.extraEnv sets K_SERVICE (cmd/server_foreground.go, isHADeployment: os.Getenv(\"K_SERVICE\") != \"\")" }}
{{- end }}
{{- end }}
{{- end }}
{{- if not .Values.config.existingSecret }}
{{- if include "scion-hub.effectiveHA" . }}
{{- $routes = append $routes "server.hub.ha is true (cmd/server_foreground.go, isHADeployment: cfg.Hub.HA)" }}
{{- end }}
{{- $auth := .Values.auth | default (dict) }}
{{- $storageProvider := lower (toString .Values.storage.provider) }}
{{- if and (has $storageProvider (list "gcs" "s3")) (eq (toString $auth.mode) "proxy") }}
{{- $routes = append $routes (printf "storage.provider is %s and auth.mode is proxy (cmd/server_foreground.go, isHADeployment: storage.IsHAEligibleProvider(cfg.Storage.Provider) && cfg.Auth.Mode == \"proxy\")" $storageProvider) }}
{{- end }}
{{- end }}
{{- join " and " $routes }}
{{- end }}


{{/*
A value, as it should appear inside a diagnostic. Quoted, except when there is
nothing to quote, in which case the word null - which is what YAML calls it.

printf %q against a nil renders the literal text %!q(<nil>), and every one of the
assertions below reaches nil by an ordinary route: a key present with no value
("mode:" and nothing after it) parses to nil, and dig's default only covers the
key being ABSENT. So the operator who writes the near-miss gets a message with a
Go format error in the middle of it, at the exact moment they are trying to work
out what the chart read. Missing and null then also print identically as "",
which hides the difference between a key they did not write and a key they wrote
wrong.

toString alone is not the fix: it turns nil into the string "<nil>", and %q then
quotes it into "<nil>", which reads as a value the operator supplied.
*/}}
{{- define "scion-hub.diagValue" -}}
{{- if kindIs "invalid" . }}null{{ else }}{{ printf "%q" (toString .) }}{{ end }}
{{- end }}

{{/*
Assertions on the settings document AS EMITTED.

Deliberately run against the bytes parsed back from the rendered text rather
than against the dictionary they were built from, and after config.extra has
been merged. config.extra is a deep merge over the whole tree, so without this
an operator could set server.mode: workstation through it and defeat the rule
that no value can disable hosted mode - the same hole for every invariant below.

Every check here has a positive form. "server.mode is not workstation" would
pass on a typo'd or absent mode; "server.mode equals hosted" does not. The hub
ID check asserts the emitted value equals the operator's, which "no Helm
generator appears in the hub-ID position" does not.
*/}}
{{- define "scion-hub.assertSettings" -}}
{{- $root := .root }}
{{- $doc := fromYaml .rendered }}
{{- if hasKey $doc "Error" }}
{{- fail (printf "the rendered settings.yaml is not valid YAML: %v" (get $doc "Error")) }}
{{- end }}

{{- /*
schema_version. This is a safety property, not a formality, and it is the one
check in this file most likely to be deleted by someone tidying up.

The hub does not migrate settings at startup. MigrateSettingsFile has exactly
two callers: the "scion config migrate" CLI, and a lazy auto-migration inside
SetSettingValue that fires ONLY when the file has no schema_version key. So a
file that declares schema_version never migrates, and a file that omits it can
migrate at an arbitrary moment during normal operation.

That matters because settings.yaml is delivered as a subPath bind mount, and
MigrateSettingsFile replaces the file with os.Rename. Renaming over a bind mount
returns EBUSY. Every other write path to this file is soft - a warning, or a 500
to one caller, with the server continuing - so omitting schema_version is the
one way to turn a mount that merely refuses writes into a hard failure.

Present is not enough; it has to be the value that stops migration, as a string.
*/}}
{{- if ne (dig "schema_version" "" $doc) "1" }}
{{- fail (printf "rendered settings.yaml must carry schema_version: \"1\" as a string, got %s. Without it the hub's lazy auto-migration can fire during operation, and it replaces the file with os.Rename, which returns EBUSY against the subPath mount this file is delivered through." (include "scion-hub.diagValue" (dig "schema_version" "" $doc))) }}
{{- end }}
{{- if hasKey $doc "active_profile" }}
{{- fail "rendered settings.yaml must not carry top-level active_profile: hosted profiles are retired; configure server.broker.instances instead" }}
{{- end }}
{{- if hasKey $doc "profiles" }}
{{- fail "rendered settings.yaml must not carry top-level profiles: hosted profiles are retired; configure server.broker.instances instead" }}
{{- end }}
{{- if hasKey $doc "runtimes" }}
{{- fail "rendered settings.yaml must not carry top-level runtimes: hosted profiles are retired; configure server.broker.instances instead" }}
{{- end }}

{{- /*
The top-level server: key, and it carries a load-bearing property that nothing
else in this file would suggest.

It is not only that the hub's configuration lives under it. It is that EMITTING
THIS KEY IS WHAT MAKES --config INERT. Not "--config is inert" - it is not, as a
general fact, and writing it that way is how the property gets dropped. At Phase
0, which rendered no settings Secret, the flag was fully live.

AND NOT BECAUSE NO FILE EXISTED. A global settings.yaml may well exist without
this chart writing one: the hub seeds it from its own embedded defaults on a
first boot (runServerStart, cmd/server_foreground.go -> config.InitGlobal ->
InitMachine, pkg/config/init.go), and those defaults carry no server key.
loadServerFromSettingsFile does not test existence, it tests the key
(its raw["server"] check).

THE TRIGGER IS THE KEY, NOT THE FILE, which is the whole reason this assertion
is worth its lines. "The chart mounts a settings.yaml" does not keep --config
inert. Nest the server section under a profile, rename it, deliver it in a
second file - every one of those still mounts a settings.yaml, and every one of
them hands the flag back its effect. This phase supplies the key; drop it and the
deployment is back where Phase 0 was.

  all in pkg/config/hub_config.go:
  LoadGlobalConfig
  loadGlobalConfigFromSettings
    reads GetGlobalDir() FIRST and UNCONDITIONALLY, and consults the --config
    path only `if !found`
  loadServerFromSettingsFile
    found = the file parses AND raw["server"] exists AND is non-nil

WHAT THE FLAG DOES WHEN IT IS LIVE, WHICH IS NOT A REDIRECT. It cannot be one:
GetGlobalDir (pkg/config/paths.go) is os.UserHomeDir() joined with
GlobalDir and TAKES NO ARGUMENTS, so no flag value can move the directory the
hub reads first. Dropping this key opens two narrower routes instead:

  loadGlobalConfigFromSettings, `if !found` branch:
            the --config path's own directory is searched for a settings.yaml,
            and if that file has a server key it becomes the SOLE source of the
            server config - a substitution of that section, nothing merged
  LoadGlobalConfig, fallback:
            failing that, loadGlobalConfigLegacy(configPath), which loads
            defaults, then ~/.scion/server.yaml, then LAYERS the
            --config path over the result - an overlay

Both are real and neither is "the whole configuration load moves". Keep the
distinction: a mitigation scoped to preventing redirection does not cover an
overlay. A settings.yaml of only profiles and runtimes - a plausible
minimisation, and one that would look like a simplification - is what opens
them.

IN THE INERT STATE IT IS A NO-OP WITH NO SIGNAL, WHICH IS WHY THIS ASSERTION IS
THE ONLY WARNING THERE WILL EVER BE. --config is not marked deprecated -
MarkDeprecated appears twice in cmd/server.go's init, both for --production
(serverStartCmd and serverInstallCmd); the flag itself is a plain StringVarP -
and the two warnings in the load path (both in loadGlobalConfigFromSettings)
are about a server.yaml beside settings.yaml, the second of them additionally
requiring hasServerYAML(dir), which this chart creates nowhere. So while this key is emitted the flag
is accepted and ignored in silence, and without it it takes effect in the same
silence. The author of the refactor that flips it gets no runtime symptom to
discover. They get this message, at render time, or they get nothing.

Non-nil is asserted, not merely present, because that is the condition the
binary tests. `server:` with nothing under it satisfies hasKey and fails
raw["server"] != nil.

hack/verify.sh asserts the same property from the rendered output, in every
permutation. Two checks, on purpose: this one is the one config.extra cannot get
past, that one is the one a template change cannot get past.

The six keys below are nested under server: in V1ServerConfig. A file that
places any of them at the top level parses, installs, and is silently not read.
*/}}
{{- if not (hasKey $doc "server") }}
{{- fail "rendered settings.yaml has no top-level server: section. Two consequences. (1) Every server setting in this file is lost: the hub reads its server settings from the server section only (loadServerFromSettingsFile, pkg/config/hub_config.go). The top-level sections it also applies from this file (applyTopLevelSettingsSections, same file - telemetry, project_defaults, quotas and others) are honoured with or without that key, and none of them carries a server setting. (2) --config goes back to being live, and it is Phase 0's reserved flag. That flag is not inert by nature - at Phase 0 it was fully live, and not because no settings.yaml existed: the hub seeds one from embedded defaults that carry no server key (config.InitGlobal from runServerStart, cmd/server_foreground.go; InitMachine, pkg/config/init.go), and the loader tests the key, not the file (loadServerFromSettingsFile). Emitting this key is what makes the global settings read in loadGlobalConfigFromSettings succeed and the --config path go unread; drop it and loadGlobalConfigFromSettings consults that path instead, where its own settings.yaml becomes the sole source of the server config, and failing that loadGlobalConfigLegacy layers the --config file over the loaded configuration (both pkg/config/hub_config.go). Neither state announces itself: --config is silently accepted and ignored while this key is here - no error, no warning, no log line, and it is not marked deprecated (the init func in cmd/server.go defines it; the two MarkDeprecated calls there are both for --production) - so this render-time failure is the only signal a settings-shape refactor will ever get." }}
{{- end }}
{{- if not (kindIs "map" (get $doc "server")) }}
{{- fail (printf "rendered settings.yaml has a top-level server: key that is not a map (%v). The hub tests raw[\"server\"] != nil (loadServerFromSettingsFile, pkg/config/hub_config.go), so an empty or nulled server section reads as no settings file at all: every server setting is lost, and --config - reserved by Phase 0, live there, and silently accepted and ignored only while this chart emits this key as a map - returns to live as a sole-source substitution in loadGlobalConfigFromSettings or as an overlay in loadGlobalConfigLegacy. Same consequence as omitting the key entirely; see the comment above this check." (get $doc "server")) }}
{{- end }}
{{- $brokerInstances := dig "server" "broker" "instances" (list) $doc }}
{{- if or (not (kindIs "slice" $brokerInstances)) (eq (len $brokerInstances) 0) }}
{{- fail "rendered settings.yaml must carry a non-empty server.broker.instances list" }}
{{- end }}
{{- range $idx, $inst := $brokerInstances }}
{{- if not (kindIs "map" $inst) }}
{{- fail (printf "rendered settings.yaml server.broker.instances[%d] must be a map" $idx) }}
{{- end }}
{{- if not (dig "key" "" $inst) }}
{{- fail (printf "rendered settings.yaml server.broker.instances[%d] must set a non-empty key" $idx) }}
{{- end }}
{{- if not (dig "name" "" $inst) }}
{{- fail (printf "rendered settings.yaml server.broker.instances[%d] must set a non-empty name" $idx) }}
{{- end }}
{{- if not (dig "runtime_target" "type" "" $inst) }}
{{- fail (printf "rendered settings.yaml server.broker.instances[%d] must set a non-empty runtime_target.type" $idx) }}
{{- end }}
{{- end }}
{{- range $key := list "notification_channels" "message_broker" "native_chat" "plugins" "scheduler" "github_app" }}
{{- if hasKey $doc $key }}
{{- fail (printf "rendered settings.yaml has %s at the top level. It belongs under server: - the top-level position parses and is silently ignored. If this came from config.extra, move it to config.extra.server.%s." $key $key) }}
{{- end }}
{{- end }}

{{- /* Hosted mode. Not a tuning knob: without it the server applies workstation
defaults, takes auth-enabled from a development flag and binds 127.0.0.1. */}}
{{- if ne (dig "server" "mode" "" $doc) "hosted" }}
{{- fail (printf "rendered settings.yaml must set server.mode: hosted, got %s. Hosted mode cannot be disabled through this chart, config.extra included." (include "scion-hub.diagValue" (dig "server" "mode" "" $doc))) }}
{{- end }}

{{- /* HA preflight block 1, part 1: an explicit, operator-supplied hub ID. */}}
{{- $emittedHubId := dig "server" "hub" "hub_id" "" $doc }}
{{- if ne $emittedHubId .hubId }}
{{- fail (printf "rendered settings.yaml has server.hub.hub_id: %s, which is not the value supplied in hub.hubId (%s). The hub ID is emitted verbatim and nothing, config.extra included, may substitute it." (include "scion-hub.diagValue" $emittedHubId) (include "scion-hub.diagValue" .hubId)) }}
{{- end }}

{{- /* server.hub.class comes from hub.hubClass only. config.extra may not set or
change it: the class is one input of the hub's --test-mode gate, and a second
source for it is the divergence this check exists to prevent. */}}
{{- $emittedHubClass := toString (dig "server" "hub" "class" "" $doc) }}
{{- if ne $emittedHubClass (toString (dig "hubClass" "" $root.Values.hub)) }}
{{- fail (printf "rendered settings.yaml has server.hub.class: %s, which is not the value of hub.hubClass (%s). Set the hub class with hub.hubClass, not config.extra." (include "scion-hub.diagValue" $emittedHubClass) (include "scion-hub.diagValue" (toString (dig "hubClass" "" $root.Values.hub)))) }}
{{- end }}

{{- /* server.hub.ha comes from scion-hub.effectiveHA only. config.extra may not
set or change it, so scion-hub.haRoutes and the hub's isHADeployment cannot
diverge. */}}
{{- $wantHubHA := not (empty (include "scion-hub.effectiveHA" $root)) }}
{{- $emittedHubHA := eq (toString (dig "server" "hub" "ha" false $doc)) "true" }}
{{- if ne $emittedHubHA $wantHubHA }}
{{- fail (printf "rendered settings.yaml has server.hub.ha: %v, which disagrees with the chart's effective HA setting (%v). Set hub.ha instead of config.extra.server.hub.ha." $emittedHubHA $wantHubHA) }}
{{- end }}

{{- /* HA preflight block 1, part 2: the store. */}}
{{- $emittedDriver := dig "server" "database" "driver" "" $doc }}
{{- if ne $emittedDriver $root.Values.database.driver }}
{{- fail (printf "rendered settings.yaml has server.database.driver: %s but database.driver is %s. Overriding the driver through config.extra bypasses the schema rules that depend on it, including the requirement for a GCS bucket under Postgres." (include "scion-hub.diagValue" $emittedDriver) (include "scion-hub.diagValue" $root.Values.database.driver)) }}
{{- end }}
{{- $emittedDb := dig "server" "database" (dict) $doc }}
{{- if and (toString ($root.Values.database.existingSecret | default "")) (kindIs "map" $emittedDb) (hasKey $emittedDb "url") }}
{{- fail "database.existingSecret is set and config.extra also sets server.database.url. With database.existingSecret the chart injects SCION_SERVER_DATABASE_URL via secretKeyRef; remove server.database.url from config.extra so there is a single source for the database DSN." }}
{{- end }}

{{- /* HA preflight block 1, part 3: hub blob storage. Remote object storage
(gcs or s3), and not the Filestore share - workspace storage is a different
subsystem under server.project_storage and does not satisfy this. */}}
{{- if eq (lower (toString $emittedDriver)) "postgres" }}
{{- if not (has (lower (toString (dig "server" "storage" "provider" "" $doc))) (list "gcs" "s3")) }}
{{- fail (printf "rendered settings.yaml must set server.storage.provider to gcs or s3 under Postgres, got %s. Local blob storage is not HA-safe and the hub refuses to start. This is the hub's own blob store; the Filestore workspace share does not satisfy it." (include "scion-hub.diagValue" (dig "server" "storage" "provider" "" $doc))) }}
{{- end }}
{{- if not (dig "server" "storage" "bucket" "" $doc) }}
{{- fail "rendered settings.yaml must set a non-empty server.storage.bucket under Postgres" }}
{{- end }}
{{- end }}

{{- /* External Conduit Relay requires a shared PostgreSQL database across Hub
and Relay pods (relay_instances, hub_settings, and Postgres LISTEN/NOTIFY
revocations). Checking the merged document also catches config.extra setting
server.hub.conduit.relay_mode: external alongside database.driver: sqlite. */}}
{{- $conduitDoc := dig "server" "hub" "conduit" (dict) $doc }}
{{- if kindIs "map" $conduitDoc }}
{{- if eq (lower (trim (toString (dig "relay_mode" "" $conduitDoc)))) "external" }}
{{- if ne (toString $emittedDriver) "postgres" }}
{{- fail (printf "rendered settings.yaml sets server.hub.conduit.relay_mode: external with server.database.driver: %s. External Conduit Relay requires a shared PostgreSQL database across Hub and Relay pods (relay_instances, hub_settings, and Postgres LISTEN/NOTIFY revocations), whereas SQLite is an isolated per-pod file on emptyDir. Set database.driver: postgres (with cloudsql.enabled: true or database.existingSecret, and storage.provider: gcs or s3), or remove server.hub.conduit.relay_mode from config.extra." (include "scion-hub.diagValue" $emittedDriver)) }}
{{- end }}
{{- end }}
{{- end }}

{{- /*
server.hub.public_url is refused outright. This is the only assertion in this
file that guards a channel the chart itself owns, and that is exactly why it was
missing until someone went looking.

The base URL has two consumers and they do not read the same source. Read from
the hub rather than assumed, and every step verified independently by review:

  pkg/config/settings_v1.go, V1ServerHubConfig.PublicURL
                                PublicURL carries koanf:"public_url"
  pkg/config/settings_v1.go, ConvertV1ServerToGlobalConfig
                                if v1.Hub.PublicURL != "" { gc.Hub.Endpoint = it }
  cmd/server_foreground.go, resolveHubEndpointWithSource (via resolveHubEndpoint)
                                returns cfg.Hub.Endpoint - and this is its FIRST
                                statement, ahead of --base-url and
                                SCION_SERVER_BASE_URL
  cmd/server_foreground.go, initWebServer
                                never reads cfg.Hub.Endpoint

So public_url outranks both other channels for the agent endpoint, and the OAuth
side cannot see it at any precedence. SCION_SERVER_BASE_URL is the only source
both consumers honour, which is why the chart sets that and nothing else - it
makes the two agree by construction rather than by the operator keeping them in
step.

REFUSED OUTRIGHT, not merely when it disagrees with hub.baseUrl. Permitting an
equal value would create a second source of truth that has to be kept in sync,
and the failure of that sync IS the bug: set both equal today, change hub.baseUrl
tomorrow, and you get the split - from a values file that passed the guard on the
day it was written. The permissive rule guards the moment of authorship, not the
lifetime of the file, and there is nothing on the other side of the trade. A
public_url equal to baseUrl buys the operator nothing, so the only configurations
it would admit are the ones that are useless now and dangerous later.

Rendering public_url therefore does not override the base URL. It SPLITS it: the
agent endpoint moves and the OAuth redirect does not, in one process, with both
values looking correct from their own side and no line in any manifest that
looks wrong. The failure surfaces later as redirects to the wrong host.

Reachable today, not hypothetically: config.extra is deep-merged over this tree
before these assertions run, so config.extra.server.hub.public_url renders. That
is the path hack/verify.sh proves this assertion against. The argv channel is
closed by the reserved-flag list and the environment channel by the schema; this
is the third channel and the chart is the only thing that writes it.

public_url is an ALIAS: a settings key that is a second name for a value the
chart already sets through a different channel. That is the hazard, and it is
not the server.hub prefix - nothing about that prefix is dangerous, and an alias
need not live anywhere near the value it renames. The collision check below
cannot see this one either, because the chart never writes public_url; the two
rules cover disjoint halves.

So this is a denylist of one, and Phase 5a owns replacing it with the alias
enumeration: every settings key that is a second name for something the chart
sets elsewhere, derived by walking what the chart sets and asking what else
names each quantity. Small, closed, checkable from the chart side alone, and it
narrows config.extra not at all. Phase 5a because it is the phase that wants a
public hostname and will reach for this key first.

Do not add a second key here instead of converting it. The failure mode of a
denylist of one is not that it stays at one - it is that the second key goes in
cheaply and the addition makes the list look adequate. Two entries read as a
considered policy; one entry reads as a stub, and a stub is the only thing that
ever gets converted.
*/}}
{{- if dig "server" "hub" "public_url" "" $doc }}
{{- fail (printf "rendered settings.yaml sets server.hub.public_url: %s. The chart refuses this key. It does not override the hub's base URL, it splits it: the agent endpoint reads server.hub.public_url, the OAuth redirect resolver never reads the settings file, and the two then disagree inside one process while both look correct. Set the base URL through hub.baseUrl, which the chart renders as SCION_SERVER_BASE_URL - the only source both resolvers honour, so they agree by construction. If you reached this through config.extra, remove server.hub.public_url from it." (include "scion-hub.diagValue" (dig "server" "hub" "public_url" "" $doc))) }}
{{- end }}

{{- /* The discriminator for the two auth modes. The subtree it selects is not
rendered yet; see the comment in the rendered file. */}}
{{- $rootAuth := $root.Values.auth | default (dict) }}
{{- if ne (dig "server" "auth" "mode" "" $doc) $rootAuth.mode }}
{{- fail (printf "rendered settings.yaml has server.auth.mode: %s but auth.mode is %s." (include "scion-hub.diagValue" (dig "server" "auth" "mode" "" $doc)) (include "scion-hub.diagValue" $rootAuth.mode)) }}
{{- end }}
{{- /*
The IAP proxy and transport settings, checked on the merged document because
config.extra can supply the keys the chart leaves out (the audience and the
whole transport block when their values are empty).

The audience is required on every proxy render, HA or not: initHubServer and
initWebServer (cmd/server_foreground.go) both refuse provider iap without one.
Its SHAPE is checked only where the hub checks it, on an HA shape, by
isSupportedIAPAudience; outside HA the hub verifies JWTs against whatever
non-empty value it is given. The shape is matched on the normalised value,
trim (strip trailing slashes (trim aud)) - sprig's trim is strings.TrimSpace -
with the plain pattern in scion-hub.iapAudiencePattern. The inner trim and the
strip are validateHostedHAPreflight's TrimRight(TrimSpace(aud), "/"); the outer
trim is the TrimSpace inside isSupportedIAPAudience. On that value the pattern
accepts exactly what isSupportedIAPAudience accepts, and
TestHelmChartIAPAudiencePattern (cmd/helm_chart_iap_audience_test.go) checks the
two against each other.

The HA half replaces the acknowledgement this chart used to demand: with every
gate validateHostedHAPreflight applies under auth.mode proxy now modelled, a
proxy HA render that is missing one is refused here, naming the chart value
that supplies it. hack/ha-gates.txt is the measurement that the chart's own HA
fixtures leave only the session secret, which arrives by env, not by this file.
*/}}
{{- $routes := include "scion-hub.haRoutes" $root }}
{{- if eq (dig "server" "auth" "mode" "" $doc) "proxy" }}
{{- $emittedProvider := dig "server" "auth" "proxy" "provider" "" $doc }}
{{- if ne (toString $emittedProvider) "iap" }}
{{- fail (printf "rendered settings.yaml has server.auth.proxy.provider: %s under auth.mode proxy; this chart renders only iap. Set auth.proxy.provider: iap, or supply the whole file through config.existingSecret." (include "scion-hub.diagValue" $emittedProvider)) }}
{{- end }}
{{- $emittedAudience := toString (dig "server" "auth" "proxy" "iap" "audience" "" $doc) }}
{{- if not (regexReplaceAll "/+$" (trim $emittedAudience) "") }}
{{- fail "auth.mode is proxy with provider iap, but no IAP audience is set, and the hub refuses to start without one: initHubServer and initWebServer (cmd/server_foreground.go) both fail with \"auth.proxy.iap.audience is required when auth.mode=proxy and provider=iap\", and this chart always enables the web server. Set auth.proxy.iap.audience to the IAP resource path - /projects/<number>/global/backendServices/<id> behind a GKE load balancer, or /projects/<number>/locations/<region>/services/<name> for Cloud Run." }}
{{- end }}
{{- if $routes }}
{{- $problems := list }}
{{- $normalisedAudience := trim (regexReplaceAll "/+$" (trim $emittedAudience) "") }}
{{- if not (regexMatch (include "scion-hub.iapAudiencePattern" $root) $normalisedAudience) }}
{{- $problems = append $problems (printf "auth.proxy.iap.audience is %s, which is not /projects/<number>/global/backendServices/<id> or /projects/<number>/locations/<region>/services/<name> (isSupportedIAPAudience)" (include "scion-hub.diagValue" $emittedAudience)) }}
{{- end }}
{{- $transport := dig "server" "auth" "transport" (dict) $doc }}
{{- if not (kindIs "map" $transport) }}{{- $transport = dict }}{{- end }}
{{- if ne (toString (dig "mode" "" $transport)) "iap" }}
{{- $problems = append $problems (printf "server.auth.transport.mode is %s, and must be iap - set auth.transport.mode: iap" (include "scion-hub.diagValue" (dig "mode" "" $transport))) }}
{{- end }}
{{- if not (regexReplaceAll "/+$" (trim (toString (dig "oidc_audience" "" $transport))) "") }}
{{- $problems = append $problems "server.auth.transport.oidc_audience is empty once surrounding whitespace and trailing slashes are removed, as the preflight removes them - set auth.transport.oidcAudience to the IAP OAuth client ID" }}
{{- end }}
{{- if not (trim (toString (dig "platform_auth_sa" "" $transport))) }}
{{- $problems = append $problems "server.auth.transport.platform_auth_sa is empty - set auth.transport.platformAuthSa to the service account email the hub mints transport tokens as" }}
{{- end }}
{{- if $problems }}
{{- fail (printf "This release cannot start the deployment these values describe. %s, so the hub's isHADeployment test is true and its hosted HA preflight (validateHostedHAPreflight, cmd/server_foreground.go) runs before it serves anything. Under auth.mode proxy that preflight refuses this settings.yaml: %s." $routes (join "; " $problems)) }}
{{- end }}
{{- end }}
{{- end }}
{{- /*
The transport keys in the spelling a settings file binds. GlobalConfig's
TransportAuthConfig (pkg/config/hub_config.go) uses oidcAudience and
platformAuthSA as koanf tags, which is the environment mapper's spelling; the
settings file is read through V1TransportConfig (pkg/config/settings_v1.go),
which binds oidc_audience and platform_auth_sa. yaml.v3 drops the other spelling
without an error, so the hub would start with no transport audience or service
account. Reachable only through config.extra; the chart's own render is
snake_case.
*/}}
{{- $transportDoc := dig "server" "auth" "transport" (dict) $doc }}
{{- if kindIs "map" $transportDoc }}
{{- range $key, $_ := $transportDoc }}
{{- if has $key (list "oidcAudience" "platformAuthSA" "platformAuthSa") }}
{{- fail (printf "rendered settings.yaml sets server.auth.transport.%s. That spelling binds nothing in a settings file and fails silently: settings.yaml reads oidc_audience and platform_auth_sa (V1TransportConfig, pkg/config/settings_v1.go), while %s is the environment mapper's spelling (TransportAuthConfig, pkg/config/hub_config.go). Use auth.transport.oidcAudience and auth.transport.platformAuthSa, which the chart renders correctly, or rename the key in config.extra to %s." $key $key (ternary "oidc_audience" "platform_auth_sa" (eq $key "oidcAudience"))) }}
{{- end }}
{{- end }}
{{- end }}

{{- /*
The oauth client credentials. THIS REPLACED AN ACKNOWLEDGEMENT KEY, and the
replacement is the point rather than an implementation detail.

auth.acknowledgeOAuthUnlanded used to stand here: a required opt-in that made the
operator confirm they understood oauth mode would render without the credentials
it needs. That was correct while the chart had no channel for them. It is not
correct now, and leaving it would have been the worse outcome of the two - a
permanent required key that guards nothing teaches the reflex of setting
acknowledgements to true, which is the reflex that makes the NEXT one useless.

WHAT IS CHECKED IS THE RENDERED DOCUMENT, NOT THE VALUES. So config.extra
satisfies it exactly as auth.oauth.web does, which is deliberate: an operator who
supplies server.oauth through config.extra has met the requirement, and a guard
that demanded the chart's own value instead would be demanding a spelling rather
than a state.

THE HARM IS SILENT, WHICH IS WHY THIS IS A REFUSAL. Nothing validates these
credentials at startup - they are copied into the server config unchecked by
buildHubServerConfig (cmd/server_foreground.go) - so a hub in oauth mode with no credentials
STARTS, binds, and passes /readyz. The failure arrives per request, at login:
WebServer.handleOAuthLogin (pkg/hub/web.go) returns 503 "OAuth not configured" or 400 "OAuth
provider %s is not configured". Green in every Kubernetes signal, and nobody can
log in. That is worse than a crashloop, because nothing pages for it.

WEB, NOT ANY CLIENT TYPE. The hub keys the login check by client type -
OAuthService.IsProviderConfiguredForClient(OAuthClientTypeWeb, provider),
pkg/hub/oauth.go
- so credentials under server.oauth.cli or server.oauth.device satisfy nothing
for a browser login. A check that accepted any client type would pass exactly the
configuration that fails. cli and device are not refused; they are just not
counted here.

BOTH HALVES, PER PROVIDER. The hub's own check
(OAuthClientConfig.IsProviderConfigured, pkg/hub/oauth.go) requires both the
client ID and the client secret, so a half-set provider is treated as not
configured: no login button is offered for it, and nothing says why. Half a
credential then looks exactly like a provider that was never set up, which is
why the render names the missing half here.

Scoped to the rendered document, and therefore not evaluated under
config.existingSecret - this whole template is skipped there, correctly, because
the chart renders no auth mode in that shape and the operator's file is theirs.
*/}}
{{- /*
External OIDC login (server.oidc_login): camelCase trap guard and startup-parity
validation matching validateOIDCLoginConfig (pkg/hub/oauth.go).

First, reject camelCase spellings (displayName, issuerUrl, issuerURL, clientId,
clientID, clientSecret) unconditionally, matching server.oauth and
server.auth.transport: settings.yaml binds snake_case via V1OIDCLoginConfig
(pkg/config/settings_v1.go), and yaml.v3 drops camelCase keys silently.

Second, whenever server.oidc_login.enabled is true in the merged document
(whether from auth.oidcLogin or config.extra.server.oidc_login), mirror
validateOIDCLoginConfig: require a well-formed issuer_url (https:// or
http://localhost / http://127.0.0.1, no query parameters or fragment) and a
non-empty client_id. client_secret is intentionally optional for public OIDC
clients.
*/}}
{{- $oidcLoginDoc := dig "server" "oidc_login" (dict) $doc }}
{{- $oidcLoginComplete := false }}
{{- if kindIs "map" $oidcLoginDoc }}
{{- $oidcCamelMap := dict
    "displayName" "display_name"
    "issuerUrl" "issuer_url"
    "issuerURL" "issuer_url"
    "clientId" "client_id"
    "clientID" "client_id"
    "clientSecret" "client_secret" }}
{{- range $key, $_ := $oidcLoginDoc }}
{{- if hasKey $oidcCamelMap $key }}
{{- fail (printf "rendered settings.yaml sets server.oidc_login.%s. That spelling binds nothing in a settings file and fails silently: settings.yaml reads display_name, issuer_url, client_id, and client_secret (V1OIDCLoginConfig, pkg/config/settings_v1.go), while %s is the environment mapper's spelling. yaml.v3 drops the unknown key with no error. Use auth.oidcLogin.*, which the chart renders in snake_case, or rename the key in config.extra to %s." $key $key (index $oidcCamelMap $key)) }}
{{- end }}
{{- end }}
{{- if and (hasKey $oidcLoginDoc "enabled") (not (kindIs "invalid" (index $oidcLoginDoc "enabled"))) }}
{{- if not (kindIs "bool" (index $oidcLoginDoc "enabled")) }}
{{- fail (printf "rendered settings.yaml sets server.oidc_login.enabled to %s; it must be a boolean (true or false)." (include "scion-hub.diagValue" (index $oidcLoginDoc "enabled"))) }}
{{- end }}
{{- if index $oidcLoginDoc "enabled" }}
{{- $docIssuer := trim (toString (dig "issuer_url" "" $oidcLoginDoc)) }}
{{- $docClientId := trim (toString (dig "client_id" "" $oidcLoginDoc)) }}
{{- if not $docIssuer }}
{{- fail "rendered settings.yaml enables server.oidc_login, which requires server.oidc_login.issuer_url (matching validateOIDCLoginConfig, pkg/hub/oauth.go). Set auth.oidcLogin.issuerUrl or config.extra.server.oidc_login.issuer_url." }}
{{- end }}
{{- if regexMatch "\\s" $docIssuer }}
{{- fail (printf "rendered settings.yaml sets server.oidc_login.issuer_url to %s, which contains whitespace." (include "scion-hub.diagValue" $docIssuer)) }}
{{- end }}
{{- if contains "?" $docIssuer }}
{{- fail (printf "rendered settings.yaml sets server.oidc_login.issuer_url to %s: issuer_url must not contain query parameters (matching validateOIDCLoginConfig, pkg/hub/oauth.go)." (include "scion-hub.diagValue" $docIssuer)) }}
{{- end }}
{{- if contains "#" $docIssuer }}
{{- fail (printf "rendered settings.yaml sets server.oidc_login.issuer_url to %s: issuer_url must not contain a fragment (matching validateOIDCLoginConfig, pkg/hub/oauth.go)." (include "scion-hub.diagValue" $docIssuer)) }}
{{- end }}
{{- if not (or (regexMatch "^https://[^/?#@\\s]+(/[^?#\\s]*)?$" $docIssuer) (regexMatch "^http://(localhost|127\\.0\\.0\\.1)(:[0-9]+)?(/[^?#\\s]*)?$" $docIssuer)) }}
{{- fail (printf "rendered settings.yaml sets server.oidc_login.issuer_url to %s: issuer_url must use https:// (or http://localhost / http://127.0.0.1 for local dev), matching validateOIDCLoginConfig (pkg/hub/oauth.go)." (include "scion-hub.diagValue" $docIssuer)) }}
{{- end }}
{{- if not $docClientId }}
{{- fail "rendered settings.yaml enables server.oidc_login, which requires server.oidc_login.client_id (matching validateOIDCLoginConfig, pkg/hub/oauth.go). Set auth.oidcLogin.clientId or config.extra.server.oidc_login.client_id." }}
{{- end }}
{{- $oidcLoginComplete = true }}
{{- end }}
{{- end }}
{{- end }}

{{- if eq (dig "server" "auth" "mode" "" $doc) "oauth" }}
{{- $web := dig "server" "oauth" "web" (dict) $doc }}
{{- $complete := list }}
{{- $partial := list }}
{{- range $provider, $creds := $web }}
{{- $id := dig "client_id" "" $creds }}
{{- $secret := dig "client_secret" "" $creds }}
{{- if and $id $secret }}
{{- $complete = append $complete $provider }}
{{- else if or $id $secret }}
{{- $partial = append $partial (printf "%s (has %s, missing %s)" $provider (ternary "client_id" "client_secret" (ne $id "")) (ternary "client_secret" "client_id" (ne $id ""))) }}
{{- end }}
{{- end }}
{{- if $partial }}
{{- fail (printf "rendered settings.yaml has an incomplete OAuth web client credential: %s. A provider needs both halves, and a missing half does not fail loudly. The hub's check requires both the client ID and the client secret (OAuthClientConfig.IsProviderConfigured, pkg/hub/oauth.go), so with either half missing the provider is treated as not configured and is not offered at all, and the half that is set sits in the settings Secret doing nothing. Either way a half-set credential fails later, and less legibly, than this message. Set both auth.oauth.web.<provider>.clientId and .clientSecret, or neither." (join ", " $partial)) }}
{{- end }}
{{- if and (not $complete) (not $oidcLoginComplete) }}
{{- fail "settings.yaml renders server.auth.mode: oauth, but no complete OAuth web client credential is present and server.oidc_login is not enabled, so nobody would be able to log in to this deployment. Nothing catches this at runtime: the credentials are copied into the server config unvalidated (buildHubServerConfig, cmd/server_foreground.go), so the hub starts, binds and passes /readyz, and every login fails with \"OAuth provider <name> is not configured\" (WebServer.handleOAuthLogin, pkg/hub/web.go) - green in Kubernetes, unusable by humans. Set auth.oauth.web.google.clientId and auth.oauth.web.google.clientSecret (or the github pair), enable auth.oidcLogin (with issuerUrl and clientId), supply server.oauth.web or server.oidc_login through config.extra, or use auth.mode=proxy. Credentials under server.oauth.cli or server.oauth.device do NOT satisfy this: the hub keys the login check by client type (OAuthService.IsProviderConfiguredForClient, pkg/hub/oauth.go) and a browser login reads the web client only." }}
{{- end }}
{{- end }}

{{- /*
The camelCase trap, refused by name.

settings.yaml binds client_id/client_secret (V1OAuthProviderConfig,
pkg/config/settings_v1.go). The SCION_SERVER_* env mapper binds
clientId/clientSecret (OAuthProviderConfig, pkg/config/hub_config.go). The
doc comment on envKeyToConfigKey states the camelCase form explicitly, so it is
the spelling a careful reader arrives at - and in this file it binds nothing.
yaml.v3 drops the unknown key silently: no error, no warning, an empty field, a
hub that starts and refuses every login.

Reachable only through config.extra, because the chart's own render always emits
snake_case. That makes it the same class of hazard as server.hub.public_url
above - a key the chart cannot produce but an operator can - and it is checked
for the same reason.

Measured rather than reasoned: both spellings written into a real settings.yaml
and read back through config.LoadGlobalConfig, snake_case populating
cfg.OAuth.Web.Google and camelCase leaving it empty, each with the other as its
twin. harness/zz_p3_oauth_settings_probe_test.go.

Walks every client type, not just web. cli and device are not rendered by the
chart and are not required by the check above, but they bind through the same
struct, so the misspelling is silent there too.
*/}}
{{- range $clientType, $providers := (dig "server" "oauth" (dict) $doc) }}
{{- if kindIs "map" $providers }}
{{- range $provider, $creds := $providers }}
{{- if kindIs "map" $creds }}
{{- range $key, $_ := $creds }}
{{- if or (eq $key "clientId") (eq $key "clientSecret") }}
{{- fail (printf "rendered settings.yaml sets server.oauth.%s.%s.%s. That spelling binds nothing in a settings file and fails silently: settings.yaml reads client_id and client_secret (V1OAuthProviderConfig, pkg/config/settings_v1.go), while clientId and clientSecret are the SCION_SERVER_* environment mapper's spelling (pkg/config/server_env_table.go). yaml.v3 drops the unknown key with no error, so the credential is simply absent and the hub starts and refuses every login. Rename it to %s. If you reached this through config.extra, that is the only way to reach it - the chart's own render emits snake_case." $clientType $provider $key (ternary "client_id" "client_secret" (eq $key "clientId"))) }}
{{- end }}
{{- end }}
{{- end }}
{{- end }}
{{- end }}
{{- end }}
{{- end }}

{{/*
The rendered settings.yaml.

Built as a dictionary and marshalled, so the output is valid YAML by
construction rather than by careful indentation, and so config.extra can be a
real deep merge rather than a text append.
*/}}
{{- define "scion-hub.settings" -}}
{{- $hubId := include "scion-hub.hubId" . }}
{{- include "scion-hub.assertConfigSource" . }}
{{- $driver := .Values.database.driver }}

{{- /* server.hub. hub_name, not name: the koanf tag is hub_name. */}}
{{- include "scion-hub.assertNoCredential" (dict "value" .Values.hub.name "source" "hub.name") }}
{{- $hub := dict "hub_id" $hubId "hub_name" .Values.hub.name }}
{{- /*
server.hub.class from hub.hubClass. Omitted when empty (the default): an absent
key and an empty one both mean "not a test hub". The schema admits only "" and
"test", and the hub matches "test" exactly (config.IsTestHubClass).
*/}}
{{- if eq (toString (dig "hubClass" "" .Values.hub)) "test" }}
{{- $hub = set $hub "class" "test" }}
{{- else if (dig "hubClass" "" .Values.hub) }}
{{- fail (printf "hub.hubClass must be empty or \"test\", got %s." (include "scion-hub.diagValue" (toString .Values.hub.hubClass))) }}
{{- end }}
{{- /*
server.hub.ha from scion-hub.effectiveHA. Omitted when false (the default for
single-replica SQLite/local renders) so minimal goldens stay byte-identical.
*/}}
{{- if include "scion-hub.effectiveHA" . }}
{{- $hub = set $hub "ha" true }}
{{- end }}
{{- /*
server.hub.admin_emails, the V1ServerHubConfig spelling. Omitted when empty:
parseAdminEmails (cmd/server_foreground.go) treats an absent list and an empty
one the same, and an absent key keeps the rendered file free of a no-op line.
*/}}
{{- with .Values.hub.adminEmails }}
{{- $hub = set $hub "admin_emails" (toStrings .) }}
{{- end }}
{{- /*
server.hub.public_ingress from hub.publicIngress: non-IAP public ingress origin
and optional category narrowing. Traffic arrives on the existing single :8080
listener (no second container or Service port). Omitted when both url and
disabledCategories are empty so default renders stay byte-identical.
*/}}
{{- $piValues := .Values.hub.publicIngress | default (dict) }}
{{- $piUrl := trim (toString ($piValues.url | default "")) }}
{{- $piDisabled := $piValues.disabledCategories | default (list) }}
{{- $piOut := dict }}
{{- if $piUrl }}
{{- include "scion-hub.assertNoCredential" (dict "value" $piUrl "source" "hub.publicIngress.url") }}
{{- if not (regexMatch "^https://[^\\s/?#@]+$" $piUrl) }}
{{- fail (printf "hub.publicIngress.url is %s; it must be an https:// origin with no path, query, fragment, or userinfo (for example https://public.example.com)." (include "scion-hub.diagValue" $piUrl)) }}
{{- end }}
{{- $baseUrlHost := lower (regexReplaceAll "/.*$" (regexReplaceAll "(?i)^https?://" (include "scion-hub.baseUrl" .) "") "") }}
{{- $piHost := lower (trimPrefix "https://" $piUrl) }}
{{- if eq $piHost $baseUrlHost }}
{{- fail (printf "hub.publicIngress.url (%s) must use a distinct host from hub.baseUrl (%s)." (include "scion-hub.diagValue" $piUrl) (include "scion-hub.diagValue" (include "scion-hub.baseUrl" .))) }}
{{- end }}
{{- $piOut = set $piOut "url" $piUrl }}
{{- end }}
{{- if $piDisabled }}
{{- $piCats := list }}
{{- range $cat := $piDisabled }}
{{- $cs := trim (toString $cat) }}
{{- if not (has $cs (list "health" "oidc" "webhooks")) }}
{{- fail (printf "hub.publicIngress.disabledCategories contains unsupported category %s; allowed values are health, oidc, webhooks." (include "scion-hub.diagValue" $cat)) }}
{{- end }}
{{- $piCats = append $piCats $cs }}
{{- end }}
{{- $piOut = set $piOut "disabled_categories" $piCats }}
{{- end }}
{{- if gt (len $piOut) 0 }}
{{- $hub = set $hub "public_ingress" $piOut }}
{{- end }}

{{- /*
server.database. The key is url, not dsn. Pool settings live in settings.yaml
so the chart owns and validates them in one place; SCION_SERVER_DATABASE_*
overrides in hub.extraEnv are refused so env vars cannot silently supersede
these rendered values.
*/}}
{{- $database := dict "driver" $driver
    "max_open_conns" (int .Values.database.maxOpenConns)
    "max_idle_conns" (int .Values.database.maxIdleConns)
    "conn_max_lifetime" .Values.database.connMaxLifetime
    "conn_max_idle_time" .Values.database.connMaxIdleTime }}

{{- /*
The reserved position, now filled. Under password auth this value carries the
credential, which is why it is built here - inside the document that becomes the
settings Secret - and never passed through a ConfigMap, an argument vector or a
pod annotation. Only under postgres: a sqlite hub has no URL and rendering an
empty one would make server.database.url present-but-blank, which reads to the
HA preflight as configured.
*/}}
{{- $extDb := include "scion-hub.databaseExternalSecret" . | fromYaml }}
{{- if eq $driver "postgres" }}
{{- if not $extDb }}
{{- $database = set $database "url" (include "scion-hub.databaseUrl" .) }}
{{- end }}
{{- $conduitForDb := include "scion-hub.conduitConfig" . | fromYaml }}
{{- $relayOnForDb := eq (include "scion-hub.relayEnabled" .) "true" }}
{{- if or (eq (toString $conduitForDb.relayMode) "external") $relayOnForDb }}
{{- $explicitRelayRole := trim (toString (.Values.database.relayRole | default "")) }}
{{- if $extDb }}
{{- if $explicitRelayRole }}
{{- $database = set $database "relay_role" $explicitRelayRole }}
{{- end }}
{{- else }}
{{- $hubDbUser := include "scion-hub.databaseUser" . }}
{{- $relayDbUser := ternary $explicitRelayRole (include "scion-hub.relayDatabaseUser" .) (ne $explicitRelayRole "") }}
{{- if and $relayDbUser (ne $relayDbUser $hubDbUser) }}
{{- $database = set $database "relay_role" $relayDbUser }}
{{- end }}
{{- end }}
{{- end }}
{{- end }}

{{- /* server.storage: the HUB'S BLOB STORE. Not the Filestore workspace share. */}}
{{- $storage := dict "provider" .Values.storage.provider }}
{{- $storageProvider := lower (toString .Values.storage.provider) }}
{{- if has $storageProvider (list "gcs" "s3") }}
{{- $bucket := .Values.storage.bucket }}
{{- if not $bucket }}
{{- fail (printf "storage.bucket is required when storage.provider is %s: a remote object storage provider cannot function without a bucket name." $storageProvider) }}
{{- end }}
{{- $storage = set $storage "bucket" $bucket }}
{{- end }}
{{- if eq $storageProvider "s3" }}
{{- if .Values.storage.region }}
{{- $storage = set $storage "region" .Values.storage.region }}
{{- end }}
{{- if .Values.storage.endpoint }}
{{- $storage = set $storage "endpoint" .Values.storage.endpoint }}
{{- end }}
{{- if .Values.storage.forcePathStyle }}
{{- $storage = set $storage "force_path_style" true }}
{{- end }}
{{- end }}

{{- /*
server.oauth: the web client credentials, and ONLY when they are set.

SNAKE_CASE HERE, camelCase IN THE VALUES, AND THAT IS NOT AN INCONSISTENCY -
it is two different schemas that happen to describe the same field. settings.yaml
binds through V1OAuthProviderConfig (pkg/config/settings_v1.go), whose yaml
tags are client_id and client_secret. The SCION_SERVER_* env mapper binds through
OAuthProviderConfig (pkg/config/hub_config.go), whose koanf tags are clientId
and clientSecret, mapped via pkg/config/server_env_table.go. Same value, same hub,
two spellings, selected by channel.

MEASURED, BOTH SPELLINGS, ON A REAL LOAD. Written into a settings.yaml on disk
and read back through config.LoadGlobalConfig: client_id/client_secret populate
cfg.OAuth.Web.Google and make IsProviderConfiguredForClient(web, google) true;
clientId/clientSecret leave both fields empty and it returns false. yaml.v3 drops
the unknown key without an error, so the wrong spelling is not a failure the
operator sees - it is a hub that starts and refuses every login. The probe is
parked at harness/zz_p3_oauth_settings_probe_test.go with its negative twin.

EMITTED ONLY WHEN NON-EMPTY. An empty client_id is not the same as no client_id
to the collision check, and it is not the same to a reader of the rendered file:
a rendered `client_id: ""` looks like a credential that failed to interpolate.
Absent means absent.

A provider needs BOTH halves to be emitted at all. Half a credential configures
nothing - OAuthClientConfig.IsProviderConfigured tests ClientID alone (pkg/hub/oauth.go), so
an ID with no secret reports the provider as CONFIGURED and then fails the token
exchange at login. The assertion in assertSettings refuses that pairing by name;
this is only the render.
*/}}
{{- $oauthWeb := dict }}
{{- $auth := .Values.auth | default (dict) }}
{{- $authOauth := $auth.oauth | default (dict) }}
{{- $webValues := $authOauth.web | default (dict) }}
{{- range $provider := list "google" "github" }}
{{- $creds := index $webValues $provider }}
{{- if or $creds.clientId $creds.clientSecret }}
{{- $entry := dict }}
{{- if $creds.clientId }}
{{- $entry = set $entry "client_id" $creds.clientId }}
{{- end }}
{{- if $creds.clientSecret }}
{{- $entry = set $entry "client_secret" $creds.clientSecret }}
{{- end }}
{{- $oauthWeb = set $oauthWeb $provider $entry }}
{{- end }}
{{- end }}

{{- /*
server.auth.proxy and server.auth.transport: the IAP proxy identity and the
transport credential for dispatched agents. Snake_case under server.auth, which
is where V1AuthConfig binds them (pkg/config/settings_v1.go); the camelCase
spellings bind nothing in this file and are refused in assertSettings.

THE PROXY BLOCK IS NOT OPTIONAL UNDER auth.mode proxy. initWebServer
(cmd/server_foreground.go) refuses to start with "auth.mode=proxy requires
auth.proxy configuration" when it is absent, and both initWebServer and
initHubServer refuse provider iap without an audience. This chart always passes
--enable-web, so a proxy render without an audience is a release that cannot
start - refused here, on every shape, not only on HA ones.

ONLY iap IS MODELLED. The hub's jwt provider is refused rather than left to
config.extra: this define writes server.auth.proxy.provider, and
assertNoExtraCollision forbids config.extra from overwriting a key the chart
writes, so jwt is reachable only through config.existingSecret. Saying so at
render time is better than the collision message, which would not mention the
route.

The audience is rendered normalised as the HA preflight normalises it -
surrounding whitespace trimmed, then trailing slashes stripped
(strings.TrimRight(strings.TrimSpace(aud), "/") in validateHostedHAPreflight),
then trimmed once more. The last trim is the one isSupportedIAPAudience applies
inside its own strings.Split; rendering it means a value such as "<path> /"
reaches the hub as "<path>" rather than "<path> ", so the value the hub
verifies JWTs against is the value its preflight approved.
*/}}
{{- $authOut := dict "mode" $auth.mode }}
{{- $proxyValues := $auth.proxy | default (dict) }}
{{- $iapValues := $proxyValues.iap | default (dict) }}
{{- $audience := trim (regexReplaceAll "/+$" (trim (toString ($iapValues.audience | default ""))) "") }}
{{- if eq (toString $auth.mode) "proxy" }}
{{- $provider := toString ($proxyValues.provider | default "iap") }}
{{- if ne $provider "iap" }}
{{- fail (printf "auth.proxy.provider is %s, but this chart models only iap. The hub's jwt proxy provider (server.auth.proxy.jwt) is not modelled, and config.extra cannot reach it because the chart writes server.auth.proxy.provider and config.extra may not overwrite a key the chart writes. To run a jwt proxy, supply the whole settings file through config.existingSecret. The header provider is refused by the hub's web server, which this chart always enables (initWebServer, cmd/server_foreground.go)." (include "scion-hub.diagValue" $proxyValues.provider)) }}
{{- end }}
{{- $proxyOut := dict "provider" $provider }}
{{- if $audience }}
{{- $proxyOut = set $proxyOut "iap" (dict "audience" $audience) }}
{{- end }}
{{- $authOut = set $authOut "proxy" $proxyOut }}
{{- else if $audience }}
{{- fail (printf "auth.proxy.iap.audience is set (%s) but auth.mode is %s. The chart renders server.auth.proxy only under auth.mode proxy, so the audience would be silently discarded. Remove it, or set auth.mode: proxy." (include "scion-hub.diagValue" $iapValues.audience) (include "scion-hub.diagValue" $auth.mode)) }}
{{- end }}
{{- /*
server.auth.transport. Rendered only when a mode is chosen. The minter in
initHubServer (cmd/server_foreground.go) refuses to start without
platform_auth_sa for any mode but none, and without an audience unless the mode
is cloudrun_invoker, which falls back to the hub endpoint
(resolveTransportAudience). A value set under an empty or none mode reaches
nothing, so it is refused rather than discarded.
*/}}
{{- $transportValues := $auth.transport | default (dict) }}
{{- $transportMode := toString ($transportValues.mode | default "") }}
{{- $oidcAudience := trim (toString ($transportValues.oidcAudience | default "")) }}
{{- $platformAuthSa := trim (toString ($transportValues.platformAuthSa | default "")) }}
{{- if not (has $transportMode (list "" "none" "iap" "cloudrun_invoker")) }}
{{- fail (printf "auth.transport.mode is %s; it must be one of \"\", none, iap, cloudrun_invoker." (include "scion-hub.diagValue" $transportValues.mode)) }}
{{- end }}
{{- if has $transportMode (list "" "none") }}
{{- $inert := list }}
{{- if $oidcAudience }}{{- $inert = append $inert "auth.transport.oidcAudience" }}{{- end }}
{{- if $platformAuthSa }}{{- $inert = append $inert "auth.transport.platformAuthSa" }}{{- end }}
{{- if $inert }}
{{- fail (printf "%s set while auth.transport.mode is %s. The hub mints no transport tokens in that mode, so the value would reach nothing. Set auth.transport.mode (iap or cloudrun_invoker), or remove it." (join " and " $inert) (include "scion-hub.diagValue" $transportValues.mode)) }}
{{- end }}
{{- else }}
{{- if not $platformAuthSa }}
{{- fail (printf "auth.transport.mode is %s, which requires auth.transport.platformAuthSa: the hub's transport minter refuses to start without the service account it mints tokens as (initHubServer, cmd/server_foreground.go)." $transportMode) }}
{{- end }}
{{- if and (eq $transportMode "iap") (not $oidcAudience) }}
{{- fail "auth.transport.mode is iap, which requires auth.transport.oidcAudience - the IAP OAuth client ID, not the auth.proxy.iap.audience resource path. The hub's transport minter refuses to start without it (initHubServer, cmd/server_foreground.go)." }}
{{- end }}
{{- end }}
{{- if $transportMode }}
{{- $transportOut := dict "mode" $transportMode }}
{{- if $oidcAudience }}{{- $transportOut = set $transportOut "oidc_audience" $oidcAudience }}{{- end }}
{{- if $platformAuthSa }}{{- $transportOut = set $transportOut "platform_auth_sa" $platformAuthSa }}{{- end }}
{{- $authOut = set $authOut "transport" $transportOut }}
{{- end }}
{{- /*
server.hub.conduit from conduit.*, conduit.internalTls,
hub.terminationGracePeriodSeconds and hub.preStopSleepSeconds: the relay mode,
peer authentication, inline peer secret (redacted in settingsChecksum), internal
TLS listener and whole-process shutdown_grace budget (rendered from
hub.terminationGracePeriodSeconds minus hub.preStopSleepSeconds minus a 10s
margin, clamped to 1s, unless explicitly set in config.extra or hub.extraEnv).
*/}}
{{- $conduitCfg := include "scion-hub.conduitConfig" . | fromYaml }}
{{- $relayTls := include "scion-hub.relayTls" . | fromYaml }}
{{- $conduitOut := dict }}
{{- if eq (toString $conduitCfg.relayMode) "external" }}
{{- $extraListen := trim (toString (dig "server" "hub" "conduit" "internal_listen" "" (.Values.config.extra | default (dict)))) }}
{{- if and (not $relayTls) (not $extraListen) }}
{{- fail "conduit.relayMode is external, which requires server.hub.conduit.internal_listen so relay pods can call the hub internal API. Enable conduit.internalTls with conduit.internalTls.existingSecret." }}
{{- end }}
{{- $conduitOut = set $conduitOut "relay_mode" "external" }}
{{- end }}
{{- if ne (toString $conduitCfg.peerAuth) "auto" }}
{{- $conduitOut = set $conduitOut "peer_auth" $conduitCfg.peerAuth }}
{{- end }}
{{- if $conduitCfg.peerSecret }}
{{- $conduitOut = set $conduitOut "peer_secret" $conduitCfg.peerSecret }}
{{- end }}
{{- if $relayTls }}
{{- $conduitOut = set $conduitOut "internal_listen" (printf "0.0.0.0:%d" (int $relayTls.port)) }}
{{- $conduitOut = set $conduitOut "internal_tls_cert_file" (printf "%s/tls.crt" $relayTls.certDir) }}
{{- $conduitOut = set $conduitOut "internal_tls_key_file" (printf "%s/tls.key" $relayTls.certDir) }}
{{- $conduitOut = set $conduitOut "internal_tls_ca_file" (printf "%s/ca.crt" $relayTls.caDir) }}
{{- $conduitOut = set $conduitOut "internal_tls_server_name" $relayTls.serverName }}
{{- end }}
{{- $extraConduit := dict }}
{{- $extraRoot := .Values.config.extra | default (dict) }}
{{- if kindIs "map" $extraRoot }}
{{- $extraServer := index $extraRoot "server" }}
{{- if kindIs "map" $extraServer }}
{{- $extraHub := index $extraServer "hub" }}
{{- if kindIs "map" $extraHub }}
{{- $c := index $extraHub "conduit" }}
{{- if kindIs "map" $c }}
{{- $extraConduit = $c }}
{{- end }}
{{- end }}
{{- end }}
{{- end }}
{{- $hasExtraShutdownGrace := hasKey $extraConduit "shutdown_grace" }}
{{- $hasEnvShutdownGrace := false }}
{{- range $entry := .Values.hub.extraEnv }}
{{- if and (eq (upper (toString (dig "name" "" $entry))) "SCION_SERVER_HUB_CONDUIT_SHUTDOWNGRACE") (or (dig "value" "" $entry) (dig "valueFrom" "" $entry)) }}
{{- $hasEnvShutdownGrace = true }}
{{- end }}
{{- end }}
{{- if not (or $hasExtraShutdownGrace $hasEnvShutdownGrace) }}
{{- $hubGraceSecs := int (default 45 .Values.hub.terminationGracePeriodSeconds) }}
{{- $hubPreStopSecs := int (include "scion-hub.hubPreStopSleepSeconds" .) }}
{{- $conduitOut = set $conduitOut "shutdown_grace" (include "scion-hub.shutdownGrace" (sub $hubGraceSecs $hubPreStopSecs)) }}
{{- end }}
{{- if gt (len $conduitOut) 0 }}
{{- $hub = set $hub "conduit" $conduitOut }}
{{- end }}
{{- $server := dict
    "mode" "hosted"
    "hub" $hub
    "database" $database
    "storage" $storage
    "auth" $authOut
    "broker" (dict "host" "127.0.0.1" "port" (int (include "scion-hub.brokerPort" .)) "auto_provide" true) }}
{{- with .Values.hub.trustedProxies }}
{{- $trusted := list }}
{{- range $cidr := . }}
{{- $cs := trim (toString $cidr) }}
{{- include "scion-hub.assertNoCredential" (dict "value" $cs "source" "hub.trustedProxies") }}
{{- if or (eq $cs "0.0.0.0/0") (eq $cs "::/0") }}
{{- fail (printf "hub.trustedProxies may not contain catch-all range %q." $cs) }}
{{- end }}
{{- $trusted = append $trusted $cs }}
{{- end }}
{{- $server = set $server "trusted_proxies" $trusted }}
{{- end }}
{{- if $oauthWeb }}
{{- $server = set $server "oauth" (dict "web" $oauthWeb) }}
{{- end }}

{{- /*
server.oidc_login: external OIDC web login (Hub as Relying Party: Microsoft
Entra ID, Okta, Keycloak, etc.), rendered in snake_case (V1OIDCLoginConfig,
pkg/config/settings_v1.go). Read only under auth.mode: oauth and only when
auth.oidcLogin.enabled is true; inert values under auth.mode: proxy or
enabled: false are refused rather than silently discarded. clientSecret,
displayName, and scopes are optional and omitted when empty.
*/}}
{{- $oidcValues := $auth.oidcLogin | default (dict) }}
{{- $oidcEnabled := false }}
{{- if and (hasKey $oidcValues "enabled") (not (kindIs "invalid" (index $oidcValues "enabled"))) }}
{{- if not (kindIs "bool" (index $oidcValues "enabled")) }}
{{- fail (printf "auth.oidcLogin.enabled is %s; it must be a boolean (true or false)." (include "scion-hub.diagValue" (index $oidcValues "enabled"))) }}
{{- end }}
{{- $oidcEnabled = index $oidcValues "enabled" }}
{{- end }}
{{- $oidcScopesRaw := list }}
{{- if and (hasKey $oidcValues "scopes") (not (kindIs "invalid" (index $oidcValues "scopes"))) }}
{{- if not (kindIs "slice" (index $oidcValues "scopes")) }}
{{- fail (printf "auth.oidcLogin.scopes is %s; it must be a list of non-empty strings." (include "scion-hub.diagValue" (index $oidcValues "scopes"))) }}
{{- end }}
{{- $oidcScopesRaw = index $oidcValues "scopes" }}
{{- end }}
{{- $oidcDisplayNameRaw := toString ($oidcValues.displayName | default "") }}
{{- $oidcIssuerUrlRaw := toString ($oidcValues.issuerUrl | default "") }}
{{- $oidcClientIdRaw := toString ($oidcValues.clientId | default "") }}
{{- $oidcClientSecret := toString ($oidcValues.clientSecret | default "") }}
{{- $inertOidc := list }}
{{- if $oidcEnabled }}{{- $inertOidc = append $inertOidc "auth.oidcLogin.enabled" }}{{- end }}
{{- if $oidcDisplayNameRaw }}{{- $inertOidc = append $inertOidc "auth.oidcLogin.displayName" }}{{- end }}
{{- if $oidcIssuerUrlRaw }}{{- $inertOidc = append $inertOidc "auth.oidcLogin.issuerUrl" }}{{- end }}
{{- if $oidcClientIdRaw }}{{- $inertOidc = append $inertOidc "auth.oidcLogin.clientId" }}{{- end }}
{{- if $oidcClientSecret }}{{- $inertOidc = append $inertOidc "auth.oidcLogin.clientSecret" }}{{- end }}
{{- if $oidcScopesRaw }}{{- $inertOidc = append $inertOidc "auth.oidcLogin.scopes" }}{{- end }}
{{- if ne (toString $auth.mode) "oauth" }}
{{- if $inertOidc }}
{{- fail (printf "%s set while auth.mode is %s. The chart renders server.oidc_login only under auth.mode: oauth, so these values would be silently discarded. Set auth.mode: oauth, or remove them." (join ", " $inertOidc) (include "scion-hub.diagValue" $auth.mode)) }}
{{- end }}
{{- else if not $oidcEnabled }}
{{- if $inertOidc }}
{{- fail (printf "%s set while auth.oidcLogin.enabled is false. The chart renders server.oidc_login only when auth.oidcLogin.enabled is true, so these values would reach nothing. Set auth.oidcLogin.enabled: true, or remove them." (join ", " $inertOidc)) }}
{{- end }}
{{- else }}
{{- $extraServerForOidc := dict }}
{{- if kindIs "map" $extraRoot }}
{{- $es := index $extraRoot "server" }}
{{- if kindIs "map" $es }}
{{- $extraServerForOidc = $es }}
{{- end }}
{{- end }}
{{- if hasKey $extraServerForOidc "oidc_login" }}
{{- fail "auth.oidcLogin.enabled is true and config.extra also sets server.oidc_login. Configure external OIDC login in one place: use auth.oidcLogin alone, or leave auth.oidcLogin.enabled false and configure server.oidc_login through config.extra." }}
{{- end }}
{{- $oidcDisplayName := trim $oidcDisplayNameRaw }}
{{- $oidcIssuerUrl := trim $oidcIssuerUrlRaw }}
{{- $oidcClientId := trim $oidcClientIdRaw }}
{{- if not $oidcIssuerUrl }}
{{- fail "auth.oidcLogin.enabled is true, which requires auth.oidcLogin.issuerUrl (for example https://login.microsoftonline.com/<tenant-id>/v2.0 or https://idp.example.com)." }}
{{- end }}
{{- include "scion-hub.assertNoCredential" (dict "value" $oidcIssuerUrl "source" "auth.oidcLogin.issuerUrl") }}
{{- if regexMatch "\\s" $oidcIssuerUrl }}
{{- fail (printf "auth.oidcLogin.issuerUrl is %s, which contains whitespace." (include "scion-hub.diagValue" $oidcIssuerUrl)) }}
{{- end }}
{{- if contains "?" $oidcIssuerUrl }}
{{- fail (printf "auth.oidcLogin.issuerUrl is %s: issuerUrl must not contain query parameters (matching validateOIDCLoginConfig, pkg/hub/oauth.go)." (include "scion-hub.diagValue" $oidcIssuerUrl)) }}
{{- end }}
{{- if contains "#" $oidcIssuerUrl }}
{{- fail (printf "auth.oidcLogin.issuerUrl is %s: issuerUrl must not contain a fragment (matching validateOIDCLoginConfig, pkg/hub/oauth.go)." (include "scion-hub.diagValue" $oidcIssuerUrl)) }}
{{- end }}
{{- if not (or (regexMatch "^https://[^/?#@\\s]+(/[^?#\\s]*)?$" $oidcIssuerUrl) (regexMatch "^http://(localhost|127\\.0\\.0\\.1)(:[0-9]+)?(/[^?#\\s]*)?$" $oidcIssuerUrl)) }}
{{- fail (printf "auth.oidcLogin.issuerUrl is %s: issuerUrl must use https:// (or http://localhost / http://127.0.0.1 for local dev), matching validateOIDCLoginConfig (pkg/hub/oauth.go)." (include "scion-hub.diagValue" $oidcIssuerUrl)) }}
{{- end }}
{{- if not $oidcClientId }}
{{- fail "auth.oidcLogin.enabled is true, which requires auth.oidcLogin.clientId." }}
{{- end }}
{{- $oidcLoginOut := dict "enabled" true "issuer_url" $oidcIssuerUrl "client_id" $oidcClientId }}
{{- if $oidcDisplayName }}
{{- include "scion-hub.assertNoCredential" (dict "value" $oidcDisplayName "source" "auth.oidcLogin.displayName") }}
{{- $oidcLoginOut = set $oidcLoginOut "display_name" $oidcDisplayName }}
{{- end }}
{{- if $oidcClientSecret }}
{{- $oidcLoginOut = set $oidcLoginOut "client_secret" $oidcClientSecret }}
{{- end }}
{{- if $oidcScopesRaw }}
{{- $oidcScopes := list }}
{{- range $sc := $oidcScopesRaw }}
{{- $scStr := trim (toString $sc) }}
{{- if not $scStr }}
{{- fail "auth.oidcLogin.scopes entries must be non-empty strings." }}
{{- end }}
{{- include "scion-hub.assertNoCredential" (dict "value" $scStr "source" "auth.oidcLogin.scopes") }}
{{- $oidcScopes = append $oidcScopes $scStr }}
{{- end }}
{{- $oidcLoginOut = set $oidcLoginOut "scopes" $oidcScopes }}
{{- end }}
{{- $server = set $server "oidc_login" $oidcLoginOut }}
{{- end }}

{{- /*
server.secrets: the secret backend. Snake_case, as V1SecretsConfig binds it
(pkg/config/settings_v1.go). local is the hub's own default (NewBackend treats
"" and local alike), so it renders nothing.

gcpsm WITHOUT A PROJECT IS REFUSED BECAUSE THE HUB DOES NOT REFUSE IT.
NewGCPBackend returns "gcpsm backend requires a GCP project ID", and the caller
in cmd/server_foreground.go logs that as a warning and carries on with a nil
backend - the hub starts, passes /readyz, and every secret operation fails.

The gcpsm fields under backend local reach nothing, so they are refused rather
than discarded. gcp_credentials is not rendered: on GKE the hub uses
Application Default Credentials from Workload Identity, and an inline key does
not belong in a value. IAM for Secret Manager is not this chart's.
*/}}
{{- $secretsValues := .Values.secrets | default (dict) }}
{{- $secretsBackend := toString ($secretsValues.backend | default "local") }}
{{- $gcpsmValues := $secretsValues.gcpsm | default (dict) }}
{{- $gcpProjectId := trim (toString ($gcpsmValues.projectId | default "")) }}
{{- $gcpLocations := $gcpsmValues.replicationLocations | default (list) }}
{{- if eq $secretsBackend "gcpsm" }}
{{- if not $gcpProjectId }}
{{- fail "secrets.backend is gcpsm, which requires secrets.gcpsm.projectId. The hub does not refuse to start without it: NewGCPBackend fails with \"gcpsm backend requires a GCP project ID\", the server logs that as a warning (cmd/server_foreground.go) and runs with no secret backend, so every secret read and write fails at request time." }}
{{- end }}
{{- $secretsOut := dict "backend" "gcpsm" "gcp_project_id" $gcpProjectId }}
{{- if $gcpLocations }}
{{- $secretsOut = set $secretsOut "gcp_replication_locations" (toStrings $gcpLocations) }}
{{- end }}
{{- $server = set $server "secrets" $secretsOut }}
{{- else }}
{{- $inertSecrets := list }}
{{- if $gcpProjectId }}{{- $inertSecrets = append $inertSecrets "secrets.gcpsm.projectId" }}{{- end }}
{{- if $gcpLocations }}{{- $inertSecrets = append $inertSecrets "secrets.gcpsm.replicationLocations" }}{{- end }}
{{- if $inertSecrets }}
{{- fail (printf "%s set while secrets.backend is %s. The chart renders server.secrets only for backend gcpsm, so the value would reach nothing. Set secrets.backend: gcpsm, or remove it." (join " and " $inertSecrets) $secretsBackend) }}
{{- end }}
{{- end }}

{{- /*
LOAD-BEARING. schema_version is not boilerplate and it is not redundant with
anything. Do not drop it, and do not let it be dropped by an override path that
happens not to be covered.

It is what stops the hub's lazy settings migration from ever firing.
UpdateSetting auto-migrates when the file's format cannot be detected
(pkg/config/settings.go, via DetectSettingsFormat), and the format detector keys on this field;
with it present the hub delegates to the v1 handler and never migrates. The
migration itself replaces the file with os.Rename
(MigrateSettingsFile, pkg/config/settings_v1.go), which returns EBUSY against a bind-mounted
path - and this file is delivered as a subPath bind mount.

The hub deliberately does NOT guard this path in hosted mode. That decision was
taken on the basis that the chart controls the input, which means this line is
the guard. Every other write to settings.yaml under the mount is soft; this is
the only one that turns into a hard failure.

hack/verify.sh enforces it under the name migration-rename-hazard, across every
values permutation rather than only the default one.
*/}}
{{- /*
server.project_storage (the one storage block: workspace, shared dirs and homes;
homes stay local), from scion-hub.nfsWorkspace - the same define the
Deployment's volume and mount come from, so the two cannot disagree about the
mount path. Absent when workspaceStorage.nfs is disabled, which leaves every
other render byte-identical. Snake_case and field names as the Cloud Run
module's settings template writes them.
*/}}
{{- $nfsWs := include "scion-hub.nfsWorkspace" . | fromYaml }}
{{- if $nfsWs }}
{{- $ps := dict
    "backend" "nfs"
    "nfs" (dict
      "mount_root" $nfsWs.mountRoot
      "uid" (int $nfsWs.uid)
      "gid" (int $nfsWs.gid)
      "subpath_root" $nfsWs.subpathRoot
      "shares" (list (ternary (dict "id" $nfsWs.shareId "server" $nfsWs.server "export" $nfsWs.export "pv_name" $nfsWs.pvName) (dict "id" $nfsWs.shareId "server" $nfsWs.server "export" $nfsWs.export) (ne (toString $nfsWs.pvName) "")))) }}
{{- if eq (toString ($nfsWs.homes | default "local")) "nfs" }}
{{- $ps = set $ps "homes" "nfs" }}
{{- $ho := dict }}
{{- if $nfsWs.homesLeaf }}{{- $ho = set $ho "leaf" $nfsWs.homesLeaf }}{{- end }}
{{- if gt (int ($nfsWs.homesStopGraceSeconds | default 0)) 0 }}{{- $ho = set $ho "stop_grace_seconds" (int $nfsWs.homesStopGraceSeconds) }}{{- end }}
{{- if gt (int ($nfsWs.homesTerminationWaitSeconds | default 0)) 0 }}{{- $ho = set $ho "termination_wait_seconds" (int $nfsWs.homesTerminationWaitSeconds) }}{{- end }}
{{- if gt (int ($nfsWs.homesSkeletonMaxBytes | default 0)) 0 }}{{- $ho = set $ho "skeleton_max_bytes" (int $nfsWs.homesSkeletonMaxBytes) }}{{- end }}
{{- if $ho }}{{- $ps = set $ps "homes_options" $ho }}{{- end }}
{{- end }}
{{- $server = set $server "project_storage" $ps }}
{{- end }}
{{- $doc := dict "schema_version" "1" "server" $server }}
{{- if .Values.agents.imageRegistry }}
{{- $doc = set $doc "image_registry" .Values.agents.imageRegistry }}
{{- end }}
{{- /*
server.broker.instances[0].runtime_target.gke, from runtime.gke. Absent from
the values (which only --skip-schema-validation with a replaced runtime map can
produce) means true, the value this key had while it was hardcoded. A
non-boolean is refused here as well as in the schema: a string "false" would
render as a string the hub reads as no value at all.
*/}}
{{- $gke := true }}
{{- if hasKey .Values.runtime "gke" }}
{{- if not (kindIs "bool" .Values.runtime.gke) }}
{{- fail (printf "runtime.gke is %s; it must be a boolean (true or false)." (include "scion-hub.diagValue" .Values.runtime.gke)) }}
{{- end }}
{{- $gke = .Values.runtime.gke }}
{{- end }}
{{- $sharedDirStorageClass := "" }}
{{- if hasKey .Values.runtime "sharedDirStorageClass" }}
{{- if not (kindIs "string" .Values.runtime.sharedDirStorageClass) }}
{{- fail (printf "runtime.sharedDirStorageClass is %s; it must be a string." (include "scion-hub.diagValue" .Values.runtime.sharedDirStorageClass)) }}
{{- end }}
{{- $sharedDirStorageClass = .Values.runtime.sharedDirStorageClass }}
{{- if ne $sharedDirStorageClass "" }}
{{- include "scion-hub.assertNoCredential" (dict "value" $sharedDirStorageClass "source" "runtime.sharedDirStorageClass") }}
{{- if or (gt (len $sharedDirStorageClass) 253) (not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$" $sharedDirStorageClass)) }}
{{- fail (printf "runtime.sharedDirStorageClass %q is not a valid Kubernetes StorageClass name (expected lowercase RFC 1123 subdomain)." $sharedDirStorageClass) }}
{{- end }}
{{- end }}
{{- end }}
{{- $agentGcpServiceAccount := "" }}
{{- if hasKey .Values.runtime "gcpServiceAccount" }}
{{- if not (kindIs "string" .Values.runtime.gcpServiceAccount) }}
{{- fail (printf "runtime.gcpServiceAccount is %s; it must be a string." (include "scion-hub.diagValue" .Values.runtime.gcpServiceAccount)) }}
{{- end }}
{{- $agentGcpServiceAccount = .Values.runtime.gcpServiceAccount }}
{{- if ne $agentGcpServiceAccount "" }}
{{- include "scion-hub.assertNoCredential" (dict "value" $agentGcpServiceAccount "source" "runtime.gcpServiceAccount") }}
{{- if or (regexMatch "^[0-9]+-compute@developer\\.gserviceaccount\\.com$" (lower $agentGcpServiceAccount)) (hasSuffix "@appspot.gserviceaccount.com" (lower $agentGcpServiceAccount)) }}
{{- fail (printf "runtime.gcpServiceAccount %q is a project default service account; a user-managed custom IAM service account (<name>@<project>.iam.gserviceaccount.com) is required." $agentGcpServiceAccount) }}
{{- end }}
{{- if or (not (regexMatch "^[a-z][a-z0-9-]{4,28}[a-z0-9]@[a-z][a-z0-9-]{4,28}[a-z0-9]\\.iam\\.gserviceaccount\\.com$" $agentGcpServiceAccount)) (regexMatch "^service-[0-9]+@|@gcp-sa-" $agentGcpServiceAccount) }}
{{- fail (printf "runtime.gcpServiceAccount %q must be a user-managed custom IAM service account (<name>@<project>.iam.gserviceaccount.com)." $agentGcpServiceAccount) }}
{{- end }}
{{- $hubGsa := trim (toString (.Values.serviceAccount.gcpServiceAccount | default "")) }}
{{- if and (ne $hubGsa "") (eq (lower $agentGcpServiceAccount) (lower $hubGsa)) }}
{{- fail (printf "runtime.gcpServiceAccount %q must not match serviceAccount.gcpServiceAccount (the Hub pod's own Google Service Account)." $agentGcpServiceAccount) }}
{{- end }}
{{- end }}
{{- end }}
{{- $k8sTarget := dict
    "type" "kubernetes"
    "namespace" (include "scion-hub.agentNamespace" .)
    "gke" $gke }}
{{- if $sharedDirStorageClass }}
{{- $k8sTarget = set $k8sTarget "shared_dir_storage_class" $sharedDirStorageClass }}
{{- end }}
{{- if $agentGcpServiceAccount }}
{{- $k8sTarget = set $k8sTarget "gcp_service_account" $agentGcpServiceAccount }}
{{- end }}
{{- $brokerOut := index $server "broker" }}
{{- $_ := set $brokerOut "instances" (list (dict "key" "kubernetes" "name" "Kubernetes" "runtime_target" $k8sTarget)) }}
{{- /*
Default project_defaults.default_scratchpad to false when the Kubernetes runtime
has neither shared project storage (NFS / shared volume) nor a configured
shared_dir_storage_class, unless config.extra sets project_defaults.default_scratchpad
explicitly. Without RWX/NFS backing, a default scratchpad causes every agent launch
in a fresh project to fail trying to claim a PVC with no StorageClass.
*/}}
{{- $hasExtraDefaultScratchpad := false }}
{{- $extraSharedDirStorage := false }}
{{- if kindIs "map" $extraRoot }}
{{- $extraPD := index $extraRoot "project_defaults" }}
{{- if and (kindIs "map" $extraPD) (or (hasKey $extraPD "default_scratchpad") (eq (len $extraPD) 0)) }}
{{- $hasExtraDefaultScratchpad = true }}
{{- end }}
{{- $extraRuntimes := index $extraRoot "runtimes" }}
{{- if kindIs "map" $extraRuntimes }}
{{- $extraK8s := index $extraRuntimes "kubernetes" }}
{{- if kindIs "map" $extraK8s }}
{{- $extraK8sSC := index $extraK8s "shared_dir_storage_class" }}
{{- if and (kindIs "string" $extraK8sSC) (ne (trim $extraK8sSC) "") }}
{{- $extraSharedDirStorage = true }}
{{- end }}
{{- end }}
{{- end }}
{{- $extraProfiles := index $extraRoot "profiles" }}
{{- if kindIs "map" $extraProfiles }}
{{- $extraDefaultProfile := index $extraProfiles "default" }}
{{- if kindIs "map" $extraDefaultProfile }}
{{- $extraProfSC := index $extraDefaultProfile "shared_dir_storage_class" }}
{{- if and (kindIs "string" $extraProfSC) (ne (trim $extraProfSC) "") }}
{{- $extraSharedDirStorage = true }}
{{- end }}
{{- end }}
{{- end }}
{{- $extraServer := index $extraRoot "server" }}
{{- if kindIs "map" $extraServer }}
{{- $extraPS := index $extraServer "project_storage" }}
{{- if kindIs "map" $extraPS }}
{{- $extraPSBackend := lower (trim (toString (dig "backend" "" $extraPS))) }}
{{- if has $extraPSBackend (list "nfs" "cloudrun-volume" "gke-shared-volume") }}
{{- $extraSharedDirStorage = true }}
{{- end }}
{{- end }}
{{- $extraSDS := index $extraServer "shared_dir_storage" }}
{{- if and (kindIs "map" $extraSDS) (eq (lower (trim (toString (dig "backend" "" $extraSDS)))) "nfs") }}
{{- $extraSharedDirStorage = true }}
{{- end }}
{{- $extraWS := index $extraServer "workspace_storage" }}
{{- if and (kindIs "map" $extraWS) (eq (lower (trim (toString (dig "backend" "" $extraWS)))) "nfs") }}
{{- $extraSharedDirStorage = true }}
{{- end }}
{{- $extraBroker := index $extraServer "broker" }}
{{- if kindIs "map" $extraBroker }}
{{- $extraInstances := index $extraBroker "instances" }}
{{- if kindIs "slice" $extraInstances }}
{{- range $extraInst := $extraInstances }}
{{- if kindIs "map" $extraInst }}
{{- $extraInstSC := dig "runtime_target" "shared_dir_storage_class" "" $extraInst }}
{{- if and (kindIs "string" $extraInstSC) (ne (trim $extraInstSC) "") }}
{{- $extraSharedDirStorage = true }}
{{- end }}
{{- end }}
{{- end }}
{{- end }}
{{- end }}
{{- end }}
{{- end }}
{{- if and (not $nfsWs) (eq $sharedDirStorageClass "") (not $extraSharedDirStorage) (not $hasExtraDefaultScratchpad) }}
{{- $doc = set $doc "project_defaults" (dict "default_scratchpad" false) }}
{{- end }}

{{- /* config.extra, deep-merged over the tree, so an unmodelled setting never
forces a chart fork. Merged before the assertions run, not after. */}}
{{- $preMerge := deepCopy $doc }}
{{- if .Values.config.extra }}
{{- $doc = mergeOverwrite $doc (deepCopy .Values.config.extra) }}
{{- end }}

{{- $rendered := toYaml $doc }}
{{- include "scion-hub.assertSettings" (dict "root" . "rendered" $rendered "hubId" $hubId) }}
{{- include "scion-hub.assertNoExtraCollision" (dict "preMerge" $preMerge "extra" .Values.config.extra) }}
{{- include "scion-hub.assertRelayListenerTls" (dict "doc" $doc) }}
{{- /* config.extra is an arbitrary subtree the operator controls, so it can put
a credential at a path no redaction list names - a DSN at server.database.url
was measured doing exactly that, landing in the Secret AND moving the
checksum/settings digest. The projection cannot enumerate its way out of an
open-ended surface; this turns the injection into a render failure instead. */}}
{{- include "scion-hub.assertNoCredentialTree" (dict "value" .Values.config.extra "source" "config.extra") }}
{{- /*
AN IMAGE REGISTRY IS REQUIRED, because the hub refuses to start without one.
This chart always runs the hub with an in-process runtime broker: it renders
--enable-runtime-broker, which sets cfg.RuntimeBroker.Enabled, and $setByChart
refuses an --enable-runtime-broker=false in hub.args. With the broker enabled,
runServerForeground calls requireImageRegistryForBroker
(cmd/server_foreground.go) before starting it, and that returns "image_registry
is not configured, but the runtime broker requires it" unless one of these is
non-empty:

  1. SCION_IMAGE_REGISTRY in the environment (the node env layer, read
     directly, never folded into the settings)
  2. image_registry resolved from settings.yaml for the active profile
     (profiles.<active>.image_registry, else the top-level image_registry)

Those are the cases accepted here, read off the merged document and
hub.extraEnv: agents.imageRegistry and config.extra both reach (2), and an
SCION_IMAGE_REGISTRY extraEnv entry with a non-empty value or a valueFrom
reaches (1). A valueFrom is accepted unread because the chart cannot see what
it resolves to. SCION_MAINTENANCE_IMAGE_REGISTRY applies to maintenance image
builds only (ptone/scion#3916) and is not a source; a render that sets only it
is refused with a message naming the replacement.

This is only correct because scion-hub.assertExtraEnv refuses the env entry
that would change (2) behind the file's back: the koanf env layer in
LoadVersionedSettings applies SCION_* variables over settings.yaml, so
SCION_ACTIVE_PROFILE would change which profile (2) reads. The chart refuses
it in hub.extraEnv outright rather than modelling the env layer's precedence
here. The hub's DB-backed settings do not count: a hosted hub checks before
they are read.

Not the CLI pre-check the reserved-flag comments mention under --profile.
That one, config.RequireImageRegistry in cmd/root.go, was removed with local
mode and never ran on hub start; this one is in the server itself and always
does.

Not evaluated under config.existingSecret, where this define is not reached:
the settings file is the operator's, and the hub's own check still applies.
Runs after the document assertions so that a more specific refusal about the
same render is reported first.
*/}}
{{- $registryFromSettings := toString (dig "image_registry" "" $doc) }}
{{- $instancesDoc := dig "server" "broker" "instances" (list) $doc }}
{{- if and (not $registryFromSettings) (kindIs "slice" $instancesDoc) (gt (len $instancesDoc) 0) }}
{{- $firstInst := index $instancesDoc 0 }}
{{- if kindIs "map" $firstInst }}
{{- $instRegistry := toString (dig "agent_defaults" "image_registry" "" $firstInst) }}
{{- if $instRegistry }}{{- $registryFromSettings = $instRegistry }}{{- end }}
{{- end }}
{{- end }}
{{- $registryFromEnv := false }}
{{- $maintenanceRegistryOnly := false }}
{{- range $entry := .Values.hub.extraEnv }}
{{- if or (dig "value" "" $entry) (dig "valueFrom" "" $entry) }}
{{- if eq (toString (dig "name" "" $entry)) "SCION_IMAGE_REGISTRY" }}
{{- $registryFromEnv = true }}
{{- else if eq (toString (dig "name" "" $entry)) "SCION_MAINTENANCE_IMAGE_REGISTRY" }}
{{- $maintenanceRegistryOnly = true }}
{{- end }}
{{- end }}
{{- end }}
{{- if not (or $registryFromSettings $registryFromEnv) }}
{{- /* An extraEnv refusal is the more specific diagnosis when one applies - an
empty SCION_IMAGE_REGISTRY, or SCION_ACTIVE_PROFILE moving off the profile read
here - and this Secret renders before the Deployment that runs the guard. */}}
{{- include "scion-hub.assertExtraEnv" . }}
{{- if $maintenanceRegistryOnly }}
{{- fail "hub.extraEnv sets only SCION_MAINTENANCE_IMAGE_REGISTRY, which now applies only to maintenance image builds and no longer supplies the agent image registry. Set agents.imageRegistry, image_registry through config.extra, or SCION_IMAGE_REGISTRY through hub.extraEnv (keep SCION_MAINTENANCE_IMAGE_REGISTRY only if maintenance builds need a different registry)." }}
{{- end }}
{{- fail "agents.imageRegistry is required: this chart always runs the hub with an in-process runtime broker (--enable-runtime-broker), and with the broker enabled the hub refuses to start without an image registry (requireImageRegistryForBroker, cmd/server_foreground.go: \"image_registry is not configured, but the runtime broker requires it\"). Set agents.imageRegistry to the registry prefix agent images are pulled from, for example us-docker.pkg.dev/<project>/<repo>. The hub also accepts image_registry for the active profile through config.extra, or SCION_IMAGE_REGISTRY through hub.extraEnv." }}
{{- end }}
{{- $rendered }}
{{- end }}

{{/*
Every leaf path in a settings document, one per line, dotted.

Recursive: it calls itself through include. Leaves only - an intermediate map is
not emitted, because "server" and "server.hub" exist in every document and
reporting those as collisions would flag every use of config.extra.

Dots in a key name would produce an ambiguous path. No key in the settings
surface has one, and if one ever does the failure is a false positive naming the
right key, not a miss.
*/}}
{{- define "scion-hub.leafPaths" -}}
{{- $prefix := .prefix }}
{{- range $k, $v := .obj }}
{{- $path := ternary $k (printf "%s.%s" $prefix $k) (eq $prefix "") }}
{{- if and (kindIs "map" $v) (gt (len $v) 0) }}
{{- include "scion-hub.leafPaths" (dict "obj" $v "prefix" $path) }}
{{- else }}
{{ $path }}
{{- end }}
{{- end }}
{{- end }}

{{/*
config.extra may add settings. It may not silently overwrite ones the chart
itself wrote.

This is the settings-file analogue of the reserved-flag list, and it is the same
argument one channel over: a value the chart computes and an operator's override
of it are indistinguishable in the rendered output, so the manifest keeps
reporting the operator's intent and every assertion downstream of the merge
still passes. The difference from the flag list is that this one needs no
enumeration - both documents are in hand at merge time, so the rule is derived
rather than listed, and it cannot be incomplete the way a list can.

WHAT THIS DOES NOT CATCH, and it is deliberate rather than an oversight. It sees
only keys the chart WRITES. It cannot see an ALIAS - a settings key that is a
second name for a value the chart already sets through a different channel.
server.hub.public_url is exactly that: the chart controls the base URL through
hub.baseUrl -> SCION_SERVER_BASE_URL and never writes public_url, so this check
is silent on it and the explicit refusal in assertSettings is what catches it.
The two rules cover disjoint halves and neither can see the other's. Phase 5a
owns enumerating the aliases; do not delete either rule believing the other
covers it.

Runs AFTER assertSettings so that a collision on a key with its own assertion -
the hub ID, the driver, server.mode, schema_version - still reports that
assertion's specific message. A generic "you overwrote a key" would be a
regression in every one of those cases.
*/}}
{{- define "scion-hub.assertNoExtraCollision" -}}
{{- if .extra }}
{{- $chartKeys := splitList "\n" (trim (include "scion-hub.leafPaths" (dict "obj" .preMerge "prefix" ""))) }}
{{- $collisions := list }}
{{- range $path := splitList "\n" (trim (include "scion-hub.leafPaths" (dict "obj" .extra "prefix" ""))) }}
{{- $p := trim $path }}
{{- if $p }}
{{- range $chartPath := $chartKeys }}
{{- $c := trim $chartPath }}
{{- if or (eq $p $c) (hasPrefix (printf "%s." $c) $p) (hasPrefix (printf "%s." $p) $c) }}
{{- $collisions = append $collisions $p }}
{{- end }}
{{- end }}
{{- end }}
{{- end }}
{{- if $collisions }}
{{- fail (printf "config.extra overwrites %s, which the chart itself sets. config.extra is for settings the chart does not model; overriding one it does write is invisible afterwards, because the rendered file reports your value and every check downstream of the merge passes on it. If the chart's value is wrong for you, change the value that produces it - or say why it cannot, because that is a gap in the chart's own interface rather than a job for the escape hatch." (join ", " (uniq $collisions))) }}
{{- end }}
{{- end }}
{{- end }}

{{/*
================================================================================
PHASE 2 - CLOUD SQL. Appended at end of file by agreement with gd-p1-dev and
gd-p3-dev: three phases edit this file, and appending is the only edit that
cannot collide with an insertion point somebody else is also moving.
================================================================================
*/}}

{{/*
Percent-encode one userinfo component of a URL.

The IAM database role is a Google service account with the domain trimmed, so
it CONTAINS AN @: "scion-hub@my-project.iam". Go's net/url splits the authority
at the LAST @, so the raw two-@ form does in fact parse correctly - I measured
it against the hub's real parser rather than assuming it. It is still encoded
here, for two reasons that outlive that measurement:

  - The last-@ rule is net/url's, not RFC 3986's. Any intermediary that splits
    at the FIRST @ - a log scrubber, a URL rewriter, a different language's
    parser - reads the host as "my-project.iam@127.0.0.1:5432" and is wrong in
    a way that produces a connection error nobody can explain from the DSN as
    written.
  - The password arm has no such luck. A password containing @ or : is
    misparsed outright, and that is an operator's arbitrary string, not a
    Google-shaped identifier.

% MUST BE FIRST or it re-encodes the escapes emitted after it. The set is the
RFC 3986 userinfo-illegal characters that can plausibly occur here; a character
outside it passes through unchanged, which is correct - over-encoding a legal
character is as wrong as under-encoding an illegal one.

Verified by round-trip through pgx's own parser, not by inspection: see
hack/verify.sh dsn-roundtrip and tests/.
*/}}
{{- define "scion-hub.pctEncodeUserinfo" -}}
{{- $s := toString . -}}
{{- $s = replace "%" "%25" $s -}}
{{- $s = replace "@" "%40" $s -}}
{{- $s = replace ":" "%3A" $s -}}
{{- $s = replace "/" "%2F" $s -}}
{{- $s = replace "?" "%3F" $s -}}
{{- $s = replace "#" "%23" $s -}}
{{- $s = replace "[" "%5B" $s -}}
{{- $s = replace "]" "%5D" $s -}}
{{- $s = replace " " "%20" $s -}}
{{- $s -}}
{{- end }}

{{/*
The Postgres role, unencoded.

Under auth: iam the role is the Google service account with the trailing
".gserviceaccount.com" removed - Cloud SQL registers IAM principals under that
truncated form, and the untruncated one is simply not a role that exists. The
chart derives it from serviceAccount.gcpServiceAccount rather than asking for it
twice, because two fields that must agree are two fields that can disagree.

database.user still overrides, for the case the derivation does not cover: a
user-managed role name, or a service account whose Cloud SQL role was created
under a different spelling.
*/}}
{{- define "scion-hub.databaseUser" -}}
{{- if .Values.database.user -}}
{{- .Values.database.user -}}
{{- else if eq .Values.database.auth "iam" -}}
{{- $gsa := .Values.serviceAccount.gcpServiceAccount -}}
{{- if not $gsa -}}
{{- fail "database.auth is iam but neither database.user nor serviceAccount.gcpServiceAccount is set. IAM database authentication logs in AS the pod's Google service account, so with no service account there is no role to log in as. Either set serviceAccount.gcpServiceAccount and let the chart derive the role from it, or set database.user to the role name explicitly." -}}
{{- end -}}
{{- trimSuffix ".gserviceaccount.com" $gsa -}}
{{- else -}}
{{- fail "database.user is required when database.auth is password. Under password authentication the chart has nothing to derive a role name from - unlike iam, where the role is the service account." -}}
{{- end -}}
{{- end }}

{{/*
server.database.url, the position secret-settings.yaml reserves.

Shape: postgres://USER[:PASSWORD]@127.0.0.1:PORT/NAME?sslmode=disable

127.0.0.1 is not a placeholder. The proxy runs in this pod and every container
in a pod shares one network namespace, so the loopback address IS the tunnel
entrance. The port is cloudsql.port, read here and by the proxy's --port from
the same key, so the DSN and the listener cannot drift apart.

sslmode=disable is correct and is not a downgrade. The encrypted, mutually
authenticated leg is proxy-to-Cloud-SQL; the hub-to-proxy leg never leaves the
pod's network namespace. Asking for TLS on it fails, because the proxy's local
listener does not serve TLS - so an operator who "hardens" this to require
breaks the connection without adding a metre of protected path.

UNDER auth: iam THERE IS NO PASSWORD IN THIS STRING AT ALL - not an empty one,
no colon. The proxy mints an OAuth token per connection with --auto-iam-authn.
Under auth: password the credential is here, and this string only ever exists
inside the settings Secret.
*/}}
{{/*
Validates database.existingSecret and database.existingSecretKey for
non-Cloud-SQL external or in-cluster PostgreSQL (cloudsql.enabled: false).
Returns a YAML map {name, key} when database.existingSecret is set, else empty.
Called unconditionally from templates/deployment.yaml as well as settings.
*/}}
{{- define "scion-hub.databaseExternalSecret" -}}
{{- $db := .Values.database | default (dict) }}
{{- $secret := toString ($db.existingSecret | default "") }}
{{- $key := toString ($db.existingSecretKey | default "") }}
{{- $k8sNameRe := "^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$" }}
{{- if and $key (not $secret) }}
{{- fail "database.existingSecretKey is set but database.existingSecret is not. Set database.existingSecret too, or remove database.existingSecretKey." }}
{{- end }}
{{- if $secret }}
{{- if or (gt (len $secret) 253) (not (regexMatch $k8sNameRe $secret)) }}
{{- fail (printf "database.existingSecret is %s; it must be a Kubernetes Secret name (RFC 1123 subdomain: lower-case letters, digits, '-' and '.', max 253 chars)." (include "scion-hub.diagValue" $secret)) }}
{{- end }}
{{- if and $key (or (gt (len $key) 253) (eq $key ".") (eq $key "..") (not (regexMatch "^[-._a-zA-Z0-9]+$" $key))) }}
{{- fail (printf "database.existingSecretKey is %s; it must be a Secret data key such as SCION_SERVER_DATABASE_URL (max 253 chars, not '.' or '..')." (include "scion-hub.diagValue" $key)) }}
{{- end }}
{{- if .Values.cloudsql.enabled }}
{{- fail "database.existingSecret and cloudsql.enabled are mutually exclusive. Set cloudsql.enabled: false to use an external/in-cluster PostgreSQL DSN from database.existingSecret, or remove database.existingSecret to connect through the Cloud SQL Auth Proxy." }}
{{- end }}
{{- if and (not .Values.config.existingSecret) (ne (toString ($db.driver | default "")) "postgres") }}
{{- fail (printf "database.existingSecret is set while database.driver is %s. External database DSN injection applies only to PostgreSQL; set database.driver: postgres (with cloudsql.enabled: false) or remove database.existingSecret." (include "scion-hub.diagValue" $db.driver)) }}
{{- end }}
{{- $colliding := list }}
{{- if trim (toString (.Values.cloudsql.instanceConnectionName | default "")) }}{{- $colliding = append $colliding "cloudsql.instanceConnectionName" }}{{- end }}
{{- if trim (toString ($db.auth | default "")) }}{{- $colliding = append $colliding "database.auth" }}{{- end }}
{{- if trim (toString ($db.name | default "")) }}{{- $colliding = append $colliding "database.name" }}{{- end }}
{{- if trim (toString ($db.user | default "")) }}{{- $colliding = append $colliding "database.user" }}{{- end }}
{{- if toString ($db.password | default "") }}{{- $colliding = append $colliding "database.password" }}{{- end }}
{{- if $colliding }}
{{- fail (printf "database.existingSecret is set together with Cloud SQL DSN fields (%s). Under database.existingSecret the full PostgreSQL DSN comes from that Kubernetes Secret via SCION_SERVER_DATABASE_URL, so those fields would be silently discarded. Remove them, or unset database.existingSecret and enable cloudsql.enabled: true." (join ", " $colliding)) }}
{{- end }}
{{- toYaml (dict "name" $secret "key" (default "SCION_SERVER_DATABASE_URL" $key)) }}
{{- end }}
{{- end }}

{{- define "scion-hub.databaseUrl" -}}
{{- /*
THE HOST IN THIS URL IS A CONSTANT, so the thing that makes it true has to be
checked before it is written. 127.0.0.1 is correct only because the Auth Proxy
is in this pod listening on it; with cloudsql.enabled false and no
database.existingSecret the chart would emit a DSN pointing at a loopback port
nothing binds, the hub would come up, and the first database call would fail
with connection refused - a runtime mystery manufactured at template time.

The schema refuses this too. It is checked in both places on purpose and this
layer is not redundant: the schema can only say WHICH key is wrong, and this
layer is also the one an operator reaches with --skip-schema-validation.
*/ -}}
{{- if not .Values.cloudsql.enabled -}}
{{- fail "database.driver is postgres and cloudsql.enabled is false, which requires database.existingSecret (a Kubernetes Secret holding the full PostgreSQL DSN, injected as SCION_SERVER_DATABASE_URL). Either set database.existingSecret for external/in-cluster PostgreSQL, set cloudsql.enabled: true with cloudsql.instanceConnectionName for Cloud SQL, or set database.driver: sqlite." -}}
{{- end -}}
{{- $user := include "scion-hub.databaseUser" . | include "scion-hub.pctEncodeUserinfo" -}}
{{- $cred := $user -}}
{{- if eq .Values.database.auth "password" -}}
{{- if not .Values.database.password -}}
{{- fail "database.password is required when database.auth is password." -}}
{{- end -}}
{{- $cred = printf "%s:%s" $user (include "scion-hub.pctEncodeUserinfo" .Values.database.password) -}}
{{- end -}}
{{- printf "postgres://%s@127.0.0.1:%d/%s?sslmode=disable" $cred (int .Values.cloudsql.port) .Values.database.name -}}
{{- end }}

{{/*
The Cloud SQL Auth Proxy container.

ONE DEFINITION, TWO PLACEMENTS. As a native sidecar it is an initContainers
entry carrying restartPolicy: Always; on clusters below 1.29 it is an ordinary
container appended after the hub. Rendering it from one define means the two
placements cannot drift into being two different proxies - the failure this
would otherwise invite is a fix applied to the native path and not the fallback,
which nobody runs until the day they run it on an old cluster.

restartPolicy is added by the CALLER, not here, because it is the single field
that distinguishes the two placements and putting it inside a conditional here
would hide the distinction inside the thing being distinguished.
*/}}
{{- define "scion-hub.cloudsqlProxyContainer" -}}
{{- $cs := .Values.cloudsql -}}
{{- $args := list "--structured-logs" -}}
{{- /*
--port and the DSN's port come from the same value. They are the two ends of one
loopback connection and a chart that let them disagree would produce a hub
dialling a port nothing listens on, with both halves individually plausible.
*/ -}}
{{- $args = append $args (printf "--port=%d" (int $cs.port)) -}}
{{- $args = append $args "--health-check" -}}
{{- /*
0.0.0.0 and not 127.0.0.1. The probes are issued by the kubelet from OUTSIDE the
pod's network namespace, so a health server bound to loopback is unreachable by
the very thing it exists to answer - and the symptom is a readiness probe that
fails while the proxy is perfectly healthy.
*/ -}}
{{- $args = append $args "--http-address=0.0.0.0" -}}
{{- $args = append $args (printf "--http-port=%d" (int $cs.healthCheckPort)) -}}
{{- if eq .Values.database.auth "iam" -}}
{{- $args = append $args "--auto-iam-authn" -}}
{{- end -}}
{{- if $cs.privateIp -}}
{{- $args = append $args "--private-ip" -}}
{{- end -}}
{{- $args = append $args $cs.instanceConnectionName -}}
{{- /*
Phase 0's guard, reused rather than reimplemented. Every argument is checked for
an embedded credential before it is rendered. Under auth: password the password
must reach the process through the settings Secret and NOTHING else; argv is
world-readable to anything that can read /proc in this pod, and it is echoed by
kubectl describe, by the API server's audit log and by every controller that
logs a pod spec.
*/ -}}
{{- range $a := $args -}}
{{- include "scion-hub.assertNoCredential" (dict "value" $a "source" "cloud-sql-proxy argument") -}}
{{- end -}}
- name: cloud-sql-proxy
  image: {{ include "scion-hub.cloudsqlProxyImage" . | quote }}
  imagePullPolicy: {{ $cs.image.pullPolicy }}
  args:
    {{- range $a := $args }}
    - {{ $a | quote }}
    {{- end }}
  {{- /*
  /startup and /readiness are the PROXY's endpoints. They are not the hub's, and
  the hub's /readyz is not the proxy's. Pointing either process's probe at the
  other's path produces a probe that answers about the wrong process.

  The startup probe is what makes the native sidecar worth having: the kubelet
  holds the hub container until this one reports started, so the hub's
  AutoMigrate does not race the tunnel.
  */}}
  startupProbe:
    httpGet:
      path: /startup
      port: {{ int $cs.healthCheckPort }}
    periodSeconds: 1
    failureThreshold: 60
    timeoutSeconds: 5
  readinessProbe:
    httpGet:
      path: /readiness
      port: {{ int $cs.healthCheckPort }}
    periodSeconds: 10
    failureThreshold: 3
    timeoutSeconds: 5
  securityContext:
    {{- /*
    Restated at container level for the same reason the hub container restates
    it: a container-level securityContext shadows the pod-level one field by
    field, so a change that only reaches the pod block cannot quietly return
    this container to root.

    The proxy image declares USER 65532. With hub.securityContext.runAsUser
    left null (the default), no pod- or container-level runAsUser is emitted,
    so the proxy runs as its image's own uid (65532) with runAsNonRoot: true
    and runAsGroup from hub.securityContext.runAsGroup (1000 by default). When
    an operator explicitly sets hub.securityContext.runAsUser (for example to
    match a custom NFS export owner, or via Terraform's hub-gke module), that
    runAsUser is emitted at pod and container level and overrides the proxy's
    USER 65532 as well (there is no way to opt a single container back out of a
    pod-level runAsUser - it can be overridden, not unset).

    Either UID is EXPECTED to be harmless for the proxy: it writes nothing,
    opens no uid-owned files, and needs only a socket and the metadata server.
    That runtime behaviour is NOT VERIFIED on a live Cloud SQL instance - see
    VALIDATION.md section 7.4.

    readOnlyRootFilesystem is safe here and is NOT safe on the hub container -
    the hub writes its state directory - which is why it appears on this
    container only. It is unverified for the same reason and in the same place.
    */}}
    {{- include "scion-hub.nonRootSecurityContext" . | nindent 4 }}
    allowPrivilegeEscalation: false
    readOnlyRootFilesystem: true
    capabilities:
      drop:
        - ALL
  {{- with $cs.resources }}
  resources:
    {{- toYaml . | nindent 4 }}
  {{- end }}
{{- end }}

{{/*
The proxy image, pinned by digest.

DIGEST ONLY, and there is deliberately no tag value to set. image.repository /
image.digest for the hub refuse a tag and a digest together, on the grounds that
two sources for one identity can disagree; the same reasoning applies here, and
the proxy has no reason to ever run unpinned. A tag can be repointed underneath
a running cluster by whoever owns the registry. A digest cannot.
*/}}
{{- define "scion-hub.cloudsqlProxyImage" -}}
{{- $img := .Values.cloudsql.image -}}
{{- $repo := required "cloudsql.image.repository is required when cloudsql.enabled." $img.repository -}}
{{- $digest := required "cloudsql.image.digest is required: the Cloud SQL Auth Proxy is pinned by digest, not by tag. Resolve one with: curl -sSI -H 'Accept: application/vnd.oci.image.index.v1+json' https://gcr.io/v2/cloud-sql-connectors/cloud-sql-proxy/manifests/<version> and read the docker-content-digest header." $img.digest -}}
{{- printf "%s@%s" $repo $digest -}}
{{- end }}

{{/*
The hub's in-process runtime broker port. ONE SOURCE, TWO READERS.

This number is written into server.broker.port in the settings document and is
also an entry in the port-collision guard below, and those two are not
independent facts: the guard's entire job is to refuse an operator port that
collides with what the settings file actually configures. It was a bare 9800 in
both places, including inside a human-readable message. Two fields that must
agree are two fields that can disagree, and this pair would disagree SILENTLY -
the settings file would move, the guard would keep refusing the old port, and
the new collision it exists to catch would render clean.

Nothing in the values surface sets this today and this helper deliberately does
not add one: the broker is in-process and its port is not an operator's to
choose. It is a helper so that the two readers cannot drift, not to make the
number configurable. hack/verify.sh measures the linkage from outside, deriving
the port from the rendered settings document rather than naming it.
*/}}
{{- define "scion-hub.brokerPort" -}}
9800
{{- end }}

{{/*
Port collisions inside the pod's single network namespace.

EVERY CONTAINER IN A POD SHARES ONE NETWORK NAMESPACE. Two processes in
different containers binding the same port is not isolated by the container
boundary - it is an ordinary bind conflict, and the loser fails at startup with
"address already in use" while the manifest looks entirely reasonable, because
each port is declared in a different container's block and nothing in the
Kubernetes API cross-checks them.

Four ports live in this namespace once the proxy is added, and only two of them
are visible in the Deployment: the hub's web port and the proxy's two. The
fourth, the hub's in-process runtime broker on 9800, is set in settings.yaml and
does not appear in the pod spec at all - so an operator who moves the proxy's
health port onto it gets a conflict with a process they cannot see declared
anywhere nearby. That is the case this guard is really for.
*/}}
{{- define "scion-hub.assertCloudsqlPorts" -}}
{{- if .Values.cloudsql.enabled }}
{{- $seen := dict }}
{{- $ports := list
    (dict "n" (int .Values.hub.webPort)              "name" "hub.webPort")
    (dict "n" (int .Values.cloudsql.port)            "name" "cloudsql.port (the proxy's Postgres listener)")
    (dict "n" (int .Values.cloudsql.healthCheckPort) "name" "cloudsql.healthCheckPort (the proxy's health server)")
    (dict "n" (int (include "scion-hub.brokerPort" .)) "name" (printf "the hub's in-process runtime broker, fixed at %s in settings.yaml" (include "scion-hub.brokerPort" .))) }}
{{- range $p := $ports }}
{{- $k := printf "p%d" $p.n }}
{{- if hasKey $seen $k }}
{{- fail (printf "port %d is claimed by both %s and %s. Every container in a pod shares one network namespace, so these are the same port and the second process to bind it fails at startup with 'address already in use'. Container boundaries do not separate ports; only the namespace does, and there is one." $p.n (get $seen $k) $p.name) }}
{{- end }}
{{- $seen = set $seen $k $p.name }}
{{- end }}
{{- end }}
{{- end }}

{{/*
The native sidecar's version requirement, asserted where it applies.

THIS REPLACES A kubeVersion FLOOR IN Chart.yaml, AND THE REASON IT IS HERE
INSTEAD OF THERE IS THAT THE REQUIREMENT IS CONDITIONAL ON A VALUE. Chart.yaml's
kubeVersion is evaluated before any value is read, so ">=1.29.0-0" rejected
every cluster below 1.29 - including the ones cloudsql.nativeSidecar: false
exists to serve, and which values.yaml and NOTES.txt both tell the operator to
use. gd-p2-rev measured that contradiction. The requirement is real, but it is
the requirement of one branch of one template, so it is asserted from that
branch.

WHY Major/Minor AND NOT semverCompare. .Capabilities.KubeVersion.Version is
whatever the API server reports, and real ones are not plain semver: GKE reports
v1.29.4-gke.1043002, and Minor is frequently "28+" on managed distributions.
semverCompare on those strings either errors or silently mis-orders them, and
the usual workaround - stripping non-digits before comparing - turns
1.28.5-gke.1200 into 1.28.51200, which compares as NEWER than 1.29. Comparing
the two integers directly has none of those failure modes.

WHY THIS DOES NOT REFUSE A VERSION IT CANNOT PARSE, AND WHY THAT IS NOT THE
SAME AS PASSING. If Minor does not yield a number, the only honest statement is
that this render does not know the cluster's version - and "unknown" is not
"below 1.29". Refusing there would block a conformant 1.33 cluster whose only
sin is an unusual version string, and the remedy the message names (set
nativeSidecar false) would then push it into the crash-loop window NOTES.txt
warns about, which is worse than where it started.

🔴 SO THE THIRD OUTCOME IS LOUD. There are three results here, not two: refused,
checked-and-fine, and NOT CHECKED. The third one emits a notice into the
rendered manifest and into NOTES.txt naming the version string it could not
read. A guard that silently declines to guard is indistinguishable from a guard
that ran and approved, and the whole reason this replaced a kubeVersion floor is
that an unasserted claim looked like a checked one for weeks. Per the lead's
standing rule: pass, fail and did-not-measure are three outcomes and the third
one says so.

WHY THE DECISION TAKES ITS INPUTS AS ARGUMENTS. .Capabilities cannot be forged
from the command line - helm parses --kube-version as semver and always hands
the template a numeric Major and Minor - so the not-checked branch is
UNREACHABLE FROM helm template AND WOULD HAVE SHIPPED UNTESTED. Taking the two
strings as parameters makes the branch reachable from a probe template, which is
how hack/verify.sh gets at it. The caller in deployment.yaml is what binds them
to the real cluster; this define does the deciding and nothing else.
*/}}
{{- define "scion-hub.nativeSidecarGuard" -}}
{{- $major := regexReplaceAll "[^0-9]" .major "" }}
{{- $minor := regexReplaceAll "[^0-9]" .minor "" }}
{{- if and (ne $major "") (ne $minor "") }}
{{- if and (eq (int $major) 1) (lt (int $minor) 29) }}
{{- fail (printf "cloudsql.nativeSidecar is true and this cluster reports Kubernetes %s, which is below 1.29. Native sidecars (an initContainers entry with restartPolicy: Always) are only honoured from 1.29. Below that the API server ACCEPTS the field and ignores it, so the proxy becomes an ordinary init container that never exits and the pod hangs in Init forever with no error anywhere - which is why this is refused at render time rather than left to be diagnosed in a cluster. Set cloudsql.nativeSidecar=false to run the proxy as a plain sidecar instead; read the warning NOTES.txt prints on that path first, because the hub crash-loops until the tunnel is up." .version) }}
{{- end }}
{{- else }}
{{- printf "# scion-hub: NATIVE SIDECAR VERSION CHECK NOT RUN. cloudsql.nativeSidecar is true, which needs Kubernetes 1.29 or later, and this cluster reports a version this chart could not read a major/minor out of (version=%q major=%q minor=%q). The check was SKIPPED, not passed - nothing here has established that this cluster honours restartPolicy on an init container. If it does not, the pod hangs in Init forever with no error: set cloudsql.nativeSidecar=false. Verify with: kubectl version" .version .major .minor }}
{{- end }}
{{- end }}

{{- /*
Helper to record a single redacted leaf's value into $state.rendered for the
value-substring backstop in scion-hub.settingsChecksum.

Strings are recorded directly; multiline strings also record each trimmed
non-empty line so the substring backstop still catches an unredacted multiline
secret even after YAML block-scalar indentation changes line prefixes. Numeric
scalars (decoded by fromYaml as float64, which toString formats in scientific
notation for values >= 1e6) are recorded using `trim (toYaml $v)` so they match
the exact decimal form `toYaml $doc` emits into $projection.
*/}}
{{- define "scion-hub.recordRedactedValue" -}}
{{- $v := .value -}}
{{- $state := .state -}}
{{- $valStr := ternary $v (trim (toYaml $v)) (kindIs "string" $v) -}}
{{- if ne $valStr "" -}}
{{- $_ := set $state "rendered" (append (get $state "rendered") $valStr) -}}
{{- if contains "\n" $valStr -}}
{{- range $ln := splitList "\n" $valStr -}}
{{- $t := trim $ln -}}
{{- if ne $t "" -}}
{{- $_ := set $state "rendered" (append (get $state "rendered") $t) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end }}

{{- /*
Helper to replace every non-empty, non-bool scalar inside a slice (recursing
into nested slices/maps) with $redacted when the enclosing map key names secret
material. When .allLeaves is true (used for fail-closed subtrees such as
non-allowlisted notification_channels[*].params values or telemetry.cloud.headers),
every non-empty non-bool leaf inside nested maps/slices is redacted regardless
of key name. Writes the replacement slice back into .out.value so the caller
can store it on the parent map (Sprig's `set` mutates maps, not slices).
*/}}
{{- define "scion-hub.redactSecretSlice" -}}
{{- $items := .items -}}
{{- $state := .state -}}
{{- $redacted := .redacted -}}
{{- $path := .path -}}
{{- $out := .out -}}
{{- $allLeaves := .allLeaves | default false -}}
{{- $newItems := list -}}
{{- range $i, $item := $items -}}
{{- $itemPath := append $path (printf "i:%d" $i) -}}
{{- if kindIs "map" $item -}}
{{- if $allLeaves -}}
{{- include "scion-hub.redactAllLeavesInMap" (dict "node" $item "state" $state "redacted" $redacted "path" $itemPath) -}}
{{- else -}}
{{- include "scion-hub.redactSecretsInTree" (dict "node" $item "state" $state "redacted" $redacted "path" $itemPath) -}}
{{- end -}}
{{- $newItems = append $newItems $item -}}
{{- else if kindIs "slice" $item -}}
{{- $subOut := dict -}}
{{- include "scion-hub.redactSecretSlice" (dict "items" $item "state" $state "redacted" $redacted "path" $itemPath "out" $subOut "allLeaves" $allLeaves) -}}
{{- $newItems = append $newItems (get $subOut "value") -}}
{{- else if and (not (kindIs "invalid" $item)) (not (kindIs "bool" $item)) -}}
{{- $valStr := ternary $item (trim (toYaml $item)) (kindIs "string" $item) -}}
{{- if ne $valStr "" -}}
{{- include "scion-hub.recordRedactedValue" (dict "value" $item "state" $state) -}}
{{- $newItems = append $newItems $redacted -}}
{{- $_ := set $state "marks" (add1 (int (get $state "marks"))) -}}
{{- else -}}
{{- $newItems = append $newItems $item -}}
{{- end -}}
{{- else -}}
{{- $newItems = append $newItems $item -}}
{{- end -}}
{{- end -}}
{{- $_ := set $out "value" $newItems -}}
{{- end }}

{{- /*
Helper to redact every non-empty, non-bool leaf inside a fail-closed map
subtree (such as telemetry.cloud.headers or a non-allowlisted
notification_channels[*].params map value), recording the map's typed path in
$state.seen so the general recursive pass skips the already-redacted subtree.
*/}}
{{- define "scion-hub.redactAllLeavesInMap" -}}
{{- $node := .node -}}
{{- $state := .state -}}
{{- $redacted := .redacted -}}
{{- $path := .path -}}
{{- $seen := get $state "seen" -}}
{{- if kindIs "map" $node -}}
{{- $_ := set $seen (toJson $path) true -}}
{{- range $k, $v := $node -}}
{{- $childPath := append $path (printf "k:%s" (toString $k)) -}}
{{- if kindIs "map" $v -}}
{{- include "scion-hub.redactAllLeavesInMap" (dict "node" $v "state" $state "redacted" $redacted "path" $childPath) -}}
{{- else if kindIs "slice" $v -}}
{{- $sliceOut := dict -}}
{{- include "scion-hub.redactSecretSlice" (dict "items" $v "state" $state "redacted" $redacted "path" $childPath "out" $sliceOut "allLeaves" true) -}}
{{- $_ := set $node $k (get $sliceOut "value") -}}
{{- $_ := set $seen (toJson $childPath) true -}}
{{- else if and (not (kindIs "invalid" $v)) (not (kindIs "bool" $v)) -}}
{{- $valStr := ternary $v (trim (toYaml $v)) (kindIs "string" $v) -}}
{{- if ne $valStr "" -}}
{{- include "scion-hub.recordRedactedValue" (dict "value" $v "state" $state) -}}
{{- $_ := set $node $k $redacted -}}
{{- $_ := set $seen (toJson $childPath) true -}}
{{- $_ := set $state "marks" (add1 (int (get $state "marks"))) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end }}

{{- /*
Helper to redact a known explicit-path credential field (such as
server.oauth.*.*.client_secret, server.oidc_login.client_secret, or
server.hub.conduit.peer_secret). Dispatches malformed map/slice containers to
redactAllLeavesInMap / redactSecretSlice (allLeaves: true) so individual scalar
leaves are recorded for the value-substring backstop rather than YAML-serialized
container lines, and replaces non-empty non-null scalar values directly. Empty
or null scalar placeholders are left unredacted (matching redactSecretsInTree)
so transitioning a credential from empty/null to a configured secret still
rotates checksum/settings and rolls pods.
*/}}
{{- define "scion-hub.redactExplicitField" -}}
{{- $parent := .parent -}}
{{- $key := .key -}}
{{- $path := .path -}}
{{- $state := .state -}}
{{- $redacted := .redacted -}}
{{- $seen := get $state "seen" -}}
{{- if and (kindIs "map" $parent) (hasKey $parent $key) -}}
{{- $rawVal := get $parent $key -}}
{{- if kindIs "map" $rawVal -}}
{{- include "scion-hub.redactAllLeavesInMap" (dict "node" $rawVal "state" $state "redacted" $redacted "path" $path) -}}
{{- else if kindIs "slice" $rawVal -}}
{{- $sliceOut := dict -}}
{{- include "scion-hub.redactSecretSlice" (dict "items" $rawVal "state" $state "redacted" $redacted "path" $path "out" $sliceOut "allLeaves" true) -}}
{{- $_ := set $parent $key (get $sliceOut "value") -}}
{{- $_ := set $seen (toJson $path) true -}}
{{- else if not (kindIs "invalid" $rawVal) -}}
{{- $valStr := ternary $rawVal (trim (toYaml $rawVal)) (kindIs "string" $rawVal) -}}
{{- if ne $valStr "" -}}
{{- include "scion-hub.recordRedactedValue" (dict "value" $rawVal "state" $state) -}}
{{- $_ := set $parent $key $redacted -}}
{{- $_ := set $seen (toJson $path) true -}}
{{- $_ := set $state "marks" (add1 (int (get $state "marks"))) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end }}

{{- /*
Recursive credential-leaf redactor for scion-hub.settingsChecksum.

Walks any parsed settings subtree in place and replaces every scalar leaf (and
any non-empty scalar items inside a secret-named slice) whose key names secret
material with the caller's redaction marker, recording the pre-redaction values
and incrementing the redaction counter in $state so the dual-proof checks
(marker-count balance + value-substring backstop) apply uniformly to every
redacted leaf - whether chart-rendered or supplied via config.extra.

Matching uses the same segment-normalised trailing-word rule as
scion-hub.assertNoCredentialName (plus explicit credential key spellings such as
private_key, api_key, gcp_credentials, webhook_url, authorization, and
auth_header): a trailing credential noun says what the leaf IS (client_secret,
webhook_secret, peer_secret, password, dev_token, broker_token, private_key,
api_key, gcp_credentials), while a non-trailing noun or plural scalar says what
the leaf is ABOUT (client_id, max_tokens, token_max_expiry_days, token_audience,
secret_names, private_key_path, dev_token_file, credentials_file,
use_host_credentials) and stays visible to checksum/settings so non-secret
config changes still roll pods. Plural secret-noun keys (secrets, passwords,
passphrases, tokens, private_keys, api_keys, signing_keys, etc.) redact only
when their value is a slice of scalars (not maps, booleans, or integer counts).

Booleans (such as use_host_credentials) are never redacted because they are
configuration toggles, not secret material. Strings and numeric scalars (which
Helm's `--set` produces for all-digit secrets like `123456789012`) ARE redacted
when matched by a secret key name. Empty string leaves are skipped so an
explicitly blank placeholder does not inflate the redaction count or collide
with the substring backstop.

Paths already handled by an explicit-path pass above are tracked in $seen by
the JSON-encoded list of typed segments (["k:server","k:oauth",...] / "i:0"),
which is injective over arbitrary map keys (including keys containing dots or
brackets) so two distinct leaves can never collide in $seen.
*/}}
{{- define "scion-hub.redactSecretsInTree" -}}
{{- $node := .node -}}
{{- $state := .state -}}
{{- $redacted := .redacted -}}
{{- $path := .path | default (list) -}}
{{- $seen := get $state "seen" -}}
{{- if kindIs "map" $node -}}
{{- range $k, $v := $node -}}
{{- $kStr := toString $k -}}
{{- $childPath := append $path (printf "k:%s" $kStr) -}}
{{- $pathKey := toJson $childPath -}}
{{- $camel := regexReplaceAll "([A-Z]+)([A-Z][a-z])" (regexReplaceAll "([a-z0-9])([A-Z])" $kStr "${1}-${2}") "${1}-${2}" -}}
{{- $seg := lower (regexReplaceAll "[^A-Za-z0-9]+" $camel "-") | trimAll "-" -}}
{{- $isSecretKey := or (regexMatch "(^|-)(secret|password|passwd|passphrase|token|credential|credentials|apikey|pat|authorization)$" $seg) (regexMatch "(^|-)(private|api|signing|ssh|access|secret|encryption|master|hmac)-key$" $seg) (regexMatch "(^|-)(auth-header|webhook-url)$" $seg) -}}
{{- $isSecretListKey := or $isSecretKey (regexMatch "(^|-)(secrets|passwords|passphrases|tokens|apikeys|pats)$" $seg) (regexMatch "(^|-)(private|api|signing|ssh|access|secret|encryption|master|hmac)-keys$" $seg) -}}
{{- if kindIs "map" $v -}}
{{- if not (hasKey $seen $pathKey) -}}
{{- include "scion-hub.redactSecretsInTree" (dict "node" $v "state" $state "redacted" $redacted "path" $childPath) -}}
{{- end -}}
{{- else if kindIs "slice" $v -}}
{{- if and (not (hasKey $seen $pathKey)) $isSecretListKey -}}
{{- $sliceOut := dict -}}
{{- include "scion-hub.redactSecretSlice" (dict "items" $v "state" $state "redacted" $redacted "path" $childPath "out" $sliceOut) -}}
{{- $_ := set $node $k (get $sliceOut "value") -}}
{{- else if not (hasKey $seen $pathKey) -}}
{{- include "scion-hub.redactSecretsInTree" (dict "node" $v "state" $state "redacted" $redacted "path" $childPath) -}}
{{- end -}}
{{- else if and (not (kindIs "invalid" $v)) (not (kindIs "bool" $v)) -}}
{{- if and (not (hasKey $seen $pathKey)) $isSecretKey -}}
{{- $valStr := ternary $v (trim (toYaml $v)) (kindIs "string" $v) -}}
{{- if ne $valStr "" -}}
{{- include "scion-hub.recordRedactedValue" (dict "value" $v "state" $state) -}}
{{- $_ := set $node $k $redacted -}}
{{- $_ := set $state "marks" (add1 (int (get $state "marks"))) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- else if kindIs "slice" $node -}}
{{- range $i, $item := $node -}}
{{- if or (kindIs "map" $item) (kindIs "slice" $item) -}}
{{- include "scion-hub.redactSecretsInTree" (dict "node" $item "state" $state "redacted" $redacted "path" (append $path (printf "i:%d" $i))) -}}
{{- end -}}
{{- end -}}
{{- end -}}
{{- end }}

{{- /*
scion-hub.settingsChecksum - ADOPTED FROM PHASE 3, NOT WRITTEN HERE.

Provenance, because a reader who does not know this will "simplify" it. Author
gd-p3-dev, branch scion/gke-chart-p3, handed over 2026-08-17 with a mutation
matrix in which every row was run. The oauth branch below is theirs and is
inert in this phase; the server.database.url branch is the one this phase
reaches, and it was written before any input existed that could reach it. It
arrived here as UNTESTED CODE and is labelled as such in their handover. The
differential in hack/verify.sh is what turned it into a tested one - if you
change this helper, that gate is where you find out.

Keep the define body byte-identical to the phase 3 copy where you can: both
branches carry it and the integration merge resolves by taking either side only
for as long as that stays true. The known deltas are the floor constant and the
paragraph that justifies it, both marked PHASE 2 DELTA below.
*/}}
{{- define "scion-hub.settingsChecksum" -}}
{{- $root := . }}
{{- $tpl := "/secret-settings.yaml" }}
{{- if and (kindIs "map" .) (hasKey . "_settingsTemplate") }}
{{- $root = .root }}
{{- $tpl = ._settingsTemplate }}
{{- end }}
{{- $obj := fromYaml (include (print $root.Template.BasePath $tpl) $root) }}
{{- if hasKey $obj "Error" }}
{{- fail (printf "scion-hub.settingsChecksum could not parse the rendered settings Secret as YAML: %s. This annotation is a digest of a redacted projection of that document, so a parse failure would digest an error string instead - a value that never changes, which is worse than no annotation because it looks like coverage." (get $obj "Error")) }}
{{- end }}
{{- $doc := fromYaml (dig "stringData" "settings.yaml" "" $obj) }}
{{- if not (hasKey $doc "server") }}
{{- fail "scion-hub.settingsChecksum parsed the settings Secret but the document has no top-level server key. Every settings document the chart renders has one, so this means the projection is operating on an empty or unexpected document - and a digest of an empty document is a constant, which would silently stop rolling pods on every future settings change. Failing instead." }}
{{- end }}
{{- $redacted := "[redacted-from-checksum]" }}
{{- $seen := dict }}
{{- $state := dict "marks" 0 "rendered" (list) "seen" $seen }}
{{- /* Redact known OAuth client types (web, cli, device), OIDC login,
conduit peer_secret, notification channel params (fail-closed per
pkg/config/notification_params.go), telemetry.cloud.headers (all non-empty
entries, matching pkg/hub/admin_settings_mask.go), and recursively any
secret/password/token/private_key leaves (including under config.extra).
Explicit paths run first and record their JSON-encoded typed path in $seen so
the recursive walk neither double-counts them nor suffers dot/bracket path
collisions. */}}
{{- $serverDoc := get $doc "server" }}
{{- if kindIs "map" $serverDoc }}
{{- $oauthDoc := get $serverDoc "oauth" }}
{{- if kindIs "map" $oauthDoc }}
{{- range $clientType, $providers := $oauthDoc }}
{{- if kindIs "map" $providers }}
{{- range $provider, $entry := $providers }}
{{- include "scion-hub.redactExplicitField" (dict "parent" $entry "key" "client_secret" "path" (list "k:server" "k:oauth" (printf "k:%s" (toString $clientType)) (printf "k:%s" (toString $provider)) "k:client_secret") "state" $state "redacted" $redacted) }}
{{- end }}
{{- end }}
{{- end }}
{{- end }}
{{- $oidcLogin := get $serverDoc "oidc_login" }}
{{- include "scion-hub.redactExplicitField" (dict "parent" $oidcLogin "key" "client_secret" "path" (list "k:server" "k:oidc_login" "k:client_secret") "state" $state "redacted" $redacted) }}
{{- $hubDoc := get $serverDoc "hub" }}
{{- if kindIs "map" $hubDoc }}
{{- $conduitDoc := get $hubDoc "conduit" }}
{{- include "scion-hub.redactExplicitField" (dict "parent" $conduitDoc "key" "peer_secret" "path" (list "k:server" "k:hub" "k:conduit" "k:peer_secret") "state" $state "redacted" $redacted) }}
{{- end }}
{{- /* Notification channel params: fail-closed allowlist mirroring
pkg/config/notification_params.go (nonSensitiveNotificationParams). Any param
key not explicitly allowlisted for the channel type (including url, headers,
webhook_url, tokens, passwords, and unknown channel types) is redacted. */}}
{{- $notifAllowed := dict
    "webhook" (list "method")
    "slack" (list "channel" "mention_on_urgent")
    "discord" (list "mention_on_urgent" "username" "avatar_url")
    "teams" (list "app_id" "tenant_id" "conversation_id" "service_url")
    "email" (list "host" "port" "from" "to" "username") }}
{{- $notifChannels := get $serverDoc "notification_channels" }}
{{- if kindIs "slice" $notifChannels }}
{{- range $ci, $ch := $notifChannels }}
{{- if kindIs "map" $ch }}
{{- $chType := get $ch "type" | default "" | toString }}
{{- $allowedKeys := get $notifAllowed $chType | default (list) }}
{{- $params := get $ch "params" }}
{{- if kindIs "map" $params }}
{{- range $pk, $pv := $params }}
{{- $pkStr := toString $pk }}
{{- if not (has $pkStr $allowedKeys) }}
{{- $paramPath := list "k:server" "k:notification_channels" (printf "i:%d" $ci) "k:params" (printf "k:%s" $pkStr) }}
{{- if kindIs "map" $pv }}
{{- include "scion-hub.redactAllLeavesInMap" (dict "node" $pv "state" $state "redacted" $redacted "path" $paramPath) }}
{{- else if kindIs "slice" $pv }}
{{- $sliceOut := dict }}
{{- include "scion-hub.redactSecretSlice" (dict "items" $pv "state" $state "redacted" $redacted "path" $paramPath "out" $sliceOut "allLeaves" true) }}
{{- $_ := set $params $pk (get $sliceOut "value") }}
{{- $_ := set $seen (toJson $paramPath) true }}
{{- else if and (not (kindIs "invalid" $pv)) (not (kindIs "bool" $pv)) }}
{{- $pvStr := ternary $pv (trim (toYaml $pv)) (kindIs "string" $pv) }}
{{- if ne $pvStr "" }}
{{- include "scion-hub.recordRedactedValue" (dict "value" $pv "state" $state) }}
{{- $_ := set $params $pk $redacted }}
{{- $_ := set $seen (toJson $paramPath) true }}
{{- $_ := set $state "marks" (add1 (int (get $state "marks"))) }}
{{- end }}
{{- end }}
{{- end }}
{{- end }}
{{- end }}
{{- end }}
{{- end }}
{{- end }}
{{- end }}
{{- /* Telemetry cloud OTLP export headers: every non-empty header value is
redacted (matching pkg/hub/admin_settings_mask.go maskedTelemetry), because
OTLP SaaS vendors use header names such as X-Honeycomb-Team that do not end
in token/secret/api-key. */}}
{{- $telemetryDoc := get $doc "telemetry" }}
{{- if kindIs "map" $telemetryDoc }}
{{- $telemetryCloud := get $telemetryDoc "cloud" }}
{{- if kindIs "map" $telemetryCloud }}
{{- $telemetryHeaders := get $telemetryCloud "headers" }}
{{- $telemetryHeadersPath := list "k:telemetry" "k:cloud" "k:headers" }}
{{- if kindIs "map" $telemetryHeaders }}
{{- include "scion-hub.redactAllLeavesInMap" (dict "node" $telemetryHeaders "state" $state "redacted" $redacted "path" $telemetryHeadersPath) }}
{{- else if kindIs "slice" $telemetryHeaders }}
{{- $sliceOut := dict }}
{{- include "scion-hub.redactSecretSlice" (dict "items" $telemetryHeaders "state" $state "redacted" $redacted "path" $telemetryHeadersPath "out" $sliceOut "allLeaves" true) }}
{{- $_ := set $telemetryCloud "headers" (get $sliceOut "value") }}
{{- $_ := set $seen (toJson $telemetryHeadersPath) true }}
{{- else if and (not (kindIs "invalid" $telemetryHeaders)) (not (kindIs "bool" $telemetryHeaders)) }}
{{- $thStr := ternary $telemetryHeaders (trim (toYaml $telemetryHeaders)) (kindIs "string" $telemetryHeaders) }}
{{- if ne $thStr "" }}
{{- include "scion-hub.recordRedactedValue" (dict "value" $telemetryHeaders "state" $state) }}
{{- $_ := set $telemetryCloud "headers" $redacted }}
{{- $_ := set $seen (toJson $telemetryHeadersPath) true }}
{{- $_ := set $state "marks" (add1 (int (get $state "marks"))) }}
{{- end }}
{{- end }}
{{- end }}
{{- end }}
{{- include "scion-hub.redactSecretsInTree" (dict "node" $doc "state" $state "redacted" $redacted "path" (list)) }}
{{- $marks := int (get $state "marks") }}
{{- $rendered := get $state "rendered" }}
{{- if kindIs "map" $serverDoc }}
{{- $db := get $serverDoc "database" }}
{{- if and (kindIs "map" $db) (hasKey $db "url") }}
{{- $was := toString (get $db "url") }}
{{- /*
PHASE 2 DELTA. THE USERNAME IS CAPTURED AND RE-EMITTED; only the password is
replaced. gd-p2-rev found this as C1, measured: rotating database.user left
checksum/settings byte-identical, so the pods did not roll, while NOTES.txt told
the operator - in the section written to prevent exactly this - that rotating
the user rolls them automatically. An operator rotating a LEAKED credential got
a green upgrade and kept serving on the retired one.

The old pattern consumed the username as part of the match and dropped it:

  "://[^/@[:space:]]*:[^/@[:space:]]+@"  ->  "://[redacted-from-checksum]@"

That is strictly more redaction than this projection was specified to do. The
username is not a credential - it is in values.yaml, in NOTES.txt and in the
plain settings document - and blanking it made a non-secret field invisible to
the digest, which is how a real configuration change stopped rolling pods.
Keeping it is what makes the annotation's promise true for every part of the DSN
except the one part that must never be digested.
*/}}
{{- $now := regexReplaceAll "://([^:/@[:space:]]*):[^/@[:space:]]+@" $was (printf "://${1}:%s@" $redacted) }}
{{- if ne $now $was }}
{{- $_ := set $db "url" $now }}
{{- $marks = add1 $marks }}
{{- end }}
{{- end }}
{{- end }}
{{- $projection := toYaml $doc }}
{{- $found := sub (len (splitList $redacted $projection)) 1 }}
{{- if ne (int $found) (int $marks) }}
{{- fail (printf "scion-hub.settingsChecksum performed %d redactions but the projection carries %d redaction markers. The two must agree: this is how the helper proves its own edits reached the document that gets digested, rather than assuming the assignment landed. Either a `set` above did not take effect on the parsed document - in which case a credential is about to be digested - or some rendered settings value contains the literal marker text %q, which the chart cannot distinguish from its own mark. Fix the first; for the second, change the marker." (int $marks) (int $found) $redacted) }}
{{- end }}
{{- /* SECOND PROOF, AND IT HAS A FLOOR THAT IS THERE FOR A MEASURED REASON.
The marker count above proves the edits landed at the paths the helper knows.
It cannot prove the same credential is not ALSO sitting at some path the list
does not know about, so each rendered credential is searched for by value in the
finished projection.

THE FLOOR. That search is a plain substring test, and a short credential
collides with ordinary prose: measured, a client secret of "def" is found inside
the word "default" in the rendered settings, and the render was refused with a
message telling the maintainer to add a path that does not exist. False, loud,
and with remediation advice that cannot be followed. So the value search applies
only at 12 characters or more. Google issues 24-character client secrets and
GitHub 40, so no real credential is below the floor.

WHAT THE FLOOR CANNOT SEE, STATED PLAINLY: a credential shorter than 12
characters copied to a path outside the redaction list would be digested and
this check would not say so. The path redaction still applies to every path it
knows, the marker count still proves those landed, and a secret that short is
not a secret. This is a narrowed check, not a disabled one, and it is narrowed
in the direction that removes false refusals rather than the direction that
removes refusals.

AND THE ONE CASE NEITHER HALF COVERS, BECAUSE A MUTATION FOUND IT RATHER THAN
REASONING. The marker count proves a marker EXISTS; it does not prove the marker
is at the right key. Rewriting the `set` above to a misspelled key leaves the
credential in place AND inserts a marker, so the count still balances - and with
a sub-floor credential the value check is silent too. Measured: the render
succeeds and `client_secret: shrt` reaches the digest. Both guards see the same
mutation the moment the credential is of realistic length, and removing the
`set` outright is caught at any length, so what is uncovered is the intersection
of two unlikely things. It is written down rather than closed because a guard
whose gap is named is a guard someone can widen; an unnamed one is a guard
people trust past its edge. */ -}}
{{- range $s := $rendered }}
{{- if and (ge (len $s) 12) (contains $s $projection) }}
{{- fail (printf "scion-hub.settingsChecksum redacted the credential paths it knows about and a rendered credential is STILL present in the digest input. The path list above is missing the path this value came from. Do not silence this by widening the value check - add the path, because the annotation is published to a wider audience than the Secret and a digest of a credential is a verification oracle for it. Value begins %q." (trunc 4 $s)) }}
{{- end }}
{{- end }}
{{- /*
PHASE 2 DELTA, FORCED BY THE ONE ABOVE. The backstop below looks for a
scheme://user:password@host URL surviving into the digest input. Now that the
redaction preserves the username, its own output - ://user:[redacted...]@ - has
the shape the backstop hunts for, and the backstop would fire on every render it
had just correctly redacted. So the known-redacted form is removed first, by
plain string replacement rather than by widening the pattern.

The distinction matters: a WIDER pattern would also stop matching real
credentials that happen to resemble the marker, which is how a backstop quietly
stops backstopping. Removing the exact literal this helper just wrote leaves the
pattern as strict as it was for everything the helper did not write.
*/}}
{{- $probe := replace (printf ":%s@" $redacted) "@" $projection }}
{{- if regexMatch "://[^/@[:space:]]*:[^/@[:space:]]+@" $probe }}
{{- fail "scion-hub.settingsChecksum found a scheme://user:password@host URL in the digest input AFTER redaction. This is a backstop and reaching it means an upstream guard was missed, so fix the upstream one rather than this: either some settings path now carries a credential-bearing URL and is not in the redaction list above (add the path), or a values surface that feeds settings.yaml is not running scion-hub.assertNoCredential (add the call, and prefer that - it names the value the operator actually set, which this message cannot)." }}
{{- end }}
{{- $_ := set $obj "stringData" (dict "settings.yaml" $projection) }}
{{- toYaml $obj | sha256sum }}
{{- end }}

{{/*
================================================================================
PHASE 3 - SESSION SECRET, OAUTH CREDENTIALS, CREDENTIAL PLACEMENT CHECKER.
================================================================================
*/}}

{{/*
The name of the Secret carrying the session secret.

Two sources, never both, and the caller must have run assertSessionSecret first
so that "neither" is already refused by the time this renders.
*/}}
{{- define "scion-hub.sessionSecretName" -}}
{{- $auth := .Values.auth | default (dict) }}
{{- if $auth.existingSecret }}
{{- $auth.existingSecret }}
{{- else }}
{{- printf "%s-session" (include "scion-hub.fullname" .) }}
{{- end }}
{{- end }}

{{/*
The key inside that Secret which holds the session secret.

For the chart-rendered Secret this is fixed: the hub reads the value through a
literal os.Getenv("SCION_SERVER_SESSION_SECRET") (resolveSessionSecret,
cmd/server_foreground.go), and the chart-rendered Secret is consumed
with envFrom, which turns each KEY INTO AN ENV VAR NAME. So the key name is the
env var name and it is not a free choice.

For an operator's existing Secret the key IS a free choice - theirs, not ours -
which is what auth.existingSecretKey is for, and why that path cannot use
envFrom. See assertSessionSecret.
*/}}
{{- define "scion-hub.sessionSecretKey" -}}
{{- $auth := .Values.auth | default (dict) }}
{{- if $auth.existingSecret }}
{{- default "SCION_SERVER_SESSION_SECRET" $auth.existingSecretKey }}
{{- else }}
{{- print "SCION_SERVER_SESSION_SECRET" }}
{{- end }}
{{- end }}

{{/*
The session secret must have exactly one source, and "none" is refused here
rather than at runtime.

WHY THIS IS A TEMPLATE-TIME FAILURE AND NOT A DEFAULT. The hub does not fail
without a session secret. resolveSessionSecret returns "" and, in hosted mode,
emits a single slog.Warn (resolveSessionSecret, cmd/server_foreground.go) - then the hub
starts, binds, and passes every probe. What it has actually done is derive a
per-process signing key, so each replica signs tokens the others reject and each
replica has its own cookie encryption key. The symptom is users being logged out
when the load balancer moves them, which reads as a flaky session store rather
than as a configuration error, and it gets worse with replica count. There is no
value this chart could default to that would be correct, so it asks.

AND THE CHART DOES NOT GENERATE ONE. randAlphaNum would regenerate on every helm
upgrade unless guarded with lookup, and lookup returns empty under helm template
and --dry-run - so the golden output and the installed output would diverge, and
a chart whose rendered form differs from its installed form cannot be reviewed.
Worse, a silent rotation invalidates every live session AND the shared JWT
signing key at once, which is the exact harm SCION_REQUIRE_STABLE_SIGNING_KEY
exists to prevent. Failing loudly is the only honest option. See design.md 6.

BOTH sources set is also refused. It is not a precedence question: one of the
two would be silently inert, and an inert secret value is indistinguishable from
a working one until sessions start breaking.
*/}}
{{- define "scion-hub.assertSessionSecret" -}}
{{- $auth := .Values.auth | default (dict) }}
{{- if and $auth.sessionSecret $auth.existingSecret }}
{{- fail "auth.sessionSecret and auth.existingSecret are both set. The chart cannot use both: one would be silently ignored, and a session secret that is silently ignored presents as intermittent logouts rather than as an error. Set exactly one - auth.existingSecret to reference a Secret you manage, or auth.sessionSecret to have the chart render one." }}
{{- end }}
{{- if not (or $auth.sessionSecret $auth.existingSecret) }}
{{- fail "auth.sessionSecret is not set and neither is auth.existingSecret, so this release has no session secret. The chart will not generate one: a generated secret rotates on every helm upgrade, which silently invalidates every session and the shared JWT signing key, and it cannot be rendered reproducibly because lookup returns empty under helm template. Nor will the hub refuse to start without one - it only logs warnings (resolveSessionSecret and initHubServer, cmd/server_foreground.go) and then derives a per-process signing key, so each replica signs tokens the others reject and users are logged out whenever the load balancer moves them. Set auth.existingSecret to the name of a Secret you manage (preferred - the value never enters your values file or Helm's release storage), or set auth.sessionSecret to have the chart render one." }}
{{- end }}
{{- if and $auth.existingSecretKey (not $auth.existingSecret) }}
{{- fail "auth.existingSecretKey is set but auth.existingSecret is not. The key names an entry inside a Secret the chart is not being given, so it selects nothing. Set auth.existingSecret too, or remove the key." }}
{{- end }}
{{- end }}

{{/*
================================================================================
WORKSPACE STORAGE - NFS. Appended at end of file, like the phases above.
================================================================================
*/}}

{{/*
workspaceStorage.nfs, validated and normalised, as YAML - or the empty string
when it is disabled. THE ONE SOURCE for both of its consumers:

  - scion-hub.settings renders server.project_storage from it, and
  - deployment.yaml renders the hub pod's inline nfs volume and the hub
    container's mount from it.

They have to come from one place because the hub's readiness depends on the two
agreeing. With backend nfs, handleReadyz (pkg/hub/handlers_health.go) returns
503 unless workspaceMountRoot (pkg/hub/workspace_storage.go) -
filepath.Join(mount_root, shares[0].id) - exists in the hub container, and every
probe this chart renders is /readyz. So mountPath
below is built from the same mountRoot and shareId that become mount_root and
shares[0].id, and nothing else in the chart computes it. tests/render-guards.sh
asserts that the rendered mountPath equals the rendered mount_root/shares[0].id.

subpath_root is rendered from the same value the agents read: agent pods are
built from this hub's settings, so the hub and the agents resolve the same
<mount_root>/<id>/<subpath_root>/... tree (pkg/config/settings_v1.go,
V1NFSConfig and V1SharedDirStorageConfig).

Field names match the Cloud Run module's settings template
(deploy/terraform/modules/hub-cloudrun/templates/settings.yaml.tftpl,
project_storage:), so the two deployments describe the share the same way.

uid and gid are not separate NFS values. They are rendered from the hub's
effective uid (hub.securityContext.runAsUser when explicitly set, or 1000 to
match the hub-gke image's USER 1000:1000 when null) and
hub.securityContext.runAsGroup - because the hub creates directories on the
share as its own uid, and the rendered uid and gid are what agents expect to
own them. Any other owner is a share the hub cannot write, or one agents
cannot, so there is nothing to configure.

THE GUARDS, and why each one is here rather than left to the hub:

  - Required fields. A missing server or export renders a volume the kubelet
    cannot mount, and the pod sits in ContainerCreating with nothing in the
    chart's output saying why. A missing shareId makes the mount path the mount
    root itself, which still passes readiness while the hub and agents disagree
    about the tree. pvName is optional: without it, agent pods mount the share
    inline, one NFS volume per directory by server path, with no NFS mount
    options, and the agent runtime (here the hub pod, which mounts the export at
    <mountRoot>/<shareId>) creates each directory first, so the export must be
    writable by the hub's effective uid (hub.securityContext.runAsUser when set,
    or 1000 from the hub-gke image when null) and hub.securityContext.runAsGroup.
  - config.extra.server.project_storage (and the deprecated workspace_storage,
    shared_dir_storage and home_storage) is refused while this is enabled.
    It would replace or change the settings half without touching the mount -
    exactly the drift this define exists to prevent. (The generic config.extra
    collision rule would catch an overlapping leaf too; this one names the
    reason and also catches non-overlapping keys such as a second share.)
  - The fields below are refused when enabled is false, because they would
    reach nothing - the chart's usual rule for inert values.

config.existingSecret is refused in scion-hub.assertConfigSource, not here,
with the other inline settings values.

MUST be reachable from a template that always renders: deployment.yaml calls
it, so the guards run even when the settings Secret is not rendered.
*/}}
{{- define "scion-hub.nfsWorkspace" -}}
{{- $ws := .Values.workspaceStorage | default (dict) }}
{{- $nfs := $ws.nfs | default (dict) }}
{{- $server := trim (toString ($nfs.server | default "")) }}
{{- $export := trim (toString ($nfs.export | default "")) }}
{{- $shareId := trim (toString ($nfs.shareId | default "")) }}
{{- $pvName := trim (toString ($nfs.pvName | default "")) }}
{{- $homes := trim (toString ($nfs.homes | default "local")) }}
{{- $homesOpts := $nfs.homesOptions | default (dict) }}
{{- $homesLeaf := trim (toString ($homesOpts.leaf | default "")) }}
{{- $homesStopGrace := int ($homesOpts.stopGraceSeconds | default 0) }}
{{- $homesTermWait := int ($homesOpts.terminationWaitSeconds | default 0) }}
{{- $homesSkelMax := int ($homesOpts.skeletonMaxBytes | default 0) }}
{{- if not $nfs.enabled }}
{{- $inert := list }}
{{- if $server }}{{- $inert = append $inert "workspaceStorage.nfs.server" }}{{- end }}
{{- if $export }}{{- $inert = append $inert "workspaceStorage.nfs.export" }}{{- end }}
{{- if $shareId }}{{- $inert = append $inert "workspaceStorage.nfs.shareId" }}{{- end }}
{{- if $pvName }}{{- $inert = append $inert "workspaceStorage.nfs.pvName" }}{{- end }}
{{- if and $homes (ne $homes "local") }}{{- $inert = append $inert "workspaceStorage.nfs.homes" }}{{- end }}
{{- if $homesLeaf }}{{- $inert = append $inert "workspaceStorage.nfs.homesOptions.leaf" }}{{- end }}
{{- if ne $homesStopGrace 0 }}{{- $inert = append $inert "workspaceStorage.nfs.homesOptions.stopGraceSeconds" }}{{- end }}
{{- if ne $homesTermWait 0 }}{{- $inert = append $inert "workspaceStorage.nfs.homesOptions.terminationWaitSeconds" }}{{- end }}
{{- if ne $homesSkelMax 0 }}{{- $inert = append $inert "workspaceStorage.nfs.homesOptions.skeletonMaxBytes" }}{{- end }}
{{- if $inert }}
{{- fail (printf "%s set while workspaceStorage.nfs.enabled is false. The chart renders neither server.project_storage nor the hub's NFS mount in that case, so the value would reach nothing. Set workspaceStorage.nfs.enabled: true, or remove it." (join " and " $inert)) }}
{{- end }}
{{- else }}
{{- $missing := list }}
{{- if not $server }}{{- $missing = append $missing "workspaceStorage.nfs.server" }}{{- end }}
{{- if not $export }}{{- $missing = append $missing "workspaceStorage.nfs.export" }}{{- end }}
{{- if not $shareId }}{{- $missing = append $missing "workspaceStorage.nfs.shareId" }}{{- end }}
{{- if $missing }}
{{- fail (printf "workspaceStorage.nfs.enabled is true, which requires %s. The chart renders the hub's NFS volume and server.project_storage from these, and the hub's /readyz fails unless the share is mounted at <mountRoot>/<shareId>." (join ", " $missing)) }}
{{- end }}
{{- $mountRoot := trim (toString ($nfs.mountRoot | default "")) }}
{{- $subpathRoot := trim (toString ($nfs.subpathRoot | default "")) }}
{{- if or (not (regexMatch "^(/[^/[:space:]]+)+$" $mountRoot)) (regexMatch "/\\.\\.?(/|$)" $mountRoot) }}
{{- fail (printf "workspaceStorage.nfs.mountRoot is %s; it must be an absolute, clean path with no trailing slash and no . or .. segments, such as /mnt/scion-nfs. The hub mounts the share at <mountRoot>/<shareId> and its readiness check stats exactly that path." (include "scion-hub.diagValue" $nfs.mountRoot)) }}
{{- end }}
{{- if not (regexMatch "^[A-Za-z0-9][A-Za-z0-9._-]*$" $shareId) }}
{{- fail (printf "workspaceStorage.nfs.shareId is %s; it must be a single path segment of letters, digits, '.', '_' or '-', starting with a letter or digit. It is the last segment of the hub's mount path and is rendered as shares[0].id." (include "scion-hub.diagValue" $nfs.shareId)) }}
{{- end }}
{{- if or (not (regexMatch "^[^/[:space:]]+(/[^/[:space:]]+)*$" $subpathRoot)) (regexMatch "(^|/)\\.\\.?(/|$)" $subpathRoot) }}
{{- fail (printf "workspaceStorage.nfs.subpathRoot is %s; it must be a relative, clean path with no leading or trailing slash and no . or .. segments, such as projects. The hub rejects anything else (ValidateSubPathRoot, pkg/config/settings_v1.go)." (include "scion-hub.diagValue" $nfs.subpathRoot)) }}
{{- end }}
{{- if regexMatch "[[:space:]]" $server }}
{{- fail (printf "workspaceStorage.nfs.server is %s; an NFS server address contains no whitespace." (include "scion-hub.diagValue" $nfs.server)) }}
{{- end }}
{{- if not (hasPrefix "/" $export) }}
{{- fail (printf "workspaceStorage.nfs.export is %s; it must be an absolute export path on the server, such as /scion_workspaces." (include "scion-hub.diagValue" $nfs.export)) }}
{{- end }}
{{- if and $pvName (not (regexMatch "^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$" $pvName)) }}
{{- fail (printf "workspaceStorage.nfs.pvName is %s; it must be a Kubernetes object name (lower-case letters, digits, '-' and '.'). It names the PersistentVolumeClaim agent pods mount." (include "scion-hub.diagValue" $nfs.pvName)) }}
{{- end }}
{{- if eq $homes "" }}{{- $homes = "local" }}{{- end }}
{{- if not (has $homes (list "local" "nfs")) }}
{{- fail (printf "workspaceStorage.nfs.homes is %s; it must be \"local\" or \"nfs\"." (include "scion-hub.diagValue" $nfs.homes)) }}
{{- end }}
{{- if ne $homes "nfs" }}
{{- $inertOpts := list }}
{{- if $homesLeaf }}{{- $inertOpts = append $inertOpts "workspaceStorage.nfs.homesOptions.leaf" }}{{- end }}
{{- if ne $homesStopGrace 0 }}{{- $inertOpts = append $inertOpts "workspaceStorage.nfs.homesOptions.stopGraceSeconds" }}{{- end }}
{{- if ne $homesTermWait 0 }}{{- $inertOpts = append $inertOpts "workspaceStorage.nfs.homesOptions.terminationWaitSeconds" }}{{- end }}
{{- if ne $homesSkelMax 0 }}{{- $inertOpts = append $inertOpts "workspaceStorage.nfs.homesOptions.skeletonMaxBytes" }}{{- end }}
{{- if $inertOpts }}
{{- fail (printf "%s set while workspaceStorage.nfs.homes is local. These knobs apply only to NFS agent homes, so they would reach nothing. Set workspaceStorage.nfs.homes: nfs, or remove them." (join " and " $inertOpts)) }}
{{- end }}
{{- else }}
{{- if not $pvName }}
{{- fail "workspaceStorage.nfs.homes is \"nfs\", which requires workspaceStorage.nfs.pvName. Agent pods must mount the NFS share through a PersistentVolumeClaim for NFS homes (inline NFS pod volumes are refused)." }}
{{- end }}
{{- if and $homesLeaf (not (has $homesLeaf (list "pod" "broker"))) }}
{{- fail (printf "workspaceStorage.nfs.homesOptions.leaf is %s; it must be \"pod\" or \"broker\"." (include "scion-hub.diagValue" $homesOpts.leaf)) }}
{{- end }}
{{- if lt $homesStopGrace 0 }}
{{- fail (printf "workspaceStorage.nfs.homesOptions.stopGraceSeconds is %s; it must not be negative." (include "scion-hub.diagValue" $homesOpts.stopGraceSeconds)) }}
{{- end }}
{{- if lt $homesTermWait 0 }}
{{- fail (printf "workspaceStorage.nfs.homesOptions.terminationWaitSeconds is %s; it must not be negative." (include "scion-hub.diagValue" $homesOpts.terminationWaitSeconds)) }}
{{- end }}
{{- if lt $homesSkelMax 0 }}
{{- fail (printf "workspaceStorage.nfs.homesOptions.skeletonMaxBytes is %s; it must not be negative." (include "scion-hub.diagValue" $homesOpts.skeletonMaxBytes)) }}
{{- end }}
{{- end }}
{{- $extra := .Values.config.extra | default (dict) }}
{{- $extraServer := $extra.server }}
{{- if kindIs "map" $extraServer }}
{{- range $key := list "project_storage" "workspace_storage" "shared_dir_storage" "home_storage" }}
{{- if hasKey $extraServer $key }}
{{- fail (printf "workspaceStorage.nfs is enabled and config.extra also sets server.%s. The chart renders server.project_storage and the hub's NFS mount from workspaceStorage.nfs together, because the hub's /readyz fails unless the share is mounted at mount_root/shares[0].id, and the hub accepts exactly one storage block; a settings block from config.extra could change one without the other. Use workspaceStorage.nfs alone." $key) }}
{{- end }}
{{- end }}
{{- end }}
{{- $sc := include "scion-hub.validatedSecurityContext" . | fromYaml }}
{{- $out := dict
    "server" $server
    "export" $export
    "mountRoot" $mountRoot
    "shareId" $shareId
    "pvName" $pvName
    "uid" (int $sc.effectiveUid)
    "gid" (int $sc.gid)
    "subpathRoot" $subpathRoot
    "mountPath" (printf "%s/%s" $mountRoot $shareId)
    "homes" $homes
    "homesLeaf" $homesLeaf
    "homesStopGraceSeconds" $homesStopGrace
    "homesTerminationWaitSeconds" $homesTermWait
    "homesSkeletonMaxBytes" $homesSkelMax }}
{{- toYaml $out }}
{{- end }}
{{- end }}

{{/*
conduit.internalTls, validated, or empty when disabled: the conduit relay's
internal hop between hub nodes over native TLS. Read by the Deployment (the
Secret volumes, their mounts, the relay port and POD_IP) and by
scion-hub.settings (server.hub.conduit), one define so the file paths in the
settings and the mount paths cannot disagree. Called from the always-rendered
Deployment so its guards also run under config.existingSecret.

The hub derives the advertised endpoint as https://POD_IP:<port> when the
listener serves TLS, and every hop client verifies the peer certificate against
the CA file and serverName. One certificate whose SAN is serverName therefore
serves every replica. The directories are mounted whole, not by subPath, so a
rotated Secret (for example by cert-manager) reaches the files. The hub re-reads
the certificate and key when they change, without a restart. It reads the CA
bundle and serverName once at startup, so changing either needs a rolling
restart.
*/}}
{{/* SecretProviderClass name for GKE Secret Manager CSI mode. */}}
{{- define "scion-hub.csiSecretProviderClassName" -}}
{{- $tlsCsi := ((.Values.conduit | default (dict)).internalTls | default (dict)).csi | default (dict) }}
{{- $override := trim (toString ($tlsCsi.secretProviderClassName | default "")) }}
{{- if $override }}
{{- $override }}
{{- else }}
{{- $base := include "scion-hub.fullname" . }}
{{- $cand := printf "%s-conduit-csi" $base }}
{{- if le (len $cand) 63 }}
{{- $cand }}
{{- else }}
{{- $digest := sha256sum $cand | trunc 8 }}
{{- printf "%s-%s-conduit-csi" ($base | trunc 41 | trimSuffix "-") $digest }}
{{- end }}
{{- end }}
{{- end }}

{{- define "scion-hub.relayTls" -}}
{{- $c := (.Values.conduit | default (dict)).internalTls | default (dict) }}
{{- $secret := trim (toString ($c.existingSecret | default "")) }}
{{- $caSecret := trim (toString ($c.caSecret | default "")) }}
{{- $caKey := trim (toString ($c.caKey | default "ca.crt")) }}
{{- $serverName := trim (toString ($c.serverName | default "")) }}
{{- $port := int ($c.port | default 9443) }}
{{- $allowUnverified := eq (toString ($c.allowUnverifiedImage | default false)) "true" }}
{{- $csi := $c.csi | default (dict) }}
{{- $csiOn := eq (toString ($csi.enabled | default false)) "true" }}
{{- $csiSpcName := trim (toString ($csi.secretProviderClassName | default "")) }}
{{- $csiCert := trim (toString ($csi.certSecret | default "")) }}
{{- $csiKey := trim (toString ($csi.keySecret | default "")) }}
{{- $csiCa := trim (toString ($csi.caSecret | default "")) }}
{{- $smResRe := "^projects/[^/\\s]+/secrets/[^/\\s]+/versions/[^/\\s]+$" }}
{{- $k8sNameRe := "^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$" }}
{{- /*
enabled is true, false or "auto" (the default). "auto" turns the relay hop on
when replicaCount is above one (or external relay is active): those replicas
reach each other's relays, and the hop must be TLS. Under config.existingSecret,
"auto" stays off unless the operator provides a TLS volume source
(existingSecret or csi.enabled), while explicit enabled: true always turns the
pod volume mount, port, POD_IP env var, and image version check on so operators
bringing their own settings.yaml can still mount TLS credentials onto Hub pods.
*/}}
{{- $mode := toString (ternary "auto" $c.enabled (eq (toString $c.enabled) "<nil>")) }}
{{- if not (has $mode (list "true" "false" "auto")) }}
{{- fail (printf "conduit.internalTls.enabled is %s; it must be true, false or \"auto\"." (include "scion-hub.diagValue" $mode)) }}
{{- end }}
{{- $conduitVals := .Values.conduit | default (dict) }}
{{- $peerCsiOn := eq (toString (($conduitVals.peerSecretCsi | default (dict)).enabled | default false)) "true" }}
{{- $relayMode := trim (toString ($conduitVals.relayMode | default "in_process")) }}
{{- $relayVals := .Values.relay | default (dict) }}
{{- $relayEnStr := toString (ternary "auto" $relayVals.enabled (eq (toString $relayVals.enabled) "<nil>")) }}
{{- $relayActive := or (eq $relayEnStr "true") (and (eq $relayEnStr "auto") (eq $relayMode "external")) }}
{{- $tlsSourceSet := or (ne $secret "") $csiOn }}
{{- $on := or (eq $mode "true") (and (eq $mode "auto") (or (gt (int .Values.replicaCount) 1) (eq $relayMode "external") $relayActive) (or (not .Values.config.existingSecret) $tlsSourceSet)) }}
{{- if not $on }}
{{- $inert := list }}
{{- if $secret }}{{- $inert = append $inert "conduit.internalTls.existingSecret" }}{{- end }}
{{- if $caSecret }}{{- $inert = append $inert "conduit.internalTls.caSecret" }}{{- end }}
{{- if ne $caKey "ca.crt" }}{{- $inert = append $inert "conduit.internalTls.caKey" }}{{- end }}
{{- if $serverName }}{{- $inert = append $inert "conduit.internalTls.serverName" }}{{- end }}
{{- if ne $port 9443 }}{{- $inert = append $inert "conduit.internalTls.port" }}{{- end }}
{{- if $csiOn }}{{- $inert = append $inert "conduit.internalTls.csi.enabled" }}{{- end }}
{{- if $csiCert }}{{- $inert = append $inert "conduit.internalTls.csi.certSecret" }}{{- end }}
{{- if $csiKey }}{{- $inert = append $inert "conduit.internalTls.csi.keySecret" }}{{- end }}
{{- if $csiCa }}{{- $inert = append $inert "conduit.internalTls.csi.caSecret" }}{{- end }}
{{- if and $csiSpcName (not $peerCsiOn) }}{{- $inert = append $inert "conduit.internalTls.csi.secretProviderClassName" }}{{- end }}
{{- if $allowUnverified }}
{{- $extraListen := "" }}
{{- $extraDoc := .Values.config.extra | default (dict) }}
{{- if kindIs "map" $extraDoc }}
{{- $extraServer := index $extraDoc "server" }}
{{- if kindIs "map" $extraServer }}
{{- $extraHub := index $extraServer "hub" }}
{{- if kindIs "map" $extraHub }}
{{- $extraConduit := index $extraHub "conduit" }}
{{- if kindIs "map" $extraConduit }}
{{- $extraListen = toString (index $extraConduit "internal_listen" | default "") }}
{{- end }}
{{- end }}
{{- end }}
{{- end }}
{{- $extraNonLoopback := and $extraListen (not (include "scion-hub.isLoopbackListen" $extraListen)) }}
{{- if not $extraNonLoopback }}{{- $inert = append $inert "conduit.internalTls.allowUnverifiedImage" }}{{- end }}
{{- end }}
{{- /* Under "auto" at replicaCount == 1 the values may be pre-staged ahead of a scale-up. Refuse them when explicitly disabled, OR when config.existingSecret + auto is already above one replica without a TLS source (existingSecret / csi.enabled), where secondary TLS fields would otherwise be silently dropped. */}}
{{- if and $inert (or (eq $mode "false") (and (eq $mode "auto") .Values.config.existingSecret (gt (int .Values.replicaCount) 1))) }}
{{- fail (printf "%s set while the relay hop is off (conduit.internalTls.enabled is %s, replicaCount is %d). The chart renders no relay listener in that case, so the value would reach nothing. Set conduit.internalTls.existingSecret (or conduit.internalTls.csi.enabled: true), set conduit.internalTls.enabled: true, or remove it." (join " and " $inert) $mode (int .Values.replicaCount)) }}
{{- end }}
{{- if and $csiSpcName $peerCsiOn (not (regexMatch $k8sNameRe $csiSpcName)) }}
{{- fail (printf "conduit.internalTls.csi.secretProviderClassName is %s; it must be a valid Kubernetes resource name." (include "scion-hub.diagValue" $csiSpcName)) }}
{{- end }}
{{- else }}
{{- if $csiOn }}
{{- if $secret }}
{{- fail "conduit.internalTls.existingSecret and conduit.internalTls.csi.enabled are mutually exclusive; omit conduit.internalTls.existingSecret when using Secret Manager CSI mode." }}
{{- end }}
{{- if or (not $csiCert) (not (regexMatch $smResRe $csiCert)) }}
{{- fail (printf "conduit.internalTls.csi.certSecret is %s; it is required in CSI mode and must match projects/<project>/secrets/<id>/versions/<version>." (include "scion-hub.diagValue" $csiCert)) }}
{{- end }}
{{- if and $csiKey (not (regexMatch $smResRe $csiKey)) }}
{{- fail (printf "conduit.internalTls.csi.keySecret is %s; when set it must match projects/<project>/secrets/<id>/versions/<version>." (include "scion-hub.diagValue" $csiKey)) }}
{{- end }}
{{- if or (not $csiCa) (not (regexMatch $smResRe $csiCa)) }}
{{- fail (printf "conduit.internalTls.csi.caSecret is %s; it is required in CSI mode and must match projects/<project>/secrets/<id>/versions/<version>." (include "scion-hub.diagValue" $csiCa)) }}
{{- end }}
{{- else }}
{{- if and (not $secret) (eq $mode "auto") }}
{{- if gt (int .Values.replicaCount) 1 }}
{{- fail (printf "replicaCount is %d, and conduit.internalTls.enabled \"auto\" (the default) turns on TLS for the relay hop between hub nodes above one replica. Set conduit.internalTls.existingSecret to a kubernetes.io/tls Secret (tls.crt, tls.key) in the release namespace (or enable conduit.internalTls.csi.enabled), or set conduit.internalTls.enabled: false." (int .Values.replicaCount)) }}
{{- else }}
{{- fail "conduit.relayMode is external (or relay is enabled), and conduit.internalTls.enabled \"auto\" (the default) turns on TLS for the internal hop between hub and relay pods. Set conduit.internalTls.existingSecret to a kubernetes.io/tls Secret (tls.crt, tls.key) in the release namespace, or enable conduit.internalTls.csi.enabled." }}
{{- end }}
{{- end }}
{{- if not $secret }}
{{- fail "conduit.internalTls.enabled is true, which requires conduit.internalTls.existingSecret (or conduit.internalTls.csi.enabled): a kubernetes.io/tls Secret (tls.crt, tls.key) in the release namespace, for example one issued by cert-manager. The relay listener serves native TLS from it; the chart never creates certificates." }}
{{- end }}
{{- if or $csiCert $csiKey $csiCa }}
{{- fail "conduit.internalTls.csi.certSecret/keySecret/caSecret may only be set when conduit.internalTls.csi.enabled is true." }}
{{- end }}
{{- range $pair := list (list "existingSecret" $secret) (list "caSecret" $caSecret) }}
{{- $v := index $pair 1 }}
{{- if and $v (not (regexMatch $k8sNameRe $v)) }}
{{- fail (printf "conduit.internalTls.%s is %s; it must be a Kubernetes Secret name (lower-case letters, digits, '-' and '.')." (index $pair 0) (include "scion-hub.diagValue" $v)) }}
{{- end }}
{{- end }}
{{- end }}
{{- if $csiSpcName }}
{{- if and (not $csiOn) (not $peerCsiOn) }}
{{- fail "conduit.internalTls.csi.secretProviderClassName may only be set when conduit.internalTls.csi.enabled or conduit.peerSecretCsi.enabled is true." }}
{{- end }}
{{- if not (regexMatch $k8sNameRe $csiSpcName) }}
{{- fail (printf "conduit.internalTls.csi.secretProviderClassName is %s; it must be a valid Kubernetes resource name." (include "scion-hub.diagValue" $csiSpcName)) }}
{{- end }}
{{- end }}
{{- if not (regexMatch "^[-._a-zA-Z0-9]+$" $caKey) }}
{{- fail (printf "conduit.internalTls.caKey is %s; it must be a Secret data key such as ca.crt." (include "scion-hub.diagValue" $caKey)) }}
{{- end }}
{{- if not $serverName }}
{{- $serverName = printf "%s-relay.%s.svc" (include "scion-hub.fullname" .) .Release.Namespace }}
{{- end }}
{{- if not (regexMatch "^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$" $serverName) }}
{{- fail (printf "conduit.internalTls.serverName is %s; it must be a DNS name, the SAN every hub node's certificate carries." (include "scion-hub.diagValue" $serverName)) }}
{{- end }}
{{- if or (lt $port 1) (gt $port 65535) }}
{{- fail (printf "conduit.internalTls.port is %d; it must be between 1 and 65535." $port) }}
{{- end }}
{{- $taken := list (dict "n" (int .Values.hub.webPort) "name" "hub.webPort") (dict "n" (int (include "scion-hub.brokerPort" .)) "name" "the hub's in-process runtime broker") }}
{{- if .Values.cloudsql.enabled }}
{{- $taken = append $taken (dict "n" (int .Values.cloudsql.port) "name" "cloudsql.port") }}
{{- $taken = append $taken (dict "n" (int .Values.cloudsql.healthCheckPort) "name" "cloudsql.healthCheckPort") }}
{{- end }}
{{- range $t := $taken }}
{{- if eq $port (int $t.n) }}
{{- fail (printf "conduit.internalTls.port %d is also %s. Every container in a pod shares one network namespace, so the second listener fails at startup." $port $t.name) }}
{{- end }}
{{- end }}
{{- $extraHub := dig "server" "hub" (dict) (.Values.config.extra | default (dict)) }}
{{- if and (kindIs "map" $extraHub) (hasKey $extraHub "conduit") }}
{{- $extraConduit := index $extraHub "conduit" }}
{{- if kindIs "map" $extraConduit }}
{{- range $k := list "internal_listen" "internal_advertise" "internal_tls_cert_file" "internal_tls_key_file" "internal_tls_ca_file" "internal_tls_server_name" }}
{{- if hasKey $extraConduit $k }}
{{- fail (printf "conduit.internalTls is enabled and config.extra also sets server.hub.conduit.%s. The chart renders the relay listener, its TLS files and the mounts they name together from conduit.internalTls; use that alone." $k) }}
{{- end }}
{{- end }}
{{- end }}
{{- end }}
{{- $imageCheck := include "scion-hub.relayTlsImageCheck" (dict "root" . "via" "wiring") }}
{{- $out := dict
    "imageCheck" $imageCheck
    "port" $port
    "secret" $secret
    "caSecret" (default $secret $caSecret)
    "caKey" $caKey
    "serverName" $serverName
    "certDir" "/etc/scion/relay-tls"
    "caDir" (ternary "/etc/scion/relay-tls" "/etc/scion/relay-tls-ca" $csiOn)
    "csiEnabled" $csiOn
    "spcName" (ternary (include "scion-hub.csiSecretProviderClassName" .) "" $csiOn) }}
{{- toYaml $out }}
{{- end }}
{{- end }}

{{/*
The relay hop's TLS check, on the merged settings document. A
server.hub.conduit.internal_listen that is not a literal loopback address must
come with BOTH server.hub.conduit.internal_tls_cert_file and
internal_tls_key_file, whichever path wrote it (conduit.internalTls or
config.extra). Either file alone is refused as well, as the hub refuses it.

What this check can and cannot do: it guarantees the rendered settings ask for
TLS. Serving TLS is the hub's job, and only hub releases that understand the
internal_tls_* settings do it. An earlier hub ignores those keys and serves the
listener in plaintext, so this chart's relay wiring is meant to ship with those
hub releases, not before them.
*/}}
{{- define "scion-hub.assertRelayListenerTls" -}}
{{- $conduit := dig "server" "hub" "conduit" (dict) .doc }}
{{- if kindIs "map" $conduit }}
{{- /*
The TLS files and server name are checked as written, as the hub reads them
(validateInternalTLS): the cert and key are set together or not at all, and a
server name may not contain "/", ":", a space or a tab, or be padded with
whitespace. A blank or whitespace-padded file path is refused too; the hub
would count it as set and then fail to open it.
*/}}
{{- $certRaw := toString (dig "internal_tls_cert_file" "" $conduit) }}
{{- $keyRaw := toString (dig "internal_tls_key_file" "" $conduit) }}
{{- $caRaw := toString (dig "internal_tls_ca_file" "" $conduit) }}
{{- range $pair := list (list "internal_tls_cert_file" $certRaw) (list "internal_tls_key_file" $keyRaw) (list "internal_tls_ca_file" $caRaw) }}
{{- $v := index $pair 1 }}
{{- if and $v (ne (trim $v) $v) }}
{{- fail (printf "server.hub.conduit.%s is %s, which is blank or padded with whitespace. The hub would try to open that exact path; write the file path without surrounding whitespace." (index $pair 0) (include "scion-hub.diagValue" $v)) }}
{{- end }}
{{- end }}
{{- $nameRaw := toString (dig "internal_tls_server_name" "" $conduit) }}
{{- if and $nameRaw (or (regexMatch "[/: \t]" $nameRaw) (ne (trim $nameRaw) $nameRaw)) }}
{{- fail (printf "server.hub.conduit.internal_tls_server_name is %s; it must be a host name with no \"/\", \":\", spaces, tabs or surrounding whitespace. The hub refuses anything else at startup." (include "scion-hub.diagValue" $nameRaw)) }}
{{- end }}
{{- $cert := $certRaw }}
{{- $key := $keyRaw }}
{{- $listenRaw := toString (dig "internal_listen" "" $conduit) }}
{{- $listen := trim $listenRaw }}
{{- /* Gated on the raw value, so a whitespace-only listen hits the whitespace refusal. */}}
{{- if $listenRaw }}
{{- /*
The hub validates internal_listen untrimmed (SplitHostPort, then Atoi on the
port), and a leading space would not bind, so surrounding whitespace is refused.
The value must be host:port with a port of 1-65535 in any mode; the host is
empty, a bracketed IPv6 literal, or a name or IPv4 address without colons.

Without TLS the listener must also be loopback, as the hub's
CheckRelayInternalListen reads it: a loopback IP literal: [::1] or a valid
127.x.y.z (octets 0-255, no leading zeros). A name is never loopback, not even
localhost, because the hub would resolve it when it binds.

The chart is deliberately stricter than the hub in these cases:
- other loopback IP spellings (an expanded ::1, ::ffff:127.0.0.1), which it
  treats as not loopback;
- port 0;
- a port written with a sign or a leading zero (for example :+9443, :09443).
- an empty bracketed host ([]:port).
*/}}
{{- if ne $listenRaw $listen }}
{{- fail (printf "server.hub.conduit.internal_listen is %s, with leading or trailing whitespace, which the hub cannot use as written (it fails validation or the bind at startup); remove the whitespace." (include "scion-hub.diagValue" $listenRaw)) }}
{{- end }}
{{- $hostPort := "^(|\\[[^\\[\\]]+\\]|[^:\\[\\]]+):([1-9][0-9]{0,4})$" }}
{{- $portStr := regexReplaceAll $hostPort $listen "${2}" }}
{{- if or (not (regexMatch $hostPort $listen)) (gt (int $portStr) 65535) }}
{{- fail (printf "server.hub.conduit.internal_listen is %s; it must be host:port with a port of 1-65535 (for example 0.0.0.0:9443 or [::1]:9443). The hub refuses anything else at startup." (include "scion-hub.diagValue" $listen)) }}
{{- end }}
{{- /* One loopback definition, shared with the image check's exemption. */}}
{{- $loopback := eq (include "scion-hub.isLoopbackListen" $listen) "true" }}
{{- if and (not $loopback) (not (and $cert $key)) }}
{{- fail (printf "server.hub.conduit.internal_listen is %s, which is not a loopback address (a loopback IP literal: [::1] or a valid 127.x.y.z, never a name such as localhost; with a port of 1-65535), and internal_tls_cert_file and internal_tls_key_file are not both set. The relay hop between hub nodes must serve TLS: set conduit.internalTls (enabled, existingSecret), or bind internal_listen to loopback." (include "scion-hub.diagValue" $listen)) }}
{{- end }}
{{- end }}
{{- if and (or $cert $key) (not (and $cert $key)) }}
{{- fail "server.hub.conduit.internal_tls_cert_file and internal_tls_key_file must be set together; the hub refuses one without the other at startup." }}
{{- end }}
{{- end }}
{{- end }}

{{/*
The first hub release whose relay listener honours the internal_tls_*
settings. An older hub ignores them and serves the relay hop in plaintext, so
the chart refuses its relay wiring for an image older than this.

The floor is v0.3.0-preview.5, the first versioned release that carries the
change, and nightly-20261029, the first nightly that carries it. A semver tag
is compared with the version floor by semver precedence, so an earlier
pre-release such as v0.3.0-preview.4 is refused and v0.3.0 or any later
release passes; a nightly tag is compared with the nightly floor by date.

Chart.yaml appVersion, the default image tag, stays below the floor and is not
bumped, because versioned hub images are not yet published for each release.
So with the relay wiring on, an operator sets image.tag or image.digest.

An empty version floor is still handled (every semver tag is refused, failing
closed, with a message that names only the nightly), but the chart no longer
ships one.
*/}}
{{- define "scion-hub.relayTlsMinHub" -}}
version: "v0.3.0-preview.5"
nightly: "20261029"
{{- end }}

{{/*
The off-remedy for the relay TLS image check, by the path that triggered it.
Takes "wiring" (conduit.internalTls is on) or "extra" (a non-loopback
config.extra internal_listen with the wiring off). Used by the render-time
messages and by NOTES.txt, so the two say the same thing.
*/}}
{{- define "scion-hub.relayOffRemedy" -}}
{{- if eq (toString .) "extra" -}}
remove the config.extra internal_listen (or bind it to loopback)
{{- else if eq (toString .) "wiring" -}}
set conduit.internalTls.enabled: false
{{- else -}}
{{- fail (printf "scion-hub.relayOffRemedy: unknown path %q" (toString .)) -}}
{{- end -}}
{{- end }}

{{/*
Checks the hub image against scion-hub.relayTlsMinHub when the relay wiring is
on, and returns "ok" or "unverified". It fails the render for a tag that is
older. The tag is image.tag, else .Chart.AppVersion.
- A semver tag (v1.2.3, 1.2.3-preview.4) is compared by semver precedence.
- A nightly tag (nightly-YYYYMMDD) is compared by date.
- Anything else, or an image.digest (which a tag cannot describe), cannot be
  checked: it fails the render unless conduit.internalTls.allowUnverifiedImage
  is true. When explicitly allowed, it returns "unverified", and the chart
  warns in NOTES.txt and annotates the Deployment.
*/}}
{{- define "scion-hub.relayTlsImageCheck" -}}
{{- /* dict: root (the chart context), via ("wiring": conduit.internalTls is on;
"extra": a non-loopback config.extra internal_listen with the wiring off). The
via value picks the off-remedy the operator can act on. */}}
{{- $root := .root }}
{{- $c := ($root.Values.conduit | default (dict)).internalTls | default (dict) }}
{{- $allowUnverified := eq (toString ($c.allowUnverifiedImage | default false)) "true" }}
{{- $off := include "scion-hub.relayOffRemedy" (toString .via) }}
{{- $min := include "scion-hub.relayTlsMinHub" $root | fromYaml }}
{{- $tag := trim (toString ($root.Values.image.tag | default $root.Chart.AppVersion)) }}
{{- /* What to do about an older tag. With image.tag unset, the tag is the
chart's appVersion, so the operator has to set one. */}}
{{- $minVersion := trim (toString ($min.version | default "")) }}
{{- /* $orRelease reads inside a remedy ("nightly-X or later or a release at or
after Y"); $orReleaseParen inside a parenthesis ("(nightly-X or later, or a
release at or after Y)"). Both are empty when the version floor is empty.
*/}}
{{- $orRelease := "" }}
{{- $orReleaseParen := "" }}
{{- if $minVersion }}{{- $orRelease = printf " or a release at or after %s" $minVersion }}{{- $orReleaseParen = printf ", or a release at or after %s" $minVersion }}{{- end }}
{{- $defaultTag := not (trim (toString ($root.Values.image.tag | default ""))) }}
{{- $remedy := printf "Use nightly-%s or later%s, set image.digest (with conduit.internalTls.allowUnverifiedImage: true), or %s." $min.nightly $orRelease $off }}
{{- if $defaultTag }}
{{- $remedy = printf "image.tag is not set, so the tag is the chart's appVersion (%s), which is older than the floor: set image.tag to nightly-%s or later%s, or set image.digest (with conduit.internalTls.allowUnverifiedImage: true), or %s." $root.Chart.AppVersion $min.nightly $orRelease $off }}
{{- end }}
{{- /*
Semantic Versioning 2.0.0, with an optional leading v: numeric identifiers
without leading zeros, no empty identifiers, and optional build metadata (which
does not affect precedence). A tag that starts like a version but is not one
is refused with the chart's own message rather than passed to semver.
*/}}
{{- /*
Numbers are bounded at 19 digits, inside uint64: major, minor and patch, and
numeric pre-release identifiers too. An overflowing number gets the
malformed-version refusal below rather than a parse error. This is deliberately
stricter than Semantic Versioning 2.0.0, which sets no size limit (some valid
20-digit numbers that fit in uint64 are refused too). It fails closed, and no
real image tag is affected.
*/}}
{{- $num := "(0|[1-9][0-9]{0,18})" }}
{{- $preId := "(0|[1-9][0-9]{0,18}|[0-9]*[A-Za-z-][0-9A-Za-z-]*)" }}
{{- $semverRe := printf "^v?%s\\.%s\\.%s(-%s(\\.%s)*)?(\\+[0-9A-Za-z-]+(\\.[0-9A-Za-z-]+)*)?$" $num $num $num $preId $preId }}
{{- if $root.Values.image.digest }}
{{- if not $allowUnverified }}
{{- fail (printf "the hub image is pinned by image.digest, so the chart cannot confirm it meets the minimum hub release that serves the relay hop with the internal_tls_* settings (nightly-%s or later%s). An older hub ignores them and would serve the hop in plaintext. If you have verified the image yourself, set conduit.internalTls.allowUnverifiedImage: true; otherwise use a verified image.tag (nightly-%s or later%s), or %s." $min.nightly $orReleaseParen $min.nightly $orRelease $off) }}
{{- end }}
{{- print "unverified" }}
{{- else if and (regexMatch $semverRe $tag) (not $minVersion) }}
{{- /* With an empty version floor, every version tag fails, and the message names the nightly, never a version floor. */}}
{{- if $defaultTag }}
{{- fail (printf "image.tag is not set, so the tag is the chart's appVersion (%s), a version tag, and no versioned hub release serves the relay hop with the internal_tls_* settings yet, so a version tag cannot pass: set image.tag to nightly-%s or later, or set image.digest (with conduit.internalTls.allowUnverifiedImage: true), or %s." $root.Chart.AppVersion $min.nightly $off) }}
{{- end }}
{{- fail (printf "the hub image tag %s is a version tag, and no versioned hub release serves the relay hop with the internal_tls_* settings yet, so a version tag cannot pass: use nightly-%s or later, set image.digest (with conduit.internalTls.allowUnverifiedImage: true), or %s." (include "scion-hub.diagValue" $tag) $min.nightly $off) }}
{{- else if regexMatch $semverRe $tag }}
{{- if lt ((semver $tag).Compare (semver $minVersion)) 0 }}
{{- fail (printf "the hub image tag %s is older than %s, the first hub release that serves the relay hop with the internal_tls_* settings. An older hub ignores them and would serve the hop in plaintext. %s" (include "scion-hub.diagValue" $tag) $minVersion $remedy) }}
{{- end }}
{{- print "ok" }}
{{- else if regexMatch "^v?[0-9]+\\.[0-9]+\\.[0-9]+" $tag }}
{{- if $minVersion }}
{{- fail (printf "the hub image tag %s starts like a version but is not a valid semantic version, so the chart cannot compare it with the minimum hub release that serves the relay hop with the internal_tls_* settings (nightly-%s or later%s). Use a valid version tag or an image digest (with conduit.internalTls.allowUnverifiedImage: true), or %s." (include "scion-hub.diagValue" $tag) $min.nightly $orReleaseParen $off) }}
{{- end }}
{{- fail (printf "the hub image tag %s starts like a version but is not a valid semantic version, and no versioned hub release serves the relay hop with the internal_tls_* settings yet. Use nightly-%s or later or an image digest (with conduit.internalTls.allowUnverifiedImage: true), or %s." (include "scion-hub.diagValue" $tag) $min.nightly $off) }}
{{- else if regexMatch "^nightly-[0-9]{8}$" $tag }}
{{- if lt (trimPrefix "nightly-" $tag) (toString $min.nightly) }}
{{- fail (printf "the hub image tag %s is older than nightly-%s, the first nightly that serves the relay hop with the internal_tls_* settings. An older hub ignores them and would serve the hop in plaintext. %s" (include "scion-hub.diagValue" $tag) $min.nightly $remedy) }}
{{- end }}
{{- print "ok" }}
{{- else }}
{{- if not $allowUnverified }}
{{- fail (printf "the hub image tag %s is not a semantic version or nightly-YYYYMMDD tag, so the chart cannot confirm it meets the minimum hub release that serves the relay hop with the internal_tls_* settings (nightly-%s or later%s). An older hub ignores them and would serve the hop in plaintext. If you have verified the image yourself, set conduit.internalTls.allowUnverifiedImage: true; otherwise use a verified image.tag (nightly-%s or later%s), or %s." (include "scion-hub.diagValue" $tag) $min.nightly $orReleaseParen $min.nightly $orRelease $off) }}
{{- end }}
{{- print "unverified" }}
{{- end }}
{{- end }}

{{/*
Whether the hub image check applies, and its result: "ok", "unverified" or ""
(it does not apply). It applies when the chart's relay wiring is on, and also
when config.extra sets a non-loopback server.hub.conduit.internal_listen with
the wiring off: in both cases an older hub would ignore the internal_tls_*
settings and serve that listener in plaintext. A loopback listener needs no
TLS, so it needs no check. An older image fails the render (in
scion-hub.relayTlsImageCheck).
*/}}
{{- define "scion-hub.relayImageCheck" -}}
{{- $relayTls := include "scion-hub.relayTls" . | fromYaml }}
{{- if $relayTls }}
{{- print $relayTls.imageCheck }}
{{- else }}
{{- $listen := toString (dig "server" "hub" "conduit" "internal_listen" "" (.Values.config.extra | default (dict))) }}
{{- if and $listen (not (include "scion-hub.isLoopbackListen" $listen)) }}
{{- include "scion-hub.relayTlsImageCheck" (dict "root" . "via" "extra") }}
{{- end }}
{{- end }}
{{- end }}

{{/*
"true" when a listen value is a loopback host:port as the hub reads it (see
scion-hub.assertRelayListenerTls), else empty.
*/}}
{{- define "scion-hub.isLoopbackListen" -}}
{{- $hostPort := "^(|\\[[^\\[\\]]+\\]|[^:\\[\\]]+):([1-9][0-9]{0,4})$" }}
{{- if regexMatch $hostPort . }}
{{- $host := regexReplaceAll $hostPort . "${1}" }}
{{- $oct := "(25[0-5]|2[0-4][0-9]|1[0-9]{2}|[1-9]?[0-9])" }}
{{- if or (eq $host "[::1]") (regexMatch (printf "^127\\.%s\\.%s\\.%s$" $oct $oct $oct) $host) }}true{{- end }}
{{- end }}
{{- end }}

{{/*
================================================================================
POD DISRUPTION BUDGET AND SEPARATE CONDUIT RELAY ROLE.
================================================================================
*/}}

{{/*
Resolves whether a PodDisruptionBudget should render ("true" or "").
Expects dict: pdb (map), prefix ("hub.pdb" or "relay.pdb"), replicas (int).
pdb.enabled accepts true, false, or "auto" (nil defaults to "auto", which
enables the PDB whenever replicas > 1).
*/}}
{{- define "scion-hub.pdbEnabled" -}}
{{- $pdb := .pdb | default (dict) }}
{{- $prefix := .prefix }}
{{- $replicas := int (default 1 .replicas) }}
{{- $mode := toString (ternary "auto" $pdb.enabled (eq (toString $pdb.enabled) "<nil>")) }}
{{- if not (has $mode (list "true" "false" "auto")) }}
{{- fail (printf "%s.enabled is %s; it must be true, false or \"auto\"." $prefix (include "scion-hub.diagValue" $mode)) }}
{{- end }}
{{- if or (eq $mode "true") (and (eq $mode "auto") (gt $replicas 1)) -}}
true
{{- end -}}
{{- end }}

{{/*
Validates and renders the budget field (minAvailable or maxUnavailable) for a
PodDisruptionBudget. Expects dict: pdb (map), prefix ("hub.pdb" or "relay.pdb"),
replicas (int). Always validates pdb.enabled, budget format, and mutual
exclusion even when disabled; renders the budget line only when pdbEnabled is
"true" (defaulting to maxUnavailable: 1 when neither budget field is set).
*/}}
{{- define "scion-hub.pdbBudget" -}}
{{- $pdb := .pdb | default (dict) }}
{{- $prefix := .prefix }}
{{- $replicas := int (default 1 .replicas) }}
{{- $enabled := eq (include "scion-hub.pdbEnabled" (dict "pdb" $pdb "prefix" $prefix "replicas" $replicas)) "true" }}
{{- $minRaw := trim (toString (ternary "" $pdb.minAvailable (eq (toString $pdb.minAvailable) "<nil>"))) }}
{{- $maxRaw := trim (toString (ternary "" $pdb.maxUnavailable (eq (toString $pdb.maxUnavailable) "<nil>"))) }}
{{- $validBudget := "^(0|[1-9][0-9]*|(100|[1-9]?[0-9])%)$" }}
{{- if and $minRaw (not (regexMatch $validBudget $minRaw)) }}
{{- fail (printf "%s.minAvailable is %s; it must be a non-negative integer or a percentage such as \"50%%\"." $prefix (include "scion-hub.diagValue" $minRaw)) }}
{{- end }}
{{- if and $maxRaw (not (regexMatch $validBudget $maxRaw)) }}
{{- fail (printf "%s.maxUnavailable is %s; it must be a non-negative integer or a percentage such as \"50%%\"." $prefix (include "scion-hub.diagValue" $maxRaw)) }}
{{- end }}
{{- if and $minRaw $maxRaw }}
{{- fail (printf "%s.minAvailable and %s.maxUnavailable are both set; Kubernetes PodDisruptionBudget accepts one or the other, never both." $prefix $prefix) }}
{{- end }}
{{- if $enabled }}
{{- if $maxRaw }}
{{- if regexMatch "^[0-9]+$" $maxRaw }}
maxUnavailable: {{ int $maxRaw }}
{{- else }}
maxUnavailable: {{ $maxRaw | quote }}
{{- end }}
{{- else if $minRaw }}
{{- if regexMatch "^[0-9]+$" $minRaw }}
minAvailable: {{ int $minRaw }}
{{- else }}
minAvailable: {{ $minRaw | quote }}
{{- end }}
{{- else }}
maxUnavailable: 1
{{- end }}
{{- end }}
{{- end }}

{{/*
Returns "true" when separate Conduit Relay manifests should render, else "".
relay.enabled accepts true, false or "auto" (on when conduit.relayMode is
"external" and config.existingSecret is empty).
*/}}
{{- define "scion-hub.relayEnabled" -}}
{{- $conduit := .Values.conduit | default (dict) }}
{{- $relayMode := trim (toString ($conduit.relayMode | default "in_process")) }}
{{- $r := .Values.relay | default (dict) }}
{{- $mode := toString (ternary "auto" $r.enabled (eq (toString $r.enabled) "<nil>")) }}
{{- if not (has $mode (list "true" "false" "auto")) }}
{{- fail (printf "relay.enabled is %s; it must be true, false or \"auto\"." (include "scion-hub.diagValue" $mode)) }}
{{- end }}
{{- if and (not .Values.config.existingSecret) (or (eq $mode "true") (and (eq $mode "auto") (eq $relayMode "external"))) -}}
true
{{- end -}}
{{- end }}

{{/*
Validates conduit.relayMode, conduit.peerAuth, conduit.peerSecret, and
conduit.existingPeerSecret / existingPeerSecretKey. Emits normalized YAML map.
Called unconditionally from templates/deployment.yaml as well as settings.
*/}}
{{- define "scion-hub.conduitConfig" -}}
{{- $c := .Values.conduit | default (dict) }}
{{- $relayMode := trim (toString ($c.relayMode | default "in_process")) }}
{{- if not (has $relayMode (list "in_process" "external")) }}
{{- fail (printf "conduit.relayMode is %s; it must be \"in_process\" or \"external\"." (include "scion-hub.diagValue" $relayMode)) }}
{{- end }}
{{- $peerAuth := trim (toString ($c.peerAuth | default "auto")) }}
{{- if not (has $peerAuth (list "auto" "hmac" "oidc")) }}
{{- fail (printf "conduit.peerAuth is %s; it must be \"auto\", \"hmac\" or \"oidc\"." (include "scion-hub.diagValue" $peerAuth)) }}
{{- end }}
{{- $relayOn := eq (include "scion-hub.relayEnabled" .) "true" }}
{{- $dbMap := .Values.database | default (dict) }}
{{- $rawDriver := index $dbMap "driver" }}
{{- if and (or (and (eq $relayMode "external") (not .Values.config.existingSecret)) $relayOn) (ne (toString ($rawDriver | default "")) "postgres") }}
{{- $rMap := .Values.relay | default (dict) }}
{{- $rEnabledRaw := ternary "auto" (index $rMap "enabled") (eq (toString (index $rMap "enabled")) "<nil>") }}
{{- fail (printf "conduit.relayMode is %s (relay.enabled is %s) with database.driver %s, which is unsupported: external Conduit Relay requires a shared PostgreSQL database across Hub and Relay pods (relay_instances, hub_settings, and Postgres LISTEN/NOTIFY revocations), whereas SQLite is an isolated per-pod file on emptyDir. Set database.driver: postgres (with cloudsql.enabled: true or database.existingSecret, and storage.provider: gcs or s3), or keep conduit.relayMode: in_process with relay.enabled: auto/false." (include "scion-hub.diagValue" $relayMode) (include "scion-hub.diagValue" $rEnabledRaw) (include "scion-hub.diagValue" $rawDriver)) }}
{{- end }}
{{- if and (eq $relayMode "external") (not .Values.config.existingSecret) }}
{{- if eq $peerAuth "auto" }}
{{- $peerAuth = "hmac" }}
{{- else if eq $peerAuth "oidc" }}
{{- $extraIngress := trim (toString (dig "server" "hub" "conduit" "ingress" "proxy" (.Values.config.extra | default (dict)))) }}
{{- if eq $extraIngress "proxy" }}
{{- fail "conduit.relayMode is external and conduit.peerAuth is \"oidc\", which leaves the hub's proxy ingress disabled at startup (cause ingress_requires_hmac). Set conduit.peerAuth: \"hmac\" (or leave it at \"auto\", which resolves to \"hmac\" in external mode)." }}
{{- end }}
{{- end }}
{{- end }}
{{- $rawPeerSecret := toString ($c.peerSecret | default "") }}
{{- $normPeerSecret := trimSuffix "\n" $rawPeerSecret }}
{{- $existingPeer := trim (toString ($c.existingPeerSecret | default "")) }}
{{- $existingPeerKey := trim (toString ($c.existingPeerSecretKey | default "")) }}
{{- $peerCsi := $c.peerSecretCsi | default (dict) }}
{{- $peerCsiOn := eq (toString ($peerCsi.enabled | default false)) "true" }}
{{- $peerCsiSecret := trim (toString ($peerCsi.secret | default "")) }}
{{- $peerCsiSecretName := trim (toString ($peerCsi.secretName | default "")) }}
{{- $smResRe := "^projects/[^/\\s]+/secrets/[^/\\s]+/versions/[^/\\s]+$" }}
{{- $k8sNameRe := "^[a-z0-9]([-a-z0-9.]*[a-z0-9])?$" }}
{{- if and (ne $rawPeerSecret "") $existingPeer }}
{{- fail "conduit.peerSecret and conduit.existingPeerSecret are both set. Set one or the other: conduit.existingPeerSecret to reference a Secret you manage, or conduit.peerSecret to render it into the settings Secret." }}
{{- end }}
{{- if and $peerCsiOn (or (ne $rawPeerSecret "") $existingPeer) }}
{{- fail "conduit.peerSecretCsi.enabled is mutually exclusive with conduit.existingPeerSecret and conduit.peerSecret." }}
{{- end }}
{{- if $peerCsiOn }}
{{- if or (not $peerCsiSecret) (not (regexMatch $smResRe $peerCsiSecret)) }}
{{- fail (printf "conduit.peerSecretCsi.secret is %s; it is required in CSI mode and must match projects/<project>/secrets/<id>/versions/<version>." (include "scion-hub.diagValue" $peerCsiSecret)) }}
{{- end }}
{{- if and $peerCsiSecretName (not (regexMatch $k8sNameRe $peerCsiSecretName)) }}
{{- fail (printf "conduit.peerSecretCsi.secretName is %s; it must be a Kubernetes Secret name (lower-case letters, digits, '-' and '.')." (include "scion-hub.diagValue" $peerCsiSecretName)) }}
{{- end }}
{{- if not $peerCsiSecretName }}
{{- $base := include "scion-hub.fullname" . }}
{{- $cand := printf "%s-conduit-peer" $base }}
{{- if le (len $cand) 63 }}
{{- $peerCsiSecretName = $cand }}
{{- else }}
{{- $digest := sha256sum $cand | trunc 8 }}
{{- $peerCsiSecretName = printf "%s-%s-conduit-peer" ($base | trunc 40 | trimSuffix "-") $digest }}
{{- end }}
{{- end }}
{{- $existingPeer = $peerCsiSecretName }}
{{- else }}
{{- if or $peerCsiSecret $peerCsiSecretName }}
{{- fail "conduit.peerSecretCsi.secret/secretName may only be set when conduit.peerSecretCsi.enabled is true." }}
{{- end }}
{{- end }}
{{- if and $existingPeerKey (not $existingPeer) }}
{{- fail "conduit.existingPeerSecretKey is set but conduit.existingPeerSecret is not. Set conduit.existingPeerSecret too, or remove conduit.existingPeerSecretKey." }}
{{- end }}
{{- if and $existingPeer (not (regexMatch $k8sNameRe $existingPeer)) }}
{{- fail (printf "conduit.existingPeerSecret is %s; it must be a Kubernetes Secret name (lower-case letters, digits, '-' and '.')." (include "scion-hub.diagValue" $existingPeer)) }}
{{- end }}
{{- if and $existingPeerKey (not (regexMatch "^[-._a-zA-Z0-9]+$" $existingPeerKey)) }}
{{- fail (printf "conduit.existingPeerSecretKey is %s; it must be a Secret data key such as SCION_SERVER_HUB_CONDUIT_PEERSECRET." (include "scion-hub.diagValue" $existingPeerKey)) }}
{{- end }}
{{- if and (ne $rawPeerSecret "") (eq $normPeerSecret "") }}
{{- fail "conduit.peerSecret contains only a newline, which normalizes to unset; provide a secret of at least 32 octets." }}
{{- end }}
{{- if ne $normPeerSecret "" }}
{{- if lt (len $normPeerSecret) 32 }}
{{- fail "conduit.peerSecret is shorter than 32 octets; server.hub.conduit.peer_secret requires at least 32 octets with at least 16 distinct octets." }}
{{- end }}
{{- $seenChars := dict }}
{{- range $ch := splitList "" $normPeerSecret }}
{{- if ne $ch "" }}{{- $_ := set $seenChars $ch true }}{{- end }}
{{- end }}
{{- if lt (len $seenChars) 16 }}
{{- fail "conduit.peerSecret has fewer than 16 distinct characters; server.hub.conduit.peer_secret requires at least 16 distinct octets." }}
{{- end }}
{{- $inlineSession := trimSuffix "\n" (toString ((.Values.auth | default (dict)).sessionSecret | default "")) }}
{{- if and $inlineSession (eq $normPeerSecret $inlineSession) }}
{{- fail "conduit.peerSecret must differ from auth.sessionSecret: the hub refuses a relay-peer secret equal to its session secret." }}
{{- end }}
{{- end }}
{{- if and (or (and (eq $relayMode "external") (not .Values.config.existingSecret)) $relayOn) (eq $normPeerSecret "") (not $existingPeer) }}
{{- fail "conduit.relayMode is external (or relay is enabled), which requires a shared relay-peer secret: set conduit.existingPeerSecret (preferred), conduit.peerSecretCsi.enabled, or conduit.peerSecret." }}
{{- end }}
{{- $out := dict
    "relayMode" $relayMode
    "peerAuth" $peerAuth
    "peerSecret" $normPeerSecret
    "existingPeerSecret" $existingPeer
    "existingPeerSecretKey" (default "SCION_SERVER_HUB_CONDUIT_PEERSECRET" $existingPeerKey)
    "peerSecretCsiEnabled" $peerCsiOn }}
{{- toYaml $out }}
{{- end }}

{{/*
Name of the internal ClusterIP Service exposing the Hub pods' relay-tls port
(9443) so separate relay pods can reach server.relay.hub_internal_url.
NOTE: Service/<fullname>-relay selects HUB pods (scion-hub.selectorLabels), NOT
relay pods — that name is fixed by the pre-existing default
conduit.internalTls.serverName (<fullname>-relay.<namespace>.svc) for every
release whose fullname <= 57 chars. Separate relay workload objects
(Deployment/<fullname>-relay, PodDisruptionBudget/<fullname>-relay) share the
base name in their own API groups/kinds, carry distinct selector labels
(scion-hub.relaySelectorLabels: app.kubernetes.io/name = scion-hub-relay), and
have no Service in front of them (Hubs dial relay pods directly by pod IP from
relay_instances).
*/}}
{{- define "scion-hub.relayServiceName" -}}
{{- $base := include "scion-hub.fullname" . }}
{{- $cand := printf "%s-relay" $base }}
{{- if le (len $cand) 63 -}}
{{- $cand -}}
{{- else -}}
{{- $digest := sha256sum $cand | trunc 10 -}}
{{- printf "%s-%s-relay" ($base | trunc 46 | trimSuffix "-") $digest -}}
{{- end -}}
{{- end }}

{{/*
Base resource name for separate Conduit Relay workload objects (Deployment,
PodDisruptionBudget, ServiceAccount, and the -settings Secret suffix). Shares
the <fullname>-relay stem with Service/<fullname>-relay across distinct resource
kinds; relay workloads always select scion-hub.relaySelectorLabels, never Hub
pods.
*/}}
{{- define "scion-hub.relayFullname" -}}
{{- include "scion-hub.relayServiceName" . -}}
{{- end }}

{{/* Selector labels for separate Conduit Relay pods (distinct from Hub pods!). */}}
{{- define "scion-hub.relaySelectorLabels" -}}
app.kubernetes.io/name: {{ include "scion-hub.name" . }}-relay
app.kubernetes.io/instance: {{ .Release.Name }}
{{- end }}

{{/* Standard labels for separate Conduit Relay objects. */}}
{{- define "scion-hub.relayLabels" -}}
helm.sh/chart: {{ include "scion-hub.chart" . }}
{{ include "scion-hub.relaySelectorLabels" . }}
{{- if .Chart.AppVersion }}
app.kubernetes.io/version: {{ .Chart.AppVersion | quote }}
{{- end }}
app.kubernetes.io/component: relay
app.kubernetes.io/managed-by: {{ .Release.Service }}
{{- end }}

{{/* ServiceAccount name for separate Conduit Relay pods. */}}
{{- define "scion-hub.relayServiceAccountName" -}}
{{- $sa := (.Values.relay | default (dict)).serviceAccount | default (dict) }}
{{- if $sa.create -}}
{{- default (include "scion-hub.relayFullname" .) $sa.name -}}
{{- else -}}
{{- default "default" $sa.name -}}
{{- end -}}
{{- end }}

{{/* Secret name holding the rendered settings.yaml for --role relay pods. */}}
{{- define "scion-hub.relaySettingsSecretName" -}}
{{- printf "%s-settings" (include "scion-hub.relayFullname" .) -}}
{{- end }}

{{/*
CLI arguments for `scion server start --role relay`.
--role relay rejects --enable-hub, --enable-runtime-broker, --enable-web, and
--keyring-file*; it listens on --host / --port (server.hub.host / port).
*/}}
{{- define "scion-hub.relayArgs" -}}
{{- $r := .Values.relay | default (dict) }}
{{- $port := int ($r.port | default 8080) }}
{{- $args := list
    "server" "start"
    "--foreground"
    "--hosted"
    "--role" "relay"
    "--host" "0.0.0.0"
    "--port" (printf "%d" $port)
    "--global" }}
{{- $reserved := list
    "foreground" "hosted" "production" "role" "host" "port" "global"
    "config" "c" "project" "g" "profile"
    "enable-hub" "enable-runtime-broker" "enable-web" "web-port" "auto-provide"
    "session-secret" "dev-auth" "auth-token" "test-mode"
    "keyring-file" "keyring-file-allow-world-readable"
    "internal-listen" "internal-advertise"
    "internal-tls-cert-file" "internal-tls-key-file" "internal-tls-ca-file" "internal-tls-server-name" }}
{{- range $raw := ($r.args | default (list)) }}
{{- $s := toString $raw }}
{{- if ne (trim $s) $s }}
{{- fail (printf "relay.args entry %s has leading or trailing whitespace." (include "scion-hub.diagValue" $s)) }}
{{- end }}
{{- if hasPrefix "-" $s }}
{{- $trimmed := regexReplaceAll "^--?" $s "" }}
{{- $flag := lower (index (splitList "=" $trimmed) 0) }}
{{- if has $flag $reserved }}
{{- fail (printf "relay.args may not set --%s: that flag is owned by the chart or invalid on --role relay." $flag) }}
{{- end }}
{{- include "scion-hub.assertNoCredentialName" (dict "name" $flag "source" (printf "relay.args flag --%s: the name" $flag)) }}
{{- end }}
{{- include "scion-hub.assertNoCredential" (dict "value" $s "source" "relay.args entry") }}
{{- $args = append $args $s }}
{{- end }}
{{- range $a := $args }}
- {{ $a | quote }}
{{- end }}
{{- end }}

{{/* Environment-variable guard for relay.extraEnv. */}}
{{- define "scion-hub.assertRelayExtraEnv" -}}
{{- $r := .Values.relay | default (dict) }}
{{- $shadowable := list "HOME" "SCION_SERVER_HUB_CONDUIT_PEERSECRET" }}
{{- range $entry := ($r.extraEnv | default (list)) }}
{{- $name := toString (dig "name" "" $entry) }}
{{- if or (regexMatch "^SCION_SERVER_(DATABASE|OIDC|OIDCLOGIN|SECRETS|RELAY)_" (upper $name)) (and (hasPrefix "SCION_SERVER_HUB_CONDUIT_" (upper $name)) (ne (upper $name) "SCION_SERVER_HUB_CONDUIT_SHUTDOWNGRACE")) }}
{{- fail (printf "relay.extraEnv may not set %s: configure relay database, conduit and server.relay settings through the chart values instead." $name) }}
{{- end }}
{{- if has (upper $name) (list "SCION_SERVER_SESSION_SECRET" "SESSION_SECRET" "K_SERVICE") }}
{{- fail (printf "relay.extraEnv may not set %s: --role relay must never carry the hub session secret or K_SERVICE on Kubernetes." $name) }}
{{- end }}
{{- if has $name $shadowable }}
{{- fail (printf "relay.extraEnv may not set %s: the chart manages that environment variable on the relay container." $name) }}
{{- end }}
{{- if hasKey $entry "value" }}
{{- include "scion-hub.assertNoCredentialName" (dict "name" (replace "_" "-" $name) "source" (printf "relay.extraEnv entry %s: the name" $name)) }}
{{- include "scion-hub.assertNoCredential" (dict "value" (dig "value" "" $entry) "source" (printf "relay.extraEnv value of %s" $name)) }}
{{- end }}
{{- end }}
{{- end }}

{{/* Effective database auth mode ("iam" or "password") for relay pods under postgres. */}}
{{- define "scion-hub.relayDatabaseAuth" -}}
{{- $rDb := ((.Values.relay | default (dict)).database | default (dict)) }}
{{- $auth := trim (toString ($rDb.auth | default "")) }}
{{- if $auth -}}
{{- $auth -}}
{{- else -}}
{{- trim (toString (.Values.database.auth | default "")) -}}
{{- end -}}
{{- end }}

{{/* Effective Postgres database user for relay pods. */}}
{{- define "scion-hub.relayDatabaseUser" -}}
{{- $r := .Values.relay | default (dict) }}
{{- $rDb := $r.database | default (dict) }}
{{- $rUser := trim (toString ($rDb.user | default "")) }}
{{- $auth := include "scion-hub.relayDatabaseAuth" . }}
{{- if $rUser -}}
{{- $rUser -}}
{{- else if eq $auth "iam" -}}
{{- $rGsa := trim (toString (($r.serviceAccount | default (dict)).gcpServiceAccount | default "")) }}
{{- if $rGsa -}}
{{- trimSuffix ".gserviceaccount.com" $rGsa -}}
{{- else -}}
{{- include "scion-hub.databaseUser" . -}}
{{- end -}}
{{- else -}}
{{- include "scion-hub.databaseUser" . -}}
{{- end -}}
{{- end }}

{{/*
Validates relay.database.existingSecret / existingSecretKey for inline --role
relay pods under non-Cloud-SQL Postgres (cloudsql.enabled: false). When unset,
inherits database.existingSecret when database.driver is postgres and
cloudsql.enabled is false. Returns a YAML map {name, key} or empty.
*/}}
{{- define "scion-hub.relayDatabaseExternalSecret" -}}
{{- $rDb := ((.Values.relay | default (dict)).database | default (dict)) }}
{{- $rSecret := toString ($rDb.existingSecret | default "") }}
{{- $rKey := toString ($rDb.existingSecretKey | default "") }}
{{- $k8sNameRe := "^[a-z0-9]([-a-z0-9]*[a-z0-9])?(\\.[a-z0-9]([-a-z0-9]*[a-z0-9])?)*$" }}
{{- if and $rKey (not $rSecret) }}
{{- fail "relay.database.existingSecretKey is set but relay.database.existingSecret is not. Set relay.database.existingSecret too, or remove relay.database.existingSecretKey." }}
{{- end }}
{{- if $rSecret }}
{{- if or (gt (len $rSecret) 253) (not (regexMatch $k8sNameRe $rSecret)) }}
{{- fail (printf "relay.database.existingSecret is %s; it must be a Kubernetes Secret name (RFC 1123 subdomain: lower-case letters, digits, '-' and '.', max 253 chars)." (include "scion-hub.diagValue" $rSecret)) }}
{{- end }}
{{- if and $rKey (or (gt (len $rKey) 253) (eq $rKey ".") (eq $rKey "..") (not (regexMatch "^[-._a-zA-Z0-9]+$" $rKey))) }}
{{- fail (printf "relay.database.existingSecretKey is %s; it must be a Secret data key such as SCION_SERVER_DATABASE_URL (max 253 chars, not '.' or '..')." (include "scion-hub.diagValue" $rKey)) }}
{{- end }}
{{- if .Values.cloudsql.enabled }}
{{- fail "relay.database.existingSecret and cloudsql.enabled are mutually exclusive. Set cloudsql.enabled: false for external/in-cluster PostgreSQL, or remove relay.database.existingSecret when using the Cloud SQL Auth Proxy." }}
{{- end }}
{{- if ne (toString (.Values.database.driver | default "")) "postgres" }}
{{- fail (printf "relay.database.existingSecret is set while database.driver is %s; set database.driver: postgres (with cloudsql.enabled: false) or remove relay.database.existingSecret." (include "scion-hub.diagValue" .Values.database.driver)) }}
{{- end }}
{{- $colliding := list }}
{{- if trim (toString (.Values.cloudsql.instanceConnectionName | default "")) }}{{- $colliding = append $colliding "cloudsql.instanceConnectionName" }}{{- end }}
{{- if trim (toString ($rDb.auth | default "")) }}{{- $colliding = append $colliding "relay.database.auth" }}{{- end }}
{{- if trim (toString ($rDb.user | default "")) }}{{- $colliding = append $colliding "relay.database.user" }}{{- end }}
{{- if toString ($rDb.password | default "") }}{{- $colliding = append $colliding "relay.database.password" }}{{- end }}
{{- if $colliding }}
{{- fail (printf "relay.database.existingSecret is set together with Cloud SQL relay DSN fields (%s). Under relay.database.existingSecret the relay PostgreSQL DSN comes from that Secret via SCION_SERVER_DATABASE_URL, so those fields would be silently discarded." (join ", " $colliding)) }}
{{- end }}
{{- toYaml (dict "name" $rSecret "key" (default "SCION_SERVER_DATABASE_URL" $rKey)) }}
{{- else if and (eq (toString (.Values.database.driver | default "")) "postgres") (not .Values.cloudsql.enabled) }}
{{- $inherited := include "scion-hub.databaseExternalSecret" . }}
{{- if $inherited }}
{{- $colliding := list }}
{{- if trim (toString ($rDb.auth | default "")) }}{{- $colliding = append $colliding "relay.database.auth" }}{{- end }}
{{- if trim (toString ($rDb.user | default "")) }}{{- $colliding = append $colliding "relay.database.user" }}{{- end }}
{{- if toString ($rDb.password | default "") }}{{- $colliding = append $colliding "relay.database.password" }}{{- end }}
{{- if $colliding }}
{{- fail (printf "database.existingSecret is set together with Cloud SQL relay DSN fields (%s). Under database.existingSecret the relay PostgreSQL DSN is inherited from that Secret via SCION_SERVER_DATABASE_URL (or override with relay.database.existingSecret), so those fields would be silently discarded." (join ", " $colliding)) }}
{{- end }}
{{- $inherited }}
{{- end }}
{{- end }}
{{- end }}

{{/* Derived server.database.url for --role relay pods under postgres. */}}
{{- define "scion-hub.relayDatabaseUrl" -}}
{{- if not .Values.cloudsql.enabled -}}
{{- fail "database.driver is postgres on relay pods with cloudsql.enabled: false, which requires database.existingSecret or relay.database.existingSecret (or set cloudsql.enabled: true)." -}}
{{- end -}}
{{- $auth := include "scion-hub.relayDatabaseAuth" . -}}
{{- if not (has $auth (list "iam" "password")) -}}
{{- fail (printf "relay database authentication mode is %s; set relay.database.auth or database.auth to \"iam\" or \"password\"." (include "scion-hub.diagValue" $auth)) -}}
{{- end -}}
{{- $rDb := ((.Values.relay | default (dict)).database | default (dict)) -}}
{{- $rPw := toString ($rDb.password | default "") -}}
{{- if and (eq $auth "iam") $rPw -}}
{{- fail "relay.database.password is set while effective relay database auth is iam; remove relay.database.password or set relay.database.auth: password." -}}
{{- end -}}
{{- $user := include "scion-hub.relayDatabaseUser" . | include "scion-hub.pctEncodeUserinfo" -}}
{{- $cred := $user -}}
{{- if eq $auth "password" -}}
{{- $pw := ternary $rPw (toString (.Values.database.password | default "")) (ne $rPw "") -}}
{{- if not $pw -}}
{{- fail "relay database authentication is password, which requires relay.database.password or database.password." -}}
{{- end -}}
{{- $cred = printf "%s:%s" $user (include "scion-hub.pctEncodeUserinfo" $pw) -}}
{{- end -}}
{{- printf "postgres://%s@127.0.0.1:%d/%s?sslmode=disable" $cred (int .Values.cloudsql.port) .Values.database.name -}}
{{- end }}

{{/* Cloud SQL Auth Proxy sidecar container for --role relay pods. */}}
{{- define "scion-hub.relayCloudsqlProxyContainer" -}}
{{- $cs := .Values.cloudsql -}}
{{- $auth := include "scion-hub.relayDatabaseAuth" . -}}
{{- $args := list
    "--structured-logs"
    (printf "--port=%d" (int $cs.port))
    "--health-check"
    "--http-address=0.0.0.0"
    (printf "--http-port=%d" (int $cs.healthCheckPort)) -}}
{{- if eq $auth "iam" -}}
{{- $args = append $args "--auto-iam-authn" -}}
{{- end -}}
{{- if $cs.privateIp -}}
{{- $args = append $args "--private-ip" -}}
{{- end -}}
{{- $args = append $args $cs.instanceConnectionName -}}
{{- range $a := $args -}}
{{- include "scion-hub.assertNoCredential" (dict "value" $a "source" "relay cloud-sql-proxy argument") -}}
{{- end -}}
- name: cloud-sql-proxy
  image: {{ include "scion-hub.cloudsqlProxyImage" . | quote }}
  imagePullPolicy: {{ $cs.image.pullPolicy }}
  args:
    {{- range $a := $args }}
    - {{ $a | quote }}
    {{- end }}
  startupProbe:
    httpGet:
      path: /startup
      port: {{ int $cs.healthCheckPort }}
    periodSeconds: 1
    failureThreshold: 60
    timeoutSeconds: 5
  readinessProbe:
    httpGet:
      path: /readiness
      port: {{ int $cs.healthCheckPort }}
    periodSeconds: 10
    failureThreshold: 3
    timeoutSeconds: 5
  securityContext:
    {{- include "scion-hub.nonRootSecurityContext" . | nindent 4 }}
    allowPrivilegeEscalation: false
    readOnlyRootFilesystem: true
    capabilities:
      drop:
        - ALL
  {{- with $cs.resources }}
  resources:
    {{- toYaml . | nindent 4 }}
  {{- end }}
{{- end }}

{{/* Port-collision check inside the relay pod's network namespace. */}}
{{- define "scion-hub.assertRelayPorts" -}}
{{- $r := .Values.relay | default (dict) }}
{{- $relayPort := int ($r.port | default 8080) }}
{{- $relayTls := include "scion-hub.relayTls" . | fromYaml }}
{{- $seen := dict (printf "p%d" $relayPort) "relay.port" }}
{{- if $relayTls }}
{{- $tk := printf "p%d" (int $relayTls.port) }}
{{- if hasKey $seen $tk }}
{{- fail (printf "port %d is claimed by both %s and conduit.internalTls.port inside the relay pod." (int $relayTls.port) (get $seen $tk)) }}
{{- end }}
{{- $_ := set $seen $tk "conduit.internalTls.port" }}
{{- end }}
{{- if .Values.cloudsql.enabled }}
{{- range $p := list
    (dict "n" (int .Values.cloudsql.port) "name" "cloudsql.port")
    (dict "n" (int .Values.cloudsql.healthCheckPort) "name" "cloudsql.healthCheckPort") }}
{{- $k := printf "p%d" $p.n }}
{{- if hasKey $seen $k }}
{{- fail (printf "port %d is claimed by both %s and %s inside the relay pod." $p.n (get $seen $k) $p.name) }}
{{- end }}
{{- $_ := set $seen $k $p.name }}
{{- end }}
{{- end }}
{{- end }}

{{/*
Rendered settings.yaml for --role relay pods (templates/relay-secret-settings.yaml).
Deliberately carries ONLY relay, conduit, trusted_proxies and database settings:
zero hub session secrets, OAuth credentials, GCS storage buckets, Secret Manager
settings, or Runtime Broker settings.
*/}}
{{- define "scion-hub.relaySettings" -}}
{{- $r := .Values.relay | default (dict) }}
{{- $rDb := $r.database | default (dict) }}
{{- $driver := .Values.database.driver }}
{{- $conduitCfg := include "scion-hub.conduitConfig" . | fromYaml }}
{{- $relayTls := include "scion-hub.relayTls" . | fromYaml }}
{{- if not $relayTls }}
{{- fail "separate Conduit Relay pods require conduit.internalTls (enabled with conduit.internalTls.existingSecret) so hub and relay pods authenticate and encrypt the internal hop." }}
{{- end }}
{{- $defaultHubInternal := printf "https://%s.%s.svc:%d" (include "scion-hub.relayServiceName" .) .Release.Namespace (int $relayTls.port) }}
{{- $hubInternalUrl := trim (toString ($r.hubInternalUrl | default "")) }}
{{- if not $hubInternalUrl }}{{- $hubInternalUrl = $defaultHubInternal }}{{- end }}
{{- if not (hasPrefix "https://" $hubInternalUrl) }}
{{- fail (printf "relay.hubInternalUrl is %s; the internal hop to the hub must use https://." (include "scion-hub.diagValue" $hubInternalUrl)) }}
{{- end }}
{{- include "scion-hub.assertNoCredential" (dict "value" $hubInternalUrl "source" "relay.hubInternalUrl") }}
{{- $publicUrl := trim (toString ($r.publicUrl | default "")) }}
{{- if not $publicUrl }}{{- $publicUrl = include "scion-hub.baseUrl" . }}{{- end }}
{{- if not (hasPrefix "https://" $publicUrl) }}
{{- fail (printf "relay.publicUrl is %s; server.relay.public_url must use https://." (include "scion-hub.diagValue" $publicUrl)) }}
{{- end }}
{{- include "scion-hub.assertNoCredential" (dict "value" $publicUrl "source" "relay.publicUrl") }}
{{- $conduitOut := dict
    "internal_listen" (printf "0.0.0.0:%d" (int $relayTls.port))
    "internal_tls_cert_file" (printf "%s/tls.crt" $relayTls.certDir)
    "internal_tls_key_file" (printf "%s/tls.key" $relayTls.certDir)
    "internal_tls_ca_file" (printf "%s/ca.crt" $relayTls.caDir)
    "internal_tls_server_name" $relayTls.serverName }}
{{- if ne (toString $conduitCfg.peerAuth) "auto" }}
{{- $conduitOut = set $conduitOut "peer_auth" $conduitCfg.peerAuth }}
{{- end }}
{{- if $conduitCfg.peerSecret }}
{{- $conduitOut = set $conduitOut "peer_secret" $conduitCfg.peerSecret }}
{{- end }}
{{- $hasRelayEnvShutdownGrace := false }}
{{- range $entry := ($r.extraEnv | default (list)) }}
{{- if and (eq (upper (toString (dig "name" "" $entry))) "SCION_SERVER_HUB_CONDUIT_SHUTDOWNGRACE") (or (dig "value" "" $entry) (dig "valueFrom" "" $entry)) }}
{{- $hasRelayEnvShutdownGrace = true }}
{{- end }}
{{- end }}
{{- if not $hasRelayEnvShutdownGrace }}
{{- $relayGraceSecs := int (default 45 $r.terminationGracePeriodSeconds) }}
{{- $relayPreStopSecs := int (include "scion-hub.relayPreStopSleepSeconds" .) }}
{{- $relayPostPreStop := sub $relayGraceSecs $relayPreStopSecs }}
{{- if lt $relayPostPreStop 16 }}
{{- $minRelayGrace := add $relayPreStopSecs 16 }}
{{- if gt $minRelayGrace $relayPreStopSecs }}
{{- fail (printf "relay.terminationGracePeriodSeconds (%d) must be >= relay.preStopSleepSeconds (%d) + 16 (%d) so --role relay (relayShutdownTimeout = shutdown_grace + 10s, with shutdown_grace >= 1s) retains at least a 5s margin before SIGKILL." $relayGraceSecs $relayPreStopSecs $minRelayGrace) }}
{{- else }}
{{- fail (printf "relay.terminationGracePeriodSeconds (%d) must be >= relay.preStopSleepSeconds (%d) + 16 so --role relay (relayShutdownTimeout = shutdown_grace + 10s, with shutdown_grace >= 1s) retains at least a 5s margin before SIGKILL." $relayGraceSecs $relayPreStopSecs) }}
{{- end }}
{{- end }}
{{- $conduitOut = set $conduitOut "shutdown_grace" (include "scion-hub.relayShutdownGrace" $relayPostPreStop) }}
{{- end }}
{{- $hubOut := dict
    "host" "0.0.0.0"
    "port" (int ($r.port | default 8080))
    "conduit" $conduitOut }}
{{- if include "scion-hub.effectiveHA" . }}
{{- $hubOut = set $hubOut "ha" true }}
{{- end }}
{{- $gcpProjectId := trim (toString (((.Values.secrets | default (dict)).gcpsm | default (dict)).projectId | default "")) }}
{{- if $gcpProjectId }}
{{- $hubOut = set $hubOut "gcp_project_id" $gcpProjectId }}
{{- end }}
{{- if ne (toString $driver) "postgres" }}
{{- fail (printf "database.driver is %s; separate Conduit Relay pods require database.driver: postgres so Hub and Relay pods share a PostgreSQL database (relay_instances, hub_settings, and Postgres LISTEN/NOTIFY revocations)." (include "scion-hub.diagValue" $driver)) }}
{{- end }}
{{- $database := dict
    "driver" $driver
    "max_open_conns" (int ($rDb.maxOpenConns | default 10))
    "max_idle_conns" (int ($rDb.maxIdleConns | default 5))
    "conn_max_lifetime" ($rDb.connMaxLifetime | default "30m")
    "conn_max_idle_time" ($rDb.connMaxIdleTime | default "5m") }}
{{- $relayExtDb := include "scion-hub.relayDatabaseExternalSecret" . | fromYaml }}
{{- if not $relayExtDb }}
{{- $database = set $database "url" (include "scion-hub.relayDatabaseUrl" .) }}
{{- end }}
{{- $trusted := list }}
{{- range $cidr := ($r.trustedProxies | default (list)) }}
{{- $cs := trim (toString $cidr) }}
{{- include "scion-hub.assertNoCredential" (dict "value" $cs "source" "relay.trustedProxies") }}
{{- $trusted = append $trusted $cs }}
{{- end }}
{{- $server := dict
    "mode" "hosted"
    "hub" $hubOut
    "relay" (dict "hub_internal_url" $hubInternalUrl "public_url" $publicUrl)
    "trusted_proxies" $trusted
    "database" $database }}
{{- $doc := dict "schema_version" "1" "server" $server }}
{{- toYaml $doc -}}
{{- end }}

{{/*
Credential-redacted SHA-256 checksum for relay-secret-settings.yaml, delegating
to scion-hub.settingsChecksum so both secrets share one redaction and backstop.
*/}}
{{- define "scion-hub.relaySettingsChecksum" -}}
{{- include "scion-hub.settingsChecksum" (dict "root" . "_settingsTemplate" "/relay-secret-settings.yaml") -}}
{{- end }}

{{/*
Resolve and validate preStopSleepSeconds (default 5, 0 disables the hook).
Explicit null deletes the key in Helm, so absent/nil falls back to 5 while an
explicit 0 is preserved. Refuses values < 0 or >= terminationGracePeriodSeconds
so the container always receives SIGTERM before SIGKILL.
*/}}
{{- define "scion-hub.resolvePreStopSleepSeconds" -}}
{{- $cfg := .cfg | default (dict) -}}
{{- $tgps := int .tgps -}}
{{- $prefix := .prefix -}}
{{- $raw := index $cfg "preStopSleepSeconds" -}}
{{- $secs := 5 -}}
{{- if and (hasKey $cfg "preStopSleepSeconds") (not (kindIs "invalid" $raw)) -}}
{{- if not (or (kindIs "int" $raw) (kindIs "int64" $raw) (kindIs "float64" $raw)) -}}
{{- fail (printf "%s.preStopSleepSeconds must be a non-negative integer." $prefix) -}}
{{- end -}}
{{- if ne (float64 (int $raw)) (float64 $raw) -}}
{{- fail (printf "%s.preStopSleepSeconds must be a non-negative integer." $prefix) -}}
{{- end -}}
{{- $secs = int $raw -}}
{{- end -}}
{{- if lt $secs 0 -}}
{{- fail (printf "%s.preStopSleepSeconds is %d; it must be >= 0." $prefix $secs) -}}
{{- end -}}
{{- if ge $secs $tgps -}}
{{- fail (printf "%s.preStopSleepSeconds (%d) must be strictly less than %s.terminationGracePeriodSeconds (%d) so the container receives SIGTERM before SIGKILL." $prefix $secs $prefix $tgps) -}}
{{- end -}}
{{- $secs -}}
{{- end }}

{{- define "scion-hub.hubPreStopSleepSeconds" -}}
{{- $tgps := int (default 45 .Values.hub.terminationGracePeriodSeconds) -}}
{{- include "scion-hub.resolvePreStopSleepSeconds" (dict "cfg" (.Values.hub | default dict) "tgps" $tgps "prefix" "hub") -}}
{{- end }}

{{- define "scion-hub.relayPreStopSleepSeconds" -}}
{{- $r := .Values.relay | default dict -}}
{{- $tgps := int (default 45 $r.terminationGracePeriodSeconds) -}}
{{- include "scion-hub.resolvePreStopSleepSeconds" (dict "cfg" $r "tgps" $tgps "prefix" "relay") -}}
{{- end }}

{{/*
Compute server.hub.conduit.shutdown_grace from the post-preStop shutdown window
(terminationGracePeriodSeconds - preStopSleepSeconds).

server-config.md documents setting shutdown_grace below the Kubernetes/systemd
stop timeout with a 10-second margin (for example "20s" for a 30-second stop
timeout), and --role relay adds relayShutdownPad (10s) to shutdown_grace for
its total shutdown timeout (cmd/server_relay.go). At the chart's default
terminationGracePeriodSeconds of 45 and preStopSleepSeconds of 5, the
post-preStop window is 40s and this renders "30s".

When the post-preStop window is 10 or smaller, subtracting 10 would yield
<= 0s, which the hub refuses at startup (shutdown_grace must be greater than 0).
Clamping to 1s preserves a valid positive whole-process shutdown budget that
still fits inside terminationGracePeriodSeconds (schema minimum is 1).
*/}}
{{- define "scion-hub.shutdownGrace" -}}
{{- $grace := int . -}}
{{- $margin := 10 -}}
{{- $budget := max 1 (sub $grace $margin) -}}
{{- printf "%ds" $budget -}}
{{- end }}

{{/*
Compute server.hub.conduit.shutdown_grace for inline --role relay pods from
the post-preStop shutdown window (terminationGracePeriodSeconds - preStopSleepSeconds).
cmd/server_relay.go sets relayShutdownTimeout = shutdown_grace + 10s, so
subtracting 15s from the remaining window leaves at least a 5s margin before
kubelet sends SIGKILL (25s at defaults TGPS = 45, preStopSleepSeconds = 5).
Callers enforce (TGPS - preStop) >= 16 so the budget is always >= 1s without
violating the 5s margin.
*/}}
{{- define "scion-hub.relayShutdownGrace" -}}
{{- $grace := int . -}}
{{- $margin := 15 -}}
{{- $budget := max 1 (sub $grace $margin) -}}
{{- printf "%ds" $budget -}}
{{- end }}
