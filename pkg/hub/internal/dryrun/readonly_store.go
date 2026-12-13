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

// Package dryrun provides read-only facades that make dry-run simulation
// side-effect-free by construction (test-events-and-simulate-design §9).
package dryrun

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"time"
)

// ErrReadOnly is returned by every mutating, locking, or transaction-writing
// method on ReadOnlyStore.
var ErrReadOnly = errors.New("dryrun: store write forbidden in read-only mode")

// ReadOnlyStore wraps a store.Store without embedding it, delegating only
// allow-listed read methods and failing closed with ErrReadOnly on every
// mutating, locking, or transactional method. Close is a no-op so callers
// cannot shut down the underlying live store.
type ReadOnlyStore struct {
	inner store.Store
}

var _ store.Store = (*ReadOnlyStore)(nil)

// NewReadOnlyStore wraps inner in a ReadOnlyStore. If inner is already a
// *ReadOnlyStore it is returned directly; if inner is nil, NewReadOnlyStore
// returns nil.
func NewReadOnlyStore(inner store.Store) *ReadOnlyStore {
	if inner == nil {
		return nil
	}
	if ro, ok := inner.(*ReadOnlyStore); ok {
		return ro
	}
	return &ReadOnlyStore{inner: inner}
}

func (r *ReadOnlyStore) AbandonIdleSuspend(_ context.Context, _ string, _ time.Time, _ string, _ time.Time, _ time.Duration, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) AbortRunningMaintenanceOps(_ context.Context, _ string, _ time.Duration) (store.MaintenanceAbortResult, error) {
	return store.MaintenanceAbortResult{}, ErrReadOnly
}

func (r *ReadOnlyStore) AcknowledgeAllNotifications(_ context.Context, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) AcknowledgeNotification(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) AcquireAgentRedriveLease(_ context.Context, _ string, _ string, _ time.Duration) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) AcquireProjectWorkspaceMigrationLease(_ context.Context, _ string, _ string, _ time.Time, _ time.Time) (*store.ProjectWorkspaceMigration, bool, error) {
	return nil, false, ErrReadOnly
}

func (r *ReadOnlyStore) ActivateHubPreStartHook(_ context.Context, _ string) (*store.ProjectPreStartHook, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) ActivateProjectPreStartHook(_ context.Context, _ string, _ string) (*store.ProjectPreStartHook, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) AddAddressee(_ context.Context, _ *store.MessageAddressee) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) AddAllowListEntry(_ context.Context, _ *store.AllowListEntry) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) AddGroupMember(_ context.Context, _ *store.GroupMember) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) AddParticipant(_ context.Context, _ *store.ConversationParticipant) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) AddProjectProvider(_ context.Context, _ *store.ProjectProvider) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) AddProjectSystemOneInstance(_ context.Context, _ string, _ string) ([]string, []string, error) {
	return nil, nil, ErrReadOnly
}

func (r *ReadOnlyStore) AddSkillInjection(_ context.Context, _ *store.SkillInjection) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) AddThreadGroupMemberIfUnfiled(_ context.Context, _ string, _ string, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) AdoptAgentRunID(_ context.Context, _ string, _ string, _ string, _ time.Time) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) AdvanceScheduleNextRun(_ context.Context, _ string, _ time.Time) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) AgentHasFiredTriggerForEvent(_ context.Context, _ string, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) AgentRunReportedSince(_ context.Context, _ string, _ string, _ time.Time) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) AggregateAgentHealth(_ context.Context) (*store.AgentHealthAggregate, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) AggregateByAgent(_ context.Context, _ string) (*store.AgentSessionMetricsAggregates, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) AggregateByProject(_ context.Context, _ string) (*store.AgentSessionMetricsAggregates, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) AppendConstraintHistoryTx(_ context.Context, _ *store.AccessConstraintHistory) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) ApplyLaunchReport(_ context.Context, _ string, _ string, _ store.LaunchReport) (store.LaunchReportAnswer, store.Agent, error) {
	return store.LaunchReportAnswer{}, store.Agent{}, ErrReadOnly
}

func (r *ReadOnlyStore) ApproveCommandRequest(_ context.Context, _ *store.ApproveCommandRequestInput) (*store.ApproveCommandRequestResult, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) AttributeUserSecretToOwner(_ context.Context, _ string, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) AuditFlagFoldedMessagePolicies(_ context.Context) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) BackfillActiveRunAttributions(_ context.Context, _ string) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) BackfillLegacySessionMetrics(_ context.Context, _ string) (store.LegacySessionMetricsBackfillResult, error) {
	return store.LegacySessionMetricsBackfillResult{}, ErrReadOnly
}

func (r *ReadOnlyStore) BackfillNonAgentDispatchState(_ context.Context, _ string) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) BackfillOrigin(_ context.Context) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) BackfillRunIntent(_ context.Context) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) BeginLaunch(_ context.Context, _ string, _ string, _ time.Duration) (string, error) {
	return "", ErrReadOnly
}

func (r *ReadOnlyStore) BeginLaunchWithOptions(_ context.Context, _ string, _ string, _ time.Duration, _ store.BeginLaunchOptions) (string, error) {
	return "", ErrReadOnly
}

func (r *ReadOnlyStore) BeginStartLaunch(_ context.Context, _ string, _ string, _ time.Duration, _ store.BeginLaunchOptions) (string, error) {
	return "", ErrReadOnly
}

func (r *ReadOnlyStore) BindMessageDelivery(_ context.Context, _ string, _ string, _ []string, _ time.Time) (store.DeliveryBind, error) {
	return store.DeliveryBind{}, ErrReadOnly
}

func (r *ReadOnlyStore) BindTriggerSubjectClaim(_ context.Context, _ string, _ string, _ string, _ time.Time) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) BulkAddAllowListEntries(_ context.Context, _ []*store.AllowListEntry) (int, int, error) {
	return 0, 0, ErrReadOnly
}

func (r *ReadOnlyStore) BumpPricingConfigRevision(_ context.Context) (int64, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) CancelScheduledEvent(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CancelScheduledEventWithReason(_ context.Context, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CheckUsageHourlyConsistency(p0 context.Context, p1 store.UsageRollupQuery) (bool, error) {
	if r == nil || r.inner == nil {
		return false, ErrReadOnly
	}
	return r.inner.CheckUsageHourlyConsistency(p0, p1)
}

func (r *ReadOnlyStore) ClaimAgentReincarnation(_ context.Context, _ string, _ int64, _ time.Time) (int64, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) ClaimAgentStart(_ context.Context, _ string, _ string, _ store.StartClaimKind, _ string, _ time.Duration) (store.StartClaim, error) {
	return store.StartClaim{}, ErrReadOnly
}

func (r *ReadOnlyStore) ClaimAgentStop(_ context.Context, _ string, _ string, _ time.Time, _ time.Duration) (store.StartClaim, error) {
	return store.StartClaim{}, ErrReadOnly
}

func (r *ReadOnlyStore) ClaimBrokerDispatch(_ context.Context, _ string, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) ClaimCommandRunOutcomeDelivery(_ context.Context, _ string, _ time.Time, _ time.Time) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) ClaimCommandRunsForPoll(_ context.Context, _ time.Time, _ time.Duration, _ int, _ []string) ([]*store.CommandRun, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) ClaimHeldMessages(_ context.Context, _ string, _ int, _ ...string) ([]store.Message, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) ClaimIdleSuspend(_ context.Context, _ string, _ store.IdleSuspendCondition) (store.RunIntent, time.Time, time.Time, error) {
	return "", time.Time{}, time.Time{}, ErrReadOnly
}

func (r *ReadOnlyStore) ClaimMaintenanceOperationRunning(_ context.Context, _ string, _ string, _ string, _ time.Time, _ bool) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) ClaimMembershipLossChecks(_ context.Context, _ int, _ time.Duration) ([]*store.MembershipLossCheck, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) ClaimNotificationForDispatch(_ context.Context, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) ClaimPendingSecret(_ context.Context, _ string, _ string, _ string, _ time.Time) (*store.PendingSecret, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) ClaimPendingSecretForApproval(_ context.Context, _ string, _ string, _ string, _ time.Time) (*store.PendingSecret, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) ClaimRuntimeBrokerConnection(_ context.Context, _ string, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) ClaimScheduledExecRunsForPoll(_ context.Context, _ time.Time, _ int, _ []string) ([]store.ScheduledExecRun, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) ClaimSecretRequestsForFulfill(_ context.Context, _ *store.ClaimSecretRequestsInput) (*store.ClaimSecretRequestsResult, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) ClaimStalledSuspend(_ context.Context, _ string, _ store.StalledSuspendCondition) (store.RunIntent, time.Time, time.Time, error) {
	return "", time.Time{}, time.Time{}, ErrReadOnly
}

func (r *ReadOnlyStore) ClaimTriggerFire(_ context.Context, _ *store.TriggerFire) (bool, *store.TriggerFire, error) {
	return false, nil, ErrReadOnly
}

func (r *ReadOnlyStore) ClaimTriggerFireCoalescing(_ context.Context, _ *store.TriggerFire, _ string, _ time.Time, _ time.Time) (bool, bool, []store.TriggerFire, *store.TriggerFire, error) {
	return false, false, nil, nil, ErrReadOnly
}

func (r *ReadOnlyStore) ClaimTriggerFireSubjectSkip(_ context.Context, _ *store.TriggerFire, _ string, _ time.Time) (bool, bool, *store.TriggerFire, error) {
	return false, false, nil, ErrReadOnly
}

func (r *ReadOnlyStore) ClaimTriggerSubject(_ context.Context, _ string, _ int, _ string, _ string, _ string, _ time.Time, _ time.Time) (*store.TriggerSubjectClaim, *store.TriggerSubjectClaim, error) {
	return nil, nil, ErrReadOnly
}

func (r *ReadOnlyStore) ClaimUploadLease(_ context.Context, _ string, _ store.UploadSessionState, _ int64, _ string, _ time.Duration) (*store.UploadSession, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) ClaimWaitingTriggerFire(_ context.Context, _ string, _ int, _ time.Time) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) CleanExpiredJoinTokens(_ context.Context) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) ClearAgentHolds(_ context.Context, _ string, _ store.ClearActor, _ string) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) ClearAgentRuntimeTarget(_ context.Context, _ string, _ bool) (bool, int64, error) {
	return false, 0, ErrReadOnly
}

func (r *ReadOnlyStore) ClearCommandRunOutcomeDelivery(_ context.Context, _ string, _ time.Time) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) ClearIdleSuspendClaim(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) ClearProjectGitHubExtraReposRemoved(_ context.Context, _ string, _ []string) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) Close() error {
	return nil
}

func (r *ReadOnlyStore) CloseUsageGroupChargingEpisodeIfInactive(_ context.Context, _ string, _ time.Time) (*store.UsageGroupSeedEpisode, bool, error) {
	return nil, false, ErrReadOnly
}

func (r *ReadOnlyStore) CommitProjectWorkspaceMigration(_ context.Context, _ store.WorkspaceMigrationCommitInput) (*store.Project, *store.ProjectWorkspaceMigration, error) {
	return nil, nil, ErrReadOnly
}

func (r *ReadOnlyStore) CommitTrajectorySegment(_ context.Context, _ string, _ string, _ time.Time, _ store.TrajectorySegmentCommitExpectation) (*store.TrajectorySegment, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) CommitUploadChunk(_ context.Context, _ string, _ string, _ store.UploadChunkCommit) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CompareAndSetHookPhase(_ context.Context, _ string, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) CompareAndSwapAgentRunID(_ context.Context, _ string, _ string, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) CompareAndSwapUsageBudgetState(_ context.Context, _ int64, _ *store.UsageBudgetState) (*store.UsageBudgetState, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) CompleteBrokerDispatch(_ context.Context, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CompleteCommandRunOutcomeDelivery(_ context.Context, _ string, _ time.Time, _ time.Time) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) CompleteFiringScheduledEvent(_ context.Context, _ string, _ string, _ time.Time, _ string, _ string, _ time.Time) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) CompleteMembershipLossCheck(_ context.Context, _ string, _ int) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CompleteUnadmittedExecEvent(_ context.Context, _ string, _ string, _ string, _ string, _ time.Time) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) CompleteUserDeletion(_ context.Context, _ string, _ time.Time) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) ConsumeJoinToken(_ context.Context, _ string, _ string, _ time.Time) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) ConsumeTestIdentityLoginCode(_ context.Context, _ string, _ time.Time) (*store.TestIdentityLoginCode, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) ConversationHeadSeq(_ context.Context, _ string) (int64, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) ConvertLegacySessionMetricsRow(_ context.Context, _ string, _ *store.AgentSessionMetrics, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) ConvertUnconfirmedToStop(_ context.Context, _ string, _ string, _ string, _ time.Duration) (store.StartClaim, error) {
	return store.StartClaim{}, ErrReadOnly
}

func (r *ReadOnlyStore) CountAccessConstraints(p0 context.Context) (int, error) {
	if r == nil || r.inner == nil {
		return 0, ErrReadOnly
	}
	return r.inner.CountAccessConstraints(p0)
}

func (r *ReadOnlyStore) CountActiveAgentDelegationGrants(p0 context.Context, p1 store.AgentDelegationGrantFilter, p2 time.Time) (int, error) {
	if r == nil || r.inner == nil {
		return 0, ErrReadOnly
	}
	return r.inner.CountActiveAgentDelegationGrants(p0, p1, p2)
}

func (r *ReadOnlyStore) CountActiveReservations(p0 context.Context, p1 string, p2 string, p3 string, p4 string) (int64, error) {
	if r == nil || r.inner == nil {
		return 0, ErrReadOnly
	}
	return r.inner.CountActiveReservations(p0, p1, p2, p3, p4)
}

func (r *ReadOnlyStore) CountActiveReservationsByScope(p0 context.Context, p1 string, p2 string) (map[string]int64, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.CountActiveReservationsByScope(p0, p1, p2)
}

func (r *ReadOnlyStore) CountActiveSCIMTokens(p0 context.Context, p1 time.Time) (int, error) {
	if r == nil || r.inner == nil {
		return 0, ErrReadOnly
	}
	return r.inner.CountActiveSCIMTokens(p0, p1)
}

func (r *ReadOnlyStore) CountAgentDecisionsByAgentIDs(p0 context.Context, p1 []string) (map[string]store.AgentDecisionCounts, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.CountAgentDecisionsByAgentIDs(p0, p1)
}

func (r *ReadOnlyStore) CountAgents(p0 context.Context, p1 store.AgentFilter) (int, error) {
	if r == nil || r.inner == nil {
		return 0, ErrReadOnly
	}
	return r.inner.CountAgents(p0, p1)
}

func (r *ReadOnlyStore) CountAgentsByPhaseIDs(p0 context.Context, p1 store.AgentFilter) ([]store.IDPhase, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.CountAgentsByPhaseIDs(p0, p1)
}

func (r *ReadOnlyStore) CountAllRoleBindings(p0 context.Context) (int, error) {
	if r == nil || r.inner == nil {
		return 0, ErrReadOnly
	}
	return r.inner.CountAllRoleBindings(p0)
}

func (r *ReadOnlyStore) CountBoundWebhookEndpoints(p0 context.Context, p1 string, p2 string) (int, error) {
	if r == nil || r.inner == nil {
		return 0, ErrReadOnly
	}
	return r.inner.CountBoundWebhookEndpoints(p0, p1, p2)
}

func (r *ReadOnlyStore) CountBrokerDispatchHealth(p0 context.Context, p1 time.Time, p2 time.Time) (int, int, error) {
	if r == nil || r.inner == nil {
		return 0, 0, ErrReadOnly
	}
	return r.inner.CountBrokerDispatchHealth(p0, p1, p2)
}

func (r *ReadOnlyStore) CountDistinctAgentsByProject(p0 context.Context, p1 string) (int, error) {
	if r == nil || r.inner == nil {
		return 0, ErrReadOnly
	}
	return r.inner.CountDistinctAgentsByProject(p0, p1)
}

func (r *ReadOnlyStore) CountGCPServiceAccounts(p0 context.Context, p1 store.GCPServiceAccountFilter) (int, error) {
	if r == nil || r.inner == nil {
		return 0, ErrReadOnly
	}
	return r.inner.CountGCPServiceAccounts(p0, p1)
}

func (r *ReadOnlyStore) CountGroupMembersByRole(p0 context.Context, p1 string, p2 string) (int, error) {
	if r == nil || r.inner == nil {
		return 0, ErrReadOnly
	}
	return r.inner.CountGroupMembersByRole(p0, p1, p2)
}

func (r *ReadOnlyStore) CountLiveTestAdminUsers(p0 context.Context, p1 string, p2 string, p3 time.Time) (int, error) {
	if r == nil || r.inner == nil {
		return 0, ErrReadOnly
	}
	return r.inner.CountLiveTestAdminUsers(p0, p1, p2, p3)
}

func (r *ReadOnlyStore) CountLiveTestAdminUsersByDelegation(p0 context.Context, p1 string, p2 time.Time) (int, error) {
	if r == nil || r.inner == nil {
		return 0, ErrReadOnly
	}
	return r.inner.CountLiveTestAdminUsersByDelegation(p0, p1, p2)
}

func (r *ReadOnlyStore) CountLiveTestFixtureUsers(p0 context.Context, p1 string, p2 time.Time) (int, error) {
	if r == nil || r.inner == nil {
		return 0, ErrReadOnly
	}
	return r.inner.CountLiveTestFixtureUsers(p0, p1, p2)
}

func (r *ReadOnlyStore) CountLiveTestFixtureUsersByDelegation(p0 context.Context, p1 string, p2 time.Time) (int, error) {
	if r == nil || r.inner == nil {
		return 0, ErrReadOnly
	}
	return r.inner.CountLiveTestFixtureUsersByDelegation(p0, p1, p2)
}

func (r *ReadOnlyStore) CountNeverSuspendAgents(p0 context.Context) (int64, error) {
	if r == nil || r.inner == nil {
		return 0, ErrReadOnly
	}
	return r.inner.CountNeverSuspendAgents(p0)
}

func (r *ReadOnlyStore) CountNeverSuspendAgentsInProject(p0 context.Context, p1 string) (int64, error) {
	if r == nil || r.inner == nil {
		return 0, ErrReadOnly
	}
	return r.inner.CountNeverSuspendAgentsInProject(p0, p1)
}

func (r *ReadOnlyStore) CountOpenUsageBudgetStates(p0 context.Context, p1 time.Time) ([]store.UsageBudgetStateCount, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.CountOpenUsageBudgetStates(p0, p1)
}

func (r *ReadOnlyStore) CountPendingRuleProposalsByProposer(p0 context.Context, p1 string, p2 string) (int, error) {
	if r == nil || r.inner == nil {
		return 0, ErrReadOnly
	}
	return r.inner.CountPendingRuleProposalsByProposer(p0, p1, p2)
}

func (r *ReadOnlyStore) CountPendingTriggerEvents(p0 context.Context, p1 string) (int, error) {
	if r == nil || r.inner == nil {
		return 0, ErrReadOnly
	}
	return r.inner.CountPendingTriggerEvents(p0, p1)
}

func (r *ReadOnlyStore) CountRecentTriggerFires(p0 context.Context, p1 string, p2 time.Time, p3 string) (int, error) {
	if r == nil || r.inner == nil {
		return 0, ErrReadOnly
	}
	return r.inner.CountRecentTriggerFires(p0, p1, p2, p3)
}

func (r *ReadOnlyStore) CountRunningNeverSuspendAgents(p0 context.Context) ([]store.RunningNeverSuspendCount, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.CountRunningNeverSuspendAgents(p0)
}

func (r *ReadOnlyStore) CountRuntimeOrphans(p0 context.Context) ([]store.RuntimeOrphanCount, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.CountRuntimeOrphans(p0)
}

func (r *ReadOnlyStore) CountSessionMetrics(p0 context.Context, p1 store.SessionMetricsCountQuery) (*store.SessionMetricsCountResult, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.CountSessionMetrics(p0, p1)
}

func (r *ReadOnlyStore) CountStaleMetersByProject(p0 context.Context, p1 time.Time) (map[string]int64, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.CountStaleMetersByProject(p0, p1)
}

