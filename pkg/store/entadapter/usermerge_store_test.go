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

package entadapter

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/ent/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/conversation"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/conversationparticipant"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/groupmembership"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/notification"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/rolebinding"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/schedule"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voiceplaybacklease"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voiceproactivepreference"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/store/enttest"
	"github.com/google/uuid"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUserMergeStore_CRUDAndPagination(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	s := NewUserMergeStore(client)

	now := time.Now().UTC().Truncate(time.Microsecond)
	m1 := &store.UserMerge{
		SourceUserID:        uuid.NewString(),
		TargetUserID:        uuid.NewString(),
		InitiatedByUserID:   uuid.NewString(),
		Mode:                store.UserMergeModeAdmin,
		SourceEmailSnapshot: "src1@example.com",
		TargetEmailSnapshot: "tgt1@example.com",
		PreviewHash:         "hash-1",
		ManifestJSON:        `{"moved":{"agents_owner":1}}`,
		MergedAt:            now.Add(-time.Minute),
	}
	m2 := &store.UserMerge{
		SourceUserID:        uuid.NewString(),
		TargetUserID:        uuid.NewString(),
		InitiatedByUserID:   uuid.NewString(),
		Mode:                store.UserMergeModeSelfService,
		SourceEmailSnapshot: "src2@example.com",
		TargetEmailSnapshot: "tgt2@example.com",
		PreviewHash:         "hash-2",
		ManifestJSON:        `{"moved":{"external_identities":1}}`,
		MergedAt:            now,
	}
	require.NoError(t, s.CreateUserMerge(ctx, m1))
	require.NoError(t, s.CreateUserMerge(ctx, m2))

	// Duplicate source_user_id refused.
	dup := *m1
	dup.ID = ""
	assert.ErrorIs(t, s.CreateUserMerge(ctx, &dup), store.ErrAlreadyExists)

	got, err := s.GetUserMergeBySource(ctx, m1.SourceUserID)
	require.NoError(t, err)
	assert.Equal(t, m1.TargetUserID, got.TargetUserID)
	assert.Equal(t, store.UserMergeStatusCompleted, got.Status)

	page1, err := s.ListUserMerges(ctx, store.ListOptions{Limit: 1})
	require.NoError(t, err)
	assert.Equal(t, 2, page1.TotalCount)
	require.Len(t, page1.Items, 1)
	assert.Equal(t, m2.SourceUserID, page1.Items[0].SourceUserID)
	assert.Equal(t, "1", page1.NextCursor)

	page2, err := s.ListUserMerges(ctx, store.ListOptions{Limit: 1, Cursor: page1.NextCursor})
	require.NoError(t, err)
	require.Len(t, page2.Items, 1)
	assert.Equal(t, m1.SourceUserID, page2.Items[0].SourceUserID)
	assert.Empty(t, page2.NextCursor)
}

func TestUserMergeStore_MarkUserMergedAtomicCASAndGuards(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	us := NewUserStore(client)

	u := &store.User{
		ID:          uuid.NewString(),
		Email:       "merge-cas@example.com",
		DisplayName: "Merge CAS",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, us.CreateUser(ctx, u))
	before, err := us.GetUser(ctx, u.ID)
	require.NoError(t, err)

	// Atomic CAS sets status='merged', tombstone email, and bumps session_generation.
	require.NoError(t, us.MarkUserMerged(ctx, u.ID))
	after, err := us.GetUser(ctx, u.ID)
	require.NoError(t, err)
	assert.Equal(t, store.UserStatusMerged, after.Status)
	assert.Equal(t, fmt.Sprintf("merged+%s@merged.invalid", u.ID), after.Email)
	assert.Equal(t, before.SessionGeneration+1, after.SessionGeneration)

	// Second MarkUserMerged returns ErrUserMerged.
	assert.ErrorIs(t, us.MarkUserMerged(ctx, u.ID), store.ErrUserMerged)

	// MarkUserDeleting and DeleteUser refuse merged tombstones.
	assert.ErrorIs(t, us.MarkUserDeleting(ctx, u.ID), store.ErrUserMerged)
	assert.ErrorIs(t, us.DeleteUser(ctx, u.ID), store.ErrUserMerged)

	// MarkUserMerged refuses a user already in deleting status.
	delUser := &store.User{
		ID:          uuid.NewString(),
		Email:       "deleting-user@example.com",
		DisplayName: "Deleting",
		Role:        store.UserRoleMember,
		Status:      store.UserStatusActive,
	}
	require.NoError(t, us.CreateUser(ctx, delUser))
	require.NoError(t, us.MarkUserDeleting(ctx, delUser.ID))
	assert.ErrorIs(t, us.MarkUserMerged(ctx, delUser.ID), store.ErrUserDeleting)
}

