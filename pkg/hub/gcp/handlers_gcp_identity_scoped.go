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
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/gcpclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

// Top-level, scope-addressed GCP service account routes (P4 item C).
//
// /api/v1/projects/{id}/gcp-service-accounts can only ever name one project's
// accounts, which was sufficient while a project was the only thing an account
// could belong to. Hub-scoped accounts have no project to be nested under, so
// they need a route that takes the scope as a parameter instead of encoding it
// in the path. The nested routes stay exactly as they are: they remain the
// natural address for a project's own accounts and every existing client uses
// them.
//
// The API contract here is sa-arch's, binding on P4 and P5:
//   - flat /api/v1/gcp-service-accounts, param spelled scopeId
//   - hub scope is the value "hub", matching store.ScopeHub. It is deliberately
//     NOT normalised to "global" to match TemplateScopeGlobal -- the two
//     vocabularies stay distinct rather than being papered over here
//   - scopeId is omitted on hub scope and resolved by the server

// gcpScopeRequest is a parsed and validated scope selector from the query
// string.
type gcpScopeRequest struct {
	scope   string
	scopeID string

	// includeHubScoped widens a project-scoped read to also return hub-scoped
	// accounts. Only meaningful with scope=project.
	includeHubScoped bool
}

// parseGCPScopeRequest reads scope/scopeId/includeHubScoped from the query
// string and validates them, writing the error response itself and returning
// false when the caller must stop.
//
// Validation, not coercion. Every rejected combination below could instead be
// silently repaired -- default the scope, ignore the stray parameter, overwrite
// the client's scopeId -- and each repair would turn a caller's mistake into a
// wrong answer delivered with a 200. The specific hazard is a request that
// means one thing to the client and another to the server: a hub-scope read
// carrying a stale scopeId, quietly ignored, returns a list the client believes
// is filtered.
func (svc *Service) parseGCPScopeRequest(w http.ResponseWriter, r *http.Request) (gcpScopeRequest, bool) {
	if svc == nil || svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "GCP service unavailable", nil)
		return gcpScopeRequest{}, false
	}
	query := r.URL.Query()
	scope := query.Get("scope")
	scopeID := query.Get("scopeId")
	_, scopeIDPresent := query["scopeId"]
	includeHubScoped := query.Get("includeHubScoped") == "true"

	// scope is required rather than defaulting to "everything". An unfiltered
	// list here would be a cross-project enumeration of every service account
	// on the hub, which is not something any existing route offers and not
	// something this phase should quietly introduce.
	switch scope {
	case "":
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest,
			"missing required parameter: scope (expected \"project\" or \"hub\")", nil)
		return gcpScopeRequest{}, false

	case store.ScopeProject:
		if scopeID == "" {
			apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest,
				"scopeId is required when scope=project", nil)
			return gcpScopeRequest{}, false
		}

	case store.ScopeHub:
		// The hub's scope ID is the hub instance ID, which the server knows and
		// the client does not. Accepting one from the client would let a
		// request name a hub that is not this one; the server resolving it
		// makes that unrepresentable rather than merely discouraged.
		if scopeIDPresent {
			apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest,
				"scopeId must be omitted when scope=hub; the server resolves it", nil)
			return gcpScopeRequest{}, false
		}

		// Resolved for capability computation and, once P4 item A opens the
		// write path, for the value stored on a new hub-scoped account.
		//
		// INVARIANT (sa-arch, binding across all three tracks): "hub-scoped" is
		// determined by Scope ALONE. No code compares a service account's
		// ScopeID against the hub ID. On a hub-scoped account ScopeID is
		// PROVENANCE -- a record of which hub instance registered it -- and
		// never a predicate. HubID comes from config or a hostname hash and
		// is not stable across a redeploy, so a filter keyed on it would orphan
		// every hub-scoped account the first time a hostname changed, and would
		// do it silently, as an empty list.
		//
		// It is still written rather than left empty: an empty ScopeID collides
		// with the parentless overload in #604.
		scopeID = svc.d.HubID()

	default:
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest,
			"invalid scope: expected \"project\" or \"hub\"", nil)
		return gcpScopeRequest{}, false
	}

	// Rejected rather than ignored: with scope=hub the flag is already implied,
	// and with any other scope it asks for a union that is not defined. Either
	// way the client has said something it does not mean, and silence would
	// hide that.
	if includeHubScoped && scope != store.ScopeProject {
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest,
			"includeHubScoped is only valid with scope=project", nil)
		return gcpScopeRequest{}, false
	}

	return gcpScopeRequest{scope: scope, scopeID: scopeID, includeHubScoped: includeHubScoped}, true
}

// HandleGCPServiceAccounts handles /api/v1/gcp-service-accounts.
func (svc *Service) HandleGCPServiceAccounts(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		svc.listGCPServiceAccountsScoped(w, r)
	case http.MethodPost:
		svc.createGCPServiceAccountScoped(w, r)
	default:
		apierr.MethodNotAllowed(w, http.MethodGet, http.MethodPost)
	}
}

