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

package authorize

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

var ErrNoOperationalSettings = errors.New("no operational settings")

type crossProjectAuthoritativeSetting struct {
	enabled bool
	err     error
}

// ---------------------------------------------------------------------------
// Phase 2: Cross-project messaging types and evaluator
// ---------------------------------------------------------------------------

// MessageDenialCode is a stable, machine-readable denial code for messaging
// authorization decisions. Codes are lower_snake_case and must not be reused
// across semantically different denials.
type MessageDenialCode string

const (
	MessageDenialNone                            MessageDenialCode = ""
	MessageDenialCrossProjectDisabled            MessageDenialCode = "cross_project_disabled"
	MessageDenialCrossProjectSenderMode          MessageDenialCode = "cross_project_sender_mode"
	MessageDenialCrossProjectTargetMode          MessageDenialCode = "cross_project_target_mode"
	MessageDenialCrossProjectInboundNone         MessageDenialCode = "cross_project_inbound_none"
	MessageDenialCrossProjectNotMember           MessageDenialCode = "cross_project_origin_not_member"
	MessageDenialCrossProjectUntrusted           MessageDenialCode = "cross_project_untrusted_origin"
	MessageDenialCrossProjectUnsupported         MessageDenialCode = "cross_project_surface_unsupported"
	MessageDenialCrossProjectGroupsUnsupported   MessageDenialCode = "cross_project_groups_unsupported"
	MessageDenialCrossProjectAttachUnsupported   MessageDenialCode = "cross_project_attachment_unsupported"
	MessageDenialCrossProjectScheduledDenied     MessageDenialCode = "cross_project_scheduled_denied"
	MessageDenialCrossProjectScheduledDisabled   MessageDenialCode = "cross_project_scheduled_disabled"
	MessageDenialCrossProjectScheduledTarget     MessageDenialCode = "cross_project_scheduled_target" // reserved: scheduled message target validation
	MessageDenialCrossProjectContentUnauthorized MessageDenialCode = "cross_project_content_unauthorized"
	MessageDenialScheduledCreatorDeleted         MessageDenialCode = "scheduled_message_creator_deleted"  // reserved: creator lifecycle checks
	MessageDenialScheduledCreatorInactive        MessageDenialCode = "scheduled_message_creator_inactive" // reserved: creator lifecycle checks
	MessageDenialScheduledTargetDeleted          MessageDenialCode = "scheduled_message_target_deleted"
	MessageDenialScheduledModeChanged            MessageDenialCode = "scheduled_message_mode_changed" // reserved: mode-change detection at fire time
	MessageDenialAttachmentNotFound              MessageDenialCode = "attachment_not_found"
	MessageDenialAttachmentUnauthorized          MessageDenialCode = "attachment_unauthorized"
	MessageDenialDeliveryDuplicate               MessageDenialCode = "delivery_duplicate" // reserved: delivery deduplication guard

	MessageDenialPolicyRejected MessageDenialCode = "message_policy_rejected"
)

// Same-project messaging mode denial reason codes used by
// EvaluateSameProjectModes (and mapped by mapReasonToCode in messageability.go).
const (
	ReasonModeDirectNoEdge = "mode_direct_no_edge"
	ReasonModeTreeOutside  = "mode_tree_outside"
	ReasonModeIncompatible = "mode_incompatible"
)

// MessageDecision captures the outcome of an agent message authorization
// evaluation. It replaces the (bool, string) return of AuthorizeAgentMessage
// with a typed, machine-readable result per design Section 5.
type MessageDecision struct {
	Allowed               bool              `json:"allowed"`
	Code                  MessageDenialCode `json:"code,omitempty"`
	Reason                string            `json:"reason,omitempty"`
	Policy                string            `json:"policy,omitempty"`
	Class                 string            `json:"class,omitempty"`
	CrossProject          bool              `json:"crossProject,omitempty"`
	HubPolicyRevision     int64             `json:"hubPolicyRevision,omitempty"`
	ProjectPolicyRevision int64             `json:"projectPolicyRevision,omitempty"`
}

// ---------------------------------------------------------------------------
// D1: Effective membership reader
// ---------------------------------------------------------------------------

// EffectiveMembershipResult distinguishes a negative membership result from a store
// error. Both refuse delivery, but infrastructure failure should be retryable.
type EffectiveMembershipResult struct {
	IsMember bool
	Role     string // highest built-in role found: owner, admin, member, viewer, or "" (custom-only or non-member)
	Err      error  // non-nil only for infrastructure/store errors
	// ViewerOnly is true when the only membership the user holds is the
	// built-in project-viewer role (it reads chat and cannot post messages). That membership does
	// not admit a principal to act through the project: the cross-project
	// "members" inbound policy and material runtime admission refuse it
	// (ptone/scion#5519, AdmitsBeyondViewer).
	ViewerOnly bool
}

// AdmitsBeyondViewer reports whether the result is a membership that admits
// acting through the project: any membership other than project-viewer
// alone.
func (r EffectiveMembershipResult) AdmitsBeyondViewer() bool {
	return r.IsMember && !r.ViewerOnly
}

// isBuiltInViewerRole reports whether rd is the seeded project-viewer role.
func isBuiltInViewerRole(rd *store.RoleDefinition) bool {
	return rd != nil && rd.System && rd.Name == store.ProjectRoleViewer
}

// CheckEffectiveMembership checks whether a user is an active member of a
// project by examining direct and effective-group role bindings with
// active-time checks.
//
// Membership means holding any active project-scoped role binding, built-in
// (owner/admin/member) or custom, of a role that confers membership (not
// project-visitor), either directly or via an effective group.
// This matches ProjectMembershipEvidence. A group-bound owner role is the one
// exception: groups never confer owner, and such a binding is ignored. An
// owner counts as a member; ownership does not permit piercing a target's
// mode.
//
// Ignored: expired, not-yet-active, revoked, and unrelated (other-scope)
// bindings.
// NOT membership: public project visibility, generic read grant, shared
// conversation, or Hub-admin status.
//
// Returns EffectiveMembershipResult with IsMember=true if the user is a
// member, IsMember=false with Err=nil for a definite non-member, or
// IsMember=false with Err!=nil for infrastructure errors. Role reports the
// highest built-in tier held and is "" when membership comes only from
// custom roles.
func (s *AuthorizeService) CheckEffectiveMembership(ctx context.Context, userID, projectID string) EffectiveMembershipResult {
	return CheckEffectiveMembershipWith(ctx, s.store(), s.clampBindingsForUser, userID, projectID)
}

