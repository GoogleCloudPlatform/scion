// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//     http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package authz

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/authz/accessconstraint"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/dryrun"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubdeps"
	principal2 "github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// AuthzRequest carries both the acting principal and the credential caveats.
type AuthzRequest struct {
	Principal  authzkernel.PrincipalContext
	Credential principal2.CredentialContext
	Resource   authzkernel.Resource
	Action     authzkernel.Action
	Permission string // Canonical permission ID (e.g., "hub.settings.read"); when set, role binding evaluation uses this instead of Resource+Action.
	Explain    bool   // When true, collect step-by-step trace in Decision

	// TargetEvidence is the collection-level classification the bearer
	// gate (step 1) uses to resolve the target scope of a request that
	// names no existing resource instance. Trusted server-side operation
	// code constructs it; it is never taken from a client-supplied field.
	// The zero value classifies the request from Resource alone. Evidence
	// with IsCollectionLevel set must name the permission this request
	// evaluates; the gate denies evidence that names any other permission.
	// It is read only by the bearer gate and grants nothing by itself.
	TargetEvidence TargetScopeEvidence

	// Actor and Purpose describe who initiated the operation and why, when
	// that differs from Principal (for example a delivery performed for a
	// target agent). They are recorded on every decision (and in its
	// provenance when present) for audit and never contribute to the
	// decision.
	Actor   *DecisionActor
	Purpose string

	// bearerRun carries the bearer gate's request-scoped memo and outcome
	// for EvaluateBearerCeiling. It is set only by in-package callers,
	// grants nothing, and callers of Decide leave it nil.
	bearerRun *bearerGateRun

	// UserSecretChain carries a user-scope secret chain verdict the caller
	// already computed for the principal (the runtime read), so step 10
	// does not compute it again. It is set only through WithUserSecretChain
	// (pinned by authz_internal_setters_guard_test.go) and grants nothing;
	// step 10 ignores it unless it names the principal.
	userSecretChain *PrecomputedUserSecretChain

	// AlwaysAudit forces Decide's single audit exit to emit a decision audit
	// record for this request regardless of the allow-sampling rate
	// (AuthzService.DecisionAuditSampleRate). Deny decisions are always
	// audited already; this exists for callers that know in advance they
	// need an allow decision audited unconditionally too. See also
	// Decision.AlwaysAudit, its counterpart for a branch inside decide's
	// body that only learns this partway through evaluation. It never
	// changes the authorization result.
	AlwaysAudit bool

	// ListRow marks an agent read decided to choose the rows of an agent
	// list (AuthorizeListReadBatch). It changes only the UAT ceiling check
	// for agent.read (see ListRowReadCeiling); every other stage of the
	// decision runs unchanged.
	ListRow bool
}

// WithUserSecretChain returns a copy of r carrying a precomputed user-scope
// secret chain verdict. Non-test callers are pinned by
// authz_internal_setters_guard_test.go.
func (r AuthzRequest) WithUserSecretChain(chain *PrecomputedUserSecretChain) AuthzRequest {
	r.userSecretChain = chain
	return r
}

// ListRowReadCeiling returns ceiling widened with agent.read when request
// is an agent-list row read and the token's scopes allow listing that
// agent: agent.list, or project.read on a token bound to the agent's
// project (ptone/scion#3346). Otherwise it returns ceiling unchanged. Only
// the token-scope part of the decision changes; bindings, relationships,
// constraints and the project access check still decide every row.
func ListRowReadCeiling(request AuthzRequest, permissionID string, boundary *principal2.TokenBoundary, ceiling permissions.FrozenPermissionCeiling) permissions.FrozenPermissionCeiling {
	if !request.ListRow || request.Action != authzkernel.ActionRead || request.Resource.Type != "agent" ||
		permissionID != "agent.read" || ceiling.Allows("agent.read") {
		return ceiling
	}
	projectBound := boundary != nil && boundary.Kind == principal2.BoundaryKindProject &&
		boundary.ProjectID != "" && boundary.ProjectID == request.Resource.ParentID
	listScope := ceiling.Allows("agent.list") || (projectBound && ceiling.Allows("project.read"))
	if !listScope {
		return ceiling
	}
	ceiling.PermissionIDs = append(append([]string{}, ceiling.PermissionIDs...), "agent.read")
	return ceiling
}

// ListRowReadReasonMarker is appended to the Reason of an allowed
// decision that passed the UAT ceiling only through ListRowReadCeiling,
// so the audit record shows that agent.read was allowed as an agent-list
// row read. It is a fixed string and carries no token or ceiling value.
const ListRowReadReasonMarker = "agent-list row read"

// listRowReadWidened reports whether ListRowReadCeiling adds agent.read
// to ceiling for request.
func listRowReadWidened(request AuthzRequest, permissionID string, boundary *principal2.TokenBoundary, ceiling permissions.FrozenPermissionCeiling) bool {
	return !ceiling.Allows("agent.read") &&
		ListRowReadCeiling(request, permissionID, boundary, ceiling).Allows("agent.read")
}

// DecisionActor identifies the initiator of an operation. Audit-only.
type DecisionActor struct {
	Kind authzkernel.PrincipalKind `json:"kind,omitempty"`
	ID   string                    `json:"id"`
}

// AuthzRequestFromContextWith builds a request from authentication middleware
// context using the provided callers and classifier seams. A nil callers seam
// yields a nil identity; a nil classifier seam classifies only principal-owned
// and authz-owned types (fail closed for hub-owned types).
func AuthzRequestFromContextWith(ctx context.Context, callers hubdeps.Callers, cls hubdeps.IdentityClassifier, resource authzkernel.Resource, action authzkernel.Action) AuthzRequest {
	var identity principal2.Identity
	if callers != nil {
		identity = callers.Identity(ctx)
	}
	credential := principal2.GetCredentialContextFromContext(ctx)
	if credential.Kind == "" {
		credential = ClassifyCredential(identity, cls)
	}
	return AuthzRequest{
		Principal:  ClassifyPrincipal(identity, cls),
		Credential: credential,
		Resource:   resource,
		Action:     action,
	}
}

// DecisionStep represents a single step in the authorization explain trace.
type DecisionStep struct {
	Step   string `json:"step"`
	Detail string `json:"detail"`
}

// Decision represents the result of an authorization check.
type Decision struct {
	Allowed        bool   // Whether access is allowed
	Reason         string // Human-readable explanation
	BindingID      string // ID of the matched role binding (if any)
	RoleName       string // Name of the matched role (if any)
	Scope          string // Scope level that decided (hub, project, resource)
	MatchedGrant   string // Audit-ready matched grant identifier
	MatchedPolicy  string // Audit-ready matched policy identifier
	PrincipalKind  authzkernel.PrincipalKind
	PrincipalID    string
	CredentialID   string
	CredentialType string
	CredentialKind string
	ExplainTrace   []DecisionStep `json:"explainTrace,omitempty"`

	// principalDecorated is set by DecorateDecision, the single function that
	// derives PrincipalID from the principal Decide evaluated. It is
	// unexported and untagged so it carries no wire representation.
	// BuildDecisionAuditRecord reads it to tell an empty derived PrincipalID
	// apart from a Decision DecorateDecision never touched, instead of
	// treating an empty string as "derivation ran and found nothing" in both
	// cases.
	principalDecorated bool

	// Actor and Purpose echo AuthzRequest.Actor/Purpose on every decision.
	// Audit-only: they never contribute to Allowed.
	Actor   *DecisionActor `json:"actor,omitempty"`
	Purpose string         `json:"purpose,omitempty"`

	// DeniedBy names the pipeline stage that produced a deny, as a stable
	// snake_case value. It is empty on allow and on a deny that is not
	// attributed to a named stage. Reason is independent of it.
	DeniedBy DeniedBy `json:"deniedBy,omitempty"`

	// PermissionID is the caller-supplied AuthzRequest.Permission, recorded
	// only when it is a canonical ID present in the permissions registry.
	// It is never derived from Resource/Action, and never an unregistered
	// string: an unset or unrecognized Permission leaves this empty. See
	// AuditPermissionID, the single function that computes it.
	PermissionID string `json:"permissionId,omitempty"`

	// AlwaysAudit forces Decide's single audit exit to emit a decision audit
	// record for this decision regardless of the allow-sampling rate, the
	// same as AuthzRequest.AlwaysAudit — but settable from inside decide's
	// body, for a branch that determines only partway through evaluation
	// that this decision must not be sampled away (for example a delegated-
	// agent branch routed on identity kind after principal/credential
	// derivation, which the caller building AuthzRequest cannot know to flag
	// in advance). The single audit exit ORs this with the request-level
	// flag. Authorization-neutral: it never changes Allowed or Reason.
	AlwaysAudit bool `json:"-"`

	// parentProof is the parent authority a resource parent ceiling
	// checked at step 10 (authz_resource_parent_ceiling.go), set on allow
	// and on deny as far as known, and nil when the permission has no
	// parent ceiling. Unexported and untagged: a caller in this package
	// reads it to compose a check that depends on the recorded source (the
	// GCP token mint's actAs check). It never changes Allowed.
	parentProof *ParentProof

	// DenyCause classifies certain deny decisions structurally, so callers
	// can react to *why* access was denied without parsing or matching
	// substrings of Reason (which is prose, for logs and explain, and is
	// free to change wording). Set by Step 10 (the agent delegation
	// ceiling) for a SUBSET of ceiling denials only — see the DenyCause
	// constants for which ones. Other ceiling denials (e.g. max depth, no
	// edge, duplicate active edges), and all non-ceiling denials, leave it
	// at its zero value.
	DenyCause DenyCause `json:"denyCause,omitempty"`

	// adoptionRemediable is set with a ceiling_unrecorded DenyCause when the
	// denying hop is an unrecorded row that delegation-provenance adoption
	// can address (not a hop with an unsupported provenance version). It
	// only selects the additive response details; see AdoptionDetailsCause.
	adoptionRemediable bool

	// AgentDelegation is the attribution block of a decision made for an
	// agent delegated credential (decideAgentDelegation); nil for every
	// other decision. Audit-only: it never contributes to Allowed.
	AgentDelegation *AgentDelegationAttribution `json:"-"`

	// Provenance contains the full decision provenance when Explain=true.
	// For non-explain requests, this is populated with minimal data
	// (matched grant and deny reason).
	Provenance *DecisionProvenance `json:"provenance,omitempty"`
}

// AdoptionRemediable reports whether a ceiling_unrecorded denial can be
// addressed by delegation-provenance adoption.
func (d Decision) AdoptionRemediable() bool {
	return d.adoptionRemediable
}

// ParentProof returns a copy of the parent authority proof attached by step 10,
// or nil when the permission has no parent ceiling.
func (d Decision) ParentProof() *ParentProof {
	if d.parentProof == nil {
		return nil
	}
	cp := *d.parentProof
	return &cp
}

// AdoptionDetailsCause returns the cause that selects the
// delegation-provenance adoption response details: ceiling_unrecorded when
// adoption can address the denying hop, and "" otherwise, including a hop
// denied only because its provenance version is not understood.
func (d Decision) AdoptionDetailsCause() DenyCause {
	if d.DenyCause == DenyCauseCeilingUnrecorded && d.adoptionRemediable {
		return d.DenyCause
	}
	return ""
}

// DeniedBy is the stable identifier of the stage that denied a decision.
type DeniedBy string

const (
	// DeniedByDelegationCeiling: the agent's delegation chain does not
	// supply the permission (a non-live delegator, a delegator that does
	// not hold the permission, a missing or ambiguous edge, or a failed
	// lookup).
	DeniedByDelegationCeiling DeniedBy = "delegation_ceiling"

	// DeniedByAgentDelegation: the agent delegation decision procedure
	// (decideAgentDelegation) denied a request made with an agent
	// delegated credential. The fine-grained code is in
	// Decision.AgentDelegation.
	DeniedByAgentDelegation DeniedBy = "agent_delegation"

	// DeniedByTestAdminPolicy: the test-admin policy refuses the
	// permission to an admin-kind test identity (decide step 0c).
	DeniedByTestAdminPolicy DeniedBy = "test_admin_policy"

	// DeniedByBrokerPolicy: the hub's admin-managed-only Runtime Broker
	// policy (broker_policy.admin_managed_only) refuses the operation.
	DeniedByBrokerPolicy DeniedBy = "broker_policy"
)

// Deny reasons of decide step 0c.
const (
	TestAdminPolicyDenyReason      = "test-admin policy: not available to test identities with admin roles"
	TestAdminPolicyKindErrorReason = "test-admin policy: principal kind could not be read (fail-closed)"
)

// DenyCause is a structural tag for a subset of deny reasons that callers
// need to distinguish without string-matching Reason. It is deliberately
// small and closed: only the causes a caller actually branches on get a
// value here, everything else is the zero value ("").
type DenyCause string

const (
	// DenyCauseCeilingOrphaned marks a delegation-ceiling deny where the
	// delegator (the principal that created the agent, directly or
	// transitively) does not resolve, is deleted (including a retained
	// soft-deleted agent), or is the migration sentinel.
	DenyCauseCeilingOrphaned DenyCause = "ceiling_orphaned"

	// DenyCauseCeilingDelegatorLacksPermission marks a delegation-ceiling
	// deny where the delegator exists but does not hold the permission
	// being exercised, including a user that is not active (for example
	// suspended or invited), super-admin or not.
	DenyCauseCeilingDelegatorLacksPermission DenyCause = "ceiling_delegator_lacks_permission"

	// DenyCauseCeilingError marks a delegation-ceiling deny caused by a
	// transient or internal fault (e.g. a store error) rather than a
	// policy fact about the delegator. Callers should treat this like an
	// ordinary denial, not surface it as a specific reason.
	DenyCauseCeilingError DenyCause = "ceiling_error"

	// DenyCauseResolutionError marks a deny caused by a store or resolution
	// fault rather than a policy fact. Decide() sets it on: step 0c
	// (test-admin principal kind read), principal resolution (Step 2),
	// role-binding resolution (Step 3), role-definition resolution (Step 4),
	// access-constraint load failure (Step 7c, detected after Step 9 because
	// the failure there is folded into a deny-all restriction rather than an
	// early return), and tagged relationship-candidate lookup faults in
	// Step 9 (project access, IsCurrentHubMember, ProgenySourceFor,
	// RelationshipSourceActive, and RelationshipSourceDelegationHolds). The
	// bearer gate (EvaluateBearerGate) also sets it when the live project
	// access lookup for a user access token fails on a store fault, and the
	// delegation-ceiling walk sets it when a user delegator's relationship
	// authority (the ceiling hop) fails on a tagged lookup fault.
	DenyCauseResolutionError DenyCause = "resolution_error"

	// DenyCauseCeilingUnrecorded marks a deny where the source credential's
	// ceiling version is not one this binary interprets, or a hop whose
	// provenance is unrecorded or of an unknown version meets a permission
	// that requires recorded provenance. An unknown ceiling version on a
	// bounded hop in the walk is reported as DenyCauseCeilingEffectExceeded.
	DenyCauseCeilingUnrecorded DenyCause = "ceiling_unrecorded"

	// DenyCauseCeilingEffectExceeded marks a deny where the permission or
	// requested role lies outside a frozen effect ceiling on the chain.
	DenyCauseCeilingEffectExceeded DenyCause = "ceiling_effect_exceeded"

	// DenyCauseCeilingResourceMissing marks a deny where a resource a
	// frozen ceiling refers to does not resolve, or does not pass the
	// resource's own usability rules. The service-account parent-ceiling
	// evaluator emits it for an account that does not load, is not
	// reachable from the agent's project, is not verified, or is hub-scoped
	// while the IAM check is not enforced.
	DenyCauseCeilingResourceMissing DenyCause = "ceiling_resource_missing"

	// DenyCauseCeilingProvenanceMissing marks a deny where the record that
	// carries the authorizing source is absent, or is unrecorded or of a
	// provenance version this binary does not understand.
	DenyCauseCeilingProvenanceMissing DenyCause = "ceiling_provenance_missing"

	// DenyCauseCeilingProvenanceAmbiguous marks a deny where more than one
	// active record could carry the authorizing source.
	DenyCauseCeilingProvenanceAmbiguous DenyCause = "ceiling_provenance_ambiguous"

	// DenyCauseCeilingProvenanceStale marks a deny where the recorded
	// authority does not refer to the resource in use: the recorded
	// service account, the agent's applied service account and the
	// requested one are not all the same.
	DenyCauseCeilingProvenanceStale DenyCause = "ceiling_provenance_stale"

	// DenyCauseCeilingSourceNotAllowed marks a deny where the source
	// credential is not accepted as an authority source on this server.
	DenyCauseCeilingSourceNotAllowed DenyCause = "ceiling_source_not_allowed"
)

