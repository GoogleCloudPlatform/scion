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
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"math"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/gcpclient"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
	"github.com/google/uuid"
	"google.golang.org/api/googleapi"
)

// HandleProjectGCPServiceAccounts handles /api/v1/projects/{projectId}/gcp-service-accounts
func (svc *Service) HandleProjectGCPServiceAccounts(w http.ResponseWriter, r *http.Request, projectID string) {
	switch r.Method {
	case http.MethodGet:
		svc.listGCPServiceAccounts(w, r, projectID)
	case http.MethodPost:
		svc.createGCPServiceAccount(w, r, projectID)
	default:
		apierr.MethodNotAllowed(w, http.MethodGet, http.MethodPost)
	}
}

// HandleProjectGCPServiceAccountByID handles /api/v1/projects/{projectId}/gcp-service-accounts/{id}[/action]
func (svc *Service) HandleProjectGCPServiceAccountByID(w http.ResponseWriter, r *http.Request, projectID, saPath string) {
	// Handle collection-level actions first
	if saPath == "mint" && r.Method == http.MethodPost {
		svc.mintGCPServiceAccount(w, r, projectID)
		return
	}

	parts := strings.SplitN(saPath, "/", 2)
	saID := parts[0]
	action := ""
	if len(parts) > 1 {
		action = parts[1]
	}

	if action == "verify" && r.Method == http.MethodPost {
		svc.verifyGCPServiceAccount(w, r, projectID, saID)
		return
	}

	if action == "status" && r.Method == http.MethodGet {
		svc.GetGCPServiceAccountStatus(w, r, projectID, saID)
		return
	}

	if action != "" {
		apierr.NotFound(w, "GCP Service Account action")
		return
	}

	switch r.Method {
	case http.MethodGet:
		svc.getGCPServiceAccount(w, r, projectID, saID)
	case http.MethodDelete:
		svc.deleteGCPServiceAccount(w, r, projectID, saID)
	default:
		apierr.MethodNotAllowed(w, http.MethodGet, http.MethodDelete)
	}
}

type createGCPServiceAccountRequest struct {
	Email       string   `json:"email"`
	ProjectID   string   `json:"projectId"`
	DisplayName string   `json:"displayName"`
	Scopes      []string `json:"defaultScopes,omitempty"`
}

type verificationFailedDetails struct {
	HubServiceAccountEmail string `json:"hubServiceAccountEmail"`
	TargetEmail            string `json:"targetEmail"`
}

// The reachability predicate these handlers use is
// (*store.GCPServiceAccount).ReachableFromProject. It lives on the store type
// rather than here because the same question is asked outside this package --
// see pkg/lifecyclehooks/validate.go -- and packages that cannot import hub
// would otherwise have to reimplement it. Read its doc comment before changing
// any caller: it answers visibility only, and the authorization that must
// follow it for a hub-scoped account is authorizeGCPServiceAccount below.

// gcpSAVerdict is the answer to the POLICY question about a service account:
// may this caller perform this action on it. It carries no HTTP status,
// because the status is not a property of the verdict.
//
// See gcpServiceAccountVerdict for why the two are separated.
type gcpSAVerdict struct {
	allowed bool

	// reason is the refusal, phrased for a 403 body. Empty when allowed, and
	// empty when noIdentity is set -- an unauthenticated caller is told
	// nothing.
	reason string

	// noIdentity distinguishes "no user on this request" from a scope arm's
	// denial, so a renderer can answer it generically instead of leaking which
	// arm it would have hit.
	noIdentity bool
}

// gcpServiceAccountVerdict decides whether the caller may perform action on sa,
// and WRITES NOTHING.
//
// THE SPLIT IS THE POINT, AND IT IS sa-arch'S FINDING. This function used to
// decide and write in one step. That fused two questions that are genuinely
// different:
//
//   - POLICY: may this caller do this? Answered here, once, for every route.
//   - DISCLOSURE: should a refusal read as 403 or 404? That depends on whether
//     the caller could have established the account's existence some other
//     way, which is a property OF THE ROUTE and not of the policy.
//
// While the two were fused, a route that needed a different disclosure answer
// had no way to get one except by re-deriving the policy test ahead of the
// call -- which is exactly the second, drifting description of who-may-do-what
// that the single function existed to prevent. The flat by-id route needs 404
// for user scope, so the split is what lets it have that without owning a
// second copy of the creator test.
//
// The scope split inside is the older substance and is unchanged. While every
// SA was project-scoped, a project-level ActionManage check was a complete
// statement of authority over one. A hub-scoped SA is reachable from every
// project, so that same check would let any project's owner delete a credential
// the whole hub depends on. Hub-scoped SAs are therefore checked against the SA
// resource itself, which gcpServiceAccountResource leaves parentless for
// non-project scopes (P0.2) so that only a hub-scoped policy can match it. That
// containment relies on matchesResource treating a parentless resource as
// outside every project-scoped policy's reach — the #595 fix, without which a
// project-scoped policy would match a hub-scoped SA and this branch would not
// hold.
func (svc *Service) gcpServiceAccountVerdict(ctx context.Context, sa *store.GCPServiceAccount, action authzkernel.Action) (gcpSAVerdict, error) {
	if svc == nil || svc.d == nil {
		return gcpSAVerdict{}, ErrGCPServiceUnavailable
	}
	callers := svc.d.Callers()
	if callers == nil {
		return gcpSAVerdict{noIdentity: true}, nil
	}
	user := callers.User(ctx)
	if user == nil {
		return gcpSAVerdict{noIdentity: true}, nil
	}

	switch sa.Scope {
	case store.ScopeHub:
		authzSvc := svc.d.Authz()
		if authzSvc == nil {
			return gcpSAVerdict{
				reason: "You don't have permission to manage hub-scoped GCP service accounts",
			}, nil
		}
		decision := authzSvc.CheckAccess(ctx, user, authz.GcpServiceAccountResource(sa), action)
		if !decision.Allowed {
			return gcpSAVerdict{
				reason: "You don't have permission to manage hub-scoped GCP service accounts",
			}, nil
		}

	case store.ScopeProject:
		// Unchanged from the pre-Goal-2 behaviour, deliberately: this phase adds
		// hub scope, it does not retune who may manage a project's own SAs.
		st := svc.d.Store()
		if st == nil {
			return gcpSAVerdict{}, ErrGCPServiceUnavailable
		}
		project, err := st.GetProject(ctx, sa.ScopeID)
		if err != nil {
			return gcpSAVerdict{}, err
		}
		decision := svc.projectGCPServiceAccountManageDecision(ctx, user, project)
		if !decision.Allowed {
			return gcpSAVerdict{
				reason: "You don't have permission to manage GCP service accounts in this project",
			}, nil
		}

	case store.ScopeUser:
		// THE ONLY CREATOR TEST FOR USER-SCOPED ACCOUNTS. No admin bypass:
		// every caller but the creator is denied, admins included. Scoped user
		// access tokens are rejected here as well so live enforcement matches
		// ComputeCapabilities. Both routes reach this line; neither has a copy
		// of it.
		if principal.IsScopedUserIdentity(user) {
			return gcpSAVerdict{
				reason: "Scoped user access tokens cannot manage user-scoped GCP service accounts",
			}, nil
		}
		if sa.CreatedBy != user.ID() {
			return gcpSAVerdict{
				reason: "You don't have permission to manage another user's GCP service account",
			}, nil
		}

	default:
		return gcpSAVerdict{
			reason: "Management is not supported for this service account scope",
		}, nil
	}

	return gcpSAVerdict{allowed: true}, nil
}

// projectGCPServiceAccountManageDecision is the one authorization decision
// behind registering, minting, deleting and verifying a project-scoped GCP
// service account: project ActionManage on the owning project. The create
// and mint handlers, the project arm of gcpServiceAccountVerdict, and the
// capability report (projectGCPServiceAccountCapabilities) all call it, so
// the actions the UI offers are the actions the handlers allow.
func (svc *Service) projectGCPServiceAccountManageDecision(ctx context.Context, user principal.UserIdentity, project *store.Project) authz.Decision {
	if svc == nil || svc.d == nil {
		return authz.Decision{Allowed: false}
	}
	authzSvc := svc.d.Authz()
	if authzSvc == nil {
		return authz.Decision{Allowed: false}
	}
	return authzSvc.CheckAccess(ctx, user, authzkernel.Resource{
		Type:    "project",
		ID:      project.ID,
		OwnerID: project.OwnerID,
	}, authzkernel.ActionManage)
}

