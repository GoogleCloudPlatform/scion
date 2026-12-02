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

package hub

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Project visitor grants by email (ptone/scion#4603).
//
//	GET    /api/v1/projects/{id}/visitors              list the project's visitors
//	POST   /api/v1/projects/{id}/visitors              grant visitor access by (issuer, email)
//	PATCH  /api/v1/projects/{id}/visitors/{visitorId}  replace a grant's window
//	DELETE /api/v1/projects/{id}/visitors/{visitorId}  revoke a grant
//
// The visitor rule routes (by email domain) live under /visitors/rules
// (handlers_project_visitor_rules.go).
//
// {visitorId} is the federated account ID. Every route answers 404 while
// the federation.project_visitors experiment is off, needs an interactive
// session (or dev) credential, and needs project.manage_visitors on the
// project. A grant is a project-visitor role binding; revoking it deletes
// the binding, and authorization reads bindings on every request, so the
// next request of the visitor is refused.

// Mutation audit types of the visitor grant routes and of first contact.
const (
	mutationTypeProjectVisitorGrant  = "project_visitor_grant"
	mutationTypeProjectVisitorRevoke = "project_visitor_revoke"
	mutationTypeProjectVisitorUpdate = "project_visitor_update"
	mutationTypeVisitorLinked        = "visitor_linked"
)

// Refusal messages of a grant whose issuer or email the hub does not
// accept for visitors.
const (
	visitorIssuerNotAcceptedMessage = "This hub does not accept visitors from that issuer"
	visitorEmailNotAcceptedMessage  = "This hub does not accept that email for visitors from that issuer"
)

// visitorGrantNonAmplificationMessage is the 403 message of a grant or
// window extension by an actor who does not hold every project-visitor
// permission on the project.
const visitorGrantNonAmplificationMessage = "You can grant visitor access only when you hold every permission it gives on this project"

// maxVisitorRequestBytes caps a visitor grant request body.
const maxVisitorRequestBytes = 16 * 1024

// ProjectVisitor is one visitor grant of a project, as the visitor routes
// return it.
type ProjectVisitor struct {
	// ID is the federated account ID; the item routes address it.
	ID        string `json:"id"`
	BindingID string `json:"bindingId"`
	// Principal distinguishes a person visitor ("person") from a registered
	// federated workload ("workload").
	Principal string `json:"principal"`
	// Email is the visitor's email as the issuer asserts it (lower case),
	// never the account's synthetic address and always empty for workloads.
	Email string `json:"email,omitempty"`
	// Subject is the issuer subject for a workload visitor; empty for persons.
	Subject string `json:"subject,omitempty"`
	// WorkloadClass is the workload class ("service" or "agent") derived from
	// the workload's trusted issuer when currently accepted; empty for persons
	// or when the issuer is no longer configured.
	WorkloadClass string `json:"workloadClass,omitempty"`
	// DisplayName is the account's display name.
	DisplayName string `json:"displayName,omitempty"`
	Issuer      string `json:"issuer"`
	// Status is the account's status: pending until the visitor's first
	// request links the account, then active, or suspended.
	Status string `json:"status"`
	// IssuerAccepted reports whether the hub accepts visitors (or workloads,
	// for a workload row) from Issuer now. While it is false the grant is kept
	// but the visitor's requests are refused.
	IssuerAccepted bool       `json:"issuerAccepted"`
	GrantedBy      string     `json:"grantedBy,omitempty"`
	NotBefore      *time.Time `json:"notBefore,omitempty"`
	ExpiresAt      *time.Time `json:"expiresAt,omitempty"`
	CreatedAt      time.Time  `json:"createdAt"`
	// Source is how the visitor holds the grant: "email" for a grant by
	// email, "subject" for a workload grant by subject, or "rule" for a
	// binding a visitor rule created, whose ID is SourceRuleID.
	Source       string `json:"source"`
	SourceRuleID string `json:"sourceRuleId,omitempty"`
}

// Values of ProjectVisitor.Source.
const (
	projectVisitorSourceEmail   = "email"
	projectVisitorSourceSubject = "subject"
	projectVisitorSourceRule    = "rule"
)

// Values of ProjectVisitor.Principal.
const (
	projectVisitorPrincipalPerson   = "person"
	projectVisitorPrincipalWorkload = "workload"
)

// ListProjectVisitorsResponse is the GET /visitors response.
type ListProjectVisitorsResponse struct {
	Visitors []ProjectVisitor `json:"visitors"`
}

// AddProjectVisitorRequest is the POST /visitors request.
// Exactly one of Email (person visitor) or Subject (registered workload) must
// be provided.
type AddProjectVisitorRequest struct {
	Issuer    string     `json:"issuer"`
	Email     string     `json:"email,omitempty"`
	Subject   string     `json:"subject,omitempty"`
	NotBefore *time.Time `json:"notBefore,omitempty"`
	ExpiresAt *time.Time `json:"expiresAt,omitempty"`
}

// UpdateProjectVisitorRequest is the PATCH /visitors/{visitorId} request.
// It replaces the whole window: an omitted or null bound is cleared.
type UpdateProjectVisitorRequest struct {
	NotBefore *time.Time `json:"notBefore"`
	ExpiresAt *time.Time `json:"expiresAt"`
}

// Grant outcomes the handlers answer with 409.
var (
	errVisitorAlreadyGranted   = errors.New("the account is already a visitor of this project")
	errVisitorAccountSuspended = errors.New("the account is suspended")
	// errVisitorAccountRace marks a concurrent create of the same
	// federated account; the grant transaction is retried once.
	errVisitorAccountRace = errors.New("federated account created concurrently")
	// errWorkloadNotRegistered marks a subject-form visitor grant whose
	// (issuer, subject) does not name an active registered workload account.
	errWorkloadNotRegistered = errors.New("no registered workload for that issuer and subject")
	// errVisitorEmailIsWorkload is the W2 defense-in-depth guard: an email-form
	// grant never binds a workload account.
	errVisitorEmailIsWorkload = errors.New("workload accounts cannot be granted by email")
)

// errVisitorGrantedByRule marks a grant by email to an account that is
// already a visitor of the project through a visitor rule; the add
// handler answers it with 409 and visitorGrantedByRuleMessage.
var errVisitorGrantedByRule = errors.New("the account is already a visitor of this project through a visitor rule")

// visitorGrantedByRuleMessage is the 409 message of a grant by email to a
// person who is already a visitor of the project through a visitor rule.
const visitorGrantedByRuleMessage = "That email already has access to this project through a visitor rule; to keep access independently of the rule, remove the visitor, then grant the email again"

// errVisitorRuleBindingWindow marks a window change of a binding a visitor
// rule created: its window follows the rule's, so the update handler
// answers it with 409.
var errVisitorRuleBindingWindow = errors.New("the visitor's window follows its visitor rule")

// errVisitorWindowNotAmplifiable marks a window change that extends a grant
// by an actor who does not hold every project-visitor permission; the
// update handler answers it with 403.
var errVisitorWindowNotAmplifiable = errors.New("window extension needs the project-visitor permissions")

// handleProjectVisitors serves /api/v1/projects/{id}/visitors[/{visitorId}].
// rest is the path after "visitors".
func (s *Server) handleProjectVisitors(w http.ResponseWriter, r *http.Request, projectID, rest string) {
	if !s.experimentEnabled(experiments.FederationProjectVisitors) {
		NotFound(w, "route")
		return
	}
	visitorID := strings.TrimPrefix(rest, "/")
	if ruleRest, ok := strings.CutPrefix(visitorID, projectVisitorRulesSegment); ok && (ruleRest == "" || strings.HasPrefix(ruleRest, "/")) {
		s.handleProjectVisitorRules(w, r, projectID, strings.TrimPrefix(ruleRest, "/"))
		return
	}
	if strings.Contains(visitorID, "/") {
		NotFound(w, "Project visitor")
		return
	}
	if visitorID == "" {
		switch r.Method {
		case http.MethodGet, http.MethodPost:
		default:
			MethodNotAllowed(w, http.MethodGet, http.MethodPost)
			return
		}
	} else {
		switch r.Method {
		case http.MethodPatch, http.MethodDelete:
		default:
			MethodNotAllowed(w, http.MethodPatch, http.MethodDelete)
			return
		}
	}

	project, actor, ok := s.authorizeProjectVisitorManagement(w, r, projectID)
	if !ok {
		return
	}
	switch {
	case visitorID == "" && r.Method == http.MethodGet:
		s.handleListProjectVisitors(w, r, project)
	case visitorID == "":
		s.handleAddProjectVisitor(w, r, project, actor)
	case r.Method == http.MethodPatch:
		s.handleUpdateProjectVisitor(w, r, project, actor, visitorID)
	default:
		s.handleRemoveProjectVisitor(w, r, project, actor, visitorID)
	}
}

// authorizeProjectVisitorManagement is the common admission of every
// visitor route: an interactive session or dev credential of a user (the
// rule membership changes follow), an existing project, and
// project.manage_visitors on it (project owners and admins, and any
// principal whose system-scope roles carry it, such as the super-admin).
// It writes the refusal and returns false when the request is refused.
func (s *Server) authorizeProjectVisitorManagement(w http.ResponseWriter, r *http.Request, projectID string) (*store.Project, UserIdentity, bool) {
	ctx := r.Context()
	actor, ok := s.requireSessionCredentialFor(w, ctx, authzop.ReasonGovernancePending)
	if !ok {
		return nil, nil, false
	}
	project, err := s.store.GetProject(ctx, projectID)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return nil, nil, false
	}
	if !s.authorize(w, r, projectResource(project), ActionManageVisitors) {
		return nil, nil, false
	}
	return project, actor, true
}

