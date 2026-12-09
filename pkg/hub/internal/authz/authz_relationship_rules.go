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

package authz

// Relationship candidates (ptone/scion#2119).
//
// A named relationship (owner, ancestor, progeny, hub-member service-account
// assign) produces a typed candidate for the requested permission. Every
// candidate passes the same ordered stages before it may grant anything:
//
//  1. relationship_policy  — the permission is listed for the relationship,
//     principal kind and resource type in permissions.RelationshipPolicies;
//  2. untrusted_ancestry   — a relationship derived from the ancestry chain
//     requires hub-attested ancestry, for every principal kind;
//     2b. execution_project — an agent's progeny read requires its source
//     user's live admission to the agent's project;
//     2c. project_access — a local user's owner or ancestor relationship on
//     a project-scoped target requires the user's active access to that
//     project (Decide, for interactive and UAT requests, and the
//     delegation-ceiling walk for a user delegator; see
//     relationshipProjectAccess and RelationshipProjectAccessStage);
//  3. relationship_fact    — the rule's store fact holds (hub membership, a
//     progeny sharing source); a lookup failure rejects the candidate;
//  4. source_inactive      — the sharing source's owner is still active;
//  5. the request's restrictions (credential scope, agent token scope,
//     access constraints) — the same slice the kernel applied.
//
// The first accepted candidate becomes the decision. Every evaluated
// candidate is recorded in DecisionProvenance.Relationships when the
// request asks for an explanation.