// IsIndeterminate reports whether this deny was caused by a store or
// resolution fault on the tagged paths, rather than a policy fact — the
// access check could not be decided. Tagged: the step-0c test-admin
// principal kind read, principal, role-binding, role-definition and
// access-constraint resolution in Decide(), relationship-candidate lookup
// failures (project access, IsCurrentHubMember, ProgenySourceFor,
// RelationshipSourceActive, RelationshipSourceDelegationHolds), the
// user-access-token live project access lookup (EvaluateBearerGate),
// relationship lookup faults on the delegation-ceiling user hop, and the
// delegation-ceiling error. Not yet tagged: execution-project admission
// (ExecutionProjectAdmission, stage 2b), creator-label and
// material-association relationship facts (CreatorLabelCandidate,
// materialAssociationCandidate, stage 3), and hub-delivery source checks
// (HubDeliverySourceHolds, stage 4). An empty DenyCause from those
// candidates does not prove a policy deny.
func (d Decision) IsIndeterminate() bool {
	return !d.Allowed && (d.DenyCause == DenyCauseResolutionError || d.DenyCause == DenyCauseCeilingError)
}

// EvaluationDetail provides detailed info for the evaluate endpoint.
type EvaluationDetail struct {
	Scope           string   `json:"scope"`
	Matched         bool     `json:"matched"`
	EffectiveGroups []string `json:"effectiveGroups,omitempty"`
}

// DecisionAuditEmitter is an interface for emitting decision audit records.
type DecisionAuditEmitter interface {
	EmitDecisionAudit(ctx context.Context, record *store.DecisionAuditRecord)
}

// AuthzService provides authorization checks using the AK1 kernel.
type AuthzService struct {
	store                   store.Store
	readOnly                bool
	logger                  *slog.Logger
	decisionAuditEmitter    DecisionAuditEmitter
	DecisionAuditSampleRate float64 // 1.0 = audit everything, <1.0 = sample allow decisions

	// backfillDone caches the delegation edge backfill completion check.
	// The marker is write-once: once latched to true it never reverts.
	// Uses atomic.Bool for thread safety — only the false→true transition
	// is cached; a false result is re-queried on every call so that the
	// latch catches up as soon as the backfill completes.
	backfillDone atomic.Bool

	// legacyDeliveryLog rate-limits the launch legacy fallback Warn
	// (deliverySelector.warnLegacyFallback). Nil logs every line.
	legacyDeliveryLog *DeliveryLogDedup

	// legacyFallbackUses counts uses of the legacy adopted-agent fallback
	// for owner user secrets (authz_user_secret_legacy_adopted_fallback.go);
	// legacyFallbackMetrics, when set, exports them; legacyFallbackWarn
	// rate limits their Warn line, created on first use.
	legacyFallbackUses     atomic.Int64
	legacyFallbackMetrics  LegacyAdoptedFallbackMetrics
	legacyFallbackWarn     *HookRefusalLimiter
	legacyFallbackWarnOnce sync.Once

	// uatIntrinsicUses counts uses of the intrinsic set of token-recorded
	// hops (authz_uat_intrinsic_metrics.go); UatIntrinsicMetrics, when set,
	// exports them.
	uatIntrinsicUses    atomic.Int64
	uatIntrinsicMetrics UatIntrinsicMetrics
	// ownerChainWithheld counts start-time owner rows the owner material
	// chain rule withheld (authz_owner_material_chain.go);
	// ownerChainMetrics, when set, exports the rule's outcomes.
	ownerChainWithheld atomic.Int64
	ownerChainMetrics  OwnerMaterialChainMetrics

	// progenyAdapters holds progeny sharing-source adapters registered
	// through RegisterProgenyAdapter.
	progenyAdapters progenyAdapterRegistry

	// sourceResolver identifies an agent's authoritative source user for
	// the execution-project relationship stage. Nil selects the stored
	// agent row and typed delegation edges.
	sourceResolver ExecutionSourceResolver

	// devLocalAuthority backs DevLocalAuthorityEnabled (authz_dev_local.go,
	// ptone/scion#2342 B.3 R6). Supplied at construction via AuthzWiring from
	// Server.devLocalAuthority.Load (which tracks ServerConfig.DevAuthToken !=
	// ""). Zero value nil: an AuthzService built without that wiring (e.g. a
	// bare &AuthzService{} or NewAuthzService) fails closed.
	devLocalAuthority func() bool

	// mintDevAuthOverride mirrors the agent-token mint's dev-auth role
	// override: when set, MintCandidateScopes raises a role below full to
	// full before applying the ceiling filter. Set once at server
	// construction from ServerConfig.DevAuthToken != "". It is separate
	// from devLocalAuthority (Server.devLocalAuthority) and is read only
	// by MintCandidateScopes.
	mintDevAuthOverride bool

	// mintIdentityTokenScope adds ScopeIdentityToken to the candidates of
	// every agent-token mint whose role is above none (MintCandidateScopes).
	// Set once at server construction when server.oidc.enabled and
	// server.oidc.agent_identity_tokens are both set and the OIDC key
	// manager started. Zero value false: no agent is offered the scope. The
	// chain ceiling still decides whether a mint issues it (FilterScopes).
	mintIdentityTokenScope bool

	// saIAMCheckMode returns the server's current gcpIamCheckMode for
	// service-account assignment, read by the service-account parent
	// ceiling's shared rules (SaAssignPolicyPreconditions). Set once at
	// server construction. Nil reads as "", which is not enforce, so an
	// AuthzService built without that wiring refuses hub-scoped accounts.
	saIAMCheckMode func() string

	// agentDelegation holds the server facts decideAgentDelegation needs
	// (experiment state, audience, reserved identities, agent standing).
	// Passed at construction via AuthzWiring. The zero value denies every
	// delegated request.
	agentDelegation AgentDelegationHooks

	// wiring retains the original AuthzWiring passed to newAuthzServiceWith so
	// WithStore(tx) can construct a tx-bound AuthzService through
	// NewAuthzServiceWithSeams without hand-copying wiring fields.
	wiring AuthzWiring

	// Hub-provided capability seams injected at construction via
	// NewAuthzServiceWithSeams (maps to authz.New at A3-p4). Zero values fail
	// closed via the seam helper methods below — never default to hub.
	cls     hubdeps.IdentityClassifier
	att     hubdeps.Attestor
	callers hubdeps.Callers
	ids     hubdeps.AgentIdentities
}

// AuthzSeams carries the hub-provided capability seams injected into
// AuthzService at construction. Zero value fails closed on every seam read.
// Maps 1:1 to authz.Seams at A3-p4.
type AuthzSeams struct {
	Classifier hubdeps.IdentityClassifier
	Attestor   hubdeps.Attestor
	Callers    hubdeps.Callers
	Identities hubdeps.AgentIdentities
}

// AuthzWiring carries the security-relevant server configuration and lazy
// server callbacks passed to AuthzService at construction. Zero value produces
// bare-service fail-closed behaviour. Maps 1:1 to authz.Wiring at A3-p4.
type AuthzWiring struct {
	DevLocalAuthority      func() bool
	MintDevAuthOverride    bool
	MintIdentityTokenScope bool
	SAIAMCheckMode         func() string
	AgentDelegation        AgentDelegationHooks
	TestAdminTier          TestAdminTierHooks
	TestAdminDenied        func(ctx context.Context, userID, class, subject string)
}

// NewAuthzServiceWithSeams creates an AuthzService wired with seams and w.
// Maps 1:1 to authz.New at A3-p4. In non-test code, hub's newAuthzServiceWith
// is its sole caller (enforced by the C1 guard in authz_seams_guard_test.go).
//
// All four seams are required: a partial bundle would silently drop a
// restriction (the view-as-member clamp, the visitor pre-check) instead of
// failing closed, so it is a programming error and panics. hubSeams() is
// always complete.
func NewAuthzServiceWithSeams(s store.Store, logger *slog.Logger, seams AuthzSeams, w AuthzWiring) *AuthzService {
	if seams.Classifier == nil || seams.Attestor == nil || seams.Callers == nil || seams.Identities == nil {
		panic("hub: newAuthzServiceWithSeams requires all four seams (Classifier, Attestor, Callers, Identities)")
	}
	svc := &AuthzService{
		// Every role-binding read of the authorization service goes
		// through the test-identity grant clamp (authz_test_fixture_clamp.go).
		store:                   WrapAuthzStoreWithTestFixtureClampWired(s, w.TestAdminTier, w.TestAdminDenied, seams.Callers),
		logger:                  logger,
		DecisionAuditSampleRate: 1.0,
		legacyDeliveryLog:       NewDeliveryLogDedup(legacyDeliveryLogDedupSize, legacyDeliveryLogDedupWindow),
		devLocalAuthority:       w.DevLocalAuthority,
		mintDevAuthOverride:     w.MintDevAuthOverride,
		mintIdentityTokenScope:  w.MintIdentityTokenScope,
		saIAMCheckMode:          w.SAIAMCheckMode,
		agentDelegation:         w.AgentDelegation,
		wiring:                  w,
		cls:                     seams.Classifier,
		att:                     seams.Attestor,
		callers:                 seams.Callers,
		ids:                     seams.Identities,
	}
	// ptone/scion#2128: personal (user-scoped) skills are a progeny sharing
	// source keyed on the owning user's bucket (see authz_skill_progeny.go).
	// Registration only fails for a programming error, so a failure here is
	// logged, not fatal. Without a registered adapter, ProgenyAdapter returns
	// none for "skill" (it is not a built-in store-adapter kind), and the
	// progeny candidate's fact stage rejects it ("no sharing-source adapter")
	// — fail closed, never open.
	if err := svc.RegisterProgenyAdapter(SkillProgenyAdapter{}); err != nil {
		if logger != nil {
			logger.Error("failed to register skill progeny adapter", "error", err)
		}
	}
	return svc
}

// SeamsConfigured reports whether all four hub capability seams (Classifier,
// Attestor, Callers, Identities) are non-nil on a. Read-only; used by the C3
// wiring test.
func (a *AuthzService) SeamsConfigured() bool {
	return a != nil && a.cls != nil && a.att != nil && a.callers != nil && a.ids != nil
}

func (a *AuthzService) PrincipalContext(id principal2.Identity) authzkernel.PrincipalContext {
	if a == nil {
		return ClassifyPrincipal(id, nil)
	}
	return ClassifyPrincipal(id, a.cls)
}

func (a *AuthzService) CredentialContext(id principal2.Identity) principal2.CredentialContext {
	if a == nil {
		return ClassifyCredential(id, nil)
	}
	return ClassifyCredential(id, a.cls)
}

func (a *AuthzService) Attested(id principal2.Identity) bool {
	if a == nil || a.att == nil {
		return false
	}
	return a.att.AncestryIsHubAttested(id)
}

func (a *AuthzService) CallerIdentity(ctx context.Context) principal2.Identity {
	if a == nil || a.callers == nil {
		return nil
	}
	return a.callers.Identity(ctx)
}

func (a *AuthzService) effectSource(id principal2.Identity) (hubdeps.EffectSourceKind, string) {
	if a == nil || a.cls == nil {
		return hubdeps.EffectSourceNone, ""
	}
	return a.cls.EffectSource(id)
}

func (a *AuthzService) StoredAgent(ag *store.Agent) principal2.AgentIdentity {
	if a == nil || a.ids == nil {
		return nil
	}
	return a.ids.StoredAgent(ag)
}

func (a *AuthzService) AgentTokenIdentity(subject, projectID string, ancestry []string, scopes []principal2.AgentTokenScope) principal2.AgentIdentity {
	if a == nil || a.ids == nil {
		return nil
	}
	return a.ids.AgentToken(subject, projectID, ancestry, scopes)
}

func (a *AuthzService) requestFromContext(ctx context.Context, resource authzkernel.Resource, action authzkernel.Action) AuthzRequest {
	if a == nil {
		return AuthzRequestFromContextWith(ctx, nil, nil, resource, action)
	}
	return AuthzRequestFromContextWith(ctx, a.callers, a.cls, resource, action)
}

func (a *AuthzService) effectiveAgentScopes(agent principal2.AgentIdentity) []principal2.AgentTokenScope {
	if a == nil {
		return EffectiveAgentScopesWith(agent, nil)
	}
	return EffectiveAgentScopesWith(agent, a.cls)
}

func (a *AuthzService) agentScopeRestriction(agent principal2.AgentIdentity, resource authzkernel.Resource) authzkernel.Restriction {
	if a == nil {
		return AgentScopeRestrictionWith(agent, resource, nil)
	}
	return AgentScopeRestrictionWith(agent, resource, a.cls)
}

func (a *AuthzService) logCheckFault(ctx context.Context, site, warnMsg string, err error, attrs ...any) {
	var callers hubdeps.Callers
	var logger *slog.Logger
	if a != nil {
		callers = a.callers
		logger = a.logger
	}
	LogAuthzCheckFaultWith(ctx, callers, logger, site, warnMsg, err, attrs...)
}

// SetDecisionAuditEmitter configures the decision audit emitter.
func (a *AuthzService) SetDecisionAuditEmitter(emitter DecisionAuditEmitter) {
	a.decisionAuditEmitter = emitter
}

// DecisionAuditEmitter returns the configured decision audit emitter, if any.
func (a *AuthzService) DecisionAuditEmitter() DecisionAuditEmitter {
	if a == nil {
		return nil
	}
	return a.decisionAuditEmitter
}

// Store returns the backing store configured on a (including any test-fixture
// grant clamp wrapper).
func (a *AuthzService) Store() store.Store {
	if a == nil {
		return nil
	}
	return a.store
}

// Logger returns the logger configured on a.
func (a *AuthzService) Logger() *slog.Logger {
	if a == nil {
		return nil
	}
	return a.logger
}

// Wiring returns a copy of the construction-time AuthzWiring configured on a.
func (a *AuthzService) Wiring() AuthzWiring {
	if a == nil {
		return AuthzWiring{}
	}
	return a.wiring
}

// MintDevAuthOverride reports whether dev-auth mint scope override is enabled.
func (a *AuthzService) MintDevAuthOverride() bool {
	if a == nil {
		return false
	}
	return a.mintDevAuthOverride
}

// MintIdentityTokenScope reports whether agent identity-token scope minting
// is enabled.
func (a *AuthzService) MintIdentityTokenScope() bool {
	if a == nil {
		return false
	}
	return a.mintIdentityTokenScope
}

// WithStore returns an AuthzService bound to tx (typically a transactional
// store inside WithTx) constructed through NewAuthzServiceWithSeams using the
// receiver's own seams and original AuthzWiring, sharing the wired
// test-fixture clamp cache and preserving post-construction runtime
// configuration without copying synchronization or metric-counter fields.
func (a *AuthzService) WithStore(tx store.Store) *AuthzService {
	if a == nil {
		return nil
	}
	// The receiver's own seams ride along (never hub's defaults): a tx-bound
	// service decides exactly like the service it was derived from (a receiver
	// without all four seams is a programming error and panics in the
	// constructor, as for any partial bundle). Maps to
	// authz.New(tx, logger, seams, wiring) at A3-p4.
	svc := NewAuthzServiceWithSeams(tx, a.logger, AuthzSeams{Classifier: a.cls, Attestor: a.att, Callers: a.callers, Identities: a.ids}, a.wiring)
	ShareTestFixtureClampCache(svc.store, a.store)
	svc.decisionAuditEmitter = a.decisionAuditEmitter
	svc.DecisionAuditSampleRate = a.DecisionAuditSampleRate
	svc.legacyDeliveryLog = a.legacyDeliveryLog
	svc.sourceResolver = a.sourceResolver
	svc.readOnly = a.readOnly
	return svc
}

// ReadOnlyView returns a read-only AuthzService view backed by roStore with
// decision-audit emission disabled by construction (decisionAuditEmitter = nil).
// Decisions are identical to the receiver; no decision audit records or store
// writes can occur through the returned view.
func (a *AuthzService) ReadOnlyView(roStore store.Store) *AuthzService {
	if a == nil {
		return nil
	}
	svc := a.WithStore(dryrun.NewReadOnlyStore(roStore))
	svc.decisionAuditEmitter = nil
	svc.readOnly = true
	return svc
}

// CheckAccess evaluates whether the given identity is allowed to perform
// the specified action on the resource. All authorization decisions route
// through the AK1 kernel — there are no privileged early-allow bypasses.
func (a *AuthzService) CheckAccess(ctx context.Context, identity principal2.Identity, resource authzkernel.Resource, action authzkernel.Action) Decision {
	return a.Decide(ctx, AuthzRequest{
		Principal:  a.PrincipalContext(identity),
		Credential: a.CredentialContext(identity),
		Resource:   resource,
		Action:     action,
	})
}

