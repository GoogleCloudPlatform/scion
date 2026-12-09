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

package hub

// Aliases for symbols moved to
// github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz
// by hack/pkgmove, so existing references in package hub keep compiling.

import (
	"context"
	"log/slog"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubdeps"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type (
	AgentAuthorityOptions            = authz.AgentAuthorityOptions
	AgentDelegationAdmission         = authz.AgentDelegationAdmission
	AgentDelegationAttribution       = authz.AgentDelegationAttribution
	AgentDelegationHooks             = authz.AgentDelegationHooks
	AuthzRequest                     = authz.AuthzRequest
	AuthzService                     = authz.AuthzService
	BearerEvaluation                 = authz.BearerEvaluation
	BearerOptions                    = authz.BearerOptions
	Capabilities                     = authz.Capabilities
	ChainCeiling                     = authz.ChainCeiling
	Decision                         = authz.Decision
	DecisionActor                    = authz.DecisionActor
	DecisionAuditEmitter             = authz.DecisionAuditEmitter
	DecisionProvenance               = authz.DecisionProvenance
	DecisionStep                     = authz.DecisionStep
	DelegatedAgentIdentity           = authz.DelegatedAgentIdentity
	DelegatedRequestState            = authz.DelegatedRequestState
	DelegatedRouteID                 = authz.DelegatedRouteID
	DelegatedRouteTarget             = authz.DelegatedRouteTarget
	DeniedBy                         = authz.DeniedBy
	DenyCause                        = authz.DenyCause
	EffectivePermissionBoundaryRef   = authz.EffectivePermissionBoundaryRef
	EffectivePermissionEntry         = authz.EffectivePermissionEntry
	EffectivePermissionGrant         = authz.EffectivePermissionGrant
	EffectivePermissionGrantScope    = authz.EffectivePermissionGrantScope
	EffectivePermissionGroupVia      = authz.EffectivePermissionGroupVia
	EffectivePermissionPrincipal     = authz.EffectivePermissionPrincipal
	EffectivePermissionRemoved       = authz.EffectivePermissionRemoved
	EffectivePermissionRoleRef       = authz.EffectivePermissionRoleRef
	EffectivePermissionScope         = authz.EffectivePermissionScope
	EffectivePermissionSet           = authz.EffectivePermissionSet
	EffectiveScope                   = authz.EffectiveScope
	EffectiveStatusGate              = authz.EffectiveStatusGate
	EvaluationDetail                 = authz.EvaluationDetail
	ExecutionSourceResolver          = authz.ExecutionSourceResolver
	GrantDescriptor                  = authz.GrantDescriptor
	GrantDetail                      = authz.GrantDetail
	GrantType                        = authz.GrantType
	LaunchDeliveryCensusReport       = authz.LaunchDeliveryCensusReport
	LaunchDeliveryCensusRow          = authz.LaunchDeliveryCensusRow
	LaunchDeliveryEdgeFacts          = authz.LaunchDeliveryEdgeFacts
	LaunchDeliveryUATFacts           = authz.LaunchDeliveryUATFacts
	LaunchDeliveryVerdict            = authz.LaunchDeliveryVerdict
	ListFilterCollector              = authz.ListFilterCollector
	ListScopeResult                  = authz.ListScopeResult
	MaterialPurpose                  = authz.MaterialPurpose
	MembershipPathDetail             = authz.MembershipPathDetail
	MintDenialReason                 = authz.MintDenialReason
	OTelLegacyAdoptedFallbackMetrics = authz.OTelLegacyAdoptedFallbackMetrics
	OTelOwnerMaterialChainMetrics    = authz.OTelOwnerMaterialChainMetrics
	OTelUATIntrinsicMetrics          = authz.OTelUATIntrinsicMetrics
	OfflineGateFacts                 = authz.OfflineGateFacts
	OwnerMaterialChainCensus         = authz.OwnerMaterialChainCensus
	OwnerMaterialChainCensusRow      = authz.OwnerMaterialChainCensusRow
	ParentCeilingDecision            = authz.ParentCeilingDecision
	ParentProof                      = authz.ParentProof
	ParentProofKind                  = authz.ParentProofKind
	PrecomputedUserSecretChain       = authz.PrecomputedUserSecretChain
	ProgenyFactAdapter               = authz.ProgenyFactAdapter
	ProgenyFactResourceIDer          = authz.ProgenyFactResourceIDer
	ProgenyPredicate                 = authz.ProgenyPredicate
	ProgenyQuery                     = authz.ProgenyQuery
	ProjectAccessSource              = authz.ProjectAccessSource
	ProjectAdmissionCache            = authz.ProjectAdmissionCache
	ProjectAdmissionResult           = authz.ProjectAdmissionResult
	ProjectTargetClass               = authz.ProjectTargetClass
	ProvenancePrincipal              = authz.ProvenancePrincipal
	ProvenanceRevision               = authz.ProvenanceRevision
	RecordedProvenanceRoot           = authz.RecordedProvenanceRoot
	RelationshipCandidateResult      = authz.RelationshipCandidateResult
	RelationshipGrantResult          = authz.RelationshipGrantResult
	RelationshipRuleID               = authz.RelationshipRuleID
	RelationshipSource               = authz.RelationshipSource
	RelationshipType                 = authz.RelationshipType
	ResolveProvenanceOptions         = authz.ResolveProvenanceOptions
	ResourceParentCeiling            = authz.ResourceParentCeiling
	RestrictionProvenance            = authz.RestrictionProvenance
	RuntimeReadCensus                = authz.RuntimeReadCensus
	RuntimeReadCensusRow             = authz.RuntimeReadCensusRow
	ScopeCeilings                    = authz.ScopeCeilings
	ScopeSet                         = authz.ScopeSet
	SelectorEligibility              = authz.SelectorEligibility
	SharingPolicy                    = authz.SharingPolicy
	SharingSource                    = authz.SharingSource
	TargetScope                      = authz.TargetScope
	TargetScopeEvidence              = authz.TargetScopeEvidence
	TargetScopeKind                  = authz.TargetScopeKind
	TestAdminTierHooks               = authz.TestAdminTierHooks
	WorkloadDelegationState          = authz.WorkloadDelegationState
	accountRefusal                   = authz.AccountRefusal
	agentAuthorityResolver           = authz.AgentAuthorityResolver
	ancestorEdgeMissingError         = authz.AncestorEdgeMissingError
	authzSeams                       = authz.AuthzSeams
	authzWiring                      = authz.AuthzWiring
	delegatedListScope               = authz.DelegatedListScope
	hookRefusalLimiter               = authz.HookRefusalLimiter
	hubDeliveryIdentity              = authz.HubDeliveryIdentity
	legacyAdoptedFallbackMetrics     = authz.LegacyAdoptedFallbackMetrics
	ownerChainCheck                  = authz.OwnerChainCheck
	ownerChainVerdict                = authz.OwnerChainVerdict
	ownerMaterialChainMetrics        = authz.OwnerMaterialChainMetrics
	ownerMaterialCounts              = authz.OwnerMaterialCounts
	preloadedUserInputs              = authz.PreloadedUserInputs
	principalKind                    = authz.PrincipalKind
	saAssignPrecondition             = authz.SaAssignPrecondition
	testAdminPolicy                  = authz.TestAdminPolicy
	uatIntrinsicMetrics              = authz.UatIntrinsicMetrics
	userRowReader                    = authz.UserRowReader
	userSecretChain                  = authz.UserSecretChain
)

