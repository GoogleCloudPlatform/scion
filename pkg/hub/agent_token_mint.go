// Copyright 2026 Google LLC
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// mintSite names an agent-token mint site in the agent_token_issue_denied
// audit record. Each caller passes its own site constant.
type mintSite string

// Agent-token mint sites.
const (
	mintSiteCreate    mintSite = "create"
	mintSiteStart     mintSite = "start"
	mintSiteRestart   mintSite = "restart"
	mintSiteResetAuth mintSite = "reset_auth"
	mintSiteRefresh   mintSite = "refresh"
)

// mutationTypeAgentTokenIssueDenied is the audit mutation type written when a
// mint or refresh issues no token.
const mutationTypeAgentTokenIssueDenied = "agent_token_issue_denied"

// Actor recorded on an agent_token_issue_denied record written with no
// request principal in the context.
const (
	mintAuditSystemActorKind = "system"
	mintAuditSystemActorID   = "hub"
)

// Error classes recorded for a mint error that carries no DenyCause.
const (
	mintErrorClassLookup       = "lookup_error"
	mintErrorClassStanding     = "not_in_standing"
	mintErrorClassSuspended    = "agent_suspended"
	mintErrorClassTokenService = "token_service_error"
)

// errAgentTokenRefreshSuspended is the static error recorded when token
// refresh refuses a suspended agent.
var errAgentTokenRefreshSuspended = errors.New("agent is suspended")

// agentTokenIssueError is the error a mint site returns when
// AuthorizeAgentToken (via authorizeAgentTokenAt) grants no token. It
// unwraps to the cause.
type agentTokenIssueError struct {
	Site mintSite
	// Cause is set for a structural chain outcome (403).
	Cause DenyCause
	// Lookup is set for a store or lookup fault (503).
	Lookup bool
	// Standing is set when the agent is held or not in good standing
	// (ptone/scion#3433): 409 with the suspended message.
	Standing bool
	// ChainBroken is set with Standing when the refusal is a broken,
	// deleted or missing delegation chain rather than a hold or a root user
	// that is not in good standing.
	ChainBroken bool
	// Suspended is set when token refresh is refused because the agent is
	// in PhaseSuspended.
	Suspended bool
	// OwnEdgeMissing is set with Cause when the chain outcome is the
	// agent's own missing edge (errOwnEdgeMissing), the one structural cause
	// a user's reincarnate also repairs.
	OwnEdgeMissing bool
	Err            error
}

func (e *agentTokenIssueError) Error() string {
	return fmt.Sprintf("agent token not issued (%s): %v", e.Site, e.Err)
}

func (e *agentTokenIssueError) Unwrap() error { return e.Err }

// errorClass is the value recorded in the audit record: the DenyCause, or
// the lookup or token-service error class.
func (e *agentTokenIssueError) errorClass() string {
	switch {
	case e.Standing:
		return mintErrorClassStanding
	case e.Suspended:
		return mintErrorClassSuspended
	case e.Cause != "":
		return string(e.Cause)
	case e.Lookup:
		return mintErrorClassLookup
	default:
		return mintErrorClassTokenService
	}
}

// errMintLookup marks a ceiling lookup fault inside AuthorizeAgentToken.
var errMintLookup = errors.New("agent token: ceiling lookup failed")