// CheckAccessWithEvidence is CheckAccess with server-built target evidence
// (TargetScopeEvidence) for a collection-level request. The evidence must
// come from trusted server code that knows which operation it runs, such as
// HubCollectionEvidence or ProjectCollectionEvidence, never from a request
// field. The bearer gate uses it to classify the target; it never widens a
// session decision.
func (a *AuthzService) CheckAccessWithEvidence(ctx context.Context, identity principal2.Identity, resource authzkernel.Resource, action authzkernel.Action, evidence TargetScopeEvidence) Decision {
	return a.Decide(ctx, AuthzRequest{
		Principal:      a.PrincipalContext(identity),
		Credential:     a.CredentialContext(identity),
		Resource:       resource,
		Action:         action,
		TargetEvidence: evidence,
	})
}

// Decide evaluates an authorization request through the AK1 kernel and emits
// exactly one decision audit record for the outcome, whichever internal
// return path inside DecideRequest produced it. This is a structural guarantee: no
// return path inside DecideRequest can skip the audit, because DecideRequest itself never
// emits — only this wrapper does, once, after DecideRequest returns.
func (a *AuthzService) Decide(ctx context.Context, request AuthzRequest) Decision {
	if IsDryRunPreview(ctx) && !a.readOnly && a.cls != nil && a.att != nil && a.callers != nil && a.ids != nil {
		return a.ReadOnlyView(a.store).Decide(ctx, request)
	}
	decision := a.DecideRequest(ctx, request)
	if a.decisionAuditEmitter != nil && !IsDryRunPreview(ctx) {
		a.EmitDecisionAudit(ctx, request, decision)
	}
	return decision
}