// CheckEffectiveMembershipWith is CheckEffectiveMembership over an explicit
// store and clamp callback, so the dispatcher's test-admin secret clamp uses
// the same membership rule as the runtime material precheck.
func CheckEffectiveMembershipWith(
	ctx context.Context,
	st store.Store,
	clampBindingsForUser func(context.Context, store.Store, string, []*store.RoleBinding) ([]*store.RoleBinding, error),
	userID, projectID string,
) EffectiveMembershipResult {
	if st == nil {
		return EffectiveMembershipResult{Err: errors.New("store unavailable")}
	}
	if clampBindingsForUser == nil {
		return EffectiveMembershipResult{Err: errors.New("test identity clamp unavailable")}
	}
	now := time.Now()

	// 1. Direct user bindings.
	directBindings, err := st.ListRoleBindingsForPrincipal(ctx, store.RoleBindingPrincipalUser, userID)
	if err != nil {
		return EffectiveMembershipResult{Err: fmt.Errorf("list direct bindings for user %s: %w", userID, err)}
	}
	// Unclamped read: apply the test identity clamps (fail closed).
	if directBindings, err = clampBindingsForUser(ctx, st, userID, directBindings); err != nil {
		return EffectiveMembershipResult{Err: fmt.Errorf("test identity clamp for user %s: %w", userID, err)}
	}

	rdCache := make(map[string]*store.RoleDefinition)
	getRoleDef := func(rdID string) (*store.RoleDefinition, error) {
		if rd, ok := rdCache[rdID]; ok {
			return rd, nil
		}
		rd, err := st.GetRoleDefinition(ctx, rdID)
		if err != nil {
			return nil, fmt.Errorf("get role definition %s: %w", rdID, err)
		}
		if rd == nil {
			return nil, fmt.Errorf("role definition %s is nil", rdID)
		}
		rdCache[rdID] = rd
		return rd, nil
	}

	for _, rb := range directBindings {
		if rb == nil || rb.ScopeType != store.RoleScopeProject || rb.ScopeID != projectID {
			continue
		}
		if !authz.IsBindingActive(rb, now) {
			continue
		}
		if _, rdErr := getRoleDef(rb.RoleDefinitionID); rdErr != nil {
			return EffectiveMembershipResult{Err: rdErr}
		}
	}

	// 2. Group-derived bindings.
	var groupBindings []*store.RoleBinding
	groupIDs, err := st.GetEffectiveGroups(ctx, userID)
	if err != nil {
		return EffectiveMembershipResult{Err: fmt.Errorf("get effective groups for user %s: %w", userID, err)}
	}
	if len(groupIDs) > 0 {
		var principals []store.PrincipalRef
		for _, gid := range groupIDs {
			principals = append(principals, store.PrincipalRef{Type: store.RoleBindingPrincipalGroup, ID: gid})
		}
		groupBindings, err = st.ListRoleBindingsForPrincipals(ctx, principals, nil, nil)
		if err != nil {
			return EffectiveMembershipResult{Err: fmt.Errorf("list group bindings: %w", err)}
		}
		if groupBindings, err = clampBindingsForUser(ctx, st, userID, groupBindings); err != nil {
			return EffectiveMembershipResult{Err: fmt.Errorf("test identity clamp for user %s: %w", userID, err)}
		}
		for _, rb := range groupBindings {
			if rb == nil || rb.ScopeType != store.RoleScopeProject || rb.ScopeID != projectID {
				continue
			}
			if !authz.IsBindingActive(rb, now) {
				continue
			}
			if _, rdErr := getRoleDef(rb.RoleDefinitionID); rdErr != nil {
				return EffectiveMembershipResult{Err: rdErr}
			}
		}
	}

	return EvaluateEffectiveMembership(userID, projectID, now, directBindings, groupBindings, rdCache)
}

// HigherProjectRole returns the higher-authority project role of the two.
func HigherProjectRole(a, b string) string {
	if ProjectRoleLevel(a) >= ProjectRoleLevel(b) {
		return a
	}
	return b
}

// BuiltInRoleName returns rd's name when rd is a built-in membership role
// (store.IsBuiltInProjectMembershipRoleDef), else "". Every governance and
// role-tier decision takes its role name through it, so a custom role that
// holds a built-in name never passes as built-in (ptone/scion#5519).
func BuiltInRoleName(rd *store.RoleDefinition) string {
	if store.IsBuiltInProjectMembershipRoleDef(rd) {
		return rd.Name
	}
	return ""
}

// ProjectRoleLevel returns the authority level of a project role.
// Higher values mean more authority.
func ProjectRoleLevel(role string) int {
	switch role {
	case store.ProjectRoleOwner:
		return 4
	case store.ProjectRoleAdmin:
		return 3
	case store.ProjectRoleMember:
		return 2
	case store.ProjectRoleViewer:
		return 1
	default:
		return 0
	}
}