// projectGCPServiceAccountCapabilities makes the capabilities reported for GCP
// service accounts agree with the handlers that act on them. The generic
// capability computation evaluates gcp_service_account permissions on the
// account, but:
//   - project-scoped register, mint, delete and verify authorize via
//     projectGCPServiceAccountManageDecision;
//   - user-scoped read, delete and verify authorize only the creator via
//     gcpServiceAccountVerdict (no admin bypass), and user-scoped accounts are
//     never assignable;
//   - hub-scoped read, delete and verify authorize via gcpServiceAccountVerdict
//     (which requires a user identity);
//   - malformed project-scoped (empty ScopeID) and unknown/empty scopes are not
//     manageable or assignable.
//
// Each item's capabilities are reconciled here against gcpServiceAccountVerdict
// and scope reachability (narrowing non-project scopes so already-denied
// actions stay denied). When scopeProject is non-empty, collection-level
// create and mint on scopeCap are also re-decided via
// projectGCPServiceAccountManageDecision (mint additionally only when minting
// is configured).
func (svc *Service) projectGCPServiceAccountCapabilities(ctx context.Context, items []GCPServiceAccountWithCapabilities, scopeCap *authz.Capabilities, scopeProject string) {
	if svc == nil || svc.d == nil {
		return
	}
	for i := range items {
		sa := &items[i].GCPServiceAccount
		if items[i].Cap == nil {
			continue
		}
		cap := items[i].Cap
		items[i].Cap = overrideCapabilities(authz.ResourceActions["gcp_service_account"], cap, func(action authzkernel.Action) (bool, bool) {
			switch sa.Scope {
			case store.ScopeProject:
				if sa.ScopeID == "" {
					return false, true
				}
				if action != authzkernel.ActionDelete && action != authzkernel.ActionVerify {
					return false, false
				}
				verdict, err := svc.gcpServiceAccountVerdict(ctx, sa, action)
				return err == nil && verdict.allowed, true

			case store.ScopeHub:
				if action != authzkernel.ActionRead && action != authzkernel.ActionDelete && action != authzkernel.ActionVerify {
					return false, false
				}
				if !authz.CapabilityAllows(cap, action) {
					return false, true
				}
				verdict, err := svc.gcpServiceAccountVerdict(ctx, sa, action)
				return err == nil && verdict.allowed, true

			case store.ScopeUser:
				if action == authzkernel.ActionAssign {
					return false, true
				}
				if action != authzkernel.ActionRead && action != authzkernel.ActionDelete && action != authzkernel.ActionVerify {
					return false, true
				}
				if !authz.CapabilityAllows(cap, action) {
					return false, true
				}
				verdict, err := svc.gcpServiceAccountVerdict(ctx, sa, action)
				return err == nil && verdict.allowed, true

			default:
				return false, true
			}
		})
	}

	if scopeCap == nil || scopeProject == "" {
		return
	}
	var user principal.UserIdentity
	if callers := svc.d.Callers(); callers != nil {
		user = callers.User(ctx)
	}
	manage := false
	if user != nil {
		if st := svc.d.Store(); st != nil {
			if project, err := st.GetProject(ctx, scopeProject); err == nil {
				manage = svc.projectGCPServiceAccountManageDecision(ctx, user, project).Allowed
			}
		}
	}
	cfg := svc.d.Config()
	mintConfigured := svc.d.IAMAdmin() != nil && cfg.GCPProjectID != ""
	*scopeCap = *overrideCapabilities(authz.ScopeActions["gcp_service_account"], scopeCap, func(action authzkernel.Action) (bool, bool) {
		switch action {
		case authzkernel.ActionCreate:
			return manage, true
		case authzkernel.ActionMint:
			return manage && mintConfigured, true
		}
		return false, false
	})
}

// overrideCapabilities rebuilds cap in the canonical order of actions. For
// each action, decide returns (allowed, true) to set the value, or
// (_, false) to keep whatever cap already reported.
func overrideCapabilities(actions []authzkernel.Action, cap *authz.Capabilities, decide func(authzkernel.Action) (bool, bool)) *authz.Capabilities {
	out := make([]string, 0, len(actions))
	for _, action := range actions {
		allowed, decided := decide(action)
		if !decided {
			allowed = authz.CapabilityAllows(cap, action)
		}
		if allowed {
			out = append(out, string(action))
		}
	}
	return &authz.Capabilities{Actions: out}
}

// authorizeGCPServiceAccount renders a verdict for the PROJECT-NESTED routes:
// an IDENTIFIED caller's refusal is a 403, exactly as before the
// verdict/renderer split. An identity-less caller gets 404, the same as the
// flat route.
//
// Unchanged behaviour is the requirement for the identified arms, not an
// accident of the refactor. To reach a nested by-id route a caller has already
// named the project the account lives in, so a 403 discloses nothing they did
// not supply themselves. The flat route's renderer is
// authorizeGCPServiceAccountFlat.
//
// THE noIdentity ARM IS THE EXCEPTION, AND IT IS #45, found by sa-arch running
// the #42 invariant against the arm the #42 commit PINNED. Same sentence, one
// route over:
//
//	AN IDENTITY-LESS CALLER MUST NOT BE ABLE TO TELL TWO SCOPES APART BY
//	STATUS CODE.
//
// The rest of this comment is the cause. The "403 discloses nothing they did
// not supply themselves" justification above is TRUE, and it is about the
// PROJECT. What a 403 here discloses is the ACCOUNT: that the id exists, and
// -- because ReachableFromProject returns true unconditionally for hub scope
// (store/models.go, ScopeHub arm) while project scope requires ScopeID ==
// projectID -- which scope it has. Right sentence, wrong noun. Before this
// arm, nested DELETE answered an identity-less caller naming project P:
//
//	id does not exist           -> 404
//	project-scoped SA in Q != P -> 404 (unreachable)
//	project-scoped SA in P      -> 403
//	hub-scoped SA               -> 403, from EVERY P
//
// so the status separated existence from non-existence, hub scope from project
// scope, and -- by iterating P -- named the owning project of a project-scoped
// account. All three refusals now read 404, which is also what the
// unreachable and the nonexistent cases already read.
//
// CHANGING THIS ARM CANNOT ALTER ANY IDENTIFIED CALLER'S EXPERIENCE, which is
// why it does not breach the unchanged-behaviour requirement above:
// gcpServiceAccountVerdict sets noIdentity exactly when
// GetUserIdentityFromContext returns nil, so anyone with a user identity
// leaves through the scope arms below with their reason string intact. The
// callers inside this arm are agents, which authenticate but carry no user.
func (svc *Service) authorizeGCPServiceAccount(w http.ResponseWriter, r *http.Request, sa *store.GCPServiceAccount, action authzkernel.Action) bool {
	verdict, err := svc.gcpServiceAccountVerdict(r.Context(), sa, action)
	if err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return false
	}
	if verdict.allowed {
		return true
	}
	if verdict.noIdentity {
		apierr.NotFound(w, "GCP Service Account")
		return false
	}
	apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden, verdict.reason, nil)
	return false
}

type CreateGCPServiceAccountResponse struct {
	store.GCPServiceAccount
	VerificationFailed  bool                       `json:"verificationFailed,omitempty"`
	VerificationDetails *verificationFailedDetails `json:"verificationDetails,omitempty"`
	// Warnings are advisory only (see ProjectSAMappingWarnings,
	// HubSAMappingWarnings and saProjectAccessWarning).
	Warnings []string `json:"warnings,omitempty"`
}

// GcpServiceAccountWithWarnings is a service account response plus advisory
// warnings. Embedding keeps the JSON identical to a bare
// store.GCPServiceAccount when there are no warnings.
type GcpServiceAccountWithWarnings struct {
	store.GCPServiceAccount
	Warnings []string `json:"warnings,omitempty"`
	// WorkloadIdentityBindings reports the Workload Identity grants a mint
	// made or skipped (hub.k8s_workload_identity_setup; ptone/scion#3329
	// phase 5). Absent on other responses, when the experiment is off, and
	// when the project has no Kubernetes runtime target.
	WorkloadIdentityBindings []api.WorkloadIdentityBinding `json:"workloadIdentityBindings,omitempty"`
}

func (svc *Service) createGCPServiceAccount(w http.ResponseWriter, r *http.Request, projectID string) {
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

	st := svc.d.Store()
	if st == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "GCP service unavailable", nil)
		return
	}

	// Verify project exists and authorize before reading the request body.
	project, err := st.GetProject(r.Context(), projectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			apierr.NotFound(w, "Project")
			return
		}
		apierr.WriteErrorFromErr(w, err, "")
		return
	}

	// Authorization: project owners and admins can manage GCP service accounts
	decision := svc.projectGCPServiceAccountManageDecision(r.Context(), user, project)
	if !decision.Allowed {
		apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden,
			"You don't have permission to manage GCP service accounts in this project", nil)
		return
	}

	var req createGCPServiceAccountRequest
	if err := apierr.ReadJSON(r, &req); err != nil {
		slog.Debug("GCP SA create: failed to parse request body",
			"project_id", projectID,
			"error", err,
			"content_type", r.Header.Get("Content-Type"),
		)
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
		slog.Debug("GCP SA create: missing required fields",
			"project_id", projectID,
			"has_email", req.Email != "",
			"has_project_id", req.ProjectID != "",
		)
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest,
			"could not infer projectId from email; please provide it explicitly", nil)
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
		Scope:         store.ScopeProject,
		ScopeID:       projectID,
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
				"a service account with this email already exists for this project", nil)
			return
		}
		apierr.WriteErrorFromErr(w, err, "")
		return
	}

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
	resp.Warnings = svc.ProjectSAMappingWarnings(r.Context(), projectID, sa)
	resp.Warnings = svc.d.WithSAProjectAccessWarning(r.Context(), resp.Warnings, sa)
	svc.logGCPServiceAccountRegisterAudit(r.Context(), sa)

	apierr.WriteJSON(w, http.StatusCreated, resp)
}