// AuthorizeAgentToken computes what an agent JWT for the stored agent
// record may carry.
// The scopes are the mint candidates (role scopes plus config-derived
// scopes, after the dev-auth override) filtered by the agent's chain effect
// ceiling; the ancestry is the stored agent.Ancestry. It issues no token on
// any error (no grant): a structural chain outcome returns an error wrapping the
// provenance sentinel, a lookup fault returns an error wrapping
// errMintLookup.
//
// It has no side effects. The token is signed separately, once its run is
// known (SignAgentToken).
func (s *Server) AuthorizeAgentToken(ctx context.Context, agent *store.Agent) (AgentTokenGrant, error) {
	if agent == nil {
		return AgentTokenGrant{}, fmt.Errorf("%w: no agent", authz.ErrProvenanceChain)
	}
	if s.authzService == nil {
		return AgentTokenGrant{}, fmt.Errorf("%w: authorization service not initialized", errMintLookup)
	}

	candidates := s.authzService.MintCandidateScopes(agent)
	if hook := s.mintCandidatesTestHook; hook != nil && testing.Testing() {
		candidates = hook(agent, candidates)
	}
	// A natively assigned Cloud Run agent gets its GCP tokens from its
	// instance, so its token carries no GCP token scope. A lookup fault
	// grants nothing.
	candidates, err := s.withoutNativeIdentityGCPScopes(ctx, agent, candidates)
	if err != nil {
		return AgentTokenGrant{}, fmt.Errorf("%w: %w", errMintLookup, err)
	}
	scopes, err := s.authzService.CeilingFilteredAgentScopes(ctx, agent, candidates)
	if err != nil {
		if isStructuralProvenanceError(err) {
			return AgentTokenGrant{}, err
		}
		return AgentTokenGrant{}, fmt.Errorf("%w: %w", errMintLookup, err)
	}
	// Fail-closed post-condition (ptone/scion#9743): a shell execution
	// container token must never carry any scope outside shellRuntimeScopes.
	if isShellAgent(agent) && !scopesSubsetOf(scopes, authz.ShellRuntimeScopes) {
		return AgentTokenGrant{}, fmt.Errorf("%w: shell agent scope cap violated", errMintLookup)
	}
	// No grant for an agent that is held or not in good standing
	// (ptone/scion#3433). A lookup fault grants nothing either.
	if err := s.agentStanding(ctx, agent.ID); err != nil {
		if errors.Is(err, authz.ErrAgentNotInStanding) {
			return AgentTokenGrant{}, err
		}
		return AgentTokenGrant{}, fmt.Errorf("%w: %w", errMintLookup, err)
	}
	agentName := agent.Slug
	if agentName == "" {
		agentName = agent.Name
	}
	var role string
	if agent.AppliedConfig != nil {
		role = agent.AppliedConfig.AgentRole
	}
	return AgentTokenGrant{
		AgentID:       agent.ID,
		ProjectID:     agent.ProjectID,
		AgentName:     agentName,
		Scopes:        scopes,
		Ancestry:      agent.Ancestry,
		Template:      agent.Template,
		Role:          role,
		Broker:        agent.RuntimeBrokerID,
		DroppedScopes: droppedCeilingOptionalScopes(candidates, scopes),
	}, nil
}

// droppedCeilingOptionalScopes returns, in candidate order, the
// ceilingOptionalRoleScopes among candidates that issued does not carry:
// the scopes a role grants but the chain ceiling left out of the token.
func droppedCeilingOptionalScopes(candidates, issued []AgentTokenScope) []AgentTokenScope {
	var out []AgentTokenScope
	for _, scope := range candidates {
		if authz.CeilingOptionalRoleScopes[scope] && !slices.Contains(issued, scope) && !slices.Contains(out, scope) {
			out = append(out, scope)
		}
	}
	return out
}

// debugOnlyDroppedScopes are ceiling-optional role scopes whose omission from
// an agent token is logged at Hub debug rather than surfaced as a user-facing
// dispatch warning (ptone/scion#9452). Minting, grant.DroppedScopes, and the
// delegation ceiling are unaffected; an agent that later attempts an operation
// requiring one of these scopes receives a 403 missing_scope error with the
// reissue hint.
var debugOnlyDroppedScopes = map[AgentTokenScope]bool{
	ScopeProjectSkillWrite:            true,
	ScopeProjectArtifactRequestReview: true,
	ScopeProjectArtifactAppPublish:    true,
	ScopeProjectArtifactAppRespond:    true,
	ScopeSystemOneEvaluate:            true,
}