// EvaluateEffectiveMembership computes effective project membership from
// already-loaded, already-clamped direct and group role bindings and their
// role definitions. It is pure (no store I/O) and shared between
// checkEffectiveMembership and the N-principal bell preload path so membership
// semantics cannot drift.
func EvaluateEffectiveMembership(
	_ string,
	projectID string,
	now time.Time,
	directBindings, groupBindings []*store.RoleBinding,
	roleDefs map[string]*store.RoleDefinition,
) EffectiveMembershipResult {
	isMember := false
	beyondViewer := false
	bestRole := ""

	for _, rb := range directBindings {
		if rb == nil || rb.ScopeType != store.RoleScopeProject || rb.ScopeID != projectID {
			continue
		}
		if !authz.IsBindingActive(rb, now) {
			continue
		}
		rd := roleDefs[rb.RoleDefinitionID]
		if rd == nil {
			return EffectiveMembershipResult{Err: fmt.Errorf("role definition %s is nil", rb.RoleDefinitionID)}
		}
		// A role that does not confer membership (project-visitor) is
		// ignored.
		if !rd.ConfersProjectMembership() {
			continue
		}
		// Any other active project binding confers membership; Role
		// tracks only the built-in tier.
		isMember = true
		if !isBuiltInViewerRole(rd) {
			beyondViewer = true
		}
		if store.IsBuiltInProjectMembershipRoleDef(rd) {
			bestRole = HigherProjectRole(bestRole, rd.Name)
		}
	}

	for _, rb := range groupBindings {
		if rb == nil || rb.ScopeType != store.RoleScopeProject || rb.ScopeID != projectID {
			continue
		}
		if !authz.IsBindingActive(rb, now) {
			continue
		}
		rd := roleDefs[rb.RoleDefinitionID]
		if rd == nil {
			return EffectiveMembershipResult{Err: fmt.Errorf("role definition %s is nil", rb.RoleDefinitionID)}
		}
		// Groups can only confer admin or member, never owner, and a
		// role that does not confer membership is ignored. That second
		// check is defensive: the store binds such a role only to a user
		// principal (CreateVisitorRoleBinding), so no group binding of
		// one is written today.
		if BuiltInRoleName(rd) == store.ProjectRoleOwner || !rd.ConfersProjectMembership() {
			continue
		}
		isMember = true
		if !isBuiltInViewerRole(rd) {
			beyondViewer = true
		}
		if store.IsBuiltInProjectMembershipRoleDef(rd) {
			bestRole = HigherProjectRole(bestRole, rd.Name)
		}
	}

	if !isMember {
		return EffectiveMembershipResult{IsMember: false}
	}
	return EffectiveMembershipResult{IsMember: true, Role: bestRole, ViewerOnly: !beyondViewer}
}

// MessageReasonSenderNotPermitted is the message denial reason for an agent
// sender that is held or not in good standing. It is the same reason
// whatever the cause.
const MessageReasonSenderNotPermitted = "sender agent is not permitted to send messages"

// AuthorizeAgentMessage is the single choke point for ALL messaging
// authorization. It implements the decision logic from design doc Section 5
// (D1-D10). Every ingress (direct API, chat v2, broker inbound)
// must call this function before delivering a message.
//
// The decision table evaluates in this order:
//
//  1. System-plane messages bypass all checks (D8).
//  2. Agent self-messages are allowed (harness integration).
//  3. Super-admin users pierce everything including mode=none (D6).
//  4. User senders: ancestry (with active project access) and
//     project-owner piercing for lineage/branch; agent.message permission
//     check for project mode; none always denied.
//  5. Agent senders: both endpoints must be in the same project; both must
//     be project mode (project cell) or both branch mode with a direct
//     parent/child relationship (branch cell); lineage-mode agents have
//     zero agent-to-agent edges (D4).
//
// Parameters:
//   - senderIdentity: the authenticated caller (user or agent).
//   - targetAgent: the target agent record (freshly read from the store;
//     mode is evaluated live per D10).
//   - isSystemPlane: true ONLY for hub-internal system messages (sciontool
//     self-messages, state-change notices). Must NEVER be derived from
//     external request data. Scheduled events are NOT system-plane: they
//     are request-derived (authored by a user or agent) and must be
//     authorized with isSystemPlane=false at both authoring and fire time.
//
// Returns (allowed, reason, decision). When allowed is false, reason
// describes why. For agent-to-agent paths, decision carries a typed
// MessageDecision with stable denial codes; for user paths it is nil.
//
// See docs/messaging-authorization.md for the full decision table and
// piercing rules.
func (s *AuthorizeService) AuthorizeAgentMessage(
	ctx context.Context,
	senderIdentity principal.Identity,
	targetAgent *store.Agent,
	isSystemPlane bool,
) (allowed bool, reason string, decision *MessageDecision) {
	if senderIdentity == nil {
		return false, "no authenticated identity", nil
	}
	if targetAgent == nil {
		return false, "nil target agent", nil
	}

	// An agent delegated credential is decided before every ancestor,
	// owner or system-plane allow and pierces no message mode
	// (.design/agent-delegation.md §12.3).
	if authz.IsDelegatedAgentIdentity(senderIdentity) {
		return s.AuthorizeDelegatedAgentMessage(ctx, senderIdentity, targetAgent)
	}

	// ---- D8: system-plane messages bypass all mode checks ----
	if isSystemPlane {
		return true, "system plane bypass", nil
	}

	// Agent self-message: allow an agent to deliver to itself regardless of mode.
	// This is NOT system-plane (D8); it is a self-access exemption for harness
	// integration (sciontool port-expose, etc.). The agent must still be in
	// good standing (ptone/scion#3433); a lookup fault denies. Every other
	// agent send is checked in EvaluateAgentMessage.
	if agentIdent, ok := senderIdentity.(principal.AgentIdentity); ok && agentIdent.ID() == targetAgent.ID {
		if err := s.agentStanding(ctx, agentIdent.ID()); err != nil {
			return false, MessageReasonSenderNotPermitted, nil
		}
		return true, "agent self-message", nil
	}

	// ---- D6: super-admin user pierces everything, including none ----
	if user, ok := senderIdentity.(principal.UserIdentity); ok {
		if principal.IsUnscopedLocalPlatformAdmin(user) {
			return true, "super-admin bypass", nil
		}
	}

	// Branch by sender type. A visitor (a project visitor's federated
	// account, VisitorIdentity) is a user sender: its project-visitor grant
	// carries agent.message, and the target's message mode applies.
	switch senderIdentity.Type() {
	case "user", "dev", "federated_user", "visitor":
		allowed, reason := s.AuthorizeUserToAgent(ctx, senderIdentity, targetAgent)
		return allowed, reason, nil
	case "agent":
		d := s.AuthorizeAgentToAgent(ctx, senderIdentity, targetAgent)
		return d.Allowed, d.Reason, &d
	default:
		return false, fmt.Sprintf("identity type %q may not send messages", senderIdentity.Type()), nil
	}
}

