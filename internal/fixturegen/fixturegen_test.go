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

//go:build !no_sqlite

package main

import (
	"context"
	"path/filepath"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/ent/entc"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/auditevent"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/entadapter"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// expectedTableCount is the number of domain tables in the hub schema
// (excluding the schema_migrations bookkeeping table). The fixture must cover
// every one of them.
const expectedTableCount = 171

// TestFixtureCoverage is the CI coverage gate: it generates the fixture and
// fails if any domain table has zero rows.
func TestFixtureCoverage(t *testing.T) {
	path := filepath.Join(t.TempDir(), "fixture.db")
	report, err := Generate(context.Background(), path)
	require.NoError(t, err)

	t.Logf("fixture covers %d domain tables", report.TotalTables())
	for _, c := range report.Counts {
		assert.NotEqual(t, "decision_audits", c.Table, "retired decision audit table must be absent")
		assert.NotEqual(t, "chat_trigger_bindings", c.Table, "retired chat_trigger_bindings table must be absent")
		t.Logf("  %-32s %d row(s)", c.Table, c.Count)
	}

	assert.Equal(t, expectedTableCount, report.TotalTables(),
		"fixture should cover exactly the %d domain tables", expectedTableCount)
	assert.Empty(t, report.Missing,
		"every domain table must have at least one fixture row; missing: %v", report.Missing)
}

// TestFixtureLoadable verifies the generated database is a valid, openable
// SQLite store with the seeded data intact.
func TestFixtureLoadable(t *testing.T) {
	ctx := context.Background()
	path := filepath.Join(t.TempDir(), "fixture.db")
	_, err := Generate(ctx, path)
	require.NoError(t, err)

	// Reopen as a fresh Ent client and confirm connectivity + seeded rows.
	client, err := entc.OpenSQLite("file:"+path, entc.PoolConfig{})
	require.NoError(t, err)
	t.Cleanup(func() { _ = client.Close() })
	db := entc.SQLDB(client.Driver())
	require.NoError(t, db.PingContext(ctx))

	var users int
	require.NoError(t, db.QueryRowContext(ctx, "SELECT COUNT(*) FROM users").Scan(&users))
	assert.Positive(t, users, "users table should have seeded rows")

	// The soft-deleted agent edge case must be present.
	var deletedAgents int
	require.NoError(t, db.QueryRowContext(ctx,
		"SELECT COUNT(*) FROM agents WHERE deleted_at IS NOT NULL").Scan(&deletedAgents))
	assert.Positive(t, deletedAgents, "fixture should include a soft-deleted agent")

	// The broker_settings row must be readable through the real store
	// adapter, not just present as a row (ptone/scion#2061 P2 review round
	// 3, F5): a value that satisfies the coverage count but fails to parse
	// against its own schema's column type (field.UUID("id", ...)) would
	// defeat the fixture's purpose as a representative, application-usable
	// hub database.
	settings, err := entadapter.NewBrokerSettingStore(client).GetBrokerSettings(ctx, brokerID)
	require.NoError(t, err, "broker_settings fixture row must be readable via BrokerSettingStore")
	require.NotNil(t, settings.Settings.MaxAgents)
	assert.EqualValues(t, 5, *settings.Settings.MaxAgents)

	// The agent_identity_keys and external_identities rows must likewise be
	// readable through their real store adapters, not just present as rows:
	// the same non-hex-id pitfall as above applies to these two tables'
	// field.UUID("id", ...) columns.
	keys, err := entadapter.NewAgentIdentityKeyStore(client).ListAgentIdentityKeys(ctx, projectID)
	require.NoError(t, err, "agent_identity_keys fixture row must be readable via AgentIdentityKeyStore")
	require.Len(t, keys, 1)
	assert.Equal(t, "worker", keys[0].Key)

	avatars, err := entadapter.NewAgentAvatarStore(client).ListAgentAvatarsByAgentIDs(ctx, []string{agentID})
	require.NoError(t, err, "agent_avatars fixture row must be readable via AgentAvatarStore")
	require.Len(t, avatars, 1)
	assert.Equal(t, "pocket-bots", avatars[0].Family)
	assert.Equal(t, "pip", avatars[0].Body)
	assert.Equal(t, "jade", avatars[0].Palette)

	packs, err := entadapter.NewAvatarPackStore(client).ListAvatarPacks(ctx)
	require.NoError(t, err, "avatar_packs fixture row must be readable via AvatarPackStore")
	require.Len(t, packs, 1)
	assert.Equal(t, "fixture-pack", packs[0].PackID)
	assert.Equal(t, "1.0.0", packs[0].ContentVersion)

	identity, err := entadapter.NewExternalIdentityStore(client).GetExternalIdentity(
		ctx, "fixture-provider", "https://issuer.fixture.example", "fixture-subject-001")
	require.NoError(t, err, "external_identities fixture row must be readable via ExternalIdentityStore")
	assert.Equal(t, userID, identity.UserID)

	// The user_terminal_workspaces row must likewise be readable through its
	// real store adapter: the same non-hex-id pitfall as above applies to its
	// field.UUID("id", ...) column.
	workspace, err := entadapter.NewUserTerminalWorkspaceStore(client).GetUserTerminalWorkspace(ctx, userID)
	require.NoError(t, err, "user_terminal_workspaces fixture row must be readable via UserTerminalWorkspaceStore")
	execContainer, err := entadapter.NewUserExecContainerStore(client).GetUserExecContainer(ctx, userID)
	require.NoError(t, err, "user_exec_containers fixture row must be readable via UserExecContainerStore")
	require.Equal(t, agentID, execContainer.AgentID)
	assert.Equal(t, []string{agentID}, workspace.AgentIDs)
	assert.Equal(t, agentID, workspace.FrontmostAgentID)

	// The exec_run_outputs row must be readable through the real store adapter
	// (field.UUID run_id and project_id columns).
	execOut, err := entadapter.NewScheduleStore(client).GetScheduledExecRunOutput(ctx, "5e000000-0000-0000-0000-000000000002")
	require.NoError(t, err, "exec_run_outputs fixture row must be readable via ScheduleStore")
	assert.Equal(t, `{"ok":true}`, string(execOut))

	// The scim_tokens row must be readable through the real store adapter.
	scimTok, err := entadapter.NewSCIMTokenStore(client).GetSCIMToken(ctx, "5c100000-0000-0000-0000-000000000001")
	require.NoError(t, err, "scim_tokens fixture row must be readable via SCIMTokenStore")
	assert.Equal(t, "fixture-idp-token", scimTok.Name)
	assert.Equal(t, "scion_scim_ab", scimTok.Prefix)
	assert.False(t, scimTok.Revoked)

	// The command_requests and command_runs rows must be readable through the
	// real store adapter (field.UUID id/request_id/exec_agent_id/exec_project_id).
	cmdStore := entadapter.NewCompositeStore(client)
	cmdReq, err := cmdStore.GetCommandRequest(ctx, "c1000000-0000-0000-0000-000000000001")
	require.NoError(t, err, "command_requests fixture row must be readable via CommandRequestStore")
	assert.Equal(t, "check-status", cmdReq.Key)
	assert.Equal(t, store.CommandRequestStatusApproved, cmdReq.Status)
	cmdRun, err := cmdStore.GetCommandRun(ctx, "c2000000-0000-0000-0000-000000000001")
	require.NoError(t, err, "command_runs fixture row must be readable via CommandRequestStore")
	assert.Equal(t, cmdReq.ID, cmdRun.RequestID)
	assert.Equal(t, store.CommandRunStatusSucceeded, cmdRun.Status)

	// The thread group rows must be readable through the real store adapter
	// (field.UUID ids, the stored name_key matching the Go helper, and the
	// member's group conversation passing the live-conversation filter).
	groups, err := entadapter.NewThreadGroupStore(client).ListThreadGroups(ctx, projectID)
	require.NoError(t, err, "thread_groups fixture row must be readable via ThreadGroupStore")
	require.Len(t, groups, 1)
	assert.Equal(t, "Équipe Release", groups[0].Name)
	assert.Equal(t, store.ThreadGroupNameKey(groups[0].Name), groups[0].NameKey)
	require.Len(t, groups[0].Members, 1)
	assert.Equal(t, groupConversationID, groups[0].Members[0].ConversationID)

	// The conduit session rows must decode through the real registry store
	// (capabilities JSON, NULL project/exec_scope, relay join).
	conduit := entadapter.NewConduitRegistryStore(client)
	ps, found, err := conduit.ListPrincipalSessionsBySession(ctx, "cs000000-0000-0000-0000-000000000001")
	require.NoError(t, err, "conduit_sessions fixture row must be readable via ConduitRegistryStore")
	require.True(t, found)
	require.Len(t, ps.Sessions, 1)
	assert.Equal(t, "launch_id", ps.Sessions[0].Session.Capabilities.IncarnationSource)
	assert.Equal(t, int64(1), ps.CurrentEpoch)
	require.NotNil(t, ps.Sessions[0].Relay)
	ps, found, err = conduit.ListPrincipalSessionsBySession(ctx, "cs000000-0000-0000-0000-000000000002")
	require.NoError(t, err)
	require.True(t, found)
	assert.Empty(t, ps.Sessions[0].Session.ProjectID)
	assert.Empty(t, ps.Sessions[0].Session.ExecScope)

	// The project visitor rule, its role binding and the exclusion must be
	// readable through the real store adapters (field.UUID ids and
	// source_rule_id, the rule window, the seeded visitor role).
	composite := entadapter.NewCompositeStore(client)
	rules, err := composite.ListProjectVisitorRules(ctx, projectID)
	require.NoError(t, err, "project_visitor_rules fixture row must be readable via the store")
	require.Len(t, rules, 1)
	assert.Equal(t, visitorRuleID, rules[0].ID)
	assert.Equal(t, store.NormalizeFederatedIssuer(visitorIssuer), rules[0].Issuer)
	assert.Equal(t, store.NormalizeVisitorRuleDomain(visitorDomain), rules[0].Domain)
	assert.True(t, store.ValidVisitorRuleDomain(rules[0].Domain))
	require.NotNil(t, rules[0].NotBefore)
	require.NotNil(t, rules[0].ExpiresAt)
	assert.True(t, rules[0].ActiveAt(baseTime))

	open, err := composite.GetProjectVisitorRule(ctx, minimalVisitorRuleID)
	require.NoError(t, err)
	assert.Nil(t, open.NotBefore)
	assert.Nil(t, open.ExpiresAt)
	assert.Empty(t, open.CreatedBy)

	bindings, err := entadapter.NewRoleStore(client).ListVisitorRoleBindings(ctx, projectID)
	require.NoError(t, err, "project-visitor role binding fixture row must be readable via RoleStore")
	require.Len(t, bindings, 1)
	assert.Equal(t, federatedUserID, bindings[0].PrincipalID)
	require.NotNil(t, bindings[0].SourceRuleID)
	assert.Equal(t, visitorRuleID, *bindings[0].SourceRuleID)

	excluded, err := composite.IsProjectVisitorExcluded(ctx, minimalVisitorRuleID, federatedUserID)
	require.NoError(t, err, "project_visitor_exclusions fixture row must be readable via the store")
	assert.True(t, excluded)
	excluded, err = composite.IsProjectVisitorExcluded(ctx, visitorRuleID, federatedUserID)
	require.NoError(t, err)
	assert.False(t, excluded)

	dqStats, err := composite.DurableQueueStats(ctx, "fixture.echo", projectID, baseTime)
	require.NoError(t, err, "durable_queue_items fixture row must be readable via DurableQueueStore")
	assert.Equal(t, int64(1), dqStats.Pending)
	require.NotNil(t, dqStats.Oldest)
	assert.True(t, dqStats.Oldest.Equal(baseTime))

	soInst, err := composite.GetSystemOneInstanceByName(ctx, "typesafe-prod")
	require.NoError(t, err, "system_one_instances fixture row must be readable via CompositeStore")
	assert.Equal(t, "50100000-0000-0000-0000-000000000001", soInst.ID)
	assert.Equal(t, "typesafe", soInst.Adapter)
	assert.Equal(t, store.SystemOneAuthKindAPIKey, soInst.Auth.Kind)
	assert.Equal(t, "TYPESAFE_API_KEY", soInst.Auth.SecretName)
	assert.Equal(t, 5*time.Second, soInst.Limits.CallTimeout)

	msgPol, err := composite.GetMessagePolicyByName(ctx, projectID, "no-prose-choices")
	require.NoError(t, err, "message_policies fixture row must be readable via CompositeStore")
	assert.Equal(t, "b1000000-0000-0000-0000-000000000001", msgPol.ID)
	assert.Equal(t, store.MessagePolicyModeShadow, msgPol.Mode)
	assert.Equal(t, store.MessagePolicyOutcomeAdmit, msgPol.OnFailed)
	assert.Equal(t, map[string]string{"cost_limit": "reject"}, msgPol.OnFailedReasons)
	assert.Equal(t, []string{"agent_to_user", "agent_to_conversation"}, msgPol.Scope.Surfaces)

	msgDecs, err := composite.ListMessagePolicyDecisions(ctx, store.MessagePolicyDecisionFilter{ProjectID: projectID}, store.ListOptions{})
	require.NoError(t, err, "message_policy_decisions fixture rows must be readable via CompositeStore")
	require.Len(t, msgDecs.Items, 2)
	assert.Equal(t, "b2000000-0000-0000-0000-000000000002", msgDecs.Items[0].ID)
	assert.Equal(t, messageID, msgDecs.Items[0].MessageID)
	assert.Equal(t, "b2000000-0000-0000-0000-000000000001", msgDecs.Items[1].ID)
	assert.Empty(t, msgDecs.Items[1].MessageID)

	ruleProp, err := composite.GetRuleProposal(ctx, "b3000000-0000-0000-0000-000000000001")
	require.NoError(t, err, "rule_proposals fixture row must be readable via CompositeStore")
	assert.Equal(t, store.RuleProposalConsumerTrigger, ruleProp.Consumer)
	assert.Equal(t, store.RuleProposalVerbCreate, ruleProp.Verb)
	assert.Equal(t, store.RuleProposalStatusPending, ruleProp.Status)
	assert.Equal(t, store.ComputeRuleProposalDigest([]byte(ruleProp.Content)), ruleProp.ContentDigest)
	assert.Nil(t, ruleProp.TargetID)
	assert.Nil(t, ruleProp.BaseRevision)

	// The agent_delivery_holds marker and awaiting_session message row
	// (ptone/scion#7881) must decode through the real store adapters.
	hasDeliveryHold, err := composite.HasAgentDeliveryHold(ctx, agentID)
	require.NoError(t, err, "agent_delivery_holds fixture row must be readable via MessageHoldStore")
	assert.True(t, hasDeliveryHold)

	readinessStreak, err := composite.GetReadinessStreak(ctx, agentID)
	require.NoError(t, err, "agent_readiness_streaks fixture row must be readable via MessageHoldStore")
	require.NotNil(t, readinessStreak)
	assert.Equal(t, 3, readinessStreak.Consecutive)
	assert.Equal(t, "pane_unmatched", readinessStreak.LastReason)

	savedScreen, err := composite.GetAgentSuspendScreen(ctx, agentID)
	require.NoError(t, err, "agent_suspend_screens fixture row must be readable via AgentSuspendScreenStore")
	assert.Equal(t, agentID, savedScreen.AgentID)
	assert.Equal(t, "\x1b[32mready>\x1b[0m last pane\n", savedScreen.Content)
	assert.False(t, savedScreen.Truncated)
	heldMsg, err := composite.GetMessage(ctx, "88888888-8888-8888-8888-888888888889")
	require.NoError(t, err)
	assert.Equal(t, store.MessageDispatchAwaitingSession, heldMsg.DispatchState)
	require.NotNil(t, heldMsg.HoldUntil)
	assert.Equal(t, "55555555-5555-5555-5555-5555555555aa", heldMsg.HoldLaunchID)

	ep, err := composite.GetWebhookEndpoint(ctx, webhookEndpointID)
	require.NoError(t, err, "webhook_endpoints fixture row must be readable via TriggerStore")
	assert.Equal(t, "fixture-webhook", ep.Name)

	jiraSA, err := composite.GetJiraServiceAccount(ctx, "9d000000-0000-0000-0000-000000000001")
	require.NoError(t, err, "jira_service_accounts fixture row must be readable via JiraServiceAccountStore")
	assert.Equal(t, "eng-agents", jiraSA.Name)
	assert.Equal(t, store.JiraASAStateOK, jiraSA.Status.State)

	jiraLink, err := composite.GetJiraProjectLink(ctx, projectID)
	require.NoError(t, err, "jira_project_links fixture row must be readable via JiraProjectLinkStore")
	assert.Equal(t, "9d000000-0000-0000-0000-000000000001", jiraLink.ServiceAccountID)
	assert.Equal(t, store.JiraAccessLevelReadWrite, jiraLink.AccessLevel)
	assert.Equal(t, store.JiraLinkStateOK, jiraLink.Status.State)

	jiraBinding, err := composite.GetJiraProjectBinding(ctx, projectID, "10001")
	require.NoError(t, err, "jira_project_bindings fixture row must be readable via JiraProjectLinkStore")
	assert.Equal(t, "ENG", jiraBinding.JiraProjectKey)

	tr, err := composite.GetTrigger(ctx, triggerID)
	require.NoError(t, err, "triggers fixture row must be readable via TriggerStore")
	assert.Equal(t, "fixture-trigger", tr.Name)
	assert.Equal(t, []string{"webhook.received"}, tr.MatchTypes)
	assert.Equal(t, []store.TriggerMatchRule{{Dialect: "cel", Expr: "true"}}, tr.MatchRules)

	trEvt, err := composite.GetTriggerEvent(ctx, triggerEventID)
	require.NoError(t, err, "trigger_events fixture row must be readable via TriggerStore")
	assert.Equal(t, "webhook.received", trEvt.Type)

	trFire, err := composite.GetTriggerFire(ctx, triggerFireID)
	require.NoError(t, err, "trigger_fires fixture row must be readable via TriggerStore")
	assert.Equal(t, store.TriggerFireStatusFired, trFire.Status)
	assert.Equal(t, "1/1", trFire.MatchedThrough)
	assert.Equal(t, "cel", trFire.DecidedDialect)
	assert.Contains(t, trFire.RuleTrace, `"class":"matched"`)

	trClaim, err := composite.GetActiveTriggerSubjectClaim(ctx, triggerID, 0, "webhook:"+webhookEndpointID)
	require.NoError(t, err, "trigger_subject_claims fixture row must be readable via TriggerStore")
	assert.Equal(t, triggerSubjectClaimID, trClaim.ID)
	assert.Equal(t, store.TriggerSubjectClaimStateActive, trClaim.State)
	assert.Equal(t, agentID, trClaim.AgentID)

	withdrawnDec, err := composite.GetDecision(ctx, "dc000000-0000-0000-0000-000000000003")
	require.NoError(t, err)
	assert.Equal(t, store.DecisionStatusWithdrawn, withdrawnDec.Status)
	require.NotNil(t, withdrawnDec.WithdrawnAt)
	assert.Equal(t, "Plan changed", withdrawnDec.WithdrawnReason)

	dismissedDec, err := composite.GetDecision(ctx, "dc000000-0000-0000-0000-000000000004")
	require.NoError(t, err)
	assert.Equal(t, store.DecisionStatusDismissed, dismissedDec.Status)
	require.NotNil(t, dismissedDec.DismissedAt)
	assert.Nil(t, dismissedDec.EffectiveAnswer())
	require.NotNil(t, dismissedDec.Dismissal())
	assert.Equal(t, "$dismissed", dismissedDec.Dismissal().ChoiceID)
	assert.Equal(t, store.DecisionOutcomeDismiss, dismissedDec.Dismissal().Outcome)
	assert.Equal(t, "Already handled out of band", dismissedDec.Dismissal().DismissReason)

	otherDec, err := composite.GetDecision(ctx, "dc000000-0000-0000-0000-000000000005")
	require.NoError(t, err)
	require.NotNil(t, otherDec.Other)
	assert.Equal(t, "Another region", otherDec.Other.Label)
	assert.Equal(t, "Any GCP region code", otherDec.Other.Description)
	assert.Equal(t, "e.g. europe-west4", otherDec.Other.Placeholder)
	require.NotNil(t, otherDec.EffectiveAnswer())
	assert.Equal(t, "$other", otherDec.EffectiveAnswer().ChoiceID)
	assert.Equal(t, "europe-west4 canary", otherDec.EffectiveAnswer().OtherText)

	budgetState, err := composite.GetUsageBudgetState(ctx, store.UsageBudgetStateKey{
		LimitDefinitionID: limitDefID,
		ScopeKind:         store.UsageScopeKindProject,
		ScopeID:           projectID,
		WindowStartUTC:    time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC),
	})
	require.NoError(t, err, "usage_budget_state fixture row must be readable via UsageBudgetStore")
	assert.Equal(t, store.UsageBudgetStateOK, budgetState.State)
	assert.Equal(t, int64(185), budgetState.ConsumedAtEval)
	assert.Equal(t, int64(100000), budgetState.CapAtEval)
	assert.Equal(t, int64(1), budgetState.StateVersion)

	groupRollupSum, err := composite.SumUsageGroupRollupWindow(ctx, groupID, "",
		time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2026, time.January, 2, 0, 0, 0, 0, time.UTC),
	)
	require.NoError(t, err, "usage_group_rollups_daily fixture row must be readable via UsageBudgetStore")
	assert.Equal(t, int64(185), groupRollupSum.TokensSummable)

	groupMembers, err := composite.QueryGroupMemberUsageBreakdown(ctx, groupID, "", nil,
		time.Date(2026, time.January, 1, 0, 0, 0, 0, time.UTC),
		time.Date(2026, time.January, 2, 0, 0, 0, 0, time.UTC),
	)
	require.NoError(t, err, "usage_group_member_rollups_daily fixture row must be readable via UsageBudgetStore")
	require.Len(t, groupMembers, 1)
	assert.Equal(t, userID, groupMembers[0].UserID)
	assert.Equal(t, int64(185), groupMembers[0].TokensSummable)

	// The chat_trigger_project_sources row must be readable through the real store
	// adapter (field.UUID id and project_id columns).
	chatSource, err := entadapter.NewTriggerStore(client).GetChatTriggerProjectSource(ctx, projectID)
	require.NoError(t, err, "chat_trigger_project_sources fixture row must be readable via TriggerStore")
	assert.Equal(t, chatTriggerProjectSourceID, chatSource.ID)
	assert.Equal(t, projectID, chatSource.ProjectID)
	assert.True(t, chatSource.GroupEnabled)
	assert.False(t, chatSource.DirectEnabled)
	assert.Equal(t, userID, chatSource.UpdatedBy)

	// The voice continuity fixture rows must be readable through VoiceContinuityStore.
	vcIntent, err := composite.VoiceContinuity().GetSendIntent(ctx, userID, "drf_0123456789abcdef0123456789abcdef")
	require.NoError(t, err, "voice_send_intents fixture row must be readable via VoiceContinuityStore")
	assert.Equal(t, store.VoiceSendIntentAccepted, vcIntent.Stage)
	assert.Equal(t, messageID, vcIntent.MessageID)
}