// GCPServiceAccountWithCapabilities wraps a service account with its per-item capabilities.
type GCPServiceAccountWithCapabilities struct {
	store.GCPServiceAccount
	Cap *authz.Capabilities `json:"_capabilities,omitempty"`
	// Mapping summarizes the listed project's Kubernetes broker profiles
	// that map this account. Set on project-scope lists only.
	Mapping *GCPServiceAccountMappingSummary `json:"mapping,omitempty"`
	// AssignStatus is the account's mapping state on the broker profile
	// the caller chose (assignStatus, profile and broker query parameters).
	// Set on project-scope lists only, and only when asked for.
	AssignStatus *GCPServiceAccountAssignStatus `json:"assignStatus,omitempty"`
}

// GCPMintQuotaInfo provides quota information for minted service accounts.
type GCPMintQuotaInfo struct {
	ProjectMinted int `json:"project_minted"`
	ProjectCap    int `json:"project_cap"` // 0 = unlimited
	HubMinted     int `json:"hub_minted,omitempty"`
	HubCap        int `json:"hub_cap,omitempty"`
	GlobalMinted  int `json:"global_minted"`
	GlobalCap     int `json:"global_cap"`
}

// ListGCPServiceAccountsResponse is the response for listing GCP service accounts.
type ListGCPServiceAccountsResponse struct {
	Items        []GCPServiceAccountWithCapabilities `json:"items"`
	Capabilities *authz.Capabilities                 `json:"_capabilities,omitempty"`
	MintQuota    *GCPMintQuotaInfo                   `json:"mint_quota,omitempty"`
	// Warnings are advisory only: one per listed account no Kubernetes
	// broker profile maps -- the project's profiles for a project list, every
	// profile on the hub for the hub-scope list (see ProjectSAMappingWarnings
	// and HubSAMappingWarnings).
	Warnings []string `json:"warnings,omitempty"`
}

// authorizeProjectGCPServiceAccountList is the read check for a list of a
// project's GCP service accounts, on the nested route and on the top-level
// route with scope=project. It is project.read on the project: any project
// member may list the project's accounts (and, with includeHubScoped, the
// hub-scoped ones it may use), and an agent may list those of its own project
// only, through its project-scoped read binding. A caller outside the project
// is refused.
//
// This is the account-string visibility rule of ptone/scion#4004 (spec §9 Q1):
// any project member, agents included, may see an account's email; a
// non-member may not. The list returns emails, so it is the list that has to
// enforce it.
//
// The project is loaded first, so an unknown project stays a 404 as it was.
func (svc *Service) authorizeProjectGCPServiceAccountList(w http.ResponseWriter, r *http.Request, projectID string) bool {
	if svc == nil || svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "GCP service unavailable", nil)
		return false
	}
	st := svc.d.Store()
	if st == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "GCP service unavailable", nil)
		return false
	}
	project, err := st.GetProject(r.Context(), projectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			apierr.NotFound(w, "Project")
			return false
		}
		apierr.WriteErrorFromErr(w, err, "")
		return false
	}
	return svc.d.Authorize(w, r, authz.ProjectResource(project), authzkernel.ActionRead)
}

// authorizeHubGCPServiceAccountList is the read check for the list of
// hub-scoped GCP service accounts (top-level route, scope=hub): the hub-wide
// collection permission gcp_service_account.list, which the hub-member and
// hub-viewer roles carry. A user who is not a hub member, and an agent, is
// refused; an agent reaches the hub-scoped accounts it may use through its
// own project's list with includeHubScoped.
func (svc *Service) authorizeHubGCPServiceAccountList(w http.ResponseWriter, r *http.Request) bool {
	if svc == nil || svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "GCP service unavailable", nil)
		return false
	}
	return svc.d.AuthorizeWithEvidence(w, r, authzkernel.Resource{Type: "gcp_service_account"}, authzkernel.ActionList,
		authz.HubCollectionEvidence("gcp_service_account.list"))
}

func (svc *Service) listGCPServiceAccounts(w http.ResponseWriter, r *http.Request, projectID string) {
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

	if !svc.authorizeProjectGCPServiceAccountList(w, r, projectID) {
		return
	}

	// This one route serves two callers with opposite needs. The assign picker
	// wants the project's accounts plus the hub-wide ones, because either can
	// be given to an agent. The project settings management view wants only the
	// project's, because listing hub-scoped accounts there offers the user rows
	// the view cannot edit. Neither is more correct, so the caller says which
	// it wants and the default stays project-only: every existing client keeps
	// its current response byte for byte.
	//
	// Unlike the top-level route there is no scope parameter to validate
	// against here -- the route is project-scoped by construction -- so the
	// flag is accepted unconditionally.
	includeHubScoped := r.URL.Query().Get("includeHubScoped") == "true"

	// The assign status is opt-in and gated like the status view.
	assignReq := parseAssignStatusRequest(r)
	if assignReq != nil && !svc.AuthorizeAssignStatus(w, r, projectID) {
		return
	}

	sas, err := st.ListGCPServiceAccounts(ctx, store.GCPServiceAccountFilter{
		Scope:            store.ScopeProject,
		ScopeID:          projectID,
		IncludeHubScoped: includeHubScoped,
	})
	if err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return
	}
	if sas == nil {
		sas = []store.GCPServiceAccount{}
	}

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
		scopeCap = authzSvc.ComputeScopeCapabilities(ctx, identity, "project", projectID, "gcp_service_account")
		svc.projectGCPServiceAccountCapabilities(ctx, items, scopeCap, projectID)
	}

	// Include mint quota info when minting is configured
	var mintQuota *GCPMintQuotaInfo
	cfg := svc.d.Config()
	if svc.d.IAMAdmin() != nil && cfg.GCPProjectID != "" {
		managed := true
		// Deliberately not widened by includeHubScoped. This counts against
		// GCPMintCapPerProject, so it must stay a count of what this project
		// minted; hub-scoped accounts are not charged to any one project and
		// including them would shrink every project's remaining quota by the
		// hub-wide total.
		projectCount, _ := st.CountGCPServiceAccounts(ctx, store.GCPServiceAccountFilter{
			Scope:   store.ScopeProject,
			ScopeID: projectID,
			Managed: &managed,
		})
		globalCount, _ := st.CountGCPServiceAccounts(ctx, store.GCPServiceAccountFilter{
			Managed: &managed,
		})
		mintQuota = &GCPMintQuotaInfo{
			ProjectMinted: projectCount,
			ProjectCap:    cfg.GCPMintCapPerProject,
			GlobalMinted:  globalCount,
			GlobalCap:     cfg.GCPMintCapGlobal,
		}
	}

	saPtrs := make([]*store.GCPServiceAccount, len(sas))
	for i := range sas {
		saPtrs[i] = &sas[i]
	}

	// Brokers are read only when there is an account to describe.
	var profiles []KubernetesProfileMappings
	if len(items) > 0 {
		profiles = svc.ProjectKubernetesProfileMappings(ctx, projectID)
	}
	svc.annotateGCPSAMappings(items, profiles)
	svc.annotateGCPSAAssignStatus(ctx, items, projectID, assignReq)

	apierr.WriteJSON(w, http.StatusOK, ListGCPServiceAccountsResponse{
		Items:        items,
		Capabilities: scopeCap,
		MintQuota:    mintQuota,
		Warnings: svc.projectSAMappingWarningsFrom(projectID,
			func() ProjectSAMappingView { return ProjectSAMappingViewFrom(profiles) }, saPtrs...),
	})
}

func (svc *Service) getGCPServiceAccount(w http.ResponseWriter, r *http.Request, projectID, saID string) {
	if svc == nil || svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "GCP service unavailable", nil)
		return
	}
	if !svc.checkAgentReadScope(w, r) {
		return
	}

	if agent := svc.agentIdentityFromContext(r.Context()); agent != nil && agent.ProjectID() != projectID {
		apierr.NotFound(w, "GCP Service Account")
		return
	}

	st := svc.d.Store()
	if st == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "GCP service unavailable", nil)
		return
	}
	sa, err := st.GetGCPServiceAccount(r.Context(), saID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			apierr.NotFound(w, "GCP Service Account")
			return
		}
		apierr.WriteErrorFromErr(w, err, "")
		return
	}

	if !sa.ReachableFromProject(projectID) {
		apierr.NotFound(w, "GCP Service Account")
		return
	}

	// Agent callers require project:read and own-project scoping above.
	// Hub-scoped SAs additionally run authorizeGCPServiceAccount.
	if sa.Scope == store.ScopeHub {
		if !svc.authorizeGCPServiceAccount(w, r, sa, authzkernel.ActionRead) {
			return
		}
	}

	apierr.WriteJSON(w, http.StatusOK, sa)
}

func (svc *Service) deleteGCPServiceAccount(w http.ResponseWriter, r *http.Request, projectID, saID string) {
	if svc == nil || svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "GCP service unavailable", nil)
		return
	}
	st := svc.d.Store()
	if st == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "GCP service unavailable", nil)
		return
	}
	sa, err := st.GetGCPServiceAccount(r.Context(), saID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			apierr.NotFound(w, "GCP Service Account")
			return
		}
		apierr.WriteErrorFromErr(w, err, "")
		return
	}

	if !sa.ReachableFromProject(projectID) {
		apierr.NotFound(w, "GCP Service Account")
		return
	}

	if !svc.authorizeGCPServiceAccount(w, r, sa, authzkernel.ActionDelete) {
		return
	}

	// Impact report, the in-use refusal, ?force=true and the audit event
	// live in the body shared with the flat route (gcp_sa_remove.go).
	svc.RemoveGCPServiceAccount(w, r, sa)
}

