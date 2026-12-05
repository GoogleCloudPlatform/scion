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

	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubdeps"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type (
	authzStoppedNote         = authz.AuthzStoppedNote
	bearerGateTrace          = authz.BearerGateTrace
	hubDeliveryLegacyNote    = authz.HubDeliveryLegacyNote
	mintEligibilityCache     = authz.MintEligibilityCache
	ownerChainMemo           = authz.OwnerChainMemo
	ownerChainMemoKey        = authz.OwnerChainMemoKey
	relationshipCandidate    = authz.RelationshipCandidate
	resourceActionKey        = authz.ResourceActionKey
	saAssignPreconditionKind = authz.SaAssignPreconditionKind
	skillProgenyAdapter      = authz.SkillProgenyAdapter
	storeProgenyAdapter      = authz.StoreProgenyAdapter
	testFixtureGrantClamp    = authz.TestFixtureGrantClamp
)

const (
	accountNotActive                              = authz.AccountNotActive
	agentDelegationCodeExperimentDisabled         = authz.AgentDelegationCodeExperimentDisabled
	agentDelegationCodeOutsideBoundaryEligibility = authz.AgentDelegationCodeOutsideBoundaryEligibility
	agentDelegationCodePermissionUnresolved       = authz.AgentDelegationCodePermissionUnresolved
	agentDelegationCodeStateMissing               = authz.AgentDelegationCodeStateMissing
	agentDelegationCodeTargetUnknown              = authz.AgentDelegationCodeTargetUnknown
	agentSkillCatalogRoleName                     = authz.AgentSkillCatalogRoleName
	auditLabelsTruncatedMarker                    = authz.AuditLabelsTruncatedMarker
	bearerReasonHubLevelResource                  = authz.BearerReasonHubLevelResource
	bearerReasonTargetUnknown                     = authz.BearerReasonTargetUnknown
	deliverRoleGrantReason                        = authz.DeliverRoleGrantReason
	deliveryGateReason                            = authz.DeliveryGateReason
	deliveryRootNotAdmittedReason                 = authz.DeliveryRootNotAdmittedReason
	descendantReadReasonMarker                    = authz.DescendantReadReasonMarker
	gcpServiceAccountUsePermission                = authz.GcpServiceAccountUsePermission
	hookRefusalLimiterMaxEntries                  = authz.HookRefusalLimiterMaxEntries
	launchDeliveryCohortUATRootNotAdmitted        = authz.LaunchDeliveryCohortUATRootNotAdmitted
	legacyDeliveryCohortAdoptedBaseline           = authz.LegacyDeliveryCohortAdoptedBaseline
	legacyDeliveryCohortAdoptedReadOnly           = authz.LegacyDeliveryCohortAdoptedReadOnly
	legacyDeliveryCohortNoEdge                    = authz.LegacyDeliveryCohortNoEdge
	legacyDeliveryCohortSentinelEdge              = authz.LegacyDeliveryCohortSentinelEdge
	legacyDeliveryCohortUnadoptedEdge             = authz.LegacyDeliveryCohortUnadoptedEdge
	listRowReadReasonMarker                       = authz.ListRowReadReasonMarker
	maxAuditLabelsBytes                           = authz.MaxAuditLabelsBytes
	migrationDelegatorID                          = authz.MigrationDelegatorID
	ownerChainCohortAmbiguousEdges                = authz.OwnerChainCohortAmbiguousEdges
	ownerChainCohortInconsistentPrincipal         = authz.OwnerChainCohortInconsistentPrincipal
	ownerChainReasonInvalid                       = authz.OwnerChainReasonInvalid
	ownerChainReasonRootNotOwner                  = authz.OwnerChainReasonRootNotOwner
	ownerMaterialChainRemedy                      = authz.OwnerMaterialChainRemedy
	permissionAgentIdentityToken                  = authz.PermissionAgentIdentityToken
	permissionAgentRead                           = authz.PermissionAgentRead
	principalNotActiveReason                      = authz.PrincipalNotActiveReason
	principalStatusLookupReason                   = authz.PrincipalStatusLookupReason
	principalStatusWarnMsg                        = authz.PrincipalStatusWarnMsg
	reasonNoUsableRole                            = authz.ReasonNoUsableRole
	reasonStoredAgentConstraintLoadError          = authz.ReasonStoredAgentConstraintLoadError
	runtimeReadCohortRefused                      = authz.RuntimeReadCohortRefused
	saAssignPreconditionUnreachable               = authz.SaAssignPreconditionUnreachable
	scopeUnknownResourceType                      = authz.ScopeUnknownResourceType
	testAdminDelegationReasonUnshaped             = authz.TestAdminDelegationReasonUnshaped
	testAdminDelegationReasonUnverified           = authz.TestAdminDelegationReasonUnverified
	testAdminGranteeReasonUnverified              = authz.TestAdminGranteeReasonUnverified
	testAdminPolicyKindErrorReason                = authz.TestAdminPolicyKindErrorReason
	unrecordedShapeNoEdge                         = authz.UnrecordedShapeNoEdge
	unrecordedShapeUnrecordedAbove                = authz.UnrecordedShapeUnrecordedAbove
	unresolvablePermissionReason                  = authz.UnresolvablePermissionReason
)

