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
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/usagequota"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/google/uuid"
)

// ---------------------------------------------------------------------------
// Request / Response types
// ---------------------------------------------------------------------------

// createLimitDefinitionRequest is the payload for POST /api/v1/admin/limits.
type createLimitDefinitionRequest struct {
	Name         string `json:"name"`
	ResourceType string `json:"resourceType"`
	Unit         string `json:"unit"`
	Description  string `json:"description"`
	DefaultValue int64  `json:"defaultValue"`
}

// updateLimitDefinitionRequest is the payload for PUT /api/v1/admin/limits/:id.
type updateLimitDefinitionRequest struct {
	Name         string `json:"name"`
	ResourceType string `json:"resourceType"`
	Unit         string `json:"unit"`
	Description  string `json:"description"`
	DefaultValue int64  `json:"defaultValue"`
}

// createEntitlementBindingRequest is the payload for POST /api/v1/admin/limits/:id/entitlements.
type createEntitlementBindingRequest struct {
	SubjectType string  `json:"subjectType"`
	SubjectID   string  `json:"subjectId"`
	ScopeType   string  `json:"scopeType"`
	ScopeID     string  `json:"scopeId"`
	Value       int64   `json:"value"`
	TokenAction *string `json:"tokenAction,omitempty"`
}

// updateEntitlementBindingRequest is the payload for PUT /api/v1/admin/entitlements/:id.
type updateEntitlementBindingRequest struct {
	SubjectType string  `json:"subjectType"`
	SubjectID   string  `json:"subjectId"`
	ScopeType   string  `json:"scopeType"`
	ScopeID     string  `json:"scopeId"`
	Value       int64   `json:"value"`
	TokenAction *string `json:"tokenAction,omitempty"`
}

// listLimitDefinitionsResponse wraps the list result for the API.
type listLimitDefinitionsResponse struct {
	Items      []*store.LimitDefinition `json:"items"`
	TotalCount int                      `json:"totalCount"`
}

// listEntitlementBindingsResponse wraps the list result for the API.
type listEntitlementBindingsResponse struct {
	Items      []*store.EntitlementBinding `json:"items"`
	TotalCount int                         `json:"totalCount"`
}

// usageSummaryEntry represents a single limit's usage summary.
type usageSummaryEntry struct {
	LimitDefinition *store.LimitDefinition `json:"limitDefinition"`
	ActiveCount     int                    `json:"activeCount"`
}

// usageSummaryResponse wraps the admin usage summary.
type usageSummaryResponse struct {
	Items []usageSummaryEntry `json:"items"`
}

// usageByLimitResponse wraps the admin usage-by-limit result.
type usageByLimitResponse struct {
	LimitDefinition *store.LimitDefinition `json:"limitDefinition"`
	Reservations    []usageReservationView `json:"reservations"`
	TotalActive     int                    `json:"totalActive"`
}

// usageReservationView extends store.UsageReservation with the effective
// per-broker agent limit and its precedence source (ptone/scion#2061 P2.2,
// design.md §5.9, AC-P2-10). Both are populated only for
// max_agents_per_broker reservations at broker scope — every other
// reservation (a different limit, or a system/project-scoped one) leaves
// them unset. They come from the shared brokerCapacity read model, the same
// one Reserve enforces and the providers listing / broker settings GET
// report, so the usage page never shows the raw entitlement-binding value
// or the hub-wide default in place of what create actually enforces.
type usageReservationView struct {
	*store.UsageReservation
	// BrokerAgentLimit is nil when the broker is unlimited, when limit
	// resolution failed, or when this row isn't a max_agents_per_broker
	// broker-scoped reservation.
	BrokerAgentLimit *int64 `json:"brokerAgentLimit,omitempty"`
	// BrokerAgentLimitSource is one of the BrokerLimitSource* constants
	// (broker_capacity.go): "broker" | "entitlement" | "hub_default" |
	// "unlimited" | "not_enforced". Empty only when this row isn't a
	// max_agents_per_broker broker-scoped reservation, or brokerCapacity's
	// own resolution failed outright (BrokerCapacity{}, both fields zero).
	// It is the precedence step that produced the result, not a statement
	// about whether the result is a cap: when the effective limit is <= 0
	// (unlimited), BrokerAgentLimit is absent but BrokerAgentLimitSource is
	// still whichever step produced it ("broker" for a settings.maxAgents=0
	// override, "entitlement"/"hub_default" for a 0 binding or default).
	// "unlimited" itself needs a nil limitDef or a nil quotaService in
	// effectiveBrokerLimit; neither can occur here: def is this request's
	// limit definition (never nil — see getUsageByLimit, the only builder of
	// usageReservationView), and s.quotaService is always constructed in
	// NewServer (server.go).
	//
	// "not_enforced" (design.md Amendment A1, ptone/scion#2270/P1b, not yet
	// wired as of this field) means the P1b enforcement switch is off.
	// BrokerAgentLimit keeps whatever the precedence steps resolved — a cap,
	// or absent when that resolves to unlimited, exactly as in every other
	// source above — but the value is informational only and is not
	// currently enforced by Reserve. The usage page must render this
	// visibly (not tooltip-only) next to the cap, since a limit shown
	// without that context would look enforced when it is not.
	BrokerAgentLimitSource string `json:"brokerAgentLimitSource,omitempty"`
	// ScopeConflict is true for a max_agents_per_broker reservation of a
	// pinned agent whose Runtime Broker is not the reservation's broker.
	// Such a reservation is reported, never moved, released or backfilled
	// (ReconcileStaleBrokerQuotaReservations).
	ScopeConflict bool `json:"scopeConflict,omitempty"`
	// ScopeUnlisted is true for a max_agents_per_broker reservation whose
	// broker is not in the Runtime Broker list (capped at
	// brokerScopedListLimit): a deregistered broker, or a live one beyond
	// the cap or registered after the list was read. The sweep releases such
	// a row only once a point lookup confirms the broker is gone
	// (releaseDeregisteredScopeReservations). Unlisted rows follow the listed
	// ones and are not counted in totalActive.
	ScopeUnlisted bool `json:"scopeUnlisted,omitempty"`
}

// myUsageEntry represents one limit's current/max for the current user.
type myUsageEntry struct {
	LimitDefinition *store.LimitDefinition `json:"limitDefinition"`
	Current         int64                  `json:"current"`
	Max             int64                  `json:"max"` // 0 = unlimited
}

// myUsageResponse wraps the /usage/me result.
type myUsageResponse struct {
	Items []myUsageEntry `json:"items"`
}

// ---------------------------------------------------------------------------
// Route handlers: Limit Definitions
// ---------------------------------------------------------------------------

// handleAdminLimits handles GET (list) and POST (create) on
// /api/v1/admin/limits.
// Authorization: the route guard checks quota.read on the hub-scoped quota
// target for every method; POST also requires quota.create
// (requireWritePermissionForQuota).
func (s *Server) handleAdminLimits(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.listLimitDefinitions(w, r)
	case http.MethodPost:
		user, ok := s.requireWritePermissionForQuota(w, r, "quota.create", "create")
		if !ok {
			return
		}
		s.createLimitDefinition(w, r, user)
	default:
		MethodNotAllowed(w, http.MethodGet, http.MethodPost)
	}
}