const (
	BearerStageAuthority                      = authz.BearerStageAuthority
	BearerStageBoundaryEligibility            = authz.BearerStageBoundaryEligibility
	BearerStageBoundaryInvalid                = authz.BearerStageBoundaryInvalid
	BearerStageCeiling                        = authz.BearerStageCeiling
	BearerStageError                          = authz.BearerStageError
	BearerStageOutsideBoundary                = authz.BearerStageOutsideBoundary
	BearerStageProjectAccess                  = authz.BearerStageProjectAccess
	BearerStageTargetUnknown                  = authz.BearerStageTargetUnknown
	DeniedByAgentDelegation                   = authz.DeniedByAgentDelegation
	DeniedByBrokerPolicy                      = authz.DeniedByBrokerPolicy
	DeniedByDelegationCeiling                 = authz.DeniedByDelegationCeiling
	DeniedByTestAdminPolicy                   = authz.DeniedByTestAdminPolicy
	DenyCauseCeilingDelegatorLacksPermission  = authz.DenyCauseCeilingDelegatorLacksPermission
	DenyCauseCeilingEffectExceeded            = authz.DenyCauseCeilingEffectExceeded
	DenyCauseCeilingError                     = authz.DenyCauseCeilingError
	DenyCauseCeilingOrphaned                  = authz.DenyCauseCeilingOrphaned
	DenyCauseCeilingProvenanceAmbiguous       = authz.DenyCauseCeilingProvenanceAmbiguous
	DenyCauseCeilingProvenanceMissing         = authz.DenyCauseCeilingProvenanceMissing
	DenyCauseCeilingProvenanceStale           = authz.DenyCauseCeilingProvenanceStale
	DenyCauseCeilingResourceMissing           = authz.DenyCauseCeilingResourceMissing
	DenyCauseCeilingSourceNotAllowed          = authz.DenyCauseCeilingSourceNotAllowed
	DenyCauseCeilingUnrecorded                = authz.DenyCauseCeilingUnrecorded
	DenyCauseResolutionError                  = authz.DenyCauseResolutionError
	GrantTypeAgentDelegation                  = authz.GrantTypeAgentDelegation
	GrantTypeCustomRole                       = authz.GrantTypeCustomRole
	GrantTypeGroupMembership                  = authz.GrantTypeGroupMembership
	GrantTypeProjectMembership                = authz.GrantTypeProjectMembership
	GrantTypeRoleBinding                      = authz.GrantTypeRoleBinding
	MetricUATIntrinsic                        = authz.MetricUATIntrinsic
	MintDenialAuthorityRequired               = authz.MintDenialAuthorityRequired
	MintDenialBoundaryNotAllowed              = authz.MintDenialBoundaryNotAllowed
	MintDenialFlatRoleInsufficient            = authz.MintDenialFlatRoleInsufficient
	MintDenialNoRelationshipCandidacy         = authz.MintDenialNoRelationshipCandidacy
	MintDenialNone                            = authz.MintDenialNone
	MintDenialProjectAccessRequired           = authz.MintDenialProjectAccessRequired
	MintDenialUnknownSelector                 = authz.MintDenialUnknownSelector
	ParentProofKindOwnershipFact              = authz.ParentProofKindOwnershipFact
	ParentProofKindParentPermission           = authz.ParentProofKindParentPermission
	ProjectAccessSourceGroup                  = authz.ProjectAccessSourceGroup
	ProjectAccessSourceMembership             = authz.ProjectAccessSourceMembership
	ProjectAccessSourceSystemRole             = authz.ProjectAccessSourceSystemRole
	PurposeAvailabilityProbe                  = authz.PurposeAvailabilityProbe
	PurposeDispatch                           = authz.PurposeDispatch
	PurposeProvisionCredential                = authz.PurposeProvisionCredential
	PurposeRestart                            = authz.PurposeRestart
	ReasonChainUnrecorded                     = authz.ReasonChainUnrecorded
	RelProgenyEnvVarRead                      = authz.RelProgenyEnvVarRead
	RelProgenySecretRead                      = authz.RelProgenySecretRead
	RelProgenySkillInjectionRead              = authz.RelProgenySkillInjectionRead
	RelProgenySkillRead                       = authz.RelProgenySkillRead
	RelationshipRejectExecutionProject        = authz.RelationshipRejectExecutionProject
	RelationshipRejectFact                    = authz.RelationshipRejectFact
	RelationshipRejectPolicy                  = authz.RelationshipRejectPolicy
	RelationshipRejectProjectAccess           = authz.RelationshipRejectProjectAccess
	RelationshipRejectProjectAccessError      = authz.RelationshipRejectProjectAccessError
	RelationshipRejectSourceInactive          = authz.RelationshipRejectSourceInactive
	RelationshipRejectUntrustedAncestry       = authz.RelationshipRejectUntrustedAncestry
	RelationshipRuleAgentAssociation          = authz.RelationshipRuleAgentAssociation
	RelationshipRuleAncestor                  = authz.RelationshipRuleAncestor
	RelationshipRuleBrokerAssociation         = authz.RelationshipRuleBrokerAssociation
	RelationshipRuleCreatorLabel              = authz.RelationshipRuleCreatorLabel
	RelationshipRuleHubAssociation            = authz.RelationshipRuleHubAssociation
	RelationshipRuleHubMemberSAAssign         = authz.RelationshipRuleHubMemberSAAssign
	RelationshipRuleLauncher                  = authz.RelationshipRuleLauncher
	RelationshipRuleOwner                     = authz.RelationshipRuleOwner
	RelationshipRuleProgeny                   = authz.RelationshipRuleProgeny
	RelationshipRuleProjectAssociation        = authz.RelationshipRuleProjectAssociation
	SAAssignCheckEnforce                      = authz.SAAssignCheckEnforce
	ScopeTypeRelationship                     = authz.ScopeTypeRelationship
	SharingPolicyOptInRequired                = authz.SharingPolicyOptInRequired
	SharingPolicyOriginDescendants            = authz.SharingPolicyOriginDescendants
	TargetScopeHub                            = authz.TargetScopeHub
	TargetScopeProject                        = authz.TargetScopeProject
	TargetScopeUnknown                        = authz.TargetScopeUnknown
	accountAllowed                            = authz.AccountAllowed
	accountLookupFault                        = authz.AccountLookupFault
	accountMissing                            = authz.AccountMissing
	accountSuspended                          = authz.AccountSuspended
	actorKindAgentDelegated                   = authz.ActorKindAgentDelegated
	agentDelegationCodeAgentCredentialInvalid = authz.AgentDelegationCodeAgentCredentialInvalid
	agentDelegationCodeCredentialNotAdmitted  = authz.AgentDelegationCodeCredentialNotAdmitted
	agentDelegationCodeEvaluationError        = authz.AgentDelegationCodeEvaluationError
	agentDelegationCodeGrantAgentChanged      = authz.AgentDelegationCodeGrantAgentChanged
	agentDelegationCodeGrantBoundaryInvalid   = authz.AgentDelegationCodeGrantBoundaryInvalid
	agentDelegationCodeGrantInactive          = authz.AgentDelegationCodeGrantInactive
	agentDelegationCodeInvalidAudience        = authz.AgentDelegationCodeInvalidAudience
	agentDelegationCodeIssuerAuthority        = authz.AgentDelegationCodeIssuerAuthority
	agentDelegationCodeIssuerInvalid          = authz.AgentDelegationCodeIssuerInvalid
	agentDelegationCodeIssuerNotController    = authz.AgentDelegationCodeIssuerNotController
	agentDelegationCodeIssuerProjectAccess    = authz.AgentDelegationCodeIssuerProjectAccess
	agentDelegationCodeIssuerSuspended        = authz.AgentDelegationCodeIssuerSuspended
	agentDelegationCodeIssuerTestIdentity     = authz.AgentDelegationCodeIssuerTestIdentity
	agentDelegationCodeLookupError            = authz.AgentDelegationCodeLookupError
	agentDelegationCodeOutsideBoundary        = authz.AgentDelegationCodeOutsideBoundary
	agentDelegationCodeOutsideCeiling         = authz.AgentDelegationCodeOutsideCeiling
	agentDelegationCodePermissionNotDelegable = authz.AgentDelegationCodePermissionNotDelegable
	agentDelegationCodeReservedIdentity       = authz.AgentDelegationCodeReservedIdentity
	agentDelegationCodeSubdelegation          = authz.AgentDelegationCodeSubdelegation
	agentDelegationCreatePermission           = authz.AgentDelegationCreatePermission
	agentDelegationReasonGrantOtherAgent      = authz.AgentDelegationReasonGrantOtherAgent
	agentDelegationReasonIssuerMissing        = authz.AgentDelegationReasonIssuerMissing
	bearerReasonBoundaryIneligible            = authz.BearerReasonBoundaryIneligible
	bearerReasonBoundaryInvalid               = authz.BearerReasonBoundaryInvalid
	bearerReasonOutsideProject                = authz.BearerReasonOutsideProject
	bearerReasonProjectAccessDenied           = authz.BearerReasonProjectAccessDenied
	delegatedListAllProjects                  = authz.DelegatedListAllProjects
	delegatedListExplicit                     = authz.DelegatedListExplicit
	delegatedListNone                         = authz.DelegatedListNone
	delegationAdoptionPath                    = authz.DelegationAdoptionPath
	federatedGranteeReasonRefused             = authz.FederatedGranteeReasonRefused
	gcpServiceAccountAssignPermission         = authz.GcpServiceAccountAssignPermission
	hubMembersSlug                            = authz.HubMembersSlug
	legacyFallbackPathStart                   = authz.LegacyFallbackPathStart
	maxDelegationDepth                        = authz.MaxDelegationDepth
	ownerChainEndsAtUser                      = authz.OwnerChainEndsAtUser
	ownerChainLegacy                          = authz.OwnerChainLegacy
	ownerChainReasonLookupError               = authz.OwnerChainReasonLookupError
	ownerChainReasonTerminalNotOwner          = authz.OwnerChainReasonTerminalNotOwner
	ownerChainReasonUnrecordedAbove           = authz.OwnerChainReasonUnrecordedAbove
	ownerChainWithhold                        = authz.OwnerChainWithhold
	ownerMaterialKindEnvVar                   = authz.OwnerMaterialKindEnvVar
	ownerMaterialKindSecret                   = authz.OwnerMaterialKindSecret
	ownerMaterialSiteAsNeeded                 = authz.OwnerMaterialSiteAsNeeded
	ownerMaterialSiteCloneToken               = authz.OwnerMaterialSiteCloneToken
	ownerMaterialSiteEnvStorage               = authz.OwnerMaterialSiteEnvStorage
	ownerMaterialSiteLaunchEnv                = authz.OwnerMaterialSiteLaunchEnv
	ownerMaterialSiteLaunchSecrets            = authz.OwnerMaterialSiteLaunchSecrets
	ownerMaterialSiteResolveSecrets           = authz.OwnerMaterialSiteResolveSecrets
	ownerMaterialSiteTZ                       = authz.OwnerMaterialSiteTZ
	ownerRowOutcomeWithheld                   = authz.OwnerRowOutcomeWithheld
	permissionAgentUpdate                     = authz.PermissionAgentUpdate
	permissionProjectSecretRead               = authz.PermissionProjectSecretRead
	permissionTestIdentityIssue               = authz.PermissionTestIdentityIssue
	permissionTestIdentityIssueAdmin          = authz.PermissionTestIdentityIssueAdmin
	reasonDevLocalDisabled                    = authz.ReasonDevLocalDisabled
	reasonPrincipalInactive                   = authz.ReasonPrincipalInactive
	saAssignPreconditionHubMode               = authz.SaAssignPreconditionHubMode
	saAssignPreconditionTranslationRecord     = authz.SaAssignPreconditionTranslationRecord
	saAssignPreconditionUnverified            = authz.SaAssignPreconditionUnverified
	secretUsePermission                       = authz.SecretUsePermission
	testAdminGranteeReasonRefused             = authz.TestAdminGranteeReasonRefused
	testAdminPolicyAllow                      = authz.TestAdminPolicyAllow
	testAdminPolicyDeny                       = authz.TestAdminPolicyDeny
	testAdminPolicyDenyReason                 = authz.TestAdminPolicyDenyReason
	testFixtureClampCacheMax                  = authz.TestFixtureClampCacheMax
	uatIntrinsicPathOwnerSecret               = authz.UatIntrinsicPathOwnerSecret
)