// listGCPServiceAccountsScoped lists service accounts for an explicit scope.
func (svc *Service) listGCPServiceAccountsScoped(w http.ResponseWriter, r *http.Request) {
	if svc == nil || svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "GCP service unavailable", nil)
		return
	}
	st := svc.d.Store()
	if st == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "GCP service unavailable", nil)
		return
	}
	ctx := r.Context()

	req, ok := svc.parseGCPScopeRequest(w, r)
	if !ok {
		return
	}

	filter := store.GCPServiceAccountFilter{
		Scope:            req.scope,
		IncludeHubScoped: req.includeHubScoped,
	}
	if req.scope == store.ScopeProject {
		filter.ScopeID = req.scopeID

		// A missing project is a 404 rather than an empty list. The two are
		// indistinguishable to a caller otherwise, and a typo'd project ID
		// silently reading as "this project has no service accounts" is the
		// kind of answer that gets believed. The same helper as the nested
		// list then requires project read, so both routes answer alike.
		if !svc.authorizeProjectGCPServiceAccountList(w, r, req.scopeID) {
			return
		}
	} else if !svc.authorizeHubGCPServiceAccountList(w, r) {
		return
	}
	// The assign status is opt-in, project scope only, and gated like the
	// status view.
	var assignReq *assignStatusRequest
	if req.scope == store.ScopeProject {
		assignReq = parseAssignStatusRequest(r)
		if assignReq != nil && !svc.AuthorizeAssignStatus(w, r, req.scopeID) {
			return
		}
	}
	// Note what is NOT set for hub scope: ScopeID stays empty, so the filter
	// matches on Scope alone. This is deliberate and matches the OR arm of
	// IncludeHubScoped, so the hub list and the hub half of a project union
	// always agree. Pinning it to HubID instead would make the two disagree
	// whenever a stored row's ScopeID differed -- and hubID is derived from
	// config or a hostname hash, so it is not guaranteed stable across a
	// redeploy. Accounts orphaned by their own hub changing hostname is a worse
	// failure than a filter that is one term looser.

	sas, err := st.ListGCPServiceAccounts(ctx, filter)
	if err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return
	}
	if sas == nil {
		sas = []store.GCPServiceAccount{}
	}

	// Read authorization ran above, with the same helper the nested list uses,
	// so the same rows are readable or not whichever URL asks for them.
	var identity principal.Identity
	if callers := svc.d.Callers(); callers != nil {
		identity = callers.Identity(ctx)
	}
	authzSvc := svc.d.Authz()

	items := make([]GCPServiceAccountWithCapabilities, len(sas))
	if identity != nil && authzSvc != nil {
		resources := make([]authzkernel.Resource, len(sas))
		for i := range sas {
			resources[i] = authz.GcpServiceAccountResource(&sas[i])
		}
		caps := authzSvc.ComputeCapabilitiesBatch(ctx, identity, resources, "gcp_service_account")
		for i := range sas {
			items[i] = GCPServiceAccountWithCapabilities{GCPServiceAccount: sas[i], Cap: caps[i]}
		}
	} else {
		for i := range sas {
			items[i] = GCPServiceAccountWithCapabilities{GCPServiceAccount: sas[i]}
		}
	}

	var scopeCap *authz.Capabilities
	if identity != nil && authzSvc != nil {
		scopeCap = authzSvc.ComputeScopeCapabilities(ctx, identity, req.scope, req.scopeID, "gcp_service_account")
		scopeProject := ""
		if req.scope == store.ScopeProject {
			scopeProject = req.scopeID
		}
		svc.projectGCPServiceAccountCapabilities(ctx, items, scopeCap, scopeProject)
	}

	// Include MintQuota when listing at hub scope and minting is configured.
	// For project scope, quota is surfaced by the nested project route; for hub
	// scope, this is the only list endpoint, so it carries the quota here.
	var mintQuota *GCPMintQuotaInfo
	cfg := svc.d.Config()
	if req.scope == store.ScopeHub && svc.d.IAMAdmin() != nil && cfg.GCPProjectID != "" {
		managed := true
		hubCount, hubErr := st.CountGCPServiceAccounts(ctx, store.GCPServiceAccountFilter{
			Scope:   store.ScopeHub,
			Managed: &managed,
		})
		globalCount, globalErr := st.CountGCPServiceAccounts(ctx, store.GCPServiceAccountFilter{
			Managed: &managed,
		})
		if hubErr != nil || globalErr != nil {
			slog.Warn("hub-scope SA list: failed to count managed SAs for quota",
				"hubErr", hubErr, "globalErr", globalErr)
		} else {
			mintQuota = &GCPMintQuotaInfo{
				HubMinted:    hubCount,
				HubCap:       cfg.GCPMintCapPerHub,
				GlobalMinted: globalCount,
				GlobalCap:    cfg.GCPMintCapGlobal,
			}
		}
	}

	// Project scope warns about the accounts the project's agents can be
	// assigned that no Kubernetes broker profile of the project maps, the same
	// as the nested route. Hub scope warns about hub-scoped accounts no
	// Kubernetes broker profile on the hub maps.
	saPtrs := make([]*store.GCPServiceAccount, len(sas))
	for i := range sas {
		saPtrs[i] = &sas[i]
	}
	var warnings []string
	if req.scope == store.ScopeProject {
		// Brokers are read only when there is an account to describe.
		var profiles []KubernetesProfileMappings
		if len(items) > 0 {
			profiles = svc.ProjectKubernetesProfileMappings(ctx, req.scopeID)
		}
		svc.annotateGCPSAMappings(items, profiles)
		svc.annotateGCPSAAssignStatus(ctx, items, req.scopeID, assignReq)
		warnings = svc.projectSAMappingWarningsFrom(req.scopeID,
			func() ProjectSAMappingView { return ProjectSAMappingViewFrom(profiles) }, saPtrs...)
	} else {
		warnings = svc.HubSAMappingWarnings(ctx, saPtrs...)
	}

	apierr.WriteJSON(w, http.StatusOK, ListGCPServiceAccountsResponse{
		Items:        items,
		Capabilities: scopeCap,
		MintQuota:    mintQuota,
		Warnings:     warnings,
	})
}