func (svc *Service) verifyGCPServiceAccount(w http.ResponseWriter, r *http.Request, projectID, saID string) {
	if svc == nil || svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "GCP service unavailable", nil)
		return
	}
	st := svc.d.Store()
	if st == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "GCP service unavailable", nil)
		return
	}
	sa, err := st.GetGCPServiceAccount(r.Context(), saID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			apierr.NotFound(w, "GCP Service Account")
			return
		}
		apierr.WriteErrorFromErr(w, err, "")
		return
	}

	if !sa.ReachableFromProject(projectID) {
		apierr.NotFound(w, "GCP Service Account")
		return
	}

	if !svc.authorizeGCPServiceAccount(w, r, sa, authzkernel.ActionVerify) {
		return
	}

	svc.runGCPServiceAccountVerification(w, r, sa, projectID)
}

// runGCPServiceAccountVerification performs the impersonation check and
// persists its outcome. It assumes the caller has already located the account
// and authorized ActionVerify on it.
//
// Extracted so that the nested route and the flat by-id route share one body.
// The two differ only in how they find the account -- a project path versus a
// parentless one -- and everything after that point is the same operation. Two
// copies would drift, and the direction they would drift in is the bad one:
// this body writes verification state that the assign gate later trusts, so a
// copy that forgot to persist a FAILURE would leave an account reading as
// verified after a verification that did not pass.
//
// warnProjectID is the project whose Kubernetes broker profiles a successful
// response warns about (ProjectSAMappingWarnings), or "" on the parentless
// route, where a hub-scoped account is checked against every broker on the
// hub (HubSAMappingWarnings) and other scopes get no warning.
func (svc *Service) runGCPServiceAccountVerification(w http.ResponseWriter, r *http.Request, sa *store.GCPServiceAccount, warnProjectID string) {
	if svc == nil || svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "GCP service unavailable", nil)
		return
	}
	code, msg, refused, err := svc.GcpServiceAccountRefusal(r.Context(), sa)
	if err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return
	}
	if refused {
		apierr.WriteError(w, http.StatusBadRequest, code, msg, nil)
		return
	}

	// Fail-closed: if no token generator is configured, we cannot verify.
	tokenGen := svc.d.TokenGenerator()
	if tokenGen == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, "gcp_not_configured",
			"GCP token generation is not configured on this Hub", nil)
		return
	}

	// Attempt to verify impersonation via the GCP token generator, then
	// persist the outcome. A result that could not be stored is reported as
	// a server error rather than as the verification outcome: the stored row
	// is what later checks read, so it must match what the caller is told.
	verifyErr := tokenGen.VerifyImpersonation(r.Context(), sa.Email)
	if err := svc.applyGCPVerificationResult(r.Context(), sa, verifyErr); err != nil {
		svc.logGCPServiceAccountAudit(r.Context(), GCPSAAuditVerify, sa, false, gcpSAAuditOutcomePersistFailed, nil)
		writeGCPVerificationPersistError(w, sa.ID)
		return
	}

	if verifyErr != nil {
		svc.logGCPServiceAccountAudit(r.Context(), GCPSAAuditVerify, sa, false, GcpSAAuditOutcomeVerifyFailed, nil)
		details := map[string]interface{}{
			"hubServiceAccountEmail": tokenGen.ServiceAccountEmail(),
			"targetEmail":            sa.Email,
		}
		apierr.WriteError(w, http.StatusBadGateway, "gcp_verification_failed",
			"Failed to verify impersonation: "+verifyErr.Error(), details)
		return
	}

	svc.logGCPServiceAccountAudit(r.Context(), GCPSAAuditVerify, sa, true, GcpSAAuditOutcomeVerified, nil)

	apierr.WriteJSON(w, http.StatusOK, GcpServiceAccountWithWarnings{
		GCPServiceAccount: *sa,
		Warnings: svc.d.WithSAProjectAccessWarning(r.Context(),
			svc.verificationWarnings(r.Context(), warnProjectID, sa), sa),
	})
}

// applyGCPVerificationResult records the outcome of an impersonation check
// on sa and persists it. verifyErr is the error VerifyImpersonation returned
// (nil on success). Every verify and auto-verify path goes through here so
// the fields written for each outcome cannot drift apart between handlers.
//
// The returned error is only ever a persistence failure; callers must not
// report the verification outcome when it is non-nil, because the stored
// row -- which the assign, start and token-mint checks read -- would not
// match it.
func (svc *Service) applyGCPVerificationResult(ctx context.Context, sa *store.GCPServiceAccount, verifyErr error) error {
	if svc == nil || svc.d == nil {
		return ErrGCPServiceUnavailable
	}
	st := svc.d.Store()
	if st == nil {
		return ErrGCPServiceUnavailable
	}
	if verifyErr != nil {
		sa.Verified = false
		sa.VerificationStatus = store.GCPVerificationFailed
		sa.VerificationError = verifyErr.Error()
	} else {
		sa.Verified = true
		sa.VerifiedAt = time.Now()
		sa.VerificationStatus = store.GCPVerificationVerified
		sa.VerificationError = ""
	}
	if err := st.UpdateGCPServiceAccount(ctx, sa); err != nil {
		slog.Error("failed to persist GCP service account verification result",
			"sa_id", sa.ID, "status", sa.VerificationStatus, "error", err)
		return fmt.Errorf("persist verification result: %w", err)
	}
	return nil
}

// writeGCPVerificationPersistError answers a request whose verification
// result could not be stored. Always 500: a missing row or a conflict here
// is a server-side failure to record the outcome, not a client error.
//
// On the create paths the account row already exists at this point, so a
// retried create would conflict on the email. The message and details
// therefore point at re-verifying the existing account by ID.
func writeGCPVerificationPersistError(w http.ResponseWriter, saID string) {
	apierr.WriteError(w, http.StatusInternalServerError, apierr.ErrCodeInternalError,
		fmt.Sprintf("failed to record the verification result for service account %s; "+
			"re-run verification on the existing account (POST .../gcp-service-accounts/%s/verify)", saID, saID),
		map[string]interface{}{"serviceAccountId": saID})
}

// mintGCPServiceAccountRequest is the request body for POST .../gcp-service-accounts/mint.
type mintGCPServiceAccountRequest struct {
	AccountID      string `json:"account_id"`                  // Optional custom SA account ID (will be prefixed with scion-)
	DisplayName    string `json:"display_name"`                // Optional display name
	Description    string `json:"description"`                 // Optional description
	AllowSelfActAs *bool  `json:"allow_self_act_as,omitempty"` // nil = default true; grant SA serviceAccountUser on itself
}

// gcpSAAccountIDRegexp validates GCP SA account IDs: 6-30 chars, [a-z][a-z0-9-]*[a-z0-9].
var gcpSAAccountIDRegexp = regexp.MustCompile(`^[a-z][a-z0-9-]*[a-z0-9]$`)

// slugifyAccountID converts a string to a valid GCP SA account ID component.
func slugifyAccountID(s string) string {
	s = strings.ToLower(s)
	// Replace non-alphanumeric chars with hyphens
	var b strings.Builder
	for _, r := range s {
		if (r >= 'a' && r <= 'z') || (r >= '0' && r <= '9') {
			b.WriteRune(r)
		} else {
			b.WriteRune('-')
		}
	}
	// Collapse multiple hyphens
	result := b.String()
	for strings.Contains(result, "--") {
		result = strings.ReplaceAll(result, "--", "-")
	}
	// Trim leading/trailing hyphens
	result = strings.Trim(result, "-")
	return result
}

// ProjectIDFromServiceAccountEmail extracts the GCP project ID from a
// service account email of the form <name>@<project>.iam.gserviceaccount.com.
func ProjectIDFromServiceAccountEmail(email string) string {
	email = strings.TrimSpace(email)
	at := strings.IndexByte(email, '@')
	if at < 0 {
		return ""
	}
	domain := strings.ToLower(email[at+1:])
	suffix := ".iam.gserviceaccount.com"
	if !strings.HasSuffix(domain, suffix) {
		return ""
	}
	return domain[:len(domain)-len(suffix)]
}

// generateRandomAccountID generates a random SA account ID: scion-{8-hex-chars}.
func generateRandomAccountID() (string, error) {
	b := make([]byte, 4)
	if _, err := rand.Read(b); err != nil {
		return "", err
	}
	return "scion-" + hex.EncodeToString(b), nil
}