func (r *ReadOnlyStore) CountStuckPendingMessages(p0 context.Context, p1 time.Time) (int, error) {
	if r == nil || r.inner == nil {
		return 0, ErrReadOnly
	}
	return r.inner.CountStuckPendingMessages(p0, p1)
}

func (r *ReadOnlyStore) CountThreadGroups(p0 context.Context, p1 string) (int, error) {
	if r == nil || r.inner == nil {
		return 0, ErrReadOnly
	}
	return r.inner.CountThreadGroups(p0, p1)
}

func (r *ReadOnlyStore) CountTrajectoryRunSegments(p0 context.Context, p1 string, p2 string, p3 string) (int64, error) {
	if r == nil || r.inner == nil {
		return 0, ErrReadOnly
	}
	return r.inner.CountTrajectoryRunSegments(p0, p1, p2, p3)
}

func (r *ReadOnlyStore) CountTriggerActionFiresSince(p0 context.Context, p1 string, p2 string, p3 string, p4 time.Time, p5 ...string) (int, error) {
	if r == nil || r.inner == nil {
		return 0, ErrReadOnly
	}
	return r.inner.CountTriggerActionFiresSince(p0, p1, p2, p3, p4, p5...)
}

func (r *ReadOnlyStore) CountTriggerFiresSince(p0 context.Context, p1 string, p2 time.Time, p3 ...string) (int, error) {
	if r == nil || r.inner == nil {
		return 0, ErrReadOnly
	}
	return r.inner.CountTriggerFiresSince(p0, p1, p2, p3...)
}

func (r *ReadOnlyStore) CountTriggers(p0 context.Context, p1 store.TriggerFilter) (int, error) {
	if r == nil || r.inner == nil {
		return 0, ErrReadOnly
	}
	return r.inner.CountTriggers(p0, p1)
}

func (r *ReadOnlyStore) CountUnbackfilledMessages(p0 context.Context, p1 string) (int, error) {
	if r == nil || r.inner == nil {
		return 0, ErrReadOnly
	}
	return r.inner.CountUnbackfilledMessages(p0, p1)
}

func (r *ReadOnlyStore) CountUnreachableUnbackfilledMessages(p0 context.Context) (int, error) {
	if r == nil || r.inner == nil {
		return 0, ErrReadOnly
	}
	return r.inner.CountUnreachableUnbackfilledMessages(p0)
}

func (r *ReadOnlyStore) CountUsageActiveAgents(p0 context.Context, p1 store.UsageAgentCountQuery) (*store.UsageAgentCountResult, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.CountUsageActiveAgents(p0, p1)
}

func (r *ReadOnlyStore) CountUserAccessTokens(p0 context.Context, p1 string) (int, error) {
	if r == nil || r.inner == nil {
		return 0, ErrReadOnly
	}
	return r.inner.CountUserAccessTokens(p0, p1)
}

func (r *ReadOnlyStore) CountWebhookEndpoints(p0 context.Context, p1 string) (int, error) {
	if r == nil || r.inner == nil {
		return 0, ErrReadOnly
	}
	return r.inner.CountWebhookEndpoints(p0, p1)
}

func (r *ReadOnlyStore) CreateAccessConstraint(_ context.Context, _ *store.AccessConstraint) (*store.AccessConstraint, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) CreateAgent(_ context.Context, _ *store.Agent) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateAgentCredential(_ context.Context, _ *store.AgentCredential) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateAgentDelegatedCredential(_ context.Context, _ *store.AgentDelegatedCredential) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateAgentDelegationGrant(_ context.Context, _ *store.AgentDelegationGrant) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateAgentHolds(_ context.Context, _ []*store.AgentHold) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) CreateAgentReincarnation(_ context.Context, _ *store.AgentReincarnation) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateAgentSessionMetrics(_ context.Context, _ *store.AgentSessionMetrics) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateAndApproveMarkdownCommandRequest(_ context.Context, _ *store.CreateMarkdownCommandRequestInput) (*store.ApproveCommandRequestResult, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) CreateBrokerSecret(_ context.Context, _ *store.BrokerSecret) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateChatTriggerBinding(_ context.Context, _ *store.ChatTriggerBinding) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateCommandRequestPrompt(_ context.Context, _ *store.CommandRequestPromptInput) (*store.CommandRequestPromptResult, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) CreateConversation(_ context.Context, _ *store.Conversation) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateDecisionPrompt(_ context.Context, _ *store.DecisionPromptInput) (*store.DecisionPromptResult, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) CreateDelegationAdoption(_ context.Context, _ *store.DelegationAdoption) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateDelegationEdge(_ context.Context, _ *store.DelegationEdge) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateEncryptionMigration(_ context.Context, _ *store.EncryptionMigration) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateEntitlementBinding(_ context.Context, _ *store.EntitlementBinding) (*store.EntitlementBinding, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) CreateEnvVar(_ context.Context, _ *store.EnvVar) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateExternalIdentity(_ context.Context, _ *store.ExternalIdentityBinding) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateFederatedUser(_ context.Context, _ *store.User) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateGCPServiceAccount(_ context.Context, _ *store.GCPServiceAccount) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateGitHubInstallation(_ context.Context, _ *store.GitHubInstallation) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateGroup(_ context.Context, _ *store.Group) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateHarnessConfig(_ context.Context, _ *store.HarnessConfig) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateHubPreStartHook(_ context.Context, _ *store.ProjectPreStartHook) (*store.ProjectPreStartHook, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) CreateInviteCode(_ context.Context, _ *store.InviteCode) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateJiraProjectLink(_ context.Context, _ *store.JiraProjectLink) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateJiraServiceAccount(_ context.Context, _ *store.JiraServiceAccount) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateJoinToken(_ context.Context, _ *store.BrokerJoinToken) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateLifecycleHook(_ context.Context, _ *store.LifecycleHook) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateLimitDefinition(_ context.Context, _ *store.LimitDefinition) (*store.LimitDefinition, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) CreateMaintenanceRun(_ context.Context, _ *store.MaintenanceOperationRun) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateMessage(_ context.Context, _ *store.Message) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateMessagePolicy(_ context.Context, _ *store.MessagePolicy) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateMessagePolicyDecision(_ context.Context, _ *store.MessagePolicyDecision) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateMutationAudit(_ context.Context, _ *store.MutationAuditRecord) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateNotification(_ context.Context, _ *store.Notification) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateNotificationSubscription(_ context.Context, _ *store.NotificationSubscription) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateOrReplacePendingSecret(_ context.Context, _ *store.PendingSecret, _ time.Time) (*store.PendingSecretWriteResult, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) CreatePricingAlias(_ context.Context, _ *store.PricingAlias) (*store.PricingAlias, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) CreatePricingOverride(_ context.Context, _ *store.PricingOverride) (*store.PricingOverride, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) CreateProject(_ context.Context, _ *store.Project) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateProjectAppBinding(_ context.Context, _ *store.ProjectAppBinding) (*store.ProjectAppBinding, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) CreateProjectGitSSHKey(_ context.Context, _ *store.ProjectGitSSHKey) (*store.ProjectGitSSHKey, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) CreateProjectPreStartHook(_ context.Context, _ *store.ProjectPreStartHook) (*store.ProjectPreStartHook, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) CreateProjectVisitorExclusion(_ context.Context, _ string, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateProjectVisitorRule(_ context.Context, _ *store.ProjectVisitorRule) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateProjectWorkspaceMigration(_ context.Context, _ *store.ProjectWorkspaceMigration) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateRoleBinding(_ context.Context, _ *store.RoleBinding) (*store.RoleBinding, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) CreateRoleDefinition(_ context.Context, _ *store.RoleDefinition) (*store.RoleDefinition, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) CreateRuleProposal(_ context.Context, _ *store.RuleProposal) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateRuntimeBroker(_ context.Context, _ *store.RuntimeBroker) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateRuntimeBrokerClearingCredentials(_ context.Context, _ *store.RuntimeBroker) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateSCIMToken(_ context.Context, _ *store.SCIMToken) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateSchedule(_ context.Context, _ *store.Schedule) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateScheduleChecked(_ context.Context, _ *store.Schedule, _ int, _ func(snap store.ScheduledExecQuotaSnapshot) error) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateScheduledEvent(_ context.Context, _ *store.ScheduledEvent) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateScheduledEventChecked(_ context.Context, _ *store.ScheduledEvent, _ int, _ func(snap store.ScheduledExecQuotaSnapshot) error) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateScheduledExecRun(_ context.Context, _ *store.ScheduledExecRun) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateSecret(_ context.Context, _ *store.Secret) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateSecretRequestPrompt(_ context.Context, _ *store.SecretRequestPromptInput) (*store.SecretRequestPromptResult, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) CreateSkill(_ context.Context, _ *store.Skill) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateSkillRegistry(_ context.Context, _ *store.SkillRegistry) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateSkillVersion(_ context.Context, _ *store.SkillVersion) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateSubscriptionTemplate(_ context.Context, _ *store.SubscriptionTemplate) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateSystemOneInstance(_ context.Context, _ *store.SystemOneInstance) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateTemplate(_ context.Context, _ *store.Template) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateTestAdminUser(_ context.Context, _ *store.User, _ string) (*store.RoleBinding, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) CreateTestFixtureUser(_ context.Context, _ *store.User) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateTestIdentityDelegation(_ context.Context, _ *store.TestIdentityDelegation) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateThreadGroup(_ context.Context, _ *store.ThreadGroup) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateTrajectoryHarvest(_ context.Context, _ *store.TrajectoryHarvest) (*store.TrajectoryHarvest, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) CreateTrigger(_ context.Context, _ *store.Trigger) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateTriggerEvent(_ context.Context, _ *store.TriggerEvent) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateUploadSession(_ context.Context, _ *store.UploadSession, _ store.UploadQuota) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateUsageBudgetState(_ context.Context, _ *store.UsageBudgetState) (*store.UsageBudgetState, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) CreateUsageReservation(_ context.Context, _ *store.UsageReservation) (*store.UsageReservation, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) CreateUser(_ context.Context, _ *store.User) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateUserAccessToken(_ context.Context, _ *store.UserAccessToken) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateUserDeletion(_ context.Context, _ *store.UserDeletion) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) CreateVisitorRoleBinding(_ context.Context, _ *store.RoleBinding) (*store.RoleBinding, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) CreateWebhookEndpoint(_ context.Context, _ *store.WebhookEndpoint) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DBNow(_ context.Context) (time.Time, error) {
	return time.Time{}, ErrReadOnly
}

