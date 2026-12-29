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
	"encoding/json"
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

	OnAddGroupMember                                   func(ctx context.Context, member *store.GroupMember) error
	OnAddParticipant                                   func(ctx context.Context, p *store.ConversationParticipant) error
	OnClaimAgentStart                                  func(ctx context.Context, agentID, opID string, kind store.StartClaimKind, owner string, lease time.Duration) (store.StartClaim, error)
	OnClaimAgentStop                                   func(ctx context.Context, agentID, owner string, intentAt time.Time, ttl time.Duration) (store.StartClaim, error)
	OnClose                                            func() error
	OnCountAgents                                      func(ctx context.Context, filter store.AgentFilter) (int, error)
	OnCountAgentsByPhaseIDs                            func(ctx context.Context, filter store.AgentFilter) ([]store.IDPhase, error)
	OnCreateAgent                                      func(ctx context.Context, agent *store.Agent) error
	OnCreateAgentDelegatedCredential                   func(ctx context.Context, cred *store.AgentDelegatedCredential) error
	OnCreateAgentDelegationGrant                       func(ctx context.Context, grant *store.AgentDelegationGrant) error
	OnCreateDecisionPrompt                             func(ctx context.Context, in *store.DecisionPromptInput) (*store.DecisionPromptResult, error)
	OnCreateEnvVar                                     func(ctx context.Context, envVar *store.EnvVar) error
	OnCreateFederatedUser                              func(ctx context.Context, user *store.User) error
	OnCreateGCPServiceAccount                          func(ctx context.Context, sa *store.GCPServiceAccount) error
	OnCreateHarnessConfig                              func(ctx context.Context, hc *store.HarnessConfig) error
	OnUpdateHarnessConfigContent                       func(ctx context.Context, hc *store.HarnessConfig, expected store.HarnessConfigContentPrecondition) error
	OnCreateJiraServiceAccount                         func(ctx context.Context, sa *store.JiraServiceAccount) error
	OnCreateMessage                                    func(ctx context.Context, msg *store.Message) error
	OnCreateMutationAudit                              func(ctx context.Context, r *store.MutationAuditRecord) error
	OnCreateNotification                               func(ctx context.Context, notif *store.Notification) error
	OnCreateNotificationSubscription                   func(ctx context.Context, sub *store.NotificationSubscription) error
	OnCreateProjectGitSSHKey                           func(ctx context.Context, key *store.ProjectGitSSHKey) (*store.ProjectGitSSHKey, error)
	OnCommitProjectWorkspaceMigration                  func(ctx context.Context, in store.WorkspaceMigrationCommitInput) (*store.Project, *store.ProjectWorkspaceMigration, error)
	OnCreateProjectPreStartHook                        func(ctx context.Context, hook *store.ProjectPreStartHook) (*store.ProjectPreStartHook, error)
	OnCreateSkill                                      func(ctx context.Context, skill *store.Skill) error
	OnCreateSkillVersion                               func(ctx context.Context, sv *store.SkillVersion) error
	OnCreateTemplate                                   func(ctx context.Context, tmpl *store.Template) error
	OnCreateUser                                       func(ctx context.Context, user *store.User) error
	OnCreateUserAccessToken                            func(ctx context.Context, token *store.UserAccessToken) error
	OnCreateVisitorRoleBinding                         func(ctx context.Context, rb *store.RoleBinding) (*store.RoleBinding, error)
	OnDBNow                                            func(ctx context.Context) (time.Time, error)
	OnDeactivateAgentServiceAccountAssigns             func(ctx context.Context, agentID string, d store.Deactivation) (int, error)
	OnDeactivateDelegationEdgesForDelegate             func(ctx context.Context, delegateType, delegateID string, d store.Deactivation) (int, error)
	OnDeleteAgent                                      func(ctx context.Context, id string) error
	OnDeleteGCPServiceAccount                          func(ctx context.Context, id string) error
	OnDeleteGroup                                      func(ctx context.Context, id string) error
	OnDeleteHubSetting                                 func(ctx context.Context, section string) error
	OnDeleteJiraServiceAccount                         func(ctx context.Context, id string) error
	OnForceDeleteJiraServiceAccount                    func(ctx context.Context, serviceAccountID string) ([]string, error)
	OnMutateJiraProjectLink                            func(ctx context.Context, projectID string, op store.JiraProjectLinkMutation) (*store.JiraProjectLinkMutationResult, error)
	OnListJiraProjectBindings                          func(ctx context.Context, projectID string) ([]store.JiraProjectBinding, error)
	OnListJiraProjectBindingsByCloud                   func(ctx context.Context, cloudID string) ([]store.JiraProjectBinding, error)
	OnListJiraServiceAccounts                          func(ctx context.Context) ([]store.JiraServiceAccount, error)
	OnGetSecret                                        func(ctx context.Context, key, scope, scopeID string) (*store.Secret, error)
	OnGetSecretValue                                   func(ctx context.Context, key, scope, scopeID string) (string, error)
	OnUpsertSecret                                     func(ctx context.Context, s *store.Secret) (bool, error)
	OnUpsertAgentAvatar                                func(ctx context.Context, avatar *store.AgentAvatar) error
	OnDeleteSecret                                     func(ctx context.Context, key, scope, scopeID string) error
	OnDeleteUser                                       func(ctx context.Context, id string) error
	OnTransitionRuleProposalStatus                     func(ctx context.Context, id, fromStatus, toStatus string, tr store.RuleProposalTransition) (*store.RuleProposal, bool, error)
	OnTryAdvisoryLock                                  func(ctx context.Context, key store.AdvisoryLockKey) (bool, func() error, error)
	OnTryAdvisoryLockObject                            func(ctx context.Context, classID store.AdvisoryLockKey, objID int32) (bool, func() error, error)
	OnUpdateJiraServiceAccount                         func(ctx context.Context, sa *store.JiraServiceAccount, expectedUpdated time.Time) error
	OnEnsureParticipant                                func(ctx context.Context, p *store.ConversationParticipant) error
	OnFinalizeAgentDeletion                            func(ctx context.Context, id string, pred store.DeletionPredicate, mode store.DeletionFinalizeMode, set store.DeletionFields, hook store.DeletionFinalizeHook) (int, error)
	OnGetActiveAgentServiceAccountAssignments          func(ctx context.Context, agentID string) ([]store.AgentServiceAccountAssignment, error)
	OnGetAgent                                         func(ctx context.Context, id string) (*store.Agent, error)
	OnGetAgentBySlug                                   func(ctx context.Context, projectID, slug string) (*store.Agent, error)
	OnGetAgentCredentialByJTIHash                      func(ctx context.Context, jtiHash string) (*store.AgentCredential, error)
	OnGetAgentDelegatedCredentialByKeyHash             func(ctx context.Context, keyHash string) (*store.AgentDelegatedCredential, error)
	OnGetAgentDelegationGrant                          func(ctx context.Context, id string) (*store.AgentDelegationGrant, error)
	OnGetAgentsByIDs                                   func(ctx context.Context, ids []string) (map[string]*store.Agent, error)
	OnGetBrokerProjects                                func(ctx context.Context, brokerID string) ([]store.ProjectProvider, error)
	OnGetBrokerSecret                                  func(ctx context.Context, brokerID string) (*store.BrokerSecret, error)
	OnGetBrokerSettings                                func(ctx context.Context, brokerID string) (*store.BrokerSettingsRecord, error)
	OnGetChatTriggerProjectSource                      func(ctx context.Context, projectID string) (*store.ChatTriggerProjectSource, error)
	OnGetTriggerEvent                                  func(ctx context.Context, id string) (*store.TriggerEvent, error)
	OnGetConversation                                  func(ctx context.Context, id string) (*store.Conversation, error)
	OnGetConversationByExternalRef                     func(ctx context.Context, surface, externalRef string) (*store.Conversation, error)
	OnGetConversationsByExternalRefs                   func(ctx context.Context, surface string, refs []string) (map[string]*store.Conversation, error)
	OnGetDelegationEdgesForDelegate                    func(ctx context.Context, delegateType, delegateID string) ([]*store.DelegationEdge, error)
	OnGetEffectiveGroups                               func(ctx context.Context, userID string) ([]string, error)
	OnGetEffectiveGroupsForAgent                       func(ctx context.Context, agentID string) ([]string, error)
	OnGetEncryptionPolicy                              func(ctx context.Context) (*store.EncryptionPolicy, error)
	OnGetEnvVar                                        func(ctx context.Context, key, scope, scopeID string) (*store.EnvVar, error)
	OnGetGCPServiceAccount                             func(ctx context.Context, id string) (*store.GCPServiceAccount, error)
	OnGetGroup                                         func(ctx context.Context, id string) (*store.Group, error)
	OnGetGroupBySlug                                   func(ctx context.Context, slug string) (*store.Group, error)
	OnGetGroupMembers                                  func(ctx context.Context, groupID string) ([]store.GroupMember, error)
	OnGetGroupMembership                               func(ctx context.Context, groupID, memberType, memberID string) (*store.GroupMember, error)
	OnGetGroupsByIDs                                   func(ctx context.Context, ids []string) ([]store.Group, error)
	OnGetHubSetting                                    func(ctx context.Context, section string) (*store.HubSetting, error)
	OnGetMaintenanceOperation                          func(ctx context.Context, key string) (*store.MaintenanceOperation, error)
	OnGetLimitDefinitionByName                         func(ctx context.Context, name string) (*store.LimitDefinition, error)
	OnGetMessage                                       func(ctx context.Context, id string) (*store.Message, error)
	OnGetNotification                                  func(ctx context.Context, id string) (*store.Notification, error)
	OnGetNotificationSubscriptions                     func(ctx context.Context, agentID string) ([]store.NotificationSubscription, error)
	OnGetNotificationSubscriptionsByProjectScope       func(ctx context.Context, projectID string) ([]store.NotificationSubscription, error)
	OnGetParentGroups                                  func(ctx context.Context, groupID string) ([]string, error)
	OnGetProject                                       func(ctx context.Context, id string) (*store.Project, error)
	OnGetProjectBySlug                                 func(ctx context.Context, slug string) (*store.Project, error)
	OnGetProjectGitSSHKey                              func(ctx context.Context, projectID string) (*store.ProjectGitSSHKey, error)
	OnGetRoleDefinition                                func(ctx context.Context, id string) (*store.RoleDefinition, error)
	OnGetRoleDefinitionByName                          func(ctx context.Context, name, scopeType string) (*store.RoleDefinition, error)
	OnGetRoleDefinitionsByIDs                          func(ctx context.Context, ids []string) (map[string]*store.RoleDefinition, error)
	OnGetRuntimeBroker                                 func(ctx context.Context, id string) (*store.RuntimeBroker, error)
	OnGetSCIMToken                                     func(ctx context.Context, id string) (*store.SCIMToken, error)
	OnGetSkillBySlug                                   func(ctx context.Context, slug, scope, scopeID string) (*store.Skill, error)
	OnGetSystemOneInstanceByName                       func(ctx context.Context, name string) (*store.SystemOneInstance, error)
	OnGetUser                                          func(ctx context.Context, id string) (*store.User, error)
	OnGetUserAccessToken                               func(ctx context.Context, id string) (*store.UserAccessToken, error)
	OnGetUserByEmail                                   func(ctx context.Context, email string) (*store.User, error)
	OnGetUserGroups                                    func(ctx context.Context, userID string) ([]store.GroupMember, error)
	OnGetEffectiveGroupsForUsers                       func(ctx context.Context, userIDs []string) (map[string][]string, error)
	OnGetUsersByIDs                                    func(ctx context.Context, ids []string) (map[string]*store.User, error)
	OnHasActiveAgentHold                               func(ctx context.Context, agentID string) (bool, error)
	OnHasAgentDeliveryHold                             func(ctx context.Context, agentID string) (bool, error)
	OnRecordNotReady                                   func(ctx context.Context, agentID, runID, reason, detail string, now time.Time) (store.ReadinessStreak, error)
	OnResetReadinessStreak                             func(ctx context.Context, agentID string) error
	OnGetReadinessStreak                               func(ctx context.Context, agentID string) (*store.ReadinessStreak, error)
	OnListReadinessStreaks                             func(ctx context.Context, minConsecutive, limit int) ([]store.ReadinessStreak, error)
	OnHasOutstandingBrokerDispatch                     func(ctx context.Context, agentID, op string) (bool, error)
	OnIncrementSkillVersionDownloadCount               func(ctx context.Context, versionID string) error
	OnIsEmailAllowListed                               func(ctx context.Context, email string) (bool, error)
	OnIsUserInvitedOrActive                            func(ctx context.Context, email string) (bool, error)
	OnGetExternalIdentitiesByUserID                    func(ctx context.Context, userID string) ([]*store.ExternalIdentityBinding, error)
	OnGetExternalIdentityByID                          func(ctx context.Context, id string) (*store.ExternalIdentityBinding, error)
	OnLinkFederatedIdentity                            func(ctx context.Context, userID, issuer, subject, email string) (*store.ExternalIdentityBinding, error)
	OnLinkPendingFederatedUser                         func(ctx context.Context, userID, issuer, subject, email string) (*store.User, error)
	OnListAccessConstraints                            func(ctx context.Context, limit, offset int) ([]*store.AccessConstraint, error)
	OnListAgentMembers                                 func(ctx context.Context, filter store.AgentFilter, sort, dir string, max int) ([]store.AgentMember, error)
	OnListAgents                                       func(ctx context.Context, filter store.AgentFilter, opts store.ListOptions) (*store.ListResult[store.Agent], error)
	OnListAgentsWithStaleNonTerminalReincarnationState func(ctx context.Context, olderThan time.Time) ([]*store.Agent, error)
	OnTryAdvanceAgentReincarnation                     func(ctx context.Context, r *store.AgentReincarnation, expectState string, olderThan time.Time) (bool, error)
	OnListDecisionFacets                               func(ctx context.Context, projectIDs, chatKeys []string) ([]store.ProjectDecisionActor, []store.ProjectDecisionActor, []string, error)
	OnListGroups                                       func(ctx context.Context, filter store.GroupFilter, opts store.ListOptions) (*store.ListResult[store.Group], error)
	OnListHubInstances                                 func(ctx context.Context, window time.Duration) ([]store.HubInstance, time.Time, error)
	OnStoreClock                                       func(ctx context.Context) (time.Time, error)
	OnReleaseReservation                               func(ctx context.Context, limitDefinitionID, resourceID string) error
	OnReleaseReservationIfAgent                        func(ctx context.Context, limitDefinitionID, agentID string, cond store.AgentReleaseCond) (bool, error)
	OnDeleteSecretsByScope                             func(ctx context.Context, scope, scopeID string) (int, error)
	OnListMutationAudits                               func(ctx context.Context, filter store.MutationAuditFilter) ([]*store.MutationAuditRecord, int, error)
	OnListSecrets                                      func(ctx context.Context, filter store.SecretFilter) ([]store.Secret, error)
	OnWithdrawAgentCommandRequestsOnDelete             func(ctx context.Context, agentID string, now time.Time) ([]*store.CommandRequest, error)
	OnWithdrawAgentSecretRequestsOnDelete              func(ctx context.Context, agentID string, now time.Time) ([]*store.SecretRequest, error)
	OnListHubSettings                                  func(ctx context.Context) ([]store.HubSetting, error)
	OnListMessagePolicies                              func(ctx context.Context, filter store.MessagePolicyFilter, opts store.ListOptions) (*store.ListResult[store.MessagePolicy], error)
	OnListMessages                                     func(ctx context.Context, filter store.MessageFilter, opts store.ListOptions) (*store.ListResult[store.Message], error)
	OnListProgenySecrets                               func(ctx context.Context, ancestorIDs []string) ([]store.Secret, error)
	OnListProjectMembers                               func(ctx context.Context, projectID string) ([]*store.ProjectMembership, error)
	OnListProjects                                     func(ctx context.Context, filter store.ProjectFilter, opts store.ListOptions) (*store.ListResult[store.Project], error)
	OnListProjectSummaries                             func(ctx context.Context, filter store.ProjectFilter, opts store.ListOptions) (*store.ListResult[store.Project], error)
	OnListRoleBindingsForPrincipal                     func(ctx context.Context, principalType, principalID string) ([]*store.RoleBinding, error)
	OnListRoleBindingsForPrincipals                    func(ctx context.Context, principals []store.PrincipalRef, scopeTypes, scopeIDs []string) ([]*store.RoleBinding, error)
	OnListRuntimeBrokers                               func(ctx context.Context, filter store.RuntimeBrokerFilter, opts store.ListOptions) (*store.ListResult[store.RuntimeBroker], error)
	OnListTrajectorySegmentsForManifestRepair          func(ctx context.Context, afterID string, limit int) ([]*store.TrajectorySegment, error)
	OnListTriggers                                     func(ctx context.Context, filter store.TriggerFilter, opts store.ListOptions) (*store.ListResult[store.Trigger], error)
	OnListUserDeletionAgentsForAgent                   func(ctx context.Context, agentID string) ([]store.UserDeletionAgent, error)
	OnListUsers                                        func(ctx context.Context, filter store.UserFilter, opts store.ListOptions) (*store.ListResult[store.User], error)
	OnListWaitingFiresForTarget                        func(ctx context.Context, targetID string, limit int) ([]string, error)
	OnLockAgentDelegationGrant                         func(ctx context.Context, id string) (*store.AgentDelegationGrant, error)
	OnLockGroupRow                                     func(ctx context.Context, id string) error
	OnLockProjectForMembership                         func(ctx context.Context, projectID string) error
	OnLockUserRow                                      func(ctx context.Context, id string, exclusive bool) error
	OnMigrate                                          func(ctx context.Context) error
	OnPing                                             func(ctx context.Context) error
	OnRefreshRuntimeBrokerState                        func(ctx context.Context, id string, refresh func(*store.RuntimeBroker) bool) error
	OnDemoteExpiredStartClaim                          func(ctx context.Context, agentID, claimID string, holds store.StartClaimHolds) (bool, error)
	OnMarkStartUnconfirmed                             func(ctx context.Context, agentID, claimID, owner string, hold time.Duration) (bool, error)
	OnReleaseAgentStart                                func(ctx context.Context, agentID, claimID, owner string) (bool, error)
	OnReleaseSupersededStart                           func(ctx context.Context, agentID, claimID string, stopIntentAt time.Time) (bool, error)
	OnReleaseUnconfirmedStart                          func(ctx context.Context, agentID, claimID string) (bool, error)
	OnSettleEndedLaunchClaim                           func(ctx context.Context, agentID, claimID string) (bool, error)
	OnResolveSkillVersion                              func(ctx context.Context, skillID, constraint string) (*store.SkillVersion, error)
	OnRevokeAgentCredentialsByAgent                    func(ctx context.Context, agentID, revokedBy, reason string) (int, error)
	OnRevokeAgentDelegationGrant                       func(ctx context.Context, id, revokedBy, reason, auditID string, at time.Time) (bool, error)
	OnSetProjectAppResourceProvenance                  func(ctx context.Context, projectID string, items []store.AppResourceProvenance) error
	OnSetSkillInjections                               func(ctx context.Context, scope, scopeID string, injections []store.SkillInjection, actorID string) error
	OnSwapAutoSuspendRunIntent                         func(ctx context.Context, agentID string, intent store.RunIntent, clear bool) (store.RunIntent, time.Time, error)
	OnClaimStalledSuspend                              func(ctx context.Context, agentID string, cond store.StalledSuspendCondition) (store.RunIntent, time.Time, time.Time, error)
	OnSwapRunIntent                                    func(ctx context.Context, agentID string, intent store.RunIntent) (store.RunIntent, time.Time, error)
	OnRevertRunIntent                                  func(ctx context.Context, agentID string, expectedIntent store.RunIntent, expectedAt time.Time, restore store.RunIntent) (bool, error)
	OnSwapSystemRunIntent                              func(ctx context.Context, agentID string, intent store.RunIntent) (store.RunIntent, time.Time, error)
	OnUpdateAgentDeletion                              func(ctx context.Context, id string, pred store.DeletionPredicate, set store.DeletionFields) (int, error)
	OnUpdateAgentStatus                                func(ctx context.Context, id string, status store.AgentStatusUpdate) error
	OnUpdateGCPServiceAccount                          func(ctx context.Context, sa *store.GCPServiceAccount) error
	OnUpdateGroup                                      func(ctx context.Context, group *store.Group) error
	OnUpdateMaintenanceRun                             func(ctx context.Context, run *store.MaintenanceOperationRun) error
	OnUpdateRunningMaintenanceRun                      func(ctx context.Context, run *store.MaintenanceOperationRun, ownerInstanceID string) error
	OnMarkMaintenanceRunRestarting                     func(ctx context.Context, run *store.MaintenanceOperationRun, ownerInstanceID string) error
	OnFinishMaintenanceRun                             func(ctx context.Context, run *store.MaintenanceOperationRun, ownerInstanceID string) error
	OnFinishMaintenanceOperation                       func(ctx context.Context, op *store.MaintenanceOperation, ownerInstanceID string) error
	OnUpdateNotificationState                          func(ctx context.Context, id, message, resourceID string, acknowledged bool) error
	OnUpdateNotificationStateIfAcknowledged            func(ctx context.Context, id, message, resourceID string, observedAcknowledged bool) error
	OnUpdateProject                                    func(ctx context.Context, project *store.Project) error
	OnUpdateProjectGitHubAppStatus                     func(ctx context.Context, id string, status *store.GitHubAppProjectStatus) error
	OnUpdateRuntimeBroker                              func(ctx context.Context, broker *store.RuntimeBroker) error
	OnUpdateSkill                                      func(ctx context.Context, skill *store.Skill) error
	OnUpdateTrigger                                    func(ctx context.Context, trigger *store.Trigger, fields store.TriggerFieldMask, expectedRevision int64, attribution *store.InitiatorAttribution) error
	OnUpdateTriggerStatus                              func(ctx context.Context, id, status, reason string, expectedRevision int64) (int64, error)
	OnDeleteTrigger                                    func(ctx context.Context, id string, expectedRevision int64) error
	OnUpdateUser                                       func(ctx context.Context, user *store.User) error
	OnUpdateUserLastLogin                              func(ctx context.Context, id string, t time.Time) error
	OnUpsertConversationByExternalRef                  func(ctx context.Context, conv *store.Conversation) (*store.Conversation, error)
	OnUpsertHubSetting                                 func(ctx context.Context, section string, value json.RawMessage, updatedBy string, expectedRevision int64, origin string) (*store.HubSetting, error)
	OnWithTx                                           func(ctx context.Context, fn func(tx store.Store) error) error
	OnAdvanceScheduleNextRun                           func(ctx context.Context, id string, nextRunAt time.Time) error
	OnCancelScheduledEvent                             func(ctx context.Context, id string) error
	OnCancelScheduledEventWithReason                   func(ctx context.Context, id string, reason string) error
	OnCompleteFiringScheduledEvent                     func(ctx context.Context, id string, status string, firedAt time.Time, errMsg string, scheduleID string, ranAt time.Time) (bool, error)
	OnCompleteUnadmittedExecEvent                      func(ctx context.Context, id string, status string, errMsg string, scheduleID string, ranAt time.Time) (bool, error)
	OnCreateDelegationEdge                             func(ctx context.Context, edge *store.DelegationEdge) error
	OnCreateScheduledEvent                             func(ctx context.Context, event *store.ScheduledEvent) error
	OnGetActiveHubPreStartHook                         func(ctx context.Context) (*store.ProjectPreStartHook, error)
	OnGetActiveProjectPreStartHook                     func(ctx context.Context, projectID string) (*store.ProjectPreStartHook, error)
	OnGetActiveProjectWorkspaceMigration               func(ctx context.Context, projectID string) (*store.ProjectWorkspaceMigration, error)
	OnGetHarnessConfig                                 func(ctx context.Context, id string) (*store.HarnessConfig, error)
	OnGetHarnessConfigBySlug                           func(ctx context.Context, slug, scope, scopeID string) (*store.HarnessConfig, error)
	OnGetProjectForUpdate                              func(ctx context.Context, id string) (*store.Project, error)
	OnGetProjectMembership                             func(ctx context.Context, projectID, userID string) (*store.ProjectMembership, error)
	OnGetProjectProvider                               func(ctx context.Context, projectID, brokerID string) (*store.ProjectProvider, error)
	OnGetProjectProviders                              func(ctx context.Context, projectID string) ([]store.ProjectProvider, error)
	OnGetSchedule                                      func(ctx context.Context, id string) (*store.Schedule, error)
	OnGetScheduledEvent                                func(ctx context.Context, id string) (*store.ScheduledEvent, error)
	OnGetTemplate                                      func(ctx context.Context, id string) (*store.Template, error)
	OnGetTemplateBySlug                                func(ctx context.Context, slug, scope, projectID string) (*store.Template, error)
	OnListFiringScheduledEvents                        func(ctx context.Context, cutoff time.Time, limit int) ([]store.ScheduledEvent, error)
	OnListGCPServiceAccounts                           func(ctx context.Context, filter store.GCPServiceAccountFilter) ([]store.GCPServiceAccount, error)
	OnListPendingScheduledEvents                       func(ctx context.Context) ([]store.ScheduledEvent, error)
	OnListScheduledEvents                              func(ctx context.Context, filter store.ScheduledEventFilter, opts store.ListOptions) (*store.ListResult[store.ScheduledEvent], error)
	OnListSchedules                                    func(ctx context.Context, filter store.ScheduleFilter, opts store.ListOptions) (*store.ListResult[store.Schedule], error)
	OnListSkillInjections                              func(ctx context.Context, scope, scopeID string) ([]store.SkillInjection, error)
	OnMarkAgentDelivery                                func(ctx context.Context, agentID string) (*store.Agent, bool, error)
	OnMarkMessageFailed                                func(ctx context.Context, id string, reason string) error
	OnPrepareOrHoldMessage                             func(ctx context.Context, agentID, messageID string, maxHeld int, queueMode store.HoldQueueMode, maxBufferAge time.Duration) (store.PrepareOrHoldResult, error)
	OnPrepareAppDispatch                               func(ctx context.Context, agentID, projectID string) (store.PrepareAppDispatchResult, error)
	OnPurgeOldScheduledEvents                          func(ctx context.Context, cutoff time.Time) (int, error)
	OnRecordScheduleRun                                func(ctx context.Context, id string, ranAt time.Time, status string, errMsg string) error
	OnReplaceAgentIdentityKeys                         func(ctx context.Context, agentID, projectID string, keys []string) error
	OnReplaceAgentServiceAccountAssignment             func(ctx context.Context, a *store.AgentServiceAccountAssignment) error
	OnUpdateSchedule                                   func(ctx context.Context, schedule *store.Schedule, fields store.ScheduleFieldMask, prevRevision int, prevRevisionKnown bool, attribution *store.InitiatorAttribution) error
	OnUpdateScheduleAfterRun                           func(ctx context.Context, id string, ranAt time.Time, nextRunAt time.Time, status string, errMsg string) error
	OnUpdateScheduleStatus                             func(ctx context.Context, id string, status string, reason string) error
	OnUpdateScheduledEventStatus                       func(ctx context.Context, id string, status string, firedAt *time.Time, errMsg string) error
	OnLockTriggerQuota                                 func(ctx context.Context, projectID string) error
	OnCountWebhookEndpoints                            func(ctx context.Context, projectID string) (int, error)
	OnCountTriggers                                    func(ctx context.Context, filter store.TriggerFilter) (int, error)
	OnGetWebhookEndpoint                               func(ctx context.Context, id string) (*store.WebhookEndpoint, error)
	OnDeleteWebhookEndpoint                            func(ctx context.Context, projectID, id string) ([]string, []string, error)
	OnCreateTrigger                                    func(ctx context.Context, trigger *store.Trigger) error
	OnSumQuotaUsageWindow                              func(ctx context.Context, scopeKind, scopeID, projectScopeID string, startUTC, endUTC time.Time) (*store.QuotaUsageWindowSum, error)
	OnSumQuotaUsageWindowBatch                         func(ctx context.Context, keys []store.QuotaUsageWindowKey) (map[store.QuotaUsageWindowKey]*store.QuotaUsageWindowSum, error)
}

