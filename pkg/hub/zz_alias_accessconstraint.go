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
// github.com/GoogleCloudPlatform/scion/pkg/hub/authz/accessconstraint
// by hack/pkgmove, so existing references in package hub keep compiling.

import (
	"context"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/authz/accessconstraint"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type (
	AccessConstraint       = accessconstraint.AccessConstraint
	AdjacentDomainCheck    = accessconstraint.AdjacentDomainCheck
	AffectedPrincipal      = accessconstraint.AffectedPrincipal
	AffectedPrincipalsPage = accessconstraint.AffectedPrincipalsPage
	AuditCredentialFunc    = accessconstraint.AuditCredentialFunc
	BindingsClamper        = accessconstraint.BindingsClamper
	BoundaryCapabilities   = accessconstraint.BoundaryCapabilities
	BoundaryImpact         = accessconstraint.BoundaryImpact
	BoundaryMetrics        = accessconstraint.BoundaryMetrics
	CapabilitiesService    = accessconstraint.CapabilitiesService
	CommitBlockedReason    = accessconstraint.CommitBlockedReason
	CommitRequest          = accessconstraint.CommitRequest
	CommitResult           = accessconstraint.CommitResult
	ConstraintCondition    = accessconstraint.ConstraintCondition
	ConstraintPreview      = accessconstraint.ConstraintPreview
	ConstraintScopeRef     = accessconstraint.ConstraintScopeRef
	DisableAllResult       = accessconstraint.DisableAllResult
	EventSubscription      = accessconstraint.EventSubscription
	GovernanceError        = accessconstraint.GovernanceError
	GovernanceService      = accessconstraint.GovernanceService
	GrantSource            = accessconstraint.GrantSource
	ImpactedPrincipal      = accessconstraint.ImpactedPrincipal
	IncompletenessReason   = accessconstraint.IncompletenessReason
	IntersectingBoundary   = accessconstraint.IntersectingBoundary
	InvalidationEvent      = accessconstraint.InvalidationEvent
	InvalidationEventBus   = accessconstraint.InvalidationEventBus
	InvalidationHandler    = accessconstraint.InvalidationHandler
	JobProgress            = accessconstraint.JobProgress
	LockoutAssessment      = accessconstraint.LockoutAssessment
	MembershipPath         = accessconstraint.MembershipPath
	PermissionImpact       = accessconstraint.PermissionImpact
	PermissionSource       = accessconstraint.PermissionSource
	PermissionSummary      = accessconstraint.PermissionSummary
	PreviewCompleteness    = accessconstraint.PreviewCompleteness
	PreviewJob             = accessconstraint.PreviewJob
	PreviewRequest         = accessconstraint.PreviewRequest
	PreviewResult          = accessconstraint.PreviewResult
	PreviewService         = accessconstraint.PreviewService
	PreviewWarning         = accessconstraint.PreviewWarning
	PrincipalRef           = accessconstraint.PrincipalRef
	RecoveryLock           = accessconstraint.RecoveryLock
	RecoveryPartialError   = accessconstraint.RecoveryPartialError
	RecoveryResult         = accessconstraint.RecoveryResult
	RecoveryService        = accessconstraint.RecoveryService
	SubjectKind            = accessconstraint.SubjectKind
	SubjectSelector        = accessconstraint.SubjectSelector
	TemporalImpact         = accessconstraint.TemporalImpact
	TokenValidationError   = accessconstraint.TokenValidationError
	userRemovalAction      = accessconstraint.UserRemovalAction
)