// handleListProjectVisitors answers GET /visitors.
func (s *Server) handleListProjectVisitors(w http.ResponseWriter, r *http.Request, project *store.Project) {
	ctx := r.Context()
	bindings, err := s.store.ListVisitorRoleBindings(ctx, project.ID)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	ids := make([]string, 0, len(bindings))
	for _, b := range bindings {
		ids = append(ids, b.PrincipalID)
	}
	users, err := s.store.GetUsersByIDs(ctx, ids)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	var workloadIDs []string
	for _, b := range bindings {
		if u, ok := users[b.PrincipalID]; ok && u.IsFederatedWorkload() {
			workloadIDs = append(workloadIDs, u.ID)
		}
	}
	var workloadSubjects map[string]string
	if len(workloadIDs) > 0 {
		workloadSubjects, err = s.store.GetFederationSubjectsByUserIDs(ctx, workloadIDs)
		if err != nil {
			writeErrorFromErr(w, err, "")
			return
		}
	}
	resp := ListProjectVisitorsResponse{Visitors: make([]ProjectVisitor, 0, len(bindings))}
	for _, b := range bindings {
		u, ok := users[b.PrincipalID]
		if !ok || !u.IsFederated() {
			continue
		}
		var subject string
		if u.IsFederatedWorkload() {
			subject = workloadSubjects[u.ID]
		}
		resp.Visitors = append(resp.Visitors, s.projectVisitorResponse(u, b, subject))
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleAddProjectVisitor answers POST /visitors.
func (s *Server) handleAddProjectVisitor(w http.ResponseWriter, r *http.Request, project *store.Project, actor UserIdentity) {
	ctx := r.Context()
	r.Body = http.MaxBytesReader(w, r.Body, maxVisitorRequestBytes)
	var req AddProjectVisitorRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		ValidationError(w, "invalid request body", nil)
		return
	}
	issuer := store.NormalizeFederatedIssuer(req.Issuer)
	email := store.NormalizeFederatedEmail(req.Email)
	subject := strings.TrimSpace(req.Subject)
	if issuer == "" {
		ValidationError(w, "issuer is required", map[string]interface{}{"field": "issuer"})
		return
	}
	if email != "" && subject != "" {
		ValidationError(w, "provide either email or subject, not both", map[string]interface{}{"field": "subject"})
		return
	}
	if subject != "" {
		s.handleAddProjectWorkloadVisitor(w, r, project, actor, issuer, subject, req.NotBefore, req.ExpiresAt)
		return
	}
	if _, ok := domainOf(email); !ok || store.IsFederatedSyntheticEmail(email) {
		ValidationError(w, "a valid email is required", map[string]interface{}{"field": "email"})
		return
	}
	if msg := validateVisitorWindow(req.NotBefore, req.ExpiresAt, time.Now()); msg != "" {
		ValidationError(w, msg, map[string]interface{}{"field": "expiresAt"})
		return
	}
	if field, msg := s.visitorGrantRefusal(issuer, email); msg != "" {
		ValidationError(w, msg, map[string]interface{}{"field": field})
		return
	}
	if !s.visitorGrantNonAmplification(w, ctx, actor, project.ID) {
		return
	}
	// A transport identity (the platform service account or a proxy driver
	// principal, ptone/scion#4240 WS2) never becomes a hub account, so it
	// gets no pending visitor account either. Same answer as allow-list add
	// and invite: the message does not name drivers.
	if s.isTransportIdentity(email) {
		logProxyDriverCreateRefusal("project visitor grant", actor.ID(), email)
		ValidationError(w, proxyDriverPrincipalUserMessage, map[string]interface{}{"field": "email"})
		return
	}

	var (
		visitor ProjectVisitor
		err     error
	)
	for attempt := 0; attempt < 2; attempt++ {
		visitor, err = s.grantProjectVisitor(ctx, project.ID, actor.ID(), issuer, email, req.NotBefore, req.ExpiresAt)
		if !errors.Is(err, errVisitorAccountRace) {
			break
		}
	}
	switch {
	case err == nil:
		writeJSON(w, http.StatusCreated, visitor)
	case errors.Is(err, errVisitorEmailIsWorkload):
		ValidationError(w, "a valid email is required", map[string]interface{}{"field": "email"})
	case errors.Is(err, errVisitorAlreadyGranted):
		Conflict(w, "That email is already a visitor of this project for that issuer; change the grant's window instead")
	case errors.Is(err, errVisitorGrantedByRule):
		Conflict(w, visitorGrantedByRuleMessage)
	case errors.Is(err, errVisitorAccountSuspended):
		Conflict(w, "That visitor account is suspended")
	case errors.Is(err, errVisitorAccountRace):
		Conflict(w, "The visitor account was changed concurrently; try again")
	default:
		slog.Error("project visitor grant failed", "project_id", project.ID, "error", err)
		writeErrorFromErr(w, err, "")
	}
}

// handleAddProjectWorkloadVisitor answers the subject form of POST /visitors:
// granting an already-registered federated workload access to project.
func (s *Server) handleAddProjectWorkloadVisitor(w http.ResponseWriter, r *http.Request, project *store.Project, actor UserIdentity, issuer, subject string, notBefore, expiresAt *time.Time) {
	ctx := r.Context()
	if msg := validateWorkloadSubject(subject); msg != "" {
		ValidationError(w, msg, map[string]interface{}{"field": "subject"})
		return
	}
	if msg := validateVisitorWindow(notBefore, expiresAt, time.Now()); msg != "" {
		ValidationError(w, msg, map[string]interface{}{"field": "expiresAt"})
		return
	}
	if !s.visitorGrantNonAmplification(w, ctx, actor, project.ID) {
		return
	}
	visitor, err := s.grantProjectWorkloadVisitor(ctx, project.ID, actor.ID(), issuer, subject, notBefore, expiresAt)
	switch {
	case err == nil:
		writeJSON(w, http.StatusCreated, visitor)
	case errors.Is(err, errWorkloadNotRegistered):
		writeError(w, http.StatusNotFound, ErrCodeNotFound, errWorkloadNotRegistered.Error(), nil)
	case errors.Is(err, errVisitorAlreadyGranted):
		Conflict(w, "That workload is already a visitor of this project; change the grant's window instead")
	case errors.Is(err, errVisitorAccountSuspended):
		Conflict(w, "That visitor account is suspended")
	default:
		slog.Error("project workload visitor grant failed", "project_id", project.ID, "error", err)
		writeErrorFromErr(w, err, "")
	}
}

// grantProjectWorkloadVisitor binds an existing active registered workload
// account for (issuer, subject) to the project-visitor role on projectID and
// writes the grant audit record in one transaction. It never creates an
// account.
func (s *Server) grantProjectWorkloadVisitor(ctx context.Context, projectID, actorID, issuer, subject string, notBefore, expiresAt *time.Time) (ProjectVisitor, error) {
	var out ProjectVisitor
	err := s.store.WithTx(ctx, func(tx store.Store) error {
		u, err := tx.GetFederatedUserBySubject(ctx, issuer, subject)
		if errors.Is(err, store.ErrNotFound) {
			return errWorkloadNotRegistered
		}
		if err != nil {
			return err
		}
		if !u.IsFederatedWorkload() {
			return errWorkloadNotRegistered
		}
		switch {
		case userAccountActive(u):
		case u.Status == store.UserStatusSuspended:
			return errVisitorAccountSuspended
		default:
			return errWorkloadNotRegistered
		}
		if _, _, err := projectVisitorBinding(ctx, tx, projectID, u.ID); err == nil {
			return errVisitorAlreadyGranted
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		rb, err := tx.CreateVisitorRoleBinding(ctx, &store.RoleBinding{
			PrincipalType: store.RoleBindingPrincipalUser,
			PrincipalID:   u.ID,
			ScopeType:     store.RoleScopeProject,
			ScopeID:       projectID,
			NotBefore:     notBefore,
			ExpiresAt:     expiresAt,
			CreatedBy:     actorID,
		})
		if errors.Is(err, store.ErrAlreadyExists) {
			return errVisitorAlreadyGranted
		}
		if err != nil {
			return err
		}
		if err := writeVisitorAudit(ctx, tx, mutationTypeProjectVisitorGrant, projectID, nil,
			visitorAuditSummary(u, rb, subject)); err != nil {
			return err
		}
		out = s.projectVisitorResponse(u, rb, subject)
		return nil
	})
	return out, err
}

// grantProjectVisitor binds the federated account of (issuer, email) to
// the project-visitor role on projectID, creating the account in status
// pending when none exists, and writes the grant audit record, all in one
// transaction.
func (s *Server) grantProjectVisitor(ctx context.Context, projectID, actorID, issuer, email string, notBefore, expiresAt *time.Time) (ProjectVisitor, error) {
	var out ProjectVisitor
	err := s.store.WithTx(ctx, func(tx store.Store) error {
		u, err := tx.GetFederatedUserByEmail(ctx, issuer, email)
		if errors.Is(err, store.ErrNotFound) {
			u = &store.User{
				DisplayName:    email,
				Kind:           store.UserKindFederated,
				Status:         store.UserStatusPending,
				HomeIssuer:     &issuer,
				FederatedEmail: &email,
			}
			if err := tx.CreateFederatedUser(ctx, u); err != nil {
				if errors.Is(err, store.ErrAlreadyExists) {
					return errVisitorAccountRace
				}
				return err
			}
		} else if err != nil {
			return err
		}
		// Guard W2 (defense in depth): an email-form grant never binds a
		// workload account.
		if u.IsFederatedWorkload() {
			return errVisitorEmailIsWorkload
		}
		if u.Status == store.UserStatusSuspended {
			return errVisitorAccountSuspended
		}
		if _, existing, err := projectVisitorBinding(ctx, tx, projectID, u.ID); err == nil {
			if existing.SourceRuleID != nil {
				return errVisitorGrantedByRule
			}
			return errVisitorAlreadyGranted
		} else if !errors.Is(err, store.ErrNotFound) {
			return err
		}
		rb, err := tx.CreateVisitorRoleBinding(ctx, &store.RoleBinding{
			PrincipalType: store.RoleBindingPrincipalUser,
			PrincipalID:   u.ID,
			ScopeType:     store.RoleScopeProject,
			ScopeID:       projectID,
			NotBefore:     notBefore,
			ExpiresAt:     expiresAt,
			CreatedBy:     actorID,
		})
		if errors.Is(err, store.ErrAlreadyExists) {
			return errVisitorAlreadyGranted
		}
		if err != nil {
			return err
		}
		subject, err := federationSubjectOf(ctx, tx, u.ID)
		if err != nil {
			return err
		}
		if err := writeVisitorAudit(ctx, tx, mutationTypeProjectVisitorGrant, projectID, nil,
			visitorAuditSummary(u, rb, subject)); err != nil {
			return err
		}
		out = s.projectVisitorResponse(u, rb, subject)
		return nil
	})
	return out, err
}

// visitorGrantNonAmplification is the grant's non-amplification rule: the
// actor must hold every permission of the project-visitor role on the
// project, so a grant never passes on authority the actor lacks. It writes
// a 403 and returns false when the actor does not.
func (s *Server) visitorGrantNonAmplification(w http.ResponseWriter, ctx context.Context, actor UserIdentity, projectID string) bool {
	holdsAll, err := s.actorHoldsVisitorPermissions(ctx, actor, projectID)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return false
	}
	if !holdsAll {
		writeError(w, http.StatusForbidden, ErrCodeForbidden, visitorGrantNonAmplificationMessage, nil)
		return false
	}
	return true
}

// actorHoldsVisitorPermissions reports whether actor holds every
// permission of the project-visitor role on projectID, decided by
// CanDelegate for a binding of that role at the project's scope. The
// descriptor names no grantee: CanDelegate refuses a federated grantee on
// the paths it gates, and the visitor routes are the path that binds one.
func (s *Server) actorHoldsVisitorPermissions(ctx context.Context, actor UserIdentity, projectID string) (bool, error) {
	rd, err := s.store.GetRoleDefinitionByName(ctx, store.ProjectRoleVisitor, store.RoleScopeProject)
	if err != nil {
		return false, err
	}
	decision := s.authzService.CanDelegate(ctx, actor, GrantDescriptor{
		Type:             GrantTypeRoleBinding,
		RoleDefinitionID: rd.ID,
		RolePermissions:  rd.Permissions,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
	})
	return decision.Allowed, nil
}

// visitorWindowExtends reports whether the window (newNotBefore,
// newExpiresAt) admits any time the window (oldNotBefore, oldExpiresAt)
// does not: an earlier or cleared start, or a later or cleared expiry. A
// nil bound is open.
func visitorWindowExtends(oldNotBefore, oldExpiresAt, newNotBefore, newExpiresAt *time.Time) bool {
	if oldNotBefore != nil && (newNotBefore == nil || newNotBefore.Before(*oldNotBefore)) {
		return true
	}
	if oldExpiresAt != nil && (newExpiresAt == nil || newExpiresAt.After(*oldExpiresAt)) {
		return true
	}
	return false
}

// handleUpdateProjectVisitor answers PATCH /visitors/{visitorId}.
func (s *Server) handleUpdateProjectVisitor(w http.ResponseWriter, r *http.Request, project *store.Project, actor UserIdentity, visitorID string) {
	ctx := r.Context()
	r.Body = http.MaxBytesReader(w, r.Body, maxVisitorRequestBytes)
	var req UpdateProjectVisitorRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		ValidationError(w, "invalid request body", nil)
		return
	}
	if msg := validateVisitorWindow(req.NotBefore, req.ExpiresAt, time.Now()); msg != "" {
		ValidationError(w, msg, map[string]interface{}{"field": "expiresAt"})
		return
	}
	// Only an extension needs non-amplification; shortening never does.
	// The permissions are read before the transaction (authz reads through
	// s.store), and the window is compared with the binding read inside it.
	holdsAll, err := s.actorHoldsVisitorPermissions(ctx, actor, project.ID)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	var (
		out      ProjectVisitor
		updated  *store.RoleBinding
		narrowed bool
	)
	err = s.store.WithTx(ctx, func(tx store.Store) error {
		u, before, err := projectVisitorBinding(ctx, tx, project.ID, visitorID)
		if err != nil {
			return err
		}
		if before.SourceRuleID != nil {
			return errVisitorRuleBindingWindow
		}
		if !holdsAll && visitorWindowExtends(before.NotBefore, before.ExpiresAt, req.NotBefore, req.ExpiresAt) {
			return errVisitorWindowNotAmplifiable
		}
		// The old window admits a time the new one does not: a later or
		// added start, or an earlier or added expiry.
		narrowed = visitorWindowExtends(req.NotBefore, req.ExpiresAt, before.NotBefore, before.ExpiresAt)
		updated, err = tx.UpdateVisitorRoleBindingWindow(ctx, before.ID, req.NotBefore, req.ExpiresAt)
		if err != nil {
			return err
		}
		subject, err := federationSubjectOf(ctx, tx, u.ID)
		if err != nil {
			return err
		}
		if err := writeVisitorAudit(ctx, tx, mutationTypeProjectVisitorUpdate, project.ID,
			visitorAuditSummary(u, before, subject), visitorAuditSummary(u, updated, subject)); err != nil {
			return err
		}
		out = s.projectVisitorResponse(u, updated, subject)
		return nil
	})
	if errors.Is(err, errVisitorWindowNotAmplifiable) {
		writeError(w, http.StatusForbidden, ErrCodeForbidden, visitorGrantNonAmplificationMessage, nil)
		return
	}
	if errors.Is(err, errVisitorRuleBindingWindow) {
		Conflict(w, "This visitor's access comes from a visitor rule; change the rule's window instead")
		return
	}
	if err != nil {
		writeVisitorItemError(w, err)
		return
	}
	// A narrower window can end the visitor's authorization, so once the
	// change has committed the visitor's conduit streams on the project
	// are re-checked. A window that only widens ends nothing.
	if narrowed {
		s.publishConduitAuthzChanged(conduitAuthzMatchForRoleBinding(updated))
	}
	writeJSON(w, http.StatusOK, out)
}