import (
	"context"
	"errors"
	"fmt"
	"sync"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubdeps"
	principal2 "github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// RelationshipRuleID names a relationship rule. The values are the
// Relationship strings used in permissions.RelationshipPolicies.
type RelationshipRuleID string

const (
	RelationshipRuleOwner             RelationshipRuleID = "owner"
	RelationshipRuleAncestor          RelationshipRuleID = "ancestor"
	RelationshipRuleProgeny           RelationshipRuleID = "progeny"
	RelationshipRuleHubMemberSAAssign RelationshipRuleID = "hub_member_sa_assign"

	// Association relationships admit launch delivery of a project-, hub-,
	// broker- or agent-scope secret or env var to the delivery credential's
	// agent (authz_material_association.go). Their policy rows name only
	// secret.deliver and env_var.deliver (agent_association names secret.deliver).
	RelationshipRuleProjectAssociation RelationshipRuleID = "project_association"
	RelationshipRuleHubAssociation     RelationshipRuleID = "hub_association"
	RelationshipRuleBrokerAssociation  RelationshipRuleID = "broker_association"
	RelationshipRuleAgentAssociation   RelationshipRuleID = "agent_association"
)

// Rejection kinds recorded on relationship candidates. Restriction kinds
// from the request's restriction slice (for example "credential_scope",
// "access_constraint") are recorded unchanged.
const (
	RelationshipRejectPolicy            = "relationship_policy"
	RelationshipRejectUntrustedAncestry = "untrusted_ancestry"
	RelationshipRejectFact              = "relationship_fact"
	RelationshipRejectSourceInactive    = "source_inactive"

	// RelationshipRejectProjectAccess: the user principal holds no active
	// access (membership or applicable system authority) to the target's
	// project. A policy fact; the deny is not tagged as a fault.
	RelationshipRejectProjectAccess = "project_access"
	// RelationshipRejectProjectAccessError: the project-access check failed
	// on a store or resolution fault. The candidate is rejected (fail
	// closed) and a resulting deny is tagged DenyCauseResolutionError.
	RelationshipRejectProjectAccessError = "project_access_error"
)

// relationshipRejectKeepsKernelReason reports whether a rejection kind
// leaves the kernel's deny reason in place. A permission outside the
// relationship's policy, or a relationship fact that does not hold, means
// the relationship simply does not apply; every other kind is a restriction
// on a relationship that does apply and is named in the deny reason.
func relationshipRejectKeepsKernelReason(kind string) bool {
	return kind == RelationshipRejectPolicy || kind == RelationshipRejectFact
}

// relationshipAncestryAttestedWith is the single check every ancestry-derived
// relationship uses for hub attestation. A nil att fails closed.
func relationshipAncestryAttestedWith(att hubdeps.Attestor, principal authzkernel.PrincipalContext) bool {
	return att != nil && att.AncestryIsHubAttested(principal.Identity)
}

// RelationshipSource identifies the record a relationship derives from.
// It carries identifiers only, never material.
type RelationshipSource struct {
	// Kind is the source kind, e.g. "secret", "skill".
	Kind string `json:"kind"`
	// ID is the source record ID. Recorded only for accepted candidates.
	ID string `json:"id,omitempty"`
	// OwnerID is the sharing-source owner. Recorded only for accepted
	// candidates.
	OwnerID string `json:"ownerId,omitempty"`
}

// RelationshipCandidateResult is the provenance for one relationship
// candidate.
type RelationshipCandidateResult struct {
	Rule       RelationshipRuleID  `json:"rule"`
	Permission string              `json:"permission"`
	Accepted   bool                `json:"accepted"`
	RejectedBy string              `json:"rejectedBy,omitempty"`
	Detail     string              `json:"detail,omitempty"`
	Source     *RelationshipSource `json:"source,omitempty"`
}

// RelationshipCandidate is a relationship that structurally holds between
// the principal and the resource, before any stage has run.
type RelationshipCandidate struct {
	rule RelationshipRuleID
	// usesAncestry marks candidates derived from the ancestry chain; they
	// require hub-attested ancestry.
	usesAncestry bool
	// fact, when set, resolves the rule's store fact. It returns the
	// sharing source (if any), whether the fact holds, a detail, and any
	// store/lookup error (non-nil errors mark the deny indeterminate).
	fact func(ctx context.Context) (*SharingSource, bool, string, error)
	// decision is the allow decision the candidate produces when accepted.
	decision Decision
}

// Rule returns the relationship rule identifier for c.
func (c RelationshipCandidate) Rule() RelationshipRuleID { return c.rule }

// HasFact reports whether c carries a stage-3 fact resolver.
func (c RelationshipCandidate) HasFact() bool { return c.fact != nil }

// EvalFact invokes c's stage-3 fact resolver.
func (c RelationshipCandidate) EvalFact(ctx context.Context) (*SharingSource, bool, string, error) {
	return c.fact(ctx)
}

// relationshipOutcome is the result of evaluating all candidates.
type relationshipOutcome struct {
	results  []RelationshipCandidateResult
	accepted *Decision
	// restrictedBy is the first rejection kind that names a restriction on
	// an applicable relationship (see relationshipRejectKeepsKernelReason).
	restrictedBy string
	// projectAccessFault is set when any candidate was rejected by
	// RelationshipRejectProjectAccessError. Decide tags a resulting deny as
	// DenyCauseResolutionError.
	projectAccessFault bool
	// lookupFault is set when any candidate's stage 3 fact or stage 4
	// source-active check failed due to a store/lookup error. Decide tags a
	// resulting deny as DenyCauseResolutionError.
	lookupFault bool
}

// Results returns the per-candidate relationship evaluation results.
func (o relationshipOutcome) Results() []RelationshipCandidateResult { return o.results }

// Accepted returns the winning allow decision, if any.
func (o relationshipOutcome) Accepted() *Decision { return o.accepted }

// RestrictedBy returns the first restriction rejection kind, if any.
func (o relationshipOutcome) RestrictedBy() string { return o.restrictedBy }

// relationshipProjectAccess enables the project-access stage (2c) for one
// evaluation and carries the admission memo. A nil
// *relationshipProjectAccess disables the stage. Decide's step 9
// (interactive and UAT requests) enables it with the request-scoped memo.
// The delegation-ceiling walk (UserRelationshipAuthority) enables it for a
// user delegator with a fresh memo and no requestCtx (the delegator is not
// the requester): a delegator's relationship grants are honoured only while
// the delegator is admitted to the target's project (ptone/scion#3433).
type relationshipProjectAccess struct {
	memo *ProjectAdmissionCache
	// requestCtx, when set, is the request's own context, used for the
	// stage's admission lookup instead of the memo-masked context the
	// other stages run on. The stage evaluates the requester's own project
	// access, so it may read the requester's memoized principals and
	// bindings; every other stage reads on behalf of another principal and
	// must not.
	requestCtx context.Context
}

// IsHubScopedServiceAccount reports whether the resource is a well-formed
// hub-scoped GCP service account (explicit system parent with empty ParentID).
func IsHubScopedServiceAccount(resource authzkernel.Resource) bool {
	return resource.Type == "gcp_service_account" && IsHubScopedResource(resource)
}

// RelationshipCandidates lists, in a stable order (ancestor, launcher,
// owner, hub-member assign, creator skill, progeny, association), the relationships that
// structurally hold for this principal and resource.
func (a *AuthzService) RelationshipCandidates(principal authzkernel.PrincipalContext, resource authzkernel.Resource, action authzkernel.Action, permissionID string) []RelationshipCandidate {
	var out []RelationshipCandidate

	// Ancestor: the principal is in the resource's creation chain.
	if principal.ID != "" && CanAccessAsAncestor(principal.ID, resource) {
		out = append(out, RelationshipCandidate{
			rule:         RelationshipRuleAncestor,
			usesAncestry: true,
			decision: Decision{
				Allowed:      true,
				Reason:       "relationship grant: ancestor access",
				Scope:        ScopeTypeRelationship,
				MatchedGrant: "ancestor",
			},
		})
	}

	// Launcher: an agent reading the status of an agent it launched,
	// directly or through its descendants (authz_launcher_read.go).
	// Decided from the target's stored record, never from the caller's
	// ancestry claim.
	if c, ok := LauncherCandidate(principal, resource, action, permissionID); ok {
		out = append(out, c)
	}

	// Creator label edit: a local agent editing non-reserved labels on a
	// direct child in the same project (authz_agent_labels.go). Decided
	// from the target's stored record only.
	if c, ok := a.CreatorLabelCandidate(principal, resource, action, permissionID); ok {
		out = append(out, c)
	}

	// Owner: a user principal that owns the resource. For gcp_service_account,
	// ActionAssign is admitted via ownership only on project-scoped accounts
	// with a project parent ID (hub-scoped assign is governed by hub
	// membership; parentless accounts are not assignable).
	if isUserPrincipal(principal.Kind) && resource.OwnerID != "" && resource.OwnerID == principal.ID &&
		(action != authzkernel.ActionAssign || resource.Type != "gcp_service_account" ||
			(resource.ParentType == "project" && resource.ParentID != "")) {
		out = append(out, RelationshipCandidate{
			rule: RelationshipRuleOwner,
			decision: Decision{
				Allowed:      true,
				Reason:       "relationship grant: resource owner",
				Scope:        ScopeTypeRelationship,
				MatchedGrant: "owner",
			},
		})
	}

	// Hub-member assign: a current hub member may assign hub-scoped
	// service accounts.
	if isUserPrincipal(principal.Kind) && principal.ID != "" && IsHubScopedServiceAccount(resource) {
		userID := principal.ID
		out = append(out, RelationshipCandidate{
			rule: RelationshipRuleHubMemberSAAssign,
			fact: func(ctx context.Context) (*SharingSource, bool, string, error) {
				member, err := a.IsCurrentHubMember(ctx, userID)
				if err != nil {
					return nil, false, "hub membership lookup failed", err
				}
				if member {
					return nil, true, "", nil
				}
				return nil, false, "principal is not a current hub member", nil
			},
			decision: Decision{
				Allowed:      true,
				Reason:       "relationship grant: hub member hub-scoped assign",
				Scope:        "hub",
				MatchedGrant: "hub-member-assign",
			},
		})
	}

	// Progeny: an agent reads, uses or receives a sharing source that a
	// member of its ancestry chain opted in, or, for an origin-descendants
	// source such as a personal skill, one owned by the agent's origin
	// (root) user — not merely owned by any member of the chain. The action
	// gate admits read actions and the reviewed exact (permission, action)
	// pairs in ProgenyExactPairs (ProgenyActionAdmitted). ptone/scion#2128
	// consolidated the former dedicated creator-user-skill grant into this
	// common path: the registered "skill" adapter (SkillProgenyAdapter,
	// authz_skill_progeny.go) supplies the per-kind fact-resource-ID and
	// shape refusal. Every kind with a progeny adapter (built-in or
	// registered) gets a candidate, so point reads and ProgenyListPredicate
	// evaluate the same kinds.
	if IsAgentPrincipal(principal.Kind) && ProgenyActionAdmitted(permissionID, action) {
		if relType := a.progenyRelationshipType(resource.Type); relType != "" {
			if agent, ok := principal.Identity.(principal2.AgentIdentity); ok {
				resourceType := resource.Type
				resourceID, eligible := a.progenyFactResourceID(resourceType, resource)
				if eligible {
					granted := allowRelationship(relType, resource.Type, resource.ID, agent.ID())
					// The fact identity is explicit: a HubDeliveryIdentity
					// principal (ptone/scion#2228 part 2) is never itself
					// hub-attested, so the fact reads the stored-agent
					// evidence instead of the asserted AgentIdentity above.
					// The noEvidence guard keeps the fact closure correct
					// independently of stage ordering — it does not rely on
					// stage 2 having already rejected a missing evidence
					// before this fact ever runs.
					factAgent := agent
					noEvidence := false
					if h, ok := principal.Identity.(*HubDeliveryIdentity); ok {
						if h == nil || h.evidence == nil {
							noEvidence = true
						} else {
							factAgent = h.evidence
						}
					}
					out = append(out, RelationshipCandidate{
						rule:         RelationshipRuleProgeny,
						usesAncestry: true,
						fact: func(ctx context.Context) (*SharingSource, bool, string, error) {
							if noEvidence {
								return nil, false, "delivery credential has no stored-agent evidence", nil
							}
							return a.ProgenySourceFor(ctx, factAgent, resourceType, resourceID, permissionID)
						},
						decision: Decision{
							Allowed:      true,
							Reason:       "relationship grant: " + string(relType),
							Scope:        ScopeTypeRelationship,
							MatchedGrant: granted.Provenance.RoleName,
							BindingID:    granted.Provenance.BindingID,
						},
					})
				}
			}
		}
	}

	// Association: launch delivery of a project-, hub- or broker-scope
	// item to the delivery credential's agent (authz_material_association.go).
	// Built only for a hub_delivery principal requesting a deliver
	// permission on a named delivery item.
	if c, ok := a.materialAssociationCandidate(principal, resource, action, permissionID); ok {
		out = append(out, c)
	}

	return out
}

// progenyFactResourceID resolves the ID a progeny candidate's fact should
// query the kind's registered adapter with, and whether resource is
// eligible for a progeny candidate of this kind at all. An adapter that
// implements ProgenyFactResourceIDer (for example SkillProgenyAdapter)
// decides both; every other adapter, and a kind with none registered, is
// queried on resource.ID and is always eligible (the fact stage itself
// reports a missing adapter through the usual relationship_fact rejection).
func (a *AuthzService) progenyFactResourceID(kind string, resource authzkernel.Resource) (string, bool) {
	adapter, _ := a.ProgenyAdapter(kind)
	if fr, ok := adapter.(ProgenyFactResourceIDer); ok {
		return fr.FactResourceID(resource)
	}
	return resource.ID, true
}

// EvaluateRelationshipCandidates runs every structural candidate through
// the common stages. When stopAtFirst is true evaluation stops at the first
// accepted candidate.
func (a *AuthzService) EvaluateRelationshipCandidates(
	ctx context.Context,
	principal authzkernel.PrincipalContext,
	resource authzkernel.Resource,
	action authzkernel.Action,
	permissionID string,
	restrictions []authzkernel.Restriction,
	stopAtFirst bool,
	projectAccess *relationshipProjectAccess,
) relationshipOutcome {
	var out relationshipOutcome
	policyKind := permissions.RelationshipPrincipalKind(string(principal.Kind))

	for _, c := range a.RelationshipCandidates(principal, resource, action, permissionID) {
		res := RelationshipCandidateResult{Rule: c.rule, Permission: permissionID}
		reject := func(kind, detail string) {
			res.RejectedBy = kind
			res.Detail = detail
			if out.restrictedBy == "" && !relationshipRejectKeepsKernelReason(kind) {
				out.restrictedBy = kind
			}
			if kind == RelationshipRejectProjectAccessError {
				out.projectAccessFault = true
			}
		}

		src, ok, fault := a.RunRelationshipStages(ctx, principal, policyKind, resource, action, permissionID, restrictions, c, projectAccess, reject)
		if fault {
			out.lookupFault = true
		}
		if src != nil {
			res.Source = &RelationshipSource{Kind: src.Kind}
		}
		if ok {
			res.Accepted = true
			if src != nil {
				res.Source.ID = src.ID
				res.Source.OwnerID = src.OwnerID
			}
		}
		out.results = append(out.results, res)

		if ok && out.accepted == nil {
			d := c.decision
			out.accepted = &d
			if stopAtFirst {
				break
			}
		}
	}
	return out
}

// RunRelationshipStages applies the ordered stages to one candidate. It
// calls reject for the first failing stage and returns accepted=false;
// otherwise it returns accepted=true. The third return reports whether the
// rejection was caused by a store or lookup fault (stages 3 or 4). The
// sharing source, when the rule has one, is returned once resolved.
func (a *AuthzService) RunRelationshipStages(
	ctx context.Context,
	principal authzkernel.PrincipalContext,
	policyKind string,
	resource authzkernel.Resource,
	action authzkernel.Action,
	permissionID string,
	restrictions []authzkernel.Restriction,
	c RelationshipCandidate,
	projectAccess *relationshipProjectAccess,
	reject func(kind, detail string),
) (*SharingSource, bool, bool) {
	// Stage 1: relationship policy.
	if !permissions.RelationshipPolicyAllows(string(c.rule), policyKind, resource.Type, permissionID) {
		reject(RelationshipRejectPolicy, "permission is not listed for this relationship")
		return nil, false, false
	}

	// Stage 2: hub-attested ancestry. relationshipStageAncestryAttested
	// (authz_delivery_credential.go) is relationshipAncestryAttested for
	// every principal except HubDeliveryIdentity, for which it reads
	// attestation from the stored-agent evidence, scoped to the three
	// deliver permissions (ptone/scion#2228 part 2).
	if c.usesAncestry && !RelationshipStageAncestryAttestedWith(a.att, principal, permissionID) {
		reject(RelationshipRejectUntrustedAncestry, "ancestry is not hub-attested")
		return nil, false, false
	}

	// Stage 2b: execution project. An agent's access to its source user's
	// resources requires that user's live admission to the agent's
	// current project for the exact permission.
	if IsAgentPrincipal(principal.Kind) && ExecutionProjectRule(c.rule) {
		if ok, detail := a.ExecutionProjectAdmission(ctx, principal, permissionID); !ok {
			reject(RelationshipRejectExecutionProject, detail)
			return nil, false, false
		}
	}

	// Stage 2c: project access (ptone/scion#2141). See
	// RelationshipProjectAccessStage for the covered principals, rules and
	// targets.
	if projectAccess != nil {
		stageCtx := ctx
		if projectAccess.requestCtx != nil {
			stageCtx = projectAccess.requestCtx
		}
		if kind, detail := a.RelationshipProjectAccessStage(stageCtx, principal, resource, permissionID, c.rule, projectAccess.memo); kind != "" {
			reject(kind, detail)
			return nil, false, false
		}
	}

	// Stage 3: relationship fact.
	var src *SharingSource
	if c.fact != nil {
		var holds bool
		var detail string
		var factErr error
		src, holds, detail, factErr = c.fact(ctx)
		if !holds {
			reject(RelationshipRejectFact, detail)
			return src, false, factErr != nil
		}
	}

	// Stage 4: sharing-source owner is active and holds the permission.
	if src != nil {
		if holds, detail, srcErr := a.RelationshipSourceStage(ctx, principal, src, resource, action, permissionID); !holds {
			reject(RelationshipRejectSourceInactive, detail)
			return src, false, srcErr != nil
		}
	}

	// Stage 5: the request's restrictions.
	for _, r := range restrictions {
		if r.Check == nil || !r.Check(permissionID) {
			reject(r.Kind, r.Description)
			return src, false, false
		}
	}
	return src, true, false
}

// projectAccessRelationshipRule reports whether rule is a user resource
// relationship that requires active project access on a project-scoped
// target: owner and ancestor.
func projectAccessRelationshipRule(rule RelationshipRuleID) bool {
	return rule == RelationshipRuleOwner || rule == RelationshipRuleAncestor
}

// RelationshipProjectAccessStage is stage 2c (ptone/scion#2141). It returns
// an empty kind when the candidate passes or the stage does not apply, and
// otherwise the rejection kind and detail.
//
// Covered principals: user principals (isUserPrincipal). That is local
// users (PrincipalKindUser and PrincipalKindDev), which includes
// session users and UAT holders (a *ScopedUserIdentity is
// PrincipalKindUser), and federated users (PrincipalKindFederatedUser,
// ptone/scion#3427), whose access comes only from hub-recorded bindings
// keyed to user:<issuer>:<sub>. Agents, federated agents, federated
// services and every other principal kind are unchanged.
//
// Covered rules: owner and ancestor (projectAccessRelationshipRule).
// Progeny and hub-member service-account assign are unchanged.
//
// Covered targets: any target whose structural project scope is set
// (ResourceProjectScope: a project-parented resource, or the project
// itself; a project-parented target with no project ID is rejected),
// for every permission the owner and ancestor policies list on
// that resource type — agent create, read, list, update, delete,
// lifecycle, attach, message, port access and the remaining agent
// permissions; project-scoped template, harness config, skill and GCP
// service account operations; and any other project-parented resource type
// with an owner row. Hub-level and user-scoped targets are unchanged.
//
// The check is ProjectTargetAdmission: current project membership, or
// system authority that applies to the target's project-scoped class.
// Historical creation ancestry or resource ownership never satisfies it.
// The request memo is shared with the bearer gate, so a UAT request reads
// the store once for both checks. A store or resolution fault rejects with
// RelationshipRejectProjectAccessError; any other error or a miss rejects
// with RelationshipRejectProjectAccess.
func (a *AuthzService) RelationshipProjectAccessStage(
	ctx context.Context,
	principal authzkernel.PrincipalContext,
	resource authzkernel.Resource,
	permissionID string,
	rule RelationshipRuleID,
	memo *ProjectAdmissionCache,
) (string, string) {
	if !isUserPrincipal(principal.Kind) {
		return "", ""
	}
	if !projectAccessRelationshipRule(rule) {
		return "", ""
	}
	projectID := ResourceProjectScope(resource)
	if projectID == "" {
		// A project-parented target whose project ID is missing cannot be
		// admitted; it is not treated as a non-project target.
		if resource.ParentType == "project" {
			return RelationshipRejectProjectAccess, "target project is not resolved"
		}
		return "", ""
	}
	res, err := a.ProjectTargetAdmission(ctx, principal, projectID, permissionID, resource, memo)
	if err != nil {
		if IsProjectAccessLookupFault(err) {
			return RelationshipRejectProjectAccessError, "project access check failed (fail-closed)"
		}
		return RelationshipRejectProjectAccess, "principal lacks active access to the target project"
	}
	if !res.Admitted {
		return RelationshipRejectProjectAccess, "principal lacks active access to the target project"
	}
	return "", ""
}

// RelationshipSourceStage is RunRelationshipStages' stage 4 for a resolved
// sharing source. It returns the candidate detail of the first failing
// check.
//
// A HubDeliveryIdentity principal (ptone/scion#2228 part 2b) always takes
// HubDeliverySourceHolds (authz_delivery_credential.go), a typed nil
// included, and never reaches the two checks below. Every other principal
// gets them unchanged: the owner must be active (RelationshipSourceActive),
// and an agent-owned source must hold the permission through its
// delegation chain (RelationshipSourceDelegationHolds).
func (a *AuthzService) RelationshipSourceStage(ctx context.Context, principal authzkernel.PrincipalContext, src *SharingSource, resource authzkernel.Resource, action authzkernel.Action, permissionID string) (bool, string, error) {
	if h, ok := principal.Identity.(*HubDeliveryIdentity); ok {
		holds, detail := a.HubDeliverySourceHolds(ctx, h, src, resource, action, permissionID)
		return holds, detail, nil
	}
	if active, detail, err := a.RelationshipSourceActive(ctx, src.OwnerID); !active {
		return false, detail, err
	}
	// An agent-owned source must hold the permission through its
	// delegation chain.
	if holds, detail, err := a.RelationshipSourceDelegationHolds(ctx, src.OwnerID, resource, permissionID); !holds {
		return false, detail, err
	}
	return true, "", nil
}

// RelationshipSourceActive reports whether a sharing-source owner is
// active. A user owner must exist with active status. An agent owner must
// exist, not be deleted, and have an active root user (the first entry of
// its ancestry chain). Any lookup failure, including a missing store,
// reports inactive and returns a non-nil error so callers can tag the deny
// as indeterminate.
func (a *AuthzService) RelationshipSourceActive(ctx context.Context, ownerID string) (bool, string, error) {
	if ownerID == "" {
		return false, "sharing source has no owner", nil
	}
	if a.store == nil {
		return false, "store not available", errors.New("store not available")
	}
	user, err := a.store.GetUser(ctx, ownerID)
	if err == nil && user != nil {
		if !UserAccountActive(user) {
			return false, "sharing source owner is not active", nil
		}
		return true, "", nil
	}
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return false, "sharing source owner lookup failed", err
	}

	agent, err := a.store.GetAgent(ctx, ownerID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return false, "sharing source owner lookup failed", err
	}
	if err != nil || agent == nil {
		return false, "sharing source owner not found", nil
	}
	if !agent.DeletedAt.IsZero() {
		return false, "sharing source owner agent is deleted", nil
	}
	if len(agent.Ancestry) == 0 || agent.Ancestry[0] == ownerID {
		return false, "sharing source owner agent has no root user", nil
	}
	root, err := a.store.GetUser(ctx, agent.Ancestry[0])
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return false, "sharing source owner agent's root user is not active", err
	}
	if err != nil || !UserAccountActive(root) {
		return false, "sharing source owner agent's root user is not active", nil
	}
	return true, "", nil
}