// HandleGCPServiceAccountByID handles /api/v1/gcp-service-accounts/{id} and
// /api/v1/gcp-service-accounts/{id}/verify.
//
// WHY THIS ROUTE EXISTS. A hub-scoped account has no project, so the nested
// address /api/v1/projects/{pid}/gcp-service-accounts/{id} can only reach one
// by borrowing an unrelated project's ID -- which works today only because
// ReachableFromProject returns true from everywhere for hub scope. A UI
// rendering a hub-level account detail page would have to invent a project to
// name it with, and a CLI outside any project could not name it at all.
//
// IT NEEDS LESS AUTHORIZATION THAN THE NESTED ROUTE, NOT MORE (sa-arch).
// authorizeGCPServiceAccount takes no project coordinate: it switches on the
// account's own scope. The project ID in the nested path feeds only
// ReachableFromProject, which is a ROUTING check -- "may this account be
// addressed from here" -- not a permission one. Dropping the project from the
// address therefore drops a routing question that has no answer for a
// parentless account, and leaves the authorization exactly as it was.
//
// No POST to a member. Creation is the flat COLLECTION's business, and
// hub-scope mint is registered as a separate route at
// /api/v1/gcp-service-accounts/mint (HandleGCPServiceAccountsMint), which
// Go's ServeMux prefers over this prefix handler because it is a longer
// exact match. Any remaining unknown action falls through to the dispatch
// below as a 404 with no store lookup.
func (svc *Service) HandleGCPServiceAccountByID(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, "/api/v1/gcp-service-accounts/")
	if rest == "" {
		apierr.NotFound(w, "GCP Service Account")
		return
	}

	parts := strings.SplitN(rest, "/", 2)
	saID := parts[0]
	action := ""
	if len(parts) > 1 {
		action = parts[1]
	}

	switch {
	case action == "verify" && r.Method == http.MethodPost:
		svc.verifyGCPServiceAccountByID(w, r, saID)
	case action != "":
		// Covers /mint too. The nested route treats "mint" as a
		// collection-level action; here it is an unknown action on an account
		// whose ID happens to read as "mint", and it must stay that way.
		apierr.NotFound(w, "GCP Service Account action")
	case r.Method == http.MethodGet:
		svc.getGCPServiceAccountByID(w, r, saID)
	case r.Method == http.MethodDelete:
		svc.deleteGCPServiceAccountByID(w, r, saID)
	default:
		apierr.MethodNotAllowed(w, http.MethodGet, http.MethodDelete)
	}
}

// loadParentlessGCPServiceAccount loads an account for the flat by-id route and
// enforces that this route serves PARENTLESS accounts only -- hub scope and
// user scope. A project-scoped account is not found here; it has a project, so
// it has a nested address, and that address is the one that carries the
// project-level authorization the nested handlers apply.
//
// THE 404 IS BEFORE THE AUTHORIZATION CALL AND MUST STAY THERE (sa-arch). A
// 403 in this position would confirm that an account with this ID exists to a
// caller who has no other way to establish that -- the flat route takes no
// project, so there is no prior step in which the caller had to already know
// where the account lives. Ordering the checks the other way round turns this
// route into an existence oracle for every project-scoped account on the hub.
// That is also why the refusal is the same NotFound the missing-row branch
// writes, with no detail distinguishing "wrong scope" from "no such account".
//
// THIS FUNCTION TESTS SCOPE AND NOTHING ELSE. It does not ask who the caller is
// or who created the account -- that is authorizeGCPServiceAccountFlat's job,
// and a copy of it here would be a second description of who may do what,
// drifting from the first. Project scope is a ROUTING fact: such an account has
// a nested address that carries the project-level authorization, so it does not
// need and must not get a second, project-free one.
func (svc *Service) loadParentlessGCPServiceAccount(w http.ResponseWriter, r *http.Request, saID string) (*store.GCPServiceAccount, bool) {
	if svc == nil || svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "GCP service unavailable", nil)
		return nil, false
	}
	st := svc.d.Store()
	if st == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "GCP service unavailable", nil)
		return nil, false
	}
	sa, err := st.GetGCPServiceAccount(r.Context(), saID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			apierr.NotFound(w, "GCP Service Account")
			return nil, false
		}
		apierr.WriteErrorFromErr(w, err, "")
		return nil, false
	}

	if sa.Scope == store.ScopeProject {
		apierr.NotFound(w, "GCP Service Account")
		return nil, false
	}

	return sa, true
}