// handleRemoveProjectVisitor answers DELETE /visitors/{visitorId}. The
// membership service revokes the grant, and for a binding a visitor rule
// created also excludes the visitor from that rule in the same
// transaction; once that has committed, the conduit streams of the
// visitor on the project are re-checked.
func (s *Server) handleRemoveProjectVisitor(w http.ResponseWriter, r *http.Request, project *store.Project, actor UserIdentity, visitorID string) {
	if s.membershipService == nil {
		http.Error(w, "membership service not configured", http.StatusInternalServerError)
		return
	}
	removed, err := s.membershipService.RemoveVisitor(r.Context(), project.ID, visitorID, actor.ID())
	if err != nil {
		writeVisitorItemError(w, err)
		return
	}
	s.publishConduitAuthzChanged(conduitAuthzMatchForRoleBinding(removed))
	s.publishMembershipChanged(visitorID, project.ID)
	w.WriteHeader(http.StatusNoContent)
}

// projectVisitorBinding returns the federated account visitorID and its
// project-visitor binding on projectID, or store.ErrNotFound.
func projectVisitorBinding(ctx context.Context, tx store.Store, projectID, visitorID string) (*store.User, *store.RoleBinding, error) {
	bindings, err := tx.ListVisitorRoleBindings(ctx, projectID)
	if err != nil {
		return nil, nil, err
	}
	for _, b := range bindings {
		if b.PrincipalType != store.RoleBindingPrincipalUser || b.PrincipalID != visitorID {
			continue
		}
		u, err := tx.GetUser(ctx, b.PrincipalID)
		if err != nil {
			return nil, nil, err
		}
		if !u.IsFederated() {
			return nil, nil, store.ErrNotFound
		}
		return u, b, nil
	}
	return nil, nil, store.ErrNotFound
}