func TestIdentityLinkChallengeStore_MergeTicketAndSweepGuard(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	s := NewIdentityLinkChallengeStore(client)

	now := time.Now().UTC().Truncate(time.Microsecond)
	userID := uuid.NewString()
	srcUserID := uuid.NewString()

	ch := &store.IdentityLinkChallenge{
		StateHash:         "merge-state-hash",
		CSRFCookieHash:    "merge-csrf-hash",
		UserID:            userID,
		SessionGeneration: 1,
		Purpose:           store.IdentityLinkPurposeMergeVerify,
		Provider:          "google",
		Nonce:             "n1",
		PKCEVerifier:      "v1",
		ExpiresAt:         now.Add(5 * time.Minute),
	}
	require.NoError(t, s.CreateIdentityLinkChallenge(ctx, ch))

	_, err := s.ConsumeIdentityLinkChallenge(ctx, "merge-state-hash", "merge-csrf-hash", userID, store.IdentityLinkPurposeMergeVerify, now.Add(time.Minute))
	require.NoError(t, err)

	ticketExp := now.Add(15 * time.Minute)
	require.NoError(t, s.SetIdentityLinkChallengeTicket(ctx, ch.ID, userID, srcUserID, "google-sub-src", ticketExp))

	// Sweep at now+6m (after OAuth expires_at=5m, BEFORE ticket_expires_at=15m) MUST preserve active ticket (PR3-SEC-4).
	deleted, err := s.DeleteExpiredIdentityLinkChallenges(ctx, now.Add(6*time.Minute))
	require.NoError(t, err)
	assert.Equal(t, 0, deleted)

	got, err := s.GetIdentityLinkChallengeTicket(ctx, ch.ID, userID, now.Add(6*time.Minute))
	require.NoError(t, err)
	assert.Equal(t, srcUserID, got.VerifiedSourceUserID)
	assert.Equal(t, "google-sub-src", got.VerifiedSourceSub)

	// Wrong user cannot read or consume ticket.
	_, err = s.GetIdentityLinkChallengeTicket(ctx, ch.ID, uuid.NewString(), now.Add(6*time.Minute))
	assert.ErrorIs(t, err, store.ErrNotFound)

	// Atomic single-use consume succeeds once, replay fails with ErrNotFound.
	consumed, err := s.ConsumeIdentityLinkChallengeTicket(ctx, ch.ID, userID, now.Add(7*time.Minute))
	require.NoError(t, err)
	assert.NotNil(t, consumed.CommittedAt)

	_, err = s.ConsumeIdentityLinkChallengeTicket(ctx, ch.ID, userID, now.Add(8*time.Minute))
	assert.ErrorIs(t, err, store.ErrNotFound)

	// Sweep after ticket_expires_at removes the row.
	deleted, err = s.DeleteExpiredIdentityLinkChallenges(ctx, now.Add(16*time.Minute))
	require.NoError(t, err)
	assert.Equal(t, 1, deleted)
}