var (
	BoundaryAllows                      = authz.BoundaryAllows
	ClassifyCredential                  = authz.ClassifyCredential
	ClassifyPrincipal                   = authz.ClassifyPrincipal
	ContemplatedProjectClass            = authz.ContemplatedProjectClass
	ContextWithDelegatedAdmission       = authz.ContextWithDelegatedAdmission
	ContextWithDelegatedState           = authz.ContextWithDelegatedState
	ContextWithDelegatedTarget          = authz.ContextWithDelegatedTarget
	ContextWithListFilterCollector      = authz.ContextWithListFilterCollector
	ContextWithWorkloadDelegationState  = authz.ContextWithWorkloadDelegationState
	CredentialDecorationFromContext     = authz.CredentialDecorationFromContext
	DenyCauseForProvenanceError         = authz.DenyCauseForProvenanceError
	EffectCeilingAllows                 = authz.EffectCeilingAllows
	EvaluateProgenyGrantWith            = authz.EvaluateProgenyGrantWith
	LaunchDeliveryCensusPermissionIDs   = authz.LaunchDeliveryCensusPermissionIDs
	NewDelegatedAgentIdentity           = authz.NewDelegatedAgentIdentity
	NewDelegatedRequestState            = authz.NewDelegatedRequestState
	NewListFilterCollector              = authz.NewListFilterCollector
	NewOTelLegacyAdoptedFallbackMetrics = authz.NewOTelLegacyAdoptedFallbackMetrics
	NewOTelOwnerMaterialChainMetrics    = authz.NewOTelOwnerMaterialChainMetrics
	NewOTelUATIntrinsicMetrics          = authz.NewOTelUATIntrinsicMetrics
	NewOfflineGateFacts                 = authz.NewOfflineGateFacts
	NewPrecomputedUserSecretChain       = authz.NewPrecomputedUserSecretChain
	NewProjectAdmissionCache            = authz.NewProjectAdmissionCache
	NewWorkloadDelegationState          = authz.NewWorkloadDelegationState
	ResolveAuthorizedScopes             = authz.ResolveAuthorizedScopes
	ResolveTargetScope                  = authz.ResolveTargetScope
	ResourceParentCeilingFor            = authz.ResourceParentCeilingFor
	ScopeSetAll                         = authz.ScopeSetAll
	ScopeSetExplicit                    = authz.ScopeSetExplicit
	ScopeSetNone                        = authz.ScopeSetNone
	WithReissueOverlay                  = authz.WithReissueOverlay
	agentLabelsUpdateResource           = authz.AgentLabelsUpdateResource
	agentResource                       = authz.AgentResource
	agentScopeCoverage                  = authz.AgentScopeCoverage
	agentStatusReadResource             = authz.AgentStatusReadResource
	authzRequestFromContextWith         = authz.AuthzRequestFromContextWith
	brokerResource                      = authz.BrokerResource
	canAccessAsAncestor                 = authz.CanAccessAsAncestor
	capabilityAllows                    = authz.CapabilityAllows
	catalogWriteAction                  = authz.CatalogWriteAction
	checkUserAccount                    = authz.CheckUserAccount
	childRoleWithinCeiling              = authz.ChildRoleWithinCeiling
	creatorLabelEditHolds               = authz.CreatorLabelEditHolds
	decorateDecision                    = authz.DecorateDecision
	devUserPrincipal                    = authz.DevUserPrincipal
	effectiveAgentScopesWith            = authz.EffectiveAgentScopesWith
	gcpServiceAccountResource           = authz.GcpServiceAccountResource
	groupResource                       = authz.GroupResource
	harnessConfigResource               = authz.HarnessConfigResource
	hubScopedResource                   = authz.HubScopedResource
	isAgentPrincipal                    = authz.IsAgentPrincipal
	isDelegatedAgentIdentity            = authz.IsDelegatedAgentIdentity
	mergeCapabilities                   = authz.MergeCapabilities
	permissionEligibleForBoundary       = authz.PermissionEligibleForBoundary
	projectIDForResource                = authz.ProjectIDForResource
	projectResource                     = authz.ProjectResource
	resolveResourcePermission           = authz.ResolveResourcePermission
	restrictionsFromConstraints         = authz.RestrictionsFromConstraints
	templateResource                    = authz.TemplateResource
	uatListPermitted                    = authz.UatListPermitted
	uniformMintRefusal                  = authz.UniformMintRefusal
	userResource                        = authz.UserResource
	userSecretResource                  = authz.UserSecretResource
	userSecretSourceCheck               = authz.UserSecretSourceCheck
	zeroCoverageMappedPermission        = authz.ZeroCoverageMappedPermission
)