const (
	ClassificationMixed                = accessconstraint.ClassificationMixed
	ClassificationNoEffect             = accessconstraint.ClassificationNoEffect
	ClassificationRelax                = accessconstraint.ClassificationRelax
	ClassificationTighten              = accessconstraint.ClassificationTighten
	ErrCodeConstraintAdminLockout      = accessconstraint.ErrCodeConstraintAdminLockout
	ErrCodePreviewActorMismatch        = accessconstraint.ErrCodePreviewActorMismatch
	ErrCodePreviewConstraintMismatch   = accessconstraint.ErrCodePreviewConstraintMismatch
	ErrCodePreviewDraftModified        = accessconstraint.ErrCodePreviewDraftModified
	ErrCodePreviewIncomplete           = accessconstraint.ErrCodePreviewIncomplete
	ErrCodePreviewOperationMismatch    = accessconstraint.ErrCodePreviewOperationMismatch
	ErrCodePreviewRevisionMismatch     = accessconstraint.ErrCodePreviewRevisionMismatch
	ErrCodePreviewStateMismatch        = accessconstraint.ErrCodePreviewStateMismatch
	ErrCodePreviewTokenExpired         = accessconstraint.ErrCodePreviewTokenExpired
	ErrCodePreviewTokenInvalid         = accessconstraint.ErrCodePreviewTokenInvalid
	ErrCodePreviewTokenReplay          = accessconstraint.ErrCodePreviewTokenReplay
	EventBoundaryCreated               = accessconstraint.EventBoundaryCreated
	EventBoundaryDeleted               = accessconstraint.EventBoundaryDeleted
	EventBoundaryUpdated               = accessconstraint.EventBoundaryUpdated
	EventMembershipChanged             = accessconstraint.EventMembershipChanged
	EventPermissionRegistryChanged     = accessconstraint.EventPermissionRegistryChanged
	EventPrincipalStatusChanged        = accessconstraint.EventPrincipalStatusChanged
	EventProjectLifecycleChanged       = accessconstraint.EventProjectLifecycleChanged
	EventRecoveryCompleted             = accessconstraint.EventRecoveryCompleted
	EventRecoveryStarted               = accessconstraint.EventRecoveryStarted
	EventRoleBindingCreated            = accessconstraint.EventRoleBindingCreated
	EventRoleBindingDeleted            = accessconstraint.EventRoleBindingDeleted
	EventRoleBindingUpdated            = accessconstraint.EventRoleBindingUpdated
	IncompletenessCodeMembershipFailed = accessconstraint.IncompletenessCodeMembershipFailed
	IncompletenessCodePermissionFailed = accessconstraint.IncompletenessCodePermissionFailed
	IncompletenessCodeSubjectTooLarge  = accessconstraint.IncompletenessCodeSubjectTooLarge
	IncompletenessCodeTimeBudget       = accessconstraint.IncompletenessCodeTimeBudget
	JobStatusAccepted                  = accessconstraint.JobStatusAccepted
	JobStatusCancelled                 = accessconstraint.JobStatusCancelled
	JobStatusFailed                    = accessconstraint.JobStatusFailed
	JobStatusRunning                   = accessconstraint.JobStatusRunning
	JobStatusSucceeded                 = accessconstraint.JobStatusSucceeded
	PermissionConstraintAdmin          = accessconstraint.PermissionConstraintAdmin
	RelationshipBlocksRelaxation       = accessconstraint.RelationshipBlocksRelaxation
	RelationshipLimitsRelaxation       = accessconstraint.RelationshipLimitsRelaxation
	RelationshipNarrows                = accessconstraint.RelationshipNarrows
	RelationshipOverlaps               = accessconstraint.RelationshipOverlaps
	SubjectKindAllPrincipals           = accessconstraint.SubjectKindAllPrincipals
	SubjectKindGroupClosure            = accessconstraint.SubjectKindGroupClosure
	SubjectKindPrincipal               = accessconstraint.SubjectKindPrincipal
	WarningCodeDestructivePermRestored = accessconstraint.WarningCodeDestructivePermRestored
	WarningCodeLargeBlastRadius        = accessconstraint.WarningCodeLargeBlastRadius
	WarningCodePreviewDegraded         = accessconstraint.WarningCodePreviewDegraded
	WarningCodeRelaxationIncluded      = accessconstraint.WarningCodeRelaxationIncluded
	WarningCodeRelaxationMasked        = accessconstraint.WarningCodeRelaxationMasked
	WarningCodeScheduledActivation     = accessconstraint.WarningCodeScheduledActivation
	userRemovalDelete                  = accessconstraint.UserRemovalDelete
	userRemovalSuspend                 = accessconstraint.UserRemovalSuspend
)

var (
	CheckUserRemovalAdminLockout = accessconstraint.CheckUserRemovalAdminLockout
	ConstraintsToRestrictions    = accessconstraint.ConstraintsToRestrictions
	FilterApplicableConstraints  = accessconstraint.FilterApplicableConstraints
	IntersectMaximumPermissions  = accessconstraint.IntersectMaximumPermissions
	NewAdminUserInfo             = accessconstraint.NewAdminUserInfo
	NewBoundaryMetrics           = accessconstraint.NewBoundaryMetrics
	NewCapabilitiesService       = accessconstraint.NewCapabilitiesService
	NewGovernanceService         = accessconstraint.NewGovernanceService
	NewInvalidationEventBus      = accessconstraint.NewInvalidationEventBus
	NewPreviewService            = accessconstraint.NewPreviewService
	NewPreviewServiceWithKey     = accessconstraint.NewPreviewServiceWithKey
	NewRecoveryLock              = accessconstraint.NewRecoveryLock
	NewRecoveryService           = accessconstraint.NewRecoveryService
	NewUserAdminRemoval          = accessconstraint.NewUserAdminRemoval
	NormalizePrincipalType       = accessconstraint.NormalizePrincipalType
)

func checkRoleBindingRemovalAdminLockout(p0 context.Context, p1 store.Store, p2 time.Time, p3 ...*store.RoleBinding) error {
	return accessconstraint.CheckRoleBindingRemovalAdminLockout(p0, p1, p2, p3...)
}

func constraintScopeApplies(p0 *accessconstraint.AccessConstraint, p1 string, p2 string) bool {
	return accessconstraint.ConstraintScopeApplies(p0, p1, p2)
}

func lockConstraintAdminGuard(p0 context.Context, p1 store.Store) error {
	return accessconstraint.LockConstraintAdminGuard(p0, p1)
}

func normalizeClosureTypes(p0 map[string]struct{}) map[string]struct{} {
	return accessconstraint.NormalizeClosureTypes(p0)
}

func roleHasConstraintAdmin(p0 *store.RoleDefinition) bool {
	return accessconstraint.RoleHasConstraintAdmin(p0)
}

func storeToHubAccessConstraint(p0 *store.AccessConstraint) *accessconstraint.AccessConstraint {
	return accessconstraint.StoreToHubAccessConstraint(p0)
}