func TestUserMergeStore_ExecuteAllCategoriesAndCollisions(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)

	src := &store.User{ID: uuid.NewString(), Email: "src@example.com", DisplayName: "Src", Role: store.UserRoleMember, Status: store.UserStatusActive}
	tgt := &store.User{ID: uuid.NewString(), Email: "tgt@example.com", DisplayName: "Tgt", Role: store.UserRoleMember, Status: store.UserStatusActive}
	require.NoError(t, cs.CreateUser(ctx, src))
	require.NoError(t, cs.CreateUser(ctx, tgt))
	srcUID := uuid.MustParse(src.ID)
	tgtUID := uuid.MustParse(tgt.ID)

	// Category 1: Identities + PAT + allow_list.
	require.NoError(t, cs.CreateExternalIdentity(ctx, &store.ExternalIdentityBinding{
		Provider: "google", Issuer: "https://accounts.google.com", Subject: "sub-src",
		UserID: src.ID, Email: "src@example.com", EmailVerified: true, IsPrimary: true,
	}))
	require.NoError(t, cs.CreateExternalIdentity(ctx, &store.ExternalIdentityBinding{
		Provider: "google", Issuer: "https://accounts.google.com", Subject: "sub-tgt",
		UserID: tgt.ID, Email: "tgt@example.com", EmailVerified: true, IsPrimary: true,
	}))
	require.NoError(t, client.UserAccessToken.Create().
		SetUserID(srcUID).SetName("src-pat").SetKeyHash("hash-src-pat").SetPrefix("scion_uat_1").
		SetScopes(`["agent:read"]`).SetBoundaryKind("hub").Exec(ctx))
	require.NoError(t, client.AllowListEntry.Create().SetEmail("src@example.com").SetAddedBy("admin").Exec(ctx))

	// Category 2: Group membership collision (src=owner > tgt=member) + builtin role_binding collision (PR3-V2-SEC-2).
	grp, err := client.Group.Create().SetName("eng").SetSlug("eng").SetOwnerID(srcUID).Save(ctx)
	require.NoError(t, err)
	require.NoError(t, client.GroupMembership.Create().SetGroupID(grp.ID).SetUserID(srcUID).SetRole(groupmembership.RoleOwner).Exec(ctx))
	require.NoError(t, client.GroupMembership.Create().SetGroupID(grp.ID).SetUserID(tgtUID).SetRole(groupmembership.RoleMember).Exec(ctx))

	projID := uuid.New()
	require.NoError(t, client.Project.Create().SetID(projID).SetName("P1").SetSlug("p1").SetOwnerID(src.ID).Exec(ctx))

	rdOwner, err := client.RoleDefinition.Create().SetName("project-owner").SetScopeType("project").SetPermissions([]string{"*"}).Save(ctx)
	require.NoError(t, err)
	rdMember, err := client.RoleDefinition.Create().SetName("project-member").SetScopeType("project").SetPermissions([]string{"agent.read"}).Save(ctx)
	require.NoError(t, err)
	builtin := "builtin"
	// Source holds project-owner (builtin), target holds project-member (builtin) on the same project.
	require.NoError(t, client.RoleBinding.Create().
		SetRoleDefinitionID(rdOwner.ID).SetPrincipalType(rolebinding.PrincipalTypeUser).SetPrincipalID(src.ID).
		SetScopeType(rolebinding.ScopeTypeProject).SetScopeID(projID.String()).SetMembershipKind(builtin).Exec(ctx))
	require.NoError(t, client.RoleBinding.Create().
		SetRoleDefinitionID(rdMember.ID).SetPrincipalType(rolebinding.PrincipalTypeUser).SetPrincipalID(tgt.ID).
		SetScopeType(rolebinding.ScopeTypeProject).SetScopeID(projID.String()).SetMembershipKind(builtin).Exec(ctx))

	// Category 3: Stopped agent owned & created by source with ancestry[0] == src.ID + schedule with initiator_principal_id.
	ag, err := client.Agent.Create().
		SetSlug("ag-1").SetName("Ag 1").SetProjectID(projID).SetStatus(agent.StatusStopped).
		SetOwnerID(srcUID).SetCreatedBy(srcUID).SetAncestry([]string{src.ID, "child"}).Save(ctx)
	require.NoError(t, err)
	sched, err := client.Schedule.Create().
		SetProjectID(projID).SetName("s1").SetCronExpr("0 * * * *").SetEventType("dispatch_agent").
		SetPayload("{}").SetCreatedBy(src.ID).SetInitiatorPrincipalKind("user").SetInitiatorPrincipalID(src.ID).Save(ctx)
	require.NoError(t, err)

	// Category 4: Colliding secrets (keep_target vs rename_source) + colliding env_var.
	require.NoError(t, cs.CreateSecret(ctx, &store.Secret{ID: uuid.NewString(), Key: "DROP_ME", Scope: store.ScopeUser, ScopeID: src.ID, SecretRef: "ref-src-drop"}))
	require.NoError(t, cs.CreateSecret(ctx, &store.Secret{ID: uuid.NewString(), Key: "DROP_ME", Scope: store.ScopeUser, ScopeID: tgt.ID, SecretRef: "ref-tgt-drop"}))
	require.NoError(t, cs.CreateSecret(ctx, &store.Secret{ID: uuid.NewString(), Key: "RENAME_ME", Scope: store.ScopeUser, ScopeID: src.ID, SecretRef: "ref-src-ren"}))
	require.NoError(t, cs.CreateSecret(ctx, &store.Secret{ID: uuid.NewString(), Key: "RENAME_ME", Scope: store.ScopeUser, ScopeID: tgt.ID, SecretRef: "ref-tgt-ren"}))
	require.NoError(t, cs.CreateEnvVar(ctx, &store.EnvVar{ID: uuid.NewString(), Key: "ENV_DUP", Value: "src-val", Scope: store.ScopeUser, ScopeID: src.ID}))
	require.NoError(t, cs.CreateEnvVar(ctx, &store.EnvVar{ID: uuid.NewString(), Key: "ENV_DUP", Value: "tgt-val", Scope: store.ScopeUser, ScopeID: tgt.ID}))

	// Category 5: 1:1 DM between source and target + group conversation collision.
	dmConv, err := client.Conversation.Create().SetKind(conversation.KindDirect).SetSurface(conversation.SurfaceNative).SetProjectID(projID).Save(ctx)
	require.NoError(t, err)
	require.NoError(t, client.ConversationParticipant.Create().SetConversationID(dmConv.ID).SetPrincipalKind(conversationparticipant.PrincipalKindUser).SetPrincipalID(src.ID).Exec(ctx))
	require.NoError(t, client.ConversationParticipant.Create().SetConversationID(dmConv.ID).SetPrincipalKind(conversationparticipant.PrincipalKindUser).SetPrincipalID(tgt.ID).Exec(ctx))

	// Category 6: Single-row tables: voice_playback_leases (both exist -> target wins) & voice_proactive_preferences (only source -> moved).
	now := time.Now().UTC().Truncate(time.Microsecond)
	require.NoError(t, client.VoicePlaybackLease.Create().SetID(srcUID).SetDeviceID("d-src").SetHubInstanceID("h1").SetAcquiredAt(now).SetRenewedAt(now).SetExpiresAt(now.Add(time.Minute)).SetExpiresAtMs(now.Add(time.Minute).UnixMilli()).Exec(ctx))
	require.NoError(t, client.VoicePlaybackLease.Create().SetID(tgtUID).SetDeviceID("d-tgt").SetHubInstanceID("h1").SetAcquiredAt(now).SetRenewedAt(now).SetExpiresAt(now.Add(time.Minute)).SetExpiresAtMs(now.Add(time.Minute).UnixMilli()).Exec(ctx))
	require.NoError(t, client.VoiceProactivePreference.Create().SetID(srcUID).SetEnabled(true).Exec(ctx))

	// Inspect preview snapshot.
	snap, err := cs.InspectUserMergeState(ctx, src.ID, tgt.ID)
	require.NoError(t, err)
	assert.Empty(t, snap.SourceRunningAgentIDs)
	assert.Equal(t, 1, snap.Counts.Agents)
	assert.Equal(t, 2, snap.Counts.Secrets)
	assert.Len(t, snap.KeyConflicts, 3)       // DROP_ME, RENAME_ME, ENV_DUP
	assert.Len(t, snap.SingleRowConflicts, 1) // voice_playback_leases

	// Execute merge inside WithTx.
	var execRes *store.UserMergeExecResult
	err = cs.WithTx(ctx, func(tx store.Store) error {
		var txErr error
		execRes, txErr = tx.ExecuteUserMergeTx(ctx, store.UserMergeExecParams{
			SourceUserID: src.ID,
			TargetUserID: tgt.ID,
			ConflictResolutions: map[string]string{
				"secret:RENAME_ME": store.UserMergeConflictRenameSource,
			},
		})
		return txErr
	})
	require.NoError(t, err)
	assert.Equal(t, []string{"DROP_ME"}, execRes.DroppedSecretKeys)
	assert.NotEmpty(t, execRes.Renamed["secret"]["RENAME_ME"])
	assert.Equal(t, []string{dmConv.ID.String()}, execRes.HistoricalDMConversationIDs)

	// Verify post-merge invariants.
	gotSrc, err := cs.GetUser(ctx, src.ID)
	require.NoError(t, err)
	assert.Equal(t, store.UserStatusMerged, gotSrc.Status)
	assert.Equal(t, fmt.Sprintf("merged+%s@merged.invalid", src.ID), gotSrc.Email)

	// Identity moved with is_primary=false.
	tgtIDs, err := cs.GetExternalIdentitiesByUserID(ctx, tgt.ID)
	require.NoError(t, err)
	assert.Len(t, tgtIDs, 2)

	// Group membership promoted to owner.
	tgtGM, err := client.GroupMembership.Query().Where(groupmembership.GroupIDEQ(grp.ID), groupmembership.UserIDEQ(tgtUID)).Only(ctx)
	require.NoError(t, err)
	assert.Equal(t, groupmembership.RoleOwner, tgtGM.Role)

	// Builtin project role_binding kept higher project-owner with zero duplicate!
	tgtRBs, err := client.RoleBinding.Query().Where(rolebinding.PrincipalTypeEQ(rolebinding.PrincipalTypeUser), rolebinding.PrincipalIDEQ(tgt.ID)).WithRoleDefinition().All(ctx)
	require.NoError(t, err)
	require.Len(t, tgtRBs, 1)
	assert.Equal(t, "project-owner", tgtRBs[0].Edges.RoleDefinition.Name)

	// Agent owner_id, created_by, and ancestry[0] all re-parented to target!
	gotAg, err := client.Agent.Get(ctx, ag.ID)
	require.NoError(t, err)
	require.NotNil(t, gotAg.OwnerID)
	require.NotNil(t, gotAg.CreatedBy)
	assert.Equal(t, tgtUID, *gotAg.OwnerID)
	assert.Equal(t, tgtUID, *gotAg.CreatedBy)
	assert.Equal(t, []string{tgt.ID, "child"}, gotAg.Ancestry)

	// Schedule created_by and initiator_principal_id re-parented!
	gotSched, err := client.Schedule.Query().Where(schedule.IDEQ(sched.ID)).Only(ctx)
	require.NoError(t, err)
	assert.Equal(t, tgt.ID, gotSched.CreatedBy)
	require.NotNil(t, gotSched.InitiatorPrincipalID)
	assert.Equal(t, tgt.ID, *gotSched.InitiatorPrincipalID)

	// Voice single-row tables: lease kept target's device, proactive preference moved to target!
	gotLease, err := client.VoicePlaybackLease.Get(ctx, tgtUID)
	require.NoError(t, err)
	assert.Equal(t, "d-tgt", gotLease.DeviceID)
	_, err = client.VoicePlaybackLease.Query().Where(voiceplaybacklease.IDEQ(srcUID)).Only(ctx)
	assert.Error(t, err)

	gotPref, err := client.VoiceProactivePreference.Query().Where(voiceproactivepreference.IDEQ(tgtUID)).Only(ctx)
	require.NoError(t, err)
	assert.True(t, gotPref.Enabled)
}

