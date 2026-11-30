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

// Package hubstorefakes provides reusable store.Store test doubles for pkg/hub
// tests. It is declared as testsupport in hack/areadag/dag.txt and is kept
// separate from pkg/hub/internal/hubtestutil so hubtestutil remains free of
// store.Store embeddings.
package hubstorefakes

import (
	"context"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// HookStore wraps a store.Store with optional per-method hook functions.
// Consolidating test wrappers onto HookStore avoids the ~1,976 promoted
// wrapper methods that cmd/compile generates for every distinct struct
// embedding store.Store in pkg/hub test shards.
//
// When Fault is non-nil and not active (Fault.Active() == false), all hooks
// are bypassed and calls delegate directly to the embedded Store. A nil Fault
// is always active.
type HookStore struct {
	store.Store
	Fault *hubtestutil.StoreFaultSwitch

	OnAddParticipant                       func(ctx context.Context, p *store.ConversationParticipant) error
	OnClaimAgentStart                      func(ctx context.Context, agentID, opID string, kind store.StartClaimKind, owner string, lease time.Duration) (store.StartClaim, error)
	OnCountAgents                          func(ctx context.Context, filter store.AgentFilter) (int, error)
	OnCountAgentsByPhaseIDs                func(ctx context.Context, filter store.AgentFilter) ([]store.IDPhase, error)
	OnCreateMutationAudit                  func(ctx context.Context, r *store.MutationAuditRecord) error
	OnCreateNotificationSubscription       func(ctx context.Context, sub *store.NotificationSubscription) error
	OnDeactivateAgentServiceAccountAssigns func(ctx context.Context, agentID string, d store.Deactivation) (int, error)
	OnDeactivateDelegationEdgesForDelegate func(ctx context.Context, delegateType, delegateID string, d store.Deactivation) (int, error)
	OnDeleteAgent                          func(ctx context.Context, id string) error
	OnEnsureParticipant                    func(ctx context.Context, p *store.ConversationParticipant) error
	OnFinalizeAgentDeletion                func(ctx context.Context, id string, pred store.DeletionPredicate, mode store.DeletionFinalizeMode, set store.DeletionFields, hook store.DeletionFinalizeHook) (int, error)
	OnGetAgent                             func(ctx context.Context, id string) (*store.Agent, error)
	OnGetAgentBySlug                       func(ctx context.Context, projectID, slug string) (*store.Agent, error)
	OnGetAgentsByIDs                       func(ctx context.Context, ids []string) (map[string]*store.Agent, error)
	OnGetConversationsByExternalRefs       func(ctx context.Context, surface string, refs []string) (map[string]*store.Conversation, error)
	OnGetDelegationEdgesForDelegate        func(ctx context.Context, delegateType, delegateID string) ([]*store.DelegationEdge, error)
	OnGetEffectiveGroups                   func(ctx context.Context, userID string) ([]string, error)
	OnGetEffectiveGroupsForAgent           func(ctx context.Context, agentID string) ([]string, error)
	OnGetGroupMembers                      func(ctx context.Context, groupID string) ([]store.GroupMember, error)
	OnGetLimitDefinitionByName             func(ctx context.Context, name string) (*store.LimitDefinition, error)
	OnGetProject                           func(ctx context.Context, id string) (*store.Project, error)
	OnGetRoleDefinitionsByIDs              func(ctx context.Context, ids []string) (map[string]*store.RoleDefinition, error)
	OnGetRuntimeBroker                     func(ctx context.Context, id string) (*store.RuntimeBroker, error)
	OnGetUser                              func(ctx context.Context, id string) (*store.User, error)
	OnGetUserAccessToken                   func(ctx context.Context, id string) (*store.UserAccessToken, error)
	OnGetUsersByIDs                        func(ctx context.Context, ids []string) (map[string]*store.User, error)
	OnHasOutstandingBrokerDispatch         func(ctx context.Context, agentID, op string) (bool, error)
	OnListAccessConstraints                func(ctx context.Context, limit, offset int) ([]*store.AccessConstraint, error)
	OnListAgentMembers                     func(ctx context.Context, filter store.AgentFilter, sort, dir string, max int) ([]store.AgentMember, error)
	OnListAgents                           func(ctx context.Context, filter store.AgentFilter, opts store.ListOptions) (*store.ListResult[store.Agent], error)
	OnListMessages                         func(ctx context.Context, filter store.MessageFilter, opts store.ListOptions) (*store.ListResult[store.Message], error)
	OnListProjectMembers                   func(ctx context.Context, projectID string) ([]*store.ProjectMembership, error)
	OnListRoleBindingsForPrincipals        func(ctx context.Context, principals []store.PrincipalRef, scopeTypes, scopeIDs []string) ([]*store.RoleBinding, error)
	OnPing                                 func(ctx context.Context) error
	OnRefreshRuntimeBrokerState            func(ctx context.Context, id string, refresh func(*store.RuntimeBroker) bool) error
	OnRevokeAgentCredentialsByAgent        func(ctx context.Context, agentID, revokedBy, reason string) (int, error)
	OnSwapAutoSuspendRunIntent             func(ctx context.Context, agentID string, intent store.RunIntent, clear bool) (store.RunIntent, time.Time, error)
	OnSwapRunIntent                        func(ctx context.Context, agentID string, intent store.RunIntent) (store.RunIntent, time.Time, error)
	OnSwapSystemRunIntent                  func(ctx context.Context, agentID string, intent store.RunIntent) (store.RunIntent, time.Time, error)
	OnUpdateAgentDeletion                  func(ctx context.Context, id string, pred store.DeletionPredicate, set store.DeletionFields) (int, error)
	OnUpdateRuntimeBroker                  func(ctx context.Context, broker *store.RuntimeBroker) error
	OnWithTx                               func(ctx context.Context, fn func(tx store.Store) error) error
}

func (h *HookStore) AddParticipant(ctx context.Context, p *store.ConversationParticipant) error {
	if h.OnAddParticipant != nil && h.Fault.Active() {
		return h.OnAddParticipant(ctx, p)
	}
	return h.Store.AddParticipant(ctx, p)
}

func (h *HookStore) ClaimAgentStart(ctx context.Context, agentID, opID string, kind store.StartClaimKind, owner string, lease time.Duration) (store.StartClaim, error) {
	if h.OnClaimAgentStart != nil && h.Fault.Active() {
		return h.OnClaimAgentStart(ctx, agentID, opID, kind, owner, lease)
	}
	return h.Store.ClaimAgentStart(ctx, agentID, opID, kind, owner, lease)
}

func (h *HookStore) CountAgents(ctx context.Context, filter store.AgentFilter) (int, error) {
	if h.OnCountAgents != nil && h.Fault.Active() {
		return h.OnCountAgents(ctx, filter)
	}
	return h.Store.CountAgents(ctx, filter)
}

func (h *HookStore) CountAgentsByPhaseIDs(ctx context.Context, filter store.AgentFilter) ([]store.IDPhase, error) {
	if h.OnCountAgentsByPhaseIDs != nil && h.Fault.Active() {
		return h.OnCountAgentsByPhaseIDs(ctx, filter)
	}
	return h.Store.CountAgentsByPhaseIDs(ctx, filter)
}

func (h *HookStore) CreateMutationAudit(ctx context.Context, r *store.MutationAuditRecord) error {
	if h.OnCreateMutationAudit != nil && h.Fault.Active() {
		return h.OnCreateMutationAudit(ctx, r)
	}
	return h.Store.CreateMutationAudit(ctx, r)
}

func (h *HookStore) CreateNotificationSubscription(ctx context.Context, sub *store.NotificationSubscription) error {
	if h.OnCreateNotificationSubscription != nil && h.Fault.Active() {
		return h.OnCreateNotificationSubscription(ctx, sub)
	}
	return h.Store.CreateNotificationSubscription(ctx, sub)
}

func (h *HookStore) DeactivateAgentServiceAccountAssignments(ctx context.Context, agentID string, d store.Deactivation) (int, error) {
	if h.OnDeactivateAgentServiceAccountAssigns != nil && h.Fault.Active() {
		return h.OnDeactivateAgentServiceAccountAssigns(ctx, agentID, d)
	}
	return h.Store.DeactivateAgentServiceAccountAssignments(ctx, agentID, d)
}

func (h *HookStore) DeactivateDelegationEdgesForDelegate(ctx context.Context, delegateType, delegateID string, d store.Deactivation) (int, error) {
	if h.OnDeactivateDelegationEdgesForDelegate != nil && h.Fault.Active() {
		return h.OnDeactivateDelegationEdgesForDelegate(ctx, delegateType, delegateID, d)
	}
	return h.Store.DeactivateDelegationEdgesForDelegate(ctx, delegateType, delegateID, d)
}

func (h *HookStore) DeleteAgent(ctx context.Context, id string) error {
	if h.OnDeleteAgent != nil && h.Fault.Active() {
		return h.OnDeleteAgent(ctx, id)
	}
	return h.Store.DeleteAgent(ctx, id)
}

func (h *HookStore) EnsureParticipant(ctx context.Context, p *store.ConversationParticipant) error {
	if h.OnEnsureParticipant != nil && h.Fault.Active() {
		return h.OnEnsureParticipant(ctx, p)
	}
	return h.Store.EnsureParticipant(ctx, p)
}

func (h *HookStore) FinalizeAgentDeletion(ctx context.Context, id string, pred store.DeletionPredicate, mode store.DeletionFinalizeMode, set store.DeletionFields, hook store.DeletionFinalizeHook) (int, error) {
	if h.OnFinalizeAgentDeletion != nil && h.Fault.Active() {
		return h.OnFinalizeAgentDeletion(ctx, id, pred, mode, set, hook)
	}
	return h.Store.FinalizeAgentDeletion(ctx, id, pred, mode, set, hook)
}

func (h *HookStore) GetAgent(ctx context.Context, id string) (*store.Agent, error) {
	if h.OnGetAgent != nil && h.Fault.Active() {
		return h.OnGetAgent(ctx, id)
	}
	return h.Store.GetAgent(ctx, id)
}

func (h *HookStore) GetAgentBySlug(ctx context.Context, projectID, slug string) (*store.Agent, error) {
	if h.OnGetAgentBySlug != nil && h.Fault.Active() {
		return h.OnGetAgentBySlug(ctx, projectID, slug)
	}
	return h.Store.GetAgentBySlug(ctx, projectID, slug)
}

func (h *HookStore) GetAgentsByIDs(ctx context.Context, ids []string) (map[string]*store.Agent, error) {
	if h.OnGetAgentsByIDs != nil && h.Fault.Active() {
		return h.OnGetAgentsByIDs(ctx, ids)
	}
	return h.Store.GetAgentsByIDs(ctx, ids)
}

func (h *HookStore) GetConversationsByExternalRefs(ctx context.Context, surface string, refs []string) (map[string]*store.Conversation, error) {
	if h.OnGetConversationsByExternalRefs != nil && h.Fault.Active() {
		return h.OnGetConversationsByExternalRefs(ctx, surface, refs)
	}
	return h.Store.GetConversationsByExternalRefs(ctx, surface, refs)
}

func (h *HookStore) GetDelegationEdgesForDelegate(ctx context.Context, delegateType, delegateID string) ([]*store.DelegationEdge, error) {
	if h.OnGetDelegationEdgesForDelegate != nil && h.Fault.Active() {
		return h.OnGetDelegationEdgesForDelegate(ctx, delegateType, delegateID)
	}
	return h.Store.GetDelegationEdgesForDelegate(ctx, delegateType, delegateID)
}

func (h *HookStore) GetEffectiveGroups(ctx context.Context, userID string) ([]string, error) {
	if h.OnGetEffectiveGroups != nil && h.Fault.Active() {
		return h.OnGetEffectiveGroups(ctx, userID)
	}
	return h.Store.GetEffectiveGroups(ctx, userID)
}

func (h *HookStore) GetEffectiveGroupsForAgent(ctx context.Context, agentID string) ([]string, error) {
	if h.OnGetEffectiveGroupsForAgent != nil && h.Fault.Active() {
		return h.OnGetEffectiveGroupsForAgent(ctx, agentID)
	}
	return h.Store.GetEffectiveGroupsForAgent(ctx, agentID)
}

func (h *HookStore) GetGroupMembers(ctx context.Context, groupID string) ([]store.GroupMember, error) {
	if h.OnGetGroupMembers != nil && h.Fault.Active() {
		return h.OnGetGroupMembers(ctx, groupID)
	}
	return h.Store.GetGroupMembers(ctx, groupID)
}

func (h *HookStore) GetLimitDefinitionByName(ctx context.Context, name string) (*store.LimitDefinition, error) {
	if h.OnGetLimitDefinitionByName != nil && h.Fault.Active() {
		return h.OnGetLimitDefinitionByName(ctx, name)
	}
	return h.Store.GetLimitDefinitionByName(ctx, name)
}

func (h *HookStore) GetProject(ctx context.Context, id string) (*store.Project, error) {
	if h.OnGetProject != nil && h.Fault.Active() {
		return h.OnGetProject(ctx, id)
	}
	return h.Store.GetProject(ctx, id)
}

func (h *HookStore) GetRoleDefinitionsByIDs(ctx context.Context, ids []string) (map[string]*store.RoleDefinition, error) {
	if h.OnGetRoleDefinitionsByIDs != nil && h.Fault.Active() {
		return h.OnGetRoleDefinitionsByIDs(ctx, ids)
	}
	return h.Store.GetRoleDefinitionsByIDs(ctx, ids)
}

func (h *HookStore) GetRuntimeBroker(ctx context.Context, id string) (*store.RuntimeBroker, error) {
	if h.OnGetRuntimeBroker != nil && h.Fault.Active() {
		return h.OnGetRuntimeBroker(ctx, id)
	}
	return h.Store.GetRuntimeBroker(ctx, id)
}

func (h *HookStore) GetUser(ctx context.Context, id string) (*store.User, error) {
	if h.OnGetUser != nil && h.Fault.Active() {
		return h.OnGetUser(ctx, id)
	}
	return h.Store.GetUser(ctx, id)
}

func (h *HookStore) GetUserAccessToken(ctx context.Context, id string) (*store.UserAccessToken, error) {
	if h.OnGetUserAccessToken != nil && h.Fault.Active() {
		return h.OnGetUserAccessToken(ctx, id)
	}
	return h.Store.GetUserAccessToken(ctx, id)
}

func (h *HookStore) GetUsersByIDs(ctx context.Context, ids []string) (map[string]*store.User, error) {
	if h.OnGetUsersByIDs != nil && h.Fault.Active() {
		return h.OnGetUsersByIDs(ctx, ids)
	}
	return h.Store.GetUsersByIDs(ctx, ids)
}

func (h *HookStore) HasOutstandingBrokerDispatch(ctx context.Context, agentID, op string) (bool, error) {
	if h.OnHasOutstandingBrokerDispatch != nil && h.Fault.Active() {
		return h.OnHasOutstandingBrokerDispatch(ctx, agentID, op)
	}
	return h.Store.HasOutstandingBrokerDispatch(ctx, agentID, op)
}

func (h *HookStore) ListAccessConstraints(ctx context.Context, limit, offset int) ([]*store.AccessConstraint, error) {
	if h.OnListAccessConstraints != nil && h.Fault.Active() {
		return h.OnListAccessConstraints(ctx, limit, offset)
	}
	return h.Store.ListAccessConstraints(ctx, limit, offset)
}

func (h *HookStore) ListAgentMembers(ctx context.Context, filter store.AgentFilter, sort, dir string, max int) ([]store.AgentMember, error) {
	if h.OnListAgentMembers != nil && h.Fault.Active() {
		return h.OnListAgentMembers(ctx, filter, sort, dir, max)
	}
	return h.Store.ListAgentMembers(ctx, filter, sort, dir, max)
}

func (h *HookStore) ListAgents(ctx context.Context, filter store.AgentFilter, opts store.ListOptions) (*store.ListResult[store.Agent], error) {
	if h.OnListAgents != nil && h.Fault.Active() {
		return h.OnListAgents(ctx, filter, opts)
	}
	return h.Store.ListAgents(ctx, filter, opts)
}

func (h *HookStore) ListMessages(ctx context.Context, filter store.MessageFilter, opts store.ListOptions) (*store.ListResult[store.Message], error) {
	if h.OnListMessages != nil && h.Fault.Active() {
		return h.OnListMessages(ctx, filter, opts)
	}
	return h.Store.ListMessages(ctx, filter, opts)
}

func (h *HookStore) ListProjectMembers(ctx context.Context, projectID string) ([]*store.ProjectMembership, error) {
	if h.OnListProjectMembers != nil && h.Fault.Active() {
		return h.OnListProjectMembers(ctx, projectID)
	}
	return h.Store.ListProjectMembers(ctx, projectID)
}

func (h *HookStore) ListRoleBindingsForPrincipals(ctx context.Context, principals []store.PrincipalRef, scopeTypes, scopeIDs []string) ([]*store.RoleBinding, error) {
	if h.OnListRoleBindingsForPrincipals != nil && h.Fault.Active() {
		return h.OnListRoleBindingsForPrincipals(ctx, principals, scopeTypes, scopeIDs)
	}
	return h.Store.ListRoleBindingsForPrincipals(ctx, principals, scopeTypes, scopeIDs)
}

func (h *HookStore) Ping(ctx context.Context) error {
	if h.OnPing != nil && h.Fault.Active() {
		return h.OnPing(ctx)
	}
	return h.Store.Ping(ctx)
}

func (h *HookStore) RefreshRuntimeBrokerState(ctx context.Context, id string, refresh func(*store.RuntimeBroker) bool) error {
	if h.OnRefreshRuntimeBrokerState != nil && h.Fault.Active() {
		return h.OnRefreshRuntimeBrokerState(ctx, id, refresh)
	}
	return h.Store.RefreshRuntimeBrokerState(ctx, id, refresh)
}

func (h *HookStore) RevokeAgentCredentialsByAgent(ctx context.Context, agentID, revokedBy, reason string) (int, error) {
	if h.OnRevokeAgentCredentialsByAgent != nil && h.Fault.Active() {
		return h.OnRevokeAgentCredentialsByAgent(ctx, agentID, revokedBy, reason)
	}
	return h.Store.RevokeAgentCredentialsByAgent(ctx, agentID, revokedBy, reason)
}

func (h *HookStore) SwapAutoSuspendRunIntent(ctx context.Context, agentID string, intent store.RunIntent, clear bool) (store.RunIntent, time.Time, error) {
	if h.OnSwapAutoSuspendRunIntent != nil && h.Fault.Active() {
		return h.OnSwapAutoSuspendRunIntent(ctx, agentID, intent, clear)
	}
	return h.Store.SwapAutoSuspendRunIntent(ctx, agentID, intent, clear)
}

func (h *HookStore) SwapRunIntent(ctx context.Context, agentID string, intent store.RunIntent) (store.RunIntent, time.Time, error) {
	if h.OnSwapRunIntent != nil && h.Fault.Active() {
		return h.OnSwapRunIntent(ctx, agentID, intent)
	}
	return h.Store.SwapRunIntent(ctx, agentID, intent)
}

func (h *HookStore) SwapSystemRunIntent(ctx context.Context, agentID string, intent store.RunIntent) (store.RunIntent, time.Time, error) {
	if h.OnSwapSystemRunIntent != nil && h.Fault.Active() {
		return h.OnSwapSystemRunIntent(ctx, agentID, intent)
	}
	return h.Store.SwapSystemRunIntent(ctx, agentID, intent)
}

func (h *HookStore) UpdateAgentDeletion(ctx context.Context, id string, pred store.DeletionPredicate, set store.DeletionFields) (int, error) {
	if h.OnUpdateAgentDeletion != nil && h.Fault.Active() {
		return h.OnUpdateAgentDeletion(ctx, id, pred, set)
	}
	return h.Store.UpdateAgentDeletion(ctx, id, pred, set)
}

func (h *HookStore) UpdateRuntimeBroker(ctx context.Context, broker *store.RuntimeBroker) error {
	if h.OnUpdateRuntimeBroker != nil && h.Fault.Active() {
		return h.OnUpdateRuntimeBroker(ctx, broker)
	}
	return h.Store.UpdateRuntimeBroker(ctx, broker)
}

func (h *HookStore) WithTx(ctx context.Context, fn func(tx store.Store) error) error {
	if h.OnWithTx != nil && h.Fault.Active() {
		return h.OnWithTx(ctx, fn)
	}
	return h.Store.WithTx(ctx, fn)
}