// debugOnlyDroppedScopesFromGrant returns the dropped scopes on grant that are
// demoted to Hub debug logging rather than user-facing dispatch warnings.
func debugOnlyDroppedScopesFromGrant(grant *AgentTokenGrant) []AgentTokenScope {
	if grant == nil || len(grant.DroppedScopes) == 0 {
		return nil
	}
	var out []AgentTokenScope
	for _, scope := range grant.DroppedScopes {
		if debugOnlyDroppedScopes[scope] {
			out = append(out, scope)
		}
	}
	return out
}

// droppedScopesWarning is the create and start warning for a grant whose
// chain ceiling left out user-visible ceiling-optional role scopes, or "" when
// it left out none (ptone/scion#4569, ptone/scion#8324). Scopes listed in
// debugOnlyDroppedScopes are excluded here and logged at Hub debug instead
// (ptone/scion#9452). An agent created by a parent whose ceiling lacks a
// ceiling-optional scope still gets its role, while operations requiring that
// scope fail with missing_scope; this says so up front for non-demoted scopes.
func droppedScopesWarning(agent *store.Agent, grant *AgentTokenGrant) string {
	if grant == nil || len(grant.DroppedScopes) == 0 {
		return ""
	}
	names := make([]string, 0, len(grant.DroppedScopes))
	for _, scope := range grant.DroppedScopes {
		if debugOnlyDroppedScopes[scope] {
			continue
		}
		names = append(names, string(scope))
	}
	if len(names) == 0 {
		return ""
	}
	// The command names the agent by slug only: a display name may hold
	// spaces or other characters that break the command when pasted.
	agentName := "<agent>"
	if agent != nil && agent.Slug != "" {
		agentName = agent.Slug
	}
	noun, verb := "scope", "it"
	if len(names) > 1 {
		noun, verb = "scopes", "them"
	}
	return fmt.Sprintf("agent token issued without the %s %s: the scope ceiling of the agent's creator does not allow %s, "+
		"so operations requiring %s will fail with missing_scope. Recreating the agent from the same parent gives it the same scopes; "+
		"once the creator holds %s, a hub super-admin can run 'scion reset-auth %s --reissue-scopes'",
		strings.Join(names, " and "), noun, verb, verb, verb, agentName)
}

// SignAgentToken signs grant for runID with the server's token service.
// See AgentTokenService.SignAgentToken: the caller records the returned
// credential.
func (s *Server) SignAgentToken(grant AgentTokenGrant, runID string) (string, *store.AgentCredential, error) {
	s.mu.RLock()
	tokenService := s.agentTokenService
	s.mu.RUnlock()
	if tokenService == nil {
		return "", nil, fmt.Errorf("agent token service not initialized")
	}
	return tokenService.SignAgentToken(grant, runID)
}

// authorizeAgentTokenAt calls gen.AuthorizeAgentToken for the named site.
// On error it writes the agent_token_issue_denied audit record synchronously
// and returns an *agentTokenIssueError.
func authorizeAgentTokenAt(ctx context.Context, gen AgentTokenGenerator, st store.Store, agent *store.Agent, site mintSite) (*AgentTokenGrant, error) {
	grant, err := gen.AuthorizeAgentToken(ctx, agent)
	if err == nil {
		return &grant, nil
	}
	issueErr := &agentTokenIssueError{Site: site, Err: err}
	if errors.Is(err, authz.ErrAgentNotInStanding) {
		issueErr.Standing = true
		issueErr.ChainBroken = standingChainBroken(err)
	} else if cause, structural := ceilingDenyCauseForError(err); structural {
		issueErr.Cause = cause
		issueErr.OwnEdgeMissing = errors.Is(err, authz.ErrOwnEdgeMissing)
	} else if errors.Is(err, errMintLookup) {
		issueErr.Lookup = true
	}
	recordAgentTokenIssueDenied(ctx, st, agent, issueErr)
	return nil, issueErr
}

// errAgentTokenRecord marks a token that was signed but whose credential
// could not be recorded. The token is discarded: an agent token is only
// handed out once its credential is stored.
var errAgentTokenRecord = errors.New("agent credential not recorded")