func TestUserMergeStore_NotificationsPeriodDedupe(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)

	src := &store.User{ID: uuid.NewString(), Email: "notif-src@example.com", DisplayName: "Src", Role: store.UserRoleMember, Status: store.UserStatusActive}
	tgt := &store.User{ID: uuid.NewString(), Email: "notif-tgt@example.com", DisplayName: "Tgt", Role: store.UserRoleMember, Status: store.UserStatusActive}
	require.NoError(t, cs.CreateUser(ctx, src))
	require.NoError(t, cs.CreateUser(ctx, tgt))

	projID := uuid.New()
	require.NoError(t, client.Project.Create().SetID(projID).SetName("NP").SetSlug("np").SetOwnerID(tgt.ID).Exec(ctx))
	ag, err := client.Agent.Create().SetSlug("nag").SetName("Nag").SetProjectID(projID).SetStatus(agent.StatusStopped).Save(ctx)
	require.NoError(t, err)

	period := time.Now().UTC().Truncate(time.Microsecond)
	otherPeriod := period.Add(time.Minute)
	subSrc, err := client.NotificationSubscription.Create().
		SetProjectID(projID).SetScope("agent").SetAgentID(ag.ID).
		SetSubscriberType("user").SetSubscriberID(src.ID).SetTriggerActivities(`["WAITING_FOR_INPUT"]`).SetCreatedBy(src.ID).Save(ctx)
	require.NoError(t, err)
	subTgt, err := client.NotificationSubscription.Create().
		SetProjectID(projID).SetScope("agent").SetAgentID(ag.ID).
		SetSubscriberType("user").SetSubscriberID(tgt.ID).SetTriggerActivities(`["WAITING_FOR_INPUT"]`).SetCreatedBy(tgt.ID).Save(ctx)
	require.NoError(t, err)

	// Colliding per-period notification on source and target.
	require.NoError(t, client.Notification.Create().
		SetSubscriptionID(subSrc.ID).SetAgentID(ag.ID).SetProjectID(projID).
		SetSubscriberType("user").SetSubscriberID(src.ID).SetStatus("WAITING_FOR_INPUT").
		SetMessage("colliding").SetActivitySince(period).Exec(ctx))
	require.NoError(t, client.Notification.Create().
		SetSubscriptionID(subTgt.ID).SetAgentID(ag.ID).SetProjectID(projID).
		SetSubscriberType("user").SetSubscriberID(tgt.ID).SetStatus("WAITING_FOR_INPUT").
		SetMessage("target-kept").SetActivitySince(period).Exec(ctx))
	// Non-colliding per-period notification on source.
	require.NoError(t, client.Notification.Create().
		SetSubscriptionID(subSrc.ID).SetAgentID(ag.ID).SetProjectID(projID).
		SetSubscriberType("user").SetSubscriberID(src.ID).SetStatus("WAITING_FOR_INPUT").
		SetMessage("non-colliding").SetActivitySince(otherPeriod).Exec(ctx))

	var execRes *store.UserMergeExecResult
	err = cs.WithTx(ctx, func(tx store.Store) error {
		var txErr error
		execRes, txErr = tx.ExecuteUserMergeTx(ctx, store.UserMergeExecParams{
			SourceUserID: src.ID,
			TargetUserID: tgt.ID,
		})
		return txErr
	})
	require.NoError(t, err)
	assert.Equal(t, 1, execRes.Deduplicated["notifications"])
	assert.Equal(t, 1, execRes.Moved["notifications"])

	tgtNotifs, err := client.Notification.Query().
		Where(notification.SubscriberTypeEQ("user"), notification.SubscriberIDEQ(tgt.ID)).All(ctx)
	require.NoError(t, err)
	assert.Len(t, tgtNotifs, 2)
}

