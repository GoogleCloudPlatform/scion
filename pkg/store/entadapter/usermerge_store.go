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

package entadapter

import (
	"context"
	"encoding/json"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"

	"entgo.io/ent/dialect"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/accessconstraint"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/agent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/agentdelegationgrant"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/agenthold"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/allowlistentry"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/apikey"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/chatlinkcode"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/commandrequest"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/commandrun"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/conduitprincipalepoch"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/conduitsession"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/conversation"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/conversationparticipant"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/decisionanswer"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/decisionfacetentry"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/delegatependingreply"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/delegationedge"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/entitlementbinding"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/envvar"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/externalidentity"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/gcpserviceaccount"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/group"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/groupmembership"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/harnessconfig"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/lifecyclehook"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/mcpauthattempt"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/mcpoauthaccesstoken"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/mcpoauthauthcode"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/mcpoauthgrant"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/mcpoauthrefreshtoken"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/message"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/messageaddressee"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/notification"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/notificationsubscription"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/personaldelegate"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/policybinding"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/project"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/projectprestarthook"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/projectvisitorexclusion"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/rolebinding"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/schedule"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/scheduledevent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/secretrequest"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/skill"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/skillinjection"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/subscriptiontemplate"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/template"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/testidentitylogincode"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/uploadsession"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/usagereservation"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/useraccesstoken"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/userdeletion"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/userexeccontainer"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/usermerge"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/userterminalworkspace"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voicecontinuation"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voicedevicepermission"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voicememoryentry"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voicememorystate"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voiceplaybackattempt"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voiceplaybacklease"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voiceproactivepreference"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voiceproactiverateevent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voiceproactiveupdate"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/voicesendintent"
	"github.com/GoogleCloudPlatform/scion/pkg/ent/webhookendpoint"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

// UserMergeStore implements store.UserMergeStore using Ent ORM.
type UserMergeStore struct {
	client *ent.Client
}

// NewUserMergeStore creates a new Ent-backed UserMergeStore.
func NewUserMergeStore(client *ent.Client) *UserMergeStore {
	return &UserMergeStore{client: client}
}

// execMergeSQL runs a parameterized UPDATE/DELETE statement through the Ent
// client's driver (which is transaction-scoped inside WithTx) using
// dialect-appropriate placeholders ($1/$2 on Postgres, ? on SQLite). Used only
// for Ent fields marked Immutable() that must be re-parented during user merge.
func execMergeSQL(ctx context.Context, client *ent.Client, query string, args ...any) error {
	if client.Driver().Dialect() == dialect.Postgres {
		var b strings.Builder
		argIdx := 1
		for i := 0; i < len(query); i++ {
			if query[i] == '?' {
				fmt.Fprintf(&b, "$%d", argIdx)
				argIdx++
			} else {
				b.WriteByte(query[i])
			}
		}
		query = b.String()
	}
	return client.Driver().Exec(ctx, query, args, nil)
}

func entUserMergeToStore(e *ent.UserMerge) store.UserMerge {
	out := store.UserMerge{
		ID:                  e.ID.String(),
		SourceUserID:        e.SourceUserID.String(),
		TargetUserID:        e.TargetUserID.String(),
		InitiatedByUserID:   e.InitiatedByUserID.String(),
		Mode:                string(e.Mode),
		Status:              string(e.Status),
		SourceEmailSnapshot: e.SourceEmailSnapshot,
		TargetEmailSnapshot: e.TargetEmailSnapshot,
		PreviewHash:         e.PreviewHash,
		ManifestJSON:        e.ManifestJSON,
		MergedAt:            e.MergedAt,
	}
	if e.InitiatedByIdentityID != nil {
		out.InitiatedByIdentityID = e.InitiatedByIdentityID.String()
	}
	if e.RolledBackAt != nil {
		t := *e.RolledBackAt
		out.RolledBackAt = &t
	}
	if e.RolledBackByUserID != nil {
		out.RolledBackByUserID = e.RolledBackByUserID.String()
	}
	return out
}

// CreateUserMerge persists a durable user_merges audit record.
func (s *UserMergeStore) CreateUserMerge(ctx context.Context, m *store.UserMerge) error {
	if m == nil {
		return fmt.Errorf("create user merge: %w: nil record", store.ErrInvalidInput)
	}
	srcUID, err := uuid.Parse(m.SourceUserID)
	if err != nil {
		return fmt.Errorf("invalid source user ID: %w", store.ErrInvalidInput)
	}
	tgtUID, err := uuid.Parse(m.TargetUserID)
	if err != nil {
		return fmt.Errorf("invalid target user ID: %w", store.ErrInvalidInput)
	}
	initUID, err := uuid.Parse(m.InitiatedByUserID)
	if err != nil {
		return fmt.Errorf("invalid initiated_by_user_id: %w", store.ErrInvalidInput)
	}
	id := uuid.New()
	if m.ID != "" {
		id, err = uuid.Parse(m.ID)
		if err != nil {
			return fmt.Errorf("invalid user merge ID: %w", store.ErrInvalidInput)
		}
	} else {
		m.ID = id.String()
	}
	mode := usermerge.Mode(m.Mode)
	if err := usermerge.ModeValidator(mode); err != nil {
		return fmt.Errorf("invalid merge mode %q: %w", m.Mode, store.ErrInvalidInput)
	}
	status := usermerge.StatusCompleted
	if m.Status != "" {
		status = usermerge.Status(m.Status)
		if err := usermerge.StatusValidator(status); err != nil {
			return fmt.Errorf("invalid merge status %q: %w", m.Status, store.ErrInvalidInput)
		}
	}
	mergedAt := m.MergedAt
	if mergedAt.IsZero() {
		mergedAt = time.Now().UTC()
	}
	mergedAt = mergedAt.UTC().Truncate(time.Microsecond)

	create := s.client.UserMerge.Create().
		SetID(id).
		SetSourceUserID(srcUID).
		SetTargetUserID(tgtUID).
		SetInitiatedByUserID(initUID).
		SetMode(mode).
		SetStatus(status).
		SetSourceEmailSnapshot(m.SourceEmailSnapshot).
		SetTargetEmailSnapshot(m.TargetEmailSnapshot).
		SetPreviewHash(m.PreviewHash).
		SetManifestJSON(m.ManifestJSON).
		SetMergedAt(mergedAt)
	if m.InitiatedByIdentityID != "" {
		initIDUUID, parseErr := uuid.Parse(m.InitiatedByIdentityID)
		if parseErr != nil {
			return fmt.Errorf("invalid initiated_by_identity_id: %w", store.ErrInvalidInput)
		}
		create.SetInitiatedByIdentityID(initIDUUID)
	}
	saved, err := create.Save(ctx)
	if err != nil {
		if isUniqueViolation(err) {
			return fmt.Errorf("user merge already exists for source: %w: %w", store.ErrAlreadyExists, err)
		}
		return fmt.Errorf("create user merge: %w", err)
	}
	m.MergedAt = saved.MergedAt
	m.Status = string(saved.Status)
	return nil
}

// GetUserMergeBySource returns the merge record for a merged source user.
func (s *UserMergeStore) GetUserMergeBySource(ctx context.Context, sourceUserID string) (*store.UserMerge, error) {
	srcUID, err := uuid.Parse(sourceUserID)
	if err != nil {
		return nil, store.ErrNotFound
	}
	row, err := s.client.UserMerge.Query().
		Where(usermerge.SourceUserIDEQ(srcUID)).
		Only(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, store.ErrNotFound
		}
		return nil, fmt.Errorf("get user merge by source: %w", err)
	}
	out := entUserMergeToStore(row)
	return &out, nil
}

// GetUserMergeBySourceEmail returns the most recent completed merge record
// whose source_email_snapshot matches sourceEmail (case-insensitive).
func (s *UserMergeStore) GetUserMergeBySourceEmail(ctx context.Context, sourceEmail string) (*store.UserMerge, error) {
	norm := strings.ToLower(strings.TrimSpace(sourceEmail))
	if norm == "" {
		return nil, store.ErrNotFound
	}
	row, err := s.client.UserMerge.Query().
		Where(
			usermerge.StatusEQ(usermerge.StatusCompleted),
			usermerge.SourceEmailSnapshotEqualFold(norm),
		).
		Order(ent.Desc(usermerge.FieldMergedAt), ent.Desc(usermerge.FieldID)).
		First(ctx)
	if err != nil {
		if ent.IsNotFound(err) {
			return nil, store.ErrNotFound
		}
		return nil, fmt.Errorf("get user merge by source email: %w", err)
	}
	out := entUserMergeToStore(row)
	return &out, nil
}

// ListUserMerges returns completed user merge audit records, newest first.
func (s *UserMergeStore) ListUserMerges(ctx context.Context, opts store.ListOptions) (*store.ListResult[store.UserMerge], error) {
	total, err := s.client.UserMerge.Query().Count(ctx)
	if err != nil {
		return nil, fmt.Errorf("count user merges: %w", err)
	}
	limit := opts.Limit
	if limit <= 0 {
		limit = 50
	}
	offset := 0
	if opts.Cursor != "" {
		if n, parseErr := strconv.Atoi(opts.Cursor); parseErr == nil && n > 0 {
			offset = n
		}
	}

	rows, err := s.client.UserMerge.Query().
		Order(ent.Desc(usermerge.FieldMergedAt), ent.Desc(usermerge.FieldID)).
		Offset(offset).
		Limit(limit).
		All(ctx)
	if err != nil {
		return nil, fmt.Errorf("list user merges: %w", err)
	}
	items := make([]store.UserMerge, 0, len(rows))
	for _, r := range rows {
		items = append(items, entUserMergeToStore(r))
	}
	var nextCursor string
	if offset+len(items) < total {
		nextCursor = fmt.Sprintf("%d", offset+len(items))
	}
	return &store.ListResult[store.UserMerge]{
		Items:      items,
		NextCursor: nextCursor,
		TotalCount: total,
	}, nil
}

func isRunningAgentForMerge(a *ent.Agent) bool {
	if a == nil || a.DeletedAt != nil {
		return false
	}
	switch a.Status {
	case agent.StatusRunning, agent.StatusStarting, agent.StatusProvisioning, agent.StatusCloning, agent.StatusStopping:
		return true
	}
	switch strings.ToLower(strings.TrimSpace(a.Phase)) {
	case "running", "starting", "provisioning", "cloning", "stopping":
		return true
	}
	return false
}

func agentBelongsToUser(a *ent.Agent, uid uuid.UUID, uidStr string) bool {
	if a == nil || a.DeletedAt != nil {
		return false
	}
	if a.OwnerID != nil && *a.OwnerID == uid {
		return true
	}
	if a.CreatedBy != nil && *a.CreatedBy == uid {
		return true
	}
	if len(a.Ancestry) > 0 && a.Ancestry[0] == uidStr {
		return true
	}
	return false
}

func builtinProjectRoleRank(roleName string) int {
	switch roleName {
	case "project-owner":
		return 3
	case "project-admin":
		return 2
	case "project-member":
		return 1
	default:
		return 0
	}
}

func groupRoleRank(r groupmembership.Role) int {
	switch r {
	case groupmembership.RoleOwner:
		return 3
	case groupmembership.RoleAdmin:
		return 2
	case groupmembership.RoleMember:
		return 1
	default:
		return 0
	}
}

func (s *UserMergeStore) loadRoleBindingDigests(ctx context.Context, userID string) ([]store.UserMergeRoleBindingDigest, error) {
	rows, err := s.client.RoleBinding.Query().
		Where(
			rolebinding.PrincipalTypeEQ(rolebinding.PrincipalTypeUser),
			rolebinding.PrincipalIDEQ(userID),
		).
		WithRoleDefinition().
		All(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]store.UserMergeRoleBindingDigest, 0, len(rows))
	for _, r := range rows {
		d := store.UserMergeRoleBindingDigest{
			ScopeType: string(r.ScopeType),
			ScopeID:   r.ScopeID,
		}
		if r.RoleDefinitionID != nil {
			d.RoleDefinitionID = r.RoleDefinitionID.String()
		}
		if r.Edges.RoleDefinition != nil {
			d.RoleName = r.Edges.RoleDefinition.Name
		}
		if r.MembershipKind != nil {
			d.MembershipKind = *r.MembershipKind
		}
		if r.NotBefore != nil {
			t := r.NotBefore.UTC()
			d.NotBefore = &t
		}
		if r.ExpiresAt != nil {
			t := r.ExpiresAt.UTC()
			d.ExpiresAt = &t
		}
		out = append(out, d)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].ScopeType != out[j].ScopeType {
			return out[i].ScopeType < out[j].ScopeType
		}
		if out[i].ScopeID != out[j].ScopeID {
			return out[i].ScopeID < out[j].ScopeID
		}
		if out[i].RoleDefinitionID != out[j].RoleDefinitionID {
			return out[i].RoleDefinitionID < out[j].RoleDefinitionID
		}
		return out[i].RoleName < out[j].RoleName
	})
	return out, nil
}