// writeVisitorItemError answers an error of a visitor item route.
func writeVisitorItemError(w http.ResponseWriter, err error) {
	if errors.Is(err, store.ErrNotFound) {
		NotFound(w, "Project visitor")
		return
	}
	writeErrorFromErr(w, err, "")
}

// validateVisitorWindow returns why a grant window is refused, or "": an
// expiry must be in the future and after the start. Either refusal is of
// the expiresAt field.
func validateVisitorWindow(notBefore, expiresAt *time.Time, now time.Time) string {
	if expiresAt == nil {
		return ""
	}
	if !expiresAt.After(now) {
		return "expiresAt must be in the future"
	}
	if notBefore != nil && !expiresAt.After(*notBefore) {
		return "expiresAt must be after notBefore"
	}
	return ""
}

// visitorGrantRefusal returns the refused field and message when the hub
// does not accept visitor grants for (issuer, email), or "" for both: the
// issuer must be trusted, of type user or hub, with allow_visitor_grants,
// and the email must pass its allowed_emails and allowed_domains.
func (s *Server) visitorGrantRefusal(issuer, email string) (field, message string) {
	cfg, ok := s.visitorGrantIssuer(issuer)
	if !ok {
		return "issuer", visitorIssuerNotAcceptedMessage
	}
	if !visitorEmailAllowedByIssuer(cfg, email) {
		return "email", visitorEmailNotAcceptedMessage
	}
	return "", ""
}