// RelationshipSourceDelegationHolds reports whether an agent-owned sharing
// source holds permissionID for resource through its delegation chain,
// using the shared chain evaluation. A user owner has no delegation chain and
// holds (its activity is checked by RelationshipSourceActive). Any lookup
// failure reports false and returns a non-nil error so callers can tag the
// deny as indeterminate.
func (a *AuthzService) RelationshipSourceDelegationHolds(ctx context.Context, ownerID string, resource authzkernel.Resource, permissionID string) (bool, string, error) {
	if a.store == nil {
		return false, "store not available", errors.New("store not available")
	}
	agent, err := a.store.GetAgent(ctx, ownerID)
	if errors.Is(err, store.ErrNotFound) {
		return true, "", nil
	}
	if err != nil {
		return false, "sharing source owner agent lookup failed", err
	}
	if agent == nil {
		return false, "sharing source owner agent lookup failed", errors.New("sharing source owner agent lookup returned nil")
	}
	scopeID := agent.ProjectID
	if rp := ResourceProjectScope(resource); rp != "" && rp != scopeID {
		scopeID = rp
	}
	if scopeID == "" {
		return false, "sharing source owner agent has no project", nil
	}
	var cause DenyCause
	allowed, reason, err := a.WalkDelegationChainWithCause(ctx, resource, authzkernel.ActionRead, permissionID, agent.ID, true, store.RoleScopeProject, scopeID, nil, &cause)
	if err != nil {
		return false, "sharing source owner agent delegation lookup failed", err
	}
	if !allowed && (cause == DenyCauseResolutionError || cause == DenyCauseCeilingError) {
		return false, "sharing source owner agent delegation lookup failed", errors.New(reason)
	}
	if !allowed {
		return false, "sharing source owner agent's delegation does not hold the permission", nil
	}
	return true, "", nil
}