// AuthorizeDelegatedAgentMessage is the messaging decision for an agent
// delegated credential. The target must be the agent routeGuard admitted
// for agent.action.message, so mention, group and other fan-out targets
// are refused. Then two independent checks must both allow:
//
//   - the delegated decision procedure decides agent.message on the target
//     through Decide (the issuer's authority, bounded by the grant);
//   - the actor agent's own send is evaluated exactly as an agent send
//     (EvaluateAgentMessageForSender over the actor's stored record): both
//     message modes, the same-project mode matrix or every cross-project
//     gate (the hub setting, the sender's hub mode, the target's mode, the
//     destination's inbound policy and the origin checks), and the actor's
//     standing.
//
// The issuer's ancestry or ownership never pierces a mode
// (.design/agent-delegation.md §12.3). The reasons it returns are messaging
// reasons and never the delegated decision's reason (§11.4). The typed
// decision of the agent-send evaluation is returned, so a refusal has the
// same code and shape as for the agent's own send.
func (s *AuthorizeService) AuthorizeDelegatedAgentMessage(ctx context.Context, sender principal.Identity, target *store.Agent) (bool, string, *MessageDecision) {
	if !s.delegatedRequestAdmittedFor(ctx, authzop.OperationID("agent.action.message"), target) {
		return false, MessageReasonSenderNotPermitted, nil
	}
	dec := s.authz()
	if dec == nil {
		return false, MessageReasonSenderNotPermitted, nil
	}
	decision := dec.Decide(ctx, authz.AuthzRequest{
		Principal:  s.principalContext(sender),
		Credential: s.credentialContext(sender),
		Resource:   authz.AgentResource(target),
		Action:     authzkernel.ActionMessage,
		Permission: "agent.message",
	})
	if !decision.Allowed {
		return false, MessageReasonSenderNotPermitted, nil
	}
	actor := s.DelegatedActorAgent(ctx, sender)
	if actor == nil {
		return false, MessageReasonSenderNotPermitted, nil
	}
	ids := s.identities()
	if ids == nil {
		return false, MessageReasonSenderNotPermitted, nil
	}
	actorIdent := ids.StoredAgent(actor)
	if actorIdent == nil {
		return false, MessageReasonSenderNotPermitted, nil
	}
	d := s.EvaluateAgentMessageForSender(ctx, actorIdent, actor, target)
	return d.Allowed, d.Reason, &d
}

// DelegatedActorAgent returns the stored record of a delegated sender's
// actor agent: the row the authentication middleware loaded for the
// request, or a store read. It returns nil when the record cannot be read.
func (s *AuthorizeService) DelegatedActorAgent(ctx context.Context, sender principal.Identity) *store.Agent {
	d, ok := sender.(*authz.DelegatedAgentIdentity)
	if !ok || d == nil {
		return nil
	}
	if st := authz.DelegatedStateFromContext(ctx); st != nil && st.Identity() == d && st.Agent() != nil && st.Agent().ID == d.ID() {
		return st.Agent()
	}
	st := s.store()
	if st == nil {
		return nil
	}
	agent, err := st.GetAgent(ctx, d.ID())
	if err != nil || agent == nil || agent.ID != d.ID() {
		return nil
	}
	return agent
}

// AuthorizeUserToAgent implements the user-sender path of the messaging
// decision logic. Piercing lives here — user-identity only, never inherited
// by an owner's agents (D6).
func (s *AuthorizeService) AuthorizeUserToAgent(
	ctx context.Context,
	senderIdentity principal.Identity,
	targetAgent *store.Agent,
) (bool, string) {
	userIdent, ok := senderIdentity.(principal.UserIdentity)
	if !ok {
		return false, "invalid user identity"
	}

	// target.mode == none → DENY (super-admin already handled above)
	if targetAgent.MessageMode == store.MessageModeNone {
		return false, "target agent message_mode is none"
	}

	targetResource := authz.AgentResource(targetAgent)
	dec := s.authz()

	// A UAT-backed sender is confined by its token before any allow below,
	// including ancestry and project-owner piercing: the token boundary
	// must allow the target's project, the ceiling must allow
	// agent.message, and the holder must currently have access to the
	// target's project. The project and hub branch below applies the same
	// gate again through CheckAccess.
	if scoped, ok := userIdent.(*principal.ScopedUserIdentity); ok {
		if dec == nil {
			return false, "agent.message permission denied: authorization service unavailable"
		}
		if denied := dec.UatMessageGate(ctx, scoped, targetResource); denied != nil {
			return false, "agent.message permission denied: " + denied.Reason
		}
	}

	// D6 UAT caveat: piercing applies only when the token carries agent:message.
	// Full-session users (non-UAT) always have piercing ability.
	uatDeniesMessage := false
	if scoped, ok := userIdent.(*principal.ScopedUserIdentity); ok {
		if !scoped.HasScope("agent:message") {
			uatDeniesMessage = true
		}
	}

	// Ancestry check: U in target.Ancestry → ALLOW (owner/direct/tree/project/hub)
	// Only trust ancestry when hub-attested (not federated). A full-session
	// local user must also hold active access to the target's project
	// (ptone/scion#2141), the check uatMessageGate applies to a UAT holder
	// above. The ancestry allow requires both (ancestry AND admission).
	// Without admission it does not apply, and evaluation continues to the
	// checks below: project-owner piercing and the agent.message permission
	// check are independent grants with their own conditions, not a
	// fallback for the ancestry allow, and a sender that fails them gets
	// the same refusal as any other unauthorized sender. A lookup fault
	// denies.
	if !uatDeniesMessage && s.attested(senderIdentity) {
		if authz.CanAccessAsAncestor(userIdent.ID(), targetResource) {
			if dec == nil {
				return false, MessageAncestorFaultReason(targetAgent.MessageMode)
			}
			admitted, fault := dec.MessageAncestorProjectAccess(ctx, senderIdentity, targetAgent.ProjectID, targetResource)
			if fault {
				return false, MessageAncestorFaultReason(targetAgent.MessageMode)
			}
			if admitted {
				return true, "user in target ancestry"
			}
		}
	}

	// Project owner pierces owner/direct/tree/project/hub (D6).
	// Owner only — NOT admin. Admin piercing would let admins unseal agents.
	if !uatDeniesMessage && s.IsProjectOwner(ctx, userIdent.ID(), targetAgent.ProjectID) {
		return true, "project owner piercing"
	}

	// target.mode == project or hub → require agent.message permission on the project
	// (evaluated via AK1 kernel including UAT credential caveat intersection).
	// For user delivery, hub behaves like project under existing authorization.
	if targetAgent.MessageMode == store.MessageModeProject || targetAgent.MessageMode == store.MessageModeHub {
		if dec == nil {
			return false, "agent.message permission denied: authorization service unavailable"
		}
		decision := dec.CheckAccess(ctx, userIdent, targetResource, authzkernel.ActionMessage)
		if decision.Allowed {
			return true, "agent.message permission granted"
		}
		return false, "agent.message permission denied: " + decision.Reason
	}

	// target.mode is a narrow mode (owner, direct, tree) or unknown, and sender
	// is not in ancestry and not project owner → DENY.
	return false, fmt.Sprintf("user not authorized for target agent with message_mode %q", targetAgent.MessageMode)
}