// authorizeGCPServiceAccountFlat renders a policy verdict for the flat by-id
// route, where a refusal is sometimes a 404 and sometimes a 403.
//
// THE RULE, WHICH IS WHAT IS ENCODED HERE (sa-arch): render 404 when the caller
// COULD NOT OTHERWISE HAVE ESTABLISHED that the account exists; render 403 when
// they could. Applied per scope it does not come out uniform, and the
// non-uniformity is the correct answer rather than an inconsistency to tidy.
//
// A per-scope table of statuses would be easier to read and would be the wrong
// thing to write down, because the table is a CONSEQUENCE of the rule and the
// premises underneath it are expected to move -- see the hub arm. Encode the
// map and a premise shifting under it is invisible; encode the rule, with each
// arm naming the specific path that makes existence establishable, and the
// sentence that has become false is sitting right there to be read.
//
// The policy question itself is not answered here. It is answered once, in
// gcpServiceAccountVerdict, which both routes call.
func (svc *Service) authorizeGCPServiceAccountFlat(w http.ResponseWriter, r *http.Request, sa *store.GCPServiceAccount, action authzkernel.Action) bool {
	verdict, err := svc.gcpServiceAccountVerdict(r.Context(), sa, action)
	if err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return false
	}
	if verdict.allowed {
		return true
	}

	// NO IDENTITY -> 404, BEFORE THE SCOPE SWITCH. #42, found by sa-arch.
	//
	// THE INVARIANT, WHICH IS THE THING TO TEST FOR AND THE THING THAT SURVIVES
	// A REWRITE OF THIS FUNCTION: an identity-less caller must not be able to
	// tell two scopes apart by status code.
	//
	// The rest of this comment is the CAUSE, which is only the reason the
	// invariant was broken in one particular arrangement of the code (aid-em).
	// Read the sentence above; the paragraphs below explain why it once failed.
	//
	// Without this arm the switch below runs anyway and answers 403 for hub
	// scope, 404 for user scope -- which is precisely the leak the noIdentity
	// flag exists to prevent. A caller carrying no user identity could tell the
	// two apart by status alone, on a route where it has established nothing.
	//
	// AND THE CALLER IS NOT HYPOTHETICAL: GetUserIdentityFromContext returns nil
	// for an AGENT, and agents authenticate perfectly well -- UnifiedAuthMiddle-
	// ware admits them -- so every authenticated agent reaching this route lands
	// here. The hub arm's 403 rests on "every user is joined to hub-members on
	// login", which is false for agents: agent principals never include
	// hub-members. It would have been granting a disclosure on a premise
	// explicitly false for the caller receiving it. (The reason string is also
	// empty on a noIdentity verdict, so that 403 carried no message at all.)
	//
	// 404, AND THE NESTED RENDERER NOW ANSWERS 404 HERE TOO (#45). This commit
	// originally reasoned that the two routes should differ, because a nested
	// caller supplied the project themselves. That is true of the PROJECT and
	// beside the point: what the refusal discloses is the ACCOUNT -- its
	// existence and its scope -- which a nested caller supplied nothing about.
	// The invariant is a property of the resource, so it is enforced in both
	// renderers or in neither. See authorizeGCPServiceAccount's doc.
	if verdict.noIdentity {
		apierr.NotFound(w, "GCP Service Account")
		return false
	}

	switch sa.Scope {
	case store.ScopeHub:
		// 403. Existence is ALREADY ESTABLISHABLE by any authenticated caller:
		// every user is joined to hub-members on login, and the seeded
		// hub-member-read-all policy grants read+list on ResourceType "*" at
		// hub scope, so listing hub-scoped accounts is open to all of them.
		// There is no existence left to protect, and a 404 would be a lie that
		// protects nothing while costing the debuggability of exactly the
		// surface this phase is adding.
		//
		// THIS ARM'S PREMISE IS THE ONE EXPECTED TO MOVE. If hub-scoped
		// creation becomes admin-gated (#19), the listability it rests on may
		// be narrowed in the same change -- and then this arm should become a
		// 404 and this comment is what says so. Check hub-member-read-all
		// before assuming this line is still right.
		apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden, verdict.reason, nil)

	case store.ScopeUser:
		// 404. Nothing makes existence establishable: a user-scoped account is
		// not reachable from any project, so the nested route has always 404'd
		// it, and this route is the first HTTP address one has ever had. A 403
		// here would therefore be a brand-new oracle created by this route
		// rather than one inherited from an older surface.
		//
		// It costs no caller an operation. The verdict's user arm denies
		// everyone but the creator, admins included, so this changes the status
		// seen by callers who were refused either way.
		apierr.NotFound(w, "GCP Service Account")

	default:
		// 404, fail-closed. Project scope never reaches here -- the loader
		// already refused it -- and any scope added later arrives with no
		// disclosure analysis done, so it gets the answer that reveals least
		// until someone does that analysis and adds an arm.
		apierr.NotFound(w, "GCP Service Account")
	}

	return false
}