func (s *UserMergeStore) loadGroupMembershipDigests(ctx context.Context, uid uuid.UUID) ([]store.UserMergeGroupMembershipDigest, error) {
	rows, err := s.client.GroupMembership.Query().
		Where(groupmembership.UserIDEQ(uid)).
		All(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]store.UserMergeGroupMembershipDigest, 0, len(rows))
	for _, r := range rows {
		out = append(out, store.UserMergeGroupMembershipDigest{
			GroupID: r.GroupID.String(),
			Role:    string(r.Role),
		})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].GroupID != out[j].GroupID {
			return out[i].GroupID < out[j].GroupID
		}
		return out[i].Role < out[j].Role
	})
	return out, nil
}

// InspectUserMergeState computes a read-only dry-run snapshot of all entities
// and conflicts for merging sourceUserID into targetUserID.
func (s *UserMergeStore) InspectUserMergeState(ctx context.Context, sourceUserID, targetUserID string) (*store.UserMergeSnapshot, error) {
	srcUID, err := uuid.Parse(sourceUserID)
	if err != nil {
		return nil, fmt.Errorf("invalid source user ID: %w", store.ErrNotFound)
	}
	tgtUID, err := uuid.Parse(targetUserID)
	if err != nil {
		return nil, fmt.Errorf("invalid target user ID: %w", store.ErrNotFound)
	}

	us := NewUserStore(s.client)
	srcUser, err := us.GetUser(ctx, sourceUserID)
	if err != nil {
		return nil, err
	}
	tgtUser, err := us.GetUser(ctx, targetUserID)
	if err != nil {
		return nil, err
	}

	eis := NewExternalIdentityStore(s.client)
	srcIDs, err := eis.GetExternalIdentitiesByUserID(ctx, sourceUserID)
	if err != nil {
		return nil, err
	}
	tgtIDs, err := eis.GetExternalIdentitiesByUserID(ctx, targetUserID)
	if err != nil {
		return nil, err
	}

	snap := &store.UserMergeSnapshot{
		Source:           srcUser,
		Target:           tgtUser,
		SourceIdentities: srcIDs,
		TargetIdentities: tgtIDs,
	}
	for _, b := range srcIDs {
		if b != nil && b.Provider == "federation" {
			snap.SourceHasFederation = true
		} else if b != nil {
			snap.Counts.Identities++
		}
	}
	for _, b := range tgtIDs {
		if b != nil && b.Provider == "federation" {
			snap.TargetHasFederation = true
		}
	}

	snap.SourceHasActiveDeletion, err = s.client.UserDeletion.Query().Where(userdeletion.UserIDEQ(srcUID)).Exist(ctx)
	if err != nil {
		return nil, err
	}
	snap.TargetHasActiveDeletion, err = s.client.UserDeletion.Query().Where(userdeletion.UserIDEQ(tgtUID)).Exist(ctx)
	if err != nil {
		return nil, err
	}

	// Category 1: Credentials to revoke.
	uatCnt, _ := s.client.UserAccessToken.Query().Where(useraccesstoken.UserIDEQ(srcUID), useraccesstoken.RevokedEQ(false)).Count(ctx)
	apiCnt, _ := s.client.ApiKey.Query().Where(apikey.UserIDEQ(srcUID), apikey.RevokedEQ(false)).Count(ctx)
	mcpGrantCnt, _ := s.client.MCPOAuthGrant.Query().Where(mcpoauthgrant.UserIDEQ(srcUID), mcpoauthgrant.RevokedEQ(false)).Count(ctx)
	mcpTokCnt, _ := s.client.MCPOAuthAccessToken.Query().Where(mcpoauthaccesstoken.UserIDEQ(srcUID), mcpoauthaccesstoken.RevokedEQ(false)).Count(ctx)
	mcpRefCnt, _ := s.client.MCPOAuthRefreshToken.Query().Where(mcpoauthrefreshtoken.UserIDEQ(srcUID), mcpoauthrefreshtoken.RevokedEQ(false)).Count(ctx)
	snap.Counts.CredentialsRevoked = uatCnt + apiCnt + mcpGrantCnt + mcpTokCnt + mcpRefCnt

	// Category 2: Roles, groups, policies, constraints, entitlements, exclusions.
	snap.SourceRoleBindings, err = s.loadRoleBindingDigests(ctx, sourceUserID)
	if err != nil {
		return nil, err
	}
	snap.TargetRoleBindings, err = s.loadRoleBindingDigests(ctx, targetUserID)
	if err != nil {
		return nil, err
	}
	snap.Counts.RoleBindings = len(snap.SourceRoleBindings)

	snap.SourceGroupMemberships, err = s.loadGroupMembershipDigests(ctx, srcUID)
	if err != nil {
		return nil, err
	}
	snap.TargetGroupMemberships, err = s.loadGroupMembershipDigests(ctx, tgtUID)
	if err != nil {
		return nil, err
	}
	snap.Counts.GroupMemberships = len(snap.SourceGroupMemberships)

	snap.Counts.OwnedGroups, _ = s.client.Group.Query().Where(group.OwnerIDEQ(srcUID)).Count(ctx)
	snap.Counts.PolicyBindings, _ = s.client.PolicyBinding.Query().Where(policybinding.UserIDEQ(srcUID)).Count(ctx)
	snap.Counts.AccessConstraints, _ = s.client.AccessConstraint.Query().
		Where(accessconstraint.SubjectPrincipalTypeEQ("user"), accessconstraint.SubjectPrincipalIDEQ(sourceUserID)).Count(ctx)
	snap.Counts.EntitlementBindings, _ = s.client.EntitlementBinding.Query().
		Where(entitlementbinding.SubjectTypeEQ(entitlementbinding.SubjectTypeUser), entitlementbinding.SubjectIDEQ(sourceUserID)).Count(ctx)
	snap.Counts.UsageReservations, _ = s.client.UsageReservation.Query().Where(usagereservation.SubjectIDEQ(sourceUserID)).Count(ctx)
	snap.Counts.VisitorExclusions, _ = s.client.ProjectVisitorExclusion.Query().Where(projectvisitorexclusion.UserIDEQ(sourceUserID)).Count(ctx)

	// Category 3: Agents (including running-agent check), projects, delegations, automations.
	allAgents, err := s.client.Agent.Query().Where(agent.DeletedAtIsNil()).All(ctx)
	if err != nil {
		return nil, err
	}
	for _, a := range allAgents {
		if !agentBelongsToUser(a, srcUID, sourceUserID) {
			continue
		}
		snap.Counts.Agents++
		if isRunningAgentForMerge(a) {
			snap.SourceRunningAgentIDs = append(snap.SourceRunningAgentIDs, a.ID.String())
		}
	}
	sort.Strings(snap.SourceRunningAgentIDs)

	snap.Counts.Projects, _ = s.client.Project.Query().Where(project.OwnerIDEQ(sourceUserID)).Count(ctx)
	snap.Counts.DelegationEdges, _ = s.client.DelegationEdge.Query().
		Where(delegationedge.DelegatorTypeEQ(delegationedge.DelegatorTypeUser), delegationedge.DelegatorIDEQ(sourceUserID)).Count(ctx)
	snap.Counts.DelegationGrantsRevoked, _ = s.client.AgentDelegationGrant.Query().
		Where(agentdelegationgrant.IssuerUserIDEQ(sourceUserID), agentdelegationgrant.RevokedAtIsNil()).Count(ctx)
	snap.Counts.AgentHolds, _ = s.client.AgentHold.Query().
		Where(agenthold.RootPrincipalTypeEQ("user"), agenthold.RootPrincipalIDEQ(sourceUserID)).Count(ctx)

	schedCnt, _ := s.client.Schedule.Query().Where(schedule.Or(schedule.CreatedByEQ(sourceUserID), schedule.And(schedule.InitiatorPrincipalKindEQ("user"), schedule.InitiatorPrincipalIDEQ(sourceUserID)))).Count(ctx)
	evCnt, _ := s.client.ScheduledEvent.Query().Where(scheduledevent.Or(scheduledevent.CreatedByEQ(sourceUserID), scheduledevent.And(scheduledevent.InitiatorPrincipalKindEQ("user"), scheduledevent.InitiatorPrincipalIDEQ(sourceUserID)))).Count(ctx)
	trigCnt, _ := s.client.Trigger.Query().Where(trigger.Or(trigger.CreatedByEQ(sourceUserID), trigger.And(trigger.InitiatorPrincipalKindEQ("user"), trigger.InitiatorPrincipalIDEQ(sourceUserID)))).Count(ctx)
	whCnt, _ := s.client.WebhookEndpoint.Query().Where(webhookendpoint.Or(webhookendpoint.CreatedByEQ(sourceUserID), webhookendpoint.And(webhookendpoint.OwnerPrincipalKindEQ("user"), webhookendpoint.OwnerPrincipalIDEQ(sourceUserID)))).Count(ctx)
	lhCnt, _ := s.client.LifecycleHook.Query().Where(lifecyclehook.CreatedByEQ(sourceUserID)).Count(ctx)
	stCnt, _ := s.client.SubscriptionTemplate.Query().Where(subscriptiontemplate.CreatedByEQ(sourceUserID)).Count(ctx)
	pshCnt, _ := s.client.ProjectPreStartHook.Query().Where(projectprestarthook.CreatedByEQ(sourceUserID)).Count(ctx)
	gsaCnt, _ := s.client.GCPServiceAccount.Query().Where(gcpserviceaccount.CreatedByEQ(sourceUserID)).Count(ctx)
	upCnt, _ := s.client.UploadSession.Query().Where(uploadsession.OwnerIDEQ(sourceUserID)).Count(ctx)
	snap.Counts.Automations = schedCnt + evCnt + trigCnt + whCnt + lhCnt + stCnt + pshCnt + gsaCnt + upCnt

	// Category 4: User-scoped config & key collisions (names only, never secret values!).
	if err := s.collectKeyConflicts(ctx, sourceUserID, targetUserID, snap); err != nil {
		return nil, err
	}

	// Category 5: Messaging, conversations, notifications, decisions.
	snap.Counts.Conversations, _ = s.client.ConversationParticipant.Query().
		Where(conversationparticipant.PrincipalKindEQ(conversationparticipant.PrincipalKindUser), conversationparticipant.PrincipalIDEQ(sourceUserID)).Count(ctx)
	snap.Counts.Messages, _ = s.client.Message.Query().
		Where(message.Or(message.SenderIDEQ(sourceUserID), message.RecipientIDEQ(sourceUserID), message.AuthorizingUserIDEQ(sourceUserID))).Count(ctx)
	notifCnt, _ := s.client.Notification.Query().Where(notification.SubscriberTypeEQ("user"), notification.SubscriberIDEQ(sourceUserID)).Count(ctx)
	notifSubCnt, _ := s.client.NotificationSubscription.Query().Where(notificationsubscription.SubscriberTypeEQ("user"), notificationsubscription.SubscriberIDEQ(sourceUserID)).Count(ctx)
	snap.Counts.Notifications = notifCnt + notifSubCnt

	daCnt, _ := s.client.DecisionAnswer.Query().Where(decisionanswer.Or(decisionanswer.AnsweredByUserIDEQ(sourceUserID), decisionanswer.AuthorizingUserIDEQ(sourceUserID))).Count(ctx)
	dfCnt, _ := s.client.DecisionFacetEntry.Query().Where(decisionfacetentry.ActorIDEQ(sourceUserID)).Count(ctx)
	crCnt, _ := s.client.CommandRequest.Query().Where(commandrequest.Or(commandrequest.ApproverUserIDEQ(sourceUserID), commandrequest.ResolvedByUserIDEQ(sourceUserID))).Count(ctx)
	crunCnt, _ := s.client.CommandRun.Query().Where(commandrun.ApproverUserIDEQ(sourceUserID)).Count(ctx)
	srCnt, _ := s.client.SecretRequest.Query().Where(secretrequest.ResolvedByUserIDEQ(sourceUserID)).Count(ctx)
	clcCnt, _ := s.client.ChatLinkCode.Query().Where(chatlinkcode.UserIDEQ(sourceUserID)).Count(ctx)
	snap.Counts.DecisionsAndRequests = daCnt + dfCnt + crCnt + crunCnt + srCnt + clcCnt

	// Category 6: Single-row per-user tables & voice records.
	if err := s.collectSingleRowConflicts(ctx, srcUID, tgtUID, snap); err != nil {
		return nil, err
	}

	return snap, nil
}