func (svc *Service) mintGCPServiceAccount(w http.ResponseWriter, r *http.Request, projectID string) {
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

	st := svc.d.Store()
	if st == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "GCP service unavailable", nil)
		return
	}

	// Verify project exists and authorize before reading the request body.
	project, err := st.GetProject(r.Context(), projectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			apierr.NotFound(w, "Project")
			return
		}
		apierr.WriteErrorFromErr(w, err, "")
		return
	}

	// Authorization: project owners and admins can mint GCP service accounts
	decision := svc.projectGCPServiceAccountManageDecision(r.Context(), user, project)
	if !decision.Allowed {
		apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden,
			"You don't have permission to manage GCP service accounts in this project", nil)
		return
	}

	var req mintGCPServiceAccountRequest
	if r.Body != nil {
		if err := apierr.ReadJSON(r, &req); err != nil {
			apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, "invalid request body: "+err.Error(), nil)
			return
		}
	}

	// Enforce per-project mint cap
	managed := true
	projectCount, err := st.CountGCPServiceAccounts(r.Context(), store.GCPServiceAccountFilter{
		Scope:   store.ScopeProject,
		ScopeID: projectID,
		Managed: &managed,
	})
	if err != nil {
		apierr.WriteErrorFromErr(w, err, "")
		return
	}
	if cfg.GCPMintCapPerProject > 0 && projectCount >= cfg.GCPMintCapPerProject {
		apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeConflict,
			fmt.Sprintf("per-project mint limit reached (%d/%d)", projectCount, cfg.GCPMintCapPerProject), nil)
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
		// Custom: prefix with scion-, slugify, validate
		slug := slugifyAccountID(req.AccountID)
		accountID = "scion-" + slug
	} else {
		// Auto-generate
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
		displayName = fmt.Sprintf("Scion agent (%s)", project.Slug)
	}
	description := req.Description
	if description == "" {
		description = fmt.Sprintf("Minted by Scion Hub for project %s (ID: %s) by user %s", project.Slug, projectID, user.ID())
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
		slog.Error("GCP SA mint: failed to create service account",
			"hub_gcp_project_id", hubGCPProjectID, "account_id", accountID, "error", err)
		apierr.WriteError(w, http.StatusBadGateway, apierr.ErrCodeRuntimeError,
			MintCreateErrorMessage(err, hubGCPProjectID), nil)
		return
	}

	// ================================================================
	// IAM mutations — all are REQUIRED. If any fails, the mint is a
	// failure: do NOT store Verified=true, best-effort delete the SA.
	// ================================================================

	// Helper to clean up on any required IAM mutation failure.
	cleanupAndFail := func(mutation string, mutErr error) {
		slog.Error("GCP SA mint: required IAM mutation failed",
			"mutation", mutation, "project_id", projectID,
			"sa_email", saEmail, "error", mutErr)
		if delErr := iamAdmin.DeleteServiceAccount(r.Context(), saEmail); delErr != nil {
			slog.Error("GCP SA mint: best-effort cleanup of orphaned SA failed",
				"sa_email", saEmail, "error", delErr)
		}
		apierr.WriteError(w, http.StatusBadGateway, apierr.ErrCodeRuntimeError,
			"service account was created but required IAM grants failed; the account is not usable. Contact your administrator.", nil)
	}

	// 1. Token generator must be configured.
	tokenGen := svc.d.TokenGenerator()
	if tokenGen == nil {
		slog.Error("GCP SA mint: token generator not configured, cannot grant tokenCreator",
			"project_id", projectID, "sa_email", saEmail)
		if delErr := iamAdmin.DeleteServiceAccount(r.Context(), saEmail); delErr != nil {
			slog.Error("GCP SA mint: best-effort cleanup failed after missing token generator",
				"sa_email", saEmail, "error", delErr)
		}
		apierr.WriteError(w, http.StatusBadGateway, apierr.ErrCodeRuntimeError,
			"service account was created but the Hub has no token generator configured; the account is not usable and has been removed", nil)
		return
	}

	hubEmail := tokenGen.ServiceAccountEmail()
	if hubEmail == "" {
		slog.Error("GCP SA mint: hub service account email is empty, cannot grant tokenCreator",
			"project_id", projectID, "sa_email", saEmail)
		if delErr := iamAdmin.DeleteServiceAccount(r.Context(), saEmail); delErr != nil {
			slog.Error("GCP SA mint: best-effort cleanup failed after empty hub email",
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

	// Optionally grant the minted SA serviceAccountUser on itself so it
	// can be used as a project-default SA where agents create sub-agents
	// running as the same identity.
	allowSelfActAs := req.AllowSelfActAs == nil || *req.AllowSelfActAs
	if allowSelfActAs {
		saMember := "serviceAccount:" + saEmail
		if err := gcpclient.RetryIAMGrant(r.Context(), func() error {
			return iamAdmin.SetIAMPolicy(r.Context(), saEmail, saMember, "roles/iam.serviceAccountUser")
		}); err != nil {
			cleanupAndFail("self serviceAccountUser grant on minted SA", err)
			return
		}
		slog.Info("GCP SA mint: self-actAs grant succeeded",
			"project_id", projectID, "sa_email", saEmail)
	}

	slog.Info("GCP SA mint: SA created and IAM grants succeeded",
		"project_id", projectID, "sa_email", saEmail, "hub_email", hubEmail,
		"self_act_as", allowSelfActAs)

	// Workload Identity bindings (hub.k8s_workload_identity_setup): best
	// effort, after the required grants. A failed grant never fails the
	// mint; it is reported in the response.
	wiBindings, warningView := svc.projectWorkloadIdentityBindings(r.Context(), projectID, saEmail)

	// Store the SA record — only reached when ALL required IAM mutations succeeded.
	sa := &store.GCPServiceAccount{
		ID:                 uuid.New().String(),
		Scope:              store.ScopeProject,
		ScopeID:            projectID,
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
		slog.Error("GCP SA mint: failed to store minted service account, attempting cleanup",
			"project_id", projectID, "sa_email", saEmail, "error", err)
		if delErr := iamAdmin.DeleteServiceAccount(r.Context(), saEmail); delErr != nil {
			slog.Error("GCP SA mint: best-effort cleanup of orphaned SA failed after store write error",
				"project_id", projectID, "sa_email", saEmail, "error", delErr)
		}
		if errors.Is(err, store.ErrAlreadyExists) {
			apierr.WriteError(w, http.StatusConflict, apierr.ErrCodeConflict,
				"a service account with this email already exists for this project", nil)
			return
		}
		apierr.WriteErrorFromErr(w, err, "")
		return
	}

	// Audit log the mint
	LogGCPTokenGeneration(r.Context(), svc.d.Audit(), GCPTokenEventMintSA,
		"", projectID, saEmail, sa.ID, true, "")
	svc.logGCPServiceAccountRegisterAudit(r.Context(), sa)
	svc.LogWorkloadIdentityBindingsAudit(r.Context(), projectID, sa, wiBindings)

	slog.Info("GCP SA minted",
		"project_id", projectID, "sa_id", sa.ID, "email", saEmail,
		"account_id", accountID, "project", projectID, "user", user.ID(),
		"self_act_as", allowSelfActAs)

	apierr.WriteJSON(w, http.StatusCreated, GcpServiceAccountWithWarnings{
		GCPServiceAccount:        *sa,
		Warnings:                 svc.projectSAMappingWarningsFrom(projectID, warningView, sa),
		WorkloadIdentityBindings: wiBindings,
	})
}

// GCPQuotaProjectInfo holds per-project mint quota info for the admin endpoint.
type GCPQuotaProjectInfo struct {
	ProjectID   string `json:"project_id"`
	ProjectName string `json:"project_name"`
	Minted      int    `json:"minted"`
}

// GCPQuotaResponse is the response for GET /api/v1/admin/gcp-quota.
type GCPQuotaResponse struct {
	MintingConfigured bool                  `json:"minting_configured"`
	GCPProjectID      string                `json:"gcp_project_id,omitempty"`
	GlobalMinted      int                   `json:"global_minted"`
	GlobalCap         int                   `json:"global_cap"`
	PerProjectCap     int                   `json:"per_project_cap"`
	Projects          []GCPQuotaProjectInfo `json:"projects,omitempty"`
}

// HandleAdminGCPQuota handles GET /api/v1/admin/gcp-quota.
func (svc *Service) HandleAdminGCPQuota(w http.ResponseWriter, r *http.Request) {
	// Route guard enforces hub.health.read permission.
	if svc == nil || svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "GCP service unavailable", nil)
		return
	}
	st := svc.d.Store()
	if st == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "GCP service unavailable", nil)
		return
	}
	if r.Method != http.MethodGet {
		apierr.MethodNotAllowed(w, http.MethodGet)
		return
	}

	cfg := svc.d.Config()
	resp := GCPQuotaResponse{
		MintingConfigured: svc.d.IAMAdmin() != nil && cfg.GCPProjectID != "",
		GCPProjectID:      cfg.GCPProjectID,
		GlobalCap:         cfg.GCPMintCapGlobal,
		PerProjectCap:     cfg.GCPMintCapPerProject,
	}

	if resp.MintingConfigured {
		managed := true
		globalCount, err := st.CountGCPServiceAccounts(r.Context(), store.GCPServiceAccountFilter{
			Managed: &managed,
		})
		if err != nil {
			apierr.WriteErrorFromErr(w, err, "")
			return
		}
		resp.GlobalMinted = globalCount

		// Get per-project breakdown
		allMinted, err := st.ListGCPServiceAccounts(r.Context(), store.GCPServiceAccountFilter{
			Managed: &managed,
		})
		if err != nil {
			apierr.WriteErrorFromErr(w, err, "")
			return
		}

		projectCounts := map[string]int{}
		for _, sa := range allMinted {
			projectCounts[sa.ScopeID]++
		}

		for projectID, count := range projectCounts {
			name := projectID
			if g, err := st.GetProject(r.Context(), projectID); err == nil {
				name = g.Name
			}
			resp.Projects = append(resp.Projects, GCPQuotaProjectInfo{
				ProjectID:   projectID,
				ProjectName: name,
				Minted:      count,
			})
		}
	}

	apierr.WriteJSON(w, http.StatusOK, resp)
}