// AuthorizeAgentToAgent implements the agent-sender path of the messaging
// decision logic. Agents NEVER pierce mode restrictions, even if their origin
// user is a super-admin or project owner (D6 pinning rule).
//
// Returns a MessageDecision with typed denial codes, eliminating the need for
// callers to re-evaluate via EvaluateAgentMessage.
func (s *AuthorizeService) AuthorizeAgentToAgent(
	ctx context.Context,
	senderIdentity principal.Identity,
	targetAgent *store.Agent,
) MessageDecision {
	return s.EvaluateAgentMessage(ctx, senderIdentity, targetAgent)
}

// EvaluateAgentMessage is the typed cross-project message evaluator (Phase 2,
// D2). It implements the full decision logic from design Section 5:
//
//  1. Authenticated local agent + current valid sender/receiver records
//  2. Same project? → existing mode matrix (with hub/project compatibility)
//  3. Different project? → ALL of the following must pass:
//     a. Hub cross_project_messaging_enabled is true (authoritative store read)
//     b. Sender mode == hub
//     c. Receiver mode is project OR hub
//     d. Destination project's crossProjectInbound policy allows sender
//     e. Ancestry is hub-attested (reject federated identities)
//     f. Root human principal is valid, not disabled/deleted
//
// Returns a MessageDecision with stable denial codes.
func (s *AuthorizeService) EvaluateAgentMessage(
	ctx context.Context,
	senderIdentity principal.Identity,
	targetAgent *store.Agent,
) MessageDecision {
	if targetAgent == nil {
		return MessageDecision{Reason: "nil target agent"}
	}

	agentIdent, ok := senderIdentity.(principal.AgentIdentity)
	if !ok {
		return MessageDecision{Reason: "invalid agent identity"}
	}

	st := s.store()
	if st == nil {
		return MessageDecision{Reason: "failed to fetch sender agent record"}
	}

	// Fetch the sender agent's record for mode, project, ancestry.
	senderAgent, err := st.GetAgent(ctx, agentIdent.ID())
	if err != nil {
		s.logCheckFault(ctx, "message_sender_agent",
			"EvaluateAgentMessage: failed to fetch sender agent", err,
			"sender_id", agentIdent.ID())
		return MessageDecision{Reason: "failed to fetch sender agent record"}
	}
	if senderAgent == nil {
		return MessageDecision{Reason: "sender agent record is nil"}
	}
	return s.EvaluateAgentMessageForSender(ctx, agentIdent, senderAgent, targetAgent)
}

// EvaluateAgentMessageForSender is EvaluateAgentMessage after the sender
// row is read: the mode and project-policy evaluation, then the sender's
// standing check for an allowed send. senderAgent must be agentIdent's row
// as read from the store in the current request; standing re-reads it by
// ID. A caller that evaluates one sender against many targets in a request
// passes that one row for every target.
func (s *AuthorizeService) EvaluateAgentMessageForSender(ctx context.Context, agentIdent principal.AgentIdentity, senderAgent, targetAgent *store.Agent) MessageDecision {
	decision := s.evaluateAgentMessageModes(ctx, agentIdent, senderAgent, targetAgent)
	if !decision.Allowed {
		return decision
	}
	// An allowed send also requires the sender to be in good standing
	// (ptone/scion#3433), on the same-project and cross-project paths
	// alike. Lookup faults deny.
	if err := s.agentStanding(ctx, senderAgent.ID); err != nil {
		return MessageDecision{Reason: MessageReasonSenderNotPermitted}
	}
	return decision
}

// evaluateAgentMessageModes is EvaluateAgentMessage's mode and project-policy
// evaluation, before the sender's standing check.
func (s *AuthorizeService) evaluateAgentMessageModes(ctx context.Context, agentIdent principal.AgentIdentity, senderAgent, targetAgent *store.Agent) MessageDecision {
	// Either side mode == none → DENY
	if senderAgent.MessageMode == store.MessageModeNone {
		return MessageDecision{Reason: "sender agent message_mode is none"}
	}
	if targetAgent.MessageMode == store.MessageModeNone {
		return MessageDecision{Reason: "target agent message_mode is none"}
	}

	// Same-project path: use existing mode matrix.
	if senderAgent.ProjectID == targetAgent.ProjectID {
		return s.EvaluateSameProjectModes(senderAgent, targetAgent)
	}

	// Cross-project path: evaluate all required gates.
	return s.evaluateCrossProject(ctx, agentIdent, senderAgent, targetAgent)
}