func (s *UserMergeStore) collectKeyConflicts(ctx context.Context, sourceID, targetID string, snap *store.UserMergeSnapshot) error {
	srcSecrets, err := s.client.Secret.Query().Where(secret.ScopeEQ(store.ScopeUser), secret.ScopeIDEQ(sourceID)).All(ctx)
	if err != nil {
		return err
	}
	tgtSecrets, err := s.client.Secret.Query().Where(secret.ScopeEQ(store.ScopeUser), secret.ScopeIDEQ(targetID)).All(ctx)
	if err != nil {
		return err
	}
	snap.Counts.Secrets = len(srcSecrets)
	tgtSecretKeys := make(map[string]struct{}, len(tgtSecrets))
	for _, r := range tgtSecrets {
		tgtSecretKeys[r.Key] = struct{}{}
	}
	for _, r := range srcSecrets {
		if _, dup := tgtSecretKeys[r.Key]; dup {
			snap.KeyConflicts = append(snap.KeyConflicts, store.UserMergeKeyConflict{
				Category:          "secret",
				Key:               r.Key,
				DefaultResolution: store.UserMergeConflictKeepTarget,
			})
		}
	}

	srcEnvs, err := s.client.EnvVar.Query().Where(envvar.ScopeEQ(store.ScopeUser), envvar.ScopeIDEQ(sourceID)).All(ctx)
	if err != nil {
		return err
	}
	tgtEnvs, err := s.client.EnvVar.Query().Where(envvar.ScopeEQ(store.ScopeUser), envvar.ScopeIDEQ(targetID)).All(ctx)
	if err != nil {
		return err
	}
	snap.Counts.EnvVars = len(srcEnvs)
	tgtEnvKeys := make(map[string]struct{}, len(tgtEnvs))
	for _, r := range tgtEnvs {
		tgtEnvKeys[r.Key] = struct{}{}
	}
	for _, r := range srcEnvs {
		if _, dup := tgtEnvKeys[r.Key]; dup {
			snap.KeyConflicts = append(snap.KeyConflicts, store.UserMergeKeyConflict{
				Category:          "env_var",
				Key:               r.Key,
				DefaultResolution: store.UserMergeConflictKeepTarget,
			})
		}
	}

	srcTpls, err := s.client.Template.Query().Where(template.ScopeEQ(store.ScopeUser), template.ScopeIDEQ(sourceID)).All(ctx)
	if err != nil {
		return err
	}
	tgtTpls, err := s.client.Template.Query().Where(template.ScopeEQ(store.ScopeUser), template.ScopeIDEQ(targetID)).All(ctx)
	if err != nil {
		return err
	}
	snap.Counts.Templates = len(srcTpls)
	tgtTplSlugs := make(map[string]struct{}, len(tgtTpls))
	for _, r := range tgtTpls {
		tgtTplSlugs[r.Slug] = struct{}{}
	}
	for _, r := range srcTpls {
		if _, dup := tgtTplSlugs[r.Slug]; dup {
			snap.KeyConflicts = append(snap.KeyConflicts, store.UserMergeKeyConflict{
				Category:          "template",
				Key:               r.Slug,
				DefaultResolution: store.UserMergeConflictKeepTarget,
			})
		}
	}

	srcSkills, err := s.client.Skill.Query().Where(skill.ScopeEQ(store.ScopeUser), skill.ScopeIDEQ(sourceID)).All(ctx)
	if err != nil {
		return err
	}
	tgtSkills, err := s.client.Skill.Query().Where(skill.ScopeEQ(store.ScopeUser), skill.ScopeIDEQ(targetID)).All(ctx)
	if err != nil {
		return err
	}
	snap.Counts.Skills = len(srcSkills)
	tgtSkillSlugs := make(map[string]struct{}, len(tgtSkills))
	for _, r := range tgtSkills {
		tgtSkillSlugs[r.Slug] = struct{}{}
	}
	for _, r := range srcSkills {
		if _, dup := tgtSkillSlugs[r.Slug]; dup {
			snap.KeyConflicts = append(snap.KeyConflicts, store.UserMergeKeyConflict{
				Category:          "skill",
				Key:               r.Slug,
				DefaultResolution: store.UserMergeConflictKeepTarget,
			})
		}
	}

	srcHCs, err := s.client.HarnessConfig.Query().Where(harnessconfig.ScopeEQ(store.ScopeUser), harnessconfig.ScopeIDEQ(sourceID)).All(ctx)
	if err != nil {
		return err
	}
	tgtHCs, err := s.client.HarnessConfig.Query().Where(harnessconfig.ScopeEQ(store.ScopeUser), harnessconfig.ScopeIDEQ(targetID)).All(ctx)
	if err != nil {
		return err
	}
	snap.Counts.HarnessConfigs = len(srcHCs)
	tgtHCSlugs := make(map[string]struct{}, len(tgtHCs))
	for _, r := range tgtHCs {
		tgtHCSlugs[r.Slug] = struct{}{}
	}
	for _, r := range srcHCs {
		if _, dup := tgtHCSlugs[r.Slug]; dup {
			snap.KeyConflicts = append(snap.KeyConflicts, store.UserMergeKeyConflict{
				Category:          "harness_config",
				Key:               r.Slug,
				DefaultResolution: store.UserMergeConflictKeepTarget,
			})
		}
	}

	snap.Counts.SkillInjections, _ = s.client.SkillInjection.Query().Where(skillinjection.ScopeEQ(store.ScopeUser), skillinjection.ScopeIDEQ(sourceID)).Count(ctx)

	sort.Slice(snap.KeyConflicts, func(i, j int) bool {
		if snap.KeyConflicts[i].Category != snap.KeyConflicts[j].Category {
			return snap.KeyConflicts[i].Category < snap.KeyConflicts[j].Category
		}
		return snap.KeyConflicts[i].Key < snap.KeyConflicts[j].Key
	})
	return nil
}

func (s *UserMergeStore) collectSingleRowConflicts(ctx context.Context, srcUID, tgtUID uuid.UUID, snap *store.UserMergeSnapshot) error {
	checkSingle := func(table string, srcExists, tgtExists, active bool, warning string) {
		if srcExists {
			snap.Counts.SingleRowTables++
			if tgtExists {
				snap.SingleRowConflicts = append(snap.SingleRowConflicts, store.UserMergeSingleRowConflict{
					Table:        table,
					SourceActive: active,
					Warning:      warning,
				})
			}
		}
	}

	srcUTW, _ := s.client.UserTerminalWorkspace.Query().Where(userterminalworkspace.UserIDEQ(srcUID)).Exist(ctx)
	tgtUTW, _ := s.client.UserTerminalWorkspace.Query().Where(userterminalworkspace.UserIDEQ(tgtUID)).Exist(ctx)
	checkSingle("user_terminal_workspaces", srcUTW, tgtUTW, false, "Target terminal workspace will be kept; source workspace state will be dropped.")

	srcUEC, _ := s.client.UserExecContainer.Query().Where(userexeccontainer.UserIDEQ(srcUID)).Exist(ctx)
	tgtUEC, _ := s.client.UserExecContainer.Query().Where(userexeccontainer.UserIDEQ(tgtUID)).Exist(ctx)
	checkSingle("user_exec_containers", srcUEC, tgtUEC, srcUEC, "Both profiles have an execution container; source container record will be dropped in favor of target.")

	srcPD, _ := s.client.PersonalDelegate.Query().Where(personaldelegate.OwnerUserIDEQ(srcUID)).Exist(ctx)
	tgtPD, _ := s.client.PersonalDelegate.Query().Where(personaldelegate.OwnerUserIDEQ(tgtUID)).Exist(ctx)
	checkSingle("personal_delegates", srcPD, tgtPD, srcPD, "Both profiles have a personal delegate; source delegate record will be dropped in favor of target.")

	srcVMS, _ := s.client.VoiceMemoryState.Query().Where(voicememorystate.OwnerUserIDEQ(srcUID)).Exist(ctx)
	tgtVMS, _ := s.client.VoiceMemoryState.Query().Where(voicememorystate.OwnerUserIDEQ(tgtUID)).Exist(ctx)
	checkSingle("voice_memory_state", srcVMS, tgtVMS, false, "Target voice memory state will be kept; source state will be dropped.")

	srcVPL, _ := s.client.VoicePlaybackLease.Query().Where(voiceplaybacklease.IDEQ(srcUID)).Exist(ctx)
	tgtVPL, _ := s.client.VoicePlaybackLease.Query().Where(voiceplaybacklease.IDEQ(tgtUID)).Exist(ctx)
	checkSingle("voice_playback_leases", srcVPL, tgtVPL, false, "Target voice playback lease will be kept; source lease will be dropped.")

	srcVPP, _ := s.client.VoiceProactivePreference.Query().Where(voiceproactivepreference.IDEQ(srcUID)).Exist(ctx)
	tgtVPP, _ := s.client.VoiceProactivePreference.Query().Where(voiceproactivepreference.IDEQ(tgtUID)).Exist(ctx)
	checkSingle("voice_proactive_preferences", srcVPP, tgtVPP, false, "Target voice proactive preferences will be kept; source preferences will be dropped.")

	vmeCnt, _ := s.client.VoiceMemoryEntry.Query().Where(voicememoryentry.OwnerUserIDEQ(srcUID)).Count(ctx)
	vdpCnt, _ := s.client.VoiceDevicePermission.Query().Where(voicedevicepermission.OwnerUserIDEQ(srcUID)).Count(ctx)
	vcCnt, _ := s.client.VoiceContinuation.Query().Where(voicecontinuation.OwnerUserIDEQ(srcUID)).Count(ctx)
	vpuCnt, _ := s.client.VoiceProactiveUpdate.Query().Where(voiceproactiveupdate.OwnerUserIDEQ(srcUID)).Count(ctx)
	vprCnt, _ := s.client.VoiceProactiveRateEvent.Query().Where(voiceproactiverateevent.OwnerUserIDEQ(srcUID)).Count(ctx)
	vsiCnt, _ := s.client.VoiceSendIntent.Query().Where(voicesendintent.OwnerUserIDEQ(srcUID)).Count(ctx)
	vpaCnt, _ := s.client.VoicePlaybackAttempt.Query().Where(voiceplaybackattempt.OwnerUserIDEQ(srcUID)).Count(ctx)
	mcpCnt, _ := s.client.MCPAuthAttempt.Query().Where(mcpauthattempt.OwnerUserIDEQ(srcUID)).Count(ctx)
	dprCnt, _ := s.client.DelegatePendingReply.Query().Where(delegatependingreply.OwnerUserIDEQ(srcUID)).Count(ctx)
	snap.Counts.VoiceRecords = vmeCnt + vdpCnt + vcCnt + vpuCnt + vprCnt + vsiCnt + vpaCnt + mcpCnt + dprCnt
	return nil
}