// resolveAgentGCPAssignment rechecks the agent-side half of a token-mint
// request: the agent record is current (not soft-deleted) and its applied
// GCP identity is still in assign mode. It intentionally does not touch the
// service account row -- the caller runs the token-scope compare against the
// returned config before paying for that lookup, so that a denial from a
// mismatched scope never depends on, and so never reveals, the assigned
// account's current row state.
func (svc *Service) resolveAgentGCPAssignment(agentRecord *store.Agent) (*store.GCPIdentityConfig, bool) {
	if agentRecord == nil || !agentRecord.DeletedAt.IsZero() {
		return nil, false
	}
	if agentRecord.AppliedConfig == nil || agentRecord.AppliedConfig.GCPIdentity == nil ||
		agentRecord.AppliedConfig.GCPIdentity.MetadataMode != store.GCPMetadataModeAssign {
		return nil, false
	}
	return agentRecord.AppliedConfig.GCPIdentity, true
}

// Reasons checkGCPAssignmentAdmissible refuses an agent's GCP identity
// assignment. Each is phrased so it can be shown to the user as is.
var (
	ErrGCPSANotAvailable = errors.New("the assigned GCP service account is no longer available in this project")
	ErrGCPSANotVerified  = errors.New("the assigned GCP service account is not verified")
	errGCPSAEmailChanged = errors.New("the assigned GCP service account's email no longer matches the agent's assignment")
	ErrGCPSAHubModeOff   = errors.New("hub-scoped GCP service account assignment requires gcpIamCheckMode=enforce")
	// ErrGCPSABrokerMismatch: the account is a broker host service account
	// record that is not bound to the broker the agent runs on (bound to
	// another broker, or carrying no broker binding).
	ErrGCPSABrokerMismatch = errors.New("the assigned GCP service account is a broker host service account that is not bound to this agent's broker")
	// ErrGCPSAReserved: the assigned service account matches a reserved
	// platform identity (the Hub's own GCP service account or a Runtime
	// Broker's host service account).
	ErrGCPSAReserved = errors.New("the assigned GCP service account matches a reserved platform identity and cannot be used by agents")
)

// isGCPAssignmentInadmissible reports whether err is one of the refusal
// reasons above, as opposed to a store failure while checking.
func isGCPAssignmentInadmissible(err error) bool {
	return errors.Is(err, ErrGCPSANotAvailable) || errors.Is(err, ErrGCPSANotVerified) ||
		errors.Is(err, errGCPSAEmailChanged) || errors.Is(err, ErrGCPSAHubModeOff) ||
		errors.Is(err, ErrGCPSABrokerMismatch) || errors.Is(err, ErrGCPSAReserved)
}

// checkGCPAssignmentAdmissible is the admissibility rule for an agent's
// applied GCP identity assignment: the assigned service account still loads
// by ID, is still verified (gcpServiceAccountVerified) under the same email,
// is still reachable from the agent's project, and -- for a hub-scoped
// account -- saAssignCheckMode is still enforce.
//
// It returns nil when the assignment is admissible, one of the errGCPSA*
// reasons when it is not, and a wrapped store error when the check itself
// could not be completed. The token-mint gate (ResolveAgentGCPMintFacts)
// and the start/restart gate (GcpIdentityStartRefusal) both apply it, so an
// agent that would be refused a token is refused at start instead.
func (svc *Service) checkGCPAssignmentAdmissible(ctx context.Context, gcpID *store.GCPIdentityConfig, agentProjectID, agentBrokerID string) error {
	_, err := svc.AdmissibleGCPServiceAccount(ctx, gcpID, agentProjectID, agentBrokerID)
	return err
}

// AdmissibleGCPServiceAccount loads the service account an applied
// assignment names and applies the admissibility rule described on
// checkGCPAssignmentAdmissible. It returns the account on success, one of
// the errGCPSA* reasons when the assignment is not admissible, or a wrapped
// store error when the check could not be completed. Besides the token-mint
// and start gates, the gs:// link fetch (ResolveCurrentSA) uses it, so a
// link opens only through an account the agent could mint a token for.
//
// agentBrokerID is the RuntimeBrokerID of the agent's stored row. A broker
// host service account record is admissible only for an agent on the broker
// it is bound to (its ScopeID); a record with no binding is admissible for no
// agent.
func (svc *Service) AdmissibleGCPServiceAccount(ctx context.Context, gcpID *store.GCPIdentityConfig, agentProjectID, agentBrokerID string) (*store.GCPServiceAccount, error) {
	if svc == nil || svc.d == nil {
		return nil, ErrGCPServiceUnavailable
	}
	st := svc.d.Store()
	if st == nil {
		return nil, ErrGCPServiceUnavailable
	}
	if gcpID == nil {
		return nil, ErrGCPSANotAvailable
	}
	if svc.IsHubOwnServiceAccountEmail(gcpID.ServiceAccountEmail) {
		return nil, ErrGCPSAReserved
	}
	sa, err := st.GetGCPServiceAccount(ctx, gcpID.ServiceAccountID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil, ErrGCPSANotAvailable
		}
		return nil, fmt.Errorf("load assigned GCP service account: %w", err)
	}
	if sa == nil {
		return nil, ErrGCPSANotAvailable
	}
	if _, _, refused, err := svc.GcpServiceAccountRefusal(ctx, sa); err != nil {
		return nil, fmt.Errorf("check reserved GCP service account: %w", err)
	} else if refused {
		return nil, ErrGCPSAReserved
	}
	if !authz.GcpServiceAccountVerified(sa) {
		return nil, ErrGCPSANotVerified
	}
	if sa.Email != gcpID.ServiceAccountEmail {
		return nil, errGCPSAEmailChanged
	}
	if !sa.ReachableFromProject(agentProjectID) {
		return nil, ErrGCPSANotAvailable
	}
	if store.HostSATranslationRecordNotBoundTo(sa, agentBrokerID) {
		return nil, ErrGCPSABrokerMismatch
	}
	if sa.Scope == store.ScopeHub {
		if svc.d.SAAssignCheckMode() != authz.SAAssignCheckEnforce {
			return nil, ErrGCPSAHubModeOff
		}
	}
	return sa, nil
}

// ResolveAgentGCPMintFacts rechecks, for one token-mint request and after the
// token-scope compare has already passed, that the agent's assignment is
// still admissible (checkGCPAssignmentAdmissible). Every fresh mint is a new
// authorization event, so none of these facts is read once and trusted for
// the life of the token; each mint re-derives them from the store. Passing
// the start gate does not exempt an agent from this check.
//
// A false return covers every failure in the same path, including any store
// lookup error, so the caller renders the same "no GCP identity assigned" denial
// it uses when no GCP identity is assigned -- a refusal here discloses nothing
// beyond what that denial discloses.
func (svc *Service) ResolveAgentGCPMintFacts(ctx context.Context, gcpID *store.GCPIdentityConfig, agentProjectID, agentBrokerID string) bool {
	if gcpID == nil {
		return false
	}
	return svc.checkGCPAssignmentAdmissible(ctx, gcpID, agentProjectID, agentBrokerID) == nil
}

// GCPIdentityStartRefusalError is returned by
// CheckAgentGCPIdentityStartAdmissible when an agent's assigned GCP service
// account is not admissible for start, restart, resume, or reincarnate.
// Store failures while checking are returned as plain (non-refusal) errors.
type GCPIdentityStartRefusalError struct {
	HTTPStatus       int
	Code             string
	Message          string
	ServiceAccountID string
	Reason           error
}

func (e *GCPIdentityStartRefusalError) Error() string { return e.Message }
func (e *GCPIdentityStartRefusalError) Unwrap() error { return e.Reason }

// CheckAgentGCPIdentityStartAdmissible applies the token-mint admissibility
// rule to agent for a start, restart, resume, or reincarnate action without
// writing an HTTP response. Agents without an applied assign-mode GCP identity
// return nil.
//
// When the assigned service account is inadmissible, it returns
// *GCPIdentityStartRefusalError carrying the HTTP status, API error code,
// actionable message, service account ID, and underlying refusal sentinel.
// When the check itself cannot be completed (e.g. a store error), it returns
// that non-refusal error.
func (svc *Service) CheckAgentGCPIdentityStartAdmissible(ctx context.Context, agent *store.Agent, action string) error {
	gcpID, ok := svc.resolveAgentGCPAssignment(agent)
	if !ok {
		return nil
	}
	err := svc.checkGCPAssignmentAdmissible(ctx, gcpID, agent.ProjectID, agent.RuntimeBrokerID)
	if err == nil {
		return nil
	}
	if !isGCPAssignmentInadmissible(err) {
		return err
	}
	status, code, msg := GcpIdentityStartRefusalText(action, err)
	return &GCPIdentityStartRefusalError{
		HTTPStatus:       status,
		Code:             code,
		Message:          msg,
		ServiceAccountID: gcpID.ServiceAccountID,
		Reason:           err,
	}
}