func (r *ReadOnlyStore) DeactivateAgentServiceAccountAssignment(_ context.Context, _ string, _ string, _ store.Deactivation) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) DeactivateAgentServiceAccountAssignments(_ context.Context, _ string, _ store.Deactivation) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) DeactivateDelegationEdge(_ context.Context, _ string, _ string, _ string, _ store.Deactivation) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) DeactivateDelegationEdgeGuarded(_ context.Context, _ string, _ store.DelegationEdgeDeactivateGuard, _ store.EdgeDeactivationCause, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) DeactivateDelegationEdgesForDelegate(_ context.Context, _ string, _ string, _ store.Deactivation) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) DeactivateDelegationEdgesForDelegator(_ context.Context, _ string, _ string, _ store.Deactivation) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) DeferTriggerFire(_ context.Context, _ string, _ time.Time, _ time.Time, _ time.Time, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) DeleteAccessConstraint(_ context.Context, _ string, _ int64) (*store.AccessConstraint, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) DeleteAgent(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteAgentCredentialsByProject(_ context.Context, _ string) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) DeleteAgentIdentityKeys(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteAgentReincarnationsForAgent(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteAgentSuspendScreen(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteAppSnapshot(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteBrokerSecret(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteBrokerSettings(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteChatTriggerBinding(_ context.Context, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteChatTriggerDataForConversation(_ context.Context, _ string) (int, int, int, error) {
	return 0, 0, 0, ErrReadOnly
}

func (r *ReadOnlyStore) DeleteConversation(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteEntitlementBinding(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteEnvVar(_ context.Context, _ string, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteEnvVarsByScope(_ context.Context, _ string, _ string) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) DeleteExpiredJoinToken(_ context.Context, _ string, _ time.Time) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteExpiredPendingSecrets(_ context.Context, _ time.Time, _ int) ([]store.PendingSecret, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) DeleteGCPServiceAccount(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteGitHubInstallation(_ context.Context, _ int64) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteGitHubInstallationTriggerRoute(_ context.Context, _ int64, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) DeleteGitHubTriggerRoutesByProject(_ context.Context, _ string) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) DeleteGroup(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteGroupMembershipsForAgents(_ context.Context, _ []string) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) DeleteGroupMembershipsForUser(_ context.Context, _ string) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) DeleteHarnessConfig(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteHarnessConfigsByScope(_ context.Context, _ string, _ string) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) DeleteHookPhase(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteHubPreStartHook(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteHubSetting(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteInactiveVisitorGrant(_ context.Context, _ string, _ time.Time) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) DeleteInviteCode(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteIssuanceStampedGrant(_ context.Context, _ store.IssuanceStampedGrant, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) DeleteJiraProjectLink(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteJiraServiceAccount(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteJoinToken(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteLifecycleHook(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteLifecycleHooksByScope(_ context.Context, _ string, _ string) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) DeleteLimitDefinition(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteMessagePolicy(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteMutationAuditsBefore(_ context.Context, _ time.Time) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) DeleteNotificationSubscription(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteNotificationSubscriptionsForAgent(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteOrphanBrokerCredentials(_ context.Context) (int, int, error) {
	return 0, 0, ErrReadOnly
}

func (r *ReadOnlyStore) DeleteOrphanedGroupMemberships(_ context.Context) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) DeletePendingSecret(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeletePendingSecretsByProject(_ context.Context, _ string) ([]string, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) DeletePendingSecretsByScope(_ context.Context, _ string, _ string) ([]string, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) DeletePreStartHooksByProject(_ context.Context, _ string) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) DeletePricingAliasIfMatch(_ context.Context, _ string, _ time.Time) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeletePricingOverrideIfMatch(_ context.Context, _ string, _ time.Time) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteProject(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteProjectAppBinding(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteProjectGitSSHKey(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteProjectPreStartHook(_ context.Context, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteProjectProvidersByProject(_ context.Context, _ string) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) DeleteProjectSecretRequests(_ context.Context, _ string) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) DeleteProjectSyncState(_ context.Context, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteProjectSyncStatesByProject(_ context.Context, _ string) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) DeleteProjectVisitorRule(_ context.Context, _ string) ([]*store.RoleBinding, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) DeleteProjectVisitorRulesByProject(_ context.Context, _ string) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) DeleteRoleBinding(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteRoleBindingsForPrincipal(_ context.Context, _ string, _ string) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) DeleteRoleBindingsForScope(_ context.Context, _ string, _ string) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) DeleteRoleDefinition(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteRuntimeBroker(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteSCIMToken(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteSchedule(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteSchedulesByProject(_ context.Context, _ string) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) DeleteSecret(_ context.Context, _ string, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteSecretsByScope(_ context.Context, _ string, _ string) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) DeleteSkill(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteSkillInjectionsByScope(_ context.Context, _ string, _ string) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) DeleteSkillRegistry(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteSkillVersion(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteSubscriptionTemplate(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteSystemOneInstance(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteSystemOneInstanceByName(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteTemplate(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteTemplatesByScope(_ context.Context, _ string, _ string) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) DeleteThreadGroup(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteThreadGroupsForProject(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteTrigger(_ context.Context, _ string, _ int64) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteTriggersByProject(_ context.Context, _ string) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) DeleteUploadSession(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteUser(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteUserAccessToken(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteUserAccessTokensByProject(_ context.Context, _ string) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) DeleteUserExecContainer(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DeleteWebhookEndpoint(_ context.Context, _ string, _ string) ([]string, []string, error) {
	return nil, nil, ErrReadOnly
}

func (r *ReadOnlyStore) DeleteWebhookEndpointForBoundAgent(_ context.Context, _ string, _ string, _ string) ([]string, []string, []string, error) {
	return nil, nil, nil, ErrReadOnly
}

func (r *ReadOnlyStore) DemoteExpiredStartClaim(_ context.Context, _ string, _ string, _ store.StartClaimHolds) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) DemoteOwnerStartClaims(_ context.Context, _ string, _ string, _ store.StartClaimHolds) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) DetachProjectApp(_ context.Context, _ string, _ int64) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DisableAccessConstraint(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) DismissCommandRequest(_ context.Context, _ *store.DismissCommandRequestInput) (*store.DismissCommandRequestResult, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) DismissDecisions(_ context.Context, _ *store.DismissDecisionsInput) (*store.DismissDecisionsResult, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) DismissSecretRequests(_ context.Context, _ *store.DismissSecretRequestsInput) (*store.DismissSecretRequestsResult, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) EndLaunch(_ context.Context, _ string, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) EndLaunchWithCode(_ context.Context, _ string, _ string, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) EnqueueMembershipLossCheck(_ context.Context, _ *store.MembershipLossCheck) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) EnsureAppSnapshot(_ context.Context, _ *store.AppSnapshot) (*store.AppSnapshot, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) EnsureParticipant(_ context.Context, _ *store.ConversationParticipant) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) EnsureRunAttribution(_ context.Context, _ *store.RunAttribution) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) EnsureRunAttributionForAgent(_ context.Context, _ string, _ string, _ string) (*store.RunAttribution, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) EventHasTriggerFireForResultRef(_ context.Context, _ string, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) ExecuteUsageGroupEpisodeSeedPass(_ context.Context, _ store.UsageGroupEpisodeSeedPassInput) (*store.UsageGroupEpisodeSeedPassResult, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) ExistingTriggerEventPayloadRefs(p0 context.Context, p1 string, p2 []string) (map[string]bool, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ExistingTriggerEventPayloadRefs(p0, p1, p2)
}

func (r *ReadOnlyStore) ExpireAndListStuckPendingMessages(_ context.Context, _ time.Time, _ string) ([]store.ExpiredPendingMessage, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) ExpireCommandRequests(_ context.Context, _ time.Time, _ int) ([]*store.CommandRequest, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) ExpireHeldMessagesForAgent(_ context.Context, _ string, _ string, _ ...string) ([]store.Message, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) ExpireHeldMessagesPastDeadline(_ context.Context, _ string, _ int) ([]store.Message, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) ExpireHeldMessagesPastDeadlineForAgent(_ context.Context, _ string, _ string) ([]store.Message, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) ExpireSecretRequests(_ context.Context, _ time.Time, _ int) ([]*store.SecretRequest, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) ExpireStaleAgentNotifications(_ context.Context, _ time.Time) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) ExpireStuckPendingMessages(_ context.Context, _ time.Time, _ string) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) FailBrokerDispatch(_ context.Context, _ string, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) FailMembershipLossCheck(_ context.Context, _ string, _ int, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) FailPendingMessagesWithMissingRecipient(_ context.Context, _ string) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) FailSoftDeletedAgentReincarnation(_ context.Context, _ string, _ int64, _ *store.AgentAppliedConfig, _ time.Time, _ *store.MoveRestore) (int64, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) FailUnadmittedScheduledEvent(_ context.Context, _ string, _ string, _ time.Time, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) FailUndeliveredMessage(_ context.Context, _ string, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) FillRunAttributionDigests(_ context.Context, _ string, _ store.RunAttributionDigestUpdate) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) FinalizeAgentDeletion(_ context.Context, _ string, _ store.DeletionPredicate, _ store.DeletionFinalizeMode, _ store.DeletionFields, _ store.DeletionFinalizeHook) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) FindEmbeddedBroker(p0 context.Context) (*store.RuntimeBroker, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.FindEmbeddedBroker(p0)
}

func (r *ReadOnlyStore) FindInterpretedReplay(p0 context.Context, p1 string, p2 string, p3 string, p4 []store.InterpretedAnswerPair) (*store.AnswerSetResult, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.FindInterpretedReplay(p0, p1, p2, p3, p4)
}

func (r *ReadOnlyStore) FindOrphanedAgents(p0 context.Context, p1 string) ([]*store.Agent, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.FindOrphanedAgents(p0, p1)
}

func (r *ReadOnlyStore) FinishClaimedTriggerFire(_ context.Context, _ string, _ string, _ string, _ string, _ string, _ time.Time, _ int, _ ...string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) FinishCommandRun(_ context.Context, _ *store.FinishCommandRunInput) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) FinishMaintenanceOperation(_ context.Context, _ *store.MaintenanceOperation, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) FinishMaintenanceRun(_ context.Context, _ *store.MaintenanceOperationRun, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) FinishMessageDelivery(_ context.Context, _ string, _ []string, _ string, _ string) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) FinishPendingTriggerFire(_ context.Context, _ string, _ string, _ string, _ string, _ string, _ string, _ time.Time) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) FinishScheduledExecRun(_ context.Context, _ store.ScheduledExecRunFinish) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) FinishSecretRequestFulfill(_ context.Context, _ *store.FinishSecretRequestFulfillInput) (*store.FinishSecretRequestFulfillResult, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) FinishTriggerFire(_ context.Context, _ string, _ string, _ string, _ string, _ string, _ time.Time) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) FinishWaitingTriggerFire(_ context.Context, _ string, _ string, _ string, _ string, _ string, _ time.Time, _ int, _ ...string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) FlushTriggerEventCounters(_ context.Context, _ string, _ string, _ time.Time, _ string, _ string, _ ...store.FireCounterOption) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) FlushWebhookEndpointCounters(_ context.Context, _ string, _ int, _ int, _ *time.Time) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) ForceDeleteJiraServiceAccount(_ context.Context, _ string) ([]string, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) GetAccessConstraint(p0 context.Context, p1 string) (*store.AccessConstraint, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetAccessConstraint(p0, p1)
}

func (r *ReadOnlyStore) GetActionRunOutput(p0 context.Context, p1 string) ([]byte, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetActionRunOutput(p0, p1)
}

func (r *ReadOnlyStore) GetActiveAgentServiceAccountAssignments(p0 context.Context, p1 string) ([]store.AgentServiceAccountAssignment, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetActiveAgentServiceAccountAssignments(p0, p1)
}

func (r *ReadOnlyStore) GetActiveHubPreStartHook(p0 context.Context) (*store.ProjectPreStartHook, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetActiveHubPreStartHook(p0)
}

func (r *ReadOnlyStore) GetActiveProjectPreStartHook(p0 context.Context, p1 string) (*store.ProjectPreStartHook, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetActiveProjectPreStartHook(p0, p1)
}

func (r *ReadOnlyStore) GetActiveProjectWorkspaceMigration(p0 context.Context, p1 string) (*store.ProjectWorkspaceMigration, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetActiveProjectWorkspaceMigration(p0, p1)
}

func (r *ReadOnlyStore) GetActiveReservation(p0 context.Context, p1 string, p2 string) (*store.UsageReservation, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetActiveReservation(p0, p1, p2)
}

func (r *ReadOnlyStore) GetActiveSecrets(p0 context.Context, p1 string) ([]*store.BrokerSecret, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetActiveSecrets(p0, p1)
}

func (r *ReadOnlyStore) GetActiveTriggerSubjectClaim(p0 context.Context, p1 string, p2 int, p3 string) (*store.TriggerSubjectClaim, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetActiveTriggerSubjectClaim(p0, p1, p2, p3)
}

func (r *ReadOnlyStore) GetAgent(p0 context.Context, p1 string) (*store.Agent, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetAgent(p0, p1)
}

func (r *ReadOnlyStore) GetAgentBySlug(p0 context.Context, p1 string, p2 string) (*store.Agent, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetAgentBySlug(p0, p1, p2)
}

func (r *ReadOnlyStore) GetAgentCredentialByID(p0 context.Context, p1 string) (*store.AgentCredential, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetAgentCredentialByID(p0, p1)
}

func (r *ReadOnlyStore) GetAgentCredentialByJTIHash(p0 context.Context, p1 string) (*store.AgentCredential, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetAgentCredentialByJTIHash(p0, p1)
}

func (r *ReadOnlyStore) GetAgentDecisionVersions(p0 context.Context, p1 string, p2 string) ([]*store.Decision, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetAgentDecisionVersions(p0, p1, p2)
}

func (r *ReadOnlyStore) GetAgentDelegatedCredential(p0 context.Context, p1 string) (*store.AgentDelegatedCredential, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetAgentDelegatedCredential(p0, p1)
}

func (r *ReadOnlyStore) GetAgentDelegatedCredentialByKeyHash(p0 context.Context, p1 string) (*store.AgentDelegatedCredential, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetAgentDelegatedCredentialByKeyHash(p0, p1)
}

func (r *ReadOnlyStore) GetAgentDelegationGrant(p0 context.Context, p1 string) (*store.AgentDelegationGrant, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetAgentDelegationGrant(p0, p1)
}

func (r *ReadOnlyStore) GetAgentReincarnation(p0 context.Context, p1 string) (*store.AgentReincarnation, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetAgentReincarnation(p0, p1)
}

func (r *ReadOnlyStore) GetAgentRunState(p0 context.Context, p1 string) (store.AgentRunState, error) {
	if r == nil || r.inner == nil {
		return store.AgentRunState{}, ErrReadOnly
	}
	return r.inner.GetAgentRunState(p0, p1)
}

func (r *ReadOnlyStore) GetAgentSessionMetrics(p0 context.Context, p1 string) (*store.AgentSessionMetrics, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetAgentSessionMetrics(p0, p1)
}

func (r *ReadOnlyStore) GetAgentSuspendScreen(p0 context.Context, p1 string) (*store.AgentSuspendScreen, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetAgentSuspendScreen(p0, p1)
}

func (r *ReadOnlyStore) GetAgentsByIDs(p0 context.Context, p1 []string) (map[string]*store.Agent, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetAgentsByIDs(p0, p1)
}

func (r *ReadOnlyStore) GetAgentsByIDsIncludingDeleted(p0 context.Context, p1 []string) (map[string]*store.Agent, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetAgentsByIDsIncludingDeleted(p0, p1)
}

func (r *ReadOnlyStore) GetAllowListEntry(p0 context.Context, p1 string) (*store.AllowListEntry, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetAllowListEntry(p0, p1)
}

func (r *ReadOnlyStore) GetAppSnapshot(p0 context.Context, p1 string) (*store.AppSnapshot, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetAppSnapshot(p0, p1)
}

func (r *ReadOnlyStore) GetBrokerDispatch(p0 context.Context, p1 string) (*store.BrokerDispatch, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetBrokerDispatch(p0, p1)
}

func (r *ReadOnlyStore) GetBrokerProjects(p0 context.Context, p1 string) ([]store.ProjectProvider, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetBrokerProjects(p0, p1)
}

func (r *ReadOnlyStore) GetBrokerSecret(p0 context.Context, p1 string) (*store.BrokerSecret, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetBrokerSecret(p0, p1)
}

func (r *ReadOnlyStore) GetBrokerSettings(p0 context.Context, p1 string) (*store.BrokerSettingsRecord, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetBrokerSettings(p0, p1)
}

func (r *ReadOnlyStore) GetChatTriggerBinding(p0 context.Context, p1 string, p2 string) (*store.ChatTriggerBinding, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetChatTriggerBinding(p0, p1, p2)
}

func (r *ReadOnlyStore) GetChatTriggerBindingByConversation(p0 context.Context, p1 string) (*store.ChatTriggerBinding, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetChatTriggerBindingByConversation(p0, p1)
}

func (r *ReadOnlyStore) GetCommandRequest(p0 context.Context, p1 string) (*store.CommandRequest, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetCommandRequest(p0, p1)
}

func (r *ReadOnlyStore) GetCommandRequestByMessageID(p0 context.Context, p1 string) (*store.CommandRequest, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetCommandRequestByMessageID(p0, p1)
}

func (r *ReadOnlyStore) GetCommandRequestsByIDs(p0 context.Context, p1 []string) (map[string]*store.CommandRequest, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetCommandRequestsByIDs(p0, p1)
}

func (r *ReadOnlyStore) GetCommandRun(p0 context.Context, p1 string) (*store.CommandRun, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetCommandRun(p0, p1)
}

func (r *ReadOnlyStore) GetCommandRunByOutcomeMessageID(p0 context.Context, p1 string) (*store.CommandRun, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetCommandRunByOutcomeMessageID(p0, p1)
}

func (r *ReadOnlyStore) GetCommandRunByRequestID(p0 context.Context, p1 string) (*store.CommandRun, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetCommandRunByRequestID(p0, p1)
}

func (r *ReadOnlyStore) GetCommandRunsByRequestIDs(p0 context.Context, p1 []string) (map[string]*store.CommandRun, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetCommandRunsByRequestIDs(p0, p1)
}

func (r *ReadOnlyStore) GetConversation(p0 context.Context, p1 string) (*store.Conversation, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetConversation(p0, p1)
}

func (r *ReadOnlyStore) GetConversationByExternalRef(p0 context.Context, p1 string, p2 string) (*store.Conversation, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetConversationByExternalRef(p0, p1, p2)
}

func (r *ReadOnlyStore) GetConversationsByExternalRefs(p0 context.Context, p1 string, p2 []string) (map[string]*store.Conversation, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetConversationsByExternalRefs(p0, p1, p2)
}

func (r *ReadOnlyStore) GetConversationsForPrincipal(p0 context.Context, p1 string, p2 string) ([]store.Conversation, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetConversationsForPrincipal(p0, p1, p2)
}

func (r *ReadOnlyStore) GetConversationsForPrincipalFiltered(p0 context.Context, p1 string, p2 string, p3 store.ConversationFilter) ([]store.Conversation, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetConversationsForPrincipalFiltered(p0, p1, p2, p3)
}

func (r *ReadOnlyStore) GetDeactivatedDelegationEdgesForDelegate(p0 context.Context, p1 string, p2 string, p3 store.EdgeDeactivationCause, p4 string) ([]*store.DelegationEdge, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetDeactivatedDelegationEdgesForDelegate(p0, p1, p2, p3, p4)
}

func (r *ReadOnlyStore) GetDecision(p0 context.Context, p1 string) (*store.Decision, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetDecision(p0, p1)
}

func (r *ReadOnlyStore) GetDecisionAnswersByResponseMessageIDs(p0 context.Context, p1 []string) (map[string][]*store.DecisionAnswer, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetDecisionAnswersByResponseMessageIDs(p0, p1)
}

func (r *ReadOnlyStore) GetDecisionRowsByIDs(p0 context.Context, p1 []string) (map[string]*store.Decision, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetDecisionRowsByIDs(p0, p1)
}

func (r *ReadOnlyStore) GetDecisionsByMessageIDs(p0 context.Context, p1 []string) (map[string][]*store.Decision, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetDecisionsByMessageIDs(p0, p1)
}

func (r *ReadOnlyStore) GetDelegationAdoption(p0 context.Context, p1 string) (*store.DelegationAdoption, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetDelegationAdoption(p0, p1)
}

func (r *ReadOnlyStore) GetDelegationEdge(p0 context.Context, p1 string) (*store.DelegationEdge, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetDelegationEdge(p0, p1)
}

func (r *ReadOnlyStore) GetDelegationEdgesForDelegate(p0 context.Context, p1 string, p2 string) ([]*store.DelegationEdge, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetDelegationEdgesForDelegate(p0, p1, p2)
}

func (r *ReadOnlyStore) GetDelegationEdgesForDelegator(p0 context.Context, p1 string, p2 string) ([]*store.DelegationEdge, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetDelegationEdgesForDelegator(p0, p1, p2)
}

func (r *ReadOnlyStore) GetDirectParentGroupIDs(p0 context.Context, p1 string) ([]string, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetDirectParentGroupIDs(p0, p1)
}

func (r *ReadOnlyStore) GetEffectiveGroupMemberUserIDs(p0 context.Context, p1 string) ([]string, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetEffectiveGroupMemberUserIDs(p0, p1)
}

func (r *ReadOnlyStore) GetEffectiveGroups(p0 context.Context, p1 string) ([]string, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetEffectiveGroups(p0, p1)
}

func (r *ReadOnlyStore) GetEffectiveGroupsForAgent(p0 context.Context, p1 string) ([]string, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetEffectiveGroupsForAgent(p0, p1)
}

func (r *ReadOnlyStore) GetEffectiveGroupsForUsers(p0 context.Context, p1 []string) (map[string][]string, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetEffectiveGroupsForUsers(p0, p1)
}

func (r *ReadOnlyStore) GetEncryptionMigration(p0 context.Context, p1 string) (*store.EncryptionMigration, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetEncryptionMigration(p0, p1)
}

func (r *ReadOnlyStore) GetEncryptionPolicy(p0 context.Context) (*store.EncryptionPolicy, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetEncryptionPolicy(p0)
}

func (r *ReadOnlyStore) GetEntitlementBinding(p0 context.Context, p1 string) (*store.EntitlementBinding, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetEntitlementBinding(p0, p1)
}

func (r *ReadOnlyStore) GetEnvVar(p0 context.Context, p1 string, p2 string, p3 string) (*store.EnvVar, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetEnvVar(p0, p1, p2, p3)
}

func (r *ReadOnlyStore) GetExternalIdentitiesByUserID(p0 context.Context, p1 string) ([]*store.ExternalIdentityBinding, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetExternalIdentitiesByUserID(p0, p1)
}

func (r *ReadOnlyStore) GetExternalIdentity(p0 context.Context, p1 string, p2 string, p3 string) (*store.ExternalIdentityBinding, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetExternalIdentity(p0, p1, p2, p3)
}

func (r *ReadOnlyStore) GetFederatedUserByEmail(p0 context.Context, p1 string, p2 string) (*store.User, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetFederatedUserByEmail(p0, p1, p2)
}

func (r *ReadOnlyStore) GetFederatedUserBySubject(p0 context.Context, p1 string, p2 string) (*store.User, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetFederatedUserBySubject(p0, p1, p2)
}

func (r *ReadOnlyStore) GetFederationSubjectsByUserIDs(p0 context.Context, p1 []string) (map[string]string, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetFederationSubjectsByUserIDs(p0, p1)
}

func (r *ReadOnlyStore) GetGCPServiceAccount(p0 context.Context, p1 string) (*store.GCPServiceAccount, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetGCPServiceAccount(p0, p1)
}

func (r *ReadOnlyStore) GetGitHubInstallation(p0 context.Context, p1 int64) (*store.GitHubInstallation, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetGitHubInstallation(p0, p1)
}

func (r *ReadOnlyStore) GetGroup(p0 context.Context, p1 string) (*store.Group, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetGroup(p0, p1)
}

func (r *ReadOnlyStore) GetGroupByProjectID(p0 context.Context, p1 string) (*store.Group, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetGroupByProjectID(p0, p1)
}

func (r *ReadOnlyStore) GetGroupBySCIMExternalID(p0 context.Context, p1 string) (*store.Group, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetGroupBySCIMExternalID(p0, p1)
}

func (r *ReadOnlyStore) GetGroupBySlug(p0 context.Context, p1 string) (*store.Group, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetGroupBySlug(p0, p1)
}

func (r *ReadOnlyStore) GetGroupMembers(p0 context.Context, p1 string) ([]store.GroupMember, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetGroupMembers(p0, p1)
}

func (r *ReadOnlyStore) GetGroupMembership(p0 context.Context, p1 string, p2 string, p3 string) (*store.GroupMember, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetGroupMembership(p0, p1, p2, p3)
}

func (r *ReadOnlyStore) GetGroupsByIDs(p0 context.Context, p1 []string) ([]store.Group, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetGroupsByIDs(p0, p1)
}

func (r *ReadOnlyStore) GetHarnessConfig(p0 context.Context, p1 string) (*store.HarnessConfig, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetHarnessConfig(p0, p1)
}

func (r *ReadOnlyStore) GetHarnessConfigBySlug(p0 context.Context, p1 string, p2 string, p3 string) (*store.HarnessConfig, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetHarnessConfigBySlug(p0, p1, p2, p3)
}

func (r *ReadOnlyStore) GetHubPreStartHook(p0 context.Context, p1 string) (*store.ProjectPreStartHook, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetHubPreStartHook(p0, p1)
}

func (r *ReadOnlyStore) GetHubSetting(p0 context.Context, p1 string) (*store.HubSetting, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetHubSetting(p0, p1)
}

func (r *ReadOnlyStore) GetInstallationForRepository(p0 context.Context, p1 string) (*store.GitHubInstallation, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetInstallationForRepository(p0, p1)
}

func (r *ReadOnlyStore) GetInviteCode(p0 context.Context, p1 string) (*store.InviteCode, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetInviteCode(p0, p1)
}

func (r *ReadOnlyStore) GetInviteCodeByHash(p0 context.Context, p1 string) (*store.InviteCode, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetInviteCodeByHash(p0, p1)
}

func (r *ReadOnlyStore) GetInviteStats(p0 context.Context) (*store.InviteStats, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetInviteStats(p0)
}

func (r *ReadOnlyStore) GetJiraProjectBinding(p0 context.Context, p1 string, p2 string) (*store.JiraProjectBinding, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetJiraProjectBinding(p0, p1, p2)
}

func (r *ReadOnlyStore) GetJiraProjectLink(p0 context.Context, p1 string) (*store.JiraProjectLink, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetJiraProjectLink(p0, p1)
}

func (r *ReadOnlyStore) GetJiraServiceAccount(p0 context.Context, p1 string) (*store.JiraServiceAccount, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetJiraServiceAccount(p0, p1)
}

func (r *ReadOnlyStore) GetJiraServiceAccountByAccountID(p0 context.Context, p1 string) (*store.JiraServiceAccount, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetJiraServiceAccountByAccountID(p0, p1)
}

func (r *ReadOnlyStore) GetJiraServiceAccountByName(p0 context.Context, p1 string) (*store.JiraServiceAccount, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetJiraServiceAccountByName(p0, p1)
}

func (r *ReadOnlyStore) GetJoinToken(p0 context.Context, p1 string) (*store.BrokerJoinToken, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetJoinToken(p0, p1)
}

func (r *ReadOnlyStore) GetJoinTokenByBrokerID(p0 context.Context, p1 string) (*store.BrokerJoinToken, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetJoinTokenByBrokerID(p0, p1)
}

func (r *ReadOnlyStore) GetLastNotification(p0 context.Context, p1 string, p2 string) (*store.Notification, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetLastNotification(p0, p1, p2)
}

func (r *ReadOnlyStore) GetLastNotificationStatus(p0 context.Context, p1 string) (string, error) {
	if r == nil || r.inner == nil {
		return "", ErrReadOnly
	}
	return r.inner.GetLastNotificationStatus(p0, p1)
}

func (r *ReadOnlyStore) GetLatestProjectWorkspaceMigration(p0 context.Context, p1 string) (*store.ProjectWorkspaceMigration, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetLatestProjectWorkspaceMigration(p0, p1)
}

func (r *ReadOnlyStore) GetLegacyRuntimeBrokerByName(p0 context.Context, p1 string) (*store.RuntimeBroker, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetLegacyRuntimeBrokerByName(p0, p1)
}

func (r *ReadOnlyStore) GetLifecycleHook(p0 context.Context, p1 string) (*store.LifecycleHook, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetLifecycleHook(p0, p1)
}

func (r *ReadOnlyStore) GetLimitDefinition(p0 context.Context, p1 string) (*store.LimitDefinition, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetLimitDefinition(p0, p1)
}

func (r *ReadOnlyStore) GetLimitDefinitionByName(p0 context.Context, p1 string) (*store.LimitDefinition, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetLimitDefinitionByName(p0, p1)
}

func (r *ReadOnlyStore) GetMaintenanceOperation(p0 context.Context, p1 string) (*store.MaintenanceOperation, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetMaintenanceOperation(p0, p1)
}

func (r *ReadOnlyStore) GetMaintenanceRun(p0 context.Context, p1 string) (*store.MaintenanceOperationRun, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetMaintenanceRun(p0, p1)
}

func (r *ReadOnlyStore) GetMessage(p0 context.Context, p1 string) (*store.Message, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetMessage(p0, p1)
}

func (r *ReadOnlyStore) GetMessagePolicy(p0 context.Context, p1 string) (*store.MessagePolicy, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetMessagePolicy(p0, p1)
}

func (r *ReadOnlyStore) GetMessagePolicyByName(p0 context.Context, p1 string, p2 string) (*store.MessagePolicy, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetMessagePolicyByName(p0, p1, p2)
}

func (r *ReadOnlyStore) GetMessagesByIDs(p0 context.Context, p1 []string) (map[string]*store.Message, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetMessagesByIDs(p0, p1)
}

func (r *ReadOnlyStore) GetMeterHealth(p0 context.Context, p1 string, p2 string) ([]*store.MeterHealth, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetMeterHealth(p0, p1, p2)
}

func (r *ReadOnlyStore) GetNotification(p0 context.Context, p1 string) (*store.Notification, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetNotification(p0, p1)
}

func (r *ReadOnlyStore) GetNotificationSubscription(p0 context.Context, p1 string) (*store.NotificationSubscription, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetNotificationSubscription(p0, p1)
}

func (r *ReadOnlyStore) GetNotificationSubscriptions(p0 context.Context, p1 string) ([]store.NotificationSubscription, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetNotificationSubscriptions(p0, p1)
}

func (r *ReadOnlyStore) GetNotificationSubscriptionsByProject(p0 context.Context, p1 string) ([]store.NotificationSubscription, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetNotificationSubscriptionsByProject(p0, p1)
}

func (r *ReadOnlyStore) GetNotificationSubscriptionsByProjectScope(p0 context.Context, p1 string) ([]store.NotificationSubscription, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetNotificationSubscriptionsByProjectScope(p0, p1)
}

func (r *ReadOnlyStore) GetNotifications(p0 context.Context, p1 string, p2 string, p3 bool) ([]store.Notification, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetNotifications(p0, p1, p2, p3)
}

func (r *ReadOnlyStore) GetNotificationsByAgent(p0 context.Context, p1 string, p2 string, p3 string, p4 bool) ([]store.Notification, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetNotificationsByAgent(p0, p1, p2, p3, p4)
}

func (r *ReadOnlyStore) GetOpenUsageGroupChargingEpisode(p0 context.Context, p1 string) (*store.UsageGroupSeedEpisode, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetOpenUsageGroupChargingEpisode(p0, p1)
}

func (r *ReadOnlyStore) GetParentGroups(p0 context.Context, p1 string) ([]string, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetParentGroups(p0, p1)
}

func (r *ReadOnlyStore) GetPendingAgentReincarnation(p0 context.Context, p1 string) (*store.AgentReincarnation, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetPendingAgentReincarnation(p0, p1)
}

func (r *ReadOnlyStore) GetPendingSecret(p0 context.Context, p1 string) (*store.PendingSecret, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetPendingSecret(p0, p1)
}

func (r *ReadOnlyStore) GetPinnedHash(p0 context.Context, p1 string, p2 string) (string, error) {
	if r == nil || r.inner == nil {
		return "", ErrReadOnly
	}
	return r.inner.GetPinnedHash(p0, p1, p2)
}

func (r *ReadOnlyStore) GetPricingAlias(p0 context.Context, p1 string) (*store.PricingAlias, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetPricingAlias(p0, p1)
}

func (r *ReadOnlyStore) GetPricingConfigRevision(p0 context.Context) (int64, error) {
	if r == nil || r.inner == nil {
		return 0, ErrReadOnly
	}
	return r.inner.GetPricingConfigRevision(p0)
}

func (r *ReadOnlyStore) GetPricingOverride(p0 context.Context, p1 string) (*store.PricingOverride, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetPricingOverride(p0, p1)
}

func (r *ReadOnlyStore) GetProject(p0 context.Context, p1 string) (*store.Project, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetProject(p0, p1)
}

func (r *ReadOnlyStore) GetProjectAppBinding(p0 context.Context, p1 string) (*store.ProjectAppBinding, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetProjectAppBinding(p0, p1)
}

func (r *ReadOnlyStore) GetProjectBySlug(p0 context.Context, p1 string) (*store.Project, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetProjectBySlug(p0, p1)
}

func (r *ReadOnlyStore) GetProjectBySlugCaseInsensitive(p0 context.Context, p1 string) (*store.Project, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetProjectBySlugCaseInsensitive(p0, p1)
}

func (r *ReadOnlyStore) GetProjectForUpdate(_ context.Context, _ string) (*store.Project, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) GetProjectGitSSHKey(p0 context.Context, p1 string) (*store.ProjectGitSSHKey, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetProjectGitSSHKey(p0, p1)
}

func (r *ReadOnlyStore) GetProjectMembership(p0 context.Context, p1 string, p2 string) (*store.ProjectMembership, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetProjectMembership(p0, p1, p2)
}

func (r *ReadOnlyStore) GetProjectPreStartHook(p0 context.Context, p1 string, p2 string) (*store.ProjectPreStartHook, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetProjectPreStartHook(p0, p1, p2)
}

func (r *ReadOnlyStore) GetProjectProvider(p0 context.Context, p1 string, p2 string) (*store.ProjectProvider, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetProjectProvider(p0, p1, p2)
}

func (r *ReadOnlyStore) GetProjectProviders(p0 context.Context, p1 string) ([]store.ProjectProvider, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetProjectProviders(p0, p1)
}

func (r *ReadOnlyStore) GetProjectSyncState(p0 context.Context, p1 string, p2 string) (*store.ProjectSyncState, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetProjectSyncState(p0, p1, p2)
}

func (r *ReadOnlyStore) GetProjectSystemOneInstances(p0 context.Context, p1 string) ([]string, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetProjectSystemOneInstances(p0, p1)
}

func (r *ReadOnlyStore) GetProjectVisitorRule(p0 context.Context, p1 string) (*store.ProjectVisitorRule, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetProjectVisitorRule(p0, p1)
}

func (r *ReadOnlyStore) GetProjectWorkspaceMigration(p0 context.Context, p1 string) (*store.ProjectWorkspaceMigration, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetProjectWorkspaceMigration(p0, p1)
}

func (r *ReadOnlyStore) GetProjectsByGitRemote(p0 context.Context, p1 string) ([]*store.Project, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetProjectsByGitRemote(p0, p1)
}

func (r *ReadOnlyStore) GetReadinessStreak(p0 context.Context, p1 string) (*store.ReadinessStreak, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetReadinessStreak(p0, p1)
}

func (r *ReadOnlyStore) GetRecoveryObservations(p0 context.Context, p1 []string) (map[string]store.RecoveryObservationRecord, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetRecoveryObservations(p0, p1)
}

func (r *ReadOnlyStore) GetRoleBinding(p0 context.Context, p1 string) (*store.RoleBinding, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetRoleBinding(p0, p1)
}

func (r *ReadOnlyStore) GetRoleDefinition(p0 context.Context, p1 string) (*store.RoleDefinition, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetRoleDefinition(p0, p1)
}

func (r *ReadOnlyStore) GetRoleDefinitionByName(p0 context.Context, p1 string, p2 string) (*store.RoleDefinition, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetRoleDefinitionByName(p0, p1, p2)
}

func (r *ReadOnlyStore) GetRoleDefinitionsByIDs(p0 context.Context, p1 []string) (map[string]*store.RoleDefinition, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetRoleDefinitionsByIDs(p0, p1)
}

func (r *ReadOnlyStore) GetRuleProposal(p0 context.Context, p1 string) (*store.RuleProposal, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetRuleProposal(p0, p1)
}

func (r *ReadOnlyStore) GetRunAttribution(p0 context.Context, p1 string) (*store.RunAttribution, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetRunAttribution(p0, p1)
}

func (r *ReadOnlyStore) GetRunUsageSourceSummary(p0 context.Context, p1 string, p2 string) (store.RunUsageSourceSummary, error) {
	if r == nil || r.inner == nil {
		return store.RunUsageSourceSummary{}, ErrReadOnly
	}
	return r.inner.GetRunUsageSourceSummary(p0, p1, p2)
}

func (r *ReadOnlyStore) GetRuntimeBroker(p0 context.Context, p1 string) (*store.RuntimeBroker, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetRuntimeBroker(p0, p1)
}

func (r *ReadOnlyStore) GetRuntimeBrokerByName(p0 context.Context, p1 string) (*store.RuntimeBroker, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetRuntimeBrokerByName(p0, p1)
}

func (r *ReadOnlyStore) GetSCIMToken(p0 context.Context, p1 string) (*store.SCIMToken, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetSCIMToken(p0, p1)
}

func (r *ReadOnlyStore) GetSCIMTokenByHash(p0 context.Context, p1 string) (*store.SCIMToken, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetSCIMTokenByHash(p0, p1)
}

func (r *ReadOnlyStore) GetSchedule(p0 context.Context, p1 string) (*store.Schedule, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetSchedule(p0, p1)
}

func (r *ReadOnlyStore) GetScheduledEvent(p0 context.Context, p1 string) (*store.ScheduledEvent, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetScheduledEvent(p0, p1)
}

func (r *ReadOnlyStore) GetScheduledExecRun(p0 context.Context, p1 string) (*store.ScheduledExecRun, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetScheduledExecRun(p0, p1)
}

func (r *ReadOnlyStore) GetScheduledExecRunOutput(p0 context.Context, p1 string) ([]byte, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetScheduledExecRunOutput(p0, p1)
}

func (r *ReadOnlyStore) GetSecret(p0 context.Context, p1 string, p2 string, p3 string) (*store.Secret, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetSecret(p0, p1, p2, p3)
}

func (r *ReadOnlyStore) GetSecretRequest(p0 context.Context, p1 string) (*store.SecretRequest, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetSecretRequest(p0, p1)
}

func (r *ReadOnlyStore) GetSecretRequestsByIDs(p0 context.Context, p1 []string) (map[string]*store.SecretRequest, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetSecretRequestsByIDs(p0, p1)
}

func (r *ReadOnlyStore) GetSecretRequestsByMessageID(p0 context.Context, p1 string) ([]*store.SecretRequest, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetSecretRequestsByMessageID(p0, p1)
}

func (r *ReadOnlyStore) GetSecretValue(p0 context.Context, p1 string, p2 string, p3 string) (string, error) {
	if r == nil || r.inner == nil {
		return "", ErrReadOnly
	}
	return r.inner.GetSecretValue(p0, p1, p2, p3)
}

func (r *ReadOnlyStore) GetSkill(p0 context.Context, p1 string) (*store.Skill, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetSkill(p0, p1)
}

func (r *ReadOnlyStore) GetSkillBySlug(p0 context.Context, p1 string, p2 string, p3 string) (*store.Skill, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetSkillBySlug(p0, p1, p2, p3)
}

func (r *ReadOnlyStore) GetSkillRegistry(p0 context.Context, p1 string) (*store.SkillRegistry, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetSkillRegistry(p0, p1)
}

func (r *ReadOnlyStore) GetSkillRegistryByName(p0 context.Context, p1 string) (*store.SkillRegistry, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetSkillRegistryByName(p0, p1)
}

func (r *ReadOnlyStore) GetSkillVersion(p0 context.Context, p1 string) (*store.SkillVersion, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetSkillVersion(p0, p1)
}

func (r *ReadOnlyStore) GetSkillVersionByNumber(p0 context.Context, p1 string, p2 string) (*store.SkillVersion, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetSkillVersionByNumber(p0, p1, p2)
}

func (r *ReadOnlyStore) GetSubscriptionTemplate(p0 context.Context, p1 string) (*store.SubscriptionTemplate, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetSubscriptionTemplate(p0, p1)
}

func (r *ReadOnlyStore) GetSubscriptionsForSubscriber(p0 context.Context, p1 string, p2 string) ([]store.NotificationSubscription, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetSubscriptionsForSubscriber(p0, p1, p2)
}

func (r *ReadOnlyStore) GetSystemOneInstance(p0 context.Context, p1 string) (*store.SystemOneInstance, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetSystemOneInstance(p0, p1)
}

func (r *ReadOnlyStore) GetSystemOneInstanceByName(p0 context.Context, p1 string) (*store.SystemOneInstance, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetSystemOneInstanceByName(p0, p1)
}

func (r *ReadOnlyStore) GetTemplate(p0 context.Context, p1 string) (*store.Template, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetTemplate(p0, p1)
}

func (r *ReadOnlyStore) GetTemplateBySlug(p0 context.Context, p1 string, p2 string, p3 string) (*store.Template, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetTemplateBySlug(p0, p1, p2, p3)
}

func (r *ReadOnlyStore) GetTestIdentityDelegation(p0 context.Context, p1 string) (*store.TestIdentityDelegation, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetTestIdentityDelegation(p0, p1)
}

func (r *ReadOnlyStore) GetTestInfraBinding(p0 context.Context) (*store.TestInfraBinding, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetTestInfraBinding(p0)
}

func (r *ReadOnlyStore) GetThreadGroup(p0 context.Context, p1 string) (*store.ThreadGroup, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetThreadGroup(p0, p1)
}

func (r *ReadOnlyStore) GetThreadGroupIDForConversation(p0 context.Context, p1 string) (string, error) {
	if r == nil || r.inner == nil {
		return "", ErrReadOnly
	}
	return r.inner.GetThreadGroupIDForConversation(p0, p1)
}

func (r *ReadOnlyStore) GetTrajectorySegment(p0 context.Context, p1 string) (*store.TrajectorySegment, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetTrajectorySegment(p0, p1)
}

func (r *ReadOnlyStore) GetTrajectorySegmentByIdentity(p0 context.Context, p1 store.TrajectorySegmentIdentity) (*store.TrajectorySegment, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetTrajectorySegmentByIdentity(p0, p1)
}

func (r *ReadOnlyStore) GetTrajectorySegmentForGeneration(p0 context.Context, p1 string, p2 string, p3 string, p4 string, p5 int) (*store.TrajectorySegment, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetTrajectorySegmentForGeneration(p0, p1, p2, p3, p4, p5)
}

func (r *ReadOnlyStore) GetTrigger(p0 context.Context, p1 string) (*store.Trigger, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetTrigger(p0, p1)
}

func (r *ReadOnlyStore) GetTriggerByName(p0 context.Context, p1 string, p2 string) (*store.Trigger, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetTriggerByName(p0, p1, p2)
}

func (r *ReadOnlyStore) GetTriggerEvent(p0 context.Context, p1 string) (*store.TriggerEvent, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetTriggerEvent(p0, p1)
}

func (r *ReadOnlyStore) GetTriggerEventByBodySHA256(p0 context.Context, p1 string, p2 string, p3 string) (*store.TriggerEvent, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetTriggerEventByBodySHA256(p0, p1, p2, p3)
}

func (r *ReadOnlyStore) GetTriggerEventByDedupKey(p0 context.Context, p1 string, p2 string, p3 string) (*store.TriggerEvent, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetTriggerEventByDedupKey(p0, p1, p2, p3)
}

func (r *ReadOnlyStore) GetTriggerFire(p0 context.Context, p1 string) (*store.TriggerFire, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetTriggerFire(p0, p1)
}

func (r *ReadOnlyStore) GetUndispatchedAgentNotifications(p0 context.Context, p1 string) ([]store.Notification, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetUndispatchedAgentNotifications(p0, p1)
}

func (r *ReadOnlyStore) GetUploadSession(p0 context.Context, p1 string) (*store.UploadSession, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetUploadSession(p0, p1)
}

func (r *ReadOnlyStore) GetUsageAnalyticsExportState(p0 context.Context) (*store.UsageAnalyticsExportState, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetUsageAnalyticsExportState(p0)
}

func (r *ReadOnlyStore) GetUsageBudgetState(p0 context.Context, p1 store.UsageBudgetStateKey) (*store.UsageBudgetState, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetUsageBudgetState(p0, p1)
}

func (r *ReadOnlyStore) GetUsageBudgetStateByID(p0 context.Context, p1 string) (*store.UsageBudgetState, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetUsageBudgetStateByID(p0, p1)
}

func (r *ReadOnlyStore) GetUsageCloudLoggingForwarderState(p0 context.Context) (*store.UsageCloudLoggingForwarderState, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetUsageCloudLoggingForwarderState(p0)
}

func (r *ReadOnlyStore) GetUsageGroupSeedEpisode(p0 context.Context, p1 string) (*store.UsageGroupSeedEpisode, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetUsageGroupSeedEpisode(p0, p1)
}

func (r *ReadOnlyStore) GetUsageHourlyCoverageStart(p0 context.Context) (time.Time, bool, error) {
	if r == nil || r.inner == nil {
		return time.Time{}, false, ErrReadOnly
	}
	return r.inner.GetUsageHourlyCoverageStart(p0)
}

func (r *ReadOnlyStore) GetUsageRetentionState(p0 context.Context) (*store.UsageRetentionState, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetUsageRetentionState(p0)
}

func (r *ReadOnlyStore) GetUsageScopeCoverage(p0 context.Context, p1 store.UsageCoverageFilter) (*store.UsageScopeCoverage, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetUsageScopeCoverage(p0, p1)
}

func (r *ReadOnlyStore) GetUser(p0 context.Context, p1 string) (*store.User, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetUser(p0, p1)
}

func (r *ReadOnlyStore) GetUserAccessToken(p0 context.Context, p1 string) (*store.UserAccessToken, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetUserAccessToken(p0, p1)
}

func (r *ReadOnlyStore) GetUserAccessTokenByHash(p0 context.Context, p1 string) (*store.UserAccessToken, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetUserAccessTokenByHash(p0, p1)
}

func (r *ReadOnlyStore) GetUserByEmail(p0 context.Context, p1 string) (*store.User, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetUserByEmail(p0, p1)
}

func (r *ReadOnlyStore) GetUserBySCIMExternalID(p0 context.Context, p1 string) (*store.User, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetUserBySCIMExternalID(p0, p1)
}

func (r *ReadOnlyStore) GetUserDeletion(p0 context.Context, p1 string) (*store.UserDeletion, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetUserDeletion(p0, p1)
}

func (r *ReadOnlyStore) GetUserDeletionByUser(p0 context.Context, p1 string) (*store.UserDeletion, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetUserDeletionByUser(p0, p1)
}

func (r *ReadOnlyStore) GetUserExecContainer(p0 context.Context, p1 string) (*store.UserExecContainer, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetUserExecContainer(p0, p1)
}

func (r *ReadOnlyStore) GetUserGroups(p0 context.Context, p1 string) ([]store.GroupMember, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetUserGroups(p0, p1)
}

func (r *ReadOnlyStore) GetUserTerminalWorkspace(p0 context.Context, p1 string) (*store.UserTerminalWorkspace, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetUserTerminalWorkspace(p0, p1)
}

func (r *ReadOnlyStore) GetUsersByIDs(p0 context.Context, p1 []string) (map[string]*store.User, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetUsersByIDs(p0, p1)
}

func (r *ReadOnlyStore) GetWebhookEndpoint(p0 context.Context, p1 string) (*store.WebhookEndpoint, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetWebhookEndpoint(p0, p1)
}

func (r *ReadOnlyStore) GetWebhookEndpointByName(p0 context.Context, p1 string, p2 string) (*store.WebhookEndpoint, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.GetWebhookEndpointByName(p0, p1, p2)
}

func (r *ReadOnlyStore) HasActionRunOutput(p0 context.Context, p1 string) (bool, error) {
	if r == nil || r.inner == nil {
		return false, ErrReadOnly
	}
	return r.inner.HasActionRunOutput(p0, p1)
}

func (r *ReadOnlyStore) HasActionRunOutputs(p0 context.Context, p1 []string) (map[string]bool, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.HasActionRunOutputs(p0, p1)
}

func (r *ReadOnlyStore) HasActiveAgentHold(p0 context.Context, p1 string) (bool, error) {
	if r == nil || r.inner == nil {
		return false, ErrReadOnly
	}
	return r.inner.HasActiveAgentHold(p0, p1)
}

func (r *ReadOnlyStore) HasActiveProjectWorkspaceMigrations(p0 context.Context) (bool, error) {
	if r == nil || r.inner == nil {
		return false, ErrReadOnly
	}
	return r.inner.HasActiveProjectWorkspaceMigrations(p0)
}

func (r *ReadOnlyStore) HasActiveReservation(p0 context.Context, p1 string, p2 string) (bool, error) {
	if r == nil || r.inner == nil {
		return false, ErrReadOnly
	}
	return r.inner.HasActiveReservation(p0, p1, p2)
}

func (r *ReadOnlyStore) HasAgentCredentialForRun(p0 context.Context, p1 string, p2 string) (bool, error) {
	if r == nil || r.inner == nil {
		return false, ErrReadOnly
	}
	return r.inner.HasAgentCredentialForRun(p0, p1, p2)
}

func (r *ReadOnlyStore) HasAgentDeliveryHold(p0 context.Context, p1 string) (bool, error) {
	if r == nil || r.inner == nil {
		return false, ErrReadOnly
	}
	return r.inner.HasAgentDeliveryHold(p0, p1)
}

func (r *ReadOnlyStore) HasCompletedBrokerDispatchSince(p0 context.Context, p1 string, p2 string, p3 time.Time) (bool, error) {
	if r == nil || r.inner == nil {
		return false, ErrReadOnly
	}
	return r.inner.HasCompletedBrokerDispatchSince(p0, p1, p2, p3)
}

func (r *ReadOnlyStore) HasLiveTriggerFireForSubject(p0 context.Context, p1 string, p2 int, p3 string, p4 time.Time) (bool, error) {
	if r == nil || r.inner == nil {
		return false, ErrReadOnly
	}
	return r.inner.HasLiveTriggerFireForSubject(p0, p1, p2, p3, p4)
}

func (r *ReadOnlyStore) HasLiveTriggerFireForSubjectExcluding(p0 context.Context, p1 string, p2 int, p3 string, p4 string, p5 bool, p6 time.Time) (bool, error) {
	if r == nil || r.inner == nil {
		return false, ErrReadOnly
	}
	return r.inner.HasLiveTriggerFireForSubjectExcluding(p0, p1, p2, p3, p4, p5, p6)
}

func (r *ReadOnlyStore) HasOutstandingBrokerDispatch(p0 context.Context, p1 string, p2 string) (bool, error) {
	if r == nil || r.inner == nil {
		return false, ErrReadOnly
	}
	return r.inner.HasOutstandingBrokerDispatch(p0, p1, p2)
}

func (r *ReadOnlyStore) HasPendingDecisionIndexWork(p0 context.Context) (bool, error) {
	if r == nil || r.inner == nil {
		return false, ErrReadOnly
	}
	return r.inner.HasPendingDecisionIndexWork(p0)
}

func (r *ReadOnlyStore) HasPendingTriggerFiresForEvent(p0 context.Context, p1 string) (bool, error) {
	if r == nil || r.inner == nil {
		return false, ErrReadOnly
	}
	return r.inner.HasPendingTriggerFiresForEvent(p0, p1)
}

func (r *ReadOnlyStore) HasUsageEventsForRun(p0 context.Context, p1 string, p2 string) (bool, error) {
	if r == nil || r.inner == nil {
		return false, ErrReadOnly
	}
	return r.inner.HasUsageEventsForRun(p0, p1, p2)
}

func (r *ReadOnlyStore) HoldMessageAwaitingSession(_ context.Context, _ store.HoldMessageParams) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) IncrementInviteUseCount(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) IncrementSessionGeneration(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) IncrementSkillVersionDownloadCount(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) IndexDecisionFacetsAnswersPage(_ context.Context, _ string, _ int) (int, string, error) {
	return 0, "", ErrReadOnly
}

func (r *ReadOnlyStore) IndexDecisionFacetsDecisionsPage(_ context.Context, _ string, _ int) (int, string, error) {
	return 0, "", ErrReadOnly
}

func (r *ReadOnlyStore) IngestUsageBatch(_ context.Context, _ *store.UsageIngestBatchInput) (*store.UsageIngestBatchResult, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) InsertBrokerDispatch(_ context.Context, _ *store.BrokerDispatch) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) IsEmailAllowListed(p0 context.Context, p1 string) (bool, error) {
	if r == nil || r.inner == nil {
		return false, ErrReadOnly
	}
	return r.inner.IsEmailAllowListed(p0, p1)
}

func (r *ReadOnlyStore) IsProjectMember(p0 context.Context, p1 string, p2 string) (bool, error) {
	if r == nil || r.inner == nil {
		return false, ErrReadOnly
	}
	return r.inner.IsProjectMember(p0, p1, p2)
}

func (r *ReadOnlyStore) IsProjectVisitorExcluded(p0 context.Context, p1 string, p2 string) (bool, error) {
	if r == nil || r.inner == nil {
		return false, ErrReadOnly
	}
	return r.inner.IsProjectVisitorExcluded(p0, p1, p2)
}

func (r *ReadOnlyStore) IsUserInvitedOrActive(p0 context.Context, p1 string) (bool, error) {
	if r == nil || r.inner == nil {
		return false, ErrReadOnly
	}
	return r.inner.IsUserInvitedOrActive(p0, p1)
}

func (r *ReadOnlyStore) LatestCompletedAgentReincarnationAt(_ context.Context, _ string) (*time.Time, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) LatestCompletedAgentReincarnationsAt(_ context.Context, _ []string) (map[string]time.Time, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) LatestMessagesByConversationIDs(_ context.Context, _ []string, _ store.LatestMessageOptions) (map[string]*store.Message, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) LatestTrajectoryHarvest(_ context.Context, _ string, _ string) (*store.TrajectoryHarvest, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) LinkFederatedIdentity(_ context.Context, _ string, _ string, _ string, _ string) (*store.ExternalIdentityBinding, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) LinkPendingFederatedUser(_ context.Context, _ string, _ string, _ string, _ string) (*store.User, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) ListAbandonedIdleSuspendClaims(p0 context.Context, p1 time.Duration, p2 int) ([]store.Agent, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListAbandonedIdleSuspendClaims(p0, p1, p2)
}

func (r *ReadOnlyStore) ListAccessConstraints(p0 context.Context, p1 int, p2 int) ([]*store.AccessConstraint, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListAccessConstraints(p0, p1, p2)
}

func (r *ReadOnlyStore) ListAccessConstraintsFiltered(p0 context.Context, p1 store.AccessConstraintListOptions) ([]*store.AccessConstraint, string, int, error) {
	if r == nil || r.inner == nil {
		return nil, "", 0, ErrReadOnly
	}
	return r.inner.ListAccessConstraintsFiltered(p0, p1)
}

func (r *ReadOnlyStore) ListActiveAgentDelegatedCredentials(p0 context.Context, p1 []string, p2 time.Time) ([]*store.AgentDelegatedCredential, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListActiveAgentDelegatedCredentials(p0, p1, p2)
}

func (r *ReadOnlyStore) ListActiveAgentHolds(p0 context.Context, p1 string) ([]*store.AgentHold, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListActiveAgentHolds(p0, p1)
}

func (r *ReadOnlyStore) ListActiveAgentHoldsByProject(p0 context.Context, p1 string, p2 store.ListOptions) (*store.ListResult[store.AgentHold], error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListActiveAgentHoldsByProject(p0, p1, p2)
}

func (r *ReadOnlyStore) ListActiveProjectVisitorRules(p0 context.Context, p1 string, p2 string, p3 time.Time) ([]*store.ProjectVisitorRule, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListActiveProjectVisitorRules(p0, p1, p2, p3)
}

func (r *ReadOnlyStore) ListActiveReservations(p0 context.Context, p1 string, p2 string, p3 string) ([]*store.UsageReservation, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListActiveReservations(p0, p1, p2, p3)
}

func (r *ReadOnlyStore) ListActiveReservationsByScopeType(p0 context.Context, p1 string, p2 string) ([]*store.UsageReservation, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListActiveReservationsByScopeType(p0, p1, p2)
}

func (r *ReadOnlyStore) ListActiveZonePrefixedSchedules(p0 context.Context, p1 int, p2 []string) ([]store.Schedule, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListActiveZonePrefixedSchedules(p0, p1, p2)
}

func (r *ReadOnlyStore) ListAddressees(p0 context.Context, p1 string) ([]store.MessageAddressee, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListAddressees(p0, p1)
}

func (r *ReadOnlyStore) ListAgentCommandRequests(p0 context.Context, p1 *store.ListAgentCommandRequestsOptions) (*store.ListAgentCommandRequestsResult, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListAgentCommandRequests(p0, p1)
}

func (r *ReadOnlyStore) ListAgentDecisions(p0 context.Context, p1 string, p2 store.DecisionListState, p3 string, p4 string, p5 int) ([]*store.Decision, string, error) {
	if r == nil || r.inner == nil {
		return nil, "", ErrReadOnly
	}
	return r.inner.ListAgentDecisions(p0, p1, p2, p3, p4, p5)
}

func (r *ReadOnlyStore) ListAgentDelegationGrants(p0 context.Context, p1 store.AgentDelegationGrantFilter) ([]*store.AgentDelegationGrant, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListAgentDelegationGrants(p0, p1)
}

func (r *ReadOnlyStore) ListAgentDeliveryHoldAgentIDs(p0 context.Context) ([]string, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListAgentDeliveryHoldAgentIDs(p0)
}

func (r *ReadOnlyStore) ListAgentIdentityKeys(p0 context.Context, p1 string) ([]*store.AgentIdentityKey, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListAgentIdentityKeys(p0, p1)
}

func (r *ReadOnlyStore) ListAgentMembers(p0 context.Context, p1 store.AgentFilter, p2 string, p3 string, p4 int) ([]store.AgentMember, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListAgentMembers(p0, p1, p2, p3, p4)
}

func (r *ReadOnlyStore) ListAgentReincarnations(p0 context.Context, p1 string) ([]*store.AgentReincarnation, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListAgentReincarnations(p0, p1)
}

func (r *ReadOnlyStore) ListAgentReincarnationsPage(p0 context.Context, p1 string, p2 int) ([]*store.AgentReincarnation, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListAgentReincarnationsPage(p0, p1, p2)
}

func (r *ReadOnlyStore) ListAgentSecretRequests(p0 context.Context, p1 *store.ListAgentSecretRequestsOptions) (*store.ListAgentSecretRequestsResult, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListAgentSecretRequests(p0, p1)
}

func (r *ReadOnlyStore) ListAgentSessionMetricsByAgent(p0 context.Context, p1 string) ([]*store.AgentSessionMetrics, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListAgentSessionMetricsByAgent(p0, p1)
}

func (r *ReadOnlyStore) ListAgentSessionMetricsByProject(p0 context.Context, p1 string) ([]*store.AgentSessionMetrics, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListAgentSessionMetricsByProject(p0, p1)
}

func (r *ReadOnlyStore) ListAgents(p0 context.Context, p1 store.AgentFilter, p2 store.ListOptions) (*store.ListResult[store.Agent], error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListAgents(p0, p1, p2)
}

func (r *ReadOnlyStore) ListAgentsWithStaleNonTerminalReincarnationState(p0 context.Context, p1 time.Time) ([]*store.Agent, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListAgentsWithStaleNonTerminalReincarnationState(p0, p1)
}

func (r *ReadOnlyStore) ListAgentsWithStartClaim(p0 context.Context) ([]*store.Agent, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListAgentsWithStartClaim(p0)
}

func (r *ReadOnlyStore) ListAllDelegationEdgesForDelegate(p0 context.Context, p1 string, p2 string) ([]*store.DelegationEdge, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListAllDelegationEdgesForDelegate(p0, p1, p2)
}

func (r *ReadOnlyStore) ListAllJiraProjectBindings(p0 context.Context) ([]store.JiraProjectBinding, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListAllJiraProjectBindings(p0)
}

func (r *ReadOnlyStore) ListAllRoleBindings(p0 context.Context, p1 store.RoleBindingListOptions) ([]*store.RoleBinding, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListAllRoleBindings(p0, p1)
}

func (r *ReadOnlyStore) ListAllowListEntries(p0 context.Context, p1 store.ListOptions) (*store.ListResult[store.AllowListEntry], error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListAllowListEntries(p0, p1)
}

func (r *ReadOnlyStore) ListAllowListEntriesWithInvites(p0 context.Context, p1 store.ListOptions) (*store.ListResult[store.AllowListEntryWithInvite], error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListAllowListEntriesWithInvites(p0, p1)
}

func (r *ReadOnlyStore) ListAppSnapshots(p0 context.Context) ([]*store.AppSnapshot, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListAppSnapshots(p0)
}

func (r *ReadOnlyStore) ListBrokerTargetInventory(p0 context.Context, p1 string) ([]store.BrokerTargetInventory, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListBrokerTargetInventory(p0, p1)
}

func (r *ReadOnlyStore) ListChatTriggerBindings(p0 context.Context, p1 string) ([]store.ChatTriggerBinding, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListChatTriggerBindings(p0, p1)
}

func (r *ReadOnlyStore) ListCommandRunsPendingOutcomeDelivery(p0 context.Context, p1 time.Time, p2 time.Time, p3 int) ([]*store.CommandRun, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListCommandRunsPendingOutcomeDelivery(p0, p1, p2, p3)
}

func (r *ReadOnlyStore) ListCommittedTrajectoryRuns(p0 context.Context, p1 string, p2 string, p3 string, p4 int) ([]*store.TrajectoryRunAggregate, bool, error) {
	if r == nil || r.inner == nil {
		return nil, false, ErrReadOnly
	}
	return r.inner.ListCommittedTrajectoryRuns(p0, p1, p2, p3, p4)
}

func (r *ReadOnlyStore) ListCommittedTrajectorySegments(p0 context.Context, p1 store.TrajectorySegmentListFilter) ([]*store.TrajectorySegment, bool, error) {
	if r == nil || r.inner == nil {
		return nil, false, ErrReadOnly
	}
	return r.inner.ListCommittedTrajectorySegments(p0, p1)
}

func (r *ReadOnlyStore) ListConstraintHistory(p0 context.Context, p1 string) ([]*store.AccessConstraintHistory, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListConstraintHistory(p0, p1)
}

func (r *ReadOnlyStore) ListConstraintsForScope(p0 context.Context, p1 string, p2 string) ([]*store.AccessConstraint, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListConstraintsForScope(p0, p1, p2)
}

func (r *ReadOnlyStore) ListConversationFeed(p0 context.Context, p1 store.ConversationFeedQuery) (store.ConversationFeedPage, error) {
	if r == nil || r.inner == nil {
		return store.ConversationFeedPage{}, ErrReadOnly
	}
	return r.inner.ListConversationFeed(p0, p1)
}

func (r *ReadOnlyStore) ListConversations(p0 context.Context, p1 store.ConversationFilter, p2 store.ListOptions) (*store.ListResult[store.Conversation], error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListConversations(p0, p1, p2)
}

func (r *ReadOnlyStore) ListDecisionAnswers(p0 context.Context, p1 []string, p2 []string, p3 store.ProjectDecisionAnswerFilter, p4 string, p5 int) ([]*store.ProjectDecisionAnswerEntry, string, error) {
	if r == nil || r.inner == nil {
		return nil, "", ErrReadOnly
	}
	return r.inner.ListDecisionAnswers(p0, p1, p2, p3, p4, p5)
}

func (r *ReadOnlyStore) ListDecisionAnswersForProjects(p0 context.Context, p1 []string, p2 map[string][]string, p3 store.ProjectDecisionAnswerFilter, p4 string, p5 int) ([]*store.ProjectDecisionAnswerEntry, string, error) {
	if r == nil || r.inner == nil {
		return nil, "", ErrReadOnly
	}
	return r.inner.ListDecisionAnswersForProjects(p0, p1, p2, p3, p4, p5)
}

func (r *ReadOnlyStore) ListDecisionAnswersPerProject(p0 context.Context, p1 []string, p2 map[string][]string, p3 store.ProjectDecisionAnswerFilter, p4 int) (map[string][]*store.ProjectDecisionAnswerEntry, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListDecisionAnswersPerProject(p0, p1, p2, p3, p4)
}

func (r *ReadOnlyStore) ListDecisionFacets(p0 context.Context, p1 []string, p2 []string) ([]store.ProjectDecisionActor, []store.ProjectDecisionActor, []string, error) {
	if r == nil || r.inner == nil {
		return nil, nil, nil, ErrReadOnly
	}
	return r.inner.ListDecisionFacets(p0, p1, p2)
}

func (r *ReadOnlyStore) ListDelegationAdoptions(p0 context.Context, p1 store.DelegationAdoptionFilter) ([]*store.DelegationAdoption, int, error) {
	if r == nil || r.inner == nil {
		return nil, 0, ErrReadOnly
	}
	return r.inner.ListDelegationAdoptions(p0, p1)
}

func (r *ReadOnlyStore) ListDelegationDescendants(p0 context.Context, p1 store.DescendantQuery) (store.DescendantResult, error) {
	if r == nil || r.inner == nil {
		return store.DescendantResult{}, ErrReadOnly
	}
	return r.inner.ListDelegationDescendants(p0, p1)
}

func (r *ReadOnlyStore) ListDueSchedules(p0 context.Context, p1 time.Time) ([]store.Schedule, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListDueSchedules(p0, p1)
}

func (r *ReadOnlyStore) ListEmailDomains(p0 context.Context) ([]string, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListEmailDomains(p0)
}

func (r *ReadOnlyStore) ListEntitlementBindings(p0 context.Context, p1 string) ([]*store.EntitlementBinding, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListEntitlementBindings(p0, p1)
}

func (r *ReadOnlyStore) ListEntitlementBindingsForSubject(p0 context.Context, p1 string, p2 string) ([]*store.EntitlementBinding, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListEntitlementBindingsForSubject(p0, p1, p2)
}

func (r *ReadOnlyStore) ListEnvVars(p0 context.Context, p1 store.EnvVarFilter) ([]store.EnvVar, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListEnvVars(p0, p1)
}

func (r *ReadOnlyStore) ListExpiredCommandRuns(p0 context.Context, p1 time.Time, p2 int) ([]*store.CommandRun, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListExpiredCommandRuns(p0, p1, p2)
}

func (r *ReadOnlyStore) ListExpiredIdleSuspendClaims(p0 context.Context, p1 int) ([]store.Agent, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListExpiredIdleSuspendClaims(p0, p1)
}

func (r *ReadOnlyStore) ListExpiredProjectWorkspaceMigrations(p0 context.Context, p1 time.Time) ([]*store.ProjectWorkspaceMigration, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListExpiredProjectWorkspaceMigrations(p0, p1)
}

func (r *ReadOnlyStore) ListExpiredScheduledExecRuns(p0 context.Context, p1 time.Time, p2 int) ([]store.ScheduledExecRun, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListExpiredScheduledExecRuns(p0, p1, p2)
}

func (r *ReadOnlyStore) ListExpiredTestFixtureUsers(p0 context.Context, p1 store.ExpiredTestFixtureQuery) ([]store.User, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListExpiredTestFixtureUsers(p0, p1)
}

func (r *ReadOnlyStore) ListExpiredUploadSessions(p0 context.Context, p1 time.Time, p2 int) ([]*store.UploadSession, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListExpiredUploadSessions(p0, p1, p2)
}

func (r *ReadOnlyStore) ListFederatedWorkloads(p0 context.Context, p1 store.ListOptions) (*store.ListResult[store.FederatedWorkload], error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListFederatedWorkloads(p0, p1)
}

func (r *ReadOnlyStore) ListFiringScheduledEvents(p0 context.Context, p1 time.Time, p2 int) ([]store.ScheduledEvent, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListFiringScheduledEvents(p0, p1, p2)
}

func (r *ReadOnlyStore) ListFixtureRootedResources(p0 context.Context, p1 string, p2 int) (*store.FixtureRootedResources, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListFixtureRootedResources(p0, p1, p2)
}

func (r *ReadOnlyStore) ListFixtureRoots(p0 context.Context, p1 string, p2 string, p3 int) ([]store.FixtureProvenance, bool, error) {
	if r == nil || r.inner == nil {
		return nil, false, ErrReadOnly
	}
	return r.inner.ListFixtureRoots(p0, p1, p2, p3)
}

func (r *ReadOnlyStore) ListGCPServiceAccounts(p0 context.Context, p1 store.GCPServiceAccountFilter) ([]store.GCPServiceAccount, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListGCPServiceAccounts(p0, p1)
}

func (r *ReadOnlyStore) ListGitHubInstallations(p0 context.Context, p1 store.GitHubInstallationFilter) ([]store.GitHubInstallation, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListGitHubInstallations(p0, p1)
}

func (r *ReadOnlyStore) ListGroups(p0 context.Context, p1 store.GroupFilter, p2 store.ListOptions) (*store.ListResult[store.Group], error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListGroups(p0, p1, p2)
}

func (r *ReadOnlyStore) ListHarnessConfigs(p0 context.Context, p1 store.HarnessConfigFilter, p2 store.ListOptions) (*store.ListResult[store.HarnessConfig], error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListHarnessConfigs(p0, p1, p2)
}

func (r *ReadOnlyStore) ListHeldDeletionAgents(p0 context.Context, p1 time.Time, p2 *time.Time, p3 int) ([]store.Agent, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListHeldDeletionAgents(p0, p1, p2, p3)
}

func (r *ReadOnlyStore) ListHubInstances(p0 context.Context, p1 time.Duration) ([]store.HubInstance, time.Time, error) {
	if r == nil || r.inner == nil {
		return nil, time.Time{}, ErrReadOnly
	}
	return r.inner.ListHubInstances(p0, p1)
}

func (r *ReadOnlyStore) ListHubPreStartHooks(p0 context.Context) ([]*store.ProjectPreStartHook, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListHubPreStartHooks(p0)
}

func (r *ReadOnlyStore) ListHubSettings(p0 context.Context) ([]store.HubSetting, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListHubSettings(p0)
}

func (r *ReadOnlyStore) ListIdleSuspendCandidates(p0 context.Context, p1 time.Time, p2 time.Time, p3 time.Time, p4 time.Time, p5 *store.IdleSuspendCursor, p6 int, p7 bool) ([]store.Agent, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListIdleSuspendCandidates(p0, p1, p2, p3, p4, p5, p6, p7)
}

func (r *ReadOnlyStore) ListIncompleteUsageGroupSeedEpisodes(p0 context.Context) ([]*store.UsageGroupSeedEpisode, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListIncompleteUsageGroupSeedEpisodes(p0)
}

func (r *ReadOnlyStore) ListInviteCodes(p0 context.Context, p1 store.ListOptions) (*store.ListResult[store.InviteCode], error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListInviteCodes(p0, p1)
}

func (r *ReadOnlyStore) ListIssuanceStampedGrants(p0 context.Context, p1 string, p2 int) ([]store.IssuanceStampedGrant, bool, error) {
	if r == nil || r.inner == nil {
		return nil, false, ErrReadOnly
	}
	return r.inner.ListIssuanceStampedGrants(p0, p1, p2)
}

func (r *ReadOnlyStore) ListJiraProjectBindings(p0 context.Context, p1 string) ([]store.JiraProjectBinding, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListJiraProjectBindings(p0, p1)
}

func (r *ReadOnlyStore) ListJiraProjectBindingsByCloud(p0 context.Context, p1 string) ([]store.JiraProjectBinding, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListJiraProjectBindingsByCloud(p0, p1)
}

func (r *ReadOnlyStore) ListJiraProjectBindingsForJiraProject(p0 context.Context, p1 string, p2 string) ([]store.JiraProjectBinding, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListJiraProjectBindingsForJiraProject(p0, p1, p2)
}

func (r *ReadOnlyStore) ListJiraProjectLinks(p0 context.Context) ([]store.JiraProjectLink, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListJiraProjectLinks(p0)
}

func (r *ReadOnlyStore) ListJiraProjectLinksByASA(p0 context.Context, p1 string) ([]store.JiraProjectLink, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListJiraProjectLinksByASA(p0, p1)
}

func (r *ReadOnlyStore) ListJiraServiceAccounts(p0 context.Context) ([]store.JiraServiceAccount, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListJiraServiceAccounts(p0)
}

func (r *ReadOnlyStore) ListLifecycleHooks(p0 context.Context, p1 store.LifecycleHookFilter, p2 store.ListOptions) (*store.ListResult[store.LifecycleHook], error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListLifecycleHooks(p0, p1, p2)
}

func (r *ReadOnlyStore) ListLimitDefinitions(p0 context.Context) ([]*store.LimitDefinition, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListLimitDefinitions(p0)
}

func (r *ReadOnlyStore) ListMaintenanceOperations(p0 context.Context) ([]store.MaintenanceOperation, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListMaintenanceOperations(p0)
}

func (r *ReadOnlyStore) ListMaintenanceRuns(p0 context.Context, p1 string, p2 int) ([]store.MaintenanceOperationRun, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListMaintenanceRuns(p0, p1, p2)
}

func (r *ReadOnlyStore) ListMessagePolicies(p0 context.Context, p1 store.MessagePolicyFilter, p2 store.ListOptions) (*store.ListResult[store.MessagePolicy], error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListMessagePolicies(p0, p1, p2)
}

func (r *ReadOnlyStore) ListMessagePolicyDecisions(p0 context.Context, p1 store.MessagePolicyDecisionFilter, p2 store.ListOptions) (*store.ListResult[store.MessagePolicyDecision], error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListMessagePolicyDecisions(p0, p1, p2)
}

func (r *ReadOnlyStore) ListMessages(p0 context.Context, p1 store.MessageFilter, p2 store.ListOptions) (*store.ListResult[store.Message], error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListMessages(p0, p1, p2)
}

func (r *ReadOnlyStore) ListMeterHealthByAgent(p0 context.Context, p1 string) ([]*store.MeterHealth, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListMeterHealthByAgent(p0, p1)
}

func (r *ReadOnlyStore) ListMutationAudits(p0 context.Context, p1 store.MutationAuditFilter) ([]*store.MutationAuditRecord, int, error) {
	if r == nil || r.inner == nil {
		return nil, 0, ErrReadOnly
	}
	return r.inner.ListMutationAudits(p0, p1)
}

func (r *ReadOnlyStore) ListNeverSuspendAgents(p0 context.Context) ([]store.NeverSuspendAgentSummary, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListNeverSuspendAgents(p0)
}

func (r *ReadOnlyStore) ListOpenCommandRequests(p0 context.Context, p1 string, p2 time.Time, p3 int) ([]*store.CommandRequest, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListOpenCommandRequests(p0, p1, p2, p3)
}

func (r *ReadOnlyStore) ListOpenPrompts(p0 context.Context, p1 []string, p2 []string) ([]*store.ProjectDecisionPrompt, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListOpenPrompts(p0, p1, p2)
}

func (r *ReadOnlyStore) ListOpenSecretRequests(p0 context.Context, p1 []string, p2 string, p3 time.Time, p4 int) ([]*store.SecretRequest, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListOpenSecretRequests(p0, p1, p2, p3, p4)
}

func (r *ReadOnlyStore) ListOpenUsageBudgetStatesByLimit(p0 context.Context, p1 string, p2 time.Time, p3 string, p4 string, p5 int) ([]*store.UsageBudgetState, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListOpenUsageBudgetStatesByLimit(p0, p1, p2, p3, p4, p5)
}

func (r *ReadOnlyStore) ListOpenUsageBudgetStatesForUser(p0 context.Context, p1 string, p2 time.Time) ([]*store.UsageBudgetState, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListOpenUsageBudgetStatesForUser(p0, p1, p2)
}

func (r *ReadOnlyStore) ListOrphanChatTriggerBindingConversationIDs(p0 context.Context) ([]string, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListOrphanChatTriggerBindingConversationIDs(p0)
}

func (r *ReadOnlyStore) ListOrphanedBoundWebhookEndpoints(p0 context.Context, p1 int) ([]store.WebhookEndpoint, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListOrphanedBoundWebhookEndpoints(p0, p1)
}

func (r *ReadOnlyStore) ListParkedNotificationSubscribers(p0 context.Context, p1 []string) ([]store.Agent, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListParkedNotificationSubscribers(p0, p1)
}

func (r *ReadOnlyStore) ListParticipants(p0 context.Context, p1 string) ([]store.ConversationParticipant, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListParticipants(p0, p1)
}

func (r *ReadOnlyStore) ListPendingDispatch(p0 context.Context, p1 string) ([]store.BrokerDispatch, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListPendingDispatch(p0, p1)
}

func (r *ReadOnlyStore) ListPendingMessages(p0 context.Context, p1 string) ([]store.Message, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListPendingMessages(p0, p1)
}

func (r *ReadOnlyStore) ListPendingScheduledEvents(p0 context.Context) ([]store.ScheduledEvent, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListPendingScheduledEvents(p0)
}

func (r *ReadOnlyStore) ListPendingSecretScopeIDs(p0 context.Context, p1 string) ([]string, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListPendingSecretScopeIDs(p0, p1)
}

func (r *ReadOnlyStore) ListPendingSecretsByOwner(p0 context.Context, p1 string, p2 string) ([]store.PendingSecret, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListPendingSecretsByOwner(p0, p1, p2)
}

func (r *ReadOnlyStore) ListPinnedHashes(p0 context.Context, p1 string) (map[string]string, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListPinnedHashes(p0, p1)
}

func (r *ReadOnlyStore) ListPricingAliases(p0 context.Context) ([]*store.PricingAlias, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListPricingAliases(p0)
}

func (r *ReadOnlyStore) ListPricingOverrides(p0 context.Context) ([]*store.PricingOverride, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListPricingOverrides(p0)
}

func (r *ReadOnlyStore) ListProgenyEnvVars(p0 context.Context, p1 []string) ([]store.EnvVar, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListProgenyEnvVars(p0, p1)
}

func (r *ReadOnlyStore) ListProgenySecrets(p0 context.Context, p1 []string) ([]store.Secret, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListProgenySecrets(p0, p1)
}

func (r *ReadOnlyStore) ListProgenySkillInjections(p0 context.Context, p1 []string) ([]store.SkillInjection, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListProgenySkillInjections(p0, p1)
}

func (r *ReadOnlyStore) ListProjectAppBindings(p0 context.Context) ([]*store.ProjectAppBinding, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListProjectAppBindings(p0)
}

func (r *ReadOnlyStore) ListProjectDecisionAgents(p0 context.Context, p1 string) ([]store.ProjectDecisionActor, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListProjectDecisionAgents(p0, p1)
}

func (r *ReadOnlyStore) ListProjectDecisionAgentsForProjects(p0 context.Context, p1 []string) (map[string][]store.ProjectDecisionActor, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListProjectDecisionAgentsForProjects(p0, p1)
}

func (r *ReadOnlyStore) ListProjectMembers(p0 context.Context, p1 string) ([]*store.ProjectMembership, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListProjectMembers(p0, p1)
}

func (r *ReadOnlyStore) ListProjectPreStartHooks(p0 context.Context, p1 string) ([]*store.ProjectPreStartHook, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListProjectPreStartHooks(p0, p1)
}

func (r *ReadOnlyStore) ListProjectSummaries(p0 context.Context, p1 store.ProjectFilter, p2 store.ListOptions) (*store.ListResult[store.Project], error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListProjectSummaries(p0, p1, p2)
}

func (r *ReadOnlyStore) ListProjectSyncStates(p0 context.Context, p1 string) ([]store.ProjectSyncState, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListProjectSyncStates(p0, p1)
}

func (r *ReadOnlyStore) ListProjectVisitorRules(p0 context.Context, p1 string) ([]*store.ProjectVisitorRule, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListProjectVisitorRules(p0, p1)
}

func (r *ReadOnlyStore) ListProjects(p0 context.Context, p1 store.ProjectFilter, p2 store.ListOptions) (*store.ListResult[store.Project], error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListProjects(p0, p1, p2)
}

func (r *ReadOnlyStore) ListReadinessStreaks(p0 context.Context, p1 int, p2 int) ([]store.ReadinessStreak, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListReadinessStreaks(p0, p1, p2)
}

func (r *ReadOnlyStore) ListResolvedCommandRequests(p0 context.Context, p1 store.CommandRequestHistoryQuery) ([]*store.CommandRequest, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListResolvedCommandRequests(p0, p1)
}

func (r *ReadOnlyStore) ListResolvedSecretRequests(p0 context.Context, p1 store.SecretRequestHistoryQuery) ([]*store.SecretRequest, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListResolvedSecretRequests(p0, p1)
}

func (r *ReadOnlyStore) ListRoleBindingsForPrincipal(p0 context.Context, p1 string, p2 string) ([]*store.RoleBinding, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListRoleBindingsForPrincipal(p0, p1, p2)
}

func (r *ReadOnlyStore) ListRoleBindingsForPrincipals(p0 context.Context, p1 []store.PrincipalRef, p2 []string, p3 []string) ([]*store.RoleBinding, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListRoleBindingsForPrincipals(p0, p1, p2, p3)
}

func (r *ReadOnlyStore) ListRoleBindingsForScope(p0 context.Context, p1 string, p2 string) ([]*store.RoleBinding, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListRoleBindingsForScope(p0, p1, p2)
}

func (r *ReadOnlyStore) ListRoleDefinitions(p0 context.Context) ([]*store.RoleDefinition, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListRoleDefinitions(p0)
}

func (r *ReadOnlyStore) ListRuleProposals(p0 context.Context, p1 store.RuleProposalFilter, p2 store.ListOptions) (*store.ListResult[store.RuleProposal], error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListRuleProposals(p0, p1, p2)
}

func (r *ReadOnlyStore) ListRunAttributionsByAgent(p0 context.Context, p1 string, p2 int) ([]*store.RunAttribution, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListRunAttributionsByAgent(p0, p1, p2)
}

func (r *ReadOnlyStore) ListRuntimeBrokers(p0 context.Context, p1 store.RuntimeBrokerFilter, p2 store.ListOptions) (*store.ListResult[store.RuntimeBroker], error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListRuntimeBrokers(p0, p1, p2)
}

func (r *ReadOnlyStore) ListRuntimeOrphans(p0 context.Context, p1 store.RuntimeOrphanFilter) ([]store.RuntimeOrphan, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListRuntimeOrphans(p0, p1)
}

func (r *ReadOnlyStore) ListSCIMTokens(p0 context.Context, p1 bool, p2 store.ListOptions) (*store.ListResult[store.SCIMToken], error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListSCIMTokens(p0, p1, p2)
}

func (r *ReadOnlyStore) ListScheduledEvents(p0 context.Context, p1 store.ScheduledEventFilter, p2 store.ListOptions) (*store.ListResult[store.ScheduledEvent], error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListScheduledEvents(p0, p1, p2)
}

func (r *ReadOnlyStore) ListScheduledExecRunsByEvent(p0 context.Context, p1 []string) (map[string]store.ScheduledExecRun, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListScheduledExecRunsByEvent(p0, p1)
}

func (r *ReadOnlyStore) ListScheduledExecRunsByFire(p0 context.Context, p1 []string) (map[string]store.ScheduledExecRun, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListScheduledExecRunsByFire(p0, p1)
}

func (r *ReadOnlyStore) ListSchedules(p0 context.Context, p1 store.ScheduleFilter, p2 store.ListOptions) (*store.ListResult[store.Schedule], error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListSchedules(p0, p1, p2)
}

func (r *ReadOnlyStore) ListSecrets(p0 context.Context, p1 store.SecretFilter) ([]store.Secret, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListSecrets(p0, p1)
}

func (r *ReadOnlyStore) ListSkillInjections(p0 context.Context, p1 string, p2 string) ([]store.SkillInjection, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListSkillInjections(p0, p1, p2)
}

func (r *ReadOnlyStore) ListSkillRegistries(p0 context.Context, p1 store.ListOptions) (*store.ListResult[store.SkillRegistry], error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListSkillRegistries(p0, p1)
}

func (r *ReadOnlyStore) ListSkillVersions(p0 context.Context, p1 string, p2 store.SkillVersionFilter, p3 store.ListOptions) (*store.ListResult[store.SkillVersion], error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListSkillVersions(p0, p1, p2, p3)
}

func (r *ReadOnlyStore) ListSkills(p0 context.Context, p1 store.SkillFilter, p2 store.ListOptions) (*store.ListResult[store.Skill], error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListSkills(p0, p1, p2)
}

func (r *ReadOnlyStore) ListSoftDeletedAgentsBefore(p0 context.Context, p1 time.Time, p2 string, p3 int) ([]*store.Agent, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListSoftDeletedAgentsBefore(p0, p1, p2, p3)
}

func (r *ReadOnlyStore) ListStaleNonTerminalAgentReincarnations(p0 context.Context, p1 time.Time) ([]*store.AgentReincarnation, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListStaleNonTerminalAgentReincarnations(p0, p1)
}

func (r *ReadOnlyStore) ListStuckPendingMessageIDs(p0 context.Context, p1 time.Time, p2 int) ([]string, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListStuckPendingMessageIDs(p0, p1, p2)
}

func (r *ReadOnlyStore) ListSubscriptionTemplates(p0 context.Context, p1 string) ([]store.SubscriptionTemplate, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListSubscriptionTemplates(p0, p1)
}

func (r *ReadOnlyStore) ListSystemOneInstanceProjects(p0 context.Context, p1 string) ([]store.SystemOneInstanceProjectRef, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListSystemOneInstanceProjects(p0, p1)
}

func (r *ReadOnlyStore) ListSystemOneInstances(p0 context.Context, p1 store.SystemOneInstanceFilter, p2 store.ListOptions) (*store.ListResult[store.SystemOneInstance], error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListSystemOneInstances(p0, p1, p2)
}

func (r *ReadOnlyStore) ListTemplates(p0 context.Context, p1 store.TemplateFilter, p2 store.ListOptions) (*store.ListResult[store.Template], error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListTemplates(p0, p1, p2)
}

func (r *ReadOnlyStore) ListTestAdminUsers(p0 context.Context) ([]store.User, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListTestAdminUsers(p0)
}

func (r *ReadOnlyStore) ListTestFixtureUsers(p0 context.Context, p1 string, p2 time.Time, p3 int) ([]store.User, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListTestFixtureUsers(p0, p1, p2, p3)
}

func (r *ReadOnlyStore) ListTestFixtureUsersByDelegation(p0 context.Context, p1 string, p2 time.Time, p3 int) ([]store.User, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListTestFixtureUsersByDelegation(p0, p1, p2, p3)
}

func (r *ReadOnlyStore) ListTestIdentityDelegations(p0 context.Context, p1 string, p2 int) ([]store.TestIdentityDelegation, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListTestIdentityDelegations(p0, p1, p2)
}

func (r *ReadOnlyStore) ListThreadGroups(p0 context.Context, p1 string) ([]store.ThreadGroup, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListThreadGroups(p0, p1)
}

func (r *ReadOnlyStore) ListTrajectorySegmentsForManifestRepair(p0 context.Context, p1 string, p2 int) ([]*store.TrajectorySegment, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListTrajectorySegmentsForManifestRepair(p0, p1, p2)
}

func (r *ReadOnlyStore) ListTriggerEvents(p0 context.Context, p1 store.TriggerEventFilter, p2 store.ListOptions) (*store.ListResult[store.TriggerEvent], error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListTriggerEvents(p0, p1, p2)
}

func (r *ReadOnlyStore) ListTriggerFires(p0 context.Context, p1 store.TriggerFireFilter, p2 store.ListOptions) (*store.ListResult[store.TriggerFire], error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListTriggerFires(p0, p1, p2)
}

func (r *ReadOnlyStore) ListTriggers(p0 context.Context, p1 store.TriggerFilter, p2 store.ListOptions) (*store.ListResult[store.Trigger], error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListTriggers(p0, p1, p2)
}

func (r *ReadOnlyStore) ListUnadmittedScheduledEvents(p0 context.Context, p1 string, p2 time.Time, p3 int) ([]store.ScheduledEvent, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListUnadmittedScheduledEvents(p0, p1, p2, p3)
}

func (r *ReadOnlyStore) ListUsageBudgetStatesForScope(p0 context.Context, p1 string, p2 string, p3 string, p4 time.Time) ([]*store.UsageBudgetState, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListUsageBudgetStatesForScope(p0, p1, p2, p3, p4)
}

func (r *ReadOnlyStore) ListUsageEventsForExport(p0 context.Context, p1 *store.UsageExportCursor, p2 time.Time, p3 int) ([]*store.UsageEvent, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListUsageEventsForExport(p0, p1, p2, p3)
}

func (r *ReadOnlyStore) ListUsageGroupSeedEpisodesOverlapping(p0 context.Context, p1 string, p2 time.Time, p3 time.Time) ([]*store.UsageGroupSeedEpisode, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListUsageGroupSeedEpisodesOverlapping(p0, p1, p2, p3)
}

func (r *ReadOnlyStore) ListUsageRollupsDailyByAgent(p0 context.Context, p1 string, p2 time.Time, p3 time.Time) ([]*store.UsageRollupDaily, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListUsageRollupsDailyByAgent(p0, p1, p2, p3)
}

func (r *ReadOnlyStore) ListUserAccessTokens(p0 context.Context, p1 string) ([]store.UserAccessToken, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListUserAccessTokens(p0, p1)
}

func (r *ReadOnlyStore) ListUserDeletionAgents(p0 context.Context, p1 string) ([]store.UserDeletionAgent, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListUserDeletionAgents(p0, p1)
}

func (r *ReadOnlyStore) ListUserDeletionAgentsForAgent(p0 context.Context, p1 string) ([]store.UserDeletionAgent, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListUserDeletionAgentsForAgent(p0, p1)
}

func (r *ReadOnlyStore) ListUserDeletionsByState(p0 context.Context, p1 string, p2 int) ([]store.UserDeletion, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListUserDeletionsByState(p0, p1, p2)
}

func (r *ReadOnlyStore) ListUsers(p0 context.Context, p1 store.UserFilter, p2 store.ListOptions) (*store.ListResult[store.User], error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListUsers(p0, p1, p2)
}

func (r *ReadOnlyStore) ListVisitorRoleBindings(p0 context.Context, p1 string) ([]*store.RoleBinding, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListVisitorRoleBindings(p0, p1)
}

func (r *ReadOnlyStore) ListWaitingFiresForTarget(p0 context.Context, p1 string, p2 int) ([]string, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListWaitingFiresForTarget(p0, p1, p2)
}

func (r *ReadOnlyStore) ListWebhookEndpoints(p0 context.Context, p1 store.WebhookEndpointFilter, p2 store.ListOptions) (*store.ListResult[store.WebhookEndpoint], error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ListWebhookEndpoints(p0, p1, p2)
}

func (r *ReadOnlyStore) LockAgentDelegationGrant(_ context.Context, _ string) (*store.AgentDelegationGrant, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) LockAgentDelegationIssuer(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) LockAgentRows(_ context.Context, _ []string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) LockGroupRow(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) LockInvitedHubRoleGuard(_ context.Context) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) LockPricingConfig(_ context.Context) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) LockProjectAgents(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) LockProjectForMembership(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) LockRoleDefinitionForAdminGuard(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) LockTestFixtureIssuance(_ context.Context) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) LockTriggerQuota(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) LockUserForTokens(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) LockUserRow(_ context.Context, _ string, _ bool) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) MarkAgentContainerMissing(_ context.Context, _ string, _ string, _ time.Time, _ string, _ string) (*store.Agent, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) MarkAgentContainerMissingIfUnchanged(_ context.Context, _ string, _ string, _ time.Time, _ store.ContainerMissingPrecondition, _ string) (*store.Agent, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) MarkAgentDelegationGrantExchanged(_ context.Context, _ string, _ time.Time) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) MarkAgentDelivery(_ context.Context, _ string) (*store.Agent, bool, error) {
	return nil, false, ErrReadOnly
}

func (r *ReadOnlyStore) MarkAllMessagesRead(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) MarkBrokerOffline(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) MarkHubInstanceStopped(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) MarkLaunchAccepted(_ context.Context, _ string, _ string, _ string) (store.Agent, error) {
	return store.Agent{}, ErrReadOnly
}

func (r *ReadOnlyStore) MarkMaintenanceRunRestarting(_ context.Context, _ *store.MaintenanceOperationRun, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) MarkMessageDelivered(_ context.Context, _ string, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) MarkMessageDispatched(_ context.Context, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) MarkMessageFailed(_ context.Context, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) MarkMessageRead(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) MarkMessageUnconfirmed(_ context.Context, _ string, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) MarkNotificationDispatched(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) MarkProjectGitHubExtraReposRemoved(_ context.Context, _ string, _ []string, _ time.Time) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) MarkScheduledExecRunRunning(_ context.Context, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) MarkStaleAgentsOffline(_ context.Context, _ time.Time) ([]store.Agent, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) MarkStaleBrokersOffline(_ context.Context, _ time.Time) ([]string, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) MarkStalledAgents(_ context.Context, _ store.StallCutoffs, _ time.Time) ([]store.Agent, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) MarkStartUnconfirmed(_ context.Context, _ string, _ string, _ string, _ time.Duration) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) MarkTrajectorySegmentManifestState(_ context.Context, _ string, _ string, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) MarkTriggerEventFailed(_ context.Context, _ string, _ time.Time, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) MarkTriggerEventProcessed(_ context.Context, _ string, _ time.Time, _ int, _ int) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) MarkUserDeleting(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) MessageConversationSeq(_ context.Context, _ string, _ string) (int64, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) Migrate(_ context.Context) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) MutateJiraProjectLink(_ context.Context, _ string, _ store.JiraProjectLinkMutation) (*store.JiraProjectLinkMutationResult, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) NextAvailableSlug(_ context.Context, _ string) (string, error) {
	return "", ErrReadOnly
}