func TestUserMergeStore_BuiltinRoleBindingActivePrecedence(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)

	src := &store.User{ID: uuid.NewString(), Email: "rb-src@example.com", DisplayName: "Src", Role: store.UserRoleMember, Status: store.UserStatusActive}
	tgt := &store.User{ID: uuid.NewString(), Email: "rb-tgt@example.com", DisplayName: "Tgt", Role: store.UserRoleMember, Status: store.UserStatusActive}
	require.NoError(t, cs.CreateUser(ctx, src))
	require.NoError(t, cs.CreateUser(ctx, tgt))

	projID := uuid.New()
	require.NoError(t, client.Project.Create().SetID(projID).SetName("RP").SetSlug("rp").SetOwnerID(tgt.ID).Exec(ctx))

	rdOwner, err := client.RoleDefinition.Create().SetName("project-owner").SetScopeType("project").SetPermissions([]string{"*"}).Save(ctx)
	require.NoError(t, err)
	rdMember, err := client.RoleDefinition.Create().SetName("project-member").SetScopeType("project").SetPermissions([]string{"agent.read"}).Save(ctx)
	require.NoError(t, err)

	expired := time.Now().UTC().Add(-time.Hour)
	builtin := "builtin"
	// Source holds an EXPIRED project-owner builtin binding; target holds an ACTIVE project-member binding.
	require.NoError(t, client.RoleBinding.Create().
		SetRoleDefinitionID(rdOwner.ID).SetPrincipalType(rolebinding.PrincipalTypeUser).SetPrincipalID(src.ID).
		SetScopeType(rolebinding.ScopeTypeProject).SetScopeID(projID.String()).SetMembershipKind(builtin).
		SetExpiresAt(expired).Exec(ctx))
	require.NoError(t, client.RoleBinding.Create().
		SetRoleDefinitionID(rdMember.ID).SetPrincipalType(rolebinding.PrincipalTypeUser).SetPrincipalID(tgt.ID).
		SetScopeType(rolebinding.ScopeTypeProject).SetScopeID(projID.String()).SetMembershipKind(builtin).Exec(ctx))

	err = cs.WithTx(ctx, func(tx store.Store) error {
		_, txErr := tx.ExecuteUserMergeTx(ctx, store.UserMergeExecParams{
			SourceUserID: src.ID,
			TargetUserID: tgt.ID,
		})
		return txErr
	})
	require.NoError(t, err)

	tgtRBs, err := client.RoleBinding.Query().
		Where(rolebinding.PrincipalTypeEQ(rolebinding.PrincipalTypeUser), rolebinding.PrincipalIDEQ(tgt.ID)).
		WithRoleDefinition().All(ctx)
	require.NoError(t, err)
	require.Len(t, tgtRBs, 1)
	assert.Equal(t, "project-member", tgtRBs[0].Edges.RoleDefinition.Name)
	assert.Nil(t, tgtRBs[0].ExpiresAt)
}

