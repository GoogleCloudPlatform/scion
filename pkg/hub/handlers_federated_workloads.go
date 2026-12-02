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
	"unicode"
	"unicode/utf8"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Federated workload registration and listing (ptone/scion#10377, ptone/scion#10379).
//
//	POST /api/v1/admin/federated-workloads
//	GET  /api/v1/admin/federated-workloads
//	GET  /api/v1/admin/federated-workloads/{id}
//
// Registers or reads (trusted issuer, subject) pairs represented as active
// federated workload accounts carrying a deterministic reserved marker in
// FederatedEmail. Only hub admins (hub.config.read for GET, hub.config.update
// for POST on system scope, interactive session or UAT) may manage workloads;
// project owners grant access separately via the subject form of
// POST /api/v1/projects/{id}/visitors.
//
// Note on packaging: kept in pkg/hub alongside handlers_project_visitors.go
// rather than a separate pkg/hub/fedworkload area subpackage because the
// handler relies on unexported *Server helpers (experimentEnabled,
// sessionOrUserTokenCredential, federationAuth, auditActorFromContext, and
// response writers) that the area DAG does not expose across package
// boundaries.

const (
	mutationTypeFederatedWorkloadRegistered = "federated_workload_registered"

	maxWorkloadSubjectBytes            = 512
	maxWorkloadDisplayNameRunes        = 100
	defaultFederatedWorkloadsListLimit = 50
	maxFederatedWorkloadsListLimit     = 200
)

// RegisterFederatedWorkloadRequest is the POST /api/v1/admin/federated-workloads
// request body.
type RegisterFederatedWorkloadRequest struct {
	Issuer      string `json:"issuer"`
	Subject     string `json:"subject"`
	DisplayName string `json:"display_name"`
}

// FederatedWorkloadResponse is the representation returned by
// POST/GET /api/v1/admin/federated-workloads[/{id}].
type FederatedWorkloadResponse struct {
	ID          string    `json:"id"`
	Issuer      string    `json:"issuer"`
	Subject     string    `json:"subject"`
	DisplayName string    `json:"displayName"`
	Class       string    `json:"class,omitempty"`
	Status      string    `json:"status"`
	CreatedAt   time.Time `json:"createdAt"`
}

// ListFederatedWorkloadsResponse is the 200 response of
// GET /api/v1/admin/federated-workloads.
type ListFederatedWorkloadsResponse struct {
	Workloads  []FederatedWorkloadResponse `json:"workloads"`
	TotalCount int                         `json:"totalCount"`
	NextCursor string                      `json:"nextCursor,omitempty"`
}

// federatedWorkloadIssuer returns the trusted issuer configuration and workload
// class for issuer when the hub accepts federated workload registrations from
// it. "service_account" issuers map to workloadClassService; "hub" (or empty,
// which defaults to "hub") issuers map to workloadClassAgent.
func (s *Server) federatedWorkloadIssuer(issuer string) (config.TrustedIssuerConfig, workloadClass, bool) {
	fa := s.federationAuth.Load()
	if fa == nil {
		return config.TrustedIssuerConfig{}, "", false
	}
	cfg, ok := fa.IssuerConfig(issuer)
	if !ok {
		return config.TrustedIssuerConfig{}, "", false
	}
	switch cfg.IssuerType {
	case "service_account":
		return cfg, workloadClassService, true
	case "hub", "":
		return cfg, workloadClassAgent, true
	default:
		return config.TrustedIssuerConfig{}, "", false
	}
}

// checkFederatedAgentGroupMemberships checks whether a peer-hub agent subject
// already holds agent-type group memberships that linking would silently shadow
// (P7 addendum §3.1, §3.3 step 7, Q1).
//
// Q1 is answered NO: group_memberships.agent_id is a UUID foreign key to local
// agents, and both AddGroupMember and GetEffectiveGroupsForAgent require a
// local agent row. A federated agent keyed "issuer:agentID" therefore cannot
// hold agent-type group memberships today, so this check is a guarded no-op
// that returns (false, nil). If federated agent group memberships are ever
// added, implement the lookup here and return true so registration refuses
// with 409 Conflict.
func (s *Server) checkFederatedAgentGroupMemberships(_ context.Context, _, _ string) (bool, error) {
	return false, nil
}

func validateWorkloadSubject(subject string) string {
	if len(subject) == 0 {
		return "subject is required"
	}
	if len(subject) > maxWorkloadSubjectBytes {
		return fmt.Sprintf("subject must be at most %d bytes", maxWorkloadSubjectBytes)
	}
	for _, r := range subject {
		if unicode.IsControl(r) {
			return "subject must not contain control characters"
		}
	}
	if strings.Contains(subject, "refs/pull/") {
		return "pull_request subjects are not allowed; scope the workload to a branch, tag, or environment"
	}
	for _, seg := range strings.Split(subject, ":") {
		if seg == "pull_request" {
			return "pull_request subjects are not allowed; scope the workload to a branch, tag, or environment"
		}
	}
	return ""
}

func validateWorkloadDisplayName(displayName string) string {
	n := utf8.RuneCountInString(displayName)
	if n == 0 {
		return "display_name is required"
	}
	if n > maxWorkloadDisplayNameRunes {
		return fmt.Sprintf("display_name must be at most %d characters", maxWorkloadDisplayNameRunes)
	}
	for _, r := range displayName {
		if unicode.IsControl(r) {
			return "display_name must not contain control characters"
		}
	}
	return ""
}

func writeWorkloadConflict(w http.ResponseWriter, existing *store.User) {
	var details map[string]interface{}
	if existing != nil && existing.IsFederatedWorkload() {
		details = map[string]interface{}{"id": existing.ID}
	}
	writeError(w, http.StatusConflict, ErrCodeConflict,
		"A federated account is already registered for that issuer and subject", details)
}

// handleAdminFederatedWorkloads serves GET and POST /api/v1/admin/federated-workloads.
func (s *Server) handleAdminFederatedWorkloads(w http.ResponseWriter, r *http.Request) {
	// Check method first so unsupported methods answer 405 regardless of
	// experiment state (matches handleAdminChatRetention).
	switch r.Method {
	case http.MethodGet, http.MethodPost:
	default:
		MethodNotAllowed(w, http.MethodGet, http.MethodPost)
		return
	}
	if !s.experimentEnabled(experiments.FederationProjectVisitors) {
		NotFound(w, "route")
		return
	}
	ctx := r.Context()
	// Defense-in-depth credential boundary: interactive session, dev, or UAT
	// only. Refuses federation, agent, broker, and delegated credentials.
	actor, _, ok := s.sessionOrUserTokenCredential(w, ctx, authzop.ReasonGovernancePending)
	if !ok {
		return
	}

	if r.Method == http.MethodGet {
		s.handleListFederatedWorkloads(w, r)
		return
	}

	// The route guard checks hub.config.read; POST elevates to hub.config.update.
	decision := s.authzService.Decide(ctx, AuthzRequest{
		Principal:  principalContextForIdentity(actor),
		Credential: credentialContextForIdentity(actor),
		Resource:   Resource{Type: "hub", ID: "hub"},
		Action:     Action("update"),
		Permission: "hub.config.update",
	})
	if !decision.Allowed {
		Forbidden(w)
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, maxVisitorRequestBytes)
	var req RegisterFederatedWorkloadRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		ValidationError(w, "invalid request body", nil)
		return
	}

	issuer := store.NormalizeFederatedIssuer(req.Issuer)
	if issuer == "" {
		ValidationError(w, "issuer is required", map[string]interface{}{"field": "issuer"})
		return
	}
	_, class, ok := s.federatedWorkloadIssuer(issuer)
	if !ok {
		ValidationError(w, "issuer is not a trusted workload issuer", map[string]interface{}{"field": "issuer"})
		return
	}

	subject := strings.TrimSpace(req.Subject)
	if msg := validateWorkloadSubject(subject); msg != "" {
		ValidationError(w, msg, map[string]interface{}{"field": "subject"})
		return
	}

	displayName := strings.TrimSpace(req.DisplayName)
	if msg := validateWorkloadDisplayName(displayName); msg != "" {
		ValidationError(w, msg, map[string]interface{}{"field": "display_name"})
		return
	}

	if existing, err := s.store.GetFederatedUserBySubject(ctx, issuer, subject); err == nil {
		writeWorkloadConflict(w, existing)
		return
	} else if !errors.Is(err, store.ErrNotFound) {
		writeErrorFromErr(w, err, "")
		return
	}

	if class == workloadClassAgent {
		hasMemberships, err := s.checkFederatedAgentGroupMemberships(ctx, issuer, subject)
		if err != nil {
			writeErrorFromErr(w, err, "")
			return
		}
		if hasMemberships {
			writeError(w, http.StatusConflict, ErrCodeConflict,
				"Peer-hub agent already has agent group memberships and cannot be linked as a workload", nil)
			return
		}
	}

	resp, err := s.registerFederatedWorkload(ctx, issuer, subject, displayName, class)
	if errors.Is(err, store.ErrAlreadyExists) {
		existing, _ := s.store.GetFederatedUserBySubject(ctx, issuer, subject)
		writeWorkloadConflict(w, existing)
		return
	}
	if err != nil {
		slog.Error("federated workload registration failed", "issuer", issuer, "error", err)
		writeErrorFromErr(w, err, "")
		return
	}
	writeJSON(w, http.StatusCreated, resp)
}