// handleAdminLimitByID handles GET / PUT / DELETE on
// /api/v1/admin/limits/:id, and delegates to handleLimitEntitlements for
// /api/v1/admin/limits/:id/entitlements.
func (s *Server) handleAdminLimitByID(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, "/api/v1/admin/limits/")
	path = strings.TrimSuffix(path, "/")
	parts := strings.SplitN(path, "/", 2)
	limitID := parts[0]
	if limitID == "" {
		BadRequest(w, "limit definition ID is required")
		return
	}
	if len(parts) > 1 && parts[1] == "entitlements" {
		s.handleLimitEntitlements(w, r, limitID)
		return
	}

	switch r.Method {
	case http.MethodGet:
		s.getLimitDefinition(w, r, limitID)
	case http.MethodPut:
		user, ok := s.requireWritePermissionForQuota(w, r, "quota.update", "update")
		if !ok {
			return
		}
		s.updateLimitDefinition(w, r, limitID, user)
	case http.MethodDelete:
		user, ok := s.requireWritePermissionForQuota(w, r, "quota.delete", "delete")
		if !ok {
			return
		}
		s.deleteLimitDefinition(w, r, limitID, user)
	default:
		MethodNotAllowed(w, http.MethodGet, http.MethodPut, http.MethodDelete)
	}
}

// ---------------------------------------------------------------------------
// Route handlers: Entitlement Bindings
// ---------------------------------------------------------------------------

// handleLimitEntitlements handles GET (list) and POST (create) entitlement
// bindings nested under a limit definition: /api/v1/admin/limits/:id/entitlements.
func (s *Server) handleLimitEntitlements(w http.ResponseWriter, r *http.Request, limitID string) {
	switch r.Method {
	case http.MethodGet:
		s.listEntitlements(w, r, limitID)
	case http.MethodPost:
		user, ok := s.requireWritePermissionForQuota(w, r, "quota.create", "create")
		if !ok {
			return
		}
		s.createEntitlement(w, r, limitID, user)
	default:
		MethodNotAllowed(w, http.MethodGet, http.MethodPost)
	}
}

// handleAdminEntitlementByID handles GET / PUT / DELETE on
// /api/v1/admin/entitlements/:id.
func (s *Server) handleAdminEntitlementByID(w http.ResponseWriter, r *http.Request) {
	id := extractID(r, "/api/v1/admin/entitlements")
	if id == "" {
		BadRequest(w, "entitlement binding ID is required")
		return
	}

	switch r.Method {
	case http.MethodGet:
		s.getEntitlement(w, r, id)
	case http.MethodPut:
		user, ok := s.requireWritePermissionForQuota(w, r, "quota.update", "update")
		if !ok {
			return
		}
		s.updateEntitlement(w, r, id, user)
	case http.MethodDelete:
		user, ok := s.requireWritePermissionForQuota(w, r, "quota.delete", "delete")
		if !ok {
			return
		}
		s.deleteEntitlement(w, r, id, user)
	default:
		MethodNotAllowed(w, http.MethodGet, http.MethodPut, http.MethodDelete)
	}
}

// ---------------------------------------------------------------------------
// Route handlers: Usage Queries
// ---------------------------------------------------------------------------

// handleAdminUsage handles GET on /api/v1/admin/usage.
func (s *Server) handleAdminUsage(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}
	s.getUsageSummary(w, r)
}

// handleAdminUsageByLimit handles GET on /api/v1/admin/usage/:limitID.
func (s *Server) handleAdminUsageByLimit(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}
	limitID := extractID(r, "/api/v1/admin/usage")
	if limitID == "" {
		BadRequest(w, "limit definition ID is required")
		return
	}
	s.getUsageByLimit(w, r, limitID)
}

// handleUsageMe handles GET on /api/v1/usage/me. It needs no permission: the
// response holds only the caller's own usage (getMyUsage keys every lookup
// off the caller's identity), so a user access token reads it with any
// selector on either boundary.
func (s *Server) handleUsageMe(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}
	s.getMyUsage(w, r)
}

// ---------------------------------------------------------------------------
// CRUD: Limit Definitions
// ---------------------------------------------------------------------------