// EvaluateSameProjectModes implements the same-project mode compatibility
// matrix:
//   - project/hub ↔ project/hub → ALLOW
//   - direct ↔ direct → ALLOW iff direct parent/child, else DENY (mode_direct_no_edge)
//   - tree ↔ {tree, project, hub} → ALLOW iff same creation tree, else DENY (mode_tree_outside)
//   - tree ↔ direct → ALLOW iff same creation tree AND direct parent/child, else DENY
//     (mode_tree_outside if different tree, else mode_direct_no_edge)
//   - all other combinations (owner, direct↔project/hub, unknown) → DENY (mode_incompatible)
func (s *AuthorizeService) EvaluateSameProjectModes(sender, target *store.Agent) MessageDecision {
	sMode := sender.MessageMode
	tMode := target.MessageMode

	// Both in project cell (project or hub) → ALLOW
	if (sMode == store.MessageModeProject || sMode == store.MessageModeHub) &&
		(tMode == store.MessageModeProject || tMode == store.MessageModeHub) {
		return MessageDecision{Allowed: true, Reason: "both agents in project/hub communication cell"}
	}

	// Both direct mode with parent/child relationship → ALLOW
	if sMode == store.MessageModeDirect && tMode == store.MessageModeDirect {
		if isDirectParentChild(sender, target) {
			return MessageDecision{Allowed: true, Reason: "direct mode parent/child relationship"}
		}
		return MessageDecision{
			Code:   MessageDenialCode(ReasonModeDirectNoEdge),
			Reason: "direct mode agents without direct parent/child relationship",
		}
	}

	// Symmetric tree bond: at least one side is tree.
	if sMode == store.MessageModeTree || tMode == store.MessageModeTree {
		other := tMode
		if tMode == store.MessageModeTree {
			other = sMode
		}
		switch other {
		case store.MessageModeTree, store.MessageModeProject, store.MessageModeHub:
			if sameTree(sender, target) {
				return MessageDecision{Allowed: true, Reason: "same creation tree"}
			}
			return MessageDecision{
				Code:   MessageDenialCode(ReasonModeTreeOutside),
				Reason: "tree mode agents in different creation trees",
			}
		case store.MessageModeDirect:
			if !sameTree(sender, target) {
				return MessageDecision{
					Code:   MessageDenialCode(ReasonModeTreeOutside),
					Reason: "tree mode agents in different creation trees",
				}
			}
			if isDirectParentChild(sender, target) {
				return MessageDecision{Allowed: true, Reason: "direct/tree mode parent/child relationship"}
			}
			return MessageDecision{
				Code:   MessageDenialCode(ReasonModeDirectNoEdge),
				Reason: "direct mode agents without direct parent/child relationship",
			}
		}
	}

	// All other combinations (including owner mode, direct↔project/hub, unknown) → DENY
	return MessageDecision{
		Code:   MessageDenialCode(ReasonModeIncompatible),
		Reason: fmt.Sprintf("agent-to-agent messaging denied: sender mode %q, target mode %q", sMode, tMode),
	}
}

// evaluateCrossProject implements the cross-project authorization gates from
// design Section 5. All gates must pass for the delivery to be authorized.
func (s *AuthorizeService) evaluateCrossProject(
	ctx context.Context,
	agentIdent principal.AgentIdentity,
	senderAgent, targetAgent *store.Agent,
) MessageDecision {
	decision := MessageDecision{CrossProject: true}

	// Gate (a): Hub cross_project_messaging_enabled must be true.
	// Authoritative store read — bypasses the replica-local cache so that the
	// very next send after a policy change enforces the current setting,
	// regardless of notification/poll propagation state (#1686).
	cpmEnabled, cpmRevision, cpmErr := s.crossProjectMessagingAuthoritative(ctx)
	if cpmErr != nil {
		decision.Code = MessageDenialCrossProjectDisabled
		if errors.Is(cpmErr, ErrNoOperationalSettings) {
			decision.Reason = "cross-project messaging is not enabled on this Hub (no operational settings)"
		} else {
			decision.Reason = "cross-project messaging setting read failed (failing closed)"
		}
		return decision
	}
	decision.HubPolicyRevision = cpmRevision
	if !cpmEnabled {
		decision.Code = MessageDenialCrossProjectDisabled
		decision.Reason = "cross-project messaging is not enabled on this Hub"
		return decision
	}

	// Gate (b): Sender mode must be hub.
	if senderAgent.MessageMode != store.MessageModeHub {
		decision.Code = MessageDenialCrossProjectSenderMode
		decision.Reason = fmt.Sprintf("cross-project messaging requires sender mode hub, got %q", senderAgent.MessageMode)
		return decision
	}

	// Gate (c): Receiver mode must be project OR hub.
	if targetAgent.MessageMode != store.MessageModeProject && targetAgent.MessageMode != store.MessageModeHub {
		decision.Code = MessageDenialCrossProjectTargetMode
		decision.Reason = fmt.Sprintf("cross-project target must be in project or hub mode, got %q", targetAgent.MessageMode)
		return decision
	}

	// Gate (d): Destination project's crossProjectInbound policy.
	st := s.store()
	if st == nil {
		decision.Reason = "failed to fetch destination project"
		return decision
	}
	destProject, err := st.GetProject(ctx, targetAgent.ProjectID)
	if err != nil {
		s.logCheckFault(ctx, "message_dest_project",
			"EvaluateAgentMessage: failed to fetch destination project", err,
			"project_id", targetAgent.ProjectID)
		decision.Reason = "failed to fetch destination project"
		return decision
	}
	if destProject == nil {
		decision.Reason = "destination project record is nil"
		return decision
	}

	inboundPolicy := destProject.CrossProjectInbound
	if inboundPolicy == "" {
		inboundPolicy = store.CrossProjectInboundNone
	}
	decision.ProjectPolicyRevision = destProject.CrossProjectInboundRevision

	switch inboundPolicy {
	case store.CrossProjectInboundNone:
		decision.Code = MessageDenialCrossProjectInboundNone
		decision.Reason = "destination project does not accept external agent messages"
		return decision

	case store.CrossProjectInboundAny:
		// Any local agent from any project is allowed after origin validation.

	case store.CrossProjectInboundMembers:
		// Members policy requires origin validation AND membership check.

	default:
		// Unknown policy value → fail closed.
		decision.Code = MessageDenialCrossProjectInboundNone
		decision.Reason = fmt.Sprintf("unknown inbound policy %q, failing closed", inboundPolicy)
		return decision
	}

	// Gates (e, f): validate ancestry attestation and origin user for all
	// cross-project sends (both "any" and "members" policies).
	originUserID, originDenial := s.validateCrossProjectOrigin(ctx, agentIdent)
	if originDenial != nil {
		return *originDenial
	}

	// "members" policy additionally requires membership in the destination project.
	if inboundPolicy == store.CrossProjectInboundMembers {
		memberResult := s.CheckEffectiveMembership(ctx, originUserID, targetAgent.ProjectID)
		if memberResult.Err != nil {
			s.logCheckFault(ctx, "message_membership",
				"EvaluateAgentMessage: membership check failed", memberResult.Err,
				"user_id", originUserID, "project_id", targetAgent.ProjectID)
			// Infrastructure error → retryable denial, not a membership denial.
			decision.Reason = "membership check failed: " + memberResult.Err.Error()
			return decision
		}
		// A project-viewer is not a member for this policy: the
		// role does not let its holder act through the project.
		if !memberResult.AdmitsBeyondViewer() {
			decision.Code = MessageDenialCrossProjectNotMember
			decision.Reason = "origin user is not an active member of the destination project"
			return decision
		}
	}

	// All gates passed — cross-project delivery is authorized.
	decision.Allowed = true
	decision.Reason = "cross-project messaging authorized"
	return decision
}