// DecideRequest is Decide's body: the AK1 kernel evaluation itself.
// All grants are traced to either a RoleBinding or a named relationship grant.
// All reductions are traced to a named restriction. No undocumented bypasses.
//
// request.bearerRun, when non-nil, supplies the request-scoped
// project-admission memo to the bearer gate (step 1) and receives the gate's
// outcome; nil uses no memo and records nothing. It never changes the
// authorization result.
func (a *AuthzService) DecideRequest(ctx context.Context, request AuthzRequest) Decision {
	bearer := request.bearerRun
	// admissionMemo is the request-scoped project-admission memo shared by
	// the bearer gate (step 1) and the relationship project-access stage
	// (step 9), so a request reads project access from the store once.
	admissionMemo := bearer.memoOrNil()
	if admissionMemo == nil {
		if mintEligibilityCacheFromContext(ctx) == nil {
			if memo := AuthzInputMemoFromContext(ctx); memo != nil {
				admissionMemo = &memo.projectAdmission
			}
		}
		if admissionMemo == nil {
			admissionMemo = &ProjectAdmissionCache{}
		}
	}
	derivedPrincipal := a.PrincipalContext(request.Principal.Identity)
	derivedCredential := a.CredentialContext(request.Principal.Identity)

	// ── One rejection block: fail closed on unrecognized or mismatched
	// classification (ptone/scion#2123) ─────────────────────────────────
	// Evaluated once, after both derivations and before any candidate
	// gathering, so an unrecognized or misrepresented identity never reaches
	// step 1 or the kernel below. Every deny here decorates the decision
	// with the DERIVED principal and credential — never the caller's
	// rejected claim. Decide's single audit exit records it.
	//
	// A nil Principal.Identity denies first, with reason "missing principal";
	// a typed-nil concrete identity (see isNilIdentity) takes the same path,
	// since it carries no usable principal either. Every other case below
	// assumes at least a non-nil identity was supplied, even one of an
	// unrecognized concrete type.
	//
	// A request with an omitted Principal.Kind/Credential.Kind/Principal.ID
	// derives it from the identity via the adapter below; an omitted value
	// never reaches the matching check.
	//
	// A supplied Principal.ID is checked against the derived principal's own
	// ID the same way a supplied Principal.Kind is checked against the
	// derived kind, immediately after it: the caller may name the principal
	// it means, but never a different one than the identity resolves to.
	//
	// A supplied Credential is independent of Principal.Identity in the
	// directions suppliedCredentialCompatible admits: a narrower
	// CredentialContext may be layered onto a local user's own
	// classification (a UAT-shaped Scopes caveat, or an authenticated broker
	// acting on that user's behalf) to exercise restriction logic that keys
	// on Credential.Kind/Scopes/ID alone — the kernel's credential_scope
	// restriction and the UAT/broker on-behalf-of gates work this way. Each
	// admitted direction only ever adds a restriction or binds an
	// independently-verified actor; it never grants the caller's chosen
	// kind on its own say-so. Every other mismatch denies, including a
	// recognized-looking supplied kind on an identity whose own derived kind
	// is empty: an unrecognized identity can never be upgraded into a
	// recognized one by supplied context.
	var denyReason string
	switch {
	case principal2.IsNilIdentity(request.Principal.Identity):
		denyReason = "missing principal"
	case request.Principal.Kind != "" && request.Principal.Kind != derivedPrincipal.Kind:
		denyReason = "principal kind does not match identity"
	case request.Principal.ID != "" && request.Principal.ID != derivedPrincipal.ID:
		denyReason = "principal id does not match identity"
	case !isRecognizedPrincipalKind(derivedPrincipal.Kind) || !isRecognizedCredentialKind(derivedCredential.Kind):
		if !isRecognizedPrincipalKind(derivedPrincipal.Kind) {
			denyReason = "unrecognized principal kind"
		} else {
			denyReason = "unrecognized credential kind"
		}
	case request.Credential.Kind != "" && !isRecognizedCredentialKind(request.Credential.Kind):
		denyReason = "unrecognized credential kind"
	case request.Credential.Kind != "" && !SuppliedCredentialCompatibleWith(ctx, a.callers, derivedPrincipal, derivedCredential, request.Credential):
		denyReason = "credential kind does not match identity"
	}
	if denyReason != "" {
		return DecorateDecision(Decision{Allowed: false, Reason: denyReason}, request, derivedPrincipal, derivedCredential, AuditPermissionID(request))
	}

	// ── Agent delegated credentials (.design/agent-delegation.md §11.1) ──
	// A request made with an agent delegated credential is decided only by
	// decideAgentDelegation; no other step below runs for it. A delegated
	// principal without the delegated credential kind, or the reverse,
	// denies.
	if derivedPrincipal.Kind == authzkernel.PrincipalKindAgentDelegated || derivedCredential.Kind == principal2.CredentialKindDelegatedAgent ||
		request.Credential.Kind == principal2.CredentialKindDelegatedAgent {
		if derivedPrincipal.Kind != authzkernel.PrincipalKindAgentDelegated || derivedCredential.Kind != principal2.CredentialKindDelegatedAgent ||
			(request.Credential.Kind != "" && request.Credential.Kind != principal2.CredentialKindDelegatedAgent) {
			d := Decision{Allowed: false, Reason: "agent delegation: principal and credential kinds do not match", DeniedBy: DeniedByAgentDelegation, AlwaysAudit: true}
			return DecorateDecision(d, request, derivedPrincipal, derivedCredential, AuditPermissionID(request))
		}
		return a.decideAgentDelegation(ctx, request, admissionMemo)
	}

	principal := request.Principal
	principal.Kind = derivedPrincipal.Kind
	if principal.ID == "" {
		principal.ID = derivedPrincipal.ID
	}
	// credential keeps the caller-supplied value when one was given: both
	// the narrowing-UAT and the broker-on-behalf-of cases admitted above
	// carry their own restrictions/effective credential ID forward exactly
	// as supplied. An omitted kind falls back to the identity's own
	// derivation.
	credential := request.Credential
	if credential.Kind == "" {
		credential = derivedCredential
	}
	// A hub_delivery identity always uses its own derived credential, even
	// when the caller supplied one of the same kind: the lines above keep a
	// caller-supplied CredentialContext whenever its kind was admitted, but
	// for hub_delivery that context is replaced by the derived one here, so
	// no caller-supplied Scopes, Ceiling or ID travels with it. The
	// credential's authority is fixed by the constructor, not by request
	// data.
	if derivedCredential.Kind == principal2.CredentialKindHubDelivery {
		credential = derivedCredential
	}

	// Unsupported principal kinds — fail closed.
	switch principal.Kind {
	case authzkernel.PrincipalKindFederatedService:
		return DecorateDecision(Decision{Allowed: false, Reason: "federated service identities are not supported"}, request, principal, credential, AuditPermissionID(request))
	case authzkernel.PrincipalKindBroker:
		return DecorateDecision(Decision{Allowed: false, Reason: "broker identities are not supported by authorization"}, request, principal, credential, AuditPermissionID(request))
	}

	// Resolve permission ID. When the caller provides an explicit permission,
	// use it; otherwise resolve it from resource type + action. A pair that
	// does not name exactly one permission is denied.
	permissionID := request.Permission
	if permissionID == "" {
		resolved, err := ResolveResourcePermission(request.Resource.Type, request.Action)
		if err != nil {
			a.logger.Warn("authorization request has no resolvable permission",
				"resource_type", request.Resource.Type, "action", string(request.Action), "error", err)
			d := Decision{Allowed: false, Reason: UnresolvablePermissionReason}
			if request.Explain {
				d.Provenance = &DecisionProvenance{
					Errors:          []string{err.Error()},
					DenyReasons:     []string{UnresolvablePermissionReason},
					Grants:          []GrantDetail{},
					InactiveGrants:  []GrantDetail{},
					Restrictions:    []RestrictionProvenance{},
					MembershipPaths: []MembershipPathDetail{},
				}
			}
			return DecorateDecision(d, request, principal, credential, AuditPermissionID(request))
		}
		permissionID = resolved
	}

	// ── Account-status gate ──────────────────────────────────────────
	// A user principal whose account is not active holds no authority from
	// any binding or relationship. Evaluated before every credential gate
	// and grant stage so that condition yields one reason
	// (authz_principal_status.go).
	if reason, cause := a.principalStatusGate(ctx, principal, credential, permissionID); reason != "" {
		d := Decision{Allowed: false, Reason: reason, DenyCause: cause}
		if request.Explain {
			d.Provenance = &DecisionProvenance{
				Permission:      permissionID,
				DenyReasons:     []string{reason},
				Grants:          []GrantDetail{},
				InactiveGrants:  []GrantDetail{},
				Restrictions:    []RestrictionProvenance{},
				MembershipPaths: []MembershipPathDetail{},
			}
		}
		return DecorateDecision(d, request, principal, credential, AuditPermissionID(request))
	}

	// ── Step 0: Delivery credential gate (ptone/scion#2228) ───────────
	// Deliver permissions are admitted only for a delivery credential kind.
	// The gate precedes every grant stage, so a role binding, synthetic
	// agent binding or relationship grant cannot admit deliver for any
	// other credential kind. Passing the gate is necessary, not
	// sufficient: see authz_delivery_gate.go for the contract a delivery
	// credential kind must meet before it joins the set.
	if !DeliveryCredentialAdmitted(permissionID, request.Action, credential.Kind) {
		d := Decision{Allowed: false, Reason: DeliveryGateReason}
		if request.Explain {
			d.Provenance = &DecisionProvenance{
				Permission:      permissionID,
				DenyReasons:     []string{DeliveryGateReason},
				Grants:          []GrantDetail{},
				InactiveGrants:  []GrantDetail{},
				Restrictions:    []RestrictionProvenance{},
				MembershipPaths: []MembershipPathDetail{},
			}
		}
		return DecorateDecision(d, request, principal, credential, AuditPermissionID(request))
	}

	// ── Step 0b: Delivery credential bound-agent and permission gate
	// (ptone/scion#2228 part 2) ────────────────────────────────────────
	// A hub_delivery principal may only ever request its own three deliver
	// permissions (HubDeliveryPermissionIDs), for the agent it is bound to.
	// This runs once, here, for every request that reaches it; the step-10
	// gate arm (authz_delegation_ceiling.go, checkHubDeliveryCeiling)
	// enforces the same two rules again on its own, independently of this
	// step, because a direct CheckDelegationCeiling call (as in
	// TestHubDelivery_Step10ArmDeniesWithoutStep0b) never reaches Decide's
	// entry block at all.
	if credential.Kind == principal2.CredentialKindHubDelivery {
		h, _ := principal.Identity.(*HubDeliveryIdentity)
		var reason string
		switch {
		case h == nil:
			reason = "delivery credential is missing"
		case request.Action != authzkernel.ActionDeliver:
			reason = "delivery credential is limited to deliver permissions"
		default:
			if _, ok := HubDeliveryPermissionIDs[permissionID]; !ok {
				reason = "delivery credential is limited to deliver permissions"
			} else if h.deliveryBoundAgentID == "" || h.deliveryBoundAgentID != principal.ID {
				reason = "delivery credential is bound to a different agent"
			}
		}
		if reason != "" {
			d := Decision{Allowed: false, Reason: reason}
			if request.Explain {
				d.Provenance = &DecisionProvenance{
					Permission:      permissionID,
					DenyReasons:     []string{reason},
					Grants:          []GrantDetail{},
					InactiveGrants:  []GrantDetail{},
					Restrictions:    []RestrictionProvenance{},
					MembershipPaths: []MembershipPathDetail{},
				}
			}
			return DecorateDecision(d, request, principal, credential, AuditPermissionID(request))
		}
	}

	// ── Step 0c: Test-admin policy (ptone/scion#4240, admin tier A2) ───
	// An admin-kind test identity (test_hub_admin, test_super_admin) holds
	// real hub-admin or super-admin bindings. A permission the test-admin
	// policy classifies deny (or does not classify) is refused to it here,
	// before any binding is evaluated, so no role, group or relationship
	// grant can admit it. The kind is read through KindForPrincipal; a read
	// error denies. Only user principals are checked, and only while an
	// admin kind is enabled on this hub (otherwise no admin-kind identity
	// holds authority: the clamp drops its bindings and the row block
	// refuses its tokens); a service whose store has no kind cache reads
	// the kind uncached and cages every admin kind
	// (PrincipalIsCagedTestAdmin).
	if principal.Kind == authzkernel.PrincipalKindUser && TestAdminPermissionDenied(permissionID) {
		if caged, kerr := a.PrincipalIsCagedTestAdmin(ctx, principal.ID); caged {
			reason := TestAdminPolicyDenyReason
			var denyCause DenyCause
			if kerr != nil {
				reason = TestAdminPolicyKindErrorReason
				denyCause = DenyCauseResolutionError
			}
			a.ReportTestAdminPolicyDenial(ctx, principal.ID, "permission", permissionID)
			d := Decision{Allowed: false, Reason: reason, DeniedBy: DeniedByTestAdminPolicy, DenyCause: denyCause, AlwaysAudit: true}
			if request.Explain {
				d.Provenance = &DecisionProvenance{
					Permission:      permissionID,
					DenyReasons:     []string{reason},
					Grants:          []GrantDetail{},
					InactiveGrants:  []GrantDetail{},
					Restrictions:    []RestrictionProvenance{},
					MembershipPaths: []MembershipPathDetail{},
				}
			}
			return DecorateDecision(d, request, principal, credential, AuditPermissionID(request))
		}
	}

	// ── Step 1: Bearer credential gate (pre-kernel) ───────────────────
	// A UAT-kind credential is confined to its boundary and permission
	// ceiling, and a project target additionally requires the holder's
	// current access to that project (EvaluateBearerGate,
	// authz_bearer.go). This is a credential constraint, not an allow path: it
	// can only narrow, never widen. It runs before the kernel and before
	// relationship grants, so neither can reach a target outside the
	// boundary or a project the holder cannot currently access.
	if isScopedUserCredentialKind(credential.Kind) {
		if in, ok := BearerGateInputsFor(principal, credential); ok {
			in.ceiling = ListRowReadCeiling(request, permissionID, &in.boundary, in.ceiling)
			if denied := a.EvaluateBearerGate(ctx, principal, in, request.Resource, request.TargetEvidence, request.Action, permissionID, admissionMemo, bearer.traceOrNil()); denied != nil {
				return DecorateDecision(*denied, request, principal, credential, AuditPermissionID(request))
			}
		}
	}

	// Track resolution errors for explain provenance.
	var resolutionErrors []string

	// ── Step 2: Resolve principal closure ─────────────────────────────
	authzIn := a.InputsFor(ctx, principal.Identity)
	principals, err := authzIn.Principals()
	if err != nil {
		a.logCheckFault(ctx, "principals", "failed to resolve authorization principals", err,
			"principal_id", principal.ID)
		errMsg := "principal resolution error: " + err.Error()
		if request.Explain {
			resolutionErrors = append(resolutionErrors, errMsg)
		}
		d := Decision{Allowed: false, Reason: "principal resolution error (fail-closed)", DenyCause: DenyCauseResolutionError}
		if request.Explain {
			d.Provenance = &DecisionProvenance{
				Permission:      permissionID,
				Errors:          resolutionErrors,
				DenyReasons:     []string{"principal resolution error (fail-closed)"},
				Grants:          []GrantDetail{},
				InactiveGrants:  []GrantDetail{},
				Restrictions:    []RestrictionProvenance{},
				MembershipPaths: []MembershipPathDetail{},
			}
		}
		return DecorateDecision(d, request, principal, credential, AuditPermissionID(request))
	}

	// Build typed principal closure map (O2: type:id composite keys).
	closure := make(map[string]struct{}, len(principals))
	membershipPaths := make(map[string][]string, len(principals))
	for _, p := range principals {
		key := p.Type + ":" + p.ID
		closure[key] = struct{}{}
		// Default: single-element path (overridden below for groups).
		membershipPaths[key] = []string{p.ID}
	}

	// Build real membership path chains for group principals when
	// Explain=true. For non-explain requests, single-element paths are
	// sufficient (performance optimization).
	directKey := principals[0].Type + ":" + principals[0].ID
	membershipPaths[directKey] = []string{principals[0].ID}
	if request.Explain {
		a.buildMembershipPathChains(ctx, principals[0], principals, membershipPaths)
	}

	// ── Step 3: Load active role bindings (batched) ───────────────────
	// For non-explain evaluations with a request-local memo, pre-filter to
	// bindings whose scope could apply to the target resource's project.
	// Explain keeps the full list so InactiveGrants lists every binding.
	var bindings []*store.RoleBinding
	if request.Explain {
		bindings, err = authzIn.Bindings()
	} else {
		bindings, err = authzIn.BindingsForProject(ProjectIDForResource(request.Resource))
	}
	if err != nil {
		a.logCheckFault(ctx, "role_bindings", "failed to load role bindings", err,
			"principal_id", principal.ID)
		errMsg := "binding resolution error: " + err.Error()
		if request.Explain {
			resolutionErrors = append(resolutionErrors, errMsg)
		}
		d := Decision{Allowed: false, Reason: "binding resolution error (fail-closed)", DenyCause: DenyCauseResolutionError}
		if request.Explain {
			d.Provenance = &DecisionProvenance{
				Permission:      permissionID,
				Errors:          resolutionErrors,
				DenyReasons:     []string{"binding resolution error (fail-closed)"},
				Grants:          []GrantDetail{},
				InactiveGrants:  []GrantDetail{},
				Restrictions:    []RestrictionProvenance{},
				MembershipPaths: []MembershipPathDetail{},
			}
		}
		return DecorateDecision(d, request, principal, credential, AuditPermissionID(request))
	}

	// ── Step 4: Load role definitions ─────────────────────────────────
	roleDefs, err := authzIn.RoleDefs()
	if err != nil {
		a.logCheckFault(ctx, "role_definitions", "failed to load role definitions", err,
			"principal_id", principal.ID)
		errMsg := "role resolution error: " + err.Error()
		if request.Explain {
			resolutionErrors = append(resolutionErrors, errMsg)
		}
		d := Decision{Allowed: false, Reason: "role resolution error (fail-closed)", DenyCause: DenyCauseResolutionError}
		if request.Explain {
			d.Provenance = &DecisionProvenance{
				Permission:      permissionID,
				Errors:          resolutionErrors,
				DenyReasons:     []string{"role resolution error (fail-closed)"},
				Grants:          []GrantDetail{},
				InactiveGrants:  []GrantDetail{},
				Restrictions:    []RestrictionProvenance{},
				MembershipPaths: []MembershipPathDetail{},
			}
		}
		return DecorateDecision(d, request, principal, credential, AuditPermissionID(request))
	}

	// ── Step 5: Convert to CandidateBindings ──────────────────────────
	candidates := ToCandidateBindings(bindings)

	// ── Step 5b: Agent synthetic bindings from JWT scopes ─────────────
	// Agents derive project-scoped permissions from their JWT token scopes.
	// This creates a synthetic project-scoped binding so the kernel can
	// evaluate agent permissions through the standard pipeline.
	//
	// Deliberately NOT given a hub-wide-catalog carve-out here: this kernel
	// function is shared by every resource type, including ones (broker,
	// group, user, github_app — see TestAuthz_AgentProjectReadBaseline_NoProjectDenied)
	// where a parentless resource must stay unconditionally denied to an
	// agent. The template/harness_config global-catalog exception for agents
	// (ptone/scion#1916 follow-up) is instead applied at the two call sites
	// that need it — ResolveCatalogListScope (internal/authorize/authorized_list.go)
	// and authorizeTemplateReadRoute/authorizeHarnessConfigRoute — the same way
	// this function already carves out brokers outside the kernel rather
	// than inside it, so the exception cannot leak into an unrelated
	// resource type's evaluation.
	// A hub_delivery principal is skipped here, before the AgentIdentity
	// assertion: its Scopes() is always nil, so BuildAgentSyntheticBindings
	// would add nothing — Step 0b already restricts it to ActionDeliver on
	// the three deliver permissions, which this synthetic-binding step never
	// grants. The skip states the rule explicitly rather than relying on
	// nil scopes producing no candidates.
	if IsAgentPrincipal(principal.Kind) {
		if _, ok := principal.Identity.(*HubDeliveryIdentity); !ok {
			if agent, ok := principal.Identity.(principal2.AgentIdentity); ok && agent.ProjectID() != "" {
				synthCandidates, synthRoles := a.BuildAgentSyntheticBindings(agent)
				candidates = append(candidates, synthCandidates...)
				for k, v := range synthRoles {
					roleDefs[k] = v
				}
			}
		}
	}

	// ── Step 5b2: Agent hub skill catalog (ptone/scion#1968) ──────────
	// Agents may read the hub-wide (global) skill catalog. The
	// project-scoped JWT binding above cannot express that (a hub-scoped
	// skill has no ProjectID, so scopeApplies rejects it), so add a
	// synthetic system-scoped skill.read/skill.list binding. Step 5c strips
	// it again for any skill that is not global, and the agent JWT
	// restriction (7b) and delegation ceiling (10) still apply.
	// A hub_delivery principal is skipped here too, before the AgentIdentity
	// assertion: Step 0b already restricts it to ActionDeliver, so a
	// skill.read/skill.list synthetic binding could never be exercised by
	// this type.
	if request.Resource.Type == "skill" && IsAgentPrincipal(principal.Kind) {
		if _, ok := principal.Identity.(*HubDeliveryIdentity); !ok {
			if agent, ok := principal.Identity.(principal2.AgentIdentity); ok {
				cb, role := AgentSkillCatalogBinding(agent)
				candidates = append(candidates, cb)
				roleDefs[cb.RoleDefinitionID] = role
			}
		}
	}

	// ── Step 5b3: Request-local gcp_service_account.use grant
	// (ptone/scion#2129) ────────────────────────────────────────────────
	// See GcpServiceAccountUseBinding's doc comment. Unlike Step 5b this is
	// not gated on agent.ProjectID() != "": the decided service account can
	// be hub-, project- or user-scoped, and the exact per-instance scope
	// match is what authorizes it, not the agent's own project association.
	if IsAgentPrincipal(principal.Kind) {
		if agent, ok := principal.Identity.(principal2.AgentIdentity); ok {
			if cb, role := GcpServiceAccountUseBinding(agent, permissionID, request.Resource); cb != nil {
				candidates = append(candidates, *cb)
				roleDefs[role.RoleID] = role
			}
		}
	}

	// ── Step 5b4: Offline test-infra delegation grant (ptone/scion#4240,
	// phase DL) ─────────────────────────────────────────────────────────
	// A workload request through an offline delegation acts for a reserved
	// grantor id that has no bindings. OfflineDelegationBinding adds a
	// request-local hub-scope grant of exactly test_identity.issue, only
	// when the request's workload delegation state says the offline gate
	// passed for this request and every id agrees (see its doc comment).
	// The bearer gate (Step 1) and the frozen ceiling still apply. It
	// shares no state with the agent synthetic bindings above. The
	// account-status gate admits this principal's missing users row only
	// for the same request (offlineGrantorStatusExempt).
	if principal.Kind == authzkernel.PrincipalKindUser {
		if cb, role := OfflineDelegationBinding(ctx, principal, credential, permissionID); cb != nil {
			candidates = append(candidates, *cb)
			roleDefs[role.RoleID] = role
		}
	}

	// ── Step 5c/5d/5e: Hub-wide catalog scope containment (ptone/scion#1901,
	// #1916, #10374) ────────────────────────────────────────────────────
	// Non-admin system-scope roles (built-in hub-member/hub-viewer, synthetic
	// agent-skill-catalog, and custom system-scope roles) may hold
	// skill/template/harness_config permissions at system scope so callers can
	// browse the hub-wide (global) catalog. Those grants must not leak into
	// user- or project-scoped records; only built-in hub-admin and super-admin
	// (catalogCrossScopeRoles) retain cross-scope catalog visibility.
	// ApplyHubWideScopeFilters (authz_boundary.go) is the single shared
	// dispatcher for this rule — ptone/scion#2117's SystemAuthorityProof /
	// MintTimeSystemGrant call the exact same function, so the two paths
	// cannot drift apart.
	candidates = ApplyHubWideScopeFilters(candidates, roleDefs, ProjectTargetClass{ResourceType: request.Resource.Type, ScopeKind: request.Resource.ScopeKind})

	// ── Step 6: Build resource context ────────────────────────────────
	resourceCtx := authzkernel.ResourceContext{
		ResourceType: request.Resource.Type,
		ResourceID:   request.Resource.ID,
		OwnerID:      request.Resource.OwnerID,
		ProjectID:    ProjectIDForResource(request.Resource),
		Ancestry:     request.Resource.Ancestry,
	}

	// ── Step 7: Build restrictions ────────────────────────────────────
	var restrictions []authzkernel.Restriction

	// 7a. UAT credential permission ceiling restriction. Every UAT request
	// applies this restriction, including one whose ceiling has no
	// permission IDs at all: an empty or malformed ceiling denies every
	// permission rather than lifting the restriction.
	if isScopedUserCredentialKind(credential.Kind) {
		restrictions = append(restrictions, CeilingRestriction(ListRowReadCeiling(request, permissionID, credential.Boundary, credential.Ceiling)))
	}

	// 7b. Agent JWT scope restriction. A hub_delivery principal gets the
	// delivery_credential restriction instead, checked before the
	// AgentIdentity assertion: HubDeliveryIdentity.Scopes() is always nil,
	// and agentScopeRestriction denies everything when scopes are empty, but
	// the delivery credential's authority is HubDeliveryPermissionIDs, not a
	// JWT scope grant.
	if IsAgentPrincipal(principal.Kind) {
		if _, ok := principal.Identity.(*HubDeliveryIdentity); ok {
			restrictions = append(restrictions, deliveryCredentialRestriction())
		} else if agent, ok := principal.Identity.(principal2.AgentIdentity); ok {
			restrictions = append(restrictions, a.agentScopeRestriction(agent, request.Resource))
		}
	}

	// 7c. Access constraints (AC1). Calls the error-returning form directly
	// (rather than loadAccessConstraintRestrictions) so a load failure can be
	// tagged as DenyCauseResolutionError below, instead of looking like an
	// ordinary policy deny. Behaviour on error is unchanged: the same
	// deny-all "access_constraint_error" restriction is appended.
	var constraintLoadFailed bool
	acRestrictions, acErr := a.AccessConstraintRestrictions(ctx, closure, resourceCtx)
	if acErr != nil {
		a.logCheckFault(ctx, "access_constraints",
			"failed to load access constraints (fail-closed)", acErr)
		acRestrictions = []authzkernel.Restriction{{
			Kind:        "access_constraint_error",
			Description: "constraint loading failed (fail-closed)",
			// nil Check denies everything.
		}}
		constraintLoadFailed = true
	}
	restrictions = append(restrictions, acRestrictions...)

	// ── Step 8: Evaluate via AK1 kernel ───────────────────────────────
	kernelReq := authzkernel.KernelRequest{
		Permission:        permissionID,
		PrincipalClosure:  closure,
		MembershipPaths:   membershipPaths,
		Resource:          resourceCtx,
		CandidateBindings: candidates,
		RoleDefinitions:   roleDefs,
		Restrictions:      restrictions,
		Now:               time.Now(),
	}
	kernelResult := authzkernel.Evaluate(kernelReq)

	// ── Step 8b: delivery_item_grant ──────────────────────────────────
	// A kernel grant never satisfies a deliver request on its own: the
	// association, progeny or skill-default grant for the selected item is
	// required instead. This runs for every credential kind, not only the
	// internal delivery credential, and it is not a Restriction:
	// Restriction.Check sees only the permission ID and cannot tell a role
	// grant from a relationship grant, and the same restrictions are
	// re-applied to relationship candidates at stage 5, where excluding the
	// permission outright would also reject the progeny candidate.
	decision := KernelDecisionToDecision(kernelResult, permissionID)
	kernelAdmits := kernelResult.Allowed
	if kernelAdmits && isDeliverRequest(permissionID, request.Action) {
		excludeKernelGrantForDeliver(&decision)
		kernelAdmits = false
	}

	// ── Step 9: Relationship candidates ───────────────────────────────
	// On a kernel deny, named relationships (owner, ancestor, launcher,
	// progeny, hub-member assign) are evaluated as typed candidates
	// through the common stages in authz_relationship_rules.go:
	// relationship policy, hub-attested ancestry, relationship fact, source
	// activity, and the same restrictions the kernel applied (7a/7b/7c).
	// With Explain, candidates are also evaluated on a kernel allow so the
	// provenance lists them.
	//
	// Candidates run with both memo keys masked. Their stages reach
	// lookups made on behalf of a principal other than the requester (the
	// progeny source user's system authority and project admission, and the
	// source agent's delegation chain), and those must always read the
	// store, never the requester's memoized principals, constraints or
	// edges. The restrictions passed in were already resolved above.
	var relationshipFault bool
	if !kernelAdmits || request.Explain {
		rel := a.EvaluateRelationshipCandidates(MaskAllAuthzMemo(ctx), principal, request.Resource, request.Action, permissionID, restrictions, !request.Explain,
			&relationshipProjectAccess{memo: admissionMemo, requestCtx: ctx})
		// A project-access (stage 2c), tagged relationship-fact (stage 3:
		// IsCurrentHubMember, ProgenySourceFor), or tagged source check
		// (stage 4: RelationshipSourceActive, RelationshipSourceDelegationHolds)
		// lookup fault that leaves the request denied is a resolution error,
		// not a policy fact.
		if !kernelAdmits && rel.accepted == nil && (rel.projectAccessFault || rel.lookupFault) {
			relationshipFault = true
		}
		if !kernelAdmits {
			if rel.accepted != nil {
				kernelProvenance := decision.Provenance
				decision = *rel.accepted
				if request.Explain && kernelProvenance != nil {
					kernelProvenance.DenyReasons = nil
					decision.Provenance = kernelProvenance
				}
			} else if rel.restrictedBy != "" {
				decision.Reason = "relationship grant restricted by " + rel.restrictedBy
				if decision.Provenance != nil {
					decision.Provenance.DenyReasons = append([]string{decision.Reason}, decision.Provenance.DenyReasons...)
				}
			}
		}
		if request.Explain && decision.Provenance != nil {
			decision.Provenance.Relationships = rel.results
		}
	}

	// If the access-constraint load failed (7c), and the outcome is a deny,
	// tag it so callers can distinguish a store fault from a policy fact.
	// This runs regardless of which path produced the deny (kernel or
	// relationship candidates), because the deny-all restriction from 7c
	// applies to both. Step 10 below only overwrites DenyCause on decisions
	// that were allowed at this point, so it cannot clobber this tag.
	if !decision.Allowed && (constraintLoadFailed || relationshipFault) {
		decision.DenyCause = DenyCauseResolutionError
	}

	// ── Step 10: Agent delegation ceiling (post-decision) ────────────
	// Applies to every allowed decision for an agent principal, whatever
	// the grant source (kernel or relationship grant). The ceiling
	// evaluates the exact permission resolved above. A failed lookup
	// denies.
	//
	// A permission with a reviewed resource parent ceiling
	// (ResourceParentCeilingFor) takes that ceiling in place of the chain
	// check: the recorded source must live-hold the parent permission on
	// the exact resource, within the recorded effect ceiling. The chain
	// check would ask whether each delegator holds the decision permission
	// itself, which no delegator does by design. The chain states the chain
	// check denies from what was recorded (an unrecorded or sentinel hop,
	// local development provenance this server does not admit, a missing
	// edge after the backfill or above the agent) still deny such a
	// permission first (parentCeilingChainDeny). The parent ceiling is the
	// only proof for such a permission, so an agent-kind principal whose
	// identity is not an AgentIdentity denies here instead of passing
	// unchecked.
	if m, ok := ResourceParentCeilingFor(permissionID); ok && decision.Allowed && IsAgentPrincipal(principal.Kind) {
		agent, _ := principal.Identity.(principal2.AgentIdentity)
		decision = a.ApplyResourceParentCeiling(MaskAuthzInputs(ctx), m, agent, request.Resource, decision)
	} else if decision.Allowed && IsAgentPrincipal(principal.Kind) {
		if agent, ok := principal.Identity.(principal2.AgentIdentity); ok {
			if GetDelegationCeilingCache(ctx) == nil {
				ctx = ContextWithDelegationCeilingCache(ctx)
			}
			ceilingReq := request
			ceilingReq.bearerRun = nil
			ceilingReq.Principal = principal
			ceilingReq.Permission = permissionID
			var ceilingCause DenyCause
			// The ceiling runs on a masked ctx: CheckDelegationCeiling and
			// everything it reaches for the delegator side (WalkDelegationChainWithCause,
			// ResolveUserDelegatorAuthority/EvaluateUserDelegatorAuthority/
			// UserRelationshipAuthority, MigrationSentinelCeiling,
			// CheckAgentHoldsPermission, IsSystemAdmin/hasActiveSystemRole,
			// GetEffectivePermissions and its constraint loads, GetUser) sees
			// no principal/constraint memo, so the delegator side is
			// genuinely unaffected by this memo (see authz_request_inputs.go,
			// MaskAuthzInputs). Only delegation edges are still shared,
			// through the untouched edges key — safe because edges are keyed
			// by delegate, not by the requesting principal.
			//
			// The chain walk also applies MaskAuthzInputs to its own ctx at
			// entry, so its other caller (RelationshipSourceDelegationHolds,
			// reached from the relationship candidates in step 9, which
			// already run with both memo keys masked) and any future caller
			// get the same guarantee without relying on this call site.
			var hopNote unrecordedHopNote
			// For a hub_delivery principal with Explain, the admission
			// walk's per-hop and provenance-root steps are recorded in
			// ExplainTrace (ptone/scion#2228 part 2b). Every other
			// principal is unchanged: no explain steps are collected.
			var ceilingExplain *[]DecisionStep
			var ceilingTrace []DecisionStep
			if _, hd := principal.Identity.(*HubDeliveryIdentity); hd && request.Explain {
				ceilingExplain = &ceilingTrace
			}
			ceilingAllowed, ceilingReason, ceilingErr := a.CheckDelegationCeiling(MaskAuthzInputs(ctx), ceilingReq, permissionID, agent.ID(), ceilingExplain, &ceilingCause, &hopNote)
			decision.ExplainTrace = append(decision.ExplainTrace, ceilingTrace...)
			if ceilingErr != nil {
				decision.Allowed = false
				decision.Reason = "delegation ceiling check failed (fail-closed): " + ceilingErr.Error()
				decision.DeniedBy = DeniedByDelegationCeiling
				decision.DenyCause = DenyCauseCeilingError
			} else if !ceilingAllowed {
				decision.Allowed = false
				decision.Reason = ceilingReason
				decision.DeniedBy = DeniedByDelegationCeiling
				decision.DenyCause = ceilingCause
				decision.adoptionRemediable = ceilingCause == DenyCauseCeilingUnrecorded && hopNote.adoptable
			} else if strings.HasSuffix(ceilingReason, "("+DescendantReadReasonMarker+")") {
				// Record in the decision that the ceiling admitted a
				// descendant status read (authz_launcher_read.go).
				decision.Reason += " (" + DescendantReadReasonMarker + ")"
			}
		}
	}

	// ── Step 11: Finalize provenance ─────────────────────────────────
	// When Explain=true, include resolution errors and full provenance.
	// When Explain=false, strip provenance to minimal data for performance.
	if decision.Provenance != nil {
		if request.Explain {
			decision.Provenance.Errors = append(decision.Provenance.Errors, resolutionErrors...)
		} else {
			// Non-explain: keep only the minimal provenance (matched grant,
			// deny reason) to avoid serializing large structures.
			decision.Provenance = &DecisionProvenance{
				Permission:      decision.Provenance.Permission,
				Grants:          decision.Provenance.Grants,
				DenyReasons:     decision.Provenance.DenyReasons,
				Restrictions:    []RestrictionProvenance{},
				InactiveGrants:  []GrantDetail{},
				MembershipPaths: []MembershipPathDetail{},
			}
		}
	}

	if decision.Allowed && isScopedUserCredentialKind(credential.Kind) &&
		listRowReadWidened(request, permissionID, credential.Boundary, credential.Ceiling) {
		if decision.Reason == "" {
			decision.Reason = ListRowReadReasonMarker
		} else {
			decision.Reason += " (" + ListRowReadReasonMarker + ")"
		}
	}

	return DecorateDecision(decision, request, principal, credential, AuditPermissionID(request))
}

