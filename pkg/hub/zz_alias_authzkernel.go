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
// github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel
// by hack/pkgmove, so existing references in package hub keep compiling.

import (
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
)

type (
	Action               = authzkernel.Action
	ActivationResult     = authzkernel.ActivationResult
	CandidateBinding     = authzkernel.CandidateBinding
	GrantProvenance      = authzkernel.GrantProvenance
	KernelDecision       = authzkernel.KernelDecision
	KernelProvenance     = authzkernel.KernelProvenance
	KernelRequest        = authzkernel.KernelRequest
	MaterialDeliveryItem = authzkernel.MaterialDeliveryItem
	MaterialRecordKind   = authzkernel.MaterialRecordKind
	PrincipalContext     = authzkernel.PrincipalContext
	PrincipalKind        = authzkernel.PrincipalKind
	Resource             = authzkernel.Resource
	ResourceContext      = authzkernel.ResourceContext
	Restriction          = authzkernel.Restriction
	RestrictionResult    = authzkernel.RestrictionResult
	RolePermissions      = authzkernel.RolePermissions
)

const (
	ActionAddMember                = authzkernel.ActionAddMember
	ActionAdmin                    = authzkernel.ActionAdmin
	ActionAssign                   = authzkernel.ActionAssign
	ActionAttach                   = authzkernel.ActionAttach
	ActionAutoProvide              = authzkernel.ActionAutoProvide
	ActionChatPost                 = authzkernel.ActionChatPost
	ActionClone                    = authzkernel.ActionClone
	ActionCreate                   = authzkernel.ActionCreate
	ActionCreateGlobal             = authzkernel.ActionCreateGlobal
	ActionDelete                   = authzkernel.ActionDelete
	ActionDeleteGlobal             = authzkernel.ActionDeleteGlobal
	ActionDeliver                  = authzkernel.ActionDeliver
	ActionDispatch                 = authzkernel.ActionDispatch
	ActionEvaluate                 = authzkernel.ActionEvaluate
	ActionExecute                  = authzkernel.ActionExecute
	ActionInvite                   = authzkernel.ActionInvite
	ActionIssue                    = authzkernel.ActionIssue
	ActionLifecycle                = authzkernel.ActionLifecycle
	ActionList                     = authzkernel.ActionList
	ActionManage                   = authzkernel.ActionManage
	ActionManageMessagePolicies    = authzkernel.ActionManageMessagePolicies
	ActionManagePreStartHooks      = authzkernel.ActionManagePreStartHooks
	ActionManageSystemOneInstances = authzkernel.ActionManageSystemOneInstances
	ActionManageVisitors           = authzkernel.ActionManageVisitors
	ActionMessage                  = authzkernel.ActionMessage
	ActionMint                     = authzkernel.ActionMint
	ActionPortAccess               = authzkernel.ActionPortAccess
	ActionPromote                  = authzkernel.ActionPromote
	ActionRead                     = authzkernel.ActionRead
	ActionReadMessagePolicies      = authzkernel.ActionReadMessagePolicies
	ActionRegister                 = authzkernel.ActionRegister
	ActionRemoveMember             = authzkernel.ActionRemoveMember
	ActionSend                     = authzkernel.ActionSend
	ActionSetMessageMode           = authzkernel.ActionSetMessageMode
	ActionSetMessagingPolicy       = authzkernel.ActionSetMessagingPolicy
	ActionStart                    = authzkernel.ActionStart
	ActionStop                     = authzkernel.ActionStop
	ActionStopAll                  = authzkernel.ActionStopAll
	ActionSuspend                  = authzkernel.ActionSuspend
	ActionTestMessagePolicies      = authzkernel.ActionTestMessagePolicies
	ActionTrajectoryForceDelete    = authzkernel.ActionTrajectoryForceDelete
	ActionTrajectoryRead           = authzkernel.ActionTrajectoryRead
	ActionTunnel                   = authzkernel.ActionTunnel
	ActionUpdate                   = authzkernel.ActionUpdate
	ActionUpdateGlobal             = authzkernel.ActionUpdateGlobal
	ActionUse                      = authzkernel.ActionUse
	ActionVerify                   = authzkernel.ActionVerify
	ActionWrite                    = authzkernel.ActionWrite
	MaterialRecordEnvVar           = authzkernel.MaterialRecordEnvVar
	MaterialRecordSecret           = authzkernel.MaterialRecordSecret
	PrincipalKindAgent             = authzkernel.PrincipalKindAgent
	PrincipalKindAgentDelegated    = authzkernel.PrincipalKindAgentDelegated
	PrincipalKindBroker            = authzkernel.PrincipalKindBroker
	PrincipalKindDev               = authzkernel.PrincipalKindDev
	PrincipalKindFederatedAgent    = authzkernel.PrincipalKindFederatedAgent
	PrincipalKindFederatedService  = authzkernel.PrincipalKindFederatedService
	PrincipalKindFederatedUser     = authzkernel.PrincipalKindFederatedUser
	PrincipalKindUser              = authzkernel.PrincipalKindUser
	PrincipalKindVisitor           = authzkernel.PrincipalKindVisitor
	ScopeTypeProject               = authzkernel.ScopeTypeProject
	ScopeTypeSystem                = authzkernel.ScopeTypeSystem
)

var (
	Evaluate           = authzkernel.Evaluate
	NewRolePermissions = authzkernel.NewRolePermissions
)

func evaluateActivation(p0 *authzkernel.CandidateBinding, p1 time.Time) authzkernel.ActivationResult {
	return authzkernel.EvaluateActivation(p0, p1)
}