// validateCrossProjectOrigin implements gates (e) and (f) for cross-project
// messaging: ancestry must be hub-attested and the root human principal must
// be valid and active. Called once for both "members" and "any" inbound
// policies — eliminates the duplication that previously existed between the
// two branches.
//
// Returns (originUserID, nil) on success, or ("", *MessageDecision) with a
// typed denial on failure.
func (s *AuthorizeService) validateCrossProjectOrigin(ctx context.Context, agentIdent principal.AgentIdentity) (string, *MessageDecision) {
	// Gate (e): Ancestry must be hub-attested (reject federated identities).
	if !s.attested(agentIdent) {
		return "", &MessageDecision{
			CrossProject: true,
			Code:         MessageDenialCrossProjectUntrusted,
			Reason:       "cross-project messaging requires hub-attested ancestry",
		}
	}

	// Gate (f): Root human principal must be valid, not disabled/deleted.
	originUserID := agentIdent.OriginUserID()
	if originUserID == "" {
		return "", &MessageDecision{
			CrossProject: true,
			Code:         MessageDenialCrossProjectUntrusted,
			Reason:       "sender agent has no root human principal in ancestry",
		}
	}

	st := s.store()
	if st == nil {
		return "", &MessageDecision{
			CrossProject: true,
			Code:         MessageDenialCrossProjectUntrusted,
			Reason:       "failed to fetch origin user",
		}
	}
	originUser, err := st.GetUser(ctx, originUserID)
	if err != nil {
		s.logCheckFault(ctx, "message_origin_user",
			"validateCrossProjectOrigin: failed to fetch origin user", err,
			"user_id", originUserID)
		return "", &MessageDecision{
			CrossProject: true,
			Code:         MessageDenialCrossProjectUntrusted,
			Reason:       "failed to fetch origin user",
		}
	}
	if originUser == nil {
		return "", &MessageDecision{
			CrossProject: true,
			Code:         MessageDenialCrossProjectUntrusted,
			Reason:       "origin user record is nil",
		}
	}
	if !authz.UserAccountActive(originUser) {
		return "", &MessageDecision{
			CrossProject: true,
			Code:         MessageDenialCrossProjectUntrusted,
			Reason:       fmt.Sprintf("origin user is %s, not active", originUser.Status),
		}
	}

	return originUserID, nil
}

// authorizeCrossProjectAgentMessage implements the cross-project path of the
// agent-to-agent messaging decision logic (design §2, §3, §5).
//
// Decision order:
//  1. Sender must be hub mode.
//  2. Recipient must be project or hub mode.
//  3. Hub cross_project_messaging_enabled must be true.
//  4. Destination project's crossProjectInbound policy must permit the sender.
//  5. Both agent and project records must be valid (not deleted).
//
// prefetchedCPM, when non-nil, provides a pre-fetched authoritative
// cross-project setting read so that callers who have already performed the
// store read (e.g. EvaluateCrossProjectReadAccess) avoid redundant queries.
// When nil, the method performs its own authoritative read.
func (s *AuthorizeService) authorizeCrossProjectAgentMessage(
	ctx context.Context,
	senderAgent, targetAgent *store.Agent,
	sMode, tMode string,
	prefetchedCPM *crossProjectAuthoritativeSetting,
) (bool, string) {
	// 1. Sender must be hub mode — project-mode agents cannot send cross-project.
	if sMode != store.MessageModeHub {
		return false, "cross_project_sender_mode"
	}

	// 2. Recipient must be project or hub mode. branch/lineage/none cannot
	//    receive external messages.
	if tMode != store.MessageModeProject && tMode != store.MessageModeHub {
		return false, "cross_project_target_mode"
	}

	// 3. Hub-level kill switch — authoritative store read (#1686).
	if prefetchedCPM != nil {
		if prefetchedCPM.err != nil || !prefetchedCPM.enabled {
			return false, "cross_project_disabled"
		}
	} else {
		enabled, _, err := s.crossProjectMessagingAuthoritative(ctx)
		if err != nil || !enabled {
			return false, "cross_project_disabled"
		}
	}

	// 4. Destination project's inbound policy.
	st := s.store()
	if st == nil {
		return false, "cross_project_target_project_unavailable"
	}
	targetProject, err := st.GetProject(ctx, targetAgent.ProjectID)
	if err != nil || targetProject == nil {
		s.logCheckFault(ctx, "message_target_project",
			"authorizeCrossProjectAgentMessage: failed to fetch target project", err,
			"project_id", targetAgent.ProjectID)
		return false, "cross_project_target_project_unavailable"
	}

	switch targetProject.CrossProjectInbound {
	case store.CrossProjectInboundNone, "":
		return false, "cross_project_inbound_none"

	case store.CrossProjectInboundMembers:
		// Sender's origin user must be a current member of the target project.
		originUserID := resolveOriginUserID(senderAgent)
		if originUserID == "" {
			return false, "cross_project_untrusted_origin"
		}
		if !s.IsActiveMember(ctx, originUserID, targetAgent.ProjectID) {
			return false, "cross_project_origin_not_member"
		}

	case store.CrossProjectInboundAny:
		// Accept from any eligible agent on this Hub — no origin check needed.

	default:
		return false, fmt.Sprintf("cross_project_inbound_unknown: %q", targetProject.CrossProjectInbound)
	}

	// 5. Verify sender project is also valid.
	senderProject, err := st.GetProject(ctx, senderAgent.ProjectID)
	if err != nil || senderProject == nil {
		return false, "cross_project_sender_project_unavailable"
	}

	return true, "cross_project_authorized"
}