func accountRefusalReason(p0 authz.AccountRefusal) string {
	return authz.AccountRefusalReason(p0)
}

func activeDirectProjectRoles(p0 context.Context, p1 store.Store, p2 *authz.AuthzService, p3 bool, p4 string, p5 string) (map[string]bool, error) {
	return authz.ActiveDirectProjectRoles(p0, p1, p2, p3, p4, p5)
}

func agentAssignedServiceAccountID(p0 *store.Agent) string {
	return authz.AgentAssignedServiceAccountID(p0)
}

func agentDelegableUnder(p0 opsettings.AgentDelegationPolicySettings, p1 string, p2 permissions.BoundaryKind) bool {
	return authz.AgentDelegableUnder(p0, p1, p2)
}

func assignmentProvenanceRecorded(p0 store.AgentServiceAccountAssignment) bool {
	return authz.AssignmentProvenanceRecorded(p0)
}

func auditPermissionID(p0 authz.AuthzRequest) string {
	return authz.AuditPermissionID(p0)
}

func authzStoppedByRequestEnd(p0 context.Context, p1 error) bool {
	return authz.AuthzStoppedByRequestEnd(p0, p1)
}

func boundedLabelsJSON(p0 map[string]string) string {
	return authz.BoundedLabelsJSON(p0)
}