// ExecuteUserMergeTx performs all 7 categories of duplicate-user merge
// mutations inside the caller's dual-locked WithTx transaction. Every
// unique-constrained table is pre-checked/deduplicated before UPDATE so
// PostgreSQL transactions never abort on unique-key collisions.
func (s *UserMergeStore) ExecuteUserMergeTx(ctx context.Context, params store.UserMergeExecParams) (*store.UserMergeExecResult, error) {
	srcUID, err := uuid.Parse(params.SourceUserID)
	if err != nil {
		return nil, fmt.Errorf("invalid source user ID: %w", store.ErrInvalidInput)
	}
	tgtUID, err := uuid.Parse(params.TargetUserID)
	if err != nil {
		return nil, fmt.Errorf("invalid target user ID: %w", store.ErrInvalidInput)
	}
	if srcUID == tgtUID {
		return nil, fmt.Errorf("source and target user IDs must differ: %w", store.ErrInvalidInput)
	}

	now := time.Now().UTC().Truncate(time.Microsecond)
	shortID := strings.ReplaceAll(srcUID.String(), "-", "")[:8]
	srcID := params.SourceUserID
	tgtID := params.TargetUserID

	res := &store.UserMergeExecResult{
		Moved:        make(map[string]int),
		Deduplicated: make(map[string]int),
		Dropped:      make(map[string]int),
		Renamed:      make(map[string]map[string]string),
		Revoked:      make(map[string]int),
	}
	addRenamed := func(cat, oldKey, newKey string) {
		if res.Renamed[cat] == nil {
			res.Renamed[cat] = make(map[string]string)
		}
		res.Renamed[cat][oldKey] = newKey
	}
	resolutionFor := func(cat, key string) string {
		if params.ConflictResolutions != nil {
			if v := params.ConflictResolutions[cat+":"+key]; v == store.UserMergeConflictRenameSource {
				return store.UserMergeConflictRenameSource
			}
		}
		return store.UserMergeConflictKeepTarget
	}

	// Load source user before tombstoning to capture original email for allow_list cleanup.
	srcUserRow, err := s.client.User.Get(ctx, srcUID)
	if err != nil {
		return nil, mapError(err)
	}

	// --- Category 1: Identities & Credentials ---
	if err := s.mergeIdentitiesAndCredentialsTx(ctx, srcUID, tgtUID, srcID, now, res); err != nil {
		return nil, fmt.Errorf("merge category 1 (identities/credentials): %w", err)
	}

	// --- Category 2: Roles, Groups & Access Control ---
	if err := s.mergeRolesAndGroupsTx(ctx, srcUID, tgtUID, srcID, tgtID, shortID, now, res); err != nil {
		return nil, fmt.Errorf("merge category 2 (roles/groups): %w", err)
	}

	// --- Category 3: Agents, Projects & Delegations ---
	if err := s.mergeAgentsProjectsDelegationsTx(ctx, srcUID, tgtUID, srcID, tgtID, now, res); err != nil {
		return nil, fmt.Errorf("merge category 3 (agents/projects/delegations): %w", err)
	}

	// --- Category 4: User-Scoped Configuration ---
	if err := s.mergeUserScopedConfigTx(ctx, srcID, tgtID, tgtUID, shortID, resolutionFor, addRenamed, res); err != nil {
		return nil, fmt.Errorf("merge category 4 (user-scoped config): %w", err)
	}

	// --- Category 5: Messaging, Conversations & Decisions ---
	if err := s.mergeMessagingAndDecisionsTx(ctx, srcID, tgtID, now, res); err != nil {
		return nil, fmt.Errorf("merge category 5 (messaging/decisions): %w", err)
	}

	// --- Category 6: Single-Row Per-User State, Voice & Preferences ---
	if err := s.mergeSingleRowAndVoiceTx(ctx, srcUID, tgtUID, params.MergedPreferences, res); err != nil {
		return nil, fmt.Errorf("merge category 6 (single-row/voice): %w", err)
	}

	// --- Category 7: Allow-list cleanup & Atomic Tombstone (PR3-SEC-2) ---
	if origEmail := strings.ToLower(strings.TrimSpace(srcUserRow.Email)); origEmail != "" {
		if n, delErr := s.client.AllowListEntry.Delete().Where(allowlistentry.EmailEqualFold(origEmail)).Exec(ctx); delErr == nil && n > 0 {
			res.Dropped["allow_list"] += n
		}
	}
	if err := NewUserStore(s.client).MarkUserMerged(ctx, srcID); err != nil {
		return nil, fmt.Errorf("tombstone source user: %w", err)
	}

	return res, nil
}

func (s *UserMergeStore) mergeIdentitiesAndCredentialsTx(ctx context.Context, srcUID, tgtUID uuid.UUID, srcID string, now time.Time, res *store.UserMergeExecResult) error {
	// Move external_identities to target with is_primary = false.
	srcIDs, err := s.client.ExternalIdentity.Query().Where(externalidentity.UserIDEQ(srcUID)).All(ctx)
	if err != nil {
		return err
	}
	for _, b := range srcIDs {
		if err := s.client.ExternalIdentity.UpdateOneID(b.ID).
			SetUserID(tgtUID).
			SetIsPrimary(false).
			SetUpdatedAt(now).
			Exec(ctx); err != nil {
			return err
		}
		res.Moved["external_identities"]++
	}

	// Revoke all source credentials (never silently transfer tokens/grants).
	if n, err := s.client.UserAccessToken.Update().Where(useraccesstoken.UserIDEQ(srcUID), useraccesstoken.RevokedEQ(false)).SetRevoked(true).Save(ctx); err != nil {
		return err
	} else if n > 0 {
		res.Revoked["user_access_tokens"] += n
	}
	if n, err := s.client.ApiKey.Update().Where(apikey.UserIDEQ(srcUID), apikey.RevokedEQ(false)).SetRevoked(true).Save(ctx); err != nil {
		return err
	} else if n > 0 {
		res.Revoked["api_keys"] += n
	}
	if n, err := s.client.MCPOAuthGrant.Update().Where(mcpoauthgrant.UserIDEQ(srcUID), mcpoauthgrant.RevokedEQ(false)).SetRevoked(true).SetRevokedAt(now).Save(ctx); err != nil {
		return err
	} else if n > 0 {
		res.Revoked["mcp_oauth_grants"] += n
	}
	if n, err := s.client.MCPOAuthAccessToken.Update().Where(mcpoauthaccesstoken.UserIDEQ(srcUID), mcpoauthaccesstoken.RevokedEQ(false)).SetRevoked(true).Save(ctx); err != nil {
		return err
	} else if n > 0 {
		res.Revoked["mcp_oauth_access_tokens"] += n
	}
	if n, err := s.client.MCPOAuthRefreshToken.Update().Where(mcpoauthrefreshtoken.UserIDEQ(srcUID), mcpoauthrefreshtoken.RevokedEQ(false)).SetRevoked(true).Save(ctx); err != nil {
		return err
	} else if n > 0 {
		res.Revoked["mcp_oauth_refresh_tokens"] += n
	}
	if n, err := s.client.MCPOAuthAuthCode.Delete().Where(mcpoauthauthcode.UserIDEQ(srcUID)).Exec(ctx); err != nil {
		return err
	} else if n > 0 {
		res.Revoked["mcp_oauth_auth_codes"] += n
	}

	// Invalidate conduit sessions, bump conduit_principal_epoch, drop test login codes.
	if n, err := s.client.ConduitSession.Delete().Where(conduitsession.PrincipalIDEQ(srcID)).Exec(ctx); err != nil {
		return err
	} else if n > 0 {
		res.Revoked["conduit_sessions"] += n
	}
	epochRows, err := s.client.ConduitPrincipalEpoch.Query().
		Where(conduitprincipalepoch.PrincipalKindEQ("user"), conduitprincipalepoch.PrincipalIDEQ(srcID)).
		All(ctx)
	if err != nil {
		return err
	}
	if len(epochRows) > 0 {
		for _, er := range epochRows {
			if err := s.client.ConduitPrincipalEpoch.UpdateOneID(er.ID).AddEpoch(1).Exec(ctx); err != nil {
				return err
			}
		}
	} else {
		if err := s.client.ConduitPrincipalEpoch.Create().
			SetPrincipalKind("user").
			SetPrincipalID(srcID).
			SetEpoch(1).
			Exec(ctx); err != nil {
			return err
		}
	}
	if n, err := s.client.TestIdentityLoginCode.Delete().Where(testidentitylogincode.UserIDEQ(srcUID)).Exec(ctx); err != nil {
		return err
	} else if n > 0 {
		res.Dropped["test_identity_login_codes"] += n
	}
	return nil
}

func isEntRoleBindingActive(r *ent.RoleBinding, now time.Time) bool {
	if r == nil {
		return false
	}
	if r.NotBefore != nil && now.Before(*r.NotBefore) {
		return false
	}
	if r.ExpiresAt != nil && !now.Before(*r.ExpiresAt) {
		return false
	}
	return true
}