// resolveOriginUserID extracts the root human principal from an agent's
// hub-attested ancestry chain. The first element of the ancestry is the
// originating user.
func resolveOriginUserID(agent *store.Agent) string {
	if agent == nil {
		return ""
	}
	if len(agent.Ancestry) > 0 {
		return agent.Ancestry[0]
	}
	return agent.CreatedBy
}

// IsActiveMember checks whether a user has active membership in the given project.
// Counts built-in member/admin/owner bindings. Does not count custom-only roles
// or public visibility.
func (s *AuthorizeService) IsActiveMember(ctx context.Context, userID, projectID string) bool {
	if userID == "" || projectID == "" {
		return false
	}
	// The user's active, direct project bindings, through the test
	// identity clamps; a read or kind error denies.
	roles, err := s.activeDirectProjectRoles(ctx, userID, projectID)
	if err != nil {
		return false
	}
	// Owner, admin, and member roles all count as active membership.
	return roles[store.ProjectRoleOwner] || roles[store.ProjectRoleAdmin] || roles[store.ProjectRoleMember]
}

// EvaluateCrossProjectReadAccess checks whether an agent can read cross-project
// conversation history. Requires canonical participation, Hub enabled, valid
// endpoint/project records, and at least one currently permitted direction.
func (s *AuthorizeService) EvaluateCrossProjectReadAccess(
	ctx context.Context,
	readerAgent *store.Agent,
	peerAgent *store.Agent,
) (allowed bool, reason string) {
	if readerAgent == nil || peerAgent == nil {
		return false, "invalid_agent"
	}

	// Both must be in project or hub mode.
	rMode := readerAgent.MessageMode
	pMode := peerAgent.MessageMode
	if rMode != store.MessageModeProject && rMode != store.MessageModeHub {
		return false, "reader_mode_insufficient"
	}
	if pMode != store.MessageModeProject && pMode != store.MessageModeHub {
		return false, "peer_mode_insufficient"
	}

	// At least one must be hub mode.
	if rMode != store.MessageModeHub && pMode != store.MessageModeHub {
		return false, "no_hub_mode_endpoint"
	}

	// Hub switch must be enabled — authoritative store read (#1686).
	cpmEnabled, _, cpmErr := s.crossProjectMessagingAuthoritative(ctx)
	if cpmErr != nil || !cpmEnabled {
		return false, "cross_project_disabled"
	}
	cpmSetting := crossProjectAuthoritativeSetting{enabled: cpmEnabled, err: cpmErr}

	// Check at least one permitted direction. Pass the pre-fetched
	// authoritative setting to avoid redundant store reads (#1686).
	// Forward: reader→peer
	forwardAllowed, _ := s.authorizeCrossProjectAgentMessage(ctx, readerAgent, peerAgent, rMode, pMode, &cpmSetting)

	// Reverse: peer→reader
	reverseAllowed, _ := s.authorizeCrossProjectAgentMessage(ctx, peerAgent, readerAgent, pMode, rMode, &cpmSetting)

	if !forwardAllowed && !reverseAllowed {
		return false, "no_permitted_direction"
	}

	return true, "cross_project_read_authorized"
}

// treeKey returns the origin owner and owner-created root agent of a's
// creation tree. ok is false when a has no recorded ancestry (fail closed).
// Ancestry is immutable and hub-written: [originUser, rootAgent, ..., directParent].
// When len(Ancestry) == 1, the agent itself is the owner-created root.
func treeKey(a *store.Agent) (owner, root string, ok bool) {
	if a == nil || a.ID == "" || len(a.Ancestry) == 0 || a.Ancestry[0] == "" {
		return "", "", false
	}
	owner = a.Ancestry[0]
	if len(a.Ancestry) == 1 {
		return owner, a.ID, true
	}
	if a.Ancestry[1] == "" {
		return "", "", false
	}
	return owner, a.Ancestry[1], true
}

// sameTree reports whether two agents share the same origin owner and
// owner-created root agent in their immutable Ancestry chains.
func sameTree(a, b *store.Agent) bool {
	ao, ar, aok := treeKey(a)
	bo, br, bok := treeKey(b)
	return aok && bok && ao == bo && ar == br
}

// isDirectParentChild reports whether two agents have a direct parent/child
// relationship. The last element of an agent's Ancestry array is its parent
// (which may be a user or an agent).
func isDirectParentChild(a, b *store.Agent) bool {
	// a is b's parent: b's last ancestry entry is a.ID
	if len(b.Ancestry) > 0 && b.Ancestry[len(b.Ancestry)-1] == a.ID {
		return true
	}
	// b is a's parent: a's last ancestry entry is b.ID
	if len(a.Ancestry) > 0 && a.Ancestry[len(a.Ancestry)-1] == b.ID {
		return true
	}
	return false
}

// IsProjectOwner reports whether the user has the project-owner role (and ONLY
// the owner role, not admin) in the given project. This is stricter than
// isProjectOwnerOrAdmin: for messaging piercing (D6), only the owner role
// confers the ability to message owner/direct/tree agents.
func (s *AuthorizeService) IsProjectOwner(ctx context.Context, userID, projectID string) bool {
	if userID == "" || projectID == "" {
		return false
	}
	roles, err := s.activeDirectProjectRoles(ctx, userID, projectID)
	if err != nil {
		return false
	}
	return roles[store.ProjectRoleOwner]
}

// MessageAncestorFaultReason is the deny reason for a lookup fault in the
// messaging ancestry admission. The text records the fault for logs, and
// its prefix maps (mapReasonToCode) to the same public code the mode's
// ordinary refusal produces, so the response does not reveal that the
// sender is in the target's ancestry.
func MessageAncestorFaultReason(mode string) string {
	if mode == store.MessageModeProject || mode == store.MessageModeHub {
		return "agent.message permission denied: project access check failed (fail-closed)"
	}
	return fmt.Sprintf("user not authorized for target agent with message_mode %q: project access check failed (fail-closed)", mode)
}