// getGCPServiceAccountByID returns one parentless account with the caller's
// capabilities on it.
//
// The capabilities are the point of the response shape, not decoration. A
// detail view that renders Delete and Verify from the account's EXISTENCE
// offers buttons that 403 on click, and for a hub-scoped account the caller
// who gets that 403 is the common case, not the edge one. Returning the
// computed actions lets the client render authority instead of guessing at it.
func (svc *Service) getGCPServiceAccountByID(w http.ResponseWriter, r *http.Request, saID string) {
	sa, ok := svc.loadParentlessGCPServiceAccount(w, r, saID)
	if !ok {
		return
	}

	if !svc.authorizeGCPServiceAccountFlat(w, r, sa, authzkernel.ActionRead) {
		return
	}

	// A read check on EVERY scope this route serves, where the nested GET runs
	// one for hub scope only. That is not a tightening of the nested route's
	// behaviour by the back door: the scope it leaves unchecked is project
	// scope, and project scope 404s above. For user scope the check is the
	// whole reason the route is safe to expose -- authorizeGCPServiceAccount's
	// user arm is what stops one user reading another's account, and the
	// nested route never had to answer that question because a user-scoped
	// account is not reachable from any project at all.
	items := []GCPServiceAccountWithCapabilities{{GCPServiceAccount: *sa}}
	if callers := svc.d.Callers(); callers != nil {
		if identity := callers.Identity(r.Context()); identity != nil {
			if authzSvc := svc.d.Authz(); authzSvc != nil {
				items[0].Cap = authzSvc.ComputeCapabilities(r.Context(), identity, authz.GcpServiceAccountResource(sa))
				svc.projectGCPServiceAccountCapabilities(r.Context(), items, nil, "")
			}
		}
	}

	apierr.WriteJSON(w, http.StatusOK, items[0])
}

// deleteGCPServiceAccountByID removes one parentless account.
//
// DELETING A HUB-SCOPED ACCOUNT REACHES THE CREATOR GRANT (sa-arch). Whoever
// created a hub-wide credential can destroy it, admin or not, because the
// owner grant matches the resource. That is a property of the existing policy
// set and this route neither introduces nor widens it -- the nested DELETE has
// the same reach today. It is recorded here because this route makes the
// operation easy to find, and because the client-side consequence is binding:
// render the Delete affordance from the computed capabilities, never from the
// account being visible.
func (svc *Service) deleteGCPServiceAccountByID(w http.ResponseWriter, r *http.Request, saID string) {
	sa, ok := svc.loadParentlessGCPServiceAccount(w, r, saID)
	if !ok {
		return
	}

	if !svc.authorizeGCPServiceAccountFlat(w, r, sa, authzkernel.ActionDelete) {
		return
	}

	// Shared with the nested route; see gcp_sa_remove.go.
	svc.RemoveGCPServiceAccount(w, r, sa)
}

// verifyGCPServiceAccountByID re-runs the impersonation check for one
// parentless account. The body is shared with the nested route so the two
// cannot drift; see runGCPServiceAccountVerification.
func (svc *Service) verifyGCPServiceAccountByID(w http.ResponseWriter, r *http.Request, saID string) {
	sa, ok := svc.loadParentlessGCPServiceAccount(w, r, saID)
	if !ok {
		return
	}

	if !svc.authorizeGCPServiceAccountFlat(w, r, sa, authzkernel.ActionVerify) {
		return
	}

	svc.runGCPServiceAccountVerification(w, r, sa, "")
}

// createGCPServiceAccountScoped registers a service account at an explicit
// scope.
func (svc *Service) createGCPServiceAccountScoped(w http.ResponseWriter, r *http.Request) {
	req, ok := svc.parseGCPScopeRequest(w, r)
	if !ok {
		return
	}

	if req.includeHubScoped {
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest,
			"includeHubScoped is not valid on create", nil)
		return
	}

	switch req.scope {
	case store.ScopeProject:
		// Same handler as the nested route, so the two addresses for the same
		// operation cannot drift apart in validation, authorization, or the
		// auto-verify step that follows creation.
		svc.createGCPServiceAccount(w, r, req.scopeID)

	case store.ScopeHub:
		svc.createHubScopedGCPServiceAccount(w, r)

	default:
		// parseGCPScopeRequest admits no other value; this is here so that
		// widening it later cannot silently fall through to a success path.
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest,
			"unsupported scope for service account creation", nil)
	}
}