func (r *ReadOnlyStore) OldestUnexportedUsageEventReceivedAt(_ context.Context, _ *store.UsageExportCursor) (*time.Time, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) OpenUsageGroupChargingEpisode(_ context.Context, _ string, _ time.Time) (*store.UsageGroupSeedEpisode, bool, error) {
	return nil, false, ErrReadOnly
}

func (r *ReadOnlyStore) ParkTriggerFireWaiting(_ context.Context, _ string, _ string, _ string, _ string, _ time.Time, _ int, _ int) (bool, bool, error) {
	return false, false, ErrReadOnly
}

func (r *ReadOnlyStore) PendingSecretValueRefsInUse(_ context.Context, _ []string) (map[string]bool, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) PinSkillHash(_ context.Context, _ string, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) Ping(p0 context.Context) error {
	if r == nil || r.inner == nil {
		return ErrReadOnly
	}
	return r.inner.Ping(p0)
}

func (r *ReadOnlyStore) PrepareOrHoldMessage(_ context.Context, _ string, _ string, _ int, _ store.HoldQueueMode) (store.PrepareOrHoldResult, error) {
	return store.PrepareOrHoldResult{}, ErrReadOnly
}

func (r *ReadOnlyStore) PrepareTrajectorySegment(_ context.Context, _ *store.TrajectorySegment) (*store.TrajectorySegment, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) ProjectsWithDecisions(p0 context.Context, p1 []string) ([]string, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ProjectsWithDecisions(p0, p1)
}