// =============================================================================
// Progeny sharing sources
// =============================================================================

// SharingPolicy states how a sharing source becomes available to the
// descendants of its owner.
type SharingPolicy string

const (
	// SharingPolicyOriginDescendants: available to agents whose origin user
	// is the owner, without an opt-in (personal skills).
	SharingPolicyOriginDescendants SharingPolicy = "origin_descendants"
	// SharingPolicyOptInRequired: available only when the owner opted the
	// source in (secrets, env vars, skill injections).
	SharingPolicyOptInRequired SharingPolicy = "opt_in_required"
)

// SharingSource is the fact a progeny adapter supplies for one source
// record. It carries identifiers only, never material. The adapter chooses
// which field is the owner (for example CreatedBy or ScopeUserID). Owner
// activity is resolved centrally by the relationship stage, not by the
// adapter.
type SharingSource struct {
	Kind    string
	ID      string
	OwnerID string
	Policy  SharingPolicy
	OptedIn bool
}

// ProgenyQuery is what a progeny adapter receives. Ancestry is always
// hub-attested: the relationship stage checks attestation before any
// adapter is called. ResourceID is empty for bucket-level (list) queries.
type ProgenyQuery struct {
	Kind       string
	ResourceID string
	Ancestry   []string
}

// ProgenyFactAdapter supplies sharing sources of one kind.
type ProgenyFactAdapter interface {
	// Kind is the resource type the adapter serves (e.g. "secret").
	Kind() string
	// ReadPermissions lists the registered permissions a progeny
	// candidate of this kind may carry: read-class permissions, and
	// reviewed exact pairs from ProgenyExactPairs on the adapter's own
	// resource type. RegisterProgenyAdapter
	// reads the set once, validates it and stores a copy; decisions use
	// that stored copy and do not call ReadPermissions again.
	ReadPermissions() []string
	// Sources returns the sharing sources visible to the ancestry chain.
	Sources(ctx context.Context, q ProgenyQuery) ([]SharingSource, error)
}