func (s *UserMergeStore) mergeRolesAndGroupsTx(ctx context.Context, srcUID, tgtUID uuid.UUID, srcID, tgtID, shortID string, now time.Time, res *store.UserMergeExecResult) error {
	// group_memberships: UNIQUE(group_id, user_id); keep higher role (owner > admin > member).
	srcGMs, err := s.client.GroupMembership.Query().Where(groupmembership.UserIDEQ(srcUID)).All(ctx)
	if err != nil {
		return err
	}
	tgtGMs, err := s.client.GroupMembership.Query().Where(groupmembership.UserIDEQ(tgtUID)).All(ctx)
	if err != nil {
		return err
	}
	tgtByGroup := make(map[uuid.UUID]*ent.GroupMembership, len(tgtGMs))
	for _, gm := range tgtGMs {
		tgtByGroup[gm.GroupID] = gm
	}
	for _, sgm := range srcGMs {
		if tgm, dup := tgtByGroup[sgm.GroupID]; dup {
			srcActive := groupMembershipActiveAt(sgm, now)
			tgtActive := groupMembershipActiveAt(tgm, now)
			if srcActive && (!tgtActive || groupRoleRank(sgm.Role) > groupRoleRank(tgm.Role)) {
				// Delete target's expired or lower-ranked row before re-parenting source's row so
				// UNIQUE(group_id, user_id) is preserved and source's expires_at / issuance_id stay intact.
				if err := s.client.GroupMembership.DeleteOneID(tgm.ID).Exec(ctx); err != nil {
					return err
				}
				if err := s.client.GroupMembership.UpdateOneID(sgm.ID).SetUserID(tgtUID).Exec(ctx); err != nil {
					return err
				}
				tgtByGroup[sgm.GroupID] = sgm
				res.Deduplicated["group_memberships"]++
				res.Moved["group_memberships"]++
			} else {
				if err := s.client.GroupMembership.DeleteOneID(sgm.ID).Exec(ctx); err != nil {
					return err
				}
				res.Deduplicated["group_memberships"]++
			}
		} else {
			if err := s.client.GroupMembership.UpdateOneID(sgm.ID).SetUserID(tgtUID).Exec(ctx); err != nil {
				return err
			}
			tgtByGroup[sgm.GroupID] = sgm
			res.Moved["group_memberships"]++
		}
	}

	// groups.owner_id
	if n, err := s.client.Group.Update().Where(group.OwnerIDEQ(srcUID)).SetOwnerID(tgtUID).Save(ctx); err != nil {
		return err
	} else if n > 0 {
		res.Moved["groups"] += n
	}

	// role_bindings: pre-check BOTH exact tuple UNIQUE AND partial unique index
	// membership_kind = 'builtin' per (principal_type, principal_id, scope_id)
	// WHERE scope_type = 'project' (PR3-V2-SEC-2).
	srcRBs, err := s.client.RoleBinding.Query().
		Where(rolebinding.PrincipalTypeEQ(rolebinding.PrincipalTypeUser), rolebinding.PrincipalIDEQ(srcID)).
		WithRoleDefinition().
		All(ctx)
	if err != nil {
		return err
	}
	tgtRBs, err := s.client.RoleBinding.Query().
		Where(rolebinding.PrincipalTypeEQ(rolebinding.PrincipalTypeUser), rolebinding.PrincipalIDEQ(tgtID)).
		WithRoleDefinition().
		All(ctx)
	if err != nil {
		return err
	}
	type rbKey struct {
		roleDefID string
		scopeType string
		scopeID   string
	}
	tgtExact := make(map[rbKey]*ent.RoleBinding, len(tgtRBs))
	tgtBuiltinByProject := make(map[string]*ent.RoleBinding)
	for _, r := range tgtRBs {
		rdID := ""
		if r.RoleDefinitionID != nil {
			rdID = r.RoleDefinitionID.String()
		}
		tgtExact[rbKey{roleDefID: rdID, scopeType: string(r.ScopeType), scopeID: r.ScopeID}] = r
		if r.ScopeType == rolebinding.ScopeTypeProject && r.MembershipKind != nil && *r.MembershipKind == "builtin" {
			tgtBuiltinByProject[r.ScopeID] = r
		}
	}
	for _, sr := range srcRBs {
		rdID := ""
		if sr.RoleDefinitionID != nil {
			rdID = sr.RoleDefinitionID.String()
		}
		k := rbKey{roleDefID: rdID, scopeType: string(sr.ScopeType), scopeID: sr.ScopeID}
		if _, dup := tgtExact[k]; dup {
			if err := s.client.RoleBinding.DeleteOneID(sr.ID).Exec(ctx); err != nil {
				return err
			}
			res.Deduplicated["role_bindings"]++
			continue
		}
		// Check builtin project membership partial unique index (PR3-V2-SEC-2).
		if sr.ScopeType == rolebinding.ScopeTypeProject && sr.MembershipKind != nil && *sr.MembershipKind == "builtin" {
			if tr, dupBuiltin := tgtBuiltinByProject[sr.ScopeID]; dupBuiltin {
				srcRoleName := ""
				if sr.Edges.RoleDefinition != nil {
					srcRoleName = sr.Edges.RoleDefinition.Name
				}
				tgtRoleName := ""
				if tr.Edges.RoleDefinition != nil {
					tgtRoleName = tr.Edges.RoleDefinition.Name
				}
				srcActive := isEntRoleBindingActive(sr, now)
				tgtActive := isEntRoleBindingActive(tr, now)
				srcWins := (srcActive && !tgtActive) ||
					(srcActive == tgtActive && builtinProjectRoleRank(srcRoleName) > builtinProjectRoleRank(tgtRoleName))
				if srcWins {
					// Delete target's lower/inactive builtin binding BEFORE moving source's binding.
					if err := s.client.RoleBinding.DeleteOneID(tr.ID).Exec(ctx); err != nil {
						return err
					}
					if err := s.client.RoleBinding.UpdateOneID(sr.ID).SetPrincipalID(tgtID).Exec(ctx); err != nil {
						return err
					}
					tgtBuiltinByProject[sr.ScopeID] = sr
					res.Deduplicated["role_bindings"]++
					res.Moved["role_bindings"]++
				} else {
					if err := s.client.RoleBinding.DeleteOneID(sr.ID).Exec(ctx); err != nil {
						return err
					}
					res.Deduplicated["role_bindings"]++
				}
				continue
			}
		}
		if err := s.client.RoleBinding.UpdateOneID(sr.ID).SetPrincipalID(tgtID).Exec(ctx); err != nil {
			return err
		}
		tgtExact[k] = sr
		if sr.ScopeType == rolebinding.ScopeTypeProject && sr.MembershipKind != nil && *sr.MembershipKind == "builtin" {
			tgtBuiltinByProject[sr.ScopeID] = sr
		}
		res.Moved["role_bindings"]++
	}

	// policy_bindings: deduplicate on (policy_id, user_id).
	srcPBs, err := s.client.PolicyBinding.Query().Where(policybinding.UserIDEQ(srcUID)).WithPolicy().All(ctx)
	if err != nil {
		return err
	}
	tgtPBs, err := s.client.PolicyBinding.Query().Where(policybinding.UserIDEQ(tgtUID)).WithPolicy().All(ctx)
	if err != nil {
		return err
	}
	tgtPolicySet := make(map[uuid.UUID]struct{}, len(tgtPBs))
	for _, pb := range tgtPBs {
		if pb.Edges.Policy != nil {
			tgtPolicySet[pb.Edges.Policy.ID] = struct{}{}
		}
	}
	for _, pb := range srcPBs {
		if pb.Edges.Policy != nil {
			if _, dup := tgtPolicySet[pb.Edges.Policy.ID]; dup {
				if err := s.client.PolicyBinding.DeleteOneID(pb.ID).Exec(ctx); err != nil {
					return err
				}
				res.Deduplicated["policy_bindings"]++
				continue
			}
		}
		if err := s.client.PolicyBinding.UpdateOneID(pb.ID).SetUserID(tgtUID).Exec(ctx); err != nil {
			return err
		}
		res.Moved["policy_bindings"]++
	}

	// access_constraints: UNION (fail-safe) — never drop; rename on (name, scope_type, scope_id) collision.
	srcACs, err := s.client.AccessConstraint.Query().
		Where(accessconstraint.SubjectPrincipalTypeEQ("user"), accessconstraint.SubjectPrincipalIDEQ(srcID)).
		All(ctx)
	if err != nil {
		return err
	}
	for _, ac := range srcACs {
		upd := s.client.AccessConstraint.UpdateOneID(ac.ID).SetSubjectPrincipalID(tgtID)
		exists, err := s.client.AccessConstraint.Query().
			Where(
				accessconstraint.IDNEQ(ac.ID),
				accessconstraint.NameEQ(ac.Name),
				accessconstraint.ScopeTypeEQ(ac.ScopeType),
				accessconstraint.ScopeIDEQ(ac.ScopeID),
			).Exist(ctx)
		if err != nil {
			return err
		}
		if exists {
			upd.SetName(ac.Name + "-merged-" + shortID)
		}
		if err := upd.Exec(ctx); err != nil {
			return err
		}
		res.Moved["access_constraints"]++
	}

	// entitlement_bindings: pre-check unique tuple.
	srcEBs, err := s.client.EntitlementBinding.Query().
		Where(entitlementbinding.SubjectTypeEQ(entitlementbinding.SubjectTypeUser), entitlementbinding.SubjectIDEQ(srcID)).
		All(ctx)
	if err != nil {
		return err
	}
	tgtEBs, err := s.client.EntitlementBinding.Query().
		Where(entitlementbinding.SubjectTypeEQ(entitlementbinding.SubjectTypeUser), entitlementbinding.SubjectIDEQ(tgtID)).
		All(ctx)
	if err != nil {
		return err
	}
	type ebKey struct {
		limitID   uuid.UUID
		scopeType string
		scopeID   string
	}
	tgtEBSet := make(map[ebKey]struct{}, len(tgtEBs))
	for _, eb := range tgtEBs {
		tgtEBSet[ebKey{limitID: eb.LimitDefinitionID, scopeType: string(eb.ScopeType), scopeID: eb.ScopeID}] = struct{}{}
	}
	for _, eb := range srcEBs {
		k := ebKey{limitID: eb.LimitDefinitionID, scopeType: string(eb.ScopeType), scopeID: eb.ScopeID}
		if _, dup := tgtEBSet[k]; dup {
			if err := s.client.EntitlementBinding.DeleteOneID(eb.ID).Exec(ctx); err != nil {
				return err
			}
			res.Deduplicated["entitlement_bindings"]++
		} else {
			if err := s.client.EntitlementBinding.UpdateOneID(eb.ID).SetSubjectID(tgtID).Exec(ctx); err != nil {
				return err
			}
			res.Moved["entitlement_bindings"]++
		}
	}

	// usage_reservations
	if n, err := s.client.UsageReservation.Update().Where(usagereservation.SubjectIDEQ(srcID)).SetSubjectID(tgtID).Save(ctx); err != nil {
		return err
	} else if n > 0 {
		res.Moved["usage_reservations"] += n
	}

	// project_visitor_exclusions: UNIQUE(rule_id, user_id).
	srcPVEs, err := s.client.ProjectVisitorExclusion.Query().Where(projectvisitorexclusion.UserIDEQ(srcID)).All(ctx)
	if err != nil {
		return err
	}
	tgtPVEs, err := s.client.ProjectVisitorExclusion.Query().Where(projectvisitorexclusion.UserIDEQ(tgtID)).All(ctx)
	if err != nil {
		return err
	}
	tgtRuleSet := make(map[uuid.UUID]struct{}, len(tgtPVEs))
	for _, e := range tgtPVEs {
		tgtRuleSet[e.RuleID] = struct{}{}
	}
	for _, e := range srcPVEs {
		if _, dup := tgtRuleSet[e.RuleID]; dup {
			if err := s.client.ProjectVisitorExclusion.DeleteOneID(e.ID).Exec(ctx); err != nil {
				return err
			}
			res.Deduplicated["project_visitor_exclusions"]++
		} else {
			if err := execMergeSQL(ctx, s.client, "UPDATE project_visitor_exclusions SET user_id = ? WHERE id = ?", tgtID, e.ID); err != nil {
				return err
			}
			res.Moved["project_visitor_exclusions"]++
		}
	}

	return nil
}

func (s *UserMergeStore) mergeAgentsProjectsDelegationsTx(ctx context.Context, srcUID, tgtUID uuid.UUID, srcID, tgtID string, now time.Time, res *store.UserMergeExecResult) error {
	// agents: owner_id, created_by (PR3-SEC-5 tx-scoped), and ancestry[0] (SEC-6).
	if n, err := s.client.Agent.Update().Where(agent.OwnerIDEQ(srcUID)).SetOwnerID(tgtUID).Save(ctx); err != nil {
		return err
	} else if n > 0 {
		res.Moved["agents_owner"] += n
	}
	// created_by is marked Immutable in Ent schema, so re-parent via tx-scoped parameterized SQL.
	if err := execMergeSQL(ctx, s.client, "UPDATE agents SET created_by = ? WHERE created_by = ?", tgtUID, srcUID); err != nil {
		return fmt.Errorf("re-parent agents.created_by: %w", err)
	}
	// Update ancestry[0] where ancestry[0] == srcID (ancestry is Immutable in Ent).
	allAgents, err := s.client.Agent.Query().All(ctx)
	if err != nil {
		return err
	}
	for _, a := range allAgents {
		if len(a.Ancestry) > 0 && a.Ancestry[0] == srcID {
			updatedAncestry := make([]string, len(a.Ancestry))
			copy(updatedAncestry, a.Ancestry)
			updatedAncestry[0] = tgtID
			ancJSON, err := json.Marshal(updatedAncestry)
			if err != nil {
				return err
			}
			if err := execMergeSQL(ctx, s.client, "UPDATE agents SET ancestry = ? WHERE id = ?", string(ancJSON), a.ID); err != nil {
				return fmt.Errorf("re-parent agents.ancestry: %w", err)
			}
			res.Moved["agents_ancestry"]++
		}
	}

	// projects.owner_id
	if n, err := s.client.Project.Update().Where(project.OwnerIDEQ(srcID)).SetOwnerID(tgtID).Save(ctx); err != nil {
		return err
	} else if n > 0 {
		res.Moved["projects"] += n
	}

	// delegation_edges: UNIQUE active edge on (delegate_type, delegate_id, scope_type, scope_id).
	srcEdges, err := s.client.DelegationEdge.Query().
		Where(delegationedge.DelegatorTypeEQ(delegationedge.DelegatorTypeUser), delegationedge.DelegatorIDEQ(srcID)).
		All(ctx)
	if err != nil {
		return err
	}
	tgtEdges, err := s.client.DelegationEdge.Query().
		Where(delegationedge.DelegatorTypeEQ(delegationedge.DelegatorTypeUser), delegationedge.DelegatorIDEQ(tgtID), delegationedge.ActiveEQ(true)).
		All(ctx)
	if err != nil {
		return err
	}
	type edgeKey struct {
		delType   string
		delID     string
		scopeType string
		scopeID   string
	}
	tgtActiveEdges := make(map[edgeKey]struct{}, len(tgtEdges))
	for _, e := range tgtEdges {
		tgtActiveEdges[edgeKey{delType: string(e.DelegateType), delID: e.DelegateID, scopeType: string(e.ScopeType), scopeID: e.ScopeID}] = struct{}{}
	}
	for _, e := range srcEdges {
		k := edgeKey{delType: string(e.DelegateType), delID: e.DelegateID, scopeType: string(e.ScopeType), scopeID: e.ScopeID}
		if e.Active {
			if _, dup := tgtActiveEdges[k]; dup {
				if err := s.client.DelegationEdge.UpdateOneID(e.ID).
					SetActive(false).
					SetDeactivatedAt(now).
					SetDeactivationCause("user_merged").
					Exec(ctx); err != nil {
					return err
				}
				res.Deduplicated["delegation_edges"]++
				continue
			}
		}
		if err := s.client.DelegationEdge.UpdateOneID(e.ID).SetDelegatorID(tgtID).Exec(ctx); err != nil {
			return err
		}
		res.Moved["delegation_edges"]++
	}

	// agent_delegation_grants: revoke source's active grants.
	if n, err := s.client.AgentDelegationGrant.Update().
		Where(agentdelegationgrant.IssuerUserIDEQ(srcID), agentdelegationgrant.RevokedAtIsNil()).
		SetRevokedAt(now).
		SetRevokedBy("user_merged").
		Save(ctx); err != nil {
		return err
	} else if n > 0 {
		res.Revoked["agent_delegation_grants"] += n
	}

	// agent_holds: UNIQUE(agent_id, root_principal_id).
	srcHolds, err := s.client.AgentHold.Query().
		Where(agenthold.RootPrincipalTypeEQ("user"), agenthold.RootPrincipalIDEQ(srcID)).
		All(ctx)
	if err != nil {
		return err
	}
	tgtHolds, err := s.client.AgentHold.Query().
		Where(agenthold.RootPrincipalTypeEQ("user"), agenthold.RootPrincipalIDEQ(tgtID)).
		All(ctx)
	if err != nil {
		return err
	}
	tgtHoldAgents := make(map[uuid.UUID]struct{}, len(tgtHolds))
	for _, h := range tgtHolds {
		tgtHoldAgents[h.AgentID] = struct{}{}
	}
	for _, h := range srcHolds {
		if _, dup := tgtHoldAgents[h.AgentID]; dup {
			if err := s.client.AgentHold.DeleteOneID(h.ID).Exec(ctx); err != nil {
				return err
			}
			res.Deduplicated["agent_holds"]++
		} else {
			if err := execMergeSQL(ctx, s.client, "UPDATE agent_holds SET root_principal_id = ? WHERE id = ?", tgtID, h.ID); err != nil {
				return err
			}
			res.Moved["agent_holds"]++
		}
	}

	// Automations: schedules, scheduled_events, triggers (including InitiatorAttributionMixin PR3-SEC-5),
	// webhook_endpoints, lifecycle_hooks, subscription_templates, project_pre_start_hooks,
	// gcp_service_accounts, upload_sessions.
	if n, err := s.client.Schedule.Update().Where(schedule.CreatedByEQ(srcID)).SetCreatedBy(tgtID).Save(ctx); err != nil {
		return err
	} else if n > 0 {
		res.Moved["schedules"] += n
	}
	if n, err := s.client.Schedule.Update().Where(schedule.InitiatorPrincipalKindEQ("user"), schedule.InitiatorPrincipalIDEQ(srcID)).SetInitiatorPrincipalID(tgtID).Save(ctx); err != nil {
		return err
	} else if n > 0 {
		res.Moved["schedules_initiator"] += n
	}
	if n, err := s.client.ScheduledEvent.Update().Where(scheduledevent.CreatedByEQ(srcID)).SetCreatedBy(tgtID).Save(ctx); err != nil {
		return err
	} else if n > 0 {
		res.Moved["scheduled_events"] += n
	}
	if n, err := s.client.ScheduledEvent.Update().Where(scheduledevent.InitiatorPrincipalKindEQ("user"), scheduledevent.InitiatorPrincipalIDEQ(srcID)).SetInitiatorPrincipalID(tgtID).Save(ctx); err != nil {
		return err
	} else if n > 0 {
		res.Moved["scheduled_events_initiator"] += n
	}
	if n, err := s.client.Trigger.Update().Where(trigger.CreatedByEQ(srcID)).SetCreatedBy(tgtID).Save(ctx); err != nil {
		return err
	} else if n > 0 {
		res.Moved["triggers"] += n
	}
	if n, err := s.client.Trigger.Update().Where(trigger.InitiatorPrincipalKindEQ("user"), trigger.InitiatorPrincipalIDEQ(srcID)).SetInitiatorPrincipalID(tgtID).Save(ctx); err != nil {
		return err
	} else if n > 0 {
		res.Moved["triggers_initiator"] += n
	}
	if n, err := s.client.WebhookEndpoint.Update().Where(webhookendpoint.CreatedByEQ(srcID)).SetCreatedBy(tgtID).Save(ctx); err != nil {
		return err
	} else if n > 0 {
		res.Moved["webhook_endpoints"] += n
	}
	if err := execMergeSQL(ctx, s.client, "UPDATE webhook_endpoints SET owner_principal_id = ? WHERE owner_principal_kind = ? AND owner_principal_id = ?", tgtID, "user", srcID); err != nil {
		return err
	}
	if n, err := s.client.LifecycleHook.Update().Where(lifecyclehook.CreatedByEQ(srcID)).SetCreatedBy(tgtID).Save(ctx); err != nil {
		return err
	} else if n > 0 {
		res.Moved["lifecycle_hooks"] += n
	}
	if n, err := s.client.SubscriptionTemplate.Update().Where(subscriptiontemplate.CreatedByEQ(srcID)).SetCreatedBy(tgtID).Save(ctx); err != nil {
		return err
	} else if n > 0 {
		res.Moved["subscription_templates"] += n
	}
	if n, err := s.client.ProjectPreStartHook.Update().Where(projectprestarthook.CreatedByEQ(srcID)).SetCreatedBy(tgtID).Save(ctx); err != nil {
		return err
	} else if n > 0 {
		res.Moved["project_pre_start_hooks"] += n
	}
	if n, err := s.client.GCPServiceAccount.Update().Where(gcpserviceaccount.CreatedByEQ(srcID)).SetCreatedBy(tgtID).Save(ctx); err != nil {
		return err
	} else if n > 0 {
		res.Moved["gcp_service_accounts"] += n
	}
	if err := execMergeSQL(ctx, s.client, "UPDATE upload_sessions SET owner_id = ? WHERE owner_id = ?", tgtID, srcID); err != nil {
		return err
	}

	return nil
}