func (r *ReadOnlyStore) ProjectsWithTriggersBySourceKind(p0 context.Context, p1 []string, p2 string) (map[string]bool, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ProjectsWithTriggersBySourceKind(p0, p1, p2)
}

func (r *ReadOnlyStore) ProjectsWithUnsettledDecisions(p0 context.Context, p1 []string) (map[string]bool, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.ProjectsWithUnsettledDecisions(p0, p1)
}

func (r *ReadOnlyStore) PruneHubInstances(_ context.Context, _ time.Duration) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) PurgeAgentDelegatedCredentials(_ context.Context, _ time.Time) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) PurgeDeletedAgents(_ context.Context, _ time.Time) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) PurgeDeletedAgentsByID(_ context.Context, _ []string, _ time.Time) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) PurgeExpiredAgentCredentials(_ context.Context, _ time.Time) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) PurgeExpiredRotatedWebhookSecrets(_ context.Context, _ time.Time, _ time.Duration) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) PurgeOldActionRunOutputs(_ context.Context, _ time.Time) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) PurgeOldScheduledEvents(_ context.Context, _ time.Time) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) PurgeOldTriggerHistory(_ context.Context, _ time.Time) (int, int, error) {
	return 0, 0, ErrReadOnly
}

func (r *ReadOnlyStore) PurgeOldTriggerHistoryWithPayloadRefs(_ context.Context, _ time.Time) (int, int, []string, error) {
	return 0, 0, nil, ErrReadOnly
}