func buildDecisionAuditRecordWith(p0 context.Context, p1 hubdeps.Callers, p2 authz.AuthzRequest, p3 authz.Decision) *store.DecisionAuditRecord {
	return authz.BuildDecisionAuditRecordWith(p0, p1, p2, p3)
}

func catalogOperationByID(p0 authzop.OperationID) (authzop.OperationSpec, bool) {
	return authz.CatalogOperationByID(p0)
}

func ceilingDenyCauseForError(p0 error) (authz.DenyCause, bool) {
	return authz.CeilingDenyCauseForError(p0)
}

func checkAssignmentSourcePrincipal(p0 store.AgentServiceAccountAssignment) error {
	return authz.CheckAssignmentSourcePrincipal(p0)
}

func clampTestIdentityBindingsWith(p0 context.Context, p1 store.Store, p2 hubdeps.Callers, p3 *authz.AuthzService, p4 []store.PrincipalRef, p5 []*store.RoleBinding) ([]*store.RoleBinding, error) {
	return authz.ClampTestIdentityBindingsWith(p0, p1, p2, p3, p4, p5)
}

func classifyUserAccount(p0 *store.User, p1 error) authz.AccountRefusal {
	return authz.ClassifyUserAccount(p0, p1)
}

func classifyUserKind(p0 *store.User) (authz.PrincipalKind, error) {
	return authz.ClassifyUserKind(p0)
}