// createHubScopedGCPServiceAccount registers a BYO (bring-your-own) hub-scoped
// service account. This is D7: non-admin users may register an SA resource by
// providing the email of an SA they own/control. The admin gate is on MINTING,
// not on BYO registration.
//
// Authorization: any current hub member may register a hub-scoped SA. The
// assignment gate (authorizeSAAssignment + mode coupling) prevents the SA from
// being assigned until gcpIamCheckMode=enforce and the caller passes actAs.
func (svc *Service) createHubScopedGCPServiceAccount(w http.ResponseWriter, r *http.Request) {
	if svc == nil || svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "GCP service unavailable", nil)
		return
	}
	callers := svc.d.Callers()
	if callers == nil {
		apierr.Forbidden(w)
		return
	}
	user := callers.User(r.Context())
	if user == nil {
		apierr.Forbidden(w)
		return
	}
	authzSvc := svc.d.Authz()
	classifier := svc.d.Classifier()
	if authzSvc == nil || classifier == nil {
		apierr.Forbidden(w)
		return
	}

	// Authorization: current hub member may register (BYO) a hub-scoped SA.
	// Users with gcp_service_account.create permission bypass the hub-member
	// check; others must be current hub members. Checked before reading the body.
	isAdmin := authzSvc.Decide(r.Context(), authz.AuthzRequest{
		Principal:  authz.ClassifyPrincipal(user, classifier),
		Credential: authz.ClassifyCredential(user, classifier),
		Resource:   authzkernel.Resource{Type: "gcp_service_account", ID: "hub"},
		Action:     authzkernel.Action("create"),
		Permission: "gcp_service_account.create",
	}).Allowed
	if !isAdmin {
		if ok, err := authzSvc.IsCurrentHubMember(r.Context(), user.ID()); err != nil || !ok {
			apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden,
				"You must be a hub member to register a hub-scoped service account", nil)
			return
		}
	}

	var req createGCPServiceAccountRequest
	if err := apierr.ReadJSON(r, &req); err != nil {
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, "invalid request body: "+err.Error(), nil)
		return
	}

	req.Email = strings.TrimSpace(req.Email)
	if req.Email == "" {
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, "missing required field(s): email", nil)
		return
	}
	if !IsValidGCPServiceAccountEmail(req.Email) {
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeValidationError,
			"invalid service account email: must be an email address", nil)
		return
	}

	if req.ProjectID == "" {
		req.ProjectID = ProjectIDFromServiceAccountEmail(req.Email)
	}
	if req.ProjectID == "" {
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest,
			"could not infer projectId from email; please provide it explicitly", nil)
		return
	}

	st := svc.d.Store()
	if st == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "GCP service unavailable", nil)
		return
	}

	code, msg, refused, err := svc.GcpServiceAccountEmailRefusal(r.Context(), req.Email)
	if err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return
	}
	if refused {
		apierr.WriteError(w, http.StatusBadRequest, code, msg, nil)
		return
	}

	sa := &store.GCPServiceAccount{
		ID:            uuid.New().String(),
		Scope:         store.ScopeHub,
		ScopeID:       svc.d.HubID(),
		Email:         req.Email,
		ProjectID:     req.ProjectID,
		DisplayName:   req.DisplayName,
		DefaultScopes: req.Scopes,
		CreatedBy:     user.ID(),
		CreatedAt:     time.Now(),
	}

	if len(sa.DefaultScopes) == 0 {
		sa.DefaultScopes = []string{"https://www.googleapis.com/auth/cloud-platform"}
	}

	if err := st.CreateGCPServiceAccount(r.Context(), sa); err != nil {
		if errors.Is(err, store.ErrAlreadyExists) {
			apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeConflict,
				"a service account with this email already exists", nil)
			return
		}
		apierr.WriteErrorFromErr(w, err, "")
		return
	}

	slog.Info("hub-scoped GCP SA registered (BYO)",
		"sa_id", sa.ID, "email", sa.Email, "createdBy", user.ID())

	// Auto-verify impersonation after registration
	resp := CreateGCPServiceAccountResponse{GCPServiceAccount: *sa}
	if tokenGen := svc.d.TokenGenerator(); tokenGen != nil {
		verifyErr := tokenGen.VerifyImpersonation(r.Context(), sa.Email)
		if err := svc.applyGCPVerificationResult(r.Context(), sa, verifyErr); err != nil {
			// The row exists, so the registration happened; record it.
			svc.logGCPServiceAccountRegisterAudit(r.Context(), sa)
			writeGCPVerificationPersistError(w, sa.ID)
			return
		}
		resp.GCPServiceAccount = *sa
		if verifyErr != nil {
			resp.VerificationFailed = true
			resp.VerificationDetails = &verificationFailedDetails{
				HubServiceAccountEmail: tokenGen.ServiceAccountEmail(),
				TargetEmail:            sa.Email,
			}
		}
	}
	resp.Warnings = svc.HubSAMappingWarnings(r.Context(), sa)
	resp.Warnings = svc.d.WithSAProjectAccessWarning(r.Context(), resp.Warnings, sa)
	svc.logGCPServiceAccountRegisterAudit(r.Context(), sa)

	apierr.WriteJSON(w, http.StatusCreated, resp)
}

// HandleGCPServiceAccountsMint handles POST /api/v1/gcp-service-accounts/mint.
func (svc *Service) HandleGCPServiceAccountsMint(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		apierr.MethodNotAllowed(w, http.MethodPost)
		return
	}

	req, ok := svc.parseGCPScopeRequest(w, r)
	if !ok {
		return
	}

	switch req.scope {
	case store.ScopeHub:
		svc.mintHubScopedGCPServiceAccount(w, r)
	case store.ScopeProject:
		// Project-scope mint has its own nested endpoint. Refusing here avoids
		// a second address for the same operation.
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest,
			"use /api/v1/projects/{id}/gcp-service-accounts/mint for project-scope minting", nil)
	default:
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest,
			"unsupported scope for service account minting", nil)
	}
}