// registerFederatedWorkload creates the active workload account with its
// deterministic reserved marker, links (issuer, subject), and writes the
// federated_workload_registered mutation audit in one transaction.
func (s *Server) registerFederatedWorkload(ctx context.Context, issuer, subject, displayName string, class workloadClass) (FederatedWorkloadResponse, error) {
	marker, err := store.FederatedWorkloadMarkerEmail(issuer, subject)
	if err != nil {
		return FederatedWorkloadResponse{}, err
	}
	var out FederatedWorkloadResponse
	err = s.store.WithTx(ctx, func(tx store.Store) error {
		u := &store.User{
			DisplayName:    displayName,
			Kind:           store.UserKindFederated,
			Status:         store.UserStatusActive,
			HomeIssuer:     &issuer,
			FederatedEmail: &marker,
		}
		if err := tx.CreateFederatedUser(ctx, u); err != nil {
			return err
		}
		if _, err := tx.LinkFederatedIdentity(ctx, u.ID, issuer, subject, ""); err != nil {
			return err
		}
		after, err := json.Marshal(map[string]string{
			"user_id":      u.ID,
			"issuer":       issuer,
			"subject":      subject,
			"display_name": displayName,
			"class":        string(class),
		})
		if err != nil {
			return fmt.Errorf("workload registration audit summary: %w", err)
		}
		record := &store.MutationAuditRecord{
			MutationType:  mutationTypeFederatedWorkloadRegistered,
			TargetType:    "user",
			TargetID:      u.ID,
			BeforeSummary: "unlinked",
			AfterSummary:  string(after),
			Timestamp:     time.Now(),
		}
		auditActorFromContext(ctx).ApplyActor(record)
		if err := tx.CreateMutationAudit(ctx, record); err != nil {
			return err
		}
		out = FederatedWorkloadResponse{
			ID:          u.ID,
			Issuer:      issuer,
			Subject:     subject,
			DisplayName: u.DisplayName,
			Class:       string(class),
			Status:      u.Status,
			CreatedAt:   u.Created,
		}
		return nil
	})
	return out, err
}