func (r *ReadOnlyStore) PurgeOldTriggerSubjectClaims(_ context.Context, _ time.Time) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) PurgeOrphanedNotifications(_ context.Context) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) PurgeSkill(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) PutAgentSuspendScreen(_ context.Context, _ *store.AgentSuspendScreen) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) PutBrokerSettings(_ context.Context, _ string, _ store.BrokerSettings, _ int64, _ string) (*store.BrokerSettingsRecord, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) PutUserExecContainer(_ context.Context, _ string, _ string) (*store.UserExecContainer, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) PutUserTerminalWorkspace(_ context.Context, _ string, _ []string, _ string) (*store.UserTerminalWorkspace, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) QueryGroupMemberUsageBreakdown(_ context.Context, _ string, _ string, _ []*store.UsageGroupSeedEpisode, _ time.Time, _ time.Time) ([]store.UsageGroupMemberBreakdown, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) QueryUsageRollups(_ context.Context, _ store.UsageRollupQuery) (*store.UsageRollupQueryResult, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) ReactivateAgentServiceAccountAssignments(_ context.Context, _ string, _ store.EdgeDeactivationCause, _ string) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) ReactivateDelegationEdge(_ context.Context, _ string, _ store.EdgeDeactivationCause) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) ReactivateDelegationEdgesForDelegate(_ context.Context, _ string, _ string, _ store.EdgeDeactivationCause, _ string) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) ReapExpiredPendingDispatch(_ context.Context, _ time.Time) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) ReapExpiredTriggerFires(_ context.Context, _ time.Time, _ int) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) ReapExpiredTriggerFiresWithOptions(_ context.Context, _ time.Time, _ int, _ store.ReapTriggerFiresOptions) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) ReapStaleBrokerAffinity(_ context.Context, _ time.Time) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) ReapStuckDispatch(_ context.Context, _ time.Time, _ int) (int, int, error) {
	return 0, 0, ErrReadOnly
}