// ProgenyFactResourceIDer is an optional interface a ProgenyFactAdapter may
// implement when its sharing-source fact is not keyed by Resource.ID. For
// example, a personal skill's sharing source is its owning-user bucket
// (Resource.ScopeUserID), not a per-skill record ID, so the same fact
// evaluation serves both a concrete skill (Resource.ID set) and the
// ID-less bucket probe agentSkillAccessScope uses (Resource.ID empty,
// Resource.ScopeUserID set).
//
// FactResourceID reports the ID to query the adapter's Sources with for
// resource, and whether resource is eligible for a progeny candidate of
// this adapter's kind at all — an adapter also decides per-resource
// shape refusals here (for example a skill Resource with no ScopeKind).
// An adapter that does not implement this interface is queried on
// Resource.ID directly, unconditionally eligible.
type ProgenyFactResourceIDer interface {
	FactResourceID(resource authzkernel.Resource) (id string, eligible bool)
}

// RelationshipReadClassActions are the registry actions a read-only
// relationship (and a progeny adapter) may carry.
var RelationshipReadClassActions = map[string]bool{"read": true, "list": true, "verify": true, "secret_read": true}

// ProgenyExactPairs lists the reviewed non-read (permission, action) pairs a
// progeny candidate may carry, keyed by the exact canonical permission (F
// design f2-material-selection section 4.6 and 4.8; ptone/scion#2129):
//
//   - secret.use with ActionUse: runtime retrieval of a user-scope secret;
//   - secret.deliver and env_var.deliver with ActionDeliver: launch delivery
//     of a user-scope item.
//
// Each value is the registry action of its permission. Use and deliver are
// not read-class: they are absent from RelationshipReadClassActions and from
// IsReadOnlyOperation, so the delegation ceiling fails closed for them. A
// deliver permission has no agent JWT scope, so an agent token cannot
// satisfy it. skill_injection.deliver is granted by skill_default, not by
// progeny, and is not listed.
var ProgenyExactPairs = map[string]authzkernel.Action{
	"secret.use":      authzkernel.ActionUse,
	"secret.deliver":  authzkernel.ActionDeliver,
	"env_var.deliver": authzkernel.ActionDeliver,
}