// visitorGrantIssuer returns the trusted issuer configuration of issuer
// when the hub accepts visitor grants for its users: the issuer is
// trusted, its issuer_type is user or hub, and allow_visitor_grants is on.
func (s *Server) visitorGrantIssuer(issuer string) (config.TrustedIssuerConfig, bool) {
	fa := s.federationAuth.Load()
	if fa == nil {
		return config.TrustedIssuerConfig{}, false
	}
	cfg, ok := fa.IssuerConfig(issuer)
	if !ok || !cfg.AllowVisitorGrants || !config.IssuerAllowsVisitorGrantsType(cfg.IssuerType) {
		return config.TrustedIssuerConfig{}, false
	}
	return cfg, true
}

// visitorEmailAllowedByIssuer reports whether email passes the issuer's
// allowed_emails (when set) and allowed_domains (when set).
func visitorEmailAllowedByIssuer(cfg config.TrustedIssuerConfig, email string) bool {
	if len(cfg.AllowedEmails) > 0 && !matchesAllowedEmails(cfg.AllowedEmails, email) {
		return false
	}
	if len(cfg.AllowedDomains) > 0 {
		domain, ok := domainOf(email)
		if !ok || !containsFold(cfg.AllowedDomains, domain) {
			return false
		}
	}
	return true
}