func (r *ReadOnlyStore) ReassignAgentsToBroker(_ context.Context, _ []*store.Agent, _ string) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) ReassignProjectBroker(_ context.Context, _ string, _ string) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) RebindHeldMessagesLaunch(_ context.Context, _ string, _ string, _ string) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) ReconcileDecisionFacets(_ context.Context) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) ReconcileOrphanedPendingTriggerEvents(_ context.Context, _ string, _ time.Time, _ time.Time, _ string, _ int) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) ReconcileTrajectorySegmentToManifest(_ context.Context, _ string, _ store.TrajectorySegmentCommitExpectation, _ store.TrajectorySegmentManifestReconcile) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) RecordAnswer(_ context.Context, _ *store.RecordAnswerInput) (*store.DecisionAnswer, bool, error) {
	return nil, false, ErrReadOnly
}

func (r *ReadOnlyStore) RecordAnswerSet(_ context.Context, _ *store.RecordAnswerSetInput) (*store.AnswerSetResult, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) RecordBrokerReportedRuns(_ context.Context, _ string, _ []store.BrokerReportedRun, _ time.Time, _ time.Time) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) RecordCommandRunOutcomeMessage(_ context.Context, _ string, _ string, _ time.Time) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) RecordInterpretedAnswers(_ context.Context, _ *store.RecordInterpretedInput) (*store.AnswerSetResult, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) RecordNFSOrphans(_ context.Context, _ []store.RuntimeOrphan, _ time.Time, _ bool) ([]store.RuntimeOrphan, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) RecordNotReady(_ context.Context, _ string, _ string, _ string, _ string, _ time.Time) (store.ReadinessStreak, error) {
	return store.ReadinessStreak{}, ErrReadOnly
}

func (r *ReadOnlyStore) RecordNotificationDispatchAttempt(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) RecordRecoveryObservations(_ context.Context, _ string, _ []string, _ []store.RecoveryObservation) (time.Time, error) {
	return time.Time{}, ErrReadOnly
}

func (r *ReadOnlyStore) RecordRuntimeBrokerHostObservation(_ context.Context, _ string, _ store.HostIdentityObservation) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) RecordRuntimeOrphans(_ context.Context, _ string, _ []string, _ []store.RuntimeOrphan, _ time.Time, _ int) ([]store.RuntimeOrphan, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) RecordScheduleRun(_ context.Context, _ string, _ time.Time, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) RecordTriggerFire(_ context.Context, _ string, _ time.Time, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) RecordTriggerFireHistory(_ context.Context, _ string, _ int, _ int, _ bool) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) RecordTriggerFireRateDecision(_ context.Context, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) RecoverStaleSecretRequestClaims(_ context.Context, _ time.Time, _ time.Time, _ int) ([]*store.SecretRequest, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) RefreshRuntimeBrokerState(_ context.Context, _ string, _ func(broker *store.RuntimeBroker) (changed bool)) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) ReholdClaimedMessage(_ context.Context, _ string, _ string, _ int) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) ReleaseAgentRedriveLease(_ context.Context, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) ReleaseAgentStart(_ context.Context, _ string, _ string, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) ReleaseAndMarkBrokerOffline(_ context.Context, _ string, _ string, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) ReleaseReservation(_ context.Context, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) ReleaseReservationByID(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) ReleaseReservationIfAgent(_ context.Context, _ string, _ string, _ store.AgentReleaseCond) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) ReleaseReservationIfScopeBrokerAbsent(_ context.Context, _ string, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) ReleaseReservationsByResource(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) ReleaseRuntimeBrokerConnection(_ context.Context, _ string, _ string, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) ReleaseSupersededStart(_ context.Context, _ string, _ string, _ time.Time) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) ReleaseTerminalTriggerSubjectClaims(_ context.Context, _ time.Time) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) ReleaseTriggerSubjectClaim(_ context.Context, _ string, _ string, _ time.Time) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) ReleaseTriggerSubjectClaimsForAgent(_ context.Context, _ string, _ time.Time) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) ReleaseTriggerSubjectClaimsForProjectBySourceKind(_ context.Context, _ string, _ string, _ string, _ time.Time) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) ReleaseUnconfirmedStart(_ context.Context, _ string, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) ReleaseUploadLease(_ context.Context, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) RemarkDeactivatedAgentServiceAccountAssignments(_ context.Context, _ string, _ string, _ store.EdgeDeactivationCause, _ string, _ store.Deactivation) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) RemarkDeactivatedDelegationEdgesForDelegate(_ context.Context, _ string, _ string, _ string, _ store.EdgeDeactivationCause, _ string, _ store.Deactivation) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) RemoveAllowListEntry(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) RemoveChildGroupEdge(_ context.Context, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) RemoveGroupMember(_ context.Context, _ string, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) RemoveParticipant(_ context.Context, _ string, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) RemoveProjectProvider(_ context.Context, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) RemoveProjectSystemOneInstance(_ context.Context, _ string, _ string) ([]string, []string, error) {
	return nil, nil, ErrReadOnly
}

func (r *ReadOnlyStore) RemoveSkillInjection(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) RemoveThreadGroupMember(_ context.Context, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) RemoveThreadGroupMembersForConversation(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) RenameThreadGroup(_ context.Context, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) RenewAgentRedriveLease(_ context.Context, _ string, _ string, _ time.Duration) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) RenewAgentStart(_ context.Context, _ string, _ string, _ string, _ time.Duration) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) RenewProjectWorkspaceMigrationLease(_ context.Context, _ string, _ string, _ time.Time) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) ReopenUserDeletionAgent(_ context.Context, _ *store.UserDeletionAgent) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) ReplaceAgentIdentityKeys(_ context.Context, _ string, _ string, _ []string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) ReplaceAgentServiceAccountAssignment(_ context.Context, _ *store.AgentServiceAccountAssignment) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) ReplaceAgentServiceAccountAssignmentWith(_ context.Context, _ *store.AgentServiceAccountAssignment, _ store.Deactivation) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) ReplacePricingConfig(_ context.Context, _ []*store.PricingOverride, _ []*store.PricingAlias) (int64, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) ReplaceSecretCiphertext(_ context.Context, _ string, _ int, _ string, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) ReplaceTestIdentityLoginCode(_ context.Context, _ *store.TestIdentityLoginCode) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) ResetFailedMessageForRetry(_ context.Context, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) ResetReadinessStreak(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) ResolveApplicableConstraints(_ context.Context, _ []store.PrincipalRef, _ []string, _ []string) ([]*store.AccessConstraint, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) ResolveBillingUserID(_ context.Context, _ string, _ string, _ []string) (*string, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) ResolveSkillVersion(_ context.Context, _ string, _ string) (*store.SkillVersion, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) RestoreAgent(_ context.Context, _ string, _ int64) (int64, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) RestorePendingSecret(_ context.Context, _ *store.PendingSecret) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) RestoreUnpinnedAgentPlacement(_ context.Context, _ string, _ store.PinnedPlacement, _ string) (*store.Agent, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) ReturnFiringTriggerFireToWaiting(_ context.Context, _ string, _ int, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) RevertAgentRunID(_ context.Context, _ string, _ string, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) RevertRunIntent(_ context.Context, _ string, _ store.RunIntent, _ time.Time, _ store.RunIntent) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) RevokeAgentCredential(_ context.Context, _ string, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) RevokeAgentCredentialsByAgent(_ context.Context, _ string, _ string, _ string) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) RevokeAgentDelegatedCredential(_ context.Context, _ string, _ string, _ time.Time) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) RevokeAgentDelegationGrant(_ context.Context, _ string, _ string, _ string, _ string, _ time.Time) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) RevokeInviteCode(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) RevokeSCIMToken(_ context.Context, _ string, _ string, _ time.Time) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) RevokeTestIdentityDelegation(_ context.Context, _ string, _ string, _ time.Time) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) RevokeUserAccessToken(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) RevokeUserAccessTokensForUser(_ context.Context, _ string) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) RevokeUserAccessTokensForUserProject(_ context.Context, _ string, _ string) ([]string, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) RollbackSecretRequestClaim(_ context.Context, _ *store.RollbackSecretRequestClaimInput) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) RotateWebhookEndpointSecret(_ context.Context, _ string, _ string, _ int, _ time.Time) (*store.WebhookEndpoint, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) RunLaunchReaperTick(_ context.Context, _ store.ReaperParams) (store.ReaperTickResult, error) {
	return store.ReaperTickResult{}, ErrReadOnly
}

func (r *ReadOnlyStore) SaveUsageAnalyticsExportState(_ context.Context, _ *store.UsageAnalyticsExportState) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) SaveUsageCloudLoggingForwarderState(_ context.Context, _ *store.UsageCloudLoggingForwarderState) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) SaveUsageRetentionState(_ context.Context, _ *store.UsageRetentionState) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) ScanPendingSecretPayloads(_ context.Context, _ string, _ int) ([]store.SecretPayload, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) ScanSecretPayloads(_ context.Context, _ string, _ int) ([]store.SecretPayload, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) SetAgentAnnotation(_ context.Context, _ string, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) SetAgentNativeCloudRun(_ context.Context, _ string, _ bool) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) SetAgentPinnedRuntimeTarget(_ context.Context, _ string, _ store.PinnedPlacement, _ store.PinnedPlacement) (*store.Agent, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) SetAgentReincarnationSourceCleanup(_ context.Context, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) SetAgentRunID(_ context.Context, _ string, _ string, _ *store.AgentCredential) (string, error) {
	return "", ErrReadOnly
}

func (r *ReadOnlyStore) SetAgentRuntimeTarget(_ context.Context, _ string, _ int64, _ string, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) SetAgentSSHHostKey(_ context.Context, _ string, _ string, _ string) (store.SSHHostKeyResult, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) SetAgentSoftDeleteOpID(_ context.Context, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) SetAgentSuspendPolicy(_ context.Context, _ string, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) SetAgentWorkspacePlacement(_ context.Context, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) SetConversationArchived(_ context.Context, _ string, _ *time.Time, _ store.ArchivePredicate) (*store.Conversation, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) SetGitHubInstallationTriggerRoute(_ context.Context, _ int64, _ string, _ store.GitHubTriggerRoute) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) SetMessageConversationID(_ context.Context, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) SetNotificationDispatchOutcome(_ context.Context, _ string, _ string, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) SetProjectOwnerID(_ context.Context, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) SetProjectSystemOneInstances(_ context.Context, _ string, _ []string) ([]string, []string, error) {
	return nil, nil, ErrReadOnly
}

