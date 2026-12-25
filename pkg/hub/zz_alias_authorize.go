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
// github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authorize
// by hack/pkgmove, so existing references in package hub keep compiling.

import (
	"context"
	"net/http"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authorize"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubdeps"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

type (
	EffectiveMembershipResult      = authorize.EffectiveMembershipResult
	KeysAuthzDecision              = authorize.KeysAuthzDecision
	MessageDecision                = authorize.MessageDecision
	MessageDenialCode              = authorize.MessageDenialCode
	MessageModeGrantDecision       = authorize.MessageModeGrantDecision
	agentCreateDenial              = authorize.AgentCreateDenial
	agentTargetDenial              = authorize.AgentTargetDenial
	authorizeService               = authorize.AuthorizeService
	authorizeServiceDeps           = authorize.AuthorizeServiceDeps
	authorizedCandidatePage[T any] = authorize.AuthorizedCandidatePage[T]
	authorizedListResult[T any]    = authorize.AuthorizedListResult[T]
	selfScopeCheck                 = authorize.SelfScopeCheck
)

const (
	MessageDenialAttachmentNotFound              = authorize.MessageDenialAttachmentNotFound
	MessageDenialAttachmentUnauthorized          = authorize.MessageDenialAttachmentUnauthorized
	MessageDenialCrossProjectAttachUnsupported   = authorize.MessageDenialCrossProjectAttachUnsupported
	MessageDenialCrossProjectContentUnauthorized = authorize.MessageDenialCrossProjectContentUnauthorized
	MessageDenialCrossProjectDisabled            = authorize.MessageDenialCrossProjectDisabled
	MessageDenialCrossProjectGroupsUnsupported   = authorize.MessageDenialCrossProjectGroupsUnsupported
	MessageDenialCrossProjectInboundNone         = authorize.MessageDenialCrossProjectInboundNone
	MessageDenialCrossProjectNotMember           = authorize.MessageDenialCrossProjectNotMember
	MessageDenialCrossProjectScheduledDenied     = authorize.MessageDenialCrossProjectScheduledDenied
	MessageDenialCrossProjectScheduledDisabled   = authorize.MessageDenialCrossProjectScheduledDisabled
	MessageDenialCrossProjectScheduledTarget     = authorize.MessageDenialCrossProjectScheduledTarget
	MessageDenialCrossProjectSenderMode          = authorize.MessageDenialCrossProjectSenderMode
	MessageDenialCrossProjectTargetMode          = authorize.MessageDenialCrossProjectTargetMode
	MessageDenialCrossProjectUnsupported         = authorize.MessageDenialCrossProjectUnsupported
	MessageDenialCrossProjectUntrusted           = authorize.MessageDenialCrossProjectUntrusted
	MessageDenialDeliveryDuplicate               = authorize.MessageDenialDeliveryDuplicate
	MessageDenialNone                            = authorize.MessageDenialNone
	MessageDenialPolicyRejected                  = authorize.MessageDenialPolicyRejected
	MessageDenialScheduledCreatorDeleted         = authorize.MessageDenialScheduledCreatorDeleted
	MessageDenialScheduledCreatorInactive        = authorize.MessageDenialScheduledCreatorInactive
	MessageDenialScheduledModeChanged            = authorize.MessageDenialScheduledModeChanged
	MessageDenialScheduledTargetDeleted          = authorize.MessageDenialScheduledTargetDeleted
	ReasonModeDirectNoEdge                       = authorize.ReasonModeDirectNoEdge
	ReasonModeIncompatible                       = authorize.ReasonModeIncompatible
	ReasonModeTreeOutside                        = authorize.ReasonModeTreeOutside
	agentCreateDenyMessage                       = authorize.AgentCreateDenyMessage
	agentTargetDenyMessage                       = authorize.AgentTargetDenyMessage
	authorizedListMaxCandidates                  = authorize.AuthorizedListMaxCandidates
	authorizedListMaxPageSize                    = authorize.AuthorizedListMaxPageSize
	messageReasonSenderNotPermitted              = authorize.MessageReasonSenderNotPermitted
	selfScopeReasonCredential                    = authorize.SelfScopeReasonCredential
)

var (
	agentActionPermission                   = authorize.AgentActionPermission
	agentCreateResource                     = authorize.AgentCreateResource
	agentFullHistoryDecideWith              = authorize.AgentFullHistoryDecideWith
	harnessConfigScopeResource              = authorize.HarnessConfigScopeResource
	harnessConfigUserScopeResource          = authorize.HarnessConfigUserScopeResource
	logAuthzDenial                          = authorize.LogAuthzDenial
	preBodyAgentCreateProject               = authorize.PreBodyAgentCreateProject
	scopedCursorBinding                     = authorize.ScopedCursorBinding
	selfPermissionResourceAction            = authorize.SelfPermissionResourceAction
	selfScopedDecisionWith                  = authorize.SelfScopedDecisionWith
	templateScopeResource                   = authorize.TemplateScopeResource
	templateUserScopeResource               = authorize.TemplateUserScopeResource
	writeAgentTargetDenial                  = authorize.WriteAgentTargetDenial
	writeForbiddenDenial                    = authorize.WriteForbiddenDenial
	writeForbiddenDenialCause               = authorize.WriteForbiddenDenialCause
	writeForbiddenDenialMissingSelectors    = authorize.WriteForbiddenDenialMissingSelectors
	writeForbiddenStructured                = authorize.WriteForbiddenStructured
	writeForbiddenStructuredDenial          = authorize.WriteForbiddenStructuredDenial
	writeForbiddenStructuredDenialCause     = authorize.WriteForbiddenStructuredDenialCause
	writeForbiddenStructuredDenialCauseCode = authorize.WriteForbiddenStructuredDenialCauseCode
)

func allowedMutationCredential(p0 principal.CredentialKind) bool {
	return authorize.AllowedMutationCredential(p0)
}

func authorizeDeferredAuthoringCredentialWith(p0 http.ResponseWriter, p1 *http.Request, p2 hubdeps.Callers, p3 hubdeps.IdentityClassifier) bool {
	return authorize.AuthorizeDeferredAuthoringCredentialWith(p0, p1, p2, p3)
}

func authorizeScheduleAuthoringCredentialWith(p0 http.ResponseWriter, p1 *http.Request, p2 hubdeps.Callers, p3 hubdeps.IdentityClassifier) bool {
	return authorize.AuthorizeScheduleAuthoringCredentialWith(p0, p1, p2, p3)
}

func authorizedListCursor(p0 time.Time, p1 string, p2 string) string {
	return authorize.AuthorizedListCursor(p0, p1, p2)
}

func authorizedList[T any](p0 context.Context, p1 principal.Identity, p2 string, p3 int, p4 func(context.Context, string, int) (authorize.AuthorizedCandidatePage[T], error), p5 func(*T) authzkernel.Resource, p6 func(*T) string, p7 func(context.Context, principal.Identity, []authzkernel.Resource) ([]bool, error)) (authorize.AuthorizedListResult[T], error) {
	return authorize.AuthorizedList[T](p0, p1, p2, p3, p4, p5, p6, p7)
}

func builtInRoleName(p0 *store.RoleDefinition) string {
	return authorize.BuiltInRoleName(p0)
}

func checkEffectiveMembershipWith(p0 context.Context, p1 store.Store, p2 func(context.Context, store.Store, string, []*store.RoleBinding) ([]*store.RoleBinding, error), p3 string, p4 string) authorize.EffectiveMembershipResult {
	return authorize.CheckEffectiveMembershipWith(p0, p1, p2, p3, p4)
}

func evaluateEffectiveMembership(p0 string, p1 string, p2 time.Time, p3 []*store.RoleBinding, p4 []*store.RoleBinding, p5 map[string]*store.RoleDefinition) authorize.EffectiveMembershipResult {
	return authorize.EvaluateEffectiveMembership(p0, p1, p2, p3, p4, p5)
}

func filterSelfScopedRows[T any](p0 *authorize.SelfScopeCheck, p1 []T, p2 func(T) string) []T {
	return authorize.FilterSelfScopedRows[T](p0, p1, p2)
}

func higherProjectRole(p0 string, p1 string) string {
	return authorize.HigherProjectRole(p0, p1)
}

func isModeIncrease(p0 string, p1 string) bool {
	return authorize.IsModeIncrease(p0, p1)
}

func newAuthorizeService(p0 authorize.AuthorizeServiceDeps) authorize.AuthorizeService {
	return authorize.NewAuthorizeService(p0)
}

func parseAuthorizedListLimit(p0 string) (int, error) {
	return authorize.ParseAuthorizedListLimit(p0)
}

func projectRoleLevel(p0 string) int {
	return authorize.ProjectRoleLevel(p0)
}

func validateAuthorizedListCursor(p0 string, p1 string) error {
	return authorize.ValidateAuthorizedListCursor(p0, p1)
}

func writeForbidden(p0 http.ResponseWriter, p1 string) {
	authorize.WriteForbidden(p0, p1)
}