func collectRoleDefinitionIDs(p0 []*store.RoleBinding) []string {
	return authz.CollectRoleDefinitionIDs(p0)
}

func contextWithDelegationCeilingCache(p0 context.Context) context.Context {
	return authz.ContextWithDelegationCeilingCache(p0)
}

func delegatedAdmissionFromContext(p0 context.Context) (authz.AgentDelegationAdmission, bool) {
	return authz.DelegatedAdmissionFromContext(p0)
}

func delegatedStateFromContext(p0 context.Context) *authz.DelegatedRequestState {
	return authz.DelegatedStateFromContext(p0)
}

func delegatedTargetFromContext(p0 context.Context) (authz.DelegatedRouteTarget, bool) {
	return authz.DelegatedTargetFromContext(p0)
}

func executionProjectClass(p0 string) authz.ProjectTargetClass {
	return authz.ExecutionProjectClass(p0)
}

func filterEdgesByScope(p0 []*store.DelegationEdge, p1 string, p2 string) []*store.DelegationEdge {
	return authz.FilterEdgesByScope(p0, p1, p2)
}

func foldCeilings(p0 []permissions.FrozenPermissionCeiling, p1 int) store.EffectCeiling {
	return authz.FoldCeilings(p0, p1)
}

func gcpServiceAccountVerified(p0 *store.GCPServiceAccount) bool {
	return authz.GcpServiceAccountVerified(p0)
}