func (s *UserMergeStore) mergeUserScopedConfigTx(
	ctx context.Context,
	srcID, tgtID string,
	tgtUID uuid.UUID,
	shortID string,
	resolutionFor func(cat, key string) string,
	addRenamed func(cat, oldKey, newKey string),
	res *store.UserMergeExecResult,
) error {
	// secrets: UNIQUE(key, scope, scope_id). For keep_target collisions, leave the
	// source DB row for post-commit backend.Delete(ctx, key, ScopeUser, sourceID)
	// so GCP SM secret_ref cleanup sees the stored SecretRef (PR3-SEC-3).
	srcSecrets, err := s.client.Secret.Query().Where(secret.ScopeEQ(store.ScopeUser), secret.ScopeIDEQ(srcID)).All(ctx)
	if err != nil {
		return err
	}
	tgtSecrets, err := s.client.Secret.Query().Where(secret.ScopeEQ(store.ScopeUser), secret.ScopeIDEQ(tgtID)).All(ctx)
	if err != nil {
		return err
	}
	tgtSecretKeys := make(map[string]struct{}, len(tgtSecrets))
	for _, r := range tgtSecrets {
		tgtSecretKeys[r.Key] = struct{}{}
	}
	for _, r := range srcSecrets {
		if _, dup := tgtSecretKeys[r.Key]; dup {
			if resolutionFor("secret", r.Key) == store.UserMergeConflictRenameSource {
				newKey := r.Key + "_MERGED_" + shortID
				if _, stillDup := tgtSecretKeys[newKey]; stillDup {
					newKey = newKey + "_" + strings.ReplaceAll(r.ID.String(), "-", "")[:4]
				}
				if err := s.client.Secret.UpdateOneID(r.ID).SetKey(newKey).SetScopeID(tgtID).Exec(ctx); err != nil {
					return err
				}
				tgtSecretKeys[newKey] = struct{}{}
				addRenamed("secret", r.Key, newKey)
				res.Moved["secrets"]++
			} else {
				res.DroppedSecretKeys = append(res.DroppedSecretKeys, r.Key)
				res.Dropped["secrets"]++
			}
		} else {
			if err := s.client.Secret.UpdateOneID(r.ID).SetScopeID(tgtID).Exec(ctx); err != nil {
				return err
			}
			tgtSecretKeys[r.Key] = struct{}{}
			res.Moved["secrets"]++
		}
	}

	// env_vars: UNIQUE(key, scope, scope_id).
	srcEnvs, err := s.client.EnvVar.Query().Where(envvar.ScopeEQ(store.ScopeUser), envvar.ScopeIDEQ(srcID)).All(ctx)
	if err != nil {
		return err
	}
	tgtEnvs, err := s.client.EnvVar.Query().Where(envvar.ScopeEQ(store.ScopeUser), envvar.ScopeIDEQ(tgtID)).All(ctx)
	if err != nil {
		return err
	}
	tgtEnvKeys := make(map[string]struct{}, len(tgtEnvs))
	for _, r := range tgtEnvs {
		tgtEnvKeys[r.Key] = struct{}{}
	}
	for _, r := range srcEnvs {
		if _, dup := tgtEnvKeys[r.Key]; dup {
			if resolutionFor("env_var", r.Key) == store.UserMergeConflictRenameSource {
				newKey := r.Key + "_MERGED_" + shortID
				if _, stillDup := tgtEnvKeys[newKey]; stillDup {
					newKey = newKey + "_" + strings.ReplaceAll(r.ID.String(), "-", "")[:4]
				}
				if err := s.client.EnvVar.UpdateOneID(r.ID).SetKey(newKey).SetScopeID(tgtID).Exec(ctx); err != nil {
					return err
				}
				tgtEnvKeys[newKey] = struct{}{}
				addRenamed("env_var", r.Key, newKey)
				res.Moved["env_vars"]++
			} else {
				if err := s.client.EnvVar.DeleteOneID(r.ID).Exec(ctx); err != nil {
					return err
				}
				res.Dropped["env_vars"]++
			}
		} else {
			if err := s.client.EnvVar.UpdateOneID(r.ID).SetScopeID(tgtID).Exec(ctx); err != nil {
				return err
			}
			tgtEnvKeys[r.Key] = struct{}{}
			res.Moved["env_vars"]++
		}
	}

	// templates: UNIQUE(slug, scope, scope_id).
	srcTpls, err := s.client.Template.Query().Where(template.ScopeEQ(store.ScopeUser), template.ScopeIDEQ(srcID)).All(ctx)
	if err != nil {
		return err
	}
	tgtTpls, err := s.client.Template.Query().Where(template.ScopeEQ(store.ScopeUser), template.ScopeIDEQ(tgtID)).All(ctx)
	if err != nil {
		return err
	}
	tgtTplSlugs := make(map[string]struct{}, len(tgtTpls))
	for _, r := range tgtTpls {
		tgtTplSlugs[r.Slug] = struct{}{}
	}
	for _, r := range srcTpls {
		if _, dup := tgtTplSlugs[r.Slug]; dup {
			if resolutionFor("template", r.Slug) == store.UserMergeConflictRenameSource {
				newSlug := r.Slug + "-merged-" + shortID
				if _, stillDup := tgtTplSlugs[newSlug]; stillDup {
					newSlug = newSlug + "-" + strings.ReplaceAll(r.ID.String(), "-", "")[:4]
				}
				if err := s.client.Template.UpdateOneID(r.ID).SetSlug(newSlug).SetScopeID(tgtID).SetOwnerID(tgtID).Exec(ctx); err != nil {
					return err
				}
				tgtTplSlugs[newSlug] = struct{}{}
				addRenamed("template", r.Slug, newSlug)
				res.Moved["templates"]++
			} else {
				if err := s.client.Template.DeleteOneID(r.ID).Exec(ctx); err != nil {
					return err
				}
				res.Dropped["templates"]++
			}
		} else {
			if err := s.client.Template.UpdateOneID(r.ID).SetScopeID(tgtID).SetOwnerID(tgtID).Exec(ctx); err != nil {
				return err
			}
			tgtTplSlugs[r.Slug] = struct{}{}
			res.Moved["templates"]++
		}
	}

	// skills: UNIQUE(slug, scope, scope_id).
	srcSkills, err := s.client.Skill.Query().Where(skill.ScopeEQ(store.ScopeUser), skill.ScopeIDEQ(srcID)).All(ctx)
	if err != nil {
		return err
	}
	tgtSkills, err := s.client.Skill.Query().Where(skill.ScopeEQ(store.ScopeUser), skill.ScopeIDEQ(tgtID)).All(ctx)
	if err != nil {
		return err
	}
	tgtSkillSlugs := make(map[string]struct{}, len(tgtSkills))
	for _, r := range tgtSkills {
		tgtSkillSlugs[r.Slug] = struct{}{}
	}
	for _, r := range srcSkills {
		if _, dup := tgtSkillSlugs[r.Slug]; dup {
			if resolutionFor("skill", r.Slug) == store.UserMergeConflictRenameSource {
				newSlug := r.Slug + "-merged-" + shortID
				if _, stillDup := tgtSkillSlugs[newSlug]; stillDup {
					newSlug = newSlug + "-" + strings.ReplaceAll(r.ID.String(), "-", "")[:4]
				}
				if err := s.client.Skill.UpdateOneID(r.ID).SetSlug(newSlug).SetScopeID(tgtID).SetOwnerID(tgtID).Exec(ctx); err != nil {
					return err
				}
				tgtSkillSlugs[newSlug] = struct{}{}
				addRenamed("skill", r.Slug, newSlug)
				res.Moved["skills"]++
			} else {
				if err := s.client.Skill.DeleteOneID(r.ID).Exec(ctx); err != nil {
					return err
				}
				res.Dropped["skills"]++
			}
		} else {
			if err := s.client.Skill.UpdateOneID(r.ID).SetScopeID(tgtID).SetOwnerID(tgtID).Exec(ctx); err != nil {
				return err
			}
			tgtSkillSlugs[r.Slug] = struct{}{}
			res.Moved["skills"]++
		}
	}

	// harness_configs: UNIQUE(slug, scope, scope_id).
	srcHCs, err := s.client.HarnessConfig.Query().Where(harnessconfig.ScopeEQ(store.ScopeUser), harnessconfig.ScopeIDEQ(srcID)).All(ctx)
	if err != nil {
		return err
	}
	tgtHCs, err := s.client.HarnessConfig.Query().Where(harnessconfig.ScopeEQ(store.ScopeUser), harnessconfig.ScopeIDEQ(tgtID)).All(ctx)
	if err != nil {
		return err
	}
	tgtHCSlugs := make(map[string]struct{}, len(tgtHCs))
	for _, r := range tgtHCs {
		tgtHCSlugs[r.Slug] = struct{}{}
	}
	for _, r := range srcHCs {
		if _, dup := tgtHCSlugs[r.Slug]; dup {
			if resolutionFor("harness_config", r.Slug) == store.UserMergeConflictRenameSource {
				newSlug := r.Slug + "-merged-" + shortID
				if _, stillDup := tgtHCSlugs[newSlug]; stillDup {
					newSlug = newSlug + "-" + strings.ReplaceAll(r.ID.String(), "-", "")[:4]
				}
				if err := s.client.HarnessConfig.UpdateOneID(r.ID).SetSlug(newSlug).SetScopeID(tgtID).SetOwnerID(tgtID).Exec(ctx); err != nil {
					return err
				}
				tgtHCSlugs[newSlug] = struct{}{}
				addRenamed("harness_config", r.Slug, newSlug)
				res.Moved["harness_configs"]++
			} else {
				if err := s.client.HarnessConfig.DeleteOneID(r.ID).Exec(ctx); err != nil {
					return err
				}
				res.Dropped["harness_configs"]++
			}
		} else {
			if err := s.client.HarnessConfig.UpdateOneID(r.ID).SetScopeID(tgtID).SetOwnerID(tgtID).Exec(ctx); err != nil {
				return err
			}
			tgtHCSlugs[r.Slug] = struct{}{}
			res.Moved["harness_configs"]++
		}
	}

	// skill_injections: UNIQUE(scope, scope_id, skill_uri).
	srcSIs, err := s.client.SkillInjection.Query().Where(skillinjection.ScopeEQ(store.ScopeUser), skillinjection.ScopeIDEQ(srcID)).All(ctx)
	if err != nil {
		return err
	}
	tgtSIs, err := s.client.SkillInjection.Query().Where(skillinjection.ScopeEQ(store.ScopeUser), skillinjection.ScopeIDEQ(tgtID)).All(ctx)
	if err != nil {
		return err
	}
	tgtSIURIs := make(map[string]struct{}, len(tgtSIs))
	for _, r := range tgtSIs {
		tgtSIURIs[r.SkillURI] = struct{}{}
	}
	for _, r := range srcSIs {
		if _, dup := tgtSIURIs[r.SkillURI]; dup {
			if err := s.client.SkillInjection.DeleteOneID(r.ID).Exec(ctx); err != nil {
				return err
			}
			res.Deduplicated["skill_injections"]++
		} else {
			if err := s.client.SkillInjection.UpdateOneID(r.ID).SetScopeID(tgtID).Exec(ctx); err != nil {
				return err
			}
			res.Moved["skill_injections"]++
		}
	}

	return nil
}