// GcpIdentityStartRefusal applies the token-mint admissibility rule at
// start and restart, so an agent whose assigned GCP service account would be
// refused a token fails fast with an actionable message instead of starting
// and failing later inside the container. It runs on the lifecycle
// start/restart route, on each branch of handleExistingAgent that starts
// or resumes an existing agent (the create-endpoint path the CLI uses), and
// on reincarnate, including its dry-run and dry-run move variants.
// Agents without an applied assign-mode GCP identity are unaffected.
//
// It writes the response and returns true when the start must not proceed:
// 400 for an inadmissible assignment (403 for a hub-scoped account the check
// mode no longer allows), 500 when the check could not be made.
func (svc *Service) GcpIdentityStartRefusal(ctx context.Context, w http.ResponseWriter, agent *store.Agent, action string) bool {
	err := svc.CheckAgentGCPIdentityStartAdmissible(ctx, agent, action)
	if err == nil {
		return false
	}
	var refusal *GCPIdentityStartRefusalError
	if !errors.As(err, &refusal) {
		slog.Error("GCP identity admissibility check failed at agent start",
			"agent_id", agent.ID, "action", action, "error", err)
		apierr.InternalError(w)
		return true
	}
	slog.Info("agent start refused: GCP identity assignment is not admissible",
		"agent_id", agent.ID, "action", action, "sa_id", refusal.ServiceAccountID, "reason", refusal.Reason)
	apierr.WriteError(w, refusal.HTTPStatus, refusal.Code, refusal.Message, nil)
	return true
}

// GcpIdentityStartRefusalText is the status, code and message for an
// inadmissible assignment at start. A not-verified account and a hub-scoped
// account the check mode no longer allows get their identity codes and a
// remedy naming who acts. identity_assign_denied is a 403 on every path,
// here included. The other reasons keep 400 and the validation code: a
// vanished or unreachable account must read the same as before, and the
// changed-email case is fixed the same way.
func GcpIdentityStartRefusalText(action string, err error) (int, string, string) {
	switch {
	case errors.Is(err, ErrGCPSAReserved):
		return http.StatusBadRequest, ErrCodeIdentityReserved, fmt.Sprintf(
			"Cannot %s agent: %s. Assign the agent a dedicated GCP service account, then retry.",
			action, err.Error())
	case errors.Is(err, ErrGCPSANotVerified):
		return http.StatusBadRequest, ErrCodeIdentityNotVerified, fmt.Sprintf(
			"Cannot %s agent: %s: the hub cannot obtain tokens for it. %s "+
				"Or assign the agent a different GCP identity, then retry.",
			action, err.Error(), IdentityVerifyRemedy(""))
	case errors.Is(err, ErrGCPSABrokerMismatch):
		return http.StatusBadRequest, apierr.ErrCodeValidationError, fmt.Sprintf(
			"Cannot %s agent: %s. Recreate the agent with GCP identity passthrough on its broker, "+
				"or assign it a different GCP identity, then retry.", action, err.Error())
	case errors.Is(err, ErrGCPSAHubModeOff):
		return http.StatusForbidden, ErrCodeIdentityAssignDenied, fmt.Sprintf(
			"Cannot %s agent: %s. %s Or assign the agent a project-scoped GCP identity, then retry.",
			action, err.Error(), gcpclient.SAAssignHubModeRemedy)
	default:
		return http.StatusBadRequest, apierr.ErrCodeValidationError, fmt.Sprintf(
			"Cannot %s agent: %s. Verify the service account, or assign the agent a different GCP identity, then retry.",
			action, err.Error())
	}
}

// HandleAgentGCPToken handles POST /api/v1/agent/gcp-token.
// Called by the metadata sidecar to obtain a GCP access token for the agent's assigned SA.
func (svc *Service) HandleAgentGCPToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		apierr.MethodNotAllowed(w, http.MethodPost)
		return
	}
	if svc == nil || svc.d == nil {
		slog.WarnContext(r.Context(), "GCP access token request refused",
			"reason", "service_unavailable",
			"status", http.StatusServiceUnavailable)
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "GCP service unavailable", nil)
		return
	}

	start := time.Now()

	agent, ok := svc.d.AgentClaims(r.Context())
	if !ok {
		slog.WarnContext(r.Context(), "GCP access token request refused",
			"reason", "agent_auth_required",
			"status", http.StatusForbidden)
		apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden, "agent authentication required", nil)
		return
	}
	logging.SetRequestAgentID(r.Context(), agent.Subject)

	// Rate limit check
	if rl := svc.d.TokenRateLimiter(); rl != nil {
		if allowed, retryAfter := rl.AllowWithRetryAfter(agent.Subject); !allowed {
			if metrics := svc.d.TokenMetrics(); metrics != nil {
				metrics.RecordRateLimitRejection()
			}
			retryAfterSecs := max(1, int(math.Ceil(retryAfter.Seconds())))
			w.Header().Set("Retry-After", strconv.Itoa(retryAfterSecs))
			slog.WarnContext(r.Context(), "GCP access token request rate limited",
				"agent_id", agent.Subject,
				"retry_after_seconds", retryAfterSecs)
			apierr.WriteError(w, http.StatusTooManyRequests, apierr.ErrCodeRateLimited, "rate limit exceeded for GCP token requests", nil)
			return
		}
	}

	st := svc.d.Store()
	if st == nil {
		slog.WarnContext(r.Context(), "GCP access token request refused",
			"agent_id", agent.Subject,
			"reason", "store_unavailable",
			"status", http.StatusServiceUnavailable)
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "GCP service unavailable", nil)
		return
	}

	// Look up agent's GCP identity assignment
	agentRecord, err := st.GetAgent(r.Context(), agent.Subject)
	if err != nil {
		slog.WarnContext(r.Context(), "GCP access token request refused",
			"agent_id", agent.Subject,
			"reason", "agent_not_found",
			"status", http.StatusForbidden)
		apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden, "agent not found", nil)
		return
	}
	// No external token for an agent that is not in good standing
	// (ptone/scion#3433); a lookup fault refuses.
	if svc.d.AgentStandingForbidden(r.Context(), w, agentRecord.ID) {
		slog.WarnContext(r.Context(), "GCP access token request refused",
			"agent_id", agentRecord.ID,
			"project_id", agentRecord.ProjectID,
			"reason", "agent_standing_forbidden",
			"status", http.StatusForbidden)
		return
	}
	// A natively assigned Cloud Run agent is refused from its stored
	// record, whatever scopes its token carries.
	if svc.d.RefuseCloudRunNativeMint(r.Context(), w, agentRecord) {
		slog.WarnContext(r.Context(), "GCP access token request refused",
			"agent_id", agentRecord.ID,
			"project_id", agentRecord.ProjectID,
			"reason", "cloud_run_native_mint",
			"status", http.StatusForbidden)
		return
	}

	// Recheck the agent record and assignment mode from the store, then the
	// JWT scope, before paying for the service-account row lookup below -- a
	// wrong-scope denial must never depend on, and so never reveal, that
	// row's current state.
	gcpID, ok := svc.resolveAgentGCPAssignment(agentRecord)
	if !ok {
		slog.WarnContext(r.Context(), "GCP access token request refused",
			"agent_id", agentRecord.ID,
			"project_id", agentRecord.ProjectID,
			"reason", "no_gcp_identity_assigned",
			"status", http.StatusForbidden)
		apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden, "no GCP identity assigned", nil)
		return
	}

	// Verify the agent's JWT has the correct scope
	requiredScope := principal.GCPTokenScopeForSA(gcpID.ServiceAccountID)
	if !agent.HasScope(requiredScope) {
		slog.WarnContext(r.Context(), "GCP access token request refused",
			"agent_id", agentRecord.ID,
			"project_id", agentRecord.ProjectID,
			"sa_id", gcpID.ServiceAccountID,
			"reason", "missing_required_scope",
			"status", http.StatusForbidden)
		apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden, "missing required GCP token scope", nil)
		return
	}

	// Recheck the service account row's verification, reachability and mode
	// facts from the store on every mint request.
	if !svc.ResolveAgentGCPMintFacts(r.Context(), gcpID, agentRecord.ProjectID, agentRecord.RuntimeBrokerID) {
		slog.WarnContext(r.Context(), "GCP access token request refused",
			"agent_id", agentRecord.ID,
			"project_id", agentRecord.ProjectID,
			"sa_id", gcpID.ServiceAccountID,
			"reason", "mint_facts_inadmissible",
			"status", http.StatusForbidden)
		apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden, "no GCP identity assigned", nil)
		return
	}

	// The use decision with the account's parent ceiling, then actAs on
	// the recorded source in enforce mode (AuthorizeAgentGCPMint).
	if !svc.AuthorizeAgentGCPMint(r.Context(), agentRecord, gcpID) {
		slog.WarnContext(r.Context(), "GCP access token request refused",
			"agent_id", agentRecord.ID,
			"project_id", agentRecord.ProjectID,
			"sa_id", gcpID.ServiceAccountID,
			"reason", "mint_not_authorized",
			"status", http.StatusForbidden)
		apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden, MsgGCPMintNotAuthorized, nil)
		return
	}

	// Parse requested scopes (or default)
	var req gcpTokenRequest
	if r.Body != nil {
		r.Body = http.MaxBytesReader(w, r.Body, apierr.DefaultMaxJSONBodyBytes)
		if err := json.NewDecoder(r.Body).Decode(&req); err != nil && apierr.IsMaxBytesError(err) {
			apierr.WriteError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds maximum size", nil)
			return
		}
	}
	scopes := req.Scopes
	if len(scopes) == 0 {
		scopes = []string{"https://www.googleapis.com/auth/cloud-platform"}
	}

	tokenGen := svc.d.TokenGenerator()
	if tokenGen == nil {
		slog.WarnContext(r.Context(), "GCP access token request refused",
			"agent_id", agentRecord.ID,
			"project_id", agentRecord.ProjectID,
			"sa_id", gcpID.ServiceAccountID,
			"reason", "token_generator_unconfigured",
			"status", http.StatusServiceUnavailable)
		apierr.WriteError(w, http.StatusServiceUnavailable, "gcp_not_configured",
			"GCP token generation is not configured on this Hub", nil)
		return
	}

	token, err := tokenGen.GenerateAccessToken(r.Context(), gcpID.ServiceAccountEmail, scopes)
	if err != nil {
		if metrics := svc.d.TokenMetrics(); metrics != nil {
			metrics.RecordAccessTokenRequest(false, time.Since(start))
		}
		LogGCPTokenGeneration(r.Context(), svc.d.Audit(), GCPTokenEventAccessToken,
			agent.Subject, agentRecord.ProjectID, gcpID.ServiceAccountEmail, gcpID.ServiceAccountID, false, err.Error())
		apierr.WriteError(w, http.StatusBadGateway, "gcp_token_failed",
			"token generation failed: "+err.Error(), nil)
		return
	}

	if metrics := svc.d.TokenMetrics(); metrics != nil {
		metrics.RecordAccessTokenRequest(true, time.Since(start))
	}
	LogGCPTokenGeneration(r.Context(), svc.d.Audit(), GCPTokenEventAccessToken,
		agent.Subject, agentRecord.ProjectID, gcpID.ServiceAccountEmail, gcpID.ServiceAccountID, true, "")
	apierr.WriteJSON(w, http.StatusOK, token)
}