// progenyExactPair reports whether (permissionID, action) is a reviewed
// progeny pair in ProgenyExactPairs.
func progenyExactPair(permissionID string, action authzkernel.Action) bool {
	want, ok := ProgenyExactPairs[permissionID]
	return ok && want == action
}

// ProgenyActionAdmitted is the progeny candidate's action gate. A read
// action is admitted for any permission outside ProgenyExactPairs (the
// relationship policy and the adapter's permission set decide which); any
// other action is admitted only as a reviewed exact pair.
func ProgenyActionAdmitted(permissionID string, action authzkernel.Action) bool {
	if action == authzkernel.ActionRead {
		_, exact := ProgenyExactPairs[permissionID]
		return !exact
	}
	return progenyExactPair(permissionID, action)
}

// RegistryPermission returns the registry entry for a permission ID.
func RegistryPermission(id string) (permissions.Permission, bool) {
	for _, p := range permissions.Registry {
		if p.ID == id {
			return p, true
		}
	}
	return permissions.Permission{}, false
}

// ErrProgenyAdapter is returned for an adapter registration that cannot be
// accepted.
var ErrProgenyAdapter = errors.New("invalid progeny adapter")

// progenyOptInKinds are the sharing-source kinds served by the built-in
// store adapter. Their sources are shared only through an explicit opt-in:
// a source of one of these kinds with any other SharingPolicy is never
// shared, whichever adapter supplies it.
// "env_var" is the registry resource type and "envvar" the relationship
// adapter's original string; both are served from the env var store.
var progenyOptInKinds = map[string]bool{"secret": true, "envvar": true, "env_var": true, "skill_injection": true}

// registeredProgenyAdapter is an adapter together with the read
// permissions validated at registration.
type registeredProgenyAdapter struct {
	adapter ProgenyFactAdapter
	perms   []string
}

// progenyAdapterRegistry holds adapters registered through
// RegisterProgenyAdapter, keyed by kind.
type progenyAdapterRegistry struct {
	mu       sync.RWMutex
	adapters map[string]registeredProgenyAdapter
	// builtinReleased lists built-in kinds whose store adapter has been
	// explicitly released so another adapter may register for the kind.
	// Only test helpers set it.
	builtinReleased map[string]bool
}