// DecideFromContext evaluates a request using the authenticated principal and
// credential metadata established by middleware.
func (a *AuthzService) DecideFromContext(ctx context.Context, resource authzkernel.Resource, action authzkernel.Action) Decision {
	return a.Decide(ctx, a.requestFromContext(ctx, resource, action))
}

// AuthorizeReadBatch evaluates read enforcement decisions without converting
// authorization-store failures into denials. Capability projections retain
// their best-effort behavior; list enforcement must fail closed instead.
func (a *AuthzService) AuthorizeReadBatch(ctx context.Context, identity principal2.Identity, resources []authzkernel.Resource) ([]bool, error) {
	return a.authorizeReadBatch(ctx, identity, resources, false)
}

// AuthorizeListReadBatch is AuthorizeReadBatch for choosing the rows of an
// agent list: each decision is marked ListRow (see ListRowReadCeiling) and
// still runs the full evaluation path, one decision per resource.
func (a *AuthzService) AuthorizeListReadBatch(ctx context.Context, identity principal2.Identity, resources []authzkernel.Resource) ([]bool, error) {
	return a.authorizeReadBatch(ctx, identity, resources, true)
}

func (a *AuthzService) authorizeReadBatch(ctx context.Context, identity principal2.Identity, resources []authzkernel.Resource, listRow bool) ([]bool, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	// The memo caches successful loads only, so a store failure still
	// reaches the decision that observed it and fails closed.
	ctx = WithAuthzInputMemo(ctx)
	if a.CallerIdentity(ctx) != identity {
		ctx = principal2.ContextWithIdentity(ctx, identity)
	}
	allowed := make([]bool, len(resources))
	for i := range resources {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		request := a.requestFromContext(ctx, resources[i], authzkernel.ActionRead)
		request.ListRow = listRow
		allowed[i] = a.Decide(ctx, request).Allowed
	}
	return allowed, nil
}

func (a *AuthzService) AuthorizationPrincipals(ctx context.Context, identity principal2.Identity) ([]store.PrincipalRef, error) {
	// Normalize the identity type to canonical form (dev→user,
	// federated_agent→agent, etc.) using the single canonical normalization.
	normalizedType := accessconstraint.NormalizePrincipalType(identity.Type())
	principals := []store.PrincipalRef{{Type: normalizedType, ID: identity.ID()}}
	var (
		groups []string
		err    error
	)
	switch normalizedType {
	case "user":
		groups, err = a.store.GetEffectiveGroups(ctx, identity.ID())
	case "agent":
		groups, err = a.store.GetEffectiveGroupsForAgent(ctx, identity.ID())
	default:
		return principals, nil
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return nil, err
	}
	for _, groupID := range groups {
		principals = append(principals, store.PrincipalRef{Type: "group", ID: groupID})
	}
	return principals, nil
}

// buildMembershipPathChains builds real membership path chains for group
// principals. For each group in the principal closure, it computes the chain
// from the requesting principal through intermediate groups to the target
// group. This replaces the single-element stub paths.
//
// The resulting paths are stored in membershipPaths using typed composite keys.
func (a *AuthzService) buildMembershipPathChains(
	ctx context.Context,
	directPrincipal store.PrincipalRef,
	principals []store.PrincipalRef,
	membershipPaths map[string][]string,
) {
	// Collect all group IDs in the closure.
	groupIDs := make(map[string]bool)
	for _, p := range principals {
		if p.Type == "group" {
			groupIDs[p.ID] = true
		}
	}
	if len(groupIDs) == 0 {
		return
	}

	// Build a child→parent adjacency from the group hierarchy.
	// For each group, get its parent groups and build the reverse mapping.
	childToParents := make(map[string][]string)
	for gid := range groupIDs {
		parents, err := a.store.GetParentGroups(ctx, gid)
		if err != nil {
			// Best-effort: on error, keep the single-element path.
			continue
		}
		for _, parentID := range parents {
			if groupIDs[parentID] {
				childToParents[gid] = append(childToParents[gid], parentID)
			}
		}
	}

	// Identify the principal's direct groups (groups that directly contain
	// the principal, not via other groups).
	directGroups := make(map[string]bool)
	switch directPrincipal.Type {
	case "user", "dev", "federated_user":
		members, err := a.store.GetUserGroups(ctx, directPrincipal.ID)
		if err == nil {
			for _, m := range members {
				if groupIDs[m.GroupID] {
					directGroups[m.GroupID] = true
				}
			}
		}
	case "agent", "federated_agent":
		// For agents, direct groups come from GetEffectiveGroupsForAgent.
		// We cannot distinguish direct vs transitive from the flat list,
		// so we use GetGroupMembership to check direct membership.
		for gid := range groupIDs {
			_, err := a.store.GetGroupMembership(ctx, gid, "agent", directPrincipal.ID)
			if err == nil {
				directGroups[gid] = true
			}
		}
	}

	// For each group, build a path from the direct principal through
	// intermediate groups. Uses BFS to find shortest path.
	principalKey := directPrincipal.Type + ":" + directPrincipal.ID
	for gid := range groupIDs {
		key := "group:" + gid
		if directGroups[gid] {
			// Directly a member: path is [principal, group].
			membershipPaths[key] = []string{principalKey, key}
			continue
		}

		// BFS from direct groups to find a path to gid.
		path := BfsGroupPath(directGroups, gid, childToParents)
		if len(path) > 0 {
			// Prepend the principal.
			fullPath := make([]string, 0, len(path)+1)
			fullPath = append(fullPath, principalKey)
			for _, p := range path {
				fullPath = append(fullPath, "group:"+p)
			}
			membershipPaths[key] = fullPath
		}
		// Otherwise keep the single-element fallback from the closure builder.
	}
}

// BfsGroupPath finds a path from any direct group to the target group using BFS
// over the child→parent adjacency. Returns the path as group IDs (without the
// principal), or nil if no path is found.
func BfsGroupPath(directGroups map[string]bool, target string, childToParents map[string][]string) []string {
	if directGroups[target] {
		return []string{target}
	}

	// Reverse the child→parent map to parent→child for BFS from target.
	parentToChildren := make(map[string][]string)
	for child, parents := range childToParents {
		for _, parent := range parents {
			parentToChildren[parent] = append(parentToChildren[parent], child)
		}
	}

	// BFS from the target backwards through the hierarchy to find a direct group.
	type queueItem struct {
		id   string
		path []string
	}
	visited := map[string]bool{target: true}
	queue := []queueItem{{id: target, path: []string{target}}}

	for len(queue) > 0 {
		current := queue[0]
		queue = queue[1:]

		for _, child := range parentToChildren[current.id] {
			if visited[child] {
				continue
			}
			visited[child] = true
			newPath := make([]string, len(current.path)+1)
			copy(newPath, current.path)
			newPath[len(current.path)] = child

			if directGroups[child] {
				// Found a path. Reverse it to go from direct group to target.
				reversed := make([]string, len(newPath))
				for i, j := 0, len(newPath)-1; i < len(newPath); i, j = i+1, j-1 {
					reversed[i] = newPath[j]
				}
				return reversed
			}
			queue = append(queue, queueItem{id: child, path: newPath})
		}
	}

	return nil
}

// =============================================================================
// Kernel result → Decision conversion
// =============================================================================

// KernelDecisionToDecision converts a KernelDecision to the external Decision type.
func KernelDecisionToDecision(kd authzkernel.KernelDecision, permissionID string) Decision {
	d := Decision{
		Allowed: kd.Allowed,
	}
	if kd.Allowed {
		// R-4 fix: select a granting binding whose role actually contains
		// the requested permission (ContainsRequested==true). Previously,
		// GrantingBindings[0] was used unconditionally, which could name a
		// binding whose role does not contain the granted permission.
		if len(kd.Provenance.GrantingBindings) > 0 {
			gb := kd.Provenance.GrantingBindings[0]
			// Prefer a binding that contains the requested permission.
			for _, candidate := range kd.Provenance.GrantingBindings {
				if candidate.ContainsRequested {
					gb = candidate
					break
				}
			}
			d.Reason = "role binding grant"
			d.MatchedGrant = gb.RoleName
			d.RoleName = gb.RoleName
			d.BindingID = gb.BindingID
			d.Scope = gb.ScopeType
		} else {
			d.Reason = "kernel allow"
		}
	} else {
		if len(kd.Provenance.DenyReasons) > 0 {
			d.Reason = kd.Provenance.DenyReasons[0]
		} else {
			d.Reason = "default deny"
		}
	}

	// Populate DecisionProvenance from the kernel provenance.
	d.Provenance = BuildDecisionProvenance(kd.Provenance)

	return d
}

// BuildDecisionProvenance converts KernelProvenance to the external
// DecisionProvenance type.
func BuildDecisionProvenance(kp authzkernel.KernelProvenance) *DecisionProvenance {
	dp := &DecisionProvenance{
		Permission:           kp.Permission,
		EffectivePermissions: kp.EffectivePermissions,
		DenyReasons:          kp.DenyReasons,
	}

	// Map granting (active) bindings.
	for _, gb := range kp.GrantingBindings {
		dp.Grants = append(dp.Grants, grantProvenanceToDetail(gb))
	}

	// Map rejected (inactive) bindings.
	for _, rb := range kp.RejectedCandidates {
		detail := grantProvenanceToDetail(rb)
		if len(rb.RejectReasons) > 0 {
			detail.InactiveReason = rb.RejectReasons[0]
		}
		dp.InactiveGrants = append(dp.InactiveGrants, detail)
	}

	// Map restrictions with boundary metadata.
	for _, rr := range kp.Restrictions {
		rp := RestrictionProvenance{
			Kind:          rr.Kind,
			Description:   rr.Description,
			Applied:       rr.Applied,
			Detail:        rr.Detail,
			BoundaryName:  rr.BoundaryName,
			BoundaryID:    rr.BoundaryID,
			BoundaryScope: FormatBoundaryScope(rr.BoundaryScopeType, rr.BoundaryScopeID),
		}
		// Separate credential/status restrictions from boundary restrictions.
		if rr.Kind == "credential_scope" || rr.Kind == "delegation_ceiling" || rr.Kind == "suspension" {
			dp.StatusRestrictions = append(dp.StatusRestrictions, rp)
		} else {
			dp.Restrictions = append(dp.Restrictions, rp)
		}
	}

	// Collect unique membership paths from all evaluated bindings.
	seenPaths := make(map[string]bool)
	collectPath := func(gp authzkernel.GrantProvenance) {
		if len(gp.MembershipPath) == 0 {
			return
		}
		targetKey := gp.PrincipalType + ":" + gp.PrincipalID
		if seenPaths[targetKey] {
			return
		}
		seenPaths[targetKey] = true

		kind := "direct"
		if gp.PrincipalType == "group" {
			if len(gp.MembershipPath) > 2 {
				kind = "group_closure"
			} else {
				kind = "group_membership"
			}
		}
		dp.MembershipPaths = append(dp.MembershipPaths, MembershipPathDetail{
			TargetID: targetKey,
			Path:     gp.MembershipPath,
			Kind:     kind,
		})
	}
	for _, gb := range kp.GrantingBindings {
		collectPath(gb)
	}
	for _, rb := range kp.RejectedCandidates {
		collectPath(rb)
	}

	// Ensure non-nil slices for JSON serialization.
	if dp.Grants == nil {
		dp.Grants = []GrantDetail{}
	}
	if dp.InactiveGrants == nil {
		dp.InactiveGrants = []GrantDetail{}
	}
	if dp.Restrictions == nil {
		dp.Restrictions = []RestrictionProvenance{}
	}
	if dp.MembershipPaths == nil {
		dp.MembershipPaths = []MembershipPathDetail{}
	}

	return dp
}