func (s *UserMergeStore) mergeMessagingAndDecisionsTx(ctx context.Context, srcID, tgtID string, now time.Time, res *store.UserMergeExecResult) error {
	// conversation_participants: UNIQUE(conversation_id, principal_kind, principal_id).
	srcCPs, err := s.client.ConversationParticipant.Query().
		Where(conversationparticipant.PrincipalKindEQ(conversationparticipant.PrincipalKindUser), conversationparticipant.PrincipalIDEQ(srcID)).
		All(ctx)
	if err != nil {
		return err
	}
	tgtCPs, err := s.client.ConversationParticipant.Query().
		Where(conversationparticipant.PrincipalKindEQ(conversationparticipant.PrincipalKindUser), conversationparticipant.PrincipalIDEQ(tgtID)).
		All(ctx)
	if err != nil {
		return err
	}
	tgtByConv := make(map[uuid.UUID]*ent.ConversationParticipant, len(tgtCPs))
	for _, cp := range tgtCPs {
		tgtByConv[cp.ConversationID] = cp
	}
	for _, scp := range srcCPs {
		if tcp, dup := tgtByConv[scp.ConversationID]; dup {
			convRow, _ := s.client.Conversation.Get(ctx, scp.ConversationID)
			if convRow != nil && convRow.Kind == conversation.KindDirect {
				res.HistoricalDMConversationIDs = append(res.HistoricalDMConversationIDs, scp.ConversationID.String())
			}
			if scp.Role == conversationparticipant.RoleMember && tcp.Role == conversationparticipant.RoleObserver {
				if err := s.client.ConversationParticipant.UpdateOneID(tcp.ID).SetRole(conversationparticipant.RoleMember).Exec(ctx); err != nil {
					return err
				}
			}
			if err := s.client.ConversationParticipant.DeleteOneID(scp.ID).Exec(ctx); err != nil {
				return err
			}
			res.Deduplicated["conversation_participants"]++
		} else {
			if err := s.client.ConversationParticipant.UpdateOneID(scp.ID).SetPrincipalID(tgtID).Exec(ctx); err != nil {
				return err
			}
			res.Moved["conversation_participants"]++
		}
	}

	// messages: sender_id, recipient_id, authorizing_user_id.
	if n, err := s.client.Message.Update().Where(message.SenderIDEQ(srcID)).SetSenderID(tgtID).Save(ctx); err != nil {
		return err
	} else if n > 0 {
		res.Moved["messages_sender"] += n
	}
	if n, err := s.client.Message.Update().Where(message.RecipientIDEQ(srcID)).SetRecipientID(tgtID).Save(ctx); err != nil {
		return err
	} else if n > 0 {
		res.Moved["messages_recipient"] += n
	}
	if err := execMergeSQL(ctx, s.client, "UPDATE messages SET authorizing_user_id = ? WHERE authorizing_user_id = ?", tgtID, srcID); err != nil {
		return err
	}

	// message_addressees: UNIQUE(message_id, principal_kind, principal_id).
	srcMAs, err := s.client.MessageAddressee.Query().
		Where(messageaddressee.PrincipalKindEQ(messageaddressee.PrincipalKindUser), messageaddressee.PrincipalIDEQ(srcID)).
		All(ctx)
	if err != nil {
		return err
	}
	tgtMAs, err := s.client.MessageAddressee.Query().
		Where(messageaddressee.PrincipalKindEQ(messageaddressee.PrincipalKindUser), messageaddressee.PrincipalIDEQ(tgtID)).
		All(ctx)
	if err != nil {
		return err
	}
	tgtMAMsgs := make(map[uuid.UUID]struct{}, len(tgtMAs))
	for _, ma := range tgtMAs {
		tgtMAMsgs[ma.MessageID] = struct{}{}
	}
	for _, ma := range srcMAs {
		if _, dup := tgtMAMsgs[ma.MessageID]; dup {
			if err := s.client.MessageAddressee.DeleteOneID(ma.ID).Exec(ctx); err != nil {
				return err
			}
			res.Deduplicated["message_addressees"]++
		} else {
			if err := s.client.MessageAddressee.UpdateOneID(ma.ID).SetPrincipalID(tgtID).Exec(ctx); err != nil {
				return err
			}
			res.Moved["message_addressees"]++
		}
	}

	// notifications: pre-check partial unique index notification_period_dedupe_unique
	// on (subscriber_type, subscriber_id, agent_id, status, activity_since)
	// WHERE activity_since IS NOT NULL so PostgreSQL WithTx never aborts with 25P02.
	srcNotifs, err := s.client.Notification.Query().
		Where(notification.SubscriberTypeEQ("user"), notification.SubscriberIDEQ(srcID)).
		All(ctx)
	if err != nil {
		return err
	}
	tgtNotifs, err := s.client.Notification.Query().
		Where(
			notification.SubscriberTypeEQ("user"),
			notification.SubscriberIDEQ(tgtID),
			notification.ActivitySinceNotNil(),
		).
		All(ctx)
	if err != nil {
		return err
	}
	type notifPeriodKey struct {
		agentID       uuid.UUID
		status        string
		activitySince int64
	}
	tgtNotifSet := make(map[notifPeriodKey]struct{}, len(tgtNotifs))
	for _, nRow := range tgtNotifs {
		if nRow.ActivitySince != nil {
			tgtNotifSet[notifPeriodKey{
				agentID:       nRow.AgentID,
				status:        nRow.Status,
				activitySince: nRow.ActivitySince.UTC().UnixNano(),
			}] = struct{}{}
		}
	}
	for _, nRow := range srcNotifs {
		if nRow.ActivitySince != nil {
			k := notifPeriodKey{
				agentID:       nRow.AgentID,
				status:        nRow.Status,
				activitySince: nRow.ActivitySince.UTC().UnixNano(),
			}
			if _, dup := tgtNotifSet[k]; dup {
				if err := s.client.Notification.DeleteOneID(nRow.ID).Exec(ctx); err != nil {
					return err
				}
				res.Deduplicated["notifications"]++
				continue
			}
			if err := s.client.Notification.UpdateOneID(nRow.ID).SetSubscriberID(tgtID).Exec(ctx); err != nil {
				return err
			}
			tgtNotifSet[k] = struct{}{}
			res.Moved["notifications"]++
			continue
		}
		if err := s.client.Notification.UpdateOneID(nRow.ID).SetSubscriberID(tgtID).Exec(ctx); err != nil {
			return err
		}
		res.Moved["notifications"]++
	}

	// notification_subscriptions
	if n, err := s.client.NotificationSubscription.Update().
		Where(notificationsubscription.SubscriberTypeEQ("user"), notificationsubscription.SubscriberIDEQ(srcID)).
		SetSubscriberID(tgtID).
		Save(ctx); err != nil {
		return err
	} else if n > 0 {
		res.Moved["notification_subscriptions"] += n
	}

	// decision_answers
	if n, err := s.client.DecisionAnswer.Update().Where(decisionanswer.AnsweredByUserIDEQ(srcID)).SetAnsweredByUserID(tgtID).Save(ctx); err != nil {
		return err
	} else if n > 0 {
		res.Moved["decision_answers"] += n
	}
	if err := execMergeSQL(ctx, s.client, "UPDATE decision_answers SET authorizing_user_id = ? WHERE authorizing_user_id = ?", tgtID, srcID); err != nil {
		return err
	}

	// decision_facet_entries: UNIQUE(project_id, chat_key, kind, actor_id).
	srcDFEs, err := s.client.DecisionFacetEntry.Query().Where(decisionfacetentry.ActorIDEQ(srcID)).All(ctx)
	if err != nil {
		return err
	}
	tgtDFEs, err := s.client.DecisionFacetEntry.Query().Where(decisionfacetentry.ActorIDEQ(tgtID)).All(ctx)
	if err != nil {
		return err
	}
	type dfeKey struct {
		projectID uuid.UUID
		chatKey   string
		kind      string
	}
	tgtDFESet := make(map[dfeKey]struct{}, len(tgtDFEs))
	for _, d := range tgtDFEs {
		tgtDFESet[dfeKey{projectID: d.ProjectID, chatKey: d.ChatKey, kind: string(d.Kind)}] = struct{}{}
	}
	for _, d := range srcDFEs {
		k := dfeKey{projectID: d.ProjectID, chatKey: d.ChatKey, kind: string(d.Kind)}
		if _, dup := tgtDFESet[k]; dup {
			if err := s.client.DecisionFacetEntry.DeleteOneID(d.ID).Exec(ctx); err != nil {
				return err
			}
			res.Deduplicated["decision_facet_entries"]++
		} else {
			if err := execMergeSQL(ctx, s.client, "UPDATE decision_facet_entries SET actor_id = ? WHERE id = ?", tgtID, d.ID); err != nil {
				return err
			}
			res.Moved["decision_facet_entries"]++
		}
	}

	// command_requests, command_runs, secret_requests, chat_link_codes.
	if err := execMergeSQL(ctx, s.client, "UPDATE command_requests SET approver_user_id = ? WHERE approver_user_id = ?", tgtID, srcID); err != nil {
		return err
	}
	if n, err := s.client.CommandRequest.Update().Where(commandrequest.ResolvedByUserIDEQ(srcID)).SetResolvedByUserID(tgtID).Save(ctx); err != nil {
		return err
	} else if n > 0 {
		res.Moved["command_requests_resolved"] += n
	}
	if err := execMergeSQL(ctx, s.client, "UPDATE command_runs SET approver_user_id = ? WHERE approver_user_id = ?", tgtID, srcID); err != nil {
		return err
	}
	if n, err := s.client.SecretRequest.Update().Where(secretrequest.ResolvedByUserIDEQ(srcID)).SetResolvedByUserID(tgtID).Save(ctx); err != nil {
		return err
	} else if n > 0 {
		res.Moved["secret_requests"] += n
	}
	if n, err := s.client.ChatLinkCode.Delete().Where(chatlinkcode.UserIDEQ(srcID)).Exec(ctx); err != nil {
		return err
	} else if n > 0 {
		res.Dropped["chat_link_codes"] += n
	}
	_ = now
	return nil
}