var (
	activeUserPredicate                   = authz.ActiveUserPredicate
	agentGCPServiceAccountUseScopeMatch   = authz.AgentGCPServiceAccountUseScopeMatch
	agentScopeRestrictionWith             = authz.AgentScopeRestrictionWith
	agentScopesToPermissionIDs            = authz.AgentScopesToPermissionIDs
	agentSkillCatalogBinding              = authz.AgentSkillCatalogBinding
	applyCredentialCaveats                = authz.ApplyCredentialCaveats
	applyHubWideScopeFilters              = authz.ApplyHubWideScopeFilters
	bearerGateInputsFor                   = authz.BearerGateInputsFor
	brokerOnBehalfOfAuthorizesWith        = authz.BrokerOnBehalfOfAuthorizesWith
	buildDecisionProvenance               = authz.BuildDecisionProvenance
	candidateSetHasPermission             = authz.CandidateSetHasPermission
	ceilingAllowsScope                    = authz.CeilingAllowsScope
	ceilingReadAllowance                  = authz.CeilingReadAllowance
	ceilingRestriction                    = authz.CeilingRestriction
	deliveryCredentialAdmitted            = authz.DeliveryCredentialAdmitted
	descendantStatusReadHolds             = authz.DescendantStatusReadHolds
	filterHubWideSkillGrants              = authz.FilterHubWideSkillGrants
	filterScopes                          = authz.FilterScopes
	gcpServiceAccountUseBinding           = authz.GcpServiceAccountUseBinding
	hopEffectCeilingDeny                  = authz.HopEffectCeilingDeny
	hopEffectCeilingDenyFor               = authz.HopEffectCeilingDenyFor
	isHubScopedResource                   = authz.IsHubScopedResource
	isHubScopedServiceAccount             = authz.IsHubScopedServiceAccount
	isReadOnlyOperation                   = authz.IsReadOnlyOperation
	kernelDecisionToDecision              = authz.KernelDecisionToDecision
	launcherCandidate                     = authz.LauncherCandidate
	legacyCompatibilityV1RowRole          = authz.LegacyCompatibilityV1RowRole
	listRowReadCeiling                    = authz.ListRowReadCeiling
	missingRoleSelectors                  = authz.MissingRoleSelectors
	newProjectAdmissionCacheKey           = authz.NewProjectAdmissionCacheKey
	offlineDelegationBinding              = authz.OfflineDelegationBinding
	progenyActionAdmitted                 = authz.ProgenyActionAdmitted
	projectOfListItem                     = authz.ProjectOfListItem
	registryActionFor                     = authz.RegistryActionFor
	relationshipExecutionClass            = authz.RelationshipExecutionClass
	relationshipStageAncestryAttestedWith = authz.RelationshipStageAncestryAttestedWith
	resourceProjectScope                  = authz.ResourceProjectScope
	roleFitsCeiling                       = authz.RoleFitsCeiling
	suppliedCredentialCompatibleWith      = authz.SuppliedCredentialCompatibleWith
	testAdminScopeAllowed                 = authz.TestAdminScopeAllowed
	toCandidateBindings                   = authz.ToCandidateBindings
	unresolvedTargetReason                = authz.UnresolvedTargetReason
)

func adoptionCeilingCovers(p0 string) bool {
	return authz.AdoptionCeilingCovers(p0)
}

func authzInputMemoFromContext(p0 context.Context) *authz.AuthzInputMemo {
	return authz.AuthzInputMemoFromContext(p0)
}

func bearerStageAgentDelegationCode(p0 string) string {
	return authz.BearerStageAgentDelegationCode(p0)
}

func bfsGroupPath(p0 map[string]bool, p1 string, p2 map[string][]string) []string {
	return authz.BfsGroupPath(p0, p1, p2)
}

func bindingActivationOK(p0 *store.RoleBinding, p1 time.Time) bool {
	return authz.BindingActivationOK(p0, p1)
}

func buildBindingScopeIndex(p0 []*store.RoleBinding) *authz.BindingScopeIndex {
	return authz.BuildBindingScopeIndex(p0)
}

func candidateActivationBounds(p0 *store.RoleBinding) (time.Time, time.Time) {
	return authz.CandidateActivationBounds(p0)
}

func catalogAdmitsDelegated(p0 authzop.OperationSpec) bool {
	return authz.CatalogAdmitsDelegated(p0)
}

func childEffectCeiling(p0 store.EffectCeiling, p1 []string, p2 []string) store.EffectCeiling {
	return authz.ChildEffectCeiling(p0, p1, p2)
}