func globalCatalogScopeKind(p0 string) string {
	return authz.GlobalCatalogScopeKind(p0)
}

func granteeAddressRefusal(p0 string) string {
	return authz.GranteeAddressRefusal(p0)
}

func hopUnrecorded(p0 *store.DelegationEdge) bool {
	return authz.HopUnrecorded(p0)
}

func hubCollectionEvidence(p0 string) authz.TargetScopeEvidence {
	return authz.HubCollectionEvidence(p0)
}

func isAgentPhaseSuspended(p0 *store.Agent) bool {
	return authz.IsAgentPhaseSuspended(p0)
}

func isBindingActive(p0 *store.RoleBinding, p1 time.Time) bool {
	return authz.IsBindingActive(p0, p1)
}

func isDryRunPreview(p0 context.Context) bool {
	return authz.IsDryRunPreview(p0)
}

func isKnownPermission(p0 string) bool {
	return authz.IsKnownPermission(p0)
}

func isMigrationSentinel(p0 *store.DelegationEdge) bool {
	return authz.IsMigrationSentinel(p0)
}

func isNilUserRowReader(p0 authz.UserRowReader) bool {
	return authz.IsNilUserRowReader(p0)
}

func isProjectAccessLookupFault(p0 error) bool {
	return authz.IsProjectAccessLookupFault(p0)
}

func isShellAgent(p0 *store.Agent) bool {
	return authz.IsShellAgent(p0)
}

func isStructuralProvenanceError(p0 error) bool {
	return authz.IsStructuralProvenanceError(p0)
}

func issuerControlsAgent(p0 *store.Agent, p1 string) bool {
	return authz.IssuerControlsAgent(p0, p1)
}

func kindAndRowForPrincipal(p0 context.Context, p1 store.UserStore, p2 string) (authz.PrincipalKind, *store.User, error) {
	return authz.KindAndRowForPrincipal(p0, p1, p2)
}

func kindForPrincipalVia(p0 context.Context, p1 store.UserStore, p2 *authz.TestFixtureClampCache, p3 string) (authz.PrincipalKind, error) {
	return authz.KindForPrincipalVia(p0, p1, p2, p3)
}

func knownCeilingVersion(p0 permissions.CeilingVersion) bool {
	return authz.KnownCeilingVersion(p0)
}

func knownProvenanceVersion(p0 int) bool {
	return authz.KnownProvenanceVersion(p0)
}

func legacyDeliveryFallbackPurpose(p0 authz.MaterialPurpose) bool {
	return authz.LegacyDeliveryFallbackPurpose(p0)
}

func listFilterCollectorFromContext(p0 context.Context) *authz.ListFilterCollector {
	return authz.ListFilterCollectorFromContext(p0)
}

func logAuthzCheckFaultWith(p0 context.Context, p1 hubdeps.Callers, p2 *slog.Logger, p3 string, p4 string, p5 error, p6 ...any) {
	authz.LogAuthzCheckFaultWith(p0, p1, p2, p3, p4, p5, p6...)
}

func lookupUserKind(p0 context.Context, p1 store.UserStore, p2 string) (bool, bool, error) {
	return authz.LookupUserKind(p0, p1, p2)
}

func maskAllAuthzMemo(p0 context.Context) context.Context {
	return authz.MaskAllAuthzMemo(p0)
}

func maskAuthzInputs(p0 context.Context) context.Context {
	return authz.MaskAuthzInputs(p0)
}

func membershipBindings(p0 []*store.RoleBinding, p1 authz.RoleDefsResolver) ([]*store.RoleBinding, error) {
	return authz.MembershipBindings(p0, p1)
}