func (r *ReadOnlyStore) SetRunAttributionHarnessBuildIfUnset(_ context.Context, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) SetRunIntent(_ context.Context, _ string, _ store.RunIntent) (time.Time, error) {
	return time.Time{}, ErrReadOnly
}

func (r *ReadOnlyStore) SetRuntimeBrokerAdminManaged(_ context.Context, _ string, _ bool) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) SetRuntimeBrokerConversionPlan(_ context.Context, _ string, _ *api.ConversionPlanPresentation, _ string, _ time.Time) (store.PresentationOutcome, error) {
	return "", ErrReadOnly
}

func (r *ReadOnlyStore) SetRuntimeBrokerCreatedByIfEmpty(_ context.Context, _ string, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) SetRuntimeBrokerGCPHost(_ context.Context, _ string, _ string, _ string) (store.GCPHostSetting, error) {
	return store.GCPHostSetting{}, ErrReadOnly
}

func (r *ReadOnlyStore) SetRuntimeBrokerGCPHostDetected(_ context.Context, _ string, _ string, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) SetRuntimeBrokerGCPHostIfPrior(_ context.Context, _ string, _ string, _ string, _ string, _ string) (store.GCPHostSetting, bool, error) {
	return store.GCPHostSetting{}, false, ErrReadOnly
}

func (r *ReadOnlyStore) SetRuntimeBrokerGCPHostIfUnset(_ context.Context, _ string, _ string, _ string, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) SetRuntimeBrokerGCPHostSource(_ context.Context, _ string, _ string) (store.GCPHostSetting, error) {
	return store.GCPHostSetting{}, ErrReadOnly
}

func (r *ReadOnlyStore) SetRuntimeBrokerPresentation(_ context.Context, _ string, _ string, _ *api.RuntimeTargetPresentation, _ string, _ int64, _ int64, _ time.Time) (store.PresentationOutcome, error) {
	return "", ErrReadOnly
}

func (r *ReadOnlyStore) SetRuntimeBrokerTarget(_ context.Context, _ string, _ api.RuntimeTargetDescriptor) (*store.RuntimeBroker, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) SetSkillInjections(_ context.Context, _ string, _ string, _ []store.SkillInjection, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) SetTemplateAgentConfig(_ context.Context, _ string, _ *api.ScionConfig, _ store.TemplateContentPrecondition) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) SetThreadGroupMember(_ context.Context, _ string, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) SettleEndedLaunchClaim(_ context.Context, _ string, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) SettleLaunchedRun(_ context.Context, _ string, _ store.LaunchSettleFence) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) StartProjectWorkspaceMigrationReincarnation(_ context.Context, _ string, _ string, _ string, _ time.Time, _ time.Time, _ string, _ time.Time) (*store.ProjectWorkspaceMigration, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) StartTriggerFireDelivery(_ context.Context, _ string, _ int, _ time.Time) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) StoreClock(p0 context.Context) (time.Time, error) {
	if r == nil || r.inner == nil {
		return time.Time{}, ErrReadOnly
	}
	return r.inner.StoreClock(p0)
}

func (r *ReadOnlyStore) SumTrajectoryRunRawBytes(p0 context.Context, p1 string, p2 string, p3 string) (int64, error) {
	if r == nil || r.inner == nil {
		return 0, ErrReadOnly
	}
	return r.inner.SumTrajectoryRunRawBytes(p0, p1, p2, p3)
}

func (r *ReadOnlyStore) SumTriggerEventOverflowBytes(p0 context.Context, p1 string, p2 time.Time) (int64, error) {
	if r == nil || r.inner == nil {
		return 0, ErrReadOnly
	}
	return r.inner.SumTriggerEventOverflowBytes(p0, p1, p2)
}

func (r *ReadOnlyStore) SumUsageGroupRollupWindow(p0 context.Context, p1 string, p2 string, p3 time.Time, p4 time.Time) (store.UsageBudgetCounterSum, error) {
	if r == nil || r.inner == nil {
		return store.UsageBudgetCounterSum{}, ErrReadOnly
	}
	return r.inner.SumUsageGroupRollupWindow(p0, p1, p2, p3, p4)
}

func (r *ReadOnlyStore) SumUsageScopeCounterWindow(p0 context.Context, p1 string, p2 string, p3 time.Time, p4 time.Time) (store.UsageBudgetCounterSum, error) {
	if r == nil || r.inner == nil {
		return store.UsageBudgetCounterSum{}, ErrReadOnly
	}
	return r.inner.SumUsageScopeCounterWindow(p0, p1, p2, p3, p4)
}

func (r *ReadOnlyStore) SumUsageScopeCounterWindowByPrefix(p0 context.Context, p1 string, p2 string, p3 time.Time, p4 time.Time) (map[string]store.UsageBudgetCounterSum, error) {
	if r == nil || r.inner == nil {
		return nil, ErrReadOnly
	}
	return r.inner.SumUsageScopeCounterWindowByPrefix(p0, p1, p2, p3, p4)
}

func (r *ReadOnlyStore) SwapAutoSuspendRunIntent(_ context.Context, _ string, _ store.RunIntent, _ bool) (store.RunIntent, time.Time, error) {
	return "", time.Time{}, ErrReadOnly
}

func (r *ReadOnlyStore) SwapRunIntent(_ context.Context, _ string, _ store.RunIntent) (store.RunIntent, time.Time, error) {
	return "", time.Time{}, ErrReadOnly
}

func (r *ReadOnlyStore) SwapSystemRunIntent(_ context.Context, _ string, _ store.RunIntent) (store.RunIntent, time.Time, error) {
	return "", time.Time{}, ErrReadOnly
}

func (r *ReadOnlyStore) SweepMeterHealthBatch(_ context.Context, _ time.Time, _ int) (int64, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) SweepRunAttributionBatch(_ context.Context, _ time.Time, _ int) (int64, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) SweepSettledDecisionsPage(_ context.Context, _ string, _ int) (int, string, error) {
	return 0, "", ErrReadOnly
}

func (r *ReadOnlyStore) SweepStaleDeliveries(_ context.Context, _ time.Time, _ string) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) SweepUsageBudgetStateBatch(_ context.Context, _ time.Time, _ int) (int64, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) SweepUsageEventsBatch(_ context.Context, _ time.Time, _ *store.UsageExportCursor, _ int) (int64, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) SweepUsageGroupRollupsDailyBatch(_ context.Context, _ time.Time, _ int) (int64, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) SweepUsageRollupsDailyBatch(_ context.Context, _ time.Time, _ int) (int64, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) SweepUsageRollupsHourlyBatch(_ context.Context, _ time.Time, _ int) (int64, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) SweepUsageScopeCountersDailyBatch(_ context.Context, _ time.Time, _ int) (int64, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) TouchHubInstance(_ context.Context, _ string, _ *api.HubInstanceDBStats) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) TouchSCIMTokenLastUsed(_ context.Context, _ string, _ time.Time) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) TouchUploadSessionUpdatedAt(_ context.Context, _ string, _ time.Time) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) TouchUserDeletionReconciled(_ context.Context, _ string, _ time.Time, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) TransferBrokerReservation(_ context.Context, _ store.BrokerReservationTransfer) (store.BrokerReservationTransferResult, error) {
	return store.BrokerReservationTransferResult{}, ErrReadOnly
}

func (r *ReadOnlyStore) TransitionCommandRunToDispatching(_ context.Context, _ *store.CommandRunDispatchInput) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) TransitionCommandRunToRunning(_ context.Context, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) TransitionCommandRunToWaking(_ context.Context, _ string, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) TransitionNeedsAttentionWorkspaceMigration(_ context.Context, _ string, _ string, _ string, _ *time.Time, _ *time.Time, _ string, _ string) (*store.ProjectWorkspaceMigration, bool, error) {
	return nil, false, ErrReadOnly
}

func (r *ReadOnlyStore) TransitionRuleProposalStatus(_ context.Context, _ string, _ string, _ string, _ store.RuleProposalTransition) (*store.RuleProposal, bool, error) {
	return nil, false, ErrReadOnly
}

func (r *ReadOnlyStore) TransitionUploadSession(_ context.Context, _ string, _ []store.UploadSessionState, _ store.UploadSessionState, _ string, _ json.RawMessage) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) TrimMessagePolicyDecisions(_ context.Context, _ time.Time, _ time.Duration, _ int) (store.MessagePolicyDecisionTrim, error) {
	return store.MessagePolicyDecisionTrim{}, ErrReadOnly
}

func (r *ReadOnlyStore) TrimUsageEventsBeforeAge(_ context.Context, _ *store.UsageExportCursor, _ time.Time) (*store.UsageExportCursor, int64, error) {
	return nil, 0, ErrReadOnly
}

func (r *ReadOnlyStore) TrimUsageEventsExcessRows(_ context.Context, _ *store.UsageExportCursor, _ time.Time, _ int) (*store.UsageExportCursor, int64, error) {
	return nil, 0, ErrReadOnly
}

func (r *ReadOnlyStore) TryAdvanceAgentReincarnation(_ context.Context, _ *store.AgentReincarnation, _ string, _ time.Time) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) UnbindMessageDelivery(_ context.Context, _ string, _ []string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UnbindMessageDeliveryWithProof(_ context.Context, _ string, _ []string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UnbindWebhookEndpointForAgent(_ context.Context, _ string, _ string, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) UnmarkNotificationDispatched(_ context.Context, _ string, _ time.Time) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) UnpinSkillHash(_ context.Context, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateAccessConstraint(_ context.Context, _ *store.AccessConstraint, _ int64) (*store.AccessConstraint, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) UpdateAgent(_ context.Context, _ *store.Agent) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateAgentAppliedConfigMaintenance(_ context.Context, _ string, _ int64, _ *store.AgentAppliedConfig) (int64, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) UpdateAgentConfig(_ context.Context, _ string, _ int64, _ *store.AgentAppliedConfig, _ *store.AgentPendingConfig) (int64, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) UpdateAgentCredentialLastSeen(_ context.Context, _ string, _ time.Time) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateAgentDelegatedCredentialLastSeen(_ context.Context, _ string, _ time.Time) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateAgentDeletion(_ context.Context, _ string, _ store.DeletionPredicate, _ store.DeletionFields) (int, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) UpdateAgentExposedPorts(_ context.Context, _ string, _ []store.ExposedPort) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateAgentReincarnation(_ context.Context, _ *store.AgentReincarnation) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateAgentReincarnationSnapshots(_ context.Context, _ *store.AgentReincarnation, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) UpdateAgentStatus(_ context.Context, _ string, _ store.AgentStatusUpdate) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateAllowListEntryInviteID(_ context.Context, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateBrokerSecret(_ context.Context, _ *store.BrokerSecret) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateCommandRunLastPolled(_ context.Context, _ string, _ time.Time) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateConversation(_ context.Context, _ *store.Conversation) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateDelegationAdoption(_ context.Context, _ *store.DelegationAdoption) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateDeliveryState(_ context.Context, _ string, _ string, _ *string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateEncryptionMigration(_ context.Context, _ *store.EncryptionMigration, _ store.EncryptionMigrationState) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) UpdateEncryptionPolicy(_ context.Context, _ int64, _ store.EncryptionPolicy) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) UpdateEntitlementBinding(_ context.Context, _ *store.EntitlementBinding) (*store.EntitlementBinding, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) UpdateEntitlementBindingIfMatch(_ context.Context, _ *store.EntitlementBinding, _ time.Time) (*store.EntitlementBinding, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) UpdateEnvVar(_ context.Context, _ *store.EnvVar) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateExternalIdentityEmail(_ context.Context, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateGCPServiceAccount(_ context.Context, _ *store.GCPServiceAccount) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateGitHubInstallation(_ context.Context, _ *store.GitHubInstallation) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateGroup(_ context.Context, _ *store.Group) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateGroupMemberRole(_ context.Context, _ string, _ string, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateHarnessConfig(_ context.Context, _ *store.HarnessConfig) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateHarnessConfigBuiltImage(_ context.Context, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateHarnessConfigContent(_ context.Context, _ *store.HarnessConfig, _ store.HarnessConfigContentPrecondition) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateHarnessConfigImageStatus(_ context.Context, _ string, _ string, _ time.Time) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateHubPreStartHook(_ context.Context, _ *store.ProjectPreStartHook) (*store.ProjectPreStartHook, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) UpdateJiraServiceAccount(_ context.Context, _ *store.JiraServiceAccount, _ time.Time) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateJiraServiceAccountStatus(_ context.Context, _ string, _ store.JiraServiceAccountStatusUpdate) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) UpdateLifecycleHook(_ context.Context, _ *store.LifecycleHook) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateLimitDefinition(_ context.Context, _ *store.LimitDefinition) (*store.LimitDefinition, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) UpdateMaintenanceOperation(_ context.Context, _ *store.MaintenanceOperation) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateMaintenanceRun(_ context.Context, _ *store.MaintenanceOperationRun) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateMessagePolicy(_ context.Context, _ *store.MessagePolicy) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateNotificationContent(_ context.Context, _ string, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateNotificationState(_ context.Context, _ string, _ string, _ string, _ bool) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateNotificationStateIfAcknowledged(_ context.Context, _ string, _ string, _ string, _ bool) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateNotificationSubscriptionTriggers(_ context.Context, _ string, _ []string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateOwnedProjectWorkspaceMigration(_ context.Context, _ string, _ string, _ store.WorkspaceMigrationStateUpdate) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) UpdatePricingAliasIfMatch(_ context.Context, _ *store.PricingAlias, _ time.Time) (*store.PricingAlias, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) UpdatePricingOverrideIfMatch(_ context.Context, _ *store.PricingOverride, _ time.Time) (*store.PricingOverride, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) UpdateProject(_ context.Context, _ *store.Project) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateProjectAppBindingCAS(_ context.Context, _ *store.ProjectAppBinding, _ int64) (*store.ProjectAppBinding, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) UpdateProjectGitHubAppStatus(_ context.Context, _ string, _ *store.GitHubAppProjectStatus) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateProjectGitHubExtraRepos(_ context.Context, _ string, _ string, _ []store.GitHubExtraRepo) (string, error) {
	return "", ErrReadOnly
}

func (r *ReadOnlyStore) UpdateProjectGitSSHKeyCAS(_ context.Context, _ string, _ int, _ *store.ProjectGitSSHKey) (*store.ProjectGitSSHKey, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) UpdateProjectGitSSHKnownHostsCAS(_ context.Context, _ string, _ int, _ string, _ string) (*store.ProjectGitSSHKey, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) UpdateProjectMessagingPolicy(_ context.Context, _ string, _ string, _ int64) (*store.Project, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) UpdateProjectPreStartHook(_ context.Context, _ *store.ProjectPreStartHook) (*store.ProjectPreStartHook, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) UpdateProjectSettings(_ context.Context, _ string, _ map[string]string, _ *int64) (*store.Project, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) UpdateProjectVisitorRuleWindow(_ context.Context, _ string, _ *time.Time, _ *time.Time) (*store.ProjectVisitorRule, []*store.RoleBinding, error) {
	return nil, nil, ErrReadOnly
}

func (r *ReadOnlyStore) UpdateProjectWorkspaceMigration(_ context.Context, _ *store.ProjectWorkspaceMigration) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateProviderStatus(_ context.Context, _ string, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateRoleDefinition(_ context.Context, _ *store.RoleDefinition) (*store.RoleDefinition, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) UpdateRunningMaintenanceRun(_ context.Context, _ *store.MaintenanceOperationRun, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateRuntimeBroker(_ context.Context, _ *store.RuntimeBroker) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateRuntimeBrokerHeartbeat(_ context.Context, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateSchedule(_ context.Context, _ *store.Schedule, _ store.ScheduleFieldMask, _ int, _ bool, _ *store.InitiatorAttribution) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateScheduleAfterRun(_ context.Context, _ string, _ time.Time, _ time.Time, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateScheduleChecked(_ context.Context, _ *store.Schedule, _ store.ScheduleFieldMask, _ int, _ bool, _ *store.InitiatorAttribution, _ int, _ func(snap store.ScheduledExecQuotaSnapshot) error) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateScheduleStatus(_ context.Context, _ string, _ string, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateScheduledEventStatus(_ context.Context, _ string, _ string, _ *time.Time, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateSecret(_ context.Context, _ *store.Secret) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateSecretMeta(_ context.Context, _ string, _ string, _ string, _ *store.SecretMetaUpdate) (*store.Secret, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) UpdateSecretRefAndClearValueIfMatches(_ context.Context, _ string, _ string, _ string, _ store.SecretRefCondition, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) UpdateSecretRefIfMatches(_ context.Context, _ string, _ string, _ string, _ store.SecretRefCondition, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) UpdateSecretValueIfVersion(_ context.Context, _ string, _ string, _ string, _ int, _ string) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) UpdateSkill(_ context.Context, _ *store.Skill) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateSkillInjection(_ context.Context, _ *store.SkillInjection) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateSkillRegistry(_ context.Context, _ *store.SkillRegistry) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateSkillVersion(_ context.Context, _ *store.SkillVersion) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateSystemOneInstance(_ context.Context, _ *store.SystemOneInstance) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateSystemRoleDefinitionPermissions(_ context.Context, _ string, _ []string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateTemplate(_ context.Context, _ *store.Template) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateTemplateContent(_ context.Context, _ *store.Template, _ store.TemplateContentPrecondition) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateTrigger(_ context.Context, _ *store.Trigger, _ store.TriggerFieldMask, _ int64, _ *store.InitiatorAttribution) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateTriggerEventAttributes(_ context.Context, _ string, _ map[string]string, _ map[string][]string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateTriggerStatus(_ context.Context, _ string, _ string, _ string, _ int64) (int64, error) {
	return 0, ErrReadOnly
}

func (r *ReadOnlyStore) UpdateUser(_ context.Context, _ *store.User) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateUserAccessTokenLastUsed(_ context.Context, _ string) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateUserLastLogin(_ context.Context, _ string, _ time.Time) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateUserLastSeen(_ context.Context, _ string, _ time.Time) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpdateVisitorRoleBindingWindow(_ context.Context, _ string, _ *time.Time, _ *time.Time) (*store.RoleBinding, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) UpdateWebhookEndpoint(_ context.Context, _ *store.WebhookEndpoint, _ store.WebhookEndpointFieldMask) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpsertConversationByExternalRef(_ context.Context, _ *store.Conversation) (*store.Conversation, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) UpsertEnvVar(_ context.Context, _ *store.EnvVar) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) UpsertHubInstance(_ context.Context, _ store.HubInstance) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpsertHubSetting(_ context.Context, _ string, _ json.RawMessage, _ string, _ int64, _ string) (*store.HubSetting, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) UpsertJoinToken(_ context.Context, _ *store.BrokerJoinToken) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) UpsertProjectSyncState(_ context.Context, _ *store.ProjectSyncState) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) UpsertSecret(_ context.Context, _ *store.Secret) (bool, error) {
	return false, ErrReadOnly
}

func (r *ReadOnlyStore) UpsertUserDeletionAgent(_ context.Context, _ *store.UserDeletionAgent) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) WithTx(_ context.Context, _ func(tx store.Store) error) error {
	return ErrReadOnly
}

func (r *ReadOnlyStore) WithdrawAgentCommandRequestsOnDelete(_ context.Context, _ string, _ time.Time) ([]*store.CommandRequest, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) WithdrawAgentSecretRequestsOnDelete(_ context.Context, _ string, _ time.Time) ([]*store.SecretRequest, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) WithdrawCommandRequest(_ context.Context, _ *store.WithdrawCommandRequestInput) (*store.WithdrawCommandRequestResult, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) WithdrawDecisions(_ context.Context, _ *store.WithdrawDecisionsInput) (*store.WithdrawDecisionsResult, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) WithdrawSecretRequests(_ context.Context, _ *store.WithdrawSecretRequestsInput) (*store.WithdrawSecretRequestsResult, error) {
	return nil, ErrReadOnly
}

func (r *ReadOnlyStore) WouldCreateCycle(p0 context.Context, p1 string, p2 string) (bool, error) {
	if r == nil || r.inner == nil {
		return false, ErrReadOnly
	}
	return r.inner.WouldCreateCycle(p0, p1, p2)
}