// HandleAgentGCPIdentityToken handles POST /api/v1/agent/gcp-identity-token.
// Called by the metadata sidecar to obtain a GCP OIDC identity token.
func (svc *Service) HandleAgentGCPIdentityToken(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		apierr.MethodNotAllowed(w, http.MethodPost)
		return
	}
	if svc == nil || svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "GCP service unavailable", nil)
		return
	}

	start := time.Now()

	agent, ok := svc.d.AgentClaims(r.Context())
	if !ok {
		apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden, "agent authentication required", nil)
		return
	}
	logging.SetRequestAgentID(r.Context(), agent.Subject)

	// Rate limit check
	if rl := svc.d.TokenRateLimiter(); rl != nil {
		if allowed, retryAfter := rl.AllowWithRetryAfter(agent.Subject); !allowed {
			if metrics := svc.d.TokenMetrics(); metrics != nil {
				metrics.RecordRateLimitRejection()
			}
			retryAfterSecs := max(1, int(math.Ceil(retryAfter.Seconds())))
			w.Header().Set("Retry-After", strconv.Itoa(retryAfterSecs))
			audience := extractRateLimitedAudience(r)
			slog.WarnContext(r.Context(), "GCP identity token request rate limited",
				"agent_id", agent.Subject,
				"audience", audience,
				"retry_after_seconds", retryAfterSecs)
			apierr.WriteError(w, http.StatusTooManyRequests, apierr.ErrCodeRateLimited, "rate limit exceeded for GCP token requests", nil)
			return
		}
	}

	st := svc.d.Store()
	if st == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "GCP service unavailable", nil)
		return
	}

	agentRecord, err := st.GetAgent(r.Context(), agent.Subject)
	if err != nil {
		apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden, "agent not found", nil)
		return
	}
	// No external token for an agent that is not in good standing
	// (ptone/scion#3433); a lookup fault refuses.
	if svc.d.AgentStandingForbidden(r.Context(), w, agentRecord.ID) {
		return
	}
	// A natively assigned Cloud Run agent is refused from its stored
	// record, whatever scopes its token carries.
	if svc.d.RefuseCloudRunNativeMint(r.Context(), w, agentRecord) {
		return
	}

	// Recheck the agent record and assignment mode from the store, then the
	// JWT scope, before paying for the service-account row lookup below -- a
	// wrong-scope denial must never depend on, and so never reveal, that
	// row's current state.
	gcpID, ok := svc.resolveAgentGCPAssignment(agentRecord)
	if !ok {
		apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden, "no GCP identity assigned", nil)
		return
	}
	requiredScope := principal.GCPTokenScopeForSA(gcpID.ServiceAccountID)
	if !agent.HasScope(requiredScope) {
		apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden, "missing required GCP token scope", nil)
		return
	}

	// Recheck the service account row's verification, reachability and mode
	// facts from the store on every mint request.
	if !svc.ResolveAgentGCPMintFacts(r.Context(), gcpID, agentRecord.ProjectID, agentRecord.RuntimeBrokerID) {
		apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden, "no GCP identity assigned", nil)
		return
	}

	// The use decision with the account's parent ceiling, then actAs on
	// the recorded source in enforce mode (AuthorizeAgentGCPMint).
	if !svc.AuthorizeAgentGCPMint(r.Context(), agentRecord, gcpID) {
		apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden, MsgGCPMintNotAuthorized, nil)
		return
	}

	var req gcpIdentityTokenRequest
	if err := apierr.ReadJSON(r, &req); err != nil {
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, "invalid request body: "+err.Error(), nil)
		return
	}
	if req.Audience == "" {
		apierr.WriteError(w, http.StatusBadRequest, apierr.ErrCodeInvalidRequest, "audience is required", nil)
		return
	}

	tokenGen := svc.d.TokenGenerator()
	if tokenGen == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, "gcp_not_configured",
			"GCP token generation is not configured on this Hub", nil)
		return
	}

	token, err := tokenGen.GenerateIDToken(r.Context(), gcpID.ServiceAccountEmail, req.Audience)
	if err != nil {
		if metrics := svc.d.TokenMetrics(); metrics != nil {
			metrics.RecordIDTokenRequest(false, time.Since(start))
		}
		LogGCPIdentityTokenGeneration(r.Context(), svc.d.Audit(),
			agent.Subject, agentRecord.ProjectID, gcpID.ServiceAccountEmail, gcpID.ServiceAccountID, truncateLoggedAudience(req.Audience), false, err.Error())
		apierr.WriteError(w, http.StatusBadGateway, "gcp_token_failed",
			"identity token generation failed: "+err.Error(), nil)
		return
	}

	if metrics := svc.d.TokenMetrics(); metrics != nil {
		metrics.RecordIDTokenRequest(true, time.Since(start))
	}
	LogGCPIdentityTokenGeneration(r.Context(), svc.d.Audit(),
		agent.Subject, agentRecord.ProjectID, gcpID.ServiceAccountEmail, gcpID.ServiceAccountID, truncateLoggedAudience(req.Audience), true, "")
	apierr.WriteJSON(w, http.StatusOK, token)
}

type gcpTokenRequest struct {
	Scopes []string `json:"scopes,omitempty"`
}

type gcpIdentityTokenRequest struct {
	Audience string `json:"audience"`
}

const (
	// maxRateLimitedBodyRead bounds how much of a rate-limited request body we
	// inspect for attribution logging so rejected callers cannot force unbounded
	// reads or JSON decoding.
	maxRateLimitedBodyRead = 4096
	MaxLoggedAudienceLen   = 512
)

// truncateLoggedAudience bounds an audience string to at most
// MaxLoggedAudienceLen bytes on a UTF-8 rune boundary before writing it to
// warning or audit logs so oversized caller-supplied audiences cannot bloat
// log records or produce invalid UTF-8. The full audience is still passed to
// GCP.
func truncateLoggedAudience(audience string) string {
	if len(audience) <= MaxLoggedAudienceLen {
		return audience
	}
	cut := MaxLoggedAudienceLen
	for cut > 0 && !utf8.RuneStart(audience[cut]) {
		cut--
	}
	return audience[:cut]
}

// extractRateLimitedAudience performs a strictly bounded best-effort read of
// the audience field from a rate-limited /gcp-identity-token request body so
// the 429 warning log can attribute the target audience.
func extractRateLimitedAudience(r *http.Request) string {
	if r == nil || r.Body == nil {
		return ""
	}
	data, err := io.ReadAll(io.LimitReader(r.Body, maxRateLimitedBodyRead))
	if err != nil || len(data) == 0 {
		return ""
	}
	var req gcpIdentityTokenRequest
	if err := json.Unmarshal(data, &req); err != nil {
		return ""
	}
	return truncateLoggedAudience(req.Audience)
}

// MintCreateErrorMessage renders the error body for a failed
// CreateServiceAccount call during minting. When GCP refused the call for
// lack of IAM permission, it adds which identity needs which role: the hub
// creates the account with its own credentials, not the signed-in user's,
// so the usual fix is a grant to the hub's service account. A 403 for a
// disabled API or insufficient access scopes gets no hint, because the role
// would not fix it.
func MintCreateErrorMessage(err error, hubGCPProjectID string) string {
	msg := "failed to create GCP service account: " + err.Error()
	var gerr *googleapi.Error
	if !errors.As(err, &gerr) || gerr.Code != http.StatusForbidden {
		return msg
	}
	text := err.Error() + " " + gerr.Body
	for _, reason := range []string{"SERVICE_DISABLED", "ACCESS_TOKEN_SCOPE_INSUFFICIENT"} {
		if strings.Contains(text, reason) {
			return msg
		}
	}
	return msg + fmt.Sprintf(". To mint service accounts, the hub's own GCP service account "+
		"(the identity the hub runs as, not the signed-in user) needs roles/iam.serviceAccountAdmin "+
		"on project %s", hubGCPProjectID)
}