// signAndRecordAgentToken signs grant for runID and records its credential
// on its own. It is used where no run starts (provision, reset-auth,
// refresh); a run start records the credential with the run (beginRun).
// The token is returned only when the record succeeded.
func signAndRecordAgentToken(ctx context.Context, gen AgentTokenGenerator, st store.Store, grant AgentTokenGrant, runID string) (string, error) {
	token, cred, err := gen.SignAgentToken(grant, runID)
	if err != nil {
		return "", err
	}
	if err := recordAgentCredential(ctx, st, cred); err != nil {
		return "", err
	}
	return token, nil
}

// recordAgentCredential stores cred, or returns an error wrapping
// errAgentTokenRecord.
func recordAgentCredential(ctx context.Context, st store.Store, cred *store.AgentCredential) error {
	if cred == nil {
		return fmt.Errorf("%w: no credential", errAgentTokenRecord)
	}
	if st == nil {
		return fmt.Errorf("%w: no store", errAgentTokenRecord)
	}
	if err := st.CreateAgentCredential(ctx, cred); err != nil {
		return fmt.Errorf("%w: %w", errAgentTokenRecord, err)
	}
	return nil
}

// agentTokenRecordFailedMessage is the message of the response to a mint
// whose credential could not be recorded.
const agentTokenRecordFailedMessage = "the agent token could not be issued; retry later"

// writeAgentTokenRecordError answers a mint whose credential could not be
// recorded (errAgentTokenRecord) with a 500 carrying a fixed message, and
// reports whether it did. The cause is logged, never sent.
func writeAgentTokenRecordError(w http.ResponseWriter, err error) bool {
	if !errors.Is(err, errAgentTokenRecord) {
		return false
	}
	slog.Error("agent token not issued: credential not recorded", "error", err)
	writeError(w, http.StatusInternalServerError, ErrCodeInternalError, agentTokenRecordFailedMessage, nil)
	return true
}

// recordAgentTokenIssueDenied writes the agent_token_issue_denied audit
// record naming the agent, site and error class. It never records scopes.
// A write failure is logged; the mint site has already failed.
func recordAgentTokenIssueDenied(ctx context.Context, st store.Store, agent *store.Agent, e *agentTokenIssueError) {
	agentID := ""
	if agent != nil {
		agentID = agent.ID
	}
	slog.WarnContext(ctx, "agent token not issued",
		"agent_id", agentID, "site", e.Site, "deny_cause", e.errorClass(), "error", e.Err)
	if st == nil {
		return
	}
	summary, _ := json.Marshal(map[string]string{"site": string(e.Site), "deny_cause": e.errorClass()})
	record := &store.MutationAuditRecord{
		MutationType: mutationTypeAgentTokenIssueDenied,
		TargetType:   "agent",
		TargetID:     agentID,
		AfterSummary: string(summary),
		Timestamp:    time.Now(),
	}
	auditActorFromContext(ctx).ApplyActor(record)
	if record.ActorPrincipalKind == "" {
		// A hub-initiated mint (reconcile restart, scheduled dispatch) runs
		// with no request principal.
		record.ActorPrincipalKind = mintAuditSystemActorKind
		record.ActorPrincipalID = mintAuditSystemActorID
	}
	if err := st.CreateMutationAudit(ctx, record); err != nil {
		slog.ErrorContext(ctx, "agent token not issued: audit write failed",
			"agent_id", agentID, "site", e.Site, "error", err)
	}
}