// TestFixtureDeterministic verifies the spec produces a stable set of row
// counts across runs (no time.Now()/random values leaking in).
func TestFixtureDeterministic(t *testing.T) {
	ctx := context.Background()
	r1, err := Generate(ctx, filepath.Join(t.TempDir(), "a.db"))
	require.NoError(t, err)
	r2, err := Generate(ctx, filepath.Join(t.TempDir(), "b.db"))
	require.NoError(t, err)
	assert.Equal(t, r1.Counts, r2.Counts, "row counts should be identical across runs")
}

func TestAccessConstraintHistoryEventIDIsCanonical(t *testing.T) {
	t.Parallel()

	var history row
	for _, fixture := range Spec() {
		if fixture.Table == "access_constraint_history" {
			require.Len(t, fixture.Rows, 1)
			history = fixture.Rows[0]
			break
		}
	}
	require.NotNil(t, history, "fixture must include access_constraint_history")

	event := auditevent.EnvelopeV1{
		SchemaVersion: auditevent.SchemaVersion,
		EventID:       history["event_id"].(string),
		OccurredAt:    history["occurred_at"].(time.Time),
		Family:        "access_boundary",
		Action:        history["operation"].(string),
		Phase:         auditevent.PhaseCommit,
		Outcome:       auditevent.OutcomeSucceeded,
		Severity:      auditevent.SeverityInfo,
		CorrelationID: history["correlation_id"].(string),
		Principal: &auditevent.IdentityRef{
			Kind: auditevent.IdentityKind(history["actor_kind"].(string)),
			ID:   history["actor_id"].(string),
		},
		Resource: &auditevent.ResourceRef{
			Kind:  "access_constraint",
			ID:    history["constraint_id"].(string),
			Scope: auditevent.ResourceScopeSystem,
		},
		Payload: auditevent.AccessBoundaryPayload{
			AfterRevision:  pointer(history["after_revision"].(int64)),
			Classification: auditevent.BoundaryClassification(history["classification"].(string)),
			ImpactCounts:   &auditevent.ImpactCounts{Agents: 1, Users: 1},
			ChangedFields:  []string{"maximum_permissions"},
		},
	}
	require.NoError(t, auditevent.Validate(event))
}

func pointer[T any](value T) *T {
	return &value
}