func TestUserMergeStore_RenameSourceSecondaryCollision(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)

	src := &store.User{ID: uuid.NewString(), Email: "ren-src@example.com", DisplayName: "Src", Role: store.UserRoleMember, Status: store.UserStatusActive}
	tgt := &store.User{ID: uuid.NewString(), Email: "ren-tgt@example.com", DisplayName: "Tgt", Role: store.UserRoleMember, Status: store.UserStatusActive}
	require.NoError(t, cs.CreateUser(ctx, src))
	require.NoError(t, cs.CreateUser(ctx, tgt))

	shortID := src.ID[0:8]
	// Pre-populate target with BOTH primary AND primary-merged-<shortID> for env_var, template, skill, harness_config.
	require.NoError(t, cs.CreateEnvVar(ctx, &store.EnvVar{ID: uuid.NewString(), Key: "MY_ENV", Value: "s", Scope: store.ScopeUser, ScopeID: src.ID}))
	require.NoError(t, cs.CreateEnvVar(ctx, &store.EnvVar{ID: uuid.NewString(), Key: "MY_ENV", Value: "t", Scope: store.ScopeUser, ScopeID: tgt.ID}))
	require.NoError(t, cs.CreateEnvVar(ctx, &store.EnvVar{ID: uuid.NewString(), Key: "MY_ENV_MERGED_" + shortID, Value: "t2", Scope: store.ScopeUser, ScopeID: tgt.ID}))

	require.NoError(t, client.Template.Create().SetName("T").SetSlug("my-tpl").SetHarness("gemini").SetScope(store.ScopeUser).SetScopeID(src.ID).SetOwnerID(src.ID).Exec(ctx))
	require.NoError(t, client.Template.Create().SetName("T").SetSlug("my-tpl").SetHarness("gemini").SetScope(store.ScopeUser).SetScopeID(tgt.ID).SetOwnerID(tgt.ID).Exec(ctx))
	require.NoError(t, client.Template.Create().SetName("T2").SetSlug("my-tpl-merged-"+shortID).SetHarness("gemini").SetScope(store.ScopeUser).SetScopeID(tgt.ID).SetOwnerID(tgt.ID).Exec(ctx))

	require.NoError(t, client.Skill.Create().SetName("S").SetSlug("my-skill").SetScope(store.ScopeUser).SetScopeID(src.ID).SetOwnerID(src.ID).Exec(ctx))
	require.NoError(t, client.Skill.Create().SetName("S").SetSlug("my-skill").SetScope(store.ScopeUser).SetScopeID(tgt.ID).SetOwnerID(tgt.ID).Exec(ctx))
	require.NoError(t, client.Skill.Create().SetName("S2").SetSlug("my-skill-merged-"+shortID).SetScope(store.ScopeUser).SetScopeID(tgt.ID).SetOwnerID(tgt.ID).Exec(ctx))

	require.NoError(t, client.HarnessConfig.Create().SetName("H").SetSlug("my-hc").SetHarness("gemini").SetScope(store.ScopeUser).SetScopeID(src.ID).SetOwnerID(src.ID).Exec(ctx))
	require.NoError(t, client.HarnessConfig.Create().SetName("H").SetSlug("my-hc").SetHarness("gemini").SetScope(store.ScopeUser).SetScopeID(tgt.ID).SetOwnerID(tgt.ID).Exec(ctx))
	require.NoError(t, client.HarnessConfig.Create().SetName("H2").SetSlug("my-hc-merged-"+shortID).SetHarness("gemini").SetScope(store.ScopeUser).SetScopeID(tgt.ID).SetOwnerID(tgt.ID).Exec(ctx))

	var execRes *store.UserMergeExecResult
	err := cs.WithTx(ctx, func(tx store.Store) error {
		var txErr error
		execRes, txErr = tx.ExecuteUserMergeTx(ctx, store.UserMergeExecParams{
			SourceUserID: src.ID,
			TargetUserID: tgt.ID,
			ConflictResolutions: map[string]string{
				"env_var:MY_ENV":       store.UserMergeConflictRenameSource,
				"template:my-tpl":      store.UserMergeConflictRenameSource,
				"skill:my-skill":       store.UserMergeConflictRenameSource,
				"harness_config:my-hc": store.UserMergeConflictRenameSource,
			},
		})
		return txErr
	})
	require.NoError(t, err)
	assert.Contains(t, execRes.Renamed["env_var"]["MY_ENV"], "MY_ENV_MERGED_"+shortID+"_")
	assert.Contains(t, execRes.Renamed["template"]["my-tpl"], "my-tpl-merged-"+shortID+"-")
	assert.Contains(t, execRes.Renamed["skill"]["my-skill"], "my-skill-merged-"+shortID+"-")
	assert.Contains(t, execRes.Renamed["harness_config"]["my-hc"], "my-hc-merged-"+shortID+"-")
}