// RegisterProgenyAdapter registers an adapter for one sharing-source kind.
// Every permission must be registered and either read-class or a reviewed
// exact pair (ProgenyExactPairs) whose registry resource is the adapter's
// kind; a kind
// may be registered once. A kind served by the built-in store adapter
// (progenyOptInKinds) is refused. The validated permission set is copied
// and stored with the adapter; decisions read that copy.
func (a *AuthzService) RegisterProgenyAdapter(adapter ProgenyFactAdapter) error {
	if adapter == nil || adapter.Kind() == "" {
		return fmt.Errorf("%w: adapter must name a kind", ErrProgenyAdapter)
	}
	perms := append([]string(nil), adapter.ReadPermissions()...)
	if len(perms) == 0 {
		return fmt.Errorf("%w: %s: no read permissions", ErrProgenyAdapter, adapter.Kind())
	}
	for _, id := range perms {
		p, ok := RegistryPermission(id)
		if !ok {
			return fmt.Errorf("%w: %s: permission %q is not registered", ErrProgenyAdapter, adapter.Kind(), id)
		}
		if RelationshipReadClassActions[p.Action] {
			continue
		}
		if !progenyExactPair(id, authzkernel.Action(p.Action)) || p.Resource != adapter.Kind() {
			return fmt.Errorf("%w: %s: permission %q is neither read-class nor a reviewed progeny pair for this kind", ErrProgenyAdapter, adapter.Kind(), id)
		}
	}
	a.progenyAdapters.mu.Lock()
	defer a.progenyAdapters.mu.Unlock()
	if a.progenyAdapters.adapters == nil {
		a.progenyAdapters.adapters = map[string]registeredProgenyAdapter{}
	}
	if _, exists := a.progenyAdapters.adapters[adapter.Kind()]; exists {
		return fmt.Errorf("%w: %s: already registered", ErrProgenyAdapter, adapter.Kind())
	}
	if progenyOptInKinds[adapter.Kind()] && !a.progenyAdapters.builtinReleased[adapter.Kind()] {
		return fmt.Errorf("%w: %s: served by the built-in store adapter", ErrProgenyAdapter, adapter.Kind())
	}
	a.progenyAdapters.adapters[adapter.Kind()] = registeredProgenyAdapter{adapter: adapter, perms: perms}
	return nil
}

// ProgenyAdapter returns the adapter for a kind and its permissions: a
// registered adapter with the set stored at registration, or the built-in
// store adapter for secret, env_var, envvar and skill_injection with its
// fixed set. The returned slice is a copy.
func (a *AuthzService) ProgenyAdapter(kind string) (ProgenyFactAdapter, []string) {
	a.progenyAdapters.mu.RLock()
	reg, ok := a.progenyAdapters.adapters[kind]
	a.progenyAdapters.mu.RUnlock()
	if ok && reg.adapter != nil {
		return reg.adapter, append([]string(nil), reg.perms...)
	}
	if a.store == nil || !progenyOptInKinds[kind] {
		return nil, nil
	}
	builtin := StoreProgenyAdapter{kind: kind, store: a.store}
	return builtin, builtin.ReadPermissions()
}

// hasRegisteredProgenyAdapter reports whether an adapter was registered
// for kind through RegisterProgenyAdapter.
func (a *AuthzService) hasRegisteredProgenyAdapter(kind string) bool {
	a.progenyAdapters.mu.RLock()
	defer a.progenyAdapters.mu.RUnlock()
	_, ok := a.progenyAdapters.adapters[kind]
	return ok
}

// progenyRelationshipType names the progeny relationship for a resource
// type: the built-in relationship type, or, for a kind with a registered
// adapter, "progeny_<kind>_read". It is empty when the kind has no
// progeny adapter, in which case no progeny candidate is built.
func (a *AuthzService) progenyRelationshipType(kind string) RelationshipType {
	if relType := RelationshipTypeForResource(kind); relType != "" {
		return relType
	}
	if kind != "" && a.hasRegisteredProgenyAdapter(kind) {
		return RelationshipType("progeny_" + kind + "_read")
	}
	return ""
}

// adapterServesPermission reports whether permissionID is in perms, the
// adapter's read permissions as returned by ProgenyAdapter.
func adapterServesPermission(perms []string, permissionID string) bool {
	for _, id := range perms {
		if id == permissionID {
			return true
		}
	}
	return false
}

// StoreProgenyAdapter serves opt-in sharing sources from the store's
// ListProgeny* queries. The owner is the record's CreatedBy.
type StoreProgenyAdapter struct {
	kind  string
	store store.Store
}

func (s StoreProgenyAdapter) Kind() string { return s.kind }

// ReadPermissions returns the built-in permission set per kind: the
// compatibility read project.secret_read plus the reviewed exact pairs for
// secret, and env_var.deliver for env_var. envvar and skill_injection carry
// none through Decide.
func (s StoreProgenyAdapter) ReadPermissions() []string {
	switch s.kind {
	case "secret":
		return []string{PermissionProjectSecretRead, "secret.use", "secret.deliver"}
	case "env_var":
		return []string{"env_var.deliver"}
	default:
		return nil
	}
}

func (s StoreProgenyAdapter) Sources(ctx context.Context, q ProgenyQuery) ([]SharingSource, error) {
	var out []SharingSource
	add := func(id, createdBy string, optedIn bool) {
		if q.ResourceID != "" && id != q.ResourceID {
			return
		}
		out = append(out, SharingSource{Kind: s.kind, ID: id, OwnerID: createdBy, Policy: SharingPolicyOptInRequired, OptedIn: optedIn})
	}
	switch s.kind {
	case "secret":
		records, err := s.store.ListProgenySecrets(ctx, q.Ancestry)
		if err != nil {
			return nil, fmt.Errorf("ListProgenySecrets: %w", err)
		}
		for _, r := range records {
			add(r.ID, r.CreatedBy, r.AllowProgeny)
		}
	case "envvar", "env_var":
		records, err := s.store.ListProgenyEnvVars(ctx, q.Ancestry)
		if err != nil {
			return nil, fmt.Errorf("ListProgenyEnvVars: %w", err)
		}
		for _, r := range records {
			add(r.ID, r.CreatedBy, r.AllowProgeny)
		}
	case "skill_injection":
		records, err := s.store.ListProgenySkillInjections(ctx, q.Ancestry)
		if err != nil {
			return nil, fmt.Errorf("ListProgenySkillInjections: %w", err)
		}
		for _, r := range records {
			add(r.ID, r.CreatedBy, r.AllowProgeny)
		}
	default:
		return nil, fmt.Errorf("unsupported progeny kind: %s", s.kind)
	}
	return out, nil
}

// ProgenyPredicate is the pure sharing check shared by point reads and
// list filtering, so the two cannot disagree.
type ProgenyPredicate struct {
	Kind             string
	AttestedAncestry []string
	// SourceActive reports whether a source owner is active.
	SourceActive func(ownerID string) bool
}