// projectVisitorView renders a visitor grant. For a workload account, Email is
// always empty (the synthetic marker is never rendered) and Subject is set.
func projectVisitorView(u *store.User, rb *store.RoleBinding, subject string) ProjectVisitor {
	v := ProjectVisitor{
		ID:          u.ID,
		BindingID:   rb.ID,
		Principal:   projectVisitorPrincipalPerson,
		DisplayName: u.DisplayName,
		Status:      u.Status,
		GrantedBy:   rb.CreatedBy,
		NotBefore:   rb.NotBefore,
		ExpiresAt:   rb.ExpiresAt,
		CreatedAt:   rb.CreatedAt,
		Source:      projectVisitorSourceEmail,
	}
	if u.IsFederatedWorkload() {
		v.Principal = projectVisitorPrincipalWorkload
		v.Subject = subject
		v.Source = projectVisitorSourceSubject
	} else if u.FederatedEmail != nil {
		v.Email = *u.FederatedEmail
	}
	if rb.SourceRuleID != nil {
		v.Source = projectVisitorSourceRule
		v.SourceRuleID = *rb.SourceRuleID
	}
	if u.HomeIssuer != nil {
		v.Issuer = *u.HomeIssuer
	}
	return v
}

// projectVisitorResponse renders a visitor grant as the visitor routes
// return it: projectVisitorView plus whether the hub accepts visitors (or
// workloads, for a workload row) from its issuer now.
func (s *Server) projectVisitorResponse(u *store.User, rb *store.RoleBinding, subject string) ProjectVisitor {
	v := projectVisitorView(u, rb, subject)
	if u.IsFederatedWorkload() {
		_, class, accepted := s.federatedWorkloadIssuer(v.Issuer)
		v.IssuerAccepted = accepted
		if accepted {
			v.WorkloadClass = string(class)
		}
	} else {
		_, v.IssuerAccepted = s.visitorGrantIssuer(v.Issuer)
	}
	return v
}