// mintHubScopedGCPServiceAccount creates a new GCP service account at hub scope.
// This mirrors mintGCPServiceAccount in handlers_gcp_identity.go with hub-specific
// authorization (admin-only, no hub-member fallback), quota, and stored record.
//
// TODO: Extract shared IAM/cleanup/validation logic with mintGCPServiceAccount
// into a helper. Deferred from Phase 2 to keep the change set focused on the
// new endpoint rather than refactoring the existing one.
func (svc *Service) mintHubScopedGCPServiceAccount(w http.ResponseWriter, r *http.Request) {
	if svc == nil || svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "GCP service unavailable", nil)
		return
	}
	callers := svc.d.Callers()
	if callers == nil {
		apierr.Forbidden(w)
		return
	}
	user := callers.User(r.Context())
	if user == nil {
		apierr.Forbidden(w)
		return
	}

	// Check that minting is configured
	iamAdmin := svc.d.IAMAdmin()
	if iamAdmin == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable,
			"GCP service account minting is not configured on this Hub", nil)
		return
	}

	cfg := svc.d.Config()
	hubGCPProjectID := cfg.GCPProjectID
	if hubGCPProjectID == "" {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable,
			"GCP project ID is not configured for service account minting", nil)
		return
	}

	// Authorization: admin-only. Uses gcp_service_account.create permission
	// on {Type: "gcp_service_account", ID: "hub"} — the same resource as
	// createHubScopedGCPServiceAccount but WITHOUT the hub-member fallback.
	// Only users with explicit admin-level permission can mint. Checked before
	// reading the request body.
	authzSvc := svc.d.Authz()
	classifier := svc.d.Classifier()
	if authzSvc == nil || classifier == nil {
		apierr.Forbidden(w)
		return
	}
	decision := authzSvc.Decide(r.Context(), authz.AuthzRequest{
		Principal:  authz.ClassifyPrincipal(user, classifier),
		Credential: authz.ClassifyCredential(user, classifier),
		Resource:   authzkernel.Resource{Type: "gcp_service_account", ID: "hub"},
		Action:     authzkernel.Action("create"),
		Permission: "gcp_service_account.create",
	})
	if !decision.Allowed {
		apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden,
			"You don't have permission to mint hub-scoped GCP service accounts", nil)
		return
	}

	st := svc.d.Store()
	if st == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "GCP service unavailable", nil)
		return
	}

	var req mintGCPServiceAccountRequest
	if r.Body != nil {
		if err := apierr.ReadJSON(r, &req); err != nil {
			apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, "invalid request body: "+err.Error(), nil)
			return
		}
	}

	// Enforce per-hub mint cap
	managed := true
	hubCount, err := st.CountGCPServiceAccounts(r.Context(), store.GCPServiceAccountFilter{
		Scope:   store.ScopeHub,
		Managed: &managed,
	})
	if err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return
	}
	if cfg.GCPMintCapPerHub > 0 && hubCount >= cfg.GCPMintCapPerHub {
		apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeConflict,
			fmt.Sprintf("per-hub mint limit reached (%d/%d)", hubCount, cfg.GCPMintCapPerHub), nil)
		return
	}

	// Enforce global mint cap
	if cfg.GCPMintCapGlobal > 0 {
		globalCount, err := st.CountGCPServiceAccounts(r.Context(), store.GCPServiceAccountFilter{
			Managed: &managed,
		})
		if err != nil {
			apierr.WriteErrorFromErr(w, err, "")
			return
		}
		if globalCount >= cfg.GCPMintCapGlobal {
			apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeConflict,
				fmt.Sprintf("global mint limit reached (%d/%d)", globalCount, cfg.GCPMintCapGlobal), nil)
			return
		}
	}

	// Generate or validate the account ID
	var accountID string
	if req.AccountID != "" {
		slug := slugifyAccountID(req.AccountID)
		accountID = "scion-" + slug
	} else {
		accountID, err = generateRandomAccountID()
		if err != nil {
			apierr.WriteErrorFromErr(w, err, "")
			return
		}
	}

	// Validate against GCP rules: 6-30 chars, [a-z][a-z0-9-]*[a-z0-9]
	if len(accountID) < 6 || len(accountID) > 30 {
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeValidationError,
			fmt.Sprintf("account ID %q must be 6-30 characters (got %d)", accountID, len(accountID)), nil)
		return
	}
	if !gcpSAAccountIDRegexp.MatchString(accountID) {
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeValidationError,
			fmt.Sprintf("account ID %q must match [a-z][a-z0-9-]*[a-z0-9]", accountID), nil)
		return
	}

	// Build display name and description
	displayName := req.DisplayName
	if displayName == "" {
		displayName = "Scion hub agent"
	}
	description := req.Description
	if description == "" {
		description = fmt.Sprintf("Minted by Scion Hub (hub scope) by user %s", user.ID())
	}

	// Create the SA in GCP
	saEmail, _, err := iamAdmin.CreateServiceAccount(r.Context(), hubGCPProjectID, accountID, displayName, description)
	if err != nil {
		errStr := err.Error()
		if strings.Contains(errStr, "409") || strings.Contains(errStr, "alreadyExists") {
			apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeConflict,
				fmt.Sprintf("service account %s already exists in project %s", accountID, hubGCPProjectID), nil)
			return
		}
		slog.Error("GCP SA mint (hub scope): failed to create service account",
			"hub_gcp_project_id", hubGCPProjectID, "account_id", accountID, "error", err)
		apierr.WriteError(w, http.StatusBadGateway, apierr.ErrCodeRuntimeError,
			MintCreateErrorMessage(err, hubGCPProjectID), nil)
		return
	}

	// ================================================================
	// IAM mutations — all are REQUIRED. If any fails, the mint is a
	// failure: do NOT store Verified=true, best-effort delete the SA.
	// ================================================================

	cleanupAndFail := func(mutation string, mutErr error) {
		slog.Error("GCP SA mint (hub scope): required IAM mutation failed",
			"mutation", mutation, "sa_email", saEmail, "error", mutErr)
		if delErr := iamAdmin.DeleteServiceAccount(r.Context(), saEmail); delErr != nil {
			slog.Error("GCP SA mint (hub scope): best-effort cleanup of orphaned SA failed",
				"sa_email", saEmail, "error", delErr)
		}
		apierr.WriteError(w, http.StatusBadGateway, apierr.ErrCodeRuntimeError,
			"service account was created but required IAM grants failed; the account is not usable. Contact your administrator.", nil)
	}

	// Token generator must be configured.
	tokenGen := svc.d.TokenGenerator()
	if tokenGen == nil {
		slog.Error("GCP SA mint (hub scope): token generator not configured, cannot grant tokenCreator",
			"sa_email", saEmail)
		if delErr := iamAdmin.DeleteServiceAccount(r.Context(), saEmail); delErr != nil {
			slog.Error("GCP SA mint (hub scope): best-effort cleanup failed after missing token generator",
				"sa_email", saEmail, "error", delErr)
		}
		apierr.WriteError(w, http.StatusBadGateway, apierr.ErrCodeRuntimeError,
			"service account was created but the Hub has no token generator configured; the account is not usable and has been removed", nil)
		return
	}

	hubEmail := tokenGen.ServiceAccountEmail()
	if hubEmail == "" {
		slog.Error("GCP SA mint (hub scope): hub service account email is empty, cannot grant tokenCreator",
			"sa_email", saEmail)
		if delErr := iamAdmin.DeleteServiceAccount(r.Context(), saEmail); delErr != nil {
			slog.Error("GCP SA mint (hub scope): best-effort cleanup failed after empty hub email",
				"sa_email", saEmail, "error", delErr)
		}
		apierr.WriteError(w, http.StatusBadGateway, apierr.ErrCodeRuntimeError,
			"service account was created but the Hub service account email is not configured; the account is not usable and has been removed", nil)
		return
	}

	// Grant Hub SA tokenCreator on the minted SA.
	hubMember := "serviceAccount:" + hubEmail
	if err := gcpclient.RetryIAMGrant(r.Context(), func() error {
		return iamAdmin.SetIAMPolicy(r.Context(), saEmail, hubMember, "roles/iam.serviceAccountTokenCreator")
	}); err != nil {
		cleanupAndFail("tokenCreator grant on minted SA", err)
		return
	}

	// Optionally grant the minted SA serviceAccountUser on itself.
	allowSelfActAs := req.AllowSelfActAs == nil || *req.AllowSelfActAs
	if allowSelfActAs {
		saMember := "serviceAccount:" + saEmail
		if err := gcpclient.RetryIAMGrant(r.Context(), func() error {
			return iamAdmin.SetIAMPolicy(r.Context(), saEmail, saMember, "roles/iam.serviceAccountUser")
		}); err != nil {
			cleanupAndFail("self serviceAccountUser grant on minted SA", err)
			return
		}
		slog.Info("GCP SA mint (hub scope): self-actAs grant succeeded",
			"sa_email", saEmail)
	}

	slog.Info("GCP SA mint (hub scope): SA created and IAM grants succeeded",
		"sa_email", saEmail, "hub_email", hubEmail, "self_act_as", allowSelfActAs)

	// Workload Identity bindings (hub.k8s_workload_identity_setup): best
	// effort, after the required grants. A failed grant never fails the
	// mint; it is reported in the response.
	wiBindings, warningView := svc.hubWorkloadIdentityBindings(r.Context(), saEmail)

	// Store the SA record — only reached when ALL required IAM mutations succeeded.
	sa := &store.GCPServiceAccount{
		ID:                 uuid.New().String(),
		Scope:              store.ScopeHub,
		ScopeID:            svc.d.HubID(),
		Email:              saEmail,
		ProjectID:          hubGCPProjectID,
		DisplayName:        displayName,
		DefaultScopes:      []string{"https://www.googleapis.com/auth/cloud-platform"},
		Verified:           true,
		VerifiedAt:         time.Now(),
		VerificationStatus: store.GCPVerificationVerified,
		CreatedBy:          user.ID(),
		CreatedAt:          time.Now(),
		Managed:            true,
		ManagedBy:          cfg.HubID,
	}

	if err := st.CreateGCPServiceAccount(r.Context(), sa); err != nil {
		slog.Error("GCP SA mint (hub scope): failed to store minted service account, attempting cleanup",
			"sa_email", saEmail, "error", err)
		if delErr := iamAdmin.DeleteServiceAccount(r.Context(), saEmail); delErr != nil {
			slog.Error("GCP SA mint (hub scope): best-effort cleanup of orphaned SA failed after store write error",
				"sa_email", saEmail, "error", delErr)
		}
		if errors.Is(err, store.ErrAlreadyExists) {
			apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeConflict,
				"a service account with this email already exists", nil)
			return
		}
		apierr.WriteErrorFromErr(w, err, "")
		return
	}

	// Audit log the mint
	LogGCPTokenGeneration(r.Context(), svc.d.Audit(), GCPTokenEventMintSA,
		"", "", saEmail, sa.ID, true, "")
	svc.logGCPServiceAccountRegisterAudit(r.Context(), sa)
	svc.LogWorkloadIdentityBindingsAudit(r.Context(), "", sa, wiBindings)

	slog.Info("GCP SA minted (hub scope)",
		"sa_id", sa.ID, "email", saEmail,
		"account_id", accountID, "user", user.ID(),
		"self_act_as", allowSelfActAs)

	apierr.WriteJSON(w, http.StatusCreated, GcpServiceAccountWithWarnings{
		GCPServiceAccount:        *sa,
		Warnings:                 svc.hubSAMappingWarningsFrom(warningView, sa),
		WorkloadIdentityBindings: wiBindings,
	})
}