func (s *Server) createLimitDefinition(w http.ResponseWriter, r *http.Request, user UserIdentity) {
	var req createLimitDefinitionRequest
	if err := readJSON(r, &req); err != nil {
		BadRequest(w, "invalid request body: "+err.Error())
		return
	}

	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		BadRequest(w, "name is required")
		return
	}

	req.ResourceType = strings.TrimSpace(req.ResourceType)
	if req.ResourceType == "" {
		BadRequest(w, "resource type is required")
		return
	}
	if store.IsUsageBudgetResourceType(req.ResourceType) {
		BadRequest(w, "metered usage budget limit definitions are system-managed and cannot be created with custom names")
		return
	}

	// unit is trimmed but not required: it is optional (the admin UI treats
	// it as optional, rendering "—"), and unit is not read by quota
	// resolution. Matches the update path's trimming (updateLimitDefinition).
	req.Unit = strings.TrimSpace(req.Unit)

	if req.DefaultValue < 0 {
		BadRequest(w, "default_value must be non-negative (0 means unlimited)")
		return
	}
	if req.ResourceType == store.LimitResourceTypeLLMUnits {
		if err := usagequota.ValidateQuotaCapSafeInt(req.DefaultValue); err != nil {
			BadRequest(w, "default_value: "+err.Error())
			return
		}
	}

	now := time.Now()
	def := &store.LimitDefinition{
		ID:           uuid.New().String(),
		Name:         req.Name,
		ResourceType: req.ResourceType,
		Unit:         req.Unit,
		Description:  req.Description,
		DefaultValue: req.DefaultValue,
		System:       false,
		CreatedAt:    now,
		UpdatedAt:    now,
	}

	created, err := s.store.CreateLimitDefinition(r.Context(), def)
	if err != nil {
		if errors.Is(err, store.ErrAlreadyExists) {
			Conflict(w, "a limit definition with this name already exists")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	slog.Info("limit definition created",
		"limit_id", created.ID, "name", created.Name, "actor_id", user.ID())

	writeJSON(w, http.StatusCreated, created)
}

func (s *Server) getLimitDefinition(w http.ResponseWriter, r *http.Request, id string) {
	def, err := s.store.GetLimitDefinition(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Limit Definition")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}
	writeJSON(w, http.StatusOK, def)
}

func (s *Server) listLimitDefinitions(w http.ResponseWriter, r *http.Request) {
	defs, err := s.store.ListLimitDefinitions(r.Context())
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	if !s.experimentEnabled(experiments.TokenomicsTokenBudgets) ||
		!s.experimentEnabled(experiments.TokenomicsPricing) ||
		!s.operationalQuotasEnabled() {
		filtered := make([]*store.LimitDefinition, 0, len(defs))
		for _, def := range defs {
			if !s.usageBudgetResourceVisible(def) {
				continue
			}
			filtered = append(filtered, def)
		}
		defs = filtered
	}
	if defs == nil {
		defs = []*store.LimitDefinition{}
	}
	writeJSON(w, http.StatusOK, listLimitDefinitionsResponse{
		Items:      defs,
		TotalCount: len(defs),
	})
}

func (s *Server) updateLimitDefinition(w http.ResponseWriter, r *http.Request, id string, user UserIdentity) {
	var req updateLimitDefinitionRequest
	if err := readJSON(r, &req); err != nil {
		BadRequest(w, "invalid request body: "+err.Error())
		return
	}

	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		BadRequest(w, "name is required")
		return
	}

	if req.DefaultValue < 0 {
		BadRequest(w, "default_value must be non-negative (0 means unlimited)")
		return
	}

	existing, err := s.store.GetLimitDefinition(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Limit Definition")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	// Trim before comparing/validating so a PUT that merely pads a field
	// with whitespace is normalised rather than treated as a change.
	req.ResourceType = strings.TrimSpace(req.ResourceType)
	// unit is trimmed but not required: createLimitDefinition accepts an
	// empty unit (the admin UI treats it as optional, rendering "—"),
	// and unit is not read by quota resolution, so requiring it here
	// would make existing empty-unit rows permanently uneditable.
	req.Unit = strings.TrimSpace(req.Unit)

	// System-seeded limit definitions: only default_value and description
	// may be changed (ptone/scion#2061 P1a, ptone/scion#2063). This is the
	// supported admin path for the hub-wide max_agents_per_broker value
	// (and any other system limit) — see pkg/hub/seed.go.
	if existing.System {
		if req.Name != existing.Name || req.ResourceType != existing.ResourceType || req.Unit != existing.Unit {
			writeForbidden(w, "system limit definitions: only default_value and description can be changed")
			return
		}
	} else {
		if req.ResourceType == "" {
			BadRequest(w, "resource type is required")
			return
		}
		existing.Name = req.Name
		existing.ResourceType = req.ResourceType
		existing.Unit = req.Unit
	}
	if !s.usageBudgetResourceVisible(existing) {
		NotFound(w, "Limit Definition")
		return
	}
	if existing.ResourceType == store.LimitResourceTypeLLMUnits {
		if err := usagequota.ValidateQuotaCapSafeInt(req.DefaultValue); err != nil {
			BadRequest(w, "default_value: "+err.Error())
			return
		}
	}
	prevDefaultValue := existing.DefaultValue
	existing.Description = req.Description
	existing.DefaultValue = req.DefaultValue
	existing.UpdatedAt = time.Now()

	updated, err := s.store.UpdateLimitDefinition(r.Context(), existing)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Limit Definition")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	slog.Info("limit definition updated",
		"limit_id", updated.ID, "name", updated.Name, "actor_id", user.ID())

	writeJSON(w, http.StatusOK, updated)

	if store.IsUsageBudgetResourceType(updated.ResourceType) && updated.DefaultValue != prevDefaultValue {
		if eval := s.TokenBudgetEvaluator(); eval != nil {
			eval.ScheduleReevaluateAfterLimitDefaultChange(r.Context(), updated)
		}
	}
}

func (s *Server) deleteLimitDefinition(w http.ResponseWriter, r *http.Request, id string, user UserIdentity) {
	// Fetch first to check system flag and include name in logs.
	def, err := s.store.GetLimitDefinition(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Limit Definition")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	// System-seeded limit definitions cannot be deleted.
	if def.System {
		writeForbidden(w, "system-seeded limit definitions cannot be deleted")
		return
	}

	if err := s.store.DeleteLimitDefinition(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Limit Definition")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	slog.Info("limit definition deleted",
		"limit_id", def.ID, "name", def.Name, "actor_id", user.ID())

	w.WriteHeader(http.StatusNoContent)
}

// ---------------------------------------------------------------------------
// CRUD: Entitlement Bindings
// ---------------------------------------------------------------------------

func (s *Server) createEntitlement(w http.ResponseWriter, r *http.Request, limitID string, user UserIdentity) {
	var req createEntitlementBindingRequest
	if err := readJSON(r, &req); err != nil {
		BadRequest(w, "invalid request body: "+err.Error())
		return
	}

	if req.SubjectType == "" {
		BadRequest(w, "subject_type is required")
		return
	}
	if req.SubjectID == "" && req.SubjectType != store.EntitlementSubjectSystemDefault {
		BadRequest(w, "subject_id is required")
		return
	}

	if req.Value < 0 {
		BadRequest(w, "value must be non-negative (0 means unlimited)")
		return
	}

	// Validate the referenced limit definition exists.
	limitDef, err := s.store.GetLimitDefinition(r.Context(), limitID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Limit Definition")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	if !s.usageBudgetResourceVisible(limitDef) {
		NotFound(w, "Limit Definition")
		return
	}
	tokenAction, err := normalizeAndValidateTokenAction(req.TokenAction, limitDef.ResourceType, s.operationalQuotasEnabled())
	if err != nil {
		BadRequest(w, err.Error())
		return
	}
	if limitDef.ResourceType == store.LimitResourceTypeLLMUnits {
		if err := usagequota.ValidateQuotaCapSafeInt(req.Value); err != nil {
			BadRequest(w, "value: "+err.Error())
			return
		}
	}
	if store.IsUsageBudgetResourceType(limitDef.ResourceType) &&
		req.SubjectType == store.EntitlementSubjectSystemDefault &&
		req.SubjectID != "" {
		BadRequest(w, "subject_id must be empty when subject_type is system_default")
		return
	}

	// ptone/scion#2061 P2-D4 / ptone/scion#2063 item 2: per-broker
	// max_agents_per_broker caps are set via the broker settings API, not
	// via a broker-scoped entitlement binding. System-scoped bindings for
	// this limit are unaffected — they remain the hub-wide override.
	if limitDef.Name == store.LimitMaxAgentsPerBroker && req.ScopeType == store.QuotaScopeBroker {
		BadRequest(w, "per-broker agent caps are set via PUT /api/v1/runtime-brokers/{id}/settings")
		return
	}
	if err := s.validatePooledGroupBindingShape(r.Context(), limitDef.Name, req.SubjectType, req.SubjectID, req.ScopeType, req.ScopeID); err != nil {
		if errors.Is(err, store.ErrInvalidInput) {
			BadRequest(w, err.Error())
		} else {
			writeErrorFromErr(w, err, "")
		}
		return
	}
	if err := usagequota.ValidateOperationalQuotaBindingShape(r.Context(), s.store, limitDef.Name, req.SubjectType, req.SubjectID, req.ScopeType, req.ScopeID); err != nil {
		if errors.Is(err, store.ErrInvalidInput) {
			BadRequest(w, err.Error())
		} else {
			writeErrorFromErr(w, err, "")
		}
		return
	}

	now := time.Now()
	binding := &store.EntitlementBinding{
		ID:                uuid.New().String(),
		LimitDefinitionID: limitID,
		SubjectType:       req.SubjectType,
		SubjectID:         req.SubjectID,
		ScopeType:         req.ScopeType,
		ScopeID:           req.ScopeID,
		Value:             req.Value,
		TokenAction:       tokenAction,
		CreatedBy:         user.Email(),
		CreatedAt:         now,
		UpdatedAt:         now,
	}

	created, err := s.store.CreateEntitlementBinding(r.Context(), binding)
	if err != nil {
		if errors.Is(err, store.ErrAlreadyExists) {
			Conflict(w, "an entitlement binding with these parameters already exists")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	slog.Info("entitlement binding created",
		"binding_id", created.ID, "limit_id", limitID, "actor_id", user.ID())
	if pooledGroupLimit(limitDef.Name) {
		s.InvalidatePooledGroupCacheAll()
		if created.Value > 0 {
			_ = s.TokenBudgetEvaluator()
			if seeder := s.GroupBudgetSeeder(); seeder != nil {
				if seedErr := seeder.OnGroupBindingActivated(r.Context(), created.SubjectID, time.Time{}); seedErr != nil {
					slog.Warn("failed to open pooled group charging episode on binding create",
						"binding_id", created.ID, "group_id", created.SubjectID, "error", seedErr)
				}
			}
		}
	}

	if store.IsWeightedPooledGroupBudgetLimit(limitDef.Name) {
		s.usageQuotaArea().WeightedGroups().InvalidateAll()
	}

	setEntitlementETag(w, created)
	writeJSON(w, http.StatusCreated, created)

	if store.IsUsageBudgetResourceType(limitDef.ResourceType) {
		if eval := s.TokenBudgetEvaluator(); eval != nil {
			eval.ScheduleReevaluateAfterEntitlementChange(r.Context(), limitDef, created)
		}
	}
}

func (s *Server) getEntitlement(w http.ResponseWriter, r *http.Request, id string) {
	binding, err := s.store.GetEntitlementBinding(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Entitlement Binding")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}
	setEntitlementETag(w, binding)
	writeJSON(w, http.StatusOK, binding)
}

func (s *Server) listEntitlements(w http.ResponseWriter, r *http.Request, limitID string) {
	bindings, err := s.store.ListEntitlementBindings(r.Context(), limitID)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	if bindings == nil {
		bindings = []*store.EntitlementBinding{}
	}
	writeJSON(w, http.StatusOK, listEntitlementBindingsResponse{
		Items:      bindings,
		TotalCount: len(bindings),
	})
}

// entitlementRevision returns the canonical microsecond-truncated UTC revision
// string for an EntitlementBinding (used in ETag / If-Match CAS headers).
func entitlementRevision(updatedAt time.Time) string {
	return updatedAt.UTC().Truncate(time.Microsecond).Format(time.RFC3339Nano)
}

func setEntitlementETag(w http.ResponseWriter, binding *store.EntitlementBinding) {
	if binding == nil || binding.UpdatedAt.IsZero() {
		return
	}
	w.Header().Set("ETag", `"`+entitlementRevision(binding.UpdatedAt)+`"`)
}

// parseEntitlementIfMatch parses an If-Match header containing a strong quoted
// or unquoted RFC3339/RFC3339Nano timestamp revision. Per RFC 9110 §13.1.1,
// If-Match uses strong comparison so weak tags (W/...) are rejected.
func parseEntitlementIfMatch(raw string) (time.Time, error) {
	v := strings.TrimSpace(raw)
	if strings.HasPrefix(v, "W/") || strings.HasPrefix(v, "w/") {
		return time.Time{}, fmt.Errorf("weak ETags are not allowed in If-Match")
	}
	v = strings.Trim(v, `"`)
	v = strings.TrimSpace(v)
	if v == "" || v == "*" {
		return time.Time{}, fmt.Errorf("entitlement revision timestamp is required")
	}
	ts, err := time.Parse(time.RFC3339Nano, v)
	if err != nil {
		return time.Time{}, fmt.Errorf("invalid If-Match revision timestamp: %w", err)
	}
	return ts.UTC().Truncate(time.Microsecond), nil
}

// updateEntitlement handles PUT /api/v1/admin/entitlements/{id}.
//
// Optimistic concurrency (If-Match): when an If-Match header is provided, it
// must match the binding's current revision (microsecond-truncated UTC
// updatedAt / ETag) or the request fails with 412 Precondition Failed. Omitting
// If-Match preserves unconditional update behavior for existing clients.
//
// Note on tokenAction: PUT is a full replacement of the editable fields, so
// omitting tokenAction clears it back to NULL (effective action: pause_new).
func (s *Server) updateEntitlement(w http.ResponseWriter, r *http.Request, id string, user UserIdentity) {
	var req updateEntitlementBindingRequest
	if err := readJSON(r, &req); err != nil {
		BadRequest(w, "invalid request body: "+err.Error())
		return
	}

	if req.SubjectType == "" {
		BadRequest(w, "subject_type is required")
		return
	}
	if req.SubjectID == "" && req.SubjectType != store.EntitlementSubjectSystemDefault {
		BadRequest(w, "subject_id is required")
		return
	}

	if req.Value < 0 {
		BadRequest(w, "value must be non-negative (0 means unlimited)")
		return
	}

	var hasIfMatch bool
	var expectedUpdatedAt time.Time
	if rawIfMatch := strings.TrimSpace(r.Header.Get("If-Match")); rawIfMatch != "" {
		ts, err := parseEntitlementIfMatch(rawIfMatch)
		if err != nil {
			BadRequest(w, err.Error())
			return
		}
		hasIfMatch = true
		expectedUpdatedAt = ts
	}

	existing, err := s.store.GetEntitlementBinding(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Entitlement Binding")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	if hasIfMatch && !existing.UpdatedAt.UTC().Truncate(time.Microsecond).Equal(expectedUpdatedAt) {
		writeError(w, http.StatusPreconditionFailed, ErrCodeRevisionConflict,
			"entitlement binding revision mismatch; refresh and retry", nil)
		return
	}

	// ptone/scion#2061 P2-D4 / ptone/scion#2063 item 2: an update can
	// reshape an existing binding into the same broker-scoped
	// max_agents_per_broker shape that createEntitlement rejects. Block it
	// here too, so PUT cannot be used to bypass the POST check.
	limitDef, err := s.store.GetLimitDefinition(r.Context(), existing.LimitDefinitionID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Limit Definition")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}
	if limitDef.Name == store.LimitMaxAgentsPerBroker && req.ScopeType == store.QuotaScopeBroker {
		BadRequest(w, "per-broker agent caps are set via PUT /api/v1/runtime-brokers/{id}/settings")
		return
	}
	if err := s.validatePooledGroupBindingShape(r.Context(), limitDef.Name, req.SubjectType, req.SubjectID, req.ScopeType, req.ScopeID); err != nil {
		if errors.Is(err, store.ErrInvalidInput) {
			BadRequest(w, err.Error())
		} else {
			writeErrorFromErr(w, err, "")
		}
		return
	}
	if err := usagequota.ValidateOperationalQuotaBindingShape(r.Context(), s.store, limitDef.Name, req.SubjectType, req.SubjectID, req.ScopeType, req.ScopeID); err != nil {
		if errors.Is(err, store.ErrInvalidInput) {
			BadRequest(w, err.Error())
		} else {
			writeErrorFromErr(w, err, "")
		}
		return
	}

	if !s.usageBudgetResourceVisible(limitDef) {
		NotFound(w, "Limit Definition")
		return
	}
	tokenAction, err := normalizeAndValidateTokenAction(req.TokenAction, limitDef.ResourceType, s.operationalQuotasEnabled())
	if err != nil {
		BadRequest(w, err.Error())
		return
	}
	if limitDef.ResourceType == store.LimitResourceTypeLLMUnits {
		if err := usagequota.ValidateQuotaCapSafeInt(req.Value); err != nil {
			BadRequest(w, "value: "+err.Error())
			return
		}
	}
	if store.IsUsageBudgetResourceType(limitDef.ResourceType) &&
		req.SubjectType == store.EntitlementSubjectSystemDefault &&
		req.SubjectID != "" {
		BadRequest(w, "subject_id must be empty when subject_type is system_default")
		return
	}

	prev := *existing

	existing.SubjectType = req.SubjectType
	existing.SubjectID = req.SubjectID
	existing.ScopeType = req.ScopeType
	existing.ScopeID = req.ScopeID
	existing.Value = req.Value
	existing.TokenAction = tokenAction

	var updated *store.EntitlementBinding
	if hasIfMatch {
		updated, err = s.store.UpdateEntitlementBindingIfMatch(r.Context(), existing, expectedUpdatedAt)
	} else {
		updated, err = s.store.UpdateEntitlementBinding(r.Context(), existing)
	}
	if err != nil {
		if errors.Is(err, store.ErrRevisionConflict) {
			writeError(w, http.StatusPreconditionFailed, ErrCodeRevisionConflict,
				"entitlement binding revision mismatch; refresh and retry", nil)
			return
		}
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Entitlement Binding")
			return
		}
		if errors.Is(err, store.ErrAlreadyExists) {
			Conflict(w, "an entitlement binding with these parameters already exists")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	slog.Info("entitlement binding updated",
		"binding_id", updated.ID, "actor_id", user.ID())
	if pooledGroupLimit(limitDef.Name) {
		s.InvalidatePooledGroupCacheAll()
		_ = s.TokenBudgetEvaluator()
		if seeder := s.GroupBudgetSeeder(); seeder != nil {
			// D6a: If the binding deactivated for prev.SubjectID (value -> 0 or
			// subject moved), close prev.SubjectID's episode if no active pooled
			// bindings remain.
			if prev.Value > 0 && (updated.Value <= 0 || prev.SubjectID != updated.SubjectID) {
				if seedErr := seeder.OnGroupBindingDeactivated(r.Context(), prev.SubjectID, time.Time{}); seedErr != nil {
					slog.Warn("failed to close pooled group charging episode on binding update",
						"binding_id", updated.ID, "group_id", prev.SubjectID, "error", seedErr)
				}
			}
			// D6a: If the binding is active on updated.SubjectID and just
			// activated (0 -> >0 or subject moved), open an episode if none is
			// open. Ordinary cap/action/scope edits inside an open episode are
			// a no-op.
			if updated.Value > 0 && (prev.Value <= 0 || prev.SubjectID != updated.SubjectID) {
				if seedErr := seeder.OnGroupBindingActivated(r.Context(), updated.SubjectID, time.Time{}); seedErr != nil {
					slog.Warn("failed to open pooled group charging episode on binding update",
						"binding_id", updated.ID, "group_id", updated.SubjectID, "error", seedErr)
				}
			}
		}
	}

	if store.IsWeightedPooledGroupBudgetLimit(limitDef.Name) {
		s.usageQuotaArea().WeightedGroups().InvalidateAll()
	}

	setEntitlementETag(w, updated)
	writeJSON(w, http.StatusOK, updated)

	if store.IsUsageBudgetResourceType(limitDef.ResourceType) {
		if eval := s.TokenBudgetEvaluator(); eval != nil {
			if prev.SubjectType != updated.SubjectType ||
				prev.SubjectID != updated.SubjectID ||
				prev.ScopeType != updated.ScopeType ||
				prev.ScopeID != updated.ScopeID {
				eval.ScheduleReevaluateAfterEntitlementChange(r.Context(), limitDef, &prev)
			}
			eval.ScheduleReevaluateAfterEntitlementChange(r.Context(), limitDef, updated)
		}
	}
}

func (s *Server) deleteEntitlement(w http.ResponseWriter, r *http.Request, id string, user UserIdentity) {
	// Fetch binding and its limit definition before deletion so we can close a
	// pooled group's charging episode (D6a) and re-evaluate affected llm_tokens
	// budget states after the binding is removed.
	existing, getErr := s.store.GetEntitlementBinding(r.Context(), id)
	if getErr != nil {
		if errors.Is(getErr, store.ErrNotFound) {
			NotFound(w, "Entitlement Binding")
			return
		}
		writeErrorFromErr(w, getErr, "")
		return
	}
	var limitDef *store.LimitDefinition
	if existing != nil {
		if def, defErr := s.store.GetLimitDefinition(r.Context(), existing.LimitDefinitionID); defErr == nil {
			limitDef = def
		}
	}

	if err := s.store.DeleteEntitlementBinding(r.Context(), id); err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Entitlement Binding")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	slog.Info("entitlement binding deleted",
		"binding_id", id, "actor_id", user.ID())
	s.InvalidatePooledGroupCacheAll()
	if existing != nil && existing.SubjectType == store.EntitlementSubjectGroup && existing.Value > 0 &&
		limitDef != nil && pooledGroupLimit(limitDef.Name) {
		if seeder := s.GroupBudgetSeeder(); seeder != nil {
			if seedErr := seeder.OnGroupBindingDeactivated(r.Context(), existing.SubjectID, time.Time{}); seedErr != nil {
				slog.Warn("failed to close pooled group charging episode on binding delete",
					"binding_id", id, "group_id", existing.SubjectID, "error", seedErr)
			}
		}
	}

	if existing != nil && limitDef != nil && store.IsWeightedPooledGroupBudgetLimit(limitDef.Name) {
		s.usageQuotaArea().WeightedGroups().InvalidateAll()
	}

	w.WriteHeader(http.StatusNoContent)

	if limitDef != nil && existing != nil && store.IsUsageBudgetResourceType(limitDef.ResourceType) {
		if eval := s.TokenBudgetEvaluator(); eval != nil {
			eval.ScheduleReevaluateAfterEntitlementChange(r.Context(), limitDef, existing)
		}
	}
}

// validatePooledGroupBindingShape enforces the required binding shape for
// pooled group usage budget limits (llm_tokens_per_group_* and
// llm_cost_usd_per_group_*, §4.4):
//   - subject_type == "group" with a non-empty subject_id referencing an
//     existing explicit user group (rejecting project_agents groups)
//   - scope_type in {"system", "project"} with empty scope_id for "system" and
//     non-empty scope_id for "project"
func (s *Server) validatePooledGroupBindingShape(ctx context.Context, limitName, subjectType, subjectID, scopeType, scopeID string) error {
	if !pooledGroupLimit(limitName) {
		return nil
	}
	if subjectType != store.EntitlementSubjectGroup || subjectID == "" {
		return fmt.Errorf("%w: %s requires subject_type %q and a non-empty group subject_id", store.ErrInvalidInput, limitName, store.EntitlementSubjectGroup)
	}
	switch scopeType {
	case store.QuotaScopeSystem:
		if scopeID != "" {
			return fmt.Errorf("%w: %s with scope_type %q requires an empty scope_id", store.ErrInvalidInput, limitName, store.QuotaScopeSystem)
		}
	case store.QuotaScopeProject:
		if scopeID == "" {
			return fmt.Errorf("%w: %s with scope_type %q requires a non-empty project scope_id", store.ErrInvalidInput, limitName, store.QuotaScopeProject)
		}
	default:
		return fmt.Errorf("%w: %s requires scope_type %q or %q", store.ErrInvalidInput, limitName, store.QuotaScopeSystem, store.QuotaScopeProject)
	}
	grp, err := s.store.GetGroup(ctx, subjectID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return fmt.Errorf("%w: group %q not found", store.ErrInvalidInput, subjectID)
		}
		return fmt.Errorf("failed to verify group %q: %w", subjectID, err)
	}
	if grp.GroupType != store.GroupTypeExplicit {
		return fmt.Errorf("%w: %s applies only to explicit user groups (not %q)", store.ErrInvalidInput, limitName, grp.GroupType)
	}
	return nil
}

// ---------------------------------------------------------------------------
// Usage Queries
// ---------------------------------------------------------------------------

func (s *Server) getUsageSummary(w http.ResponseWriter, r *http.Request) {
	ctx := r.Context()

	defs, err := s.store.ListLimitDefinitions(ctx)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	entries := make([]usageSummaryEntry, 0, len(defs))
	for _, def := range defs {
		if !s.usageBudgetResourceVisible(def) {
			continue
		}
		// max_agents_per_broker reservations are stored at
		// store.QuotaScopeBroker scoped to each individual broker
		// (broker_quota.go), never at store.QuotaScopeSystem, so the
		// system-scope query below always returns none for it — the summary
		// row showed 0 active agents regardless of real usage. Sum across
		// every broker instead, the same way getUsageByLimit and
		// ReconcileStaleBrokerQuotaReservations do (ptone/scion#2061 P2.2).
		var count int
		var listErr error
		switch def.Name {
		case store.LimitMaxAgentsPerBroker:
			count, listErr = s.countBrokerScopedActiveReservations(ctx, def.ID)
		case store.LimitMaxAgentsPerProject:
			// Project reservations are stored at store.QuotaScopeProject,
			// one scope per project, never at store.QuotaScopeSystem: sum
			// every project's with one aggregate query, never one per
			// project (ptone/scion#6033).
			count, listErr = s.countScopedActiveReservations(ctx, def.ID, store.QuotaScopeProject)
		case store.LimitMaxNeverSuspendAgentsPerProject:
			// Never-suspend quota is row-only (no reservations): count
			// non-deleted agents with suspend_policy = "never" directly.
			var n int64
			n, listErr = s.store.CountNeverSuspendAgents(ctx)
			count = int(n)
		case store.LimitMaxMembersPerGroup:
			// Group member reservations are stored at store.QuotaScopeGroup,
			// one scope per group (handlers_groups.go), never at
			// store.QuotaScopeSystem (ptone/scion#6036).
			count, listErr = s.countScopedActiveReservations(ctx, def.ID, store.QuotaScopeGroup)
		case store.LimitMaxProjectsPerUser:
			// Project-per-user reservations are stored at
			// (store.QuotaScopeSystem, store.QuotaScopeSystem)
			// (handlers_projects_core.go), not empty scope_id
			// (ptone/scion#6036). Count via the aggregate query and read the
			// "system" scope bucket so we match getUsageByLimit without
			// loading every reservation row into memory.
			var counts map[string]int64
			counts, listErr = s.store.CountActiveReservationsByScope(ctx, def.ID, store.QuotaScopeSystem)
			count = int(counts[store.QuotaScopeSystem])
		default:
			var reservations []*store.UsageReservation
			reservations, listErr = s.store.ListActiveReservations(ctx, def.ID, store.QuotaScopeSystem, "")
			count = len(reservations)
		}
		activeCount := 0
		if listErr != nil {
			slog.Error("failed to list active reservations for usage summary",
				"limit_id", def.ID, "error", listErr)
		} else {
			activeCount = count
		}
		entries = append(entries, usageSummaryEntry{
			LimitDefinition: def,
			ActiveCount:     activeCount,
		})
	}

	writeJSON(w, http.StatusOK, usageSummaryResponse{Items: entries})
}

func (s *Server) getUsageByLimit(w http.ResponseWriter, r *http.Request, limitID string) {
	ctx := r.Context()

	def, err := s.store.GetLimitDefinition(ctx, limitID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Limit Definition")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	// max_agents_per_broker reservations are stored at store.QuotaScopeBroker
	// scoped to each individual broker (broker_quota.go), never at
	// store.QuotaScopeSystem — so the generic system-scope query below would
	// always return none for it. List across every broker instead, the same
	// way ReconcileStaleBrokerQuotaReservations does.
	var reservations, unlisted []*store.UsageReservation
	switch def.Name {
	case store.LimitMaxAgentsPerBroker:
		reservations, unlisted, err = s.brokerScopedActiveReservations(ctx, def.ID)
	case store.LimitMaxAgentsPerProject:
		// Every project's reservations, as getUsageSummary counts them
		// (ptone/scion#6033).
		reservations, err = s.store.ListActiveReservationsByScopeType(ctx, def.ID, store.QuotaScopeProject)
	case store.LimitMaxNeverSuspendAgentsPerProject:
		// Row-only accounting: project live never-suspend agent rows into the
		// existing usage reservation response shape so the admin UI renders
		// them identically to other per-project quotas.
		var rows []store.NeverSuspendAgentSummary
		rows, err = s.store.ListNeverSuspendAgents(ctx)
		if err == nil {
			reservations = make([]*store.UsageReservation, 0, len(rows))
			for _, row := range rows {
				subj := row.CreatedBy
				if subj == "" {
					subj = row.ProjectID
				}
				reservations = append(reservations, &store.UsageReservation{
					LimitDefinitionID: def.ID,
					SubjectID:         subj,
					ScopeType:         store.QuotaScopeProject,
					ScopeID:           row.ProjectID,
					ResourceID:        row.ID,
					Reserved:          1,
					CreatedAt:         row.Created,
				})
			}
		}
	case store.LimitMaxMembersPerGroup:
		// Every group's reservations, as getUsageSummary counts them
		// (ptone/scion#6036).
		reservations, err = s.store.ListActiveReservationsByScopeType(ctx, def.ID, store.QuotaScopeGroup)
	case store.LimitMaxProjectsPerUser:
		// Project-per-user reservations are stored at ("system", "system")
		// (handlers_projects_core.go; ptone/scion#6036).
		reservations, err = s.store.ListActiveReservations(ctx, limitID, store.QuotaScopeSystem, store.QuotaScopeSystem)
	default:
		reservations, err = s.store.ListActiveReservations(ctx, limitID, store.QuotaScopeSystem, "")
	}
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	// limitDef is looked up once and reused for every broker-scoped
	// reservation below (design.md §5.9, AC-P2-10): def is already that one
	// lookup, so no second query is needed.
	brokerCapacityCache := make(map[string]BrokerCapacity)
	var agentsByID map[string]*store.Agent
	if def.Name == store.LimitMaxAgentsPerBroker {
		agentsByID, err = s.reservedBrokerAgents(ctx, append(append([]*store.UsageReservation(nil), reservations...), unlisted...))
		if err != nil {
			writeErrorFromErr(w, err, "")
			return
		}
	}
	views := make([]usageReservationView, 0, len(reservations)+len(unlisted))
	for _, res := range reservations {
		views = append(views, usageReservationView{UsageReservation: res})
	}
	for _, res := range unlisted {
		views = append(views, usageReservationView{UsageReservation: res, ScopeUnlisted: true})
	}
	for i := range views {
		res := views[i].UsageReservation
		if def.Name != store.LimitMaxAgentsPerBroker || res.ScopeType != store.QuotaScopeBroker {
			continue
		}
		bc, ok := brokerCapacityCache[res.ScopeID]
		if !ok {
			bc = s.brokerCapacity(ctx, res.ScopeID, def)
			brokerCapacityCache[res.ScopeID] = bc
		}
		views[i].BrokerAgentLimit = bc.Limit
		views[i].BrokerAgentLimitSource = bc.Source
		if a, ok := agentsByID[res.ResourceID]; ok && a.IsPinned() && a.RuntimeBrokerID != res.ScopeID {
			views[i].ScopeConflict = true
		}
	}

	writeJSON(w, http.StatusOK, usageByLimitResponse{
		LimitDefinition: def,
		Reservations:    views,
		TotalActive:     len(reservations),
	})
}

// reservedBrokerAgents loads the agents holding broker-scoped reservations
// in one query, keyed by agent ID, for the scopeConflict flag. Missing and
// soft-deleted agents are absent.
func (s *Server) reservedBrokerAgents(ctx context.Context, reservations []*store.UsageReservation) (map[string]*store.Agent, error) {
	ids := make([]string, 0, len(reservations))
	for _, res := range reservations {
		if res.ScopeType == store.QuotaScopeBroker {
			ids = append(ids, res.ResourceID)
		}
	}
	if len(ids) == 0 {
		return nil, nil
	}
	agents, err := s.store.GetAgentsByIDs(ctx, ids)
	if err != nil {
		return nil, fmt.Errorf("load reserved agents: %w", err)
	}
	return agents, nil
}

// listBrokerScopedActiveReservations aggregates active reservations for
// limitDefinitionID across every runtime broker (ptone/scion#2061 P2.2).
// max_agents_per_broker reservations are always scoped to a specific broker
// (store.QuotaScopeBroker, scope_id=broker ID). The rows come from one
// ListActiveReservationsByScopeType query (ptone/scion#2314) and are then
// filtered and ordered by the broker list, so the result is the same as the
// former one-query-per-broker loop: only brokers returned by
// ListRuntimeBrokers (capped at 10,000, the same cap
// ReconcileStaleBrokerQuotaReservations uses) contribute, rows of a scope ID
// that is not a listed broker (for example a deleted broker) are left out,
// and rows appear in broker-list order, created_at ascending within a broker.
func (s *Server) listBrokerScopedActiveReservations(ctx context.Context, limitDefinitionID string) ([]*store.UsageReservation, error) {
	listed, _, err := s.brokerScopedActiveReservations(ctx, limitDefinitionID)
	return listed, err
}

// brokerScopedActiveReservations returns listBrokerScopedActiveReservations'
// rows (listed) and, separately, the active broker-scoped rows whose scope
// ID is not a listed broker (unlisted), in created_at order.
func (s *Server) brokerScopedActiveReservations(ctx context.Context, limitDefinitionID string) (listed, unlisted []*store.UsageReservation, err error) {
	brokers, err := s.store.ListRuntimeBrokers(ctx, store.RuntimeBrokerFilter{}, store.ListOptions{Limit: brokerScopedListLimit})
	if err != nil {
		return nil, nil, fmt.Errorf("list runtime brokers: %w", err)
	}

	all, err := s.store.ListActiveReservationsByScopeType(ctx, limitDefinitionID, store.QuotaScopeBroker)
	if err != nil {
		return nil, nil, fmt.Errorf("list active broker-scoped reservations: %w", err)
	}
	byBroker := groupReservationsByScopeID(all)

	isListed := make(map[string]bool, len(brokers.Items))
	for _, broker := range brokers.Items {
		isListed[broker.ID] = true
		listed = append(listed, byBroker[broker.ID]...)
	}
	for _, res := range all {
		if !isListed[res.ScopeID] {
			unlisted = append(unlisted, res)
		}
	}
	return listed, unlisted, nil
}

// countBrokerScopedActiveReservations returns the number of rows
// listBrokerScopedActiveReservations would return, using one grouped count
// query instead of loading the rows (ptone/scion#2314). The same broker-list
// filter applies: counts for scope IDs that are not listed brokers are not
// included.
func (s *Server) countBrokerScopedActiveReservations(ctx context.Context, limitDefinitionID string) (int, error) {
	brokers, err := s.store.ListRuntimeBrokers(ctx, store.RuntimeBrokerFilter{}, store.ListOptions{Limit: brokerScopedListLimit})
	if err != nil {
		return 0, fmt.Errorf("list runtime brokers: %w", err)
	}

	counts, err := s.store.CountActiveReservationsByScope(ctx, limitDefinitionID, store.QuotaScopeBroker)
	if err != nil {
		return 0, fmt.Errorf("count active broker-scoped reservations: %w", err)
	}

	total := 0
	for _, broker := range brokers.Items {
		total += int(counts[broker.ID])
	}
	return total, nil
}

// countScopedActiveReservations returns the number of active reservations for
// limitDefinitionID summed across every scope ID of scopeType, in one
// aggregate query. Like getUsageByLimit, it counts every scope's rows.
func (s *Server) countScopedActiveReservations(ctx context.Context, limitDefinitionID, scopeType string) (int, error) {
	counts, err := s.store.CountActiveReservationsByScope(ctx, limitDefinitionID, scopeType)
	if err != nil {
		return 0, fmt.Errorf("count active %s-scoped reservations: %w", scopeType, err)
	}
	total := 0
	for _, n := range counts {
		total += int(n)
	}
	return total, nil
}

// brokerScopedListLimit caps the runtime brokers enumerated by the
// broker-scoped reservation views and ReconcileStaleBrokerQuotaReservations.
const brokerScopedListLimit = 10000

// groupReservationsByScopeID groups reservations by ScopeID, keeping their
// input order within each group.
func groupReservationsByScopeID(reservations []*store.UsageReservation) map[string][]*store.UsageReservation {
	grouped := make(map[string][]*store.UsageReservation)
	for _, res := range reservations {
		grouped[res.ScopeID] = append(grouped[res.ScopeID], res)
	}
	return grouped
}

func (s *Server) getMyUsage(w http.ResponseWriter, r *http.Request) {
	identity := GetIdentityFromContext(r.Context())
	if identity == nil {
		writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized, "authentication required", nil)
		return
	}
	if GetAgentIdentityFromContext(r.Context()) != nil {
		Forbidden(w)
		return
	}

	if s.quotaService == nil {
		// When quota service is unavailable, return empty usage.
		writeJSON(w, http.StatusOK, myUsageResponse{Items: []myUsageEntry{}})
		return
	}

	userID := identity.ID()

	defs, err := s.store.ListLimitDefinitions(r.Context())
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	entries := make([]myUsageEntry, 0, len(defs))
	for _, def := range defs {
		// max_agents_per_broker reservations are held at store.QuotaScopeBroker
		// (subject = broker ID, not the user) rather than store.QuotaScopeSystem
		// (ptone/scion#2061 P2.2, broker_quota.go), so the per-user query below
		// always finds none for it: the row showed "0 used" regardless of real
		// broker usage. It also isn't a per-user quota at all — it's an
		// infrastructure ceiling on a broker — so unlike getUsageSummary and
		// getUsageByLimit (which sum broker reservations for their hub-wide
		// admin view), the correct fix here is to omit the row from a user's
		// own usage entirely rather than reporting a broker-wide count under
		// "my usage". ptone/scion#2313.
		if def.Name == store.LimitMaxAgentsPerBroker || store.IsUsageBudgetResourceType(def.ResourceType) {
			continue
		}

		scopeType := store.QuotaScopeSystem
		scopeID := ""
		if def.Name == store.LimitMaxProjectsPerUser {
			// max_projects_per_user reservations are stored at
			// ("system", "system") (handlers_projects_core.go), not empty
			// scope_id (ptone/scion#6036).
			scopeID = store.QuotaScopeSystem
		}

		// Resolve effective limit for this user at the limit's scope.
		effectiveLimit, err := s.quotaService.ResolveEffectiveLimit(
			r.Context(), def.ID, userID, scopeType, scopeID)
		if err != nil {
			slog.Warn("failed to resolve effective limit for user",
				"limit_id", def.ID, "user_id", userID, "error", err)
			effectiveLimit = def.DefaultValue
		}

		// Count active reservations for this user at the limit's scope.
		current, err := s.store.CountActiveReservations(
			r.Context(), def.ID, userID, scopeType, scopeID)
		if err != nil {
			slog.Warn("failed to count active reservations for user",
				"limit_id", def.ID, "user_id", userID, "error", err)
			current = 0
		}

		entries = append(entries, myUsageEntry{
			LimitDefinition: def,
			Current:         current,
			Max:             effectiveLimit,
		})
	}

	writeJSON(w, http.StatusOK, myUsageResponse{Items: entries})
}

// ---------------------------------------------------------------------------
// Authorization helper
// ---------------------------------------------------------------------------

// requireWritePermissionForQuota checks that the authenticated user holds the
// specified quota permission on the hub-scoped quota target
// (hubScopedResource("quota", "hub")), the same target the quota route guard
// checks. A user access token is admitted only with the permission's
// selector on a hub boundary; a target without hub evidence denies.
func (s *Server) requireWritePermissionForQuota(w http.ResponseWriter, r *http.Request, permission string, action string) (UserIdentity, bool) {
	identity := GetIdentityFromContext(r.Context())
	if identity == nil {
		writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized, "authentication required", nil)
		return nil, false
	}
	user, ok := identity.(UserIdentity)
	if !ok {
		Forbidden(w)
		return nil, false
	}
	if s.authzService == nil {
		Forbidden(w)
		return nil, false
	}
	decision := s.authzService.Decide(r.Context(), AuthzRequest{
		Principal:  principalContextForIdentity(user),
		Credential: credentialContextForIdentity(user),
		Resource:   hubScopedResource("quota", "hub"),
		Action:     Action(action),
		Permission: permission,
	})
	if !decision.Allowed {
		Forbidden(w)
		return nil, false
	}
	return user, true
}

// usageBudgetResourceVisible reports whether a LimitDefinition should be
// exposed in admin limit lists, writes, and usage summaries. Non-budget
// resource types are always visible; usage budget definitions follow both the
// resource type's and the individual spec's experiment requirements.
func (s *Server) usageBudgetResourceVisible(def *store.LimitDefinition) bool {
	if def == nil || !store.IsUsageBudgetResourceType(def.ResourceType) {
		return true
	}
	if !s.experimentEnabled(experiments.TokenomicsTokenBudgets) {
		return false
	}
	if store.UsageBudgetResourceRequiresPricing(def.ResourceType) && !s.experimentEnabled(experiments.TokenomicsPricing) {
		return false
	}
	if store.UsageBudgetResourceRequiresOperationalQuotas(def.ResourceType) && !s.operationalQuotasEnabled() {
		return false
	}
	if spec, ok := store.UsageBudgetLimitSpecByName(def.Name); ok && spec.RequiresOperationalQuotas && !s.operationalQuotasEnabled() {
		return false
	}
	return true
}

// normalizeAndValidateTokenAction trims and validates an optional token_action
// field on entitlement binding create/update requests (Tokenomics D4, P9.2b).
// Empty or nil returns (nil, nil) which defaults to pause_new at evaluation time.
// Non-empty values are accepted only for usage budget resource types
// ("llm_tokens", "llm_cost", and "llm_units") and must be one of pause_new,
// suspend_and_pause, stop_and_pause (when operational quotas are enabled), or
// notify_only.
func normalizeAndValidateTokenAction(raw *string, resourceType string, allowStopAndPause bool) (*string, error) {
	if raw == nil {
		return nil, nil
	}
	v := strings.TrimSpace(*raw)
	if v == "" {
		return nil, nil
	}
	if !store.IsUsageBudgetResourceType(resourceType) {
		return nil, fmt.Errorf("token_action is only valid for %s, %s, or %s limits", store.LimitResourceTypeLLMTokens, store.LimitResourceTypeLLMCost, store.LimitResourceTypeLLMUnits)
	}
	if v == store.TokenActionStopAndPause && !allowStopAndPause {
		return nil, fmt.Errorf("invalid token_action %q: must be %s, %s, or %s",
			v, store.TokenActionPauseNew, store.TokenActionSuspendAndPause, store.TokenActionNotifyOnly)
	}
	if !store.ValidTokenAction(v) {
		if allowStopAndPause {
			return nil, fmt.Errorf("invalid token_action %q: must be %s, %s, %s, or %s",
				v, store.TokenActionPauseNew, store.TokenActionSuspendAndPause, store.TokenActionStopAndPause, store.TokenActionNotifyOnly)
		}
		return nil, fmt.Errorf("invalid token_action %q: must be %s, %s, or %s",
			v, store.TokenActionPauseNew, store.TokenActionSuspendAndPause, store.TokenActionNotifyOnly)
	}
	return &v, nil
}