// Shared reports whether the source is shared with the ancestry chain:
// same kind, owner in the chain, and the sharing policy satisfied. Kinds in
// progenyOptInKinds are shared only under SharingPolicyOptInRequired.
func (p ProgenyPredicate) Shared(src SharingSource) bool {
	if len(p.AttestedAncestry) == 0 || src.Kind != p.Kind || src.OwnerID == "" {
		return false
	}
	if progenyOptInKinds[src.Kind] && src.Policy != SharingPolicyOptInRequired {
		return false
	}
	switch src.Policy {
	case SharingPolicyOptInRequired:
		if !src.OptedIn {
			return false
		}
	case SharingPolicyOriginDescendants:
		if p.AttestedAncestry[0] != src.OwnerID {
			return false
		}
	default:
		return false
	}
	return IsInAncestry(p.AttestedAncestry, src.OwnerID)
}

// Matches reports whether a progeny read of src is admitted.
func (p ProgenyPredicate) Matches(src SharingSource) bool {
	return p.Shared(src) && p.SourceActive != nil && p.SourceActive(src.OwnerID)
}

// ProgenyListPredicate returns the predicate for list filtering of one
// kind. A principal that is not a hub-attested agent, or a kind with no
// adapter or no read-class progeny policy row, gets a predicate that matches
// nothing. List filtering is a read: the reviewed use and deliver pairs
// (ProgenyExactPairs) never make a kind listable.
// The request's credential restrictions are applied by the per-record
// Decide call, not by the predicate. The source-delegation clause is
// evaluated per kind, not per record, so the list can be narrower than a
// point read (see the comment in SourceActive).
func (a *AuthzService) ProgenyListPredicate(ctx context.Context, principal authzkernel.PrincipalContext, kind string) ProgenyPredicate {
	none := ProgenyPredicate{Kind: kind}
	if !IsAgentPrincipal(principal.Kind) || !relationshipAncestryAttestedWith(a.att, principal) {
		return none
	}
	agent, ok := principal.Identity.(principal2.AgentIdentity)
	if !ok || len(agent.Ancestry()) == 0 {
		return none
	}
	adapter, perms := a.ProgenyAdapter(kind)
	if adapter == nil {
		return none
	}
	var policyPerms []string
	for _, id := range perms {
		if _, exact := ProgenyExactPairs[id]; exact {
			continue
		}
		if permissions.RelationshipPolicyAllows(string(RelationshipRuleProgeny), "agent", kind, id) {
			policyPerms = append(policyPerms, id)
		}
	}
	// The execution-project stage applies per permission, as on point
	// reads: keep only the permissions the agent's source user is admitted
	// for in the agent's project.
	var admittedPerms []string
	for _, id := range policyPerms {
		if ok, _ := a.ExecutionProjectAdmission(ctx, principal, id); ok {
			admittedPerms = append(admittedPerms, id)
		}
	}
	if len(admittedPerms) == 0 {
		return none
	}
	return ProgenyPredicate{
		Kind:             kind,
		AttestedAncestry: append([]string(nil), agent.Ancestry()...),
		SourceActive: func(ownerID string) bool {
			if active, _, _ := a.RelationshipSourceActive(ctx, ownerID); !active {
				return false
			}
			// An agent-owned source must hold at least one of the kind's
			// progeny read permissions through its delegation chain.
			//
			// List/point divergence (narrower on list): the list has no
			// resource record, so the chain is evaluated against the bare
			// kind (no ID, owner, ancestry or parent). A user delegator's
			// authority that exists only through a relationship to the
			// specific resource (for example, owner of that record) is
			// therefore absent here. A point read evaluates the full
			// resource, so it can admit a source the list omits.
			for _, id := range admittedPerms {
				if holds, _, _ := a.RelationshipSourceDelegationHolds(ctx, ownerID, authzkernel.Resource{Type: kind}, id); holds {
					return true
				}
			}
			return false
		},
	}
}

// EvaluateProgeny reports whether a point read of src is admitted by the
// progeny relationship. It is ProgenyListPredicate(...).Matches(src).
func (a *AuthzService) EvaluateProgeny(ctx context.Context, principal authzkernel.PrincipalContext, src SharingSource) bool {
	return a.ProgenyListPredicate(ctx, principal, src.Kind).Matches(src)
}

// ProgenySourceFor resolves the progeny fact for one resource: the
// sharing source for resourceID, if the adapter serves permissionID, the
// ancestry chain can see the source and its sharing policy is satisfied.
// Attestation has already been checked. A store/adapter error is returned
// so callers can tag the resulting deny as indeterminate.
func (a *AuthzService) ProgenySourceFor(ctx context.Context, agent principal2.AgentIdentity, kind, resourceID, permissionID string) (*SharingSource, bool, string, error) {
	ancestry := agent.Ancestry()
	if len(ancestry) == 0 {
		return nil, false, "agent has no ancestry chain", nil
	}
	adapter, perms := a.ProgenyAdapter(kind)
	if adapter == nil {
		return nil, false, "no sharing-source adapter for " + kind, nil
	}
	if !adapterServesPermission(perms, permissionID) {
		return nil, false, "permission is not served by the sharing-source adapter", nil
	}
	sources, err := adapter.Sources(ctx, ProgenyQuery{Kind: kind, ResourceID: resourceID, Ancestry: ancestry})
	if err != nil {
		if a.logger != nil {
			a.logger.Warn("progeny source lookup failed", "kind", kind, "error", err)
		}
		return nil, false, "sharing-source lookup failed", err
	}
	pred := ProgenyPredicate{Kind: kind, AttestedAncestry: ancestry}
	for i := range sources {
		if sources[i].ID != resourceID {
			continue
		}
		src := sources[i]
		if !pred.Shared(src) {
			return &src, false, "sharing source is not shared with this ancestry chain", nil
		}
		return &src, true, "", nil
	}
	return nil, false, "resource is not a sharing source for this ancestry chain", nil
}