// grantProvenanceToDetail converts a kernel GrantProvenance to a GrantDetail.
func grantProvenanceToDetail(gp authzkernel.GrantProvenance) GrantDetail {
	return GrantDetail{
		BindingID:         gp.BindingID,
		RoleID:            gp.RoleID,
		RoleName:          gp.RoleName,
		ScopeType:         gp.ScopeType,
		ScopeID:           gp.ScopeID,
		PrincipalType:     gp.PrincipalType,
		PrincipalID:       gp.PrincipalID,
		ContainsRequested: gp.ContainsRequested,
		MembershipPath:    gp.MembershipPath,
		Permissions:       gp.Permissions,
		RejectReasons:     gp.RejectReasons,
	}
}

// FormatBoundaryScope formats scope type and ID into a human-readable string.
func FormatBoundaryScope(scopeType, scopeID string) string {
	if scopeType == "" {
		return ""
	}
	if scopeID == "" {
		return scopeType
	}
	return scopeType + ":" + scopeID
}

// =============================================================================
// Relationship grants (replacing legacy bypasses)
// =============================================================================

// Relationship grants are evaluated by EvaluateRelationshipCandidates
// (authz_relationship_rules.go).

// =============================================================================
// Agent synthetic binding construction
// =============================================================================

// BuildAgentSyntheticBindings creates synthetic project-scoped CandidateBindings
// from an agent's JWT token scopes. This translates the agent's token-based
// authority into kernel-evaluable bindings so the agent's project-scoped
// permissions flow through the standard evaluation pipeline.
func (a *AuthzService) BuildAgentSyntheticBindings(agent principal2.AgentIdentity) ([]authzkernel.CandidateBinding, map[string]*authzkernel.RolePermissions) {
	scopes := a.effectiveAgentScopes(agent)
	if len(scopes) == 0 {
		return nil, nil
	}

	// Map scopes to permission IDs.
	permIDs := AgentScopesToPermissionIDs(scopes)
	if len(permIDs) == 0 {
		return nil, nil
	}

	synthRoleID := "synthetic:agent-jwt:" + agent.ID()
	permSet := make(map[string]struct{}, len(permIDs))
	for _, id := range permIDs {
		permSet[id] = struct{}{}
	}

	roleDefs := map[string]*authzkernel.RolePermissions{
		synthRoleID: {
			RoleID:      synthRoleID,
			RoleName:    "agent-jwt-scope",
			ScopeType:   authzkernel.ScopeTypeProject,
			Permissions: permSet,
		},
	}

	candidates := []authzkernel.CandidateBinding{{
		BindingID:        "synthetic:agent-project:" + agent.ID(),
		RoleDefinitionID: synthRoleID,
		PrincipalType:    "agent",
		PrincipalID:      agent.ID(),
		ScopeType:        authzkernel.ScopeTypeProject,
		ScopeID:          agent.ProjectID(),
	}}

	return candidates, roleDefs
}

// EffectiveAgentScopesWith is the single place the ptone/scion#2339
// compatibility rule applies, so every scope-level consumer agrees on what a
// legacy token means. For a genuine pre-split hub JWT
// (cls.LegacyPreSplitAgentJWT) that holds ScopeAgentCreate but not
// ScopeAgentSAAssign, it appends ScopeAgentSAAssign — the same single
// combined scope granted both permissions when the token was minted, so the
// token keeps authorizing what it authorized then. Every other identity's
// scopes pass through unchanged (including when cls is nil, fail closed).
func EffectiveAgentScopesWith(agent principal2.AgentIdentity, cls hubdeps.IdentityClassifier) []principal2.AgentTokenScope {
	scopes := agent.Scopes()
	if cls == nil || !cls.LegacyPreSplitAgentJWT(agent) {
		return scopes
	}
	hasCreate, hasAssign := false, false
	for _, s := range scopes {
		switch s {
		case principal2.ScopeAgentCreate:
			hasCreate = true
		case principal2.ScopeAgentSAAssign:
			hasAssign = true
		}
	}
	if !hasCreate || hasAssign {
		return scopes
	}
	extended := make([]principal2.AgentTokenScope, len(scopes), len(scopes)+1)
	copy(extended, scopes)
	return append(extended, principal2.ScopeAgentSAAssign)
}

// AgentScopesToPermissionIDs maps agent JWT token scopes to canonical
// permission IDs by looking up each scope in the permissions registry. It is
// a pure registry lookup with no compatibility logic of its own — callers
// evaluating an agent's actual authority must pass effectiveAgentScopes(agent)
// rather than agent.Scopes() so the ptone/scion#2339 compatibility rule is
// applied exactly once, upstream of this function.
func AgentScopesToPermissionIDs(scopes []principal2.AgentTokenScope) []string {
	scopeSet := make(map[string]bool, len(scopes))
	for _, s := range scopes {
		scopeSet[string(s)] = true
	}
	var ids []string
	for _, p := range permissions.Registry {
		for _, s := range p.AgentScopes {
			if scopeSet[s] {
				ids = append(ids, p.ID)
				break
			}
		}
	}
	return ids
}

// =============================================================================
// Restriction builders
// =============================================================================

// CeilingRestriction builds a kernel Restriction from a UAT's permission
// ceiling. It defers entirely to FrozenPermissionCeiling.Allows: an empty,
// zero-value, or unknown-version ceiling denies every permission rather
// than lifting the restriction, and no scope ever implies another.
func CeilingRestriction(ceiling permissions.FrozenPermissionCeiling) authzkernel.Restriction {
	return authzkernel.Restriction{
		Kind:        "credential_scope",
		Description: "UAT credential permission ceiling",
		Check: func(permissionID string) bool {
			return ceiling.Allows(permissionID)
		},
	}
}

// agentScopeRestriction builds a kernel Restriction from agent JWT token
// scopes. Only permissions the agent's effective scopes grant are allowed —
// computed via effectiveAgentScopes + AgentScopesToPermissionIDs, the exact
// pipeline step 5b's synthetic binding uses, so the two always agree on what
// a legacy pre-split token (ptone/scion#2339) authorizes — with one
// exception: permissions.PermissionGCPServiceAccountUse is decided against
// the specific resource this restriction was built for
// (AgentGCPServiceAccountUseScopeMatch), never against effectiveAgentScopes's
// map below -- see GcpServiceAccountUseBinding's doc comment for why a static
// list cannot express a per-instance token scope. Every other permission is
// decided by that map alone.
func AgentScopeRestrictionWith(agent principal2.AgentIdentity, resource authzkernel.Resource, cls hubdeps.IdentityClassifier) authzkernel.Restriction {
	scopes := EffectiveAgentScopesWith(agent, cls)
	if len(scopes) == 0 {
		// No scopes: deny everything (fail closed).
		return authzkernel.Restriction{
			Kind:        "credential_scope",
			Description: "agent JWT has no scopes (fail closed)",
		}
	}
	allowed := make(map[string]struct{})
	for _, id := range AgentScopesToPermissionIDs(scopes) {
		allowed[id] = struct{}{}
	}
	return authzkernel.Restriction{
		Kind:        "credential_scope",
		Description: "agent JWT scope restriction",
		Check: func(permissionID string) bool {
			if permissionID == permissions.PermissionGCPServiceAccountUse {
				return AgentGCPServiceAccountUseScopeMatch(agent, permissionID, resource)
			}
			// agent.read has no agent scope. The launcher status read
			// (authz_launcher_read.go) admits it for one stored target.
			if permissionID == PermissionAgentRead && DescendantStatusReadHolds(agent, resource, authzkernel.ActionRead, permissionID) {
				return true
			}
			// agent.update has no agent scope. The creator_label rule
			// (authz_agent_labels.go) admits it for a direct child target on
			// the merge label PATCH routes only.
			if permissionID == PermissionAgentUpdate && CreatorLabelEditHolds(agent, resource, authzkernel.ActionUpdate, permissionID) {
				return true
			}
			_, ok := allowed[permissionID]
			return ok
		},
	}
}

// AgentGCPServiceAccountUseScopeMatch reports whether agent's JWT carries the
// exact per-instance token scope that the
// gcp_service_account.use / gcp_service_account pair requires. It is the one
// place that pair is decided, consulted by both the request-local synthetic
// grant (GcpServiceAccountUseBinding) and the agent-scope restriction above,
// so the two cannot drift apart.
//
// It denies -- never falls back to a broader test -- when permissionID is not
// permissions.PermissionGCPServiceAccountUse, when resource.Type is not
// permissions.ResourceGCPServiceAccount, when resource.ID is empty, or when
// the JWT lacks the exact scope for that ID. Matching is agent.HasScope
// (exact string equality) only: a prefix, wildcard or another account's scope
// does not satisfy it, and the scope string itself is never re-derived --
// GCPTokenScopeForSA (agenttoken.go) is the single source of that format.
func AgentGCPServiceAccountUseScopeMatch(agent principal2.AgentIdentity, permissionID string, resource authzkernel.Resource) bool {
	if agent == nil || permissionID != permissions.PermissionGCPServiceAccountUse {
		return false
	}
	if resource.Type != permissions.ResourceGCPServiceAccount || resource.ID == "" {
		return false
	}
	return agent.HasScope(principal2.GCPTokenScopeForSA(resource.ID))
}

// GcpServiceAccountUseBinding returns a request-local CandidateBinding and its
// RolePermissions when AgentGCPServiceAccountUseScopeMatch holds for this
// exact request; otherwise (nil, nil).
//
// The binding is scoped ScopeTypeSystem so it applies regardless of whether
// the decided gcp_service_account row is itself hub-, project- or
// user-scoped (scopeApplies always admits system scope) -- scope containment
// here is not the point, the per-request resource-ID match already is.
//
// It is built fresh inside Decide() on every call: never cached, and never added
// to the target-agnostic AgentScopesToPermissionIDs (Step 5b's project-scoped
// binding) or to the static AgentScopes set that agentScopeRestriction builds.
// That static set also drives IntersectCredentialCaveats/CanDelegate, which
// decides what an agent may delegate to something it creates -- a grant scoped to
// one resource ID must never be read there as general, delegable
// gcp_service_account.use authority. CanDelegate calls agentScopeRestriction with
// a zero Resource, so AgentGCPServiceAccountUseScopeMatch always denies there and
// gcp_service_account.use is never in an agent's delegable set.
func GcpServiceAccountUseBinding(agent principal2.AgentIdentity, permissionID string, resource authzkernel.Resource) (*authzkernel.CandidateBinding, *authzkernel.RolePermissions) {
	if !AgentGCPServiceAccountUseScopeMatch(agent, permissionID, resource) {
		return nil, nil
	}
	id := "synthetic:agent-gcp-service-account-use:" + agent.ID() + ":" + resource.ID
	role := &authzkernel.RolePermissions{
		RoleID:      id,
		RoleName:    "agent-jwt-gcp-service-account-use",
		ScopeType:   authzkernel.ScopeTypeSystem,
		Permissions: map[string]struct{}{permissions.PermissionGCPServiceAccountUse: {}},
	}
	cb := &authzkernel.CandidateBinding{
		BindingID:        id,
		RoleDefinitionID: id,
		PrincipalType:    "agent",
		PrincipalID:      agent.ID(),
		ScopeType:        authzkernel.ScopeTypeSystem,
	}
	return cb, role
}

// loadAccessConstraintRestrictions loads active access constraints from the
// store and converts them to kernel restrictions. On a load error it fails
// closed by returning a deny-all restriction. Decide (no error return),
// GetEffectivePermissions and GetProjectScopedPermissions call this form and
// keep that behaviour. A caller with its own error return that needs a load
// failure to surface as an error instead should call
// AccessConstraintRestrictions directly; see SystemAuthorityProof and
// CanMintSelector's mint-time helpers.
func (a *AuthzService) loadAccessConstraintRestrictions(
	ctx context.Context,
	closure map[string]struct{},
	resource authzkernel.ResourceContext,
) []authzkernel.Restriction {
	restrictions, err := a.AccessConstraintRestrictions(ctx, closure, resource)
	if err != nil {
		// R-1 fix: deny (fail closed) when constraint loading errors.
		// The design is explicit: "Store or group resolution errors fail
		// closed." Returning a deny-all restriction ensures no over-grant.
		a.logCheckFault(ctx, "access_constraints",
			"failed to load access constraints (fail-closed)", err)
		return []authzkernel.Restriction{{
			Kind:        "access_constraint_error",
			Description: "constraint loading failed (fail-closed)",
			// nil Check denies everything.
		}}
	}
	return restrictions
}

// AccessConstraintRestrictions is loadAccessConstraintRestrictions's
// error-returning form: it loads active access constraints from the store
// and converts them to kernel restrictions, but returns a load error to the
// caller instead of converting it into a deny-all restriction. Use when the
// caller has its own error return and a load failure must surface as an
// error rather than an ordinary denial, as on the ProjectAdmissionForClass
// and CanMintSelector paths. Every other caller should use
// loadAccessConstraintRestrictions.
func (a *AuthzService) AccessConstraintRestrictions(
	ctx context.Context,
	closure map[string]struct{},
	resource authzkernel.ResourceContext,
) ([]authzkernel.Restriction, error) {
	// R-1 fix: page through all constraints instead of capping at 200.
	constraints, err := a.LoadAllAccessConstraints(ctx)
	if err != nil {
		return nil, err
	}
	return RestrictionsFromConstraints(constraints, closure, resource), nil
}

// RestrictionsFromConstraints is AccessConstraintRestrictions after its load:
// it converts the loaded constraints, keeps those that apply to closure in
// the scope resource.ProjectID selects (the system scope when it is empty),
// and returns them as kernel restrictions. It does no I/O, so a caller that
// evaluates many resources in one request can load the table once and call
// this per resource.
func RestrictionsFromConstraints(
	constraints []*store.AccessConstraint,
	closure map[string]struct{},
	resource authzkernel.ResourceContext,
) []authzkernel.Restriction {
	if len(constraints) == 0 {
		return nil
	}

	// Convert store constraints to hub AccessConstraint and filter.
	var hubConstraints []*accessconstraint.AccessConstraint
	for _, sc := range constraints {
		hc := accessconstraint.StoreToHubAccessConstraint(sc)
		if hc != nil {
			hubConstraints = append(hubConstraints, hc)
		}
	}

	// Normalize all closure keys so that dev/federated variants match
	// the canonical "user"/"agent" types used in constraint subjects.
	// The closure already uses typed "type:id" keys; normalization ensures
	// consistency regardless of how the closure was built.
	normalizedClosure := accessconstraint.NormalizeClosureTypes(closure)

	scopeType := ""
	scopeID := ""
	if resource.ProjectID != "" {
		scopeType = authzkernel.ScopeTypeProject
		scopeID = resource.ProjectID
	} else {
		scopeType = authzkernel.ScopeTypeSystem
	}

	applicable := accessconstraint.FilterApplicableConstraints(
		hubConstraints, normalizedClosure,
		scopeType, scopeID,
	)

	// R1 fix: capture time once to avoid TOCTOU between ConstraintsToRestrictions
	// and the enrichment loop. Two separate time.Now() calls could diverge at
	// a constraint's active-window boundary, breaking the positional 1:1
	// correspondence.
	now := time.Now()
	restrictions := accessconstraint.ConstraintsToRestrictions(applicable, now)

	// Enrich restrictions with boundary metadata. ConstraintsToRestrictions
	// builds the Description with constraint name/ID but does not populate the
	// structured boundary fields added for provenance explain. We match each
	// restriction back to its source constraint by position (1:1 correspondence
	// with the applicable list, skipping nil/inactive which ConstraintsToRestrictions
	// also skips — guaranteed identical because we use the same `now` value).
	ri := 0
	for _, c := range applicable {
		if c == nil || !c.IsActive(now) {
			continue
		}
		if ri < len(restrictions) {
			restrictions[ri].BoundaryName = c.Name
			restrictions[ri].BoundaryID = c.ID
			restrictions[ri].BoundaryScopeType = c.Scope.Type
			restrictions[ri].BoundaryScopeID = c.Scope.ID
		}
		ri++
	}

	return restrictions
}

