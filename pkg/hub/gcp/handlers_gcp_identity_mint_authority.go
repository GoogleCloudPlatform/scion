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

package gcp

import (
	"context"
	"errors"
	"fmt"
	"log/slog"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// SurfaceAgentGCPTokenMint names the GCP token mint endpoints
// (HandleAgentGCPToken, HandleAgentGCPIdentityToken) in the actAs audit
// records AuthorizeAgentGCPMint emits. Both endpoints use the one label:
// they apply the same rule to the same account.
const SurfaceAgentGCPTokenMint = "agent-gcp-token-mint"

// SurfaceGCSLinkFetch names the GCS link proxy (GET /api/v1/gcs/object) in
// the actAs audit records AuthorizeGCSLinkServiceAccountUse emits.
const SurfaceGCSLinkFetch = "gcs-link-fetch"

// MsgGCPMintNotAuthorized is the 403 body for a mint refused by
// AuthorizeAgentGCPMint. It is neutral: it does not say which layer refused
// or anything about the recorded source.
const MsgGCPMintNotAuthorized = "GCP service account use is not authorized"

// errParentSourceUnresolved marks a recorded source that cannot be turned
// into an actAs caller.
var errParentSourceUnresolved = errors.New("recorded source cannot be resolved")

// AuthorizeAgentGCPMint is the authorization event for one GCP token mint,
// shared by both mint endpoints. It runs after the live record checks
// (resolveAgentGCPAssignment, the exact GCPTokenScopeForSA check and
// ResolveAgentGCPMintFacts), which stay first, and returns true only when
// every layer allows:
//
//  1. Decide(gcp_service_account.use) on the freshly loaded service account
//     for the presenting agent. The agent's token names the exact account
//     (step 5b3 and the step 7b restriction). Step 10 denies when the
//     agent's own delegation chain has an unrecorded hop, and is otherwise
//     the account's parent ceiling: the source recorded on the agent's
//     assignment must currently hold gcp_service_account.assign on this
//     account, within the recorded effect ceiling (applyResourceParentCeiling
//     in authz_resource_parent_ceiling.go). Configured defaults, passthrough
//     translation and past assignments grant nothing by themselves.
//  2. With gcpIamCheckMode enforce, store.EvaluateActAs for that recorded
//     source on the account (ParentSourceActAsAllows); anything but an
//     allow, Indeterminate included, denies. With mode off the Hub policy
//     layer of step 1 alone applies, as at assignment.
//
// Every lookup error denies. It writes no response; the caller writes 403.
func (svc *Service) AuthorizeAgentGCPMint(ctx context.Context, agentRecord *store.Agent, gcpID *store.GCPIdentityConfig) bool {
	if svc == nil || svc.d == nil || agentRecord == nil || gcpID == nil || gcpID.ServiceAccountID == "" {
		return false
	}
	authzSvc := svc.d.Authz()
	st := svc.d.Store()
	callers := svc.d.Callers()
	classifier := svc.d.Classifier()
	if authzSvc == nil || st == nil || callers == nil || classifier == nil {
		return false
	}
	ident, ok := callers.Identity(ctx).(principal.AgentIdentity)
	if !ok || ident == nil || ident.ID() != agentRecord.ID {
		return false
	}
	sa, err := st.GetGCPServiceAccount(ctx, gcpID.ServiceAccountID)
	if err != nil || sa == nil {
		return false
	}

	d := authzSvc.Decide(ctx, authz.AuthzRequest{
		Principal:  authz.ClassifyPrincipal(ident, classifier),
		Credential: authz.ClassifyCredential(ident, classifier),
		Resource:   authz.GcpServiceAccountResource(sa),
		Action:     authzkernel.ActionUse,
		Permission: permissions.PermissionGCPServiceAccountUse,
	})
	if !d.Allowed {
		slog.Info("GCP token mint refused: service account use not authorized",
			"agent_id", agentRecord.ID, "sa_id", sa.ID, "deny_cause", string(d.DenyCause), "reason", d.Reason)
		return false
	}

	return svc.ParentSourceActAsAllows(ctx, d, agentRecord.ID, sa, SurfaceAgentGCPTokenMint)
}

// AuthorizeGCSLinkServiceAccountUse is the same authorization event for the
// GCS link proxy, which mints a read-only token for the sending agent's
// account to fetch an object the agent named in a message. As the token
// handlers do before the mint (agentStandingForbidden), it first refuses a
// sender that is not in good standing (agentStanding: a held or deleted
// agent, a held or deleted agent on its chain, or a root user who is
// inactive or no longer admitted to the project); a standing lookup fault
// refuses too. The request carries the viewer's credential, not the
// agent's, so the use decision is then made for the stored agent record
// (AuthzService.decideStoredAgentServiceAccountUse, with the same step 10
// as the token mint), then the same actAs check on the recorded source
// runs in enforce mode. sa must already have passed ResolveCurrentSA for
// sender. Every lookup error denies. The caller answers every refusal with
// the proxy's uniform not-found response, never the token handlers' 403.
func (svc *Service) AuthorizeGCSLinkServiceAccountUse(ctx context.Context, sender *store.Agent, sa *store.GCPServiceAccount) bool {
	if svc == nil || svc.d == nil || sender == nil || sa == nil {
		return false
	}
	authzSvc := svc.d.Authz()
	if authzSvc == nil {
		return false
	}
	if err := svc.d.AgentStanding(ctx, sender.ID); err != nil {
		slog.Info("GCS link fetch refused: sending agent not in good standing",
			"agent_id", sender.ID, "sa_id", sa.ID, "standing", svc.d.StandingReason(err))
		return false
	}
	d := authzSvc.DecideStoredAgentServiceAccountUse(ctx, sender, sa)
	if !d.Allowed {
		slog.Info("GCS link fetch refused: service account use not authorized",
			"agent_id", sender.ID, "sa_id", sa.ID, "deny_cause", string(d.DenyCause), "reason", d.Reason)
		return false
	}
	return svc.ParentSourceActAsAllows(ctx, d, sender.ID, sa, SurfaceGCSLinkFetch)
}

// ParentSourceActAsAllows is the actAs layer shared by AuthorizeAgentGCPMint
// and AuthorizeGCSLinkServiceAccountUse, run after an allowed use decision
// d. With gcpIamCheckMode enforce it runs store.EvaluateActAs for the
// source recorded on d's parent proof, on sa, under surface; anything but
// an allow, Indeterminate included, denies. Any other mode returns true:
// the Hub policy layer of d alone applies, as at assignment. The actAs
// check writes its own audit record, separate from the decision audit
// record of d.
func (svc *Service) ParentSourceActAsAllows(ctx context.Context, d authz.Decision, agentID string, sa *store.GCPServiceAccount, surface string) bool {
	if svc == nil || svc.d == nil || !d.Allowed {
		return false
	}
	if svc.d.SAAssignCheckMode() != authz.SAAssignCheckEnforce {
		return true
	}
	proof := d.ParentProof()
	if proof == nil {
		// Step 10 always attaches the proof for this permission; a missing
		// one is a wiring fault.
		slog.Error("service account use refused: no parent proof on the use decision",
			"agent_id", agentID, "sa_id", sa.ID, "surface", surface)
		return false
	}
	caller, err := svc.ParentSourceActAsPrincipal(ctx, proof.SourcePrincipal)
	if err != nil {
		slog.Warn("service account use refused: recorded source cannot be checked for actAs",
			"agent_id", agentID, "sa_id", sa.ID, "surface", surface, "error", err)
		return false
	}
	result, err := store.EvaluateActAs(ctx, store.ActAsGate{
		Checker: svc.d.SAAssignChecker(),
		Caller:  caller,
		Surface: surface,
		Audit:   svc.d.SAAssignmentAudit(),
	}, sa)
	if err != nil {
		// No verdict; EvaluateActAs has forced Indeterminate, which denies.
		slog.Warn("service account use: caller-permission check failed",
			"agent_id", agentID, "sa_id", sa.ID, "surface", surface, "error", err)
	}
	if result.Outcome != store.ActAsAllowed {
		slog.Info("service account use refused: recorded source may not act as the service account",
			"agent_id", agentID, "sa_id", sa.ID, "surface", surface,
			"outcome", result.Outcome.String(), "mechanism", result.Mechanism)
		return false
	}
	return true
}

// ParentSourceActAsPrincipal builds the actAs caller for a recorded
// assignment source, the way callerPrincipal builds it for a live caller: a
// user with its email, an agent with its own assign-mode account email (a
// passthrough or block agent has none). A lookup error or a deleted source
// returns an error, which the caller treats as a deny.
func (svc *Service) ParentSourceActAsPrincipal(ctx context.Context, src authz.ProvenancePrincipal) (store.Principal, error) {
	if svc == nil || svc.d == nil {
		return store.Principal{}, ErrGCPServiceUnavailable
	}
	st := svc.d.Store()
	if st == nil {
		return store.Principal{}, ErrGCPServiceUnavailable
	}
	if src.ID == "" {
		return store.Principal{}, errParentSourceUnresolved
	}
	switch src.Kind {
	case store.DelegationPrincipalUser:
		user, err := st.GetUser(ctx, src.ID)
		if err != nil {
			return store.Principal{}, fmt.Errorf("source user lookup: %w", err)
		}
		if user == nil {
			return store.Principal{}, errParentSourceUnresolved
		}
		return store.Principal{Kind: store.PrincipalUser, ID: user.ID, Email: user.Email}, nil
	case store.DelegationPrincipalAgent:
		agent, err := st.GetAgent(ctx, src.ID)
		if err != nil {
			return store.Principal{}, fmt.Errorf("source agent lookup: %w", err)
		}
		if agent == nil || !agent.DeletedAt.IsZero() {
			return store.Principal{}, errParentSourceUnresolved
		}
		p := store.Principal{Kind: store.PrincipalAgent, ID: agent.ID}
		if gcpID, ok := svc.resolveAgentGCPAssignment(agent); ok {
			p.ServiceAccountEmail = gcpID.ServiceAccountEmail
		}
		return p, nil
	default:
		return store.Principal{}, errParentSourceUnresolved
	}
}