// writeAgentTokenIssueError writes the response for a mint error and
// reports whether it did: a structural chain outcome is 403 with
// details.denied_by="delegation_ceiling", a lookup fault is 503. Any other
// error, including a token-service error, is left to the site's existing
// response.
func writeAgentTokenIssueError(w http.ResponseWriter, err error) bool {
	var e *agentTokenIssueError
	if !errors.As(err, &e) {
		return false
	}
	switch {
	case e.Standing && e.ChainBroken && e.Site == mintSiteRefresh:
		// A broken chain tells the agent only that the chain is broken and
		// how it is repaired: no ancestor, and nothing about holds or the
		// root user.
		writeChainBrokenForbidden(w, agentChainBrokenMessage)
		return true
	case e.Standing && e.Site == mintSiteRefresh:
		// The agent refreshing its own token gets the generic refusal,
		// the same answer an agent with no access gets.
		Forbidden(w)
		return true
	case e.Standing && e.ChainBroken:
		writeError(w, http.StatusConflict, ErrCodeConflict, agentChainBrokenMessage,
			map[string]interface{}{"reason": DelegationChainBrokenReason})
		return true
	case e.Standing:
		writeError(w, http.StatusConflict, ErrCodeConflict, agentSuspendedConflictMessage, nil)
		return true
	case e.Cause != "" && ceilingCauseChainBroken(e.Cause):
		writeChainBrokenForbidden(w, agentTokenDenialMessage(e.Cause, e.OwnEdgeMissing))
		return true
	case e.Cause != "":
		writeForbiddenDenial(w, agentTokenDenialMessage(e.Cause, e.OwnEdgeMissing), DeniedByDelegationCeiling)
		return true
	case e.Lookup:
		writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable,
			"Unable to evaluate the agent's delegation ceiling; retry later", nil)
		return true
	default:
		return false
	}
}

// ceilingCauseChainBroken reports whether cause is a structural outcome of a
// delegation chain that is orphaned, missing a record, or ambiguous.
func ceilingCauseChainBroken(cause DenyCause) bool {
	switch cause {
	case DenyCauseCeilingOrphaned, DenyCauseCeilingProvenanceMissing, DenyCauseCeilingProvenanceAmbiguous:
		return true
	}
	return false
}

// writeChainBrokenForbidden writes the 403 of a mint refused because the
// agent's delegation chain is broken: denied_by delegation_ceiling and the
// stable reason code. message names no ancestor.
func writeChainBrokenForbidden(w http.ResponseWriter, message string) {
	writeError(w, http.StatusForbidden, ErrCodeForbidden, message, map[string]interface{}{
		"denied_by": string(DeniedByDelegationCeiling),
		"reason":    DelegationChainBrokenReason,
	})
}

// agentTokenDenialMessage is the neutral response message for a mint that
// the agent's delegation chain does not allow. ownEdgeMissing is true when
// the outcome is the agent's own missing edge (errOwnEdgeMissing). Both an
// own missing edge and a broken/inconsistent chain can be repaired by an
// authorized user reincarnating the agent (reincarnateAuthorityFor,
// ptone/scion#3948, ptone/scion#12572) or recreating it directly.
func agentTokenDenialMessage(cause DenyCause, ownEdgeMissing bool) string {
	switch {
	case cause == DenyCauseCeilingSourceNotAllowed:
		return "The agent's delegation record names a source that is not accepted on this server"
	case ownEdgeMissing:
		return agentTokenOwnEdgeMissingMessage
	case ceilingCauseChainBroken(cause):
		return agentChainBrokenMessage
	default:
		return "The agent's delegation record is missing or inconsistent; " +
			"have an authorized user reincarnate this agent, or recreate it directly (not from another agent)"
	}
}

// agentTokenOwnEdgeMissingMessage is agentTokenDenialMessage's message for
// an agent with no delegation edge of its own.
const agentTokenOwnEdgeMissingMessage = "This agent lost authority because its delegation record is missing; " +
	"have an authorized user reincarnate this agent, or recreate it directly (not from another agent)"

// presentedAgentTokenRunID returns the run the request's agent token was
// issued for, or "" when it was issued without one or the request carries
// no agent token.
func presentedAgentTokenRunID(ctx context.Context) string {
	if claims := GetAgentFromContext(ctx); claims != nil {
		return claims.RunID
	}
	return ""
}
