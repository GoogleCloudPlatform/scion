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

package dryrun

import (
	"context"
	"errors"
	"reflect"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// allowedReadMethods is the explicit allow-list of store.Store methods that
// ReadOnlyStore may forward to its underlying store. Every store.Store method
// NOT in this set (other than no-op Close) MUST fail closed with ErrReadOnly
// without touching the underlying store.
var allowedReadMethods = map[string]bool{
	"CheckUsageHourlyConsistency":                      true,
	"CountAccessConstraints":                           true,
	"CountActiveAgentDelegationGrants":                 true,
	"CountActiveReservations":                          true,
	"CountActiveReservationsByScope":                   true,
	"CountActiveSCIMTokens":                            true,
	"CountAgentDecisionsByAgentIDs":                    true,
	"CountAgents":                                      true,
	"CountAgentsByPhaseIDs":                            true,
	"CountAllRoleBindings":                             true,
	"CountBoundWebhookEndpoints":                       true,
	"CountBrokerDispatchHealth":                        true,
	"CountDistinctAgentsByProject":                     true,
	"CountGCPServiceAccounts":                          true,
	"CountGroupMembersByRole":                          true,
	"CountLiveTestAdminUsers":                          true,
	"CountLiveTestAdminUsersByDelegation":              true,
	"CountLiveTestFixtureUsers":                        true,
	"CountLiveTestFixtureUsersByDelegation":            true,
	"CountNeverSuspendAgents":                          true,
	"CountNeverSuspendAgentsInProject":                 true,
	"CountOpenUsageBudgetStates":                       true,
	"CountPendingRuleProposalsByProposer":              true,
	"CountPendingTriggerEvents":                        true,
	"CountRecentTriggerFires":                          true,
	"CountRunningNeverSuspendAgents":                   true,
	"CountRuntimeOrphans":                              true,
	"CountSessionMetrics":                              true,
	"CountStaleMetersByProject":                        true,
	"CountStuckPendingMessages":                        true,
	"CountThreadGroups":                                true,
	"CountTrajectoryRunSegments":                       true,
	"CountTriggerActionFiresSince":                     true,
	"CountTriggerFiresSince":                           true,
	"CountTriggers":                                    true,
	"CountUnbackfilledMessages":                        true,
	"CountUnreachableUnbackfilledMessages":             true,
	"CountUsageActiveAgents":                           true,
	"CountUserAccessTokens":                            true,
	"CountWebhookEndpoints":                            true,
	"ExistingTriggerEventPayloadRefs":                  true,
	"FindEmbeddedBroker":                               true,
	"FindInterpretedReplay":                            true,
	"FindOrphanedAgents":                               true,
	"GetAccessConstraint":                              true,
	"GetActionRunOutput":                               true,
	"GetActiveAgentServiceAccountAssignments":          true,
	"GetActiveHubPreStartHook":                         true,
	"GetActiveProjectPreStartHook":                     true,
	"GetActiveProjectWorkspaceMigration":               true,
	"GetActiveReservation":                             true,
	"GetActiveSecrets":                                 true,
	"GetActiveTriggerSubjectClaim":                     true,
	"GetAgent":                                         true,
	"GetAgentBySlug":                                   true,
	"GetAgentCredentialByID":                           true,
	"GetAgentCredentialByJTIHash":                      true,
	"GetAgentDecisionVersions":                         true,
	"GetAgentDelegatedCredential":                      true,
	"GetAgentDelegatedCredentialByKeyHash":             true,
	"GetAgentDelegationGrant":                          true,
	"GetAgentReincarnation":                            true,
	"GetAgentRunState":                                 true,
	"GetAgentSessionMetrics":                           true,
	"GetAgentSuspendScreen":                            true,
	"GetAgentsByIDs":                                   true,
	"GetAgentsByIDsIncludingDeleted":                   true,
	"GetAllowListEntry":                                true,
	"GetAppSnapshot":                                   true,
	"GetBrokerDispatch":                                true,
	"GetBrokerProjects":                                true,
	"GetBrokerSecret":                                  true,
	"GetBrokerSettings":                                true,
	"GetChatTriggerBinding":                            true,
	"GetChatTriggerBindingByConversation":              true,
	"GetCommandRequest":                                true,
	"GetCommandRequestByMessageID":                     true,
	"GetCommandRequestsByIDs":                          true,
	"GetCommandRun":                                    true,
	"GetCommandRunByOutcomeMessageID":                  true,
	"GetCommandRunByRequestID":                         true,
	"GetCommandRunsByRequestIDs":                       true,
	"GetConversation":                                  true,
	"GetConversationByExternalRef":                     true,
	"GetConversationsByExternalRefs":                   true,
	"GetConversationsForPrincipal":                     true,
	"GetConversationsForPrincipalFiltered":             true,
	"GetDeactivatedDelegationEdgesForDelegate":         true,
	"GetDecision":                                      true,
	"GetDecisionAnswersByResponseMessageIDs":           true,
	"GetDecisionRowsByIDs":                             true,
	"GetDecisionsByMessageIDs":                         true,
	"GetDelegationAdoption":                            true,
	"GetDelegationEdge":                                true,
	"GetDelegationEdgesForDelegate":                    true,
	"GetDelegationEdgesForDelegator":                   true,
	"GetDirectParentGroupIDs":                          true,
	"GetEffectiveGroupMemberUserIDs":                   true,
	"GetEffectiveGroups":                               true,
	"GetEffectiveGroupsForAgent":                       true,
	"GetEffectiveGroupsForUsers":                       true,
	"GetEncryptionMigration":                           true,
	"GetEncryptionPolicy":                              true,
	"GetEntitlementBinding":                            true,
	"GetEnvVar":                                        true,
	"GetExternalIdentitiesByUserID":                    true,
	"GetExternalIdentity":                              true,
	"GetFederatedUserByEmail":                          true,
	"GetFederatedUserBySubject":                        true,
	"GetFederationSubjectsByUserIDs":                   true,
	"GetGCPServiceAccount":                             true,
	"GetGitHubInstallation":                            true,
	"GetGroup":                                         true,
	"GetGroupByProjectID":                              true,
	"GetGroupBySCIMExternalID":                         true,
	"GetGroupBySlug":                                   true,
	"GetGroupMembers":                                  true,
	"GetGroupMembership":                               true,
	"GetGroupsByIDs":                                   true,
	"GetHarnessConfig":                                 true,
	"GetHarnessConfigBySlug":                           true,
	"GetHubPreStartHook":                               true,
	"GetHubSetting":                                    true,
	"GetInstallationForRepository":                     true,
	"GetInviteCode":                                    true,
	"GetInviteCodeByHash":                              true,
	"GetInviteStats":                                   true,
	"GetJiraProjectBinding":                            true,
	"GetJiraProjectLink":                               true,
	"GetJiraServiceAccount":                            true,
	"GetJiraServiceAccountByAccountID":                 true,
	"GetJiraServiceAccountByName":                      true,
	"GetJoinToken":                                     true,
	"GetJoinTokenByBrokerID":                           true,
	"GetLastNotification":                              true,
	"GetLastNotificationStatus":                        true,
	"GetLatestProjectWorkspaceMigration":               true,
	"GetLegacyRuntimeBrokerByName":                     true,
	"GetLifecycleHook":                                 true,
	"GetLimitDefinition":                               true,
	"GetLimitDefinitionByName":                         true,
	"GetMaintenanceOperation":                          true,
	"GetMaintenanceRun":                                true,
	"GetMessage":                                       true,
	"GetMessagePolicy":                                 true,
	"GetMessagePolicyByName":                           true,
	"GetMessagesByIDs":                                 true,
	"GetMeterHealth":                                   true,
	"GetNotification":                                  true,
	"GetNotificationSubscription":                      true,
	"GetNotificationSubscriptions":                     true,
	"GetNotificationSubscriptionsByProject":            true,
	"GetNotificationSubscriptionsByProjectScope":       true,
	"GetNotifications":                                 true,
	"GetNotificationsByAgent":                          true,
	"GetOpenUsageGroupChargingEpisode":                 true,
	"GetParentGroups":                                  true,
	"GetPendingAgentReincarnation":                     true,
	"GetPendingSecret":                                 true,
	"GetPinnedHash":                                    true,
	"GetPricingAlias":                                  true,
	"GetPricingConfigRevision":                         true,
	"GetPricingOverride":                               true,
	"GetProject":                                       true,
	"GetProjectAppBinding":                             true,
	"GetProjectBySlug":                                 true,
	"GetProjectBySlugCaseInsensitive":                  true,
	"GetProjectGitSSHKey":                              true,
	"GetProjectMembership":                             true,
	"GetProjectPreStartHook":                           true,
	"GetProjectProvider":                               true,
	"GetProjectProviders":                              true,
	"GetProjectSyncState":                              true,
	"GetProjectSystemOneInstances":                     true,
	"GetProjectVisitorRule":                            true,
	"GetProjectWorkspaceMigration":                     true,
	"GetProjectsByGitRemote":                           true,
	"GetReadinessStreak":                               true,
	"GetRecoveryObservations":                          true,
	"GetRoleBinding":                                   true,
	"GetRoleDefinition":                                true,
	"GetRoleDefinitionByName":                          true,
	"GetRoleDefinitionsByIDs":                          true,
	"GetRuleProposal":                                  true,
	"GetRunAttribution":                                true,
	"GetRunUsageSourceSummary":                         true,
	"GetRuntimeBroker":                                 true,
	"GetRuntimeBrokerByName":                           true,
	"GetSCIMToken":                                     true,
	"GetSCIMTokenByHash":                               true,
	"GetSchedule":                                      true,
	"GetScheduledEvent":                                true,
	"GetScheduledExecRun":                              true,
	"GetScheduledExecRunOutput":                        true,
	"GetSecret":                                        true,
	"GetSecretRequest":                                 true,
	"GetSecretRequestsByIDs":                           true,
	"GetSecretRequestsByMessageID":                     true,
	"GetSkill":                                         true,
	"GetSkillBySlug":                                   true,
	"GetSkillRegistry":                                 true,
	"GetSkillRegistryByName":                           true,
	"GetSkillVersion":                                  true,
	"GetSkillVersionByNumber":                          true,
	"GetSubscriptionTemplate":                          true,
	"GetSubscriptionsForSubscriber":                    true,
	"GetSystemOneInstance":                             true,
	"GetSystemOneInstanceByName":                       true,
	"GetTemplate":                                      true,
	"GetTemplateBySlug":                                true,
	"GetTestIdentityDelegation":                        true,
	"GetTestInfraBinding":                              true,
	"GetThreadGroup":                                   true,
	"GetThreadGroupIDForConversation":                  true,
	"GetTrajectorySegment":                             true,
	"GetTrajectorySegmentByIdentity":                   true,
	"GetTrajectorySegmentForGeneration":                true,
	"GetTrigger":                                       true,
	"GetTriggerByName":                                 true,
	"GetTriggerEvent":                                  true,
	"GetTriggerEventByBodySHA256":                      true,
	"GetTriggerEventByDedupKey":                        true,
	"GetTriggerFire":                                   true,
	"GetUndispatchedAgentNotifications":                true,
	"GetUploadSession":                                 true,
	"GetUsageAnalyticsExportState":                     true,
	"GetUsageBudgetState":                              true,
	"GetUsageBudgetStateByID":                          true,
	"GetUsageCloudLoggingForwarderState":               true,
	"GetUsageGroupSeedEpisode":                         true,
	"GetUsageHourlyCoverageStart":                      true,
	"GetUsageRetentionState":                           true,
	"GetUsageScopeCoverage":                            true,
	"GetUser":                                          true,
	"GetUserAccessToken":                               true,
	"GetUserAccessTokenByHash":                         true,
	"GetUserByEmail":                                   true,
	"GetUserBySCIMExternalID":                          true,
	"GetUserDeletion":                                  true,
	"GetUserDeletionByUser":                            true,
	"GetUserExecContainer":                             true,
	"GetUserGroups":                                    true,
	"GetUserTerminalWorkspace":                         true,
	"GetUsersByIDs":                                    true,
	"GetWebhookEndpoint":                               true,
	"GetWebhookEndpointByName":                         true,
	"HasActionRunOutput":                               true,
	"HasActionRunOutputs":                              true,
	"HasActiveAgentHold":                               true,
	"HasActiveProjectWorkspaceMigrations":              true,
	"HasActiveReservation":                             true,
	"HasAgentCredentialForRun":                         true,
	"HasAgentDeliveryHold":                             true,
	"HasCompletedBrokerDispatchSince":                  true,
	"HasLiveTriggerFireForSubject":                     true,
	"HasLiveTriggerFireForSubjectExcluding":            true,
	"HasOutstandingBrokerDispatch":                     true,
	"HasPendingDecisionIndexWork":                      true,
	"HasPendingTriggerFiresForEvent":                   true,
	"HasUsageEventsForRun":                             true,
	"IsEmailAllowListed":                               true,
	"IsProjectMember":                                  true,
	"IsProjectVisitorExcluded":                         true,
	"IsUserInvitedOrActive":                            true,
	"ListAbandonedIdleSuspendClaims":                   true,
	"ListAccessConstraints":                            true,
	"ListAccessConstraintsFiltered":                    true,
	"ListActiveAgentDelegatedCredentials":              true,
	"ListActiveAgentHolds":                             true,
	"ListActiveAgentHoldsByProject":                    true,
	"ListActiveProjectVisitorRules":                    true,
	"ListActiveReservations":                           true,
	"ListActiveReservationsByScopeType":                true,
	"ListActiveZonePrefixedSchedules":                  true,
	"ListAddressees":                                   true,
	"ListAgentCommandRequests":                         true,
	"ListAgentDecisions":                               true,
	"ListAgentDelegationGrants":                        true,
	"ListAgentDeliveryHoldAgentIDs":                    true,
	"ListAgentIdentityKeys":                            true,
	"ListAgentMembers":                                 true,
	"ListAgentReincarnations":                          true,
	"ListAgentReincarnationsPage":                      true,
	"ListAgentSecretRequests":                          true,
	"ListAgentSessionMetricsByAgent":                   true,
	"ListAgentSessionMetricsByProject":                 true,
	"ListAgents":                                       true,
	"ListAgentsWithStaleNonTerminalReincarnationState": true,
	"ListAgentsWithStartClaim":                         true,
	"ListAllDelegationEdgesForDelegate":                true,
	"ListAllJiraProjectBindings":                       true,
	"ListAllRoleBindings":                              true,
	"ListAllowListEntries":                             true,
	"ListAllowListEntriesWithInvites":                  true,
	"ListAppSnapshots":                                 true,
	"ListBrokerTargetInventory":                        true,
	"ListChatTriggerBindings":                          true,
	"ListCommandRunsPendingOutcomeDelivery":            true,
	"ListCommittedTrajectoryRuns":                      true,
	"ListCommittedTrajectorySegments":                  true,
	"ListConstraintHistory":                            true,
	"ListConstraintsForScope":                          true,
	"ListConversationFeed":                             true,
	"ListConversations":                                true,
	"ListDecisionAnswers":                              true,
	"ListDecisionAnswersForProjects":                   true,
	"ListDecisionAnswersPerProject":                    true,
	"ListDecisionFacets":                               true,
	"ListDelegationAdoptions":                          true,
	"ListDelegationDescendants":                        true,
	"ListDueSchedules":                                 true,
	"ListEmailDomains":                                 true,
	"ListEntitlementBindings":                          true,
	"ListEntitlementBindingsForSubject":                true,
	"ListEnvVars":                                      true,
	"ListExpiredCommandRuns":                           true,
	"ListExpiredIdleSuspendClaims":                     true,
	"ListExpiredProjectWorkspaceMigrations":            true,
	"ListExpiredScheduledExecRuns":                     true,
	"ListExpiredTestFixtureUsers":                      true,
	"ListExpiredUploadSessions":                        true,
	"ListFederatedWorkloads":                           true,
	"ListFiringScheduledEvents":                        true,
	"ListFixtureRootedResources":                       true,
	"ListFixtureRoots":                                 true,
	"ListGCPServiceAccounts":                           true,
	"ListGitHubInstallations":                          true,
	"ListGroups":                                       true,
	"ListHarnessConfigs":                               true,
	"ListHeldDeletionAgents":                           true,
	"ListHubInstances":                                 true,
	"ListHubPreStartHooks":                             true,
	"ListHubSettings":                                  true,
	"ListIdleSuspendCandidates":                        true,
	"ListIncompleteUsageGroupSeedEpisodes":             true,
	"ListInviteCodes":                                  true,
	"ListIssuanceStampedGrants":                        true,
	"ListJiraProjectBindings":                          true,
	"ListJiraProjectBindingsByCloud":                   true,
	"ListJiraProjectBindingsForJiraProject":            true,
	"ListJiraProjectLinks":                             true,
	"ListJiraProjectLinksByASA":                        true,
	"ListJiraServiceAccounts":                          true,
	"ListLifecycleHooks":                               true,
	"ListLimitDefinitions":                             true,
	"ListMaintenanceOperations":                        true,
	"ListMaintenanceRuns":                              true,
	"ListMessagePolicies":                              true,
	"ListMessagePolicyDecisions":                       true,
	"ListMessages":                                     true,
	"ListMeterHealthByAgent":                           true,
	"ListMutationAudits":                               true,
	"ListNeverSuspendAgents":                           true,
	"ListOpenCommandRequests":                          true,
	"ListOpenPrompts":                                  true,
	"ListOpenSecretRequests":                           true,
	"ListOpenUsageBudgetStatesByLimit":                 true,
	"ListOpenUsageBudgetStatesForUser":                 true,
	"ListOrphanChatTriggerBindingConversationIDs":      true,
	"ListOrphanedBoundWebhookEndpoints":                true,
	"ListParkedNotificationSubscribers":                true,
	"ListParticipants":                                 true,
	"ListPendingDispatch":                              true,
	"ListPendingMessages":                              true,
	"ListPendingScheduledEvents":                       true,
	"ListPendingSecretScopeIDs":                        true,
	"ListPendingSecretsByOwner":                        true,
	"ListPinnedHashes":                                 true,
	"ListPricingAliases":                               true,
	"ListPricingOverrides":                             true,
	"ListProgenyEnvVars":                               true,
	"ListProgenySecrets":                               true,
	"ListProgenySkillInjections":                       true,
	"ListProjectAppBindings":                           true,
	"ListProjectDecisionAgents":                        true,
	"ListProjectDecisionAgentsForProjects":             true,
	"ListProjectMembers":                               true,
	"ListProjectPreStartHooks":                         true,
	"ListProjectSummaries":                             true,
	"ListProjectSyncStates":                            true,
	"ListProjectVisitorRules":                          true,
	"ListProjects":                                     true,
	"ListReadinessStreaks":                             true,
	"ListResolvedCommandRequests":                      true,
	"ListResolvedSecretRequests":                       true,
	"ListRoleBindingsForPrincipal":                     true,
	"ListRoleBindingsForPrincipals":                    true,
	"ListRoleBindingsForScope":                         true,
	"ListRoleDefinitions":                              true,
	"ListRuleProposals":                                true,
	"ListRunAttributionsByAgent":                       true,
	"ListRuntimeBrokers":                               true,
	"ListRuntimeOrphans":                               true,
	"ListSCIMTokens":                                   true,
	"ListScheduledEvents":                              true,
	"ListScheduledExecRunsByEvent":                     true,
	"ListScheduledExecRunsByFire":                      true,
	"ListSchedules":                                    true,
	"ListSecrets":                                      true,
	"ListSkillInjections":                              true,
	"ListSkillRegistries":                              true,
	"ListSkillVersions":                                true,
	"ListSkills":                                       true,
	"ListSoftDeletedAgentsBefore":                      true,
	"ListStaleNonTerminalAgentReincarnations":          true,
	"ListStuckPendingMessageIDs":                       true,
	"ListSubscriptionTemplates":                        true,
	"ListSystemOneInstanceProjects":                    true,
	"ListSystemOneInstances":                           true,
	"ListTemplates":                                    true,
	"ListTestAdminUsers":                               true,
	"ListTestFixtureUsers":                             true,
	"ListTestFixtureUsersByDelegation":                 true,
	"ListTestIdentityDelegations":                      true,
	"ListThreadGroups":                                 true,
	"ListTrajectorySegmentsForManifestRepair":          true,
	"ListTriggerEvents":                                true,
	"ListTriggerFires":                                 true,
	"ListTriggers":                                     true,
	"ListUnadmittedScheduledEvents":                    true,
	"ListUsageBudgetStatesForScope":                    true,
	"ListUsageEventsForExport":                         true,
	"ListUsageGroupSeedEpisodesOverlapping":            true,
	"ListUsageRollupsDailyByAgent":                     true,
	"ListUserAccessTokens":                             true,
	"ListUserDeletionAgents":                           true,
	"ListUserDeletionAgentsForAgent":                   true,
	"ListUserDeletionsByState":                         true,
	"ListUsers":                                        true,
	"ListVisitorRoleBindings":                          true,
	"ListWaitingFiresForTarget":                        true,
	"ListWebhookEndpoints":                             true,
	"Ping":                                             true,
	"ProjectsWithDecisions":                            true,
	"ProjectsWithTriggersBySourceKind":                 true,
	"ProjectsWithUnsettledDecisions":                   true,
	"StoreClock":                                       true,
	"SumTrajectoryRunRawBytes":                         true,
	"SumTriggerEventOverflowBytes":                     true,
	"SumUsageGroupRollupWindow":                        true,
	"SumUsageScopeCounterWindow":                       true,
	"SumUsageScopeCounterWindowByPrefix":               true,
	"WouldCreateCycle":                                 true,
}

func TestReadOnlyStore_DoesNotEmbedStore(t *testing.T) {
	rt := reflect.TypeOf(ReadOnlyStore{})
	for i := 0; i < rt.NumField(); i++ {
		f := rt.Field(i)
		if f.Anonymous {
			t.Fatalf("ReadOnlyStore must not embed %s (field %s)", f.Type, f.Name)
		}
	}
}

// failOnCallStore is a non-nil store.Store whose embedded nil interface panics
// immediately if any method is invoked on it. Wrapping it in ReadOnlyStore
// proves that fail-closed methods return ErrReadOnly without touching inner
// (defeating guarded delegates that only pass when inner == nil) and that
// allow-listed read methods actually delegate to inner.
type failOnCallStore struct {
	store.Store
}

func callStoreMethod(rm reflect.Value, args []reflect.Value) (res []reflect.Value, calledInner bool) {
	defer func() {
		if r := recover(); r != nil {
			calledInner = true
		}
	}()
	return rm.Call(args), false
}

func zeroArgsForMethod(mt reflect.Type, ctxType reflect.Type) []reflect.Value {
	numIn := mt.NumIn()
	if mt.IsVariadic() {
		numIn--
	}
	args := make([]reflect.Value, numIn)
	for j := 0; j < numIn; j++ {
		pt := mt.In(j)
		if pt.Implements(ctxType) {
			args[j] = reflect.ValueOf(context.Background())
		} else {
			args[j] = reflect.Zero(pt)
		}
	}
	return args
}

func TestReadOnlyStore_WriteMethodsFailClosed(t *testing.T) {
	storeIface := reflect.TypeOf((*store.Store)(nil)).Elem()
	inner := &failOnCallStore{}
	roWithInner := &ReadOnlyStore{inner: inner}
	roVal := reflect.ValueOf(roWithInner)
	roNilInnerVal := reflect.ValueOf(&ReadOnlyStore{inner: nil})

	// Every allow-listed method must exist on store.Store (no stale entries).
	for name := range allowedReadMethods {
		if _, ok := storeIface.MethodByName(name); !ok {
			t.Errorf("allowedReadMethods contains %q which is not on store.Store", name)
		}
	}

	// Explicitly verify locking read GetProjectForUpdate is NOT allow-listed.
	if allowedReadMethods["GetProjectForUpdate"] {
		t.Fatal("GetProjectForUpdate acquires a row lock and must not be allow-listed")
	}

	// Close must be a safe no-op returning nil without touching inner.
	closeRes, closeCalledInner := callStoreMethod(roVal.MethodByName("Close"), nil)
	if closeCalledInner {
		t.Fatal("Close() must not delegate to inner store")
	}
	if err, _ := closeRes[0].Interface().(error); err != nil {
		t.Fatalf("Close() = %v, want nil", err)
	}

	errType := reflect.TypeOf((*error)(nil)).Elem()
	ctxType := reflect.TypeOf((*context.Context)(nil)).Elem()
	checkedWrites := 0
	checkedReads := 0

	for i := 0; i < storeIface.NumMethod(); i++ {
		m := storeIface.Method(i)
		if m.Name == "Close" {
			continue
		}

		rm := roVal.MethodByName(m.Name)
		if !rm.IsValid() {
			t.Fatalf("ReadOnlyStore missing method %s", m.Name)
		}
		mt := rm.Type()
		args := zeroArgsForMethod(mt, ctxType)

		if allowedReadMethods[m.Name] {
			checkedReads++
			_, calledInner := callStoreMethod(rm, args)
			if !calledInner {
				t.Errorf("allow-listed read %s did not delegate to inner store", m.Name)
			}
			// With nil inner, allow-listed reads must fail closed with ErrReadOnly.
			nilRes, nilPanicked := callStoreMethod(roNilInnerVal.MethodByName(m.Name), args)
			if nilPanicked {
				t.Errorf("allow-listed read %s panicked with nil inner", m.Name)
			} else if len(nilRes) > 0 && mt.Out(len(nilRes)-1).Implements(errType) {
				errVal, _ := nilRes[len(nilRes)-1].Interface().(error)
				if !errors.Is(errVal, ErrReadOnly) {
					t.Errorf("allow-listed read %s with nil inner returned %v, want ErrReadOnly", m.Name, errVal)
				}
			}
			continue
		}

		checkedWrites++
		res, calledInner := callStoreMethod(rm, args)
		if calledInner {
			t.Errorf("%s delegated to inner store (must fail closed with ErrReadOnly)", m.Name)
			continue
		}
		if len(res) == 0 || !mt.Out(len(res)-1).Implements(errType) {
			t.Fatalf("%s does not return error", m.Name)
		}
		errVal, _ := res[len(res)-1].Interface().(error)
		if !errors.Is(errVal, ErrReadOnly) {
			t.Errorf("%s returned %v, want ErrReadOnly", m.Name, errVal)
		}
	}

	if checkedWrites == 0 {
		t.Fatal("expected non-zero write methods checked on store.Store")
	}
	if checkedReads != len(allowedReadMethods) {
		t.Fatalf("checked %d allow-listed reads, want %d", checkedReads, len(allowedReadMethods))
	}
}