// LoadAllAccessConstraints loads all access constraints by paging through
// the store. R-1 fix: the previous call used a fixed limit of 200 which
// silently truncated constraints beyond that threshold.
func (a *AuthzService) LoadAllAccessConstraints(ctx context.Context) ([]*store.AccessConstraint, error) {
	if cache := mintEligibilityCacheFromContext(ctx); cache != nil {
		cache.mu.Lock()
		if cache.constraintsLoaded {
			all, err := cache.constraints, cache.constraintsErr
			cache.mu.Unlock()
			return all, err
		}
		cache.mu.Unlock()

		all, err := a.loadAllAccessConstraintsUncached(ctx)

		cache.mu.Lock()
		cache.constraintsLoaded = true
		cache.constraints, cache.constraintsErr = all, err
		cache.mu.Unlock()
		return all, err
	}

	// Within an install phase (see authz_request_inputs.go), the constraint
	// slot is consumed only by decide's own access-constraint restriction
	// (AccessConstraintRestrictions, called from decide) and by
	// ResolveListScopes (applyListScopeConstraints). Every other consumer is
	// reached only on a masked ctx:
	//   - decide's relationship candidates run under MaskAllAuthzMemo, which
	//     covers ExecutionProjectAdmission -> ProjectAdmissionForClass ->
	//     SystemAuthorityProof and RelationshipSourceDelegationHolds -> the
	//     delegation chain walk. The one exception is the project-access
	//     stage (RelationshipProjectAccessStage, stage 2c): it evaluates the
	//     requester's own project access, so decide passes it the request
	//     context, and its ProjectTargetAdmission -> ProjectMembershipEvidence
	//     and SystemAuthorityProof -> AccessConstraintRestrictions read the
	//     requester's memoized principals, bindings and constraint slot;
	//   - the delegation ceiling call site and the chain walk itself run
	//     under MaskAuthzInputs, which covers GetEffectivePermissions and
	//     UserRelationshipAuthority;
	//   - CanMintSelector runs under MaskAllAuthzMemo.
	// The access-constraint impact computation (computePrincipalImpact), the
	// material runtime's SystemAuthorityProof call and the handlers that call
	// GetEffectivePermissions are outside every install site. Adding a new
	// consumer requires updating this comment and the store-call recorder
	// test that asserts no masked call observes a memo.
	//
	// On a done ctx the memo is bypassed entirely: today's uncached call
	// is made with today's ctx and its result returned verbatim, and
	// nothing is stored, so post-cancellation behaviour is today's by
	// construction.
	if m := AuthzInputMemoFromContext(ctx); m != nil && ctx.Err() == nil {
		m.mu.Lock()
		if m.constraints != nil {
			all := *m.constraints
			m.mu.Unlock()
			return all, nil
		}
		m.mu.Unlock()

		all, err := a.loadAllAccessConstraintsUncached(ctx)
		if err != nil {
			// Errors are never memoized: a failed load is returned to the
			// caller and not stored, so the next decision retries.
			return nil, err
		}

		m.mu.Lock()
		if m.constraints == nil {
			m.constraints = &all
		}
		stored := *m.constraints
		m.mu.Unlock()
		return stored, nil
	}

	return a.loadAllAccessConstraintsUncached(ctx)
}

// loadAllAccessConstraintsUncached is LoadAllAccessConstraints's body, split
// out so the mint-eligibility cache wrapper above never duplicates this
// logic. Every caller outside a CanMintSelector call (e.g. the ordinary
// Decide path) reaches this directly, with no cache in context, and behaves
// exactly as before.
func (a *AuthzService) loadAllAccessConstraintsUncached(ctx context.Context) ([]*store.AccessConstraint, error) {
	const pageSize = 500
	var all []*store.AccessConstraint
	offset := 0
	for {
		page, err := a.store.ListAccessConstraints(ctx, pageSize, offset)
		if err != nil {
			return nil, err
		}
		all = append(all, page...)
		if len(page) < pageSize {
			break
		}
		offset += len(page)
	}
	return all, nil
}

// =============================================================================
// Permission resolution
// =============================================================================

// Permission resolution for requests without an explicit permission lives
// in authz_permission_resolver.go (ResolveResourcePermission).

// =============================================================================
// Helper functions
// =============================================================================

func IsAgentPrincipal(kind authzkernel.PrincipalKind) bool {
	return kind == authzkernel.PrincipalKindAgent || kind == authzkernel.PrincipalKindFederatedAgent
}

func isUserPrincipal(kind authzkernel.PrincipalKind) bool {
	return kind == authzkernel.PrincipalKindUser || kind == authzkernel.PrincipalKindDev || kind == authzkernel.PrincipalKindFederatedUser
}

// isRecognizedPrincipalKind reports whether kind is one of the classifications
// principalContextForIdentity can produce for a known identity type. An empty
// kind (a nil identity, or an identity of an unrecognized concrete type) is
// not recognized, and neither is any string a caller might supply that isn't
// one of these constants.
func isRecognizedPrincipalKind(kind authzkernel.PrincipalKind) bool {
	switch kind {
	case authzkernel.PrincipalKindUser, authzkernel.PrincipalKindAgent, authzkernel.PrincipalKindFederatedUser,
		authzkernel.PrincipalKindFederatedAgent, authzkernel.PrincipalKindFederatedService, authzkernel.PrincipalKindBroker, authzkernel.PrincipalKindDev,
		authzkernel.PrincipalKindAgentDelegated, authzkernel.PrincipalKindVisitor:
		return true
	default:
		return false
	}
}

// isRecognizedCredentialKind reports whether kind is one of the
// classifications credentialContextForIdentity can produce for a known
// identity type. An empty kind (a nil identity, or an identity of an
// unrecognized concrete type) is not recognized.
func isScopedUserCredentialKind(kind principal2.CredentialKind) bool {
	return kind == principal2.CredentialKindUAT || kind == principal2.CredentialKindOAuth
}

func isRecognizedCredentialKind(kind principal2.CredentialKind) bool {
	switch kind {
	case principal2.CredentialKindInteractive, principal2.CredentialKindUAT, principal2.CredentialKindOAuth,
		principal2.CredentialKindAgentJWT, principal2.CredentialKindFederation, principal2.CredentialKindBroker,
		principal2.CredentialKindDev, principal2.CredentialKindHubDelivery, principal2.CredentialKindDelegatedAgent:
		return true
	default:
		return false
	}
}

// suppliedCredentialCompatible reports whether a caller-supplied
// Credential.Kind may stand in for an identity's own derived classification.
// It is admitted only when:
//
//  1. supplied equals derived; or
//  2. principal.Kind is PrincipalKindUser, derived is CredentialKindInteractive
//     (a plain local user, not a *ScopedUserIdentity — that derives UAT and so
//     only ever reaches case 1), and supplied is CredentialKindUAT — a
//     narrowing overlay used by recorded/reconstructed UAT evaluation. Every
//     UAT scope, boundary, and live-authority check still applies to the
//     supplied credential itself; this predicate only admits it past this
//     gate; or
//  3. the same principal/derived precondition as case 2, supplied is
//     CredentialKindBroker, and ctx proves BrokerAuthMiddleware (or its
//     audited variant) resolved this exact principal on behalf of the
//     authenticated broker named by supplied — see
//     brokerOnBehalfOfAuthorizes. The broker credential remains effective for
//     the rest of Decide, so route/credential restrictions still apply.
//
// Nothing else passes: dev is not in the UAT/broker exception (a used UAT or
// broker-on-behalf-of grant represents its local user owner, not dev's
// token-issuing power), CredentialKindHubDelivery is compatible by equality
// only (case 1) — it is not in the user/interactive UAT overlay and not in
// broker on-behalf-of — and an unrecognized derived identity never reaches
// this predicate — it denies earlier, on the unrecognized-kind check. This
// consumes ctx provenance for case 3, not just the two kinds, so a caller
// cannot admit the broker exception by supplying CredentialKindBroker alone.
func SuppliedCredentialCompatibleWith(ctx context.Context, callers hubdeps.Callers, principal authzkernel.PrincipalContext, derived, supplied principal2.CredentialContext) bool {
	if supplied.Kind == derived.Kind {
		return true
	}
	if principal.Kind != authzkernel.PrincipalKindUser || derived.Kind != principal2.CredentialKindInteractive {
		return false
	}
	switch supplied.Kind {
	case principal2.CredentialKindUAT:
		return true
	case principal2.CredentialKindBroker:
		return BrokerOnBehalfOfAuthorizesWith(ctx, callers, principal, supplied)
	default:
		return false
	}
}

// brokerOnBehalfOfAuthorizes reports whether ctx proves that the authenticated
// broker acted on behalf of exactly the principal being evaluated, naming
// exactly the broker identified by supplied. It requires ALL of:
//   - the broker identity marker (contextWithBrokerIdentity), installed for
//     every HMAC-authenticated broker request;
//   - the dedicated BrokerOnBehalfOf marker, installed only after HMAC
//     verification and a successful resolveOnBehalfOf — never by a bare or
//     invalid header;
//   - supplied.ID equal to both the marker's BrokerID and the ctx broker
//     identity's own ID;
//   - the ctx broker identity's Type() equal to the expected broker
//     credential type ("broker"), and supplied.Type equal to it too;
//   - the ctx effective identity (GetIdentityFromContext) has the same ID as
//     principal — the on-behalf-of substitution named exactly this principal,
//     not merely some local user.
//
// A header alone, a fabricated CredentialKindBroker with no marker, or a
// context authenticated for a different principal never qualifies: this reads
// ctx provenance the middleware sets, not the supplied kind by itself.
func BrokerOnBehalfOfAuthorizesWith(ctx context.Context, callers hubdeps.Callers, principal authzkernel.PrincipalContext, supplied principal2.CredentialContext) bool {
	if callers == nil {
		return false
	}
	broker := callers.Broker(ctx)
	// isNilIdentity, not broker == nil: BrokerIdentity embeds Identity, so a
	// typed-nil concrete broker identity (see isNilIdentity) is a non-nil
	// interface value and would otherwise reach broker.Type() below.
	if principal2.IsNilIdentity(broker) || broker.Type() != "broker" || supplied.Type != "broker" {
		return false
	}
	obo, ok := principal2.BrokerOnBehalfOfFromContext(ctx)
	if !ok || obo.BrokerID == "" {
		return false
	}
	// isNilIdentity, not obo.Broker == nil, for the same reason: obo.Broker is
	// a BrokerIdentity and a typed-nil value here would otherwise reach
	// obo.Broker.ID() below.
	if obo.BrokerID != broker.ID() || principal2.IsNilIdentity(obo.Broker) || obo.Broker.ID() != broker.ID() {
		return false
	}
	effective := callers.Identity(ctx)
	if effective == nil || principal.ID == "" || effective.ID() != principal.ID {
		return false
	}
	return supplied.ID == broker.ID()
}

// ClassifyPrincipal classifies identity into its PrincipalKind by concrete
// type — a type assertion switch, never identity.Type(). Type() is
// informational only (see its doc comment): any concrete type, including one
// this package has not classified, is free to return "user", "agent", or any
// other string, and must not thereby be admitted as if it were the classified
// type that string names.
//
// Native arms classify principal-owned (*AuthenticatedUser, *ScopedUserIdentity)
// and authz-owned (*HubDeliveryIdentity, *DelegatedAgentIdentity) concrete
// types. Hub-owned types are delegated to cls (hubdeps.IdentityClassifier) when
// non-nil. A nil cls, a nil or typed-nil identity, or an unrecognized concrete
// type leaves Kind empty, which Decide's fail-closed classification check
// denies rather than falling through to any implicit default.
func ClassifyPrincipal(identity principal2.Identity, cls hubdeps.IdentityClassifier) authzkernel.PrincipalContext {
	if principal2.IsNilIdentity(identity) {
		return authzkernel.PrincipalContext{}
	}
	switch identity.(type) {
	case *principal2.AuthenticatedUser, *principal2.ScopedUserIdentity:
		return authzkernel.PrincipalContext{Kind: authzkernel.PrincipalKindUser, ID: identity.ID(), Identity: identity}
	case *HubDeliveryIdentity:
		return authzkernel.PrincipalContext{Kind: authzkernel.PrincipalKindAgent, ID: identity.ID(), Identity: identity}
	case *DelegatedAgentIdentity:
		// By concrete type only: a Type() of "agent_delegated" on any other
		// type classifies to nothing.
		return authzkernel.PrincipalContext{Kind: authzkernel.PrincipalKindAgentDelegated, ID: identity.ID(), Identity: identity}
	default:
		if cls != nil {
			if pc, _, ok := cls.Contexts(identity); ok {
				return pc
			}
		}
		return authzkernel.PrincipalContext{ID: identity.ID(), Identity: identity}
	}
}

// ClassifyCredential classifies identity into its CredentialKind by concrete
// type, for the same reason ClassifyPrincipal does: a caller-defined or
// otherwise unclassified type's Type() string must never stand in for
// classification. The typed-nil *ScopedUserIdentity guard stays first: any
// UAT-backed identity is CredentialKindUAT regardless of what its underlying
// UserIdentity's concrete type is. Native arms classify principal-owned and
// authz-owned types; hub-owned types are delegated to cls when non-nil. Every
// other identity (including a nil cls on a hub-owned type, nil, other
// typed-nil pointers, and unrecognized types) returns an empty Kind, which
// Decide's fail-closed classification check denies.
func ClassifyCredential(identity principal2.Identity, cls hubdeps.IdentityClassifier) principal2.CredentialContext {
	// A typed-nil *ScopedUserIdentity returns Kind == CredentialKindUAT with a
	// zero Ceiling, not the empty context the other typed-nil types get. A
	// caller may supply this CredentialContext independently of
	// Principal.Identity, so Decide's missing-principal check does not cover
	// it; an empty Kind would skip Decide's
	// suppliedCredentialCompatible/ceiling check, while a UAT Kind with a
	// zero Ceiling denies every permission (ptone/scion#2143).
	if v, ok := identity.(*principal2.ScopedUserIdentity); ok && v == nil {
		return principal2.CredentialContext{Kind: principal2.CredentialKindUAT}
	}
	if principal2.IsNilIdentity(identity) {
		return principal2.CredentialContext{}
	}
	switch v := identity.(type) {
	case *principal2.ScopedUserIdentity:
		// The typed-nil case is handled by the guard above, before this
		// switch is reached, so v is guaranteed non-nil here and
		// v.Boundary() cannot dereference a nil receiver.
		boundary := v.Boundary()
		cc := principal2.CredentialContext{Kind: v.CredentialKind(), ID: v.CredentialID(), ProjectID: boundary.ProjectID, Boundary: &boundary, Scopes: v.ScopedScopes(), Ceiling: v.Ceiling()}
		// Carry the descriptive decoration, if ValidateToken attached one,
		// through to the credential context. This is the single copy point;
		// decoration is never otherwise derived here. Decoration() already
		// returns a deep copy, so this assignment cannot alias the
		// identity's stored value.
		cc.Decoration = v.Decoration()
		return cc
	case *principal2.AuthenticatedUser:
		return principal2.CredentialContext{Kind: principal2.CredentialKindInteractive, Type: identity.Type()}
	case *HubDeliveryIdentity:
		// No ID: a delivery credential carries no JTI.
		return principal2.CredentialContext{Kind: principal2.CredentialKindHubDelivery}
	case *DelegatedAgentIdentity:
		// Never interactive, UAT or agent JWT. Boundary and Ceiling come
		// from the grant and the credential row.
		boundary := v.Boundary()
		return principal2.CredentialContext{Kind: principal2.CredentialKindDelegatedAgent, ID: v.CredentialID(), ProjectID: boundary.ProjectID, Boundary: &boundary, Ceiling: v.Ceiling()}
	default:
		if cls != nil {
			if _, cc, ok := cls.Contexts(identity); ok {
				return cc
			}
		}
		return principal2.CredentialContext{}
	}
}

// DecorateDecision finalizes a Decision with principal/credential attribution,
// the audit-recorded permission ID, and the request's Actor and Purpose.
// Every decide return path goes through it, so Actor and Purpose are
// recorded on every decision (and on its provenance when present). permID
// is a value from AuditPermissionID(request), never independently derived
// here.
func DecorateDecision(decision Decision, request AuthzRequest, principal authzkernel.PrincipalContext, credential principal2.CredentialContext, permID string) Decision {
	decision.Actor = request.Actor
	decision.Purpose = request.Purpose
	if decision.Provenance != nil {
		decision.Provenance.Actor = request.Actor
		decision.Provenance.Purpose = request.Purpose
	}
	decision.PrincipalKind = principal.Kind
	decision.PrincipalID = principal.ID
	decision.principalDecorated = true
	decision.CredentialID = credential.ID
	decision.CredentialType = credential.Type
	decision.CredentialKind = string(credential.Kind)
	decision.PermissionID = permID
	if decision.MatchedPolicy == "" {
		decision.MatchedPolicy = decision.BindingID
	}
	if decision.MatchedGrant == "" {
		decision.MatchedGrant = decision.RoleName
	}
	return decision
}