func (s *Server) federatedWorkloadView(u *store.User, subject string) FederatedWorkloadResponse {
	var issuer string
	if u.HomeIssuer != nil {
		issuer = *u.HomeIssuer
	}
	var classStr string
	if _, class, ok := s.federatedWorkloadIssuer(issuer); ok {
		classStr = string(class)
	}
	return FederatedWorkloadResponse{
		ID:          u.ID,
		Issuer:      issuer,
		Subject:     subject,
		DisplayName: u.DisplayName,
		Class:       classStr,
		Status:      u.Status,
		CreatedAt:   u.Created,
	}
}

// handleListFederatedWorkloads serves GET /api/v1/admin/federated-workloads.
func (s *Server) handleListFederatedWorkloads(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()
	limit, ok := parseBoundedLimit(strings.TrimSpace(q.Get("limit")), defaultFederatedWorkloadsListLimit, maxFederatedWorkloadsListLimit)
	if !ok {
		ValidationError(w, "limit must be a positive integer", map[string]interface{}{"field": "limit"})
		return
	}
	result, err := s.store.ListFederatedWorkloads(r.Context(), store.ListOptions{
		Limit:  limit,
		Cursor: strings.TrimSpace(q.Get("cursor")),
	})
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	resp := ListFederatedWorkloadsResponse{
		Workloads:  make([]FederatedWorkloadResponse, 0, len(result.Items)),
		TotalCount: result.TotalCount,
		NextCursor: result.NextCursor,
	}
	for _, fw := range result.Items {
		if fw.User == nil {
			continue
		}
		resp.Workloads = append(resp.Workloads, s.federatedWorkloadView(fw.User, fw.Subject))
	}
	writeJSON(w, http.StatusOK, resp)
}

// handleAdminFederatedWorkloadByID serves GET /api/v1/admin/federated-workloads/{id}.
func (s *Server) handleAdminFederatedWorkloadByID(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}
	if !s.experimentEnabled(experiments.FederationProjectVisitors) {
		NotFound(w, "route")
		return
	}
	ctx := r.Context()
	if _, _, ok := s.sessionOrUserTokenCredential(w, ctx, authzop.ReasonGovernancePending); !ok {
		return
	}
	id := strings.TrimPrefix(r.URL.Path, "/api/v1/admin/federated-workloads/")
	if id == "" || strings.Contains(id, "/") {
		NotFound(w, "Federated workload")
		return
	}
	u, err := s.store.GetUser(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Federated workload")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}
	if !u.IsFederatedWorkload() {
		NotFound(w, "Federated workload")
		return
	}
	subject, err := federationSubjectOf(ctx, s.store, u.ID)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	writeJSON(w, http.StatusOK, s.federatedWorkloadView(u, subject))
}