func (s *UserMergeStore) mergeSingleRowAndVoiceTx(ctx context.Context, srcUID, tgtUID uuid.UUID, mergedPrefs *store.UserPreferences, res *store.UserMergeExecResult) error {
	// user_terminal_workspaces (UNIQUE user_id)
	if srcRow, err := s.client.UserTerminalWorkspace.Query().Where(userterminalworkspace.UserIDEQ(srcUID)).Only(ctx); err == nil {
		tgtExists, _ := s.client.UserTerminalWorkspace.Query().Where(userterminalworkspace.UserIDEQ(tgtUID)).Exist(ctx)
		if tgtExists {
			if err := s.client.UserTerminalWorkspace.DeleteOneID(srcRow.ID).Exec(ctx); err != nil {
				return err
			}
			res.Dropped["user_terminal_workspaces"]++
		} else {
			if err := execMergeSQL(ctx, s.client, "UPDATE user_terminal_workspaces SET user_id = ? WHERE id = ?", tgtUID, srcRow.ID); err != nil {
				return err
			}
			res.Moved["user_terminal_workspaces"]++
		}
	}

	// user_exec_containers (UNIQUE user_id)
	if srcRow, err := s.client.UserExecContainer.Query().Where(userexeccontainer.UserIDEQ(srcUID)).Only(ctx); err == nil {
		tgtExists, _ := s.client.UserExecContainer.Query().Where(userexeccontainer.UserIDEQ(tgtUID)).Exist(ctx)
		if tgtExists {
			if err := s.client.UserExecContainer.DeleteOneID(srcRow.ID).Exec(ctx); err != nil {
				return err
			}
			res.Dropped["user_exec_containers"]++
		} else {
			if err := execMergeSQL(ctx, s.client, "UPDATE user_exec_containers SET user_id = ? WHERE id = ?", tgtUID, srcRow.ID); err != nil {
				return err
			}
			res.Moved["user_exec_containers"]++
		}
	}

	// personal_delegates (UNIQUE owner_user_id)
	if srcRow, err := s.client.PersonalDelegate.Query().Where(personaldelegate.OwnerUserIDEQ(srcUID)).Only(ctx); err == nil {
		tgtExists, _ := s.client.PersonalDelegate.Query().Where(personaldelegate.OwnerUserIDEQ(tgtUID)).Exist(ctx)
		if tgtExists {
			if err := s.client.PersonalDelegate.DeleteOneID(srcRow.ID).Exec(ctx); err != nil {
				return err
			}
			res.Dropped["personal_delegates"]++
		} else {
			if err := execMergeSQL(ctx, s.client, "UPDATE personal_delegates SET owner_user_id = ? WHERE id = ?", tgtUID, srcRow.ID); err != nil {
				return err
			}
			res.Moved["personal_delegates"]++
		}
	}

	// voice_memory_state (UNIQUE owner_user_id)
	if srcRow, err := s.client.VoiceMemoryState.Query().Where(voicememorystate.OwnerUserIDEQ(srcUID)).Only(ctx); err == nil {
		tgtExists, _ := s.client.VoiceMemoryState.Query().Where(voicememorystate.OwnerUserIDEQ(tgtUID)).Exist(ctx)
		if tgtExists {
			if err := s.client.VoiceMemoryState.DeleteOneID(srcRow.ID).Exec(ctx); err != nil {
				return err
			}
			res.Dropped["voice_memory_state"]++
		} else {
			if err := execMergeSQL(ctx, s.client, "UPDATE voice_memory_states SET owner_user_id = ? WHERE id = ?", tgtUID, srcRow.ID); err != nil {
				return err
			}
			res.Moved["voice_memory_state"]++
		}
	}

	// voice_playback_leases (PK id = owner_user_id, PR3-SEC-5)
	if srcRow, err := s.client.VoicePlaybackLease.Get(ctx, srcUID); err == nil {
		tgtExists, _ := s.client.VoicePlaybackLease.Query().Where(voiceplaybacklease.IDEQ(tgtUID)).Exist(ctx)
		if err := s.client.VoicePlaybackLease.DeleteOneID(srcUID).Exec(ctx); err != nil {
			return err
		}
		if tgtExists {
			res.Dropped["voice_playback_leases"]++
		} else {
			create := s.client.VoicePlaybackLease.Create().
				SetID(tgtUID).
				SetDeviceID(srcRow.DeviceID).
				SetHubInstanceID(srcRow.HubInstanceID).
				SetGeneration(srcRow.Generation).
				SetAcquiredAt(srcRow.AcquiredAt).
				SetRenewedAt(srcRow.RenewedAt).
				SetExpiresAt(srcRow.ExpiresAt).
				SetExpiresAtMs(srcRow.ExpiresAtMs)
			if srcRow.ContinuationID != nil {
				create.SetContinuationID(*srcRow.ContinuationID)
			}
			if err := create.Exec(ctx); err != nil {
				return err
			}
			res.Moved["voice_playback_leases"]++
		}
	}

	// voice_proactive_preferences (PK id = owner_user_id, PR3-SEC-5)
	if srcRow, err := s.client.VoiceProactivePreference.Get(ctx, srcUID); err == nil {
		tgtExists, _ := s.client.VoiceProactivePreference.Query().Where(voiceproactivepreference.IDEQ(tgtUID)).Exist(ctx)
		if err := s.client.VoiceProactivePreference.DeleteOneID(srcUID).Exec(ctx); err != nil {
			return err
		}
		if tgtExists {
			res.Dropped["voice_proactive_preferences"]++
		} else {
			create := s.client.VoiceProactivePreference.Create().
				SetID(tgtUID).
				SetEnabled(srcRow.Enabled).
				SetDeliveryMode(srcRow.DeliveryMode).
				SetAllowedProjectIds(srcRow.AllowedProjectIds).
				SetProjectScope(srcRow.ProjectScope).
				SetAllowedAgentIds(srcRow.AllowedAgentIds).
				SetAgentScope(srcRow.AgentScope).
				SetMutedAgentIds(srcRow.MutedAgentIds).
				SetAllowedCategories(srcRow.AllowedCategories).
				SetQuietHoursEnabled(srcRow.QuietHoursEnabled).
				SetQuietTimezone(srcRow.QuietTimezone).
				SetRevision(srcRow.Revision).
				SetUpdatedAt(srcRow.UpdatedAt)
			if srcRow.QuietStartMinute != nil {
				create.SetQuietStartMinute(*srcRow.QuietStartMinute)
			}
			if srcRow.QuietEndMinute != nil {
				create.SetQuietEndMinute(*srcRow.QuietEndMinute)
			}
			if err := create.Exec(ctx); err != nil {
				return err
			}
			res.Moved["voice_proactive_preferences"]++
		}
	}

	// voice_memory_entries: pre-check unique (owner_user_id, scope_key, kind, normalized_key).
	srcVMEs, err := s.client.VoiceMemoryEntry.Query().Where(voicememoryentry.OwnerUserIDEQ(srcUID)).All(ctx)
	if err != nil {
		return err
	}
	tgtVMEs, err := s.client.VoiceMemoryEntry.Query().Where(voicememoryentry.OwnerUserIDEQ(tgtUID)).All(ctx)
	if err != nil {
		return err
	}
	type vmeKey struct {
		scopeKey string
		kind     string
		normKey  string
	}
	tgtVMESet := make(map[vmeKey]struct{}, len(tgtVMEs))
	for _, e := range tgtVMEs {
		tgtVMESet[vmeKey{scopeKey: e.ScopeKey, kind: string(e.Kind), normKey: e.NormalizedKey}] = struct{}{}
	}
	for _, e := range srcVMEs {
		k := vmeKey{scopeKey: e.ScopeKey, kind: string(e.Kind), normKey: e.NormalizedKey}
		if _, dup := tgtVMESet[k]; dup {
			if err := s.client.VoiceMemoryEntry.DeleteOneID(e.ID).Exec(ctx); err != nil {
				return err
			}
			res.Deduplicated["voice_memory_entries"]++
		} else {
			if err := execMergeSQL(ctx, s.client, "UPDATE voice_memory_entries SET owner_user_id = ? WHERE id = ?", tgtUID, e.ID); err != nil {
				return err
			}
			res.Moved["voice_memory_entries"]++
		}
	}

	// voice_device_permissions: ephemeral, bound to (owner_user_id, installation_id) -> drop.
	if n, err := s.client.VoiceDevicePermission.Delete().Where(voicedevicepermission.OwnerUserIDEQ(srcUID)).Exec(ctx); err != nil {
		return err
	} else if n > 0 {
		res.Dropped["voice_device_permissions"] += n
	}

	// Remaining multi-row voice / delegate / mcp tables (owner_user_id is Immutable in Ent).
	if err := execMergeSQL(ctx, s.client, "UPDATE voice_continuations SET owner_user_id = ? WHERE owner_user_id = ?", tgtUID, srcUID); err != nil {
		return err
	}
	srcVPUs, err := s.client.VoiceProactiveUpdate.Query().Where(voiceproactiveupdate.OwnerUserIDEQ(srcUID)).All(ctx)
	if err != nil {
		return err
	}
	tgtVPUs, err := s.client.VoiceProactiveUpdate.Query().Where(voiceproactiveupdate.OwnerUserIDEQ(tgtUID)).All(ctx)
	if err != nil {
		return err
	}
	tgtIdem := make(map[string]struct{}, len(tgtVPUs))
	for _, u := range tgtVPUs {
		if u.IdempotencyKey != nil && *u.IdempotencyKey != "" {
			tgtIdem[*u.IdempotencyKey] = struct{}{}
		}
	}
	for _, u := range srcVPUs {
		if u.IdempotencyKey != nil && *u.IdempotencyKey != "" {
			if _, dup := tgtIdem[*u.IdempotencyKey]; dup {
				if err := s.client.VoiceProactiveUpdate.DeleteOneID(u.ID).Exec(ctx); err != nil {
					return err
				}
				res.Deduplicated["voice_proactive_updates"]++
				continue
			}
		}
		if err := execMergeSQL(ctx, s.client, "UPDATE voice_proactive_updates SET owner_user_id = ? WHERE id = ?", tgtUID, u.ID); err != nil {
			return err
		}
		res.Moved["voice_proactive_updates"]++
	}
	if err := execMergeSQL(ctx, s.client, "UPDATE voice_proactive_rate_events SET owner_user_id = ? WHERE owner_user_id = ?", tgtUID, srcUID); err != nil {
		return err
	}
	if err := execMergeSQL(ctx, s.client, "UPDATE voice_send_intents SET owner_user_id = ? WHERE owner_user_id = ?", tgtUID, srcUID); err != nil {
		return err
	}
	if err := execMergeSQL(ctx, s.client, "UPDATE voice_playback_attempts SET owner_user_id = ? WHERE owner_user_id = ?", tgtUID, srcUID); err != nil {
		return err
	}
	if err := execMergeSQL(ctx, s.client, "UPDATE mcp_auth_attempts SET owner_user_id = ? WHERE owner_user_id = ?", tgtUID, srcUID); err != nil {
		return err
	}
	if err := execMergeSQL(ctx, s.client, "UPDATE delegate_pending_replies SET owner_user_id = ? WHERE owner_user_id = ?", tgtUID, srcUID); err != nil {
		return err
	}

	// Update target preferences if PQ5 display-field backfill produced changes.
	if mergedPrefs != nil {
		// The snapshot may predate a concurrent preference write: the stored
		// confirmation preference and revision always win.
		storedPrefs, err := lockedStoredPrefs(ctx, s.client, tgtUID)
		if err != nil {
			return err
		}
		mergedPrefs = pinVoiceConfirmPrefs(storedPrefs, mergedPrefs)
		if err := s.client.User.UpdateOneID(tgtUID).SetPreferences(storePrefsToEnt(mergedPrefs)).Exec(ctx); err != nil {
			return err
		}
	}
	return nil
}