func (h *HookStore) AddGroupMember(ctx context.Context, member *store.GroupMember) error {
	if h.OnAddGroupMember != nil && h.Fault.Active() {
		return h.OnAddGroupMember(ctx, member)
	}
	return h.Store.AddGroupMember(ctx, member)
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

func (h *HookStore) Close() error {
	if h.OnClose != nil && h.Fault.Active() {
		return h.OnClose()
	}
	return h.Store.Close()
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

func (h *HookStore) CreateAgent(ctx context.Context, agent *store.Agent) error {
	if h.OnCreateAgent != nil && h.Fault.Active() {
		return h.OnCreateAgent(ctx, agent)
	}
	return h.Store.CreateAgent(ctx, agent)
}

func (h *HookStore) CreateAgentDelegatedCredential(ctx context.Context, cred *store.AgentDelegatedCredential) error {
	if h.OnCreateAgentDelegatedCredential != nil && h.Fault.Active() {
		return h.OnCreateAgentDelegatedCredential(ctx, cred)
	}
	return h.Store.CreateAgentDelegatedCredential(ctx, cred)
}

func (h *HookStore) CreateAgentDelegationGrant(ctx context.Context, grant *store.AgentDelegationGrant) error {
	if h.OnCreateAgentDelegationGrant != nil && h.Fault.Active() {
		return h.OnCreateAgentDelegationGrant(ctx, grant)
	}
	return h.Store.CreateAgentDelegationGrant(ctx, grant)
}

func (h *HookStore) CreateMessage(ctx context.Context, msg *store.Message) error {
	if h.OnCreateMessage != nil && h.Fault.Active() {
		return h.OnCreateMessage(ctx, msg)
	}
	return h.Store.CreateMessage(ctx, msg)
}

func (h *HookStore) CreateMutationAudit(ctx context.Context, r *store.MutationAuditRecord) error {
	if h.OnCreateMutationAudit != nil && h.Fault.Active() {
		return h.OnCreateMutationAudit(ctx, r)
	}
	return h.Store.CreateMutationAudit(ctx, r)
}

func (h *HookStore) CreateNotification(ctx context.Context, notif *store.Notification) error {
	if h.OnCreateNotification != nil && h.Fault.Active() {
		return h.OnCreateNotification(ctx, notif)
	}
	return h.Store.CreateNotification(ctx, notif)
}

func (h *HookStore) CreateNotificationSubscription(ctx context.Context, sub *store.NotificationSubscription) error {
	if h.OnCreateNotificationSubscription != nil && h.Fault.Active() {
		return h.OnCreateNotificationSubscription(ctx, sub)
	}
	return h.Store.CreateNotificationSubscription(ctx, sub)
}

func (h *HookStore) CreateProjectGitSSHKey(ctx context.Context, key *store.ProjectGitSSHKey) (*store.ProjectGitSSHKey, error) {
	if h.OnCreateProjectGitSSHKey != nil && h.Fault.Active() {
		return h.OnCreateProjectGitSSHKey(ctx, key)
	}
	return h.Store.CreateProjectGitSSHKey(ctx, key)
}

func (h *HookStore) CommitProjectWorkspaceMigration(ctx context.Context, in store.WorkspaceMigrationCommitInput) (*store.Project, *store.ProjectWorkspaceMigration, error) {
	if h.OnCommitProjectWorkspaceMigration != nil && h.Fault.Active() {
		return h.OnCommitProjectWorkspaceMigration(ctx, in)
	}
	return h.Store.CommitProjectWorkspaceMigration(ctx, in)
}

func (h *HookStore) CreateTemplate(ctx context.Context, tmpl *store.Template) error {
	if h.OnCreateTemplate != nil && h.Fault.Active() {
		return h.OnCreateTemplate(ctx, tmpl)
	}
	return h.Store.CreateTemplate(ctx, tmpl)
}

func (h *HookStore) CreateHarnessConfig(ctx context.Context, hc *store.HarnessConfig) error {
	if h.OnCreateHarnessConfig != nil && h.Fault.Active() {
		return h.OnCreateHarnessConfig(ctx, hc)
	}
	return h.Store.CreateHarnessConfig(ctx, hc)
}

func (h *HookStore) UpdateHarnessConfigContent(ctx context.Context, hc *store.HarnessConfig, expected store.HarnessConfigContentPrecondition) error {
	if h.OnUpdateHarnessConfigContent != nil && h.Fault.Active() {
		return h.OnUpdateHarnessConfigContent(ctx, hc, expected)
	}
	return h.Store.UpdateHarnessConfigContent(ctx, hc, expected)
}

func (h *HookStore) CreateSkill(ctx context.Context, skill *store.Skill) error {
	if h.OnCreateSkill != nil && h.Fault.Active() {
		return h.OnCreateSkill(ctx, skill)
	}
	return h.Store.CreateSkill(ctx, skill)
}

func (h *HookStore) CreateSkillVersion(ctx context.Context, sv *store.SkillVersion) error {
	if h.OnCreateSkillVersion != nil && h.Fault.Active() {
		return h.OnCreateSkillVersion(ctx, sv)
	}
	return h.Store.CreateSkillVersion(ctx, sv)
}

func (h *HookStore) SetSkillInjections(ctx context.Context, scope, scopeID string, injections []store.SkillInjection, actorID string) error {
	if h.OnSetSkillInjections != nil && h.Fault.Active() {
		return h.OnSetSkillInjections(ctx, scope, scopeID, injections, actorID)
	}
	return h.Store.SetSkillInjections(ctx, scope, scopeID, injections, actorID)
}

func (h *HookStore) CreateEnvVar(ctx context.Context, envVar *store.EnvVar) error {
	if h.OnCreateEnvVar != nil && h.Fault.Active() {
		return h.OnCreateEnvVar(ctx, envVar)
	}
	return h.Store.CreateEnvVar(ctx, envVar)
}

func (h *HookStore) CreateProjectPreStartHook(ctx context.Context, hook *store.ProjectPreStartHook) (*store.ProjectPreStartHook, error) {
	if h.OnCreateProjectPreStartHook != nil && h.Fault.Active() {
		return h.OnCreateProjectPreStartHook(ctx, hook)
	}
	return h.Store.CreateProjectPreStartHook(ctx, hook)
}

func (h *HookStore) CreateUser(ctx context.Context, user *store.User) error {
	if h.OnCreateUser != nil && h.Fault.Active() {
		return h.OnCreateUser(ctx, user)
	}
	return h.Store.CreateUser(ctx, user)
}

func (h *HookStore) CreateUserAccessToken(ctx context.Context, token *store.UserAccessToken) error {
	if h.OnCreateUserAccessToken != nil && h.Fault.Active() {
		return h.OnCreateUserAccessToken(ctx, token)
	}
	return h.Store.CreateUserAccessToken(ctx, token)
}

func (h *HookStore) DBNow(ctx context.Context) (time.Time, error) {
	if h.OnDBNow != nil && h.Fault.Active() {
		return h.OnDBNow(ctx)
	}
	return h.Store.DBNow(ctx)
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

func (h *HookStore) DeleteGroup(ctx context.Context, id string) error {
	if h.OnDeleteGroup != nil && h.Fault.Active() {
		return h.OnDeleteGroup(ctx, id)
	}
	return h.Store.DeleteGroup(ctx, id)
}

func (h *HookStore) DeleteUser(ctx context.Context, id string) error {
	if h.OnDeleteUser != nil && h.Fault.Active() {
		return h.OnDeleteUser(ctx, id)
	}
	return h.Store.DeleteUser(ctx, id)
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

func (h *HookStore) GetActiveAgentServiceAccountAssignments(ctx context.Context, agentID string) ([]store.AgentServiceAccountAssignment, error) {
	if h.OnGetActiveAgentServiceAccountAssignments != nil && h.Fault.Active() {
		return h.OnGetActiveAgentServiceAccountAssignments(ctx, agentID)
	}
	return h.Store.GetActiveAgentServiceAccountAssignments(ctx, agentID)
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

func (h *HookStore) GetAgentCredentialByJTIHash(ctx context.Context, jtiHash string) (*store.AgentCredential, error) {
	if h.OnGetAgentCredentialByJTIHash != nil && h.Fault.Active() {
		return h.OnGetAgentCredentialByJTIHash(ctx, jtiHash)
	}
	return h.Store.GetAgentCredentialByJTIHash(ctx, jtiHash)
}

func (h *HookStore) GetAgentDelegatedCredentialByKeyHash(ctx context.Context, keyHash string) (*store.AgentDelegatedCredential, error) {
	if h.OnGetAgentDelegatedCredentialByKeyHash != nil && h.Fault.Active() {
		return h.OnGetAgentDelegatedCredentialByKeyHash(ctx, keyHash)
	}
	return h.Store.GetAgentDelegatedCredentialByKeyHash(ctx, keyHash)
}

func (h *HookStore) GetAgentDelegationGrant(ctx context.Context, id string) (*store.AgentDelegationGrant, error) {
	if h.OnGetAgentDelegationGrant != nil && h.Fault.Active() {
		return h.OnGetAgentDelegationGrant(ctx, id)
	}
	return h.Store.GetAgentDelegationGrant(ctx, id)
}

func (h *HookStore) GetAgentsByIDs(ctx context.Context, ids []string) (map[string]*store.Agent, error) {
	if h.OnGetAgentsByIDs != nil && h.Fault.Active() {
		return h.OnGetAgentsByIDs(ctx, ids)
	}
	return h.Store.GetAgentsByIDs(ctx, ids)
}

func (h *HookStore) GetBrokerSecret(ctx context.Context, brokerID string) (*store.BrokerSecret, error) {
	if h.OnGetBrokerSecret != nil && h.Fault.Active() {
		return h.OnGetBrokerSecret(ctx, brokerID)
	}
	return h.Store.GetBrokerSecret(ctx, brokerID)
}

func (h *HookStore) GetConversation(ctx context.Context, id string) (*store.Conversation, error) {
	if h.OnGetConversation != nil && h.Fault.Active() {
		return h.OnGetConversation(ctx, id)
	}
	return h.Store.GetConversation(ctx, id)
}

func (h *HookStore) GetConversationByExternalRef(ctx context.Context, surface, externalRef string) (*store.Conversation, error) {
	if h.OnGetConversationByExternalRef != nil && h.Fault.Active() {
		return h.OnGetConversationByExternalRef(ctx, surface, externalRef)
	}
	return h.Store.GetConversationByExternalRef(ctx, surface, externalRef)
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

func (h *HookStore) GetEnvVar(ctx context.Context, key, scope, scopeID string) (*store.EnvVar, error) {
	if h.OnGetEnvVar != nil && h.Fault.Active() {
		return h.OnGetEnvVar(ctx, key, scope, scopeID)
	}
	return h.Store.GetEnvVar(ctx, key, scope, scopeID)
}

func (h *HookStore) CreateGCPServiceAccount(ctx context.Context, sa *store.GCPServiceAccount) error {
	if h.OnCreateGCPServiceAccount != nil && h.Fault.Active() {
		return h.OnCreateGCPServiceAccount(ctx, sa)
	}
	return h.Store.CreateGCPServiceAccount(ctx, sa)
}

func (h *HookStore) GetGCPServiceAccount(ctx context.Context, id string) (*store.GCPServiceAccount, error) {
	if h.OnGetGCPServiceAccount != nil && h.Fault.Active() {
		return h.OnGetGCPServiceAccount(ctx, id)
	}
	return h.Store.GetGCPServiceAccount(ctx, id)
}

func (h *HookStore) DeleteGCPServiceAccount(ctx context.Context, id string) error {
	if h.OnDeleteGCPServiceAccount != nil && h.Fault.Active() {
		return h.OnDeleteGCPServiceAccount(ctx, id)
	}
	return h.Store.DeleteGCPServiceAccount(ctx, id)
}

func (h *HookStore) UpdateGCPServiceAccount(ctx context.Context, sa *store.GCPServiceAccount) error {
	if h.OnUpdateGCPServiceAccount != nil && h.Fault.Active() {
		return h.OnUpdateGCPServiceAccount(ctx, sa)
	}
	return h.Store.UpdateGCPServiceAccount(ctx, sa)
}

func (h *HookStore) GetGroup(ctx context.Context, id string) (*store.Group, error) {
	if h.OnGetGroup != nil && h.Fault.Active() {
		return h.OnGetGroup(ctx, id)
	}
	return h.Store.GetGroup(ctx, id)
}

func (h *HookStore) GetGroupBySlug(ctx context.Context, slug string) (*store.Group, error) {
	if h.OnGetGroupBySlug != nil && h.Fault.Active() {
		return h.OnGetGroupBySlug(ctx, slug)
	}
	return h.Store.GetGroupBySlug(ctx, slug)
}

func (h *HookStore) GetGroupMembers(ctx context.Context, groupID string) ([]store.GroupMember, error) {
	if h.OnGetGroupMembers != nil && h.Fault.Active() {
		return h.OnGetGroupMembers(ctx, groupID)
	}
	return h.Store.GetGroupMembers(ctx, groupID)
}

func (h *HookStore) GetGroupMembership(ctx context.Context, groupID, memberType, memberID string) (*store.GroupMember, error) {
	if h.OnGetGroupMembership != nil && h.Fault.Active() {
		return h.OnGetGroupMembership(ctx, groupID, memberType, memberID)
	}
	return h.Store.GetGroupMembership(ctx, groupID, memberType, memberID)
}

func (h *HookStore) GetGroupsByIDs(ctx context.Context, ids []string) ([]store.Group, error) {
	if h.OnGetGroupsByIDs != nil && h.Fault.Active() {
		return h.OnGetGroupsByIDs(ctx, ids)
	}
	return h.Store.GetGroupsByIDs(ctx, ids)
}

func (h *HookStore) GetParentGroups(ctx context.Context, groupID string) ([]string, error) {
	if h.OnGetParentGroups != nil && h.Fault.Active() {
		return h.OnGetParentGroups(ctx, groupID)
	}
	return h.Store.GetParentGroups(ctx, groupID)
}

func (h *HookStore) GetLimitDefinitionByName(ctx context.Context, name string) (*store.LimitDefinition, error) {
	if h.OnGetLimitDefinitionByName != nil && h.Fault.Active() {
		return h.OnGetLimitDefinitionByName(ctx, name)
	}
	return h.Store.GetLimitDefinitionByName(ctx, name)
}

func (h *HookStore) GetMessage(ctx context.Context, id string) (*store.Message, error) {
	if h.OnGetMessage != nil && h.Fault.Active() {
		return h.OnGetMessage(ctx, id)
	}
	return h.Store.GetMessage(ctx, id)
}

func (h *HookStore) GetNotification(ctx context.Context, id string) (*store.Notification, error) {
	if h.OnGetNotification != nil && h.Fault.Active() {
		return h.OnGetNotification(ctx, id)
	}
	return h.Store.GetNotification(ctx, id)
}

func (h *HookStore) GetNotificationSubscriptions(ctx context.Context, agentID string) ([]store.NotificationSubscription, error) {
	if h.OnGetNotificationSubscriptions != nil && h.Fault.Active() {
		return h.OnGetNotificationSubscriptions(ctx, agentID)
	}
	return h.Store.GetNotificationSubscriptions(ctx, agentID)
}

func (h *HookStore) GetNotificationSubscriptionsByProjectScope(ctx context.Context, projectID string) ([]store.NotificationSubscription, error) {
	if h.OnGetNotificationSubscriptionsByProjectScope != nil && h.Fault.Active() {
		return h.OnGetNotificationSubscriptionsByProjectScope(ctx, projectID)
	}
	return h.Store.GetNotificationSubscriptionsByProjectScope(ctx, projectID)
}

func (h *HookStore) GetProject(ctx context.Context, id string) (*store.Project, error) {
	if h.OnGetProject != nil && h.Fault.Active() {
		return h.OnGetProject(ctx, id)
	}
	return h.Store.GetProject(ctx, id)
}

func (h *HookStore) GetProjectBySlug(ctx context.Context, slug string) (*store.Project, error) {
	if h.OnGetProjectBySlug != nil && h.Fault.Active() {
		return h.OnGetProjectBySlug(ctx, slug)
	}
	return h.Store.GetProjectBySlug(ctx, slug)
}

func (h *HookStore) GetProjectGitSSHKey(ctx context.Context, projectID string) (*store.ProjectGitSSHKey, error) {
	if h.OnGetProjectGitSSHKey != nil && h.Fault.Active() {
		return h.OnGetProjectGitSSHKey(ctx, projectID)
	}
	return h.Store.GetProjectGitSSHKey(ctx, projectID)
}

func (h *HookStore) GetRoleDefinition(ctx context.Context, id string) (*store.RoleDefinition, error) {
	if h.OnGetRoleDefinition != nil && h.Fault.Active() {
		return h.OnGetRoleDefinition(ctx, id)
	}
	return h.Store.GetRoleDefinition(ctx, id)
}

func (h *HookStore) GetRoleDefinitionByName(ctx context.Context, name, scopeType string) (*store.RoleDefinition, error) {
	if h.OnGetRoleDefinitionByName != nil && h.Fault.Active() {
		return h.OnGetRoleDefinitionByName(ctx, name, scopeType)
	}
	return h.Store.GetRoleDefinitionByName(ctx, name, scopeType)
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

func (h *HookStore) GetSCIMToken(ctx context.Context, id string) (*store.SCIMToken, error) {
	if h.OnGetSCIMToken != nil && h.Fault.Active() {
		return h.OnGetSCIMToken(ctx, id)
	}
	return h.Store.GetSCIMToken(ctx, id)
}

func (h *HookStore) GetSkillBySlug(ctx context.Context, slug, scope, scopeID string) (*store.Skill, error) {
	if h.OnGetSkillBySlug != nil && h.Fault.Active() {
		return h.OnGetSkillBySlug(ctx, slug, scope, scopeID)
	}
	return h.Store.GetSkillBySlug(ctx, slug, scope, scopeID)
}

func (h *HookStore) GetSystemOneInstanceByName(ctx context.Context, name string) (*store.SystemOneInstance, error) {
	if h.OnGetSystemOneInstanceByName != nil && h.Fault.Active() {
		return h.OnGetSystemOneInstanceByName(ctx, name)
	}
	return h.Store.GetSystemOneInstanceByName(ctx, name)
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

func (h *HookStore) GetUserByEmail(ctx context.Context, email string) (*store.User, error) {
	if h.OnGetUserByEmail != nil && h.Fault.Active() {
		return h.OnGetUserByEmail(ctx, email)
	}
	return h.Store.GetUserByEmail(ctx, email)
}

func (h *HookStore) GetUserGroups(ctx context.Context, userID string) ([]store.GroupMember, error) {
	if h.OnGetUserGroups != nil && h.Fault.Active() {
		return h.OnGetUserGroups(ctx, userID)
	}
	return h.Store.GetUserGroups(ctx, userID)
}

func (h *HookStore) GetEffectiveGroupsForUsers(ctx context.Context, userIDs []string) (map[string][]string, error) {
	if h.OnGetEffectiveGroupsForUsers != nil && h.Fault.Active() {
		return h.OnGetEffectiveGroupsForUsers(ctx, userIDs)
	}
	return h.Store.GetEffectiveGroupsForUsers(ctx, userIDs)
}

func (h *HookStore) GetUsersByIDs(ctx context.Context, ids []string) (map[string]*store.User, error) {
	if h.OnGetUsersByIDs != nil && h.Fault.Active() {
		return h.OnGetUsersByIDs(ctx, ids)
	}
	return h.Store.GetUsersByIDs(ctx, ids)
}

func (h *HookStore) HasActiveAgentHold(ctx context.Context, agentID string) (bool, error) {
	if h.OnHasActiveAgentHold != nil && h.Fault.Active() {
		return h.OnHasActiveAgentHold(ctx, agentID)
	}
	return h.Store.HasActiveAgentHold(ctx, agentID)
}

func (h *HookStore) HasAgentDeliveryHold(ctx context.Context, agentID string) (bool, error) {
	if h.OnHasAgentDeliveryHold != nil && h.Fault.Active() {
		return h.OnHasAgentDeliveryHold(ctx, agentID)
	}
	return h.Store.HasAgentDeliveryHold(ctx, agentID)
}

func (h *HookStore) RecordNotReady(ctx context.Context, agentID, runID, reason, detail string, now time.Time) (store.ReadinessStreak, error) {
	if h.OnRecordNotReady != nil && h.Fault.Active() {
		return h.OnRecordNotReady(ctx, agentID, runID, reason, detail, now)
	}
	return h.Store.RecordNotReady(ctx, agentID, runID, reason, detail, now)
}

func (h *HookStore) ResetReadinessStreak(ctx context.Context, agentID string) error {
	if h.OnResetReadinessStreak != nil && h.Fault.Active() {
		return h.OnResetReadinessStreak(ctx, agentID)
	}
	return h.Store.ResetReadinessStreak(ctx, agentID)
}

func (h *HookStore) GetReadinessStreak(ctx context.Context, agentID string) (*store.ReadinessStreak, error) {
	if h.OnGetReadinessStreak != nil && h.Fault.Active() {
		return h.OnGetReadinessStreak(ctx, agentID)
	}
	return h.Store.GetReadinessStreak(ctx, agentID)
}

func (h *HookStore) ListReadinessStreaks(ctx context.Context, minConsecutive, limit int) ([]store.ReadinessStreak, error) {
	if h.OnListReadinessStreaks != nil && h.Fault.Active() {
		return h.OnListReadinessStreaks(ctx, minConsecutive, limit)
	}
	return h.Store.ListReadinessStreaks(ctx, minConsecutive, limit)
}

func (h *HookStore) HasOutstandingBrokerDispatch(ctx context.Context, agentID, op string) (bool, error) {
	if h.OnHasOutstandingBrokerDispatch != nil && h.Fault.Active() {
		return h.OnHasOutstandingBrokerDispatch(ctx, agentID, op)
	}
	return h.Store.HasOutstandingBrokerDispatch(ctx, agentID, op)
}

func (h *HookStore) IncrementSkillVersionDownloadCount(ctx context.Context, versionID string) error {
	if h.OnIncrementSkillVersionDownloadCount != nil && h.Fault.Active() {
		return h.OnIncrementSkillVersionDownloadCount(ctx, versionID)
	}
	return h.Store.IncrementSkillVersionDownloadCount(ctx, versionID)
}

func (h *HookStore) IsEmailAllowListed(ctx context.Context, email string) (bool, error) {
	if h.OnIsEmailAllowListed != nil && h.Fault.Active() {
		return h.OnIsEmailAllowListed(ctx, email)
	}
	return h.Store.IsEmailAllowListed(ctx, email)
}

func (h *HookStore) IsUserInvitedOrActive(ctx context.Context, email string) (bool, error) {
	if h.OnIsUserInvitedOrActive != nil && h.Fault.Active() {
		return h.OnIsUserInvitedOrActive(ctx, email)
	}
	return h.Store.IsUserInvitedOrActive(ctx, email)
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

func (h *HookStore) ListDecisionFacets(ctx context.Context, projectIDs, chatKeys []string) ([]store.ProjectDecisionActor, []store.ProjectDecisionActor, []string, error) {
	if h.OnListDecisionFacets != nil && h.Fault.Active() {
		return h.OnListDecisionFacets(ctx, projectIDs, chatKeys)
	}
	return h.Store.ListDecisionFacets(ctx, projectIDs, chatKeys)
}

func (h *HookStore) ListGroups(ctx context.Context, filter store.GroupFilter, opts store.ListOptions) (*store.ListResult[store.Group], error) {
	if h.OnListGroups != nil && h.Fault.Active() {
		return h.OnListGroups(ctx, filter, opts)
	}
	return h.Store.ListGroups(ctx, filter, opts)
}

func (h *HookStore) ListHubInstances(ctx context.Context, window time.Duration) ([]store.HubInstance, time.Time, error) {
	if h.OnListHubInstances != nil && h.Fault.Active() {
		return h.OnListHubInstances(ctx, window)
	}
	return h.Store.ListHubInstances(ctx, window)
}

func (h *HookStore) StoreClock(ctx context.Context) (time.Time, error) {
	if h.OnStoreClock != nil && h.Fault.Active() {
		return h.OnStoreClock(ctx)
	}
	return h.Store.StoreClock(ctx)
}

func (h *HookStore) ReleaseReservation(ctx context.Context, limitDefinitionID, resourceID string) error {
	if h.OnReleaseReservation != nil && h.Fault.Active() {
		return h.OnReleaseReservation(ctx, limitDefinitionID, resourceID)
	}
	return h.Store.ReleaseReservation(ctx, limitDefinitionID, resourceID)
}

func (h *HookStore) ReleaseReservationIfAgent(ctx context.Context, limitDefinitionID, agentID string, cond store.AgentReleaseCond) (bool, error) {
	if h.OnReleaseReservationIfAgent != nil && h.Fault.Active() {
		return h.OnReleaseReservationIfAgent(ctx, limitDefinitionID, agentID, cond)
	}
	return h.Store.ReleaseReservationIfAgent(ctx, limitDefinitionID, agentID, cond)
}

func (h *HookStore) DeleteSecretsByScope(ctx context.Context, scope, scopeID string) (int, error) {
	if h.OnDeleteSecretsByScope != nil && h.Fault.Active() {
		return h.OnDeleteSecretsByScope(ctx, scope, scopeID)
	}
	return h.Store.DeleteSecretsByScope(ctx, scope, scopeID)
}

func (h *HookStore) ListMutationAudits(ctx context.Context, filter store.MutationAuditFilter) ([]*store.MutationAuditRecord, int, error) {
	if h.OnListMutationAudits != nil && h.Fault.Active() {
		return h.OnListMutationAudits(ctx, filter)
	}
	return h.Store.ListMutationAudits(ctx, filter)
}

func (h *HookStore) ListSecrets(ctx context.Context, filter store.SecretFilter) ([]store.Secret, error) {
	if h.OnListSecrets != nil && h.Fault.Active() {
		return h.OnListSecrets(ctx, filter)
	}
	return h.Store.ListSecrets(ctx, filter)
}

func (h *HookStore) WithdrawAgentCommandRequestsOnDelete(ctx context.Context, agentID string, now time.Time) ([]*store.CommandRequest, error) {
	if h.OnWithdrawAgentCommandRequestsOnDelete != nil && h.Fault.Active() {
		return h.OnWithdrawAgentCommandRequestsOnDelete(ctx, agentID, now)
	}
	return h.Store.WithdrawAgentCommandRequestsOnDelete(ctx, agentID, now)
}

func (h *HookStore) WithdrawAgentSecretRequestsOnDelete(ctx context.Context, agentID string, now time.Time) ([]*store.SecretRequest, error) {
	if h.OnWithdrawAgentSecretRequestsOnDelete != nil && h.Fault.Active() {
		return h.OnWithdrawAgentSecretRequestsOnDelete(ctx, agentID, now)
	}
	return h.Store.WithdrawAgentSecretRequestsOnDelete(ctx, agentID, now)
}

func (h *HookStore) ListMessagePolicies(ctx context.Context, filter store.MessagePolicyFilter, opts store.ListOptions) (*store.ListResult[store.MessagePolicy], error) {
	if h.OnListMessagePolicies != nil && h.Fault.Active() {
		return h.OnListMessagePolicies(ctx, filter, opts)
	}
	return h.Store.ListMessagePolicies(ctx, filter, opts)
}

func (h *HookStore) ListMessages(ctx context.Context, filter store.MessageFilter, opts store.ListOptions) (*store.ListResult[store.Message], error) {
	if h.OnListMessages != nil && h.Fault.Active() {
		return h.OnListMessages(ctx, filter, opts)
	}
	return h.Store.ListMessages(ctx, filter, opts)
}

func (h *HookStore) ListProgenySecrets(ctx context.Context, ancestorIDs []string) ([]store.Secret, error) {
	if h.OnListProgenySecrets != nil && h.Fault.Active() {
		return h.OnListProgenySecrets(ctx, ancestorIDs)
	}
	return h.Store.ListProgenySecrets(ctx, ancestorIDs)
}

func (h *HookStore) ListProjectMembers(ctx context.Context, projectID string) ([]*store.ProjectMembership, error) {
	if h.OnListProjectMembers != nil && h.Fault.Active() {
		return h.OnListProjectMembers(ctx, projectID)
	}
	return h.Store.ListProjectMembers(ctx, projectID)
}

func (h *HookStore) ListProjects(ctx context.Context, filter store.ProjectFilter, opts store.ListOptions) (*store.ListResult[store.Project], error) {
	if h.OnListProjects != nil && h.Fault.Active() {
		return h.OnListProjects(ctx, filter, opts)
	}
	return h.Store.ListProjects(ctx, filter, opts)
}

func (h *HookStore) ListProjectSummaries(ctx context.Context, filter store.ProjectFilter, opts store.ListOptions) (*store.ListResult[store.Project], error) {
	if h.OnListProjectSummaries != nil && h.Fault.Active() {
		return h.OnListProjectSummaries(ctx, filter, opts)
	}
	return h.Store.ListProjectSummaries(ctx, filter, opts)
}

func (h *HookStore) ListRoleBindingsForPrincipal(ctx context.Context, principalType, principalID string) ([]*store.RoleBinding, error) {
	if h.OnListRoleBindingsForPrincipal != nil && h.Fault.Active() {
		return h.OnListRoleBindingsForPrincipal(ctx, principalType, principalID)
	}
	return h.Store.ListRoleBindingsForPrincipal(ctx, principalType, principalID)
}

func (h *HookStore) ListRoleBindingsForPrincipals(ctx context.Context, principals []store.PrincipalRef, scopeTypes, scopeIDs []string) ([]*store.RoleBinding, error) {
	if h.OnListRoleBindingsForPrincipals != nil && h.Fault.Active() {
		return h.OnListRoleBindingsForPrincipals(ctx, principals, scopeTypes, scopeIDs)
	}
	return h.Store.ListRoleBindingsForPrincipals(ctx, principals, scopeTypes, scopeIDs)
}

func (h *HookStore) ListRuntimeBrokers(ctx context.Context, filter store.RuntimeBrokerFilter, opts store.ListOptions) (*store.ListResult[store.RuntimeBroker], error) {
	if h.OnListRuntimeBrokers != nil && h.Fault.Active() {
		return h.OnListRuntimeBrokers(ctx, filter, opts)
	}
	return h.Store.ListRuntimeBrokers(ctx, filter, opts)
}

func (h *HookStore) ListTriggers(ctx context.Context, filter store.TriggerFilter, opts store.ListOptions) (*store.ListResult[store.Trigger], error) {
	if h.OnListTriggers != nil && h.Fault.Active() {
		return h.OnListTriggers(ctx, filter, opts)
	}
	return h.Store.ListTriggers(ctx, filter, opts)
}

func (h *HookStore) ListUserDeletionAgentsForAgent(ctx context.Context, agentID string) ([]store.UserDeletionAgent, error) {
	if h.OnListUserDeletionAgentsForAgent != nil && h.Fault.Active() {
		return h.OnListUserDeletionAgentsForAgent(ctx, agentID)
	}
	return h.Store.ListUserDeletionAgentsForAgent(ctx, agentID)
}

func (h *HookStore) ListUsers(ctx context.Context, filter store.UserFilter, opts store.ListOptions) (*store.ListResult[store.User], error) {
	if h.OnListUsers != nil && h.Fault.Active() {
		return h.OnListUsers(ctx, filter, opts)
	}
	return h.Store.ListUsers(ctx, filter, opts)
}

func (h *HookStore) ListWaitingFiresForTarget(ctx context.Context, targetID string, limit int) ([]string, error) {
	if h.OnListWaitingFiresForTarget != nil && h.Fault.Active() {
		return h.OnListWaitingFiresForTarget(ctx, targetID, limit)
	}
	return h.Store.ListWaitingFiresForTarget(ctx, targetID, limit)
}

func (h *HookStore) LockAgentDelegationGrant(ctx context.Context, id string) (*store.AgentDelegationGrant, error) {
	if h.OnLockAgentDelegationGrant != nil && h.Fault.Active() {
		return h.OnLockAgentDelegationGrant(ctx, id)
	}
	return h.Store.LockAgentDelegationGrant(ctx, id)
}

func (h *HookStore) LockGroupRow(ctx context.Context, id string) error {
	if h.OnLockGroupRow != nil && h.Fault.Active() {
		return h.OnLockGroupRow(ctx, id)
	}
	return h.Store.LockGroupRow(ctx, id)
}

func (h *HookStore) LockProjectForMembership(ctx context.Context, projectID string) error {
	if h.OnLockProjectForMembership != nil && h.Fault.Active() {
		return h.OnLockProjectForMembership(ctx, projectID)
	}
	return h.Store.LockProjectForMembership(ctx, projectID)
}

func (h *HookStore) LockUserRow(ctx context.Context, id string, exclusive bool) error {
	if h.OnLockUserRow != nil && h.Fault.Active() {
		return h.OnLockUserRow(ctx, id, exclusive)
	}
	return h.Store.LockUserRow(ctx, id, exclusive)
}

func (h *HookStore) Migrate(ctx context.Context) error {
	if h.OnMigrate != nil && h.Fault.Active() {
		return h.OnMigrate(ctx)
	}
	return h.Store.Migrate(ctx)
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

func (h *HookStore) ResolveSkillVersion(ctx context.Context, skillID, constraint string) (*store.SkillVersion, error) {
	if h.OnResolveSkillVersion != nil && h.Fault.Active() {
		return h.OnResolveSkillVersion(ctx, skillID, constraint)
	}
	return h.Store.ResolveSkillVersion(ctx, skillID, constraint)
}

func (h *HookStore) RevokeAgentCredentialsByAgent(ctx context.Context, agentID, revokedBy, reason string) (int, error) {
	if h.OnRevokeAgentCredentialsByAgent != nil && h.Fault.Active() {
		return h.OnRevokeAgentCredentialsByAgent(ctx, agentID, revokedBy, reason)
	}
	return h.Store.RevokeAgentCredentialsByAgent(ctx, agentID, revokedBy, reason)
}

func (h *HookStore) RevokeAgentDelegationGrant(ctx context.Context, id, revokedBy, reason, auditID string, at time.Time) (bool, error) {
	if h.OnRevokeAgentDelegationGrant != nil && h.Fault.Active() {
		return h.OnRevokeAgentDelegationGrant(ctx, id, revokedBy, reason, auditID, at)
	}
	return h.Store.RevokeAgentDelegationGrant(ctx, id, revokedBy, reason, auditID, at)
}

func (h *HookStore) SwapAutoSuspendRunIntent(ctx context.Context, agentID string, intent store.RunIntent, clear bool) (store.RunIntent, time.Time, error) {
	if h.OnSwapAutoSuspendRunIntent != nil && h.Fault.Active() {
		return h.OnSwapAutoSuspendRunIntent(ctx, agentID, intent, clear)
	}
	return h.Store.SwapAutoSuspendRunIntent(ctx, agentID, intent, clear)
}

func (h *HookStore) ClaimStalledSuspend(ctx context.Context, agentID string, cond store.StalledSuspendCondition) (store.RunIntent, time.Time, time.Time, error) {
	if h.OnClaimStalledSuspend != nil && h.Fault.Active() {
		return h.OnClaimStalledSuspend(ctx, agentID, cond)
	}
	return h.Store.ClaimStalledSuspend(ctx, agentID, cond)
}

func (h *HookStore) SwapRunIntent(ctx context.Context, agentID string, intent store.RunIntent) (store.RunIntent, time.Time, error) {
	if h.OnSwapRunIntent != nil && h.Fault.Active() {
		return h.OnSwapRunIntent(ctx, agentID, intent)
	}
	return h.Store.SwapRunIntent(ctx, agentID, intent)
}

func (h *HookStore) RevertRunIntent(ctx context.Context, agentID string, expectedIntent store.RunIntent, expectedAt time.Time, restore store.RunIntent) (bool, error) {
	if h.OnRevertRunIntent != nil && h.Fault.Active() {
		return h.OnRevertRunIntent(ctx, agentID, expectedIntent, expectedAt, restore)
	}
	return h.Store.RevertRunIntent(ctx, agentID, expectedIntent, expectedAt, restore)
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

func (h *HookStore) UpdateAgentStatus(ctx context.Context, id string, status store.AgentStatusUpdate) error {
	if h.OnUpdateAgentStatus != nil && h.Fault.Active() {
		return h.OnUpdateAgentStatus(ctx, id, status)
	}
	return h.Store.UpdateAgentStatus(ctx, id, status)
}

func (h *HookStore) UpdateNotificationState(ctx context.Context, id, message, resourceID string, acknowledged bool) error {
	if h.OnUpdateNotificationState != nil && h.Fault.Active() {
		return h.OnUpdateNotificationState(ctx, id, message, resourceID, acknowledged)
	}
	return h.Store.UpdateNotificationState(ctx, id, message, resourceID, acknowledged)
}

func (h *HookStore) UpdateNotificationStateIfAcknowledged(ctx context.Context, id, message, resourceID string, observedAcknowledged bool) error {
	if h.OnUpdateNotificationStateIfAcknowledged != nil && h.Fault.Active() {
		return h.OnUpdateNotificationStateIfAcknowledged(ctx, id, message, resourceID, observedAcknowledged)
	}
	return h.Store.UpdateNotificationStateIfAcknowledged(ctx, id, message, resourceID, observedAcknowledged)
}

func (h *HookStore) UpdateGroup(ctx context.Context, group *store.Group) error {
	if h.OnUpdateGroup != nil && h.Fault.Active() {
		return h.OnUpdateGroup(ctx, group)
	}
	return h.Store.UpdateGroup(ctx, group)
}

func (h *HookStore) UpdateProject(ctx context.Context, project *store.Project) error {
	if h.OnUpdateProject != nil && h.Fault.Active() {
		return h.OnUpdateProject(ctx, project)
	}
	return h.Store.UpdateProject(ctx, project)
}

func (h *HookStore) UpdateProjectGitHubAppStatus(ctx context.Context, id string, status *store.GitHubAppProjectStatus) error {
	if h.OnUpdateProjectGitHubAppStatus != nil && h.Fault.Active() {
		return h.OnUpdateProjectGitHubAppStatus(ctx, id, status)
	}
	return h.Store.UpdateProjectGitHubAppStatus(ctx, id, status)
}

func (h *HookStore) UpdateRuntimeBroker(ctx context.Context, broker *store.RuntimeBroker) error {
	if h.OnUpdateRuntimeBroker != nil && h.Fault.Active() {
		return h.OnUpdateRuntimeBroker(ctx, broker)
	}
	return h.Store.UpdateRuntimeBroker(ctx, broker)
}

func (h *HookStore) UpdateTrigger(ctx context.Context, trigger *store.Trigger, fields store.TriggerFieldMask, expectedRevision int64, attribution *store.InitiatorAttribution) error {
	if h.OnUpdateTrigger != nil && h.Fault.Active() {
		return h.OnUpdateTrigger(ctx, trigger, fields, expectedRevision, attribution)
	}
	return h.Store.UpdateTrigger(ctx, trigger, fields, expectedRevision, attribution)
}

func (h *HookStore) UpdateTriggerStatus(ctx context.Context, id, status, reason string, expectedRevision int64) (int64, error) {
	if h.OnUpdateTriggerStatus != nil && h.Fault.Active() {
		return h.OnUpdateTriggerStatus(ctx, id, status, reason, expectedRevision)
	}
	return h.Store.UpdateTriggerStatus(ctx, id, status, reason, expectedRevision)
}

func (h *HookStore) DeleteTrigger(ctx context.Context, id string, expectedRevision int64) error {
	if h.OnDeleteTrigger != nil && h.Fault.Active() {
		return h.OnDeleteTrigger(ctx, id, expectedRevision)
	}
	return h.Store.DeleteTrigger(ctx, id, expectedRevision)
}

func (h *HookStore) UpdateUser(ctx context.Context, user *store.User) error {
	if h.OnUpdateUser != nil && h.Fault.Active() {
		return h.OnUpdateUser(ctx, user)
	}
	return h.Store.UpdateUser(ctx, user)
}

func (h *HookStore) UpdateUserLastLogin(ctx context.Context, id string, t time.Time) error {
	if h.OnUpdateUserLastLogin != nil && h.Fault.Active() {
		return h.OnUpdateUserLastLogin(ctx, id, t)
	}
	return h.Store.UpdateUserLastLogin(ctx, id, t)
}

func (h *HookStore) UpsertConversationByExternalRef(ctx context.Context, conv *store.Conversation) (*store.Conversation, error) {
	if h.OnUpsertConversationByExternalRef != nil && h.Fault.Active() {
		return h.OnUpsertConversationByExternalRef(ctx, conv)
	}
	return h.Store.UpsertConversationByExternalRef(ctx, conv)
}

func (h *HookStore) UpdateSkill(ctx context.Context, skill *store.Skill) error {
	if h.OnUpdateSkill != nil && h.Fault.Active() {
		return h.OnUpdateSkill(ctx, skill)
	}
	return h.Store.UpdateSkill(ctx, skill)
}

func (h *HookStore) WithTx(ctx context.Context, fn func(tx store.Store) error) error {
	if h.OnWithTx != nil && h.Fault.Active() {
		return h.OnWithTx(ctx, fn)
	}
	return h.Store.WithTx(ctx, fn)
}

func (h *HookStore) CreateFederatedUser(ctx context.Context, user *store.User) error {
	if h.OnCreateFederatedUser != nil && h.Fault.Active() {
		return h.OnCreateFederatedUser(ctx, user)
	}
	return h.Store.CreateFederatedUser(ctx, user)
}

func (h *HookStore) CreateVisitorRoleBinding(ctx context.Context, rb *store.RoleBinding) (*store.RoleBinding, error) {
	if h.OnCreateVisitorRoleBinding != nil && h.Fault.Active() {
		return h.OnCreateVisitorRoleBinding(ctx, rb)
	}
	return h.Store.CreateVisitorRoleBinding(ctx, rb)
}

func (h *HookStore) GetExternalIdentitiesByUserID(ctx context.Context, userID string) ([]*store.ExternalIdentityBinding, error) {
	if h.OnGetExternalIdentitiesByUserID != nil && h.Fault.Active() {
		return h.OnGetExternalIdentitiesByUserID(ctx, userID)
	}
	return h.Store.GetExternalIdentitiesByUserID(ctx, userID)
}

func (h *HookStore) GetExternalIdentityByID(ctx context.Context, id string) (*store.ExternalIdentityBinding, error) {
	if h.OnGetExternalIdentityByID != nil && h.Fault.Active() {
		return h.OnGetExternalIdentityByID(ctx, id)
	}
	return h.Store.GetExternalIdentityByID(ctx, id)
}

func (h *HookStore) LinkFederatedIdentity(ctx context.Context, userID, issuer, subject, email string) (*store.ExternalIdentityBinding, error) {
	if h.OnLinkFederatedIdentity != nil && h.Fault.Active() {
		return h.OnLinkFederatedIdentity(ctx, userID, issuer, subject, email)
	}
	return h.Store.LinkFederatedIdentity(ctx, userID, issuer, subject, email)
}

func (h *HookStore) LinkPendingFederatedUser(ctx context.Context, userID, issuer, subject, email string) (*store.User, error) {
	if h.OnLinkPendingFederatedUser != nil && h.Fault.Active() {
		return h.OnLinkPendingFederatedUser(ctx, userID, issuer, subject, email)
	}
	return h.Store.LinkPendingFederatedUser(ctx, userID, issuer, subject, email)
}

func (h *HookStore) GetBrokerProjects(ctx context.Context, brokerID string) ([]store.ProjectProvider, error) {
	if h.OnGetBrokerProjects != nil && h.Fault.Active() {
		return h.OnGetBrokerProjects(ctx, brokerID)
	}
	return h.Store.GetBrokerProjects(ctx, brokerID)
}

func (h *HookStore) GetHubSetting(ctx context.Context, section string) (*store.HubSetting, error) {
	if h.OnGetHubSetting != nil && h.Fault.Active() {
		return h.OnGetHubSetting(ctx, section)
	}
	return h.Store.GetHubSetting(ctx, section)
}

func (h *HookStore) ListHubSettings(ctx context.Context) ([]store.HubSetting, error) {
	if h.OnListHubSettings != nil && h.Fault.Active() {
		return h.OnListHubSettings(ctx)
	}
	return h.Store.ListHubSettings(ctx)
}

func (h *HookStore) GetMaintenanceOperation(ctx context.Context, key string) (*store.MaintenanceOperation, error) {
	if h.OnGetMaintenanceOperation != nil && h.Fault.Active() {
		return h.OnGetMaintenanceOperation(ctx, key)
	}
	return h.Store.GetMaintenanceOperation(ctx, key)
}

func (h *HookStore) UpdateMaintenanceRun(ctx context.Context, run *store.MaintenanceOperationRun) error {
	if h.OnUpdateMaintenanceRun != nil && h.Fault.Active() {
		return h.OnUpdateMaintenanceRun(ctx, run)
	}
	return h.Store.UpdateMaintenanceRun(ctx, run)
}

func (h *HookStore) UpdateRunningMaintenanceRun(ctx context.Context, run *store.MaintenanceOperationRun, ownerInstanceID string) error {
	if h.OnUpdateRunningMaintenanceRun != nil && h.Fault.Active() {
		return h.OnUpdateRunningMaintenanceRun(ctx, run, ownerInstanceID)
	}
	return h.Store.UpdateRunningMaintenanceRun(ctx, run, ownerInstanceID)
}

func (h *HookStore) MarkMaintenanceRunRestarting(ctx context.Context, run *store.MaintenanceOperationRun, ownerInstanceID string) error {
	if h.OnMarkMaintenanceRunRestarting != nil && h.Fault.Active() {
		return h.OnMarkMaintenanceRunRestarting(ctx, run, ownerInstanceID)
	}
	return h.Store.MarkMaintenanceRunRestarting(ctx, run, ownerInstanceID)
}

func (h *HookStore) FinishMaintenanceRun(ctx context.Context, run *store.MaintenanceOperationRun, ownerInstanceID string) error {
	if h.OnFinishMaintenanceRun != nil && h.Fault.Active() {
		return h.OnFinishMaintenanceRun(ctx, run, ownerInstanceID)
	}
	return h.Store.FinishMaintenanceRun(ctx, run, ownerInstanceID)
}

func (h *HookStore) FinishMaintenanceOperation(ctx context.Context, op *store.MaintenanceOperation, ownerInstanceID string) error {
	if h.OnFinishMaintenanceOperation != nil && h.Fault.Active() {
		return h.OnFinishMaintenanceOperation(ctx, op, ownerInstanceID)
	}
	return h.Store.FinishMaintenanceOperation(ctx, op, ownerInstanceID)
}

func (h *HookStore) UpsertHubSetting(ctx context.Context, section string, value json.RawMessage, updatedBy string, expectedRevision int64, origin string) (*store.HubSetting, error) {
	if h.OnUpsertHubSetting != nil && h.Fault.Active() {
		return h.OnUpsertHubSetting(ctx, section, value, updatedBy, expectedRevision, origin)
	}
	return h.Store.UpsertHubSetting(ctx, section, value, updatedBy, expectedRevision, origin)
}

func (h *HookStore) DeleteHubSetting(ctx context.Context, section string) error {
	if h.OnDeleteHubSetting != nil && h.Fault.Active() {
		return h.OnDeleteHubSetting(ctx, section)
	}
	return h.Store.DeleteHubSetting(ctx, section)
}

func (h *HookStore) CreateJiraServiceAccount(ctx context.Context, sa *store.JiraServiceAccount) error {
	if h.OnCreateJiraServiceAccount != nil && h.Fault.Active() {
		return h.OnCreateJiraServiceAccount(ctx, sa)
	}
	return h.Store.CreateJiraServiceAccount(ctx, sa)
}

func (h *HookStore) UpdateJiraServiceAccount(ctx context.Context, sa *store.JiraServiceAccount, expectedUpdated time.Time) error {
	if h.OnUpdateJiraServiceAccount != nil && h.Fault.Active() {
		return h.OnUpdateJiraServiceAccount(ctx, sa, expectedUpdated)
	}
	return h.Store.UpdateJiraServiceAccount(ctx, sa, expectedUpdated)
}

func (h *HookStore) DeleteJiraServiceAccount(ctx context.Context, id string) error {
	if h.OnDeleteJiraServiceAccount != nil && h.Fault.Active() {
		return h.OnDeleteJiraServiceAccount(ctx, id)
	}
	return h.Store.DeleteJiraServiceAccount(ctx, id)
}

func (h *HookStore) CreateDecisionPrompt(ctx context.Context, in *store.DecisionPromptInput) (*store.DecisionPromptResult, error) {
	if h.OnCreateDecisionPrompt != nil && h.Fault.Active() {
		return h.OnCreateDecisionPrompt(ctx, in)
	}
	return h.Store.CreateDecisionPrompt(ctx, in)
}

func (h *HookStore) TransitionRuleProposalStatus(ctx context.Context, id, fromStatus, toStatus string, tr store.RuleProposalTransition) (*store.RuleProposal, bool, error) {
	if h.OnTransitionRuleProposalStatus != nil && h.Fault.Active() {
		return h.OnTransitionRuleProposalStatus(ctx, id, fromStatus, toStatus, tr)
	}
	return h.Store.TransitionRuleProposalStatus(ctx, id, fromStatus, toStatus, tr)
}

func (h *HookStore) ListAgentsWithStaleNonTerminalReincarnationState(ctx context.Context, olderThan time.Time) ([]*store.Agent, error) {
	if h.OnListAgentsWithStaleNonTerminalReincarnationState != nil && h.Fault.Active() {
		return h.OnListAgentsWithStaleNonTerminalReincarnationState(ctx, olderThan)
	}
	return h.Store.ListAgentsWithStaleNonTerminalReincarnationState(ctx, olderThan)
}

func (h *HookStore) TryAdvanceAgentReincarnation(ctx context.Context, r *store.AgentReincarnation, expectState string, olderThan time.Time) (bool, error) {
	if h.OnTryAdvanceAgentReincarnation != nil && h.Fault.Active() {
		return h.OnTryAdvanceAgentReincarnation(ctx, r, expectState, olderThan)
	}
	return h.Store.TryAdvanceAgentReincarnation(ctx, r, expectState, olderThan)
}

func (h *HookStore) ListTrajectorySegmentsForManifestRepair(ctx context.Context, afterID string, limit int) ([]*store.TrajectorySegment, error) {
	if h.OnListTrajectorySegmentsForManifestRepair != nil && h.Fault.Active() {
		return h.OnListTrajectorySegmentsForManifestRepair(ctx, afterID, limit)
	}
	return h.Store.ListTrajectorySegmentsForManifestRepair(ctx, afterID, limit)
}

func (h *HookStore) DemoteExpiredStartClaim(ctx context.Context, agentID, claimID string, holds store.StartClaimHolds) (bool, error) {
	if h.OnDemoteExpiredStartClaim != nil && h.Fault.Active() {
		return h.OnDemoteExpiredStartClaim(ctx, agentID, claimID, holds)
	}
	return h.Store.DemoteExpiredStartClaim(ctx, agentID, claimID, holds)
}

func (h *HookStore) MarkStartUnconfirmed(ctx context.Context, agentID, claimID, owner string, hold time.Duration) (bool, error) {
	if h.OnMarkStartUnconfirmed != nil && h.Fault.Active() {
		return h.OnMarkStartUnconfirmed(ctx, agentID, claimID, owner, hold)
	}
	return h.Store.MarkStartUnconfirmed(ctx, agentID, claimID, owner, hold)
}

func (h *HookStore) ReleaseAgentStart(ctx context.Context, agentID, claimID, owner string) (bool, error) {
	if h.OnReleaseAgentStart != nil && h.Fault.Active() {
		return h.OnReleaseAgentStart(ctx, agentID, claimID, owner)
	}
	return h.Store.ReleaseAgentStart(ctx, agentID, claimID, owner)
}

func (h *HookStore) ReleaseSupersededStart(ctx context.Context, agentID, claimID string, stopIntentAt time.Time) (bool, error) {
	if h.OnReleaseSupersededStart != nil && h.Fault.Active() {
		return h.OnReleaseSupersededStart(ctx, agentID, claimID, stopIntentAt)
	}
	return h.Store.ReleaseSupersededStart(ctx, agentID, claimID, stopIntentAt)
}

func (h *HookStore) ReleaseUnconfirmedStart(ctx context.Context, agentID, claimID string) (bool, error) {
	if h.OnReleaseUnconfirmedStart != nil && h.Fault.Active() {
		return h.OnReleaseUnconfirmedStart(ctx, agentID, claimID)
	}
	return h.Store.ReleaseUnconfirmedStart(ctx, agentID, claimID)
}

func (h *HookStore) SettleEndedLaunchClaim(ctx context.Context, agentID, claimID string) (bool, error) {
	if h.OnSettleEndedLaunchClaim != nil && h.Fault.Active() {
		return h.OnSettleEndedLaunchClaim(ctx, agentID, claimID)
	}
	return h.Store.SettleEndedLaunchClaim(ctx, agentID, claimID)
}

func (h *HookStore) ClaimAgentStop(ctx context.Context, agentID, owner string, intentAt time.Time, ttl time.Duration) (store.StartClaim, error) {
	if h.OnClaimAgentStop != nil && h.Fault.Active() {
		return h.OnClaimAgentStop(ctx, agentID, owner, intentAt, ttl)
	}
	return h.Store.ClaimAgentStop(ctx, agentID, owner, intentAt, ttl)
}

func (h *HookStore) TryAdvisoryLock(ctx context.Context, key store.AdvisoryLockKey) (bool, func() error, error) {
	if h.OnTryAdvisoryLock != nil && h.Fault.Active() {
		return h.OnTryAdvisoryLock(ctx, key)
	}
	if locker, ok := h.Store.(store.AdvisoryLocker); ok {
		return locker.TryAdvisoryLock(ctx, key)
	}
	return true, func() error { return nil }, nil
}

func (h *HookStore) TryAdvisoryLockObject(ctx context.Context, classID store.AdvisoryLockKey, objID int32) (bool, func() error, error) {
	if h.OnTryAdvisoryLockObject != nil && h.Fault.Active() {
		return h.OnTryAdvisoryLockObject(ctx, classID, objID)
	}
	if locker, ok := h.Store.(store.AdvisoryLocker); ok {
		return locker.TryAdvisoryLockObject(ctx, classID, objID)
	}
	return true, func() error { return nil }, nil
}

func (h *HookStore) ForceDeleteJiraServiceAccount(ctx context.Context, serviceAccountID string) ([]string, error) {
	if h.OnForceDeleteJiraServiceAccount != nil && h.Fault.Active() {
		return h.OnForceDeleteJiraServiceAccount(ctx, serviceAccountID)
	}
	return h.Store.ForceDeleteJiraServiceAccount(ctx, serviceAccountID)
}

func (h *HookStore) MutateJiraProjectLink(ctx context.Context, projectID string, op store.JiraProjectLinkMutation) (*store.JiraProjectLinkMutationResult, error) {
	if h.OnMutateJiraProjectLink != nil && h.Fault.Active() {
		return h.OnMutateJiraProjectLink(ctx, projectID, op)
	}
	return h.Store.MutateJiraProjectLink(ctx, projectID, op)
}

func (h *HookStore) ListJiraProjectBindings(ctx context.Context, projectID string) ([]store.JiraProjectBinding, error) {
	if h.OnListJiraProjectBindings != nil && h.Fault.Active() {
		return h.OnListJiraProjectBindings(ctx, projectID)
	}
	return h.Store.ListJiraProjectBindings(ctx, projectID)
}

func (h *HookStore) ListJiraProjectBindingsByCloud(ctx context.Context, cloudID string) ([]store.JiraProjectBinding, error) {
	if h.OnListJiraProjectBindingsByCloud != nil && h.Fault.Active() {
		return h.OnListJiraProjectBindingsByCloud(ctx, cloudID)
	}
	return h.Store.ListJiraProjectBindingsByCloud(ctx, cloudID)
}

func (h *HookStore) ListJiraServiceAccounts(ctx context.Context) ([]store.JiraServiceAccount, error) {
	if h.OnListJiraServiceAccounts != nil && h.Fault.Active() {
		return h.OnListJiraServiceAccounts(ctx)
	}
	return h.Store.ListJiraServiceAccounts(ctx)
}

func (h *HookStore) GetSecret(ctx context.Context, key, scope, scopeID string) (*store.Secret, error) {
	if h.OnGetSecret != nil && h.Fault.Active() {
		return h.OnGetSecret(ctx, key, scope, scopeID)
	}
	return h.Store.GetSecret(ctx, key, scope, scopeID)
}

func (h *HookStore) GetSecretValue(ctx context.Context, key, scope, scopeID string) (string, error) {
	if h.OnGetSecretValue != nil && h.Fault.Active() {
		return h.OnGetSecretValue(ctx, key, scope, scopeID)
	}
	return h.Store.GetSecretValue(ctx, key, scope, scopeID)
}

func (h *HookStore) UpsertSecret(ctx context.Context, s *store.Secret) (bool, error) {
	if h.OnUpsertSecret != nil && h.Fault.Active() {
		return h.OnUpsertSecret(ctx, s)
	}
	return h.Store.UpsertSecret(ctx, s)
}

func (h *HookStore) UpsertAgentAvatar(ctx context.Context, avatar *store.AgentAvatar) error {
	if h.OnUpsertAgentAvatar != nil && h.Fault.Active() {
		return h.OnUpsertAgentAvatar(ctx, avatar)
	}
	return h.Store.UpsertAgentAvatar(ctx, avatar)
}

func (h *HookStore) DeleteSecret(ctx context.Context, key, scope, scopeID string) error {
	if h.OnDeleteSecret != nil && h.Fault.Active() {
		return h.OnDeleteSecret(ctx, key, scope, scopeID)
	}
	return h.Store.DeleteSecret(ctx, key, scope, scopeID)
}

func (h *HookStore) GetChatTriggerProjectSource(ctx context.Context, projectID string) (*store.ChatTriggerProjectSource, error) {
	if h.OnGetChatTriggerProjectSource != nil && h.Fault.Active() {
		return h.OnGetChatTriggerProjectSource(ctx, projectID)
	}
	return h.Store.GetChatTriggerProjectSource(ctx, projectID)
}

func (h *HookStore) GetEncryptionPolicy(ctx context.Context) (*store.EncryptionPolicy, error) {
	if h.OnGetEncryptionPolicy != nil && h.Fault.Active() {
		return h.OnGetEncryptionPolicy(ctx)
	}
	return h.Store.GetEncryptionPolicy(ctx)
}

func (h *HookStore) GetTriggerEvent(ctx context.Context, id string) (*store.TriggerEvent, error) {
	if h.OnGetTriggerEvent != nil && h.Fault.Active() {
		return h.OnGetTriggerEvent(ctx, id)
	}
	return h.Store.GetTriggerEvent(ctx, id)
}

func (h *HookStore) AdvanceScheduleNextRun(ctx context.Context, id string, nextRunAt time.Time) error {
	if h.OnAdvanceScheduleNextRun != nil && h.Fault.Active() {
		return h.OnAdvanceScheduleNextRun(ctx, id, nextRunAt)
	}
	return h.Store.AdvanceScheduleNextRun(ctx, id, nextRunAt)
}

func (h *HookStore) CancelScheduledEvent(ctx context.Context, id string) error {
	if h.OnCancelScheduledEvent != nil && h.Fault.Active() {
		return h.OnCancelScheduledEvent(ctx, id)
	}
	return h.Store.CancelScheduledEvent(ctx, id)
}

func (h *HookStore) CancelScheduledEventWithReason(ctx context.Context, id string, reason string) error {
	if h.OnCancelScheduledEventWithReason != nil && h.Fault.Active() {
		return h.OnCancelScheduledEventWithReason(ctx, id, reason)
	}
	return h.Store.CancelScheduledEventWithReason(ctx, id, reason)
}

func (h *HookStore) CompleteFiringScheduledEvent(ctx context.Context, id string, status string, firedAt time.Time, errMsg string, scheduleID string, ranAt time.Time) (bool, error) {
	if h.OnCompleteFiringScheduledEvent != nil && h.Fault.Active() {
		return h.OnCompleteFiringScheduledEvent(ctx, id, status, firedAt, errMsg, scheduleID, ranAt)
	}
	return h.Store.CompleteFiringScheduledEvent(ctx, id, status, firedAt, errMsg, scheduleID, ranAt)
}

func (h *HookStore) CompleteUnadmittedExecEvent(ctx context.Context, id string, status string, errMsg string, scheduleID string, ranAt time.Time) (bool, error) {
	if h.OnCompleteUnadmittedExecEvent != nil && h.Fault.Active() {
		return h.OnCompleteUnadmittedExecEvent(ctx, id, status, errMsg, scheduleID, ranAt)
	}
	return h.Store.CompleteUnadmittedExecEvent(ctx, id, status, errMsg, scheduleID, ranAt)
}

func (h *HookStore) CreateDelegationEdge(ctx context.Context, edge *store.DelegationEdge) error {
	if h.OnCreateDelegationEdge != nil && h.Fault.Active() {
		return h.OnCreateDelegationEdge(ctx, edge)
	}
	return h.Store.CreateDelegationEdge(ctx, edge)
}

func (h *HookStore) CreateScheduledEvent(ctx context.Context, event *store.ScheduledEvent) error {
	if h.OnCreateScheduledEvent != nil && h.Fault.Active() {
		return h.OnCreateScheduledEvent(ctx, event)
	}
	return h.Store.CreateScheduledEvent(ctx, event)
}

func (h *HookStore) GetActiveHubPreStartHook(ctx context.Context) (*store.ProjectPreStartHook, error) {
	if h.OnGetActiveHubPreStartHook != nil && h.Fault.Active() {
		return h.OnGetActiveHubPreStartHook(ctx)
	}
	return h.Store.GetActiveHubPreStartHook(ctx)
}

func (h *HookStore) GetActiveProjectPreStartHook(ctx context.Context, projectID string) (*store.ProjectPreStartHook, error) {
	if h.OnGetActiveProjectPreStartHook != nil && h.Fault.Active() {
		return h.OnGetActiveProjectPreStartHook(ctx, projectID)
	}
	return h.Store.GetActiveProjectPreStartHook(ctx, projectID)
}

func (h *HookStore) GetActiveProjectWorkspaceMigration(ctx context.Context, projectID string) (*store.ProjectWorkspaceMigration, error) {
	if h.OnGetActiveProjectWorkspaceMigration != nil && h.Fault.Active() {
		return h.OnGetActiveProjectWorkspaceMigration(ctx, projectID)
	}
	return h.Store.GetActiveProjectWorkspaceMigration(ctx, projectID)
}

func (h *HookStore) GetHarnessConfig(ctx context.Context, id string) (*store.HarnessConfig, error) {
	if h.OnGetHarnessConfig != nil && h.Fault.Active() {
		return h.OnGetHarnessConfig(ctx, id)
	}
	return h.Store.GetHarnessConfig(ctx, id)
}

func (h *HookStore) GetHarnessConfigBySlug(ctx context.Context, slug, scope, scopeID string) (*store.HarnessConfig, error) {
	if h.OnGetHarnessConfigBySlug != nil && h.Fault.Active() {
		return h.OnGetHarnessConfigBySlug(ctx, slug, scope, scopeID)
	}
	return h.Store.GetHarnessConfigBySlug(ctx, slug, scope, scopeID)
}

func (h *HookStore) GetProjectForUpdate(ctx context.Context, id string) (*store.Project, error) {
	if h.OnGetProjectForUpdate != nil && h.Fault.Active() {
		return h.OnGetProjectForUpdate(ctx, id)
	}
	return h.Store.GetProjectForUpdate(ctx, id)
}

func (h *HookStore) GetProjectMembership(ctx context.Context, projectID, userID string) (*store.ProjectMembership, error) {
	if h.OnGetProjectMembership != nil && h.Fault.Active() {
		return h.OnGetProjectMembership(ctx, projectID, userID)
	}
	return h.Store.GetProjectMembership(ctx, projectID, userID)
}

func (h *HookStore) GetProjectProvider(ctx context.Context, projectID, brokerID string) (*store.ProjectProvider, error) {
	if h.OnGetProjectProvider != nil && h.Fault.Active() {
		return h.OnGetProjectProvider(ctx, projectID, brokerID)
	}
	return h.Store.GetProjectProvider(ctx, projectID, brokerID)
}

func (h *HookStore) GetProjectProviders(ctx context.Context, projectID string) ([]store.ProjectProvider, error) {
	if h.OnGetProjectProviders != nil && h.Fault.Active() {
		return h.OnGetProjectProviders(ctx, projectID)
	}
	return h.Store.GetProjectProviders(ctx, projectID)
}

func (h *HookStore) GetSchedule(ctx context.Context, id string) (*store.Schedule, error) {
	if h.OnGetSchedule != nil && h.Fault.Active() {
		return h.OnGetSchedule(ctx, id)
	}
	return h.Store.GetSchedule(ctx, id)
}

func (h *HookStore) GetScheduledEvent(ctx context.Context, id string) (*store.ScheduledEvent, error) {
	if h.OnGetScheduledEvent != nil && h.Fault.Active() {
		return h.OnGetScheduledEvent(ctx, id)
	}
	return h.Store.GetScheduledEvent(ctx, id)
}

func (h *HookStore) GetTemplate(ctx context.Context, id string) (*store.Template, error) {
	if h.OnGetTemplate != nil && h.Fault.Active() {
		return h.OnGetTemplate(ctx, id)
	}
	return h.Store.GetTemplate(ctx, id)
}

func (h *HookStore) GetTemplateBySlug(ctx context.Context, slug, scope, projectID string) (*store.Template, error) {
	if h.OnGetTemplateBySlug != nil && h.Fault.Active() {
		return h.OnGetTemplateBySlug(ctx, slug, scope, projectID)
	}
	return h.Store.GetTemplateBySlug(ctx, slug, scope, projectID)
}

func (h *HookStore) ListFiringScheduledEvents(ctx context.Context, cutoff time.Time, limit int) ([]store.ScheduledEvent, error) {
	if h.OnListFiringScheduledEvents != nil && h.Fault.Active() {
		return h.OnListFiringScheduledEvents(ctx, cutoff, limit)
	}
	return h.Store.ListFiringScheduledEvents(ctx, cutoff, limit)
}

func (h *HookStore) ListGCPServiceAccounts(ctx context.Context, filter store.GCPServiceAccountFilter) ([]store.GCPServiceAccount, error) {
	if h.OnListGCPServiceAccounts != nil && h.Fault.Active() {
		return h.OnListGCPServiceAccounts(ctx, filter)
	}
	return h.Store.ListGCPServiceAccounts(ctx, filter)
}

func (h *HookStore) ListPendingScheduledEvents(ctx context.Context) ([]store.ScheduledEvent, error) {
	if h.OnListPendingScheduledEvents != nil && h.Fault.Active() {
		return h.OnListPendingScheduledEvents(ctx)
	}
	return h.Store.ListPendingScheduledEvents(ctx)
}

func (h *HookStore) ListScheduledEvents(ctx context.Context, filter store.ScheduledEventFilter, opts store.ListOptions) (*store.ListResult[store.ScheduledEvent], error) {
	if h.OnListScheduledEvents != nil && h.Fault.Active() {
		return h.OnListScheduledEvents(ctx, filter, opts)
	}
	return h.Store.ListScheduledEvents(ctx, filter, opts)
}

func (h *HookStore) ListSchedules(ctx context.Context, filter store.ScheduleFilter, opts store.ListOptions) (*store.ListResult[store.Schedule], error) {
	if h.OnListSchedules != nil && h.Fault.Active() {
		return h.OnListSchedules(ctx, filter, opts)
	}
	return h.Store.ListSchedules(ctx, filter, opts)
}

func (h *HookStore) ListSkillInjections(ctx context.Context, scope, scopeID string) ([]store.SkillInjection, error) {
	if h.OnListSkillInjections != nil && h.Fault.Active() {
		return h.OnListSkillInjections(ctx, scope, scopeID)
	}
	return h.Store.ListSkillInjections(ctx, scope, scopeID)
}

func (h *HookStore) MarkAgentDelivery(ctx context.Context, agentID string) (*store.Agent, bool, error) {
	if h.OnMarkAgentDelivery != nil && h.Fault.Active() {
		return h.OnMarkAgentDelivery(ctx, agentID)
	}
	return h.Store.MarkAgentDelivery(ctx, agentID)
}

func (h *HookStore) MarkMessageFailed(ctx context.Context, id string, reason string) error {
	if h.OnMarkMessageFailed != nil && h.Fault.Active() {
		return h.OnMarkMessageFailed(ctx, id, reason)
	}
	return h.Store.MarkMessageFailed(ctx, id, reason)
}

func (h *HookStore) PrepareOrHoldMessage(ctx context.Context, agentID, messageID string, maxHeld int, queueMode store.HoldQueueMode, maxBufferAge time.Duration) (store.PrepareOrHoldResult, error) {
	if h.OnPrepareOrHoldMessage != nil && h.Fault.Active() {
		return h.OnPrepareOrHoldMessage(ctx, agentID, messageID, maxHeld, queueMode, maxBufferAge)
	}
	return h.Store.PrepareOrHoldMessage(ctx, agentID, messageID, maxHeld, queueMode, maxBufferAge)
}

func (h *HookStore) PrepareAppDispatch(ctx context.Context, agentID, projectID string) (store.PrepareAppDispatchResult, error) {
	if h.OnPrepareAppDispatch != nil && h.Fault.Active() {
		return h.OnPrepareAppDispatch(ctx, agentID, projectID)
	}
	return h.Store.PrepareAppDispatch(ctx, agentID, projectID)
}

func (h *HookStore) PurgeOldScheduledEvents(ctx context.Context, cutoff time.Time) (int, error) {
	if h.OnPurgeOldScheduledEvents != nil && h.Fault.Active() {
		return h.OnPurgeOldScheduledEvents(ctx, cutoff)
	}
	return h.Store.PurgeOldScheduledEvents(ctx, cutoff)
}

func (h *HookStore) RecordScheduleRun(ctx context.Context, id string, ranAt time.Time, status string, errMsg string) error {
	if h.OnRecordScheduleRun != nil && h.Fault.Active() {
		return h.OnRecordScheduleRun(ctx, id, ranAt, status, errMsg)
	}
	return h.Store.RecordScheduleRun(ctx, id, ranAt, status, errMsg)
}

func (h *HookStore) ReplaceAgentIdentityKeys(ctx context.Context, agentID, projectID string, keys []string) error {
	if h.OnReplaceAgentIdentityKeys != nil && h.Fault.Active() {
		return h.OnReplaceAgentIdentityKeys(ctx, agentID, projectID, keys)
	}
	return h.Store.ReplaceAgentIdentityKeys(ctx, agentID, projectID, keys)
}

func (h *HookStore) ReplaceAgentServiceAccountAssignment(ctx context.Context, a *store.AgentServiceAccountAssignment) error {
	if h.OnReplaceAgentServiceAccountAssignment != nil && h.Fault.Active() {
		return h.OnReplaceAgentServiceAccountAssignment(ctx, a)
	}
	return h.Store.ReplaceAgentServiceAccountAssignment(ctx, a)
}

func (h *HookStore) UpdateSchedule(ctx context.Context, schedule *store.Schedule, fields store.ScheduleFieldMask, prevRevision int, prevRevisionKnown bool, attribution *store.InitiatorAttribution) error {
	if h.OnUpdateSchedule != nil && h.Fault.Active() {
		return h.OnUpdateSchedule(ctx, schedule, fields, prevRevision, prevRevisionKnown, attribution)
	}
	return h.Store.UpdateSchedule(ctx, schedule, fields, prevRevision, prevRevisionKnown, attribution)
}

func (h *HookStore) UpdateScheduleAfterRun(ctx context.Context, id string, ranAt time.Time, nextRunAt time.Time, status string, errMsg string) error {
	if h.OnUpdateScheduleAfterRun != nil && h.Fault.Active() {
		return h.OnUpdateScheduleAfterRun(ctx, id, ranAt, nextRunAt, status, errMsg)
	}
	return h.Store.UpdateScheduleAfterRun(ctx, id, ranAt, nextRunAt, status, errMsg)
}

func (h *HookStore) UpdateScheduleStatus(ctx context.Context, id string, status string, reason string) error {
	if h.OnUpdateScheduleStatus != nil && h.Fault.Active() {
		return h.OnUpdateScheduleStatus(ctx, id, status, reason)
	}
	return h.Store.UpdateScheduleStatus(ctx, id, status, reason)
}

func (h *HookStore) UpdateScheduledEventStatus(ctx context.Context, id string, status string, firedAt *time.Time, errMsg string) error {
	if h.OnUpdateScheduledEventStatus != nil && h.Fault.Active() {
		return h.OnUpdateScheduledEventStatus(ctx, id, status, firedAt, errMsg)
	}
	return h.Store.UpdateScheduledEventStatus(ctx, id, status, firedAt, errMsg)
}

func (h *HookStore) LockTriggerQuota(ctx context.Context, projectID string) error {
	if h.OnLockTriggerQuota != nil && h.Fault.Active() {
		return h.OnLockTriggerQuota(ctx, projectID)
	}
	return h.Store.LockTriggerQuota(ctx, projectID)
}

func (h *HookStore) CountWebhookEndpoints(ctx context.Context, projectID string) (int, error) {
	if h.OnCountWebhookEndpoints != nil && h.Fault.Active() {
		return h.OnCountWebhookEndpoints(ctx, projectID)
	}
	return h.Store.CountWebhookEndpoints(ctx, projectID)
}

func (h *HookStore) CountTriggers(ctx context.Context, filter store.TriggerFilter) (int, error) {
	if h.OnCountTriggers != nil && h.Fault.Active() {
		return h.OnCountTriggers(ctx, filter)
	}
	return h.Store.CountTriggers(ctx, filter)
}

func (h *HookStore) GetWebhookEndpoint(ctx context.Context, id string) (*store.WebhookEndpoint, error) {
	if h.OnGetWebhookEndpoint != nil && h.Fault.Active() {
		return h.OnGetWebhookEndpoint(ctx, id)
	}
	return h.Store.GetWebhookEndpoint(ctx, id)
}

func (h *HookStore) DeleteWebhookEndpoint(ctx context.Context, projectID, id string) ([]string, []string, error) {
	if h.OnDeleteWebhookEndpoint != nil && h.Fault.Active() {
		return h.OnDeleteWebhookEndpoint(ctx, projectID, id)
	}
	return h.Store.DeleteWebhookEndpoint(ctx, projectID, id)
}

func (h *HookStore) CreateTrigger(ctx context.Context, trigger *store.Trigger) error {
	if h.OnCreateTrigger != nil && h.Fault.Active() {
		return h.OnCreateTrigger(ctx, trigger)
	}
	return h.Store.CreateTrigger(ctx, trigger)
}

func (h *HookStore) GetBrokerSettings(ctx context.Context, brokerID string) (*store.BrokerSettingsRecord, error) {
	if h.OnGetBrokerSettings != nil && h.Fault.Active() {
		return h.OnGetBrokerSettings(ctx, brokerID)
	}
	return h.Store.GetBrokerSettings(ctx, brokerID)
}

func (h *HookStore) SetProjectAppResourceProvenance(ctx context.Context, projectID string, items []store.AppResourceProvenance) error {
	if h.OnSetProjectAppResourceProvenance != nil && h.Fault.Active() {
		return h.OnSetProjectAppResourceProvenance(ctx, projectID, items)
	}
	return h.Store.SetProjectAppResourceProvenance(ctx, projectID, items)
}

func (h *HookStore) SumQuotaUsageWindow(ctx context.Context, scopeKind, scopeID, projectScopeID string, startUTC, endUTC time.Time) (*store.QuotaUsageWindowSum, error) {
	if h.OnSumQuotaUsageWindow != nil && h.Fault.Active() {
		return h.OnSumQuotaUsageWindow(ctx, scopeKind, scopeID, projectScopeID, startUTC, endUTC)
	}
	return h.Store.SumQuotaUsageWindow(ctx, scopeKind, scopeID, projectScopeID, startUTC, endUTC)
}

func (h *HookStore) SumQuotaUsageWindowBatch(ctx context.Context, keys []store.QuotaUsageWindowKey) (map[store.QuotaUsageWindowKey]*store.QuotaUsageWindowSum, error) {
	if h.OnSumQuotaUsageWindowBatch != nil && h.Fault.Active() {
		return h.OnSumQuotaUsageWindowBatch(ctx, keys)
	}
	return h.Store.SumQuotaUsageWindowBatch(ctx, keys)
}