func newAgentAuthorityResolver(p0 *authz.AuthzService) *authz.AgentAuthorityResolver {
	return authz.NewAgentAuthorityResolver(p0)
}

func newAuthzServiceWithSeams(p0 store.Store, p1 *slog.Logger, p2 authz.AuthzSeams, p3 authz.AuthzWiring) *authz.AuthzService {
	return authz.NewAuthzServiceWithSeams(p0, p1, p2, p3)
}

func newHookRefusalLimiter(p0 time.Duration, p1 func() time.Time) *authz.HookRefusalLimiter {
	return authz.NewHookRefusalLimiter(p0, p1)
}

func newOwnerChainCheck(p0 *authz.AuthzService, p1 *store.Agent) *authz.OwnerChainCheck {
	return authz.NewOwnerChainCheck(p0, p1)
}

func newOwnerChainVerdict(p0 authz.OwnerChainOutcome, p1 string, p2 string) authz.OwnerChainVerdict {
	return authz.NewOwnerChainVerdict(p0, p1, p2)
}

func newReissueOverlay() *authz.ReissueOverlay {
	return authz.NewReissueOverlay()
}

func noUsableRoleMessage(p0 store.EffectCeiling) string {
	return authz.NoUsableRoleMessage(p0)
}

func offlineAdminScopeAdmitted(p0 string) bool {
	return authz.OfflineAdminScopeAdmitted(p0)
}

func ownerRowDecision(p0 authz.OwnerChainVerdict, p1 []string, p2 string) (bool, bool, string) {
	return authz.OwnerRowDecision(p0, p1, p2)
}

func projectCollectionEvidence(p0 string, p1 string) authz.TargetScopeEvidence {
	return authz.ProjectCollectionEvidence(p0, p1)
}

func reissueOverlayFrom(p0 context.Context) *authz.ReissueOverlay {
	return authz.ReissueOverlayFrom(p0)
}

func roleCapWarning(p0 store.EffectCeiling, p1 AgentRole, p2 AgentRole) (string, []string) {
	return authz.RoleCapWarning(p0, p1, p2)
}

func roleCeilingDenialMessage(p0 store.EffectCeiling, p1 AgentRole, p2 string) (string, []string) {
	return authz.RoleCeilingDenialMessage(p0, p1, p2)
}

func saAssignPolicyPreconditions(p0 *store.GCPServiceAccount, p1 string, p2 string) *authz.SaAssignPrecondition {
	return authz.SaAssignPolicyPreconditions(p0, p1, p2)
}

func scopeToResourceType(p0 string) string {
	return authz.ScopeToResourceType(p0)
}

func shareTestFixtureClampCache(p0 store.Store, p1 store.Store) {
	authz.ShareTestFixtureClampCache(p0, p1)
}

func sharedChainWithholds(p0 authz.UserSecretChain) (bool, bool) {
	return authz.SharedChainWithholds(p0)
}

func sortedUniqueIDs(p0 []string) []string {
	return authz.SortedUniqueIDs(p0)
}

func splitUserAndGroupBindings(p0 []*store.RoleBinding) ([]*store.RoleBinding, []*store.RoleBinding) {
	return authz.SplitUserAndGroupBindings(p0)
}

func testAdminGranteeRefusal(p0 context.Context, p1 store.UserStore, p2 *authz.TestFixtureClampCache, p3 string, p4 string) string {
	return authz.TestAdminGranteeRefusal(p0, p1, p2, p3, p4)
}

func uatHopEffectCeiling(p0 string, p1 string, p2 store.AuthorityProvenance, p3 store.EffectCeiling) store.EffectCeiling {
	return authz.UatHopEffectCeiling(p0, p1, p2, p3)
}

func userAccountActive(p0 *store.User) bool {
	return authz.UserAccountActive(p0)
}

func withAuthzInputMemo(p0 context.Context) context.Context {
	return authz.WithAuthzInputMemo(p0)
}

func withAuthzStoppedNote(p0 context.Context) (context.Context, *authz.AuthzStoppedNote) {
	return authz.WithAuthzStoppedNote(p0)
}

func withDryRunPreview(p0 context.Context) context.Context {
	return authz.WithDryRunPreview(p0)
}

func withOwnerChainMemo(p0 context.Context) context.Context {
	return authz.WithOwnerChainMemo(p0)
}

func withoutNonMembershipBindings(p0 context.Context, p1 store.Store, p2 []*store.RoleBinding) ([]*store.RoleBinding, error) {
	return authz.WithoutNonMembershipBindings(p0, p1, p2)
}

func workloadDelegationFromContext(p0 context.Context) *authz.WorkloadDelegationState {
	return authz.WorkloadDelegationFromContext(p0)
}