// federationSubjectOf returns the issuer subject linked to the federated
// account userID, or "" while the account is not linked.
func federationSubjectOf(ctx context.Context, st store.Store, userID string) (string, error) {
	bindings, err := st.GetExternalIdentitiesByUserID(ctx, userID)
	if err != nil {
		return "", err
	}
	for _, b := range bindings {
		if b.Provider == store.FederationIdentityProvider {
			return b.Subject, nil
		}
	}
	return "", nil
}

// visitorAuditSummary is the audit summary of a visitor grant: the account,
// its principal kind, issuer, email (persons only; never a workload marker)
// and subject (once linked), and the grant's binding and window.
func visitorAuditSummary(u *store.User, rb *store.RoleBinding, subject string) map[string]interface{} {
	v := projectVisitorView(u, rb, subject)
	out := map[string]interface{}{
		"visitor_id": v.ID,
		"binding_id": v.BindingID,
		"principal":  v.Principal,
		"issuer":     v.Issuer,
	}
	if !u.IsFederatedWorkload() {
		out["email"] = v.Email
	}
	if subject != "" {
		out["subject"] = subject
	}
	if v.SourceRuleID != "" {
		out["source_rule_id"] = v.SourceRuleID
	}
	if v.NotBefore != nil {
		out["not_before"] = v.NotBefore.UTC().Format(time.RFC3339)
	}
	if v.ExpiresAt != nil {
		out["expires_at"] = v.ExpiresAt.UTC().Format(time.RFC3339)
	}
	return out
}

// writeVisitorAudit writes a visitor grant audit record on the project in
// tx, with the request's actor.
func writeVisitorAudit(ctx context.Context, tx store.Store, mutationType, projectID string, before, after map[string]interface{}) error {
	record := &store.MutationAuditRecord{
		MutationType: mutationType,
		TargetType:   "project",
		TargetID:     projectID,
		Timestamp:    time.Now(),
	}
	if before != nil {
		b, err := json.Marshal(before)
		if err != nil {
			return fmt.Errorf("visitor audit summary: %w", err)
		}
		record.BeforeSummary = string(b)
	}
	if after != nil {
		a, err := json.Marshal(after)
		if err != nil {
			return fmt.Errorf("visitor audit summary: %w", err)
		}
		record.AfterSummary = string(a)
	}
	auditActorFromContext(ctx).ApplyActor(record)
	return tx.CreateMutationAudit(ctx, record)
}