// AuditPermissionID returns the permission ID decision audit records: the
// exact caller-supplied AuthzRequest.Permission, and only when it is a
// canonical ID in the permissions registry. It is never derived from
// Resource/Action, and never an unregistered string — ruling Q7 forbids
// certifying an ID that does not exist in the catalog. Empty when the
// caller supplied no Permission, or supplied one the registry does not
// recognize.
func AuditPermissionID(request AuthzRequest) string {
	if request.Permission != "" && IsKnownPermission(request.Permission) {
		return request.Permission
	}
	return ""
}

// EnforceUATConstraints applies the bearer gate (EvaluateBearerGate) to a
// request presented with a ScopedUserIdentity, using the identity's own
// boundary and ceiling and no collection-level evidence. It returns a deny
// Decision when the request falls outside the token's boundary, ceiling, or
// the holder's current project access, and nil otherwise. permissionID is
// the canonical permission Decide resolved for the request.
func (a *AuthzService) EnforceUATConstraints(ctx context.Context, principal authzkernel.PrincipalContext, scoped *principal2.ScopedUserIdentity, resource authzkernel.Resource, action authzkernel.Action, permissionID string) *Decision {
	in := bearerGateInputs{missing: true}
	if scoped != nil {
		in = bearerGateInputs{boundary: scoped.Boundary(), ceiling: scoped.Ceiling()}
	}
	return a.EvaluateBearerGate(ctx, principal, in, resource, TargetScopeEvidence{}, action, permissionID, nil, nil)
}

// CanAccessAsAncestor checks if the principal appears in the resource's ancestry chain.
// This provides transitive access: any ancestor (human or agent) in the creation
// chain can access the resource.
func CanAccessAsAncestor(principalID string, resource authzkernel.Resource) bool {
	for _, id := range resource.Ancestry {
		if id == principalID {
			return true
		}
	}
	return false
}

// ProjectIDForResource returns the project ID a resource belongs to, or "" if the
// resource is not project-scoped. A project resource maps to its own ID; any
// resource with ParentType="project" maps to its ParentID.
func ProjectIDForResource(r authzkernel.Resource) string {
	if r.Type == "project" {
		return r.ID
	}
	if r.ParentType == "project" {
		return r.ParentID
	}
	return ""
}

// IsSystemAdmin checks whether the given user has a system-scoped super-admin
// role binding. Uses the batched query path.
func (a *AuthzService) IsSystemAdmin(ctx context.Context, userID string) bool {
	return a.hasActiveSystemRole(ctx, userID, store.SystemRoleSuperAdmin)
}

// IsHubAdmin checks whether the given user has a system-scoped hub-admin
// role binding.
func (a *AuthzService) IsHubAdmin(ctx context.Context, userID string) bool {
	return a.hasActiveSystemRole(ctx, userID, store.SystemRoleHubAdmin)
}

func (a *AuthzService) hasActiveSystemRole(ctx context.Context, userID, roleName string) bool {
	if userID == "" {
		return false
	}
	now := time.Now()
	principals := []store.PrincipalRef{{Type: "user", ID: userID}}
	groups, err := a.store.GetEffectiveGroups(ctx, userID)
	if err == nil {
		for _, gid := range groups {
			principals = append(principals, store.PrincipalRef{Type: "group", ID: gid})
		}
	}
	bindings, err := a.store.ListRoleBindingsForPrincipals(ctx, principals, nil, nil)
	if err != nil {
		return false
	}
	for _, b := range bindings {
		if b.ScopeType != store.RoleScopeSystem {
			continue
		}
		if !IsBindingActive(b, now) {
			continue
		}
		rd, err := a.store.GetRoleDefinition(ctx, b.RoleDefinitionID)
		if err != nil {
			continue
		}
		if rd.Name == roleName {
			return true
		}
	}
	return false
}

// IsBindingActive checks whether a store RoleBinding is active at now
// based on its notBefore/expiresAt fields. It delegates to
// BindingActivationOK so it applies exactly the kernel's rule
// (evaluateActivation): an unset bound is unbounded, notBefore is
// inclusive, expiresAt is exclusive, and a zero now with any bound set is
// inactive.
func IsBindingActive(b *store.RoleBinding, now time.Time) bool {
	return BindingActivationOK(b, now)
}

// HubMembersSlug is the slug of the seeded hub-members group.
const HubMembersSlug = "hub-members"

// IsCurrentHubMember reports whether the user is a current member of the
// hub-members group. A non-ErrNotFound store failure is returned as an error
// so callers can distinguish a lookup fault from non-membership.
func (a *AuthzService) IsCurrentHubMember(ctx context.Context, userID string) (bool, error) {
	if userID == "" {
		return false, nil
	}
	if a.store == nil {
		return false, errors.New("store not available")
	}
	// An admin-kind test identity counts only while its kind is enabled
	// and it has not expired (the same decide-time rule as the admin
	// clamp); a kind read error denies and is returned as a lookup fault.
	live, err := a.TestAdminPrincipalLive(ctx, userID)
	if err != nil {
		return false, err
	}
	if !live {
		return false, nil
	}
	group, err := a.store.GetGroupBySlug(ctx, HubMembersSlug)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	_, err = a.store.GetGroupMembership(ctx, group.ID, store.GroupMemberTypeUser, userID)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return true, nil
}

// TestAdminPrincipalLive reports whether userID may hold authority under
// the admin-kind decide-time rule: true for any principal that is not an
// admin-kind test identity; for an admin kind, only while its kind is
// enabled on this hub and its expiry is in the future (ClampTestAdmin's
// rule, for decisions that do not read role bindings). The kind is read
// through KindForPrincipal; an error is returned and callers deny.
func (a *AuthzService) TestAdminPrincipalLive(ctx context.Context, userID string) (bool, error) {
	k, err := a.KindForPrincipal(ctx, userID)
	if err != nil {
		return false, err
	}
	if !k.IsTestAdmin() {
		return true, nil
	}
	c := a.KindCache()
	if c == nil {
		return false, nil
	}
	return c.adminTierEnabled(k.Kind) && k.ExpiresAt != nil && c.clock().Before(*k.ExpiresAt), nil
}

// IsProjectOwner checks whether the user has an active, direct project-owner
// RoleBinding in the given project. Group-derived bindings are excluded per
// the "direct user only" design invariant for ownership roles, and activation
// lifecycle (NotBefore/ExpiresAt) is enforced to match the Mine resolver's
// semantics.
//
// C0-CONTAINMENT: F-QA-02 — this function restricts to owner-only. The
// pre-existing IsProjectOwnerOrAdmin allowed admins to manage membership,
// which the C0 exit gate disallows. Contract decision to relax: Phase 1
// governance matrix.
func (a *AuthzService) IsProjectOwner(ctx context.Context, userID, projectID string) bool {
	if userID == "" || projectID == "" {
		return false
	}

	// Query direct-user-only bindings (no group expansion).
	bindings, err := a.store.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, userID)
	if err != nil || len(bindings) == 0 {
		return false
	}

	// Resolve the project-owner role definition once per call.
	ownerRoleDef, err := a.store.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
	if err != nil || ownerRoleDef == nil {
		return false
	}

	now := time.Now()
	for _, rb := range bindings {
		if rb.ScopeType != store.RoleScopeProject || rb.ScopeID != projectID {
			continue
		}
		if rb.RoleDefinitionID != ownerRoleDef.ID {
			continue
		}
		// Activation lifecycle: binding must be currently active.
		if !IsBindingActive(rb, now) {
			continue
		}
		return true
	}
	return false
}

// ActiveDirectProjectRoles returns the role names of userID's active
// (IsBindingActive), direct user-principal bindings on projectID of roles
// that confer membership (ConfersProjectMembership), read
// through st. With clamp set the bindings are passed through the test
// identity clamps with authz's wiring (ClampBindingsForUser), for a store
// handle outside the authorization service; without it st must be the
// authorization service's own clamped store. It replaces the unclamped,
// unfiltered GetProjectMembership on decision paths. A read or kind error,
// or a nil store, is returned; callers deny.
func ActiveDirectProjectRoles(ctx context.Context, st store.Store, authz *AuthzService, clamp bool, userID, projectID string) (map[string]bool, error) {
	if st == nil {
		return nil, errors.New("active direct project roles: no store")
	}
	memo := AuthzInputMemoFromContext(ctx)
	var (
		bindings []*store.RoleBinding
		err      error
		ok       bool
	)
	if memo != nil && ctx.Err() == nil {
		bindings, ok = memo.lookupDirectUserBindings(userID, clamp)
	}
	if !ok {
		bindings, err = st.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, userID)
		if err != nil {
			return nil, err
		}
		if clamp {
			if bindings, err = ClampBindingsForUser(ctx, st, authz, userID, bindings); err != nil {
				return nil, err
			}
		}
		if memo != nil && ctx.Err() == nil {
			memo.storeDirectUserBindings(userID, clamp, bindings)
		}
	}
	now := time.Now()
	roles := map[string]bool{}
	for _, b := range bindings {
		if b == nil || b.ScopeType != store.RoleScopeProject || b.ScopeID != projectID || !IsBindingActive(b, now) {
			continue
		}
		rd, err := memo.getRoleDefinition(ctx, st, b.RoleDefinitionID)
		if err != nil {
			return nil, err
		}
		// Callers decide membership and ownership from these names, so a
		// role that does not confer membership (project-visitor) is left
		// out.
		// Only built-in membership roles (system rows) are named: a custom
		// role that holds a built-in name is not one (ptone/scion#5519).
		if rd.ConfersProjectMembership() && store.IsBuiltInProjectMembershipRoleDef(rd) {
			roles[rd.Name] = true
		}
	}
	return roles, nil
}

// IsProjectOwnerOrAdmin reports whether the user has project-owner or
// project-admin role in the given project. Uses the batched query path.
func (a *AuthzService) IsProjectOwnerOrAdmin(ctx context.Context, userID, projectID string) bool {
	if userID == "" || projectID == "" {
		return false
	}

	// 1. Direct user membership: the user's active project bindings, read
	// through the clamped store (so the test identity clamps apply).
	roles, err := ActiveDirectProjectRoles(ctx, a.store, nil, false, userID, projectID)
	if err == nil && (roles[store.ProjectRoleOwner] || roles[store.ProjectRoleAdmin]) {
		return true
	}

	// 2. Group-expanded: check if any of the user's groups have owner/admin
	//    role binding on this project.
	groupIDs, err := a.store.GetEffectiveGroups(ctx, userID)
	if err != nil || len(groupIDs) == 0 {
		return false
	}

	// Build principals for batched query. The user principal is listed
	// with its groups, so the test identity clamps see the user (they key
	// on a user principal in the list); only group-held bindings count
	// below.
	principals := []store.PrincipalRef{{Type: store.RoleBindingPrincipalUser, ID: userID}}
	for _, gid := range groupIDs {
		principals = append(principals, store.PrincipalRef{Type: "group", ID: gid})
	}
	bindings, err := a.store.ListRoleBindingsForPrincipals(ctx, principals, nil, nil)
	if err != nil {
		return false
	}
	now := time.Now()
	for _, b := range bindings {
		if b.PrincipalType != store.RoleBindingPrincipalGroup {
			continue
		}
		if b.ScopeType != store.RoleScopeProject || b.ScopeID != projectID {
			continue
		}
		if !IsBindingActive(b, now) {
			continue
		}
		rd, err := a.store.GetRoleDefinition(ctx, b.RoleDefinitionID)
		if err != nil {
			continue
		}
		if rd.System && (rd.Name == store.ProjectRoleOwner || rd.Name == store.ProjectRoleAdmin) {
			return true
		}
	}
	return false
}

// GetEffectivePermissions resolves the set of permission IDs granted to a
// principal via role bindings. Uses the batched query path.
func (a *AuthzService) GetEffectivePermissions(ctx context.Context, principalType, principalID string, scopeType, scopeID string) ([]string, error) {
	// Normalize principal type: dev/federated variants resolve groups
	// through the same paths as user/agent and must be treated identically
	// for constraint matching and group expansion.
	normalizedType := accessconstraint.NormalizePrincipalType(principalType)

	// Build principals: direct principal + group-expanded.
	principals := []store.PrincipalRef{{Type: normalizedType, ID: principalID}}
	var groupIDs []string
	var err error
	switch normalizedType {
	case store.RoleBindingPrincipalUser:
		groupIDs, err = a.store.GetEffectiveGroups(ctx, principalID)
	case store.RoleBindingPrincipalAgent:
		groupIDs, err = a.store.GetEffectiveGroupsForAgent(ctx, principalID)
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		// Fail closed: group resolution failure means we cannot evaluate
		// group_closure constraints correctly. Return empty permissions
		// rather than silently skipping group constraints.
		a.logCheckFault(ctx, "effective_permissions_groups",
			"failed to get effective groups for permission expansion (fail-closed)", err,
			"principalType", principalType, "principalID", principalID)
		return nil, fmt.Errorf("group resolution failed (fail-closed): %w", err)
	}
	for _, gid := range groupIDs {
		principals = append(principals, store.PrincipalRef{Type: "group", ID: gid})
	}

	// Use batched query.
	bindings, err := a.store.ListRoleBindingsForPrincipals(ctx, principals, nil, nil)
	if err != nil {
		return nil, err
	}

	// R-2 fix: filter bindings through activation checks (notBefore/expiresAt)
	// and apply AccessConstraint restrictions. Previously, expired/future
	// bindings were counted and constraints were never intersected.
	now := time.Now()
	seen := make(map[string]bool)
	var result []string
	for _, b := range bindings {
		// Filter by scope.
		if b.ScopeType == store.RoleScopeProject {
			if scopeType != store.RoleScopeProject || b.ScopeID != scopeID {
				continue
			}
		}
		// R-2: Check activation — skip expired and not-yet-active bindings.
		cb := &authzkernel.CandidateBinding{
			BindingID: b.ID,
		}
		cb.NotBefore, cb.ExpiresAt = CandidateActivationBounds(b)
		activation := authzkernel.EvaluateActivation(cb, now)
		if !activation.Active {
			continue
		}

		rd, err := a.store.GetRoleDefinition(ctx, b.RoleDefinitionID)
		if err != nil {
			a.logCheckFault(ctx, "effective_permissions_role_def",
				"failed to resolve role definition for binding", err,
				"binding_id", b.ID, "role_definition_id", b.RoleDefinitionID)
			continue
		}
		for _, permID := range rd.Permissions {
			if !seen[permID] {
				seen[permID] = true
				result = append(result, permID)
			}
		}
	}

	// R-2: Apply AccessConstraint intersection. Load constraints and remove
	// permissions that are excluded by any applicable constraint.
	if len(result) > 0 {
		closure := make(map[string]struct{}, len(principals))
		for _, p := range principals {
			closure[p.Type+":"+p.ID] = struct{}{}
		}
		resourceCtx := authzkernel.ResourceContext{}
		if scopeType == store.RoleScopeProject {
			resourceCtx.ProjectID = scopeID
		}
		restrictions := a.loadAccessConstraintRestrictions(ctx, closure, resourceCtx)
		if len(restrictions) > 0 {
			var filtered []string
			for _, permID := range result {
				blocked := false
				for _, r := range restrictions {
					if r.Check == nil || !r.Check(permID) {
						blocked = true
						break
					}
				}
				if !blocked {
					filtered = append(filtered, permID)
				}
			}
			result = filtered
		}
	}

	return result, nil
}

// GetProjectScopedPermissions returns only the permissions that the principal
// holds through project-scoped role bindings for the given project. System-
// scoped bindings are excluded: hub or system authority must not enlarge a
// project-scoped token. Not called from production code; retained because
// authz_boundary_test.go pins its binding-resolution parity with
// ProjectScopedPermissionsStrict.
//
// The method retains group-expanded principals, activation-window filtering,
// and AccessConstraint reduction — exactly as GetEffectivePermissions does —
// but only considers bindings where ScopeType == "project" && ScopeID == projectID.
// Shares its group/binding resolution (projectScopedGrants, authz_boundary.go)
// with ProjectScopedPermissionsStrict, CanMintSelector's flat-role mint path's
// error-returning counterpart; this function keeps a deny-all restriction on
// a constraint-table load failure rather than returning an error.
func (a *AuthzService) GetProjectScopedPermissions(ctx context.Context, principalType, principalID, projectID string) ([]string, error) {
	perms, closure, err := a.projectScopedGrants(ctx, principalType, principalID, projectID)
	if err != nil {
		return nil, err
	}
	if len(perms) == 0 {
		return perms, nil
	}
	restrictions := a.loadAccessConstraintRestrictions(ctx, closure, authzkernel.ResourceContext{ProjectID: projectID})
	return applyRestrictions(perms, restrictions), nil
}