func clampBindingsForUser(p0 context.Context, p1 store.Store, p2 *authz.AuthzService, p3 string, p4 []*store.RoleBinding) ([]*store.RoleBinding, error) {
	return authz.ClampBindingsForUser(p0, p1, p2, p3, p4)
}

func clampTestIdentityBindings(p0 context.Context, p1 store.Store, p2 *authz.AuthzService, p3 []store.PrincipalRef, p4 []*store.RoleBinding) ([]*store.RoleBinding, error) {
	return authz.ClampTestIdentityBindings(p0, p1, p2, p3, p4)
}

func classesInclude(p0 []permissions.TargetClassKind, p1 ...permissions.TargetClassKind) bool {
	return authz.ClassesInclude(p0, p1...)
}

func delegationEdgesMemoFromContext(p0 context.Context) *authz.AuthzInputMemo {
	return authz.DelegationEdgesMemoFromContext(p0)
}

func deliverIDsAllowedByChain(p0 authz.ChainCeiling) []string {
	return authz.DeliverIDsAllowedByChain(p0)
}

func descendantReadPassesHop(p0 *store.DelegationEdge, p1 string, p2 bool) bool {
	return authz.DescendantReadPassesHop(p0, p1, p2)
}

func executionProjectRule(p0 authz.RelationshipRuleID) bool {
	return authz.ExecutionProjectRule(p0)
}

func foldWithChain(p0 *store.DelegationEdge, p1 store.EffectCeiling, p2 authz.ChainCeiling) store.EffectCeiling {
	return authz.FoldWithChain(p0, p1, p2)
}

func formatBoundaryScope(p0 string, p1 string) string {
	return authz.FormatBoundaryScope(p0, p1)
}

func getDelegationCeilingCache(p0 context.Context) *authz.DelegationCeilingCache {
	return authz.GetDelegationCeilingCache(p0)
}

func isInAncestry(p0 []string, p1 string) bool {
	return authz.IsInAncestry(p0, p1)
}

func isReviewedScopeKindResourceType(p0 string) bool {
	return authz.IsReviewedScopeKindResourceType(p0)
}

func legacyBoundedEdgeCohort(p0 *store.DelegationEdge, p1 string) string {
	return authz.LegacyBoundedEdgeCohort(p0, p1)
}

func materialAssociationRule(p0 string) (authz.RelationshipRuleID, bool) {
	return authz.MaterialAssociationRule(p0)
}

func newDeliveryLogDedup(p0 int, p1 time.Duration) *authz.DeliveryLogDedup {
	return authz.NewDeliveryLogDedup(p0, p1)
}

func newPrincipalKey(p0 string, p1 string) authz.PrincipalKey {
	return authz.NewPrincipalKey(p0, p1)
}

func noteAuthzStoppedWith(p0 context.Context, p1 hubdeps.Callers, p2 *slog.Logger, p3 string, p4 error, p5 ...any) bool {
	return authz.NoteAuthzStoppedWith(p0, p1, p2, p3, p4, p5...)
}

func registryPermission(p0 string) (permissions.Permission, bool) {
	return authz.RegistryPermission(p0)
}

func registryResourceType(p0 string) string {
	return authz.RegistryResourceType(p0)
}

func relationshipRoleName(p0 authz.RelationshipType) string {
	return authz.RelationshipRoleName(p0)
}

func relationshipTypeForResource(p0 string) authz.RelationshipType {
	return authz.RelationshipTypeForResource(p0)
}

func testAdminGrantRefuses(p0 string, p1 string) bool {
	return authz.TestAdminGrantRefuses(p0, p1)
}

func testAdminGroupGrantRefuses(p0 string, p1 string) bool {
	return authz.TestAdminGroupGrantRefuses(p0, p1)
}

func testAdminPermissionDenied(p0 string) bool {
	return authz.TestAdminPermissionDenied(p0)
}

func uatIntrinsicDecides(p0 string, p1 string, p2 store.AuthorityProvenance, p3 store.EffectCeiling, p4 string) bool {
	return authz.UatIntrinsicDecides(p0, p1, p2, p3, p4)
}

func uatRecordedHop(p0 string, p1 string, p2 store.AuthorityProvenance, p3 store.EffectCeiling) bool {
	return authz.UatRecordedHop(p0, p1, p2, p3)
}

func userSecretParentProofApplies(p0 authz.AuthzRequest, p1 string) bool {
	return authz.UserSecretParentProofApplies(p0, p1)
}

func validateRealProjectClass(p0 string, p1 authz.ProjectTargetClass) error {
	return authz.ValidateRealProjectClass(p0, p1)
}

func withMintEligibilityCache(p0 context.Context, p1 *authz.MintEligibilityCache) context.Context {
	return authz.WithMintEligibilityCache(p0, p1)
}

func wrapAuthzStoreWithTestFixtureClampWired(p0 store.Store, p1 authz.TestAdminTierHooks, p2 func(context.Context, string, string, string), p3 hubdeps.Callers) store.Store {
	return authz.WrapAuthzStoreWithTestFixtureClampWired(p0, p1, p2, p3)
}