func TestUserMergeStore_GroupMembershipActiveWindowAndIssuancePreserved(t *testing.T) {
	ctx := context.Background()
	client := enttest.NewClient(t)
	cs := NewCompositeStore(client)

	src := &store.User{ID: uuid.NewString(), Email: "gm-src@example.com", DisplayName: "Src", Role: store.UserRoleMember, Status: store.UserStatusActive}
	tgt := &store.User{ID: uuid.NewString(), Email: "gm-tgt@example.com", DisplayName: "Tgt", Role: store.UserRoleMember, Status: store.UserStatusActive}
	require.NoError(t, cs.CreateUser(ctx, src))
	require.NoError(t, cs.CreateUser(ctx, tgt))
	srcUID := uuid.MustParse(src.ID)
	tgtUID := uuid.MustParse(tgt.ID)

	g1 := uuid.New()
	g2 := uuid.New()
	g3 := uuid.New()
	require.NoError(t, client.Group.Create().SetID(g1).SetName("G1").SetSlug("gm-g1").SetOwnerID(tgtUID).Exec(ctx))
	require.NoError(t, client.Group.Create().SetID(g2).SetName("G2").SetSlug("gm-g2").SetOwnerID(tgtUID).Exec(ctx))
	require.NoError(t, client.Group.Create().SetID(g3).SetName("G3").SetSlug("gm-g3").SetOwnerID(tgtUID).Exec(ctx))

	futureExp := time.Now().UTC().Add(2 * time.Hour).Truncate(time.Second)
	pastExp := time.Now().UTC().Add(-2 * time.Hour).Truncate(time.Second)
	issuanceID := "issuance-temp-owner-1"

	// Case 1: Active temporary/stamped source owner + active permanent target member.
	// Target must get owner while retaining source's expires_at and issuance_id (no laundering).
	require.NoError(t, client.GroupMembership.Create().
		SetGroupID(g1).SetUserID(srcUID).SetRole(groupmembership.RoleOwner).
		SetExpiresAt(futureExp).SetIssuanceID(issuanceID).Exec(ctx))
	require.NoError(t, client.GroupMembership.Create().
		SetGroupID(g1).SetUserID(tgtUID).SetRole(groupmembership.RoleMember).Exec(ctx))

	// Case 2: Expired source owner + active target member.
	// Target must stay member; expired source row must be deleted, not promoted.
	require.NoError(t, client.GroupMembership.Create().
		SetGroupID(g2).SetUserID(srcUID).SetRole(groupmembership.RoleOwner).
		SetExpiresAt(pastExp).Exec(ctx))
	require.NoError(t, client.GroupMembership.Create().
		SetGroupID(g2).SetUserID(tgtUID).SetRole(groupmembership.RoleMember).Exec(ctx))

	// Case 3: Active source member + expired target owner.
	// Target must receive active member; expired target row must be deleted and source re-parented.
	require.NoError(t, client.GroupMembership.Create().
		SetGroupID(g3).SetUserID(srcUID).SetRole(groupmembership.RoleMember).Exec(ctx))
	require.NoError(t, client.GroupMembership.Create().
		SetGroupID(g3).SetUserID(tgtUID).SetRole(groupmembership.RoleOwner).
		SetExpiresAt(pastExp).Exec(ctx))

	err := cs.WithTx(ctx, func(tx store.Store) error {
		_, txErr := tx.ExecuteUserMergeTx(ctx, store.UserMergeExecParams{
			SourceUserID: src.ID,
			TargetUserID: tgt.ID,
		})
		return txErr
	})
	require.NoError(t, err)

	// Verify Case 1.
	gm1, err := client.GroupMembership.Query().Where(groupmembership.GroupIDEQ(g1), groupmembership.UserIDEQ(tgtUID)).Only(ctx)
	require.NoError(t, err)
	assert.Equal(t, groupmembership.RoleOwner, gm1.Role)
	require.NotNil(t, gm1.ExpiresAt, "source expires_at must be preserved")
	assert.True(t, gm1.ExpiresAt.UTC().Equal(futureExp))
	require.NotNil(t, gm1.IssuanceID, "source issuance_id must be preserved")
	assert.Equal(t, issuanceID, *gm1.IssuanceID)

	// Verify Case 2.
	gm2, err := client.GroupMembership.Query().Where(groupmembership.GroupIDEQ(g2), groupmembership.UserIDEQ(tgtUID)).Only(ctx)
	require.NoError(t, err)
	assert.Equal(t, groupmembership.RoleMember, gm2.Role)
	assert.Nil(t, gm2.ExpiresAt)

	// Verify Case 3.
	gm3, err := client.GroupMembership.Query().Where(groupmembership.GroupIDEQ(g3), groupmembership.UserIDEQ(tgtUID)).Only(ctx)
	require.NoError(t, err)
	assert.Equal(t, groupmembership.RoleMember, gm3.Role)
	assert.Nil(t, gm3.ExpiresAt)

	// No memberships should remain on source.
	srcRemaining, err := client.GroupMembership.Query().Where(groupmembership.UserIDEQ(srcUID)).Count(ctx)
	require.NoError(t, err)
	assert.Equal(t, 0, srcRemaining)
}
