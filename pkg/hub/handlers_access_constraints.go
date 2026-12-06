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
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/auditevent"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authz/accessconstraint"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
)

// ---------------------------------------------------------------------------
// Permission constants
// ---------------------------------------------------------------------------

const (
	// PermissionConstraintRead is the permission for read-only access to
	// constraints (list, detail, affected-principals, audit).
	PermissionConstraintRead = "access_constraint.read"
)

// ---------------------------------------------------------------------------
// WP0-conformant capabilities serialization
// ---------------------------------------------------------------------------

// wpCapabilities is the WP0 wire shape for capabilities. The
// BoundaryCapabilities struct of the capabilities service uses boolean
// fields; the WP0 contract (type-shapes.ts §8) specifies an actions
// array. This wrapper lives in the handler serialization layer, not in
// the capabilities service.
type wpCapabilities struct {
	Actions []string `json:"actions"`
}

// toWPCapabilities maps the boolean BoundaryCapabilities to the WP0
// actions array format. Action names match type-shapes.ts §8
// AccessBoundaryCapabilityAction.
func toWPCapabilities(bc *BoundaryCapabilities) *wpCapabilities {
	if bc == nil {
		return &wpCapabilities{Actions: []string{}}
	}
	// Always include "read" — if the actor can see the resource, they have read.
	actions := []string{"read"}
	if bc.CanPreview {
		actions = append(actions, "previewCreate", "previewTighten", "previewRelax")
	}
	if bc.CanCreate {
		actions = append(actions, "commit")
	}
	if bc.CanUpdate {
		// commit covers create+update; only add if not already present from CanCreate.
		if !bc.CanCreate {
			actions = append(actions, "commit")
		}
	}
	if bc.CanDelete {
		actions = append(actions, "delete")
	}
	if bc.IsAdmin {
		actions = append(actions, "readAudit")
	}
	return &wpCapabilities{Actions: actions}
}

// ---------------------------------------------------------------------------
// Strict JSON decoding
// ---------------------------------------------------------------------------

// readJSONStrict decodes JSON from the request body into v, rejecting unknown
// fields and capping body reads at apierr.DefaultMaxJSONBodyBytes. Used for
// mutation endpoints (create, update, preview) to enforce the "unknown
// mutation fields are rejected" contract.
func readJSONStrict(w http.ResponseWriter, r *http.Request, v interface{}) error {
	if r.Body == nil {
		return fmt.Errorf("empty request body")
	}
	r.Body = http.MaxBytesReader(w, r.Body, apierr.DefaultMaxJSONBodyBytes)
	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()
	if err := dec.Decode(v); err != nil {
		return err
	}
	return nil
}

// ---------------------------------------------------------------------------
// Permission display name cache
// ---------------------------------------------------------------------------

var (
	permissionDisplayNameCache     map[string]string
	permissionDisplayNameCacheOnce sync.Once
)

// getPermissionDisplayNameLookup returns a lazily-built, cached lookup map
// from permission ID to display name. The registry is static for the process
// lifetime, so the map is built once and shared.
func getPermissionDisplayNameLookup() map[string]string {
	permissionDisplayNameCacheOnce.Do(func() {
		m := make(map[string]string, len(permissions.Registry))
		for _, p := range permissions.Registry {
			m[p.ID] = p.Description
		}
		permissionDisplayNameCache = m
	})
	return permissionDisplayNameCache
}

// ---------------------------------------------------------------------------
// Request types — preview-bound mutations
// ---------------------------------------------------------------------------

// accessConstraintCreateRequest is the payload for POST
// /api/v1/admin/access-constraints (preview-bound create).
type accessConstraintCreateRequest struct {
	Name               string                  `json:"name"`
	Purpose            string                  `json:"purpose"`
	Subject            subjectSelectorRequest  `json:"subject"`
	Scope              constraintScopeRequest  `json:"scope"`
	MaximumPermissions []string                `json:"maximumPermissions"`
	AppliesWhen        *constraintConditionReq `json:"appliesWhen,omitempty"`
	PreviewToken       string                  `json:"previewToken"`
}

// accessConstraintUpdateRequest is the payload for PUT
// /api/v1/admin/access-constraints/:id (preview-bound full update).
type accessConstraintUpdateRequest struct {
	Name               string                  `json:"name"`
	Purpose            string                  `json:"purpose"`
	Subject            subjectSelectorRequest  `json:"subject"`
	Scope              constraintScopeRequest  `json:"scope"`
	MaximumPermissions []string                `json:"maximumPermissions"`
	AppliesWhen        *constraintConditionReq `json:"appliesWhen,omitempty"`
	PreviewToken       string                  `json:"previewToken"`
}

// accessConstraintDeleteRequest is the payload for DELETE
// /api/v1/admin/access-constraints/:id (preview-bound delete).
type accessConstraintDeleteRequest struct {
	PreviewToken string `json:"previewToken"`
}

type subjectSelectorRequest struct {
	Kind          string `json:"kind"`
	PrincipalType string `json:"principalType,omitempty"`
	PrincipalID   string `json:"principalId,omitempty"`
	GroupID       string `json:"groupId,omitempty"`
}

type constraintScopeRequest struct {
	Type string `json:"type"`
	ID   string `json:"id,omitempty"`
}

type constraintConditionReq struct {
	NotBefore *time.Time `json:"notBefore,omitempty"`
	ExpiresAt *time.Time `json:"expiresAt,omitempty"`
}

// utcWindow returns the request's time window converted to UTC. Clients may
// send any RFC 3339 offset; the window is stored and returned in UTC so every
// consumer sees the same canonical "Z" form. Nil bounds stay nil.
func (c *constraintConditionReq) utcWindow() (notBefore, expiresAt *time.Time) {
	return utcTimePtr(c.NotBefore), utcTimePtr(c.ExpiresAt)
}

// utcTimePtr returns a pointer to a UTC copy of *t, or nil when t is nil.
// It never modifies *t.
func utcTimePtr(t *time.Time) *time.Time {
	if t == nil {
		return nil
	}
	u := t.UTC()
	return &u
}

// ---------------------------------------------------------------------------
// Preview request types
// ---------------------------------------------------------------------------

// previewCreateRequest is the payload for POST
// /api/v1/admin/access-constraint-previews.
type previewCreateRequest struct {
	Operation string `json:"operation"` // "create", "update", "delete"

	// For create and update:
	Draft *previewDraftRequest `json:"draft,omitempty"`

	// For update and delete:
	ConstraintID string `json:"constraintId,omitempty"`
	// BaseRevision is an opaque string on the wire (WP0 contract).
	// Parsed to int64 internally.
	BaseRevision string `json:"baseRevision,omitempty"`
}

type previewDraftRequest struct {
	Name               string                  `json:"name"`
	Purpose            string                  `json:"purpose"`
	Subject            subjectSelectorRequest  `json:"subject"`
	Scope              constraintScopeRequest  `json:"scope"`
	MaximumPermissions []string                `json:"maximumPermissions"`
	AppliesWhen        *constraintConditionReq `json:"appliesWhen,omitempty"`
}

// ---------------------------------------------------------------------------
// API response types
// ---------------------------------------------------------------------------

// principalRef is the WP0 wire shape for createdBy/updatedBy.
type principalRef struct {
	Type        string `json:"type"`
	ID          string `json:"id"`
	DisplayName string `json:"displayName"`
}

// appliesWhenResponse is the WP0 wire shape for time conditions.
type appliesWhenResponse struct {
	NotBefore *time.Time `json:"notBefore"`
	ExpiresAt *time.Time `json:"expiresAt"`
}

// accessBoundarySummary is a list row with resolved references and capabilities.
// Field shapes conform to the frozen WP0 contract (type-shapes.ts §8).
type accessBoundarySummary struct {
	ID                     string              `json:"id"`
	Name                   string              `json:"name"`
	Purpose                string              `json:"purpose"`
	Subject                resolvedSubject     `json:"subject"`
	SubjectDisplay         subjectDisplayResp  `json:"subjectDisplay"`
	Scope                  resolvedScope       `json:"scope"`
	ScopeDisplay           scopeDisplayResp    `json:"scopeDisplay"`
	MaxPermissionCount     int                 `json:"maximumPermissionCount"`
	AffectedPrincipalCnt   int                 `json:"affectedPrincipalCount"`
	AffectedPrincipalExact bool                `json:"affectedPrincipalCountExact"`
	Status                 string              `json:"status"`
	Risk                   []string            `json:"risk"`
	Health                 wpResolutionHealth  `json:"health"`
	AppliesWhen            appliesWhenResponse `json:"appliesWhen"`
	Revision               string              `json:"revision"`
	CreatedBy              *principalRef       `json:"createdBy"`
	CreatedAt              time.Time           `json:"createdAt"`
	UpdatedBy              *principalRef       `json:"updatedBy"`
	UpdatedAt              time.Time           `json:"updatedAt"`
	Capabilities           *wpCapabilities     `json:"_capabilities"`
}

// accessBoundaryDetail is the full record with temporal impact, lockout, provenance.
// MaximumPermissions lives here (not on summary) per WP0 contract:
// the summary carries only maximumPermissionCount, while the detail
// includes the full resolved permission array.
type accessBoundaryDetail struct {
	accessBoundarySummary
	MaximumPermissions []resolvedPermission `json:"maximumPermissions"`
	TemporalImpact     []TemporalImpact     `json:"temporalImpact,omitempty"`
	Lockout            *LockoutAssessment   `json:"lockout,omitempty"`
	Provenance         *provenanceLinks     `json:"provenance,omitempty"`
}

type resolvedSubject struct {
	Kind          string `json:"kind"`
	PrincipalType string `json:"principalType,omitempty"`
	PrincipalID   string `json:"principalId,omitempty"`
	GroupID       string `json:"groupId,omitempty"`
}

// subjectDisplayResp is the WP0 ConstraintSubjectDisplay shape.
type subjectDisplayResp struct {
	Kind          string `json:"kind"`
	Label         string `json:"label"`
	PrincipalType string `json:"principalType,omitempty"`
	PrincipalName string `json:"principalName,omitempty"`
	GroupName     string `json:"groupName,omitempty"`
	Resolved      bool   `json:"resolved"`
}

type resolvedScope struct {
	Type      string `json:"type"`
	ProjectID string `json:"projectId,omitempty"`
}

// scopeDisplayResp is the WP0 ConstraintScopeDisplay shape.
type scopeDisplayResp struct {
	Type        string  `json:"type"`
	Label       string  `json:"label"`
	ProjectName *string `json:"projectName"`
	Resolved    bool    `json:"resolved"`
}

type resolvedPermission struct {
	ID          string `json:"id"`
	DisplayName string `json:"displayName,omitempty"`
}

// wpResolutionHealth is the WP0 ResolutionHealth wire shape.
// Maps from the old {healthy, degraded, reason} to {state, unresolvedReferences}.
type wpResolutionHealth struct {
	State                string                `json:"state"`
	UnresolvedReferences []unresolvedReference `json:"unresolvedReferences"`
}

// unresolvedReference identifies a reference that could not be resolved.
type unresolvedReference struct {
	Field         string `json:"field"`
	ReferenceType string `json:"referenceType"`
	ReferenceID   string `json:"referenceId"`
	Reason        string `json:"reason"`
}

type provenanceLinks struct {
	AuditURL string `json:"auditUrl,omitempty"`
}

// accessBoundaryListResponse is the list envelope.
// Includes collection-level _capabilities.
type accessBoundaryListResponse struct {
	Items         []accessBoundarySummary `json:"items"`
	NextPageToken string                  `json:"nextPageToken,omitempty"`
	TotalCount    int                     `json:"totalCount"`
	Capabilities  *wpCapabilities         `json:"_capabilities"`
}

// auditEventResponse wraps a single audit entry for the API.
type auditEventResponse struct {
	ID               string                     `json:"id"`
	ConstraintID     string                     `json:"constraintId"`
	Operation        string                     `json:"operation"`
	ActorKind        string                     `json:"actorKind,omitempty"`
	ActorID          string                     `json:"actorId,omitempty"`
	CorrelationID    string                     `json:"correlationId,omitempty"`
	BatchOperationID string                     `json:"batchOperationId,omitempty"`
	BeforeRevision   *string                    `json:"beforeRevision"`
	AfterRevision    *string                    `json:"afterRevision"`
	Classification   string                     `json:"classification,omitempty"`
	PreviewID        string                     `json:"previewId,omitempty"`
	DraftHash        string                     `json:"draftHash,omitempty"`
	ImpactCounts     *auditImpactCountsResponse `json:"impactCounts,omitempty"`
	ChangedFields    []string                   `json:"changedFields,omitempty"`
	Timestamp        time.Time                  `json:"timestamp"`
}

type auditImpactCountsResponse struct {
	Agents   uint32 `json:"agents"`
	Users    uint32 `json:"users"`
	Projects uint32 `json:"projects"`
}

type auditRetentionResponse struct {
	MaxRows int    `json:"maxRows"`
	Note    string `json:"note"`
}

// auditListResponse is the audit subresource envelope.
type auditListResponse struct {
	Items           []auditEventResponse   `json:"items"`
	NextPageToken   string                 `json:"nextPageToken,omitempty"`
	TotalCount      int                    `json:"totalCount"`
	TotalCountExact bool                   `json:"totalCountExact"`
	Retention       auditRetentionResponse `json:"retention"`
}

// affectedPrincipalsResponse wraps the affected-principals subresource.
type affectedPrincipalsResponse struct {
	Items         []AffectedPrincipal `json:"items"`
	NextPageToken string              `json:"nextPageToken,omitempty"`
	TotalCount    int                 `json:"totalCount"`
}

// mutationResponse is the response for create/update mutations.
type mutationResponse struct {
	accessBoundaryDetail
	// AuditID is the event ID (a UUID) of the access_constraint_history row
	// written in the same transaction as the create or update. It is listed
	// by the constraint's audit endpoint while the constraint exists and its
	// row is within the per-constraint retention cap.
	AuditID string `json:"auditId"`
}

// deleteResponse is the response for delete mutations.
type deleteResponse struct {
	// AuditID is the event ID (a UUID) assigned to the access_boundary/delete
	// structured-log event for this delete. It identifies a best-effort log
	// event only: it is not retrievable through any API and is not backed by
	// history (the constraint's history is deleted with it). A non-empty value
	// does not guarantee the event was written: a dispatch failure is logged
	// with this event_id. Empty if the event could not be built or no sink is
	// configured.
	AuditID string `json:"auditId"`
}

// ---------------------------------------------------------------------------
// Route handlers
// ---------------------------------------------------------------------------

// handleAdminAccessConstraints handles GET (list) and POST (preview-bound create) on
// /api/v1/admin/access-constraints.
func (s *Server) handleAdminAccessConstraints(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.listAccessConstraints(w, r)
	case http.MethodPost:
		user, ok := s.requireConstraintAdminPermission(w, r, PermissionConstraintAdmin, "create")
		if !ok {
			return
		}
		s.createAccessConstraint(w, r, user)
	default:
		MethodNotAllowed(w, "GET", "POST")
	}
}

// handleAdminAccessConstraintByID handles GET / PUT / DELETE on
// /api/v1/admin/access-constraints/:id, and routes to subresources.
func (s *Server) handleAdminAccessConstraintByID(w http.ResponseWriter, r *http.Request) {
	// Extract path after the prefix to detect subresources.
	path := r.URL.Path
	prefix := "/api/v1/admin/access-constraints/"
	remainder := strings.TrimPrefix(path, prefix)

	// Parse ID and subresource.
	parts := strings.SplitN(remainder, "/", 2)
	id := parts[0]
	if id == "" {
		BadRequest(w, "access constraint ID is required")
		return
	}

	// If there's a subresource path, route to the appropriate handler.
	if len(parts) == 2 {
		subresource := parts[1]
		switch subresource {
		case "affected-principals":
			s.getAffectedPrincipals(w, r, id)
		case "audit":
			s.getConstraintAudit(w, r, id)
		default:
			NotFound(w, "subresource")
		}
		return
	}

	switch r.Method {
	case http.MethodGet:
		s.getAccessConstraint(w, r, id)
	case http.MethodPut:
		user, ok := s.requireConstraintAdminPermission(w, r, PermissionConstraintAdmin, "update")
		if !ok {
			return
		}
		s.updateAccessConstraint(w, r, id, user)
	case http.MethodDelete:
		user, ok := s.requireConstraintAdminPermission(w, r, PermissionConstraintAdmin, "delete")
		if !ok {
			return
		}
		s.deleteAccessConstraint(w, r, id, user)
	default:
		MethodNotAllowed(w, "GET", "PUT", "DELETE")
	}
}

// handleAdminAccessConstraintPreviews handles POST on
// /api/v1/admin/access-constraint-previews and GET for async jobs.
func (s *Server) handleAdminAccessConstraintPreviews(w http.ResponseWriter, r *http.Request) {
	path := r.URL.Path
	prefix := "/api/v1/admin/access-constraint-previews"

	// Exact match: POST creates a new preview.
	if path == prefix {
		if r.Method != http.MethodPost {
			MethodNotAllowed(w, "POST")
			return
		}
		user, ok := s.requireConstraintAdminPermission(w, r, PermissionConstraintAdmin, "preview")
		if !ok {
			return
		}
		s.createPreview(w, r, user)
		return
	}

	// Sub-path: /api/v1/admin/access-constraint-previews/:jobId[/result]
	remainder := strings.TrimPrefix(path, prefix+"/")
	parts := strings.SplitN(remainder, "/", 2)
	jobID := parts[0]
	if jobID == "" {
		BadRequest(w, "preview job ID is required")
		return
	}

	if r.Method != http.MethodGet {
		MethodNotAllowed(w, "GET")
		return
	}

	if len(parts) == 2 && parts[1] == "result" {
		s.getPreviewResult(w, r, jobID)
		return
	}
	s.getPreviewJob(w, r, jobID)
}

// ---------------------------------------------------------------------------
// List with cursor/filter/sort
// ---------------------------------------------------------------------------

func (s *Server) listAccessConstraints(w http.ResponseWriter, r *http.Request) {
	q := r.URL.Query()

	opts := store.AccessConstraintListOptions{
		PageSize:             parseIntOr(q.Get("pageSize"), 50),
		PageToken:            q.Get("pageToken"),
		SubjectKind:          q.Get("subjectKind"),
		SubjectPrincipalType: q.Get("subjectPrincipalType"),
		ScopeType:            q.Get("scopeType"),
		ScopeID:              q.Get("scopeId"),
		Status:               q.Get("status"),
		NameContains:         q.Get("nameContains"),
		SortBy:               q.Get("sortBy"),
		SortOrder:            q.Get("sortOrder"),
	}

	// Clamp page size.
	if opts.PageSize <= 0 {
		opts.PageSize = 50
	}
	if opts.PageSize > 200 {
		opts.PageSize = 200
	}

	constraints, nextToken, totalCount, err := s.store.ListAccessConstraintsFiltered(r.Context(), opts)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	actor := s.actorFromRequest(r)

	items := make([]accessBoundarySummary, 0, len(constraints))
	for _, sc := range constraints {
		summary := s.buildBoundarySummary(r.Context(), sc, actor)
		items = append(items, summary)
	}

	// Collection-level _capabilities: gates "New boundary" control.
	// Default to empty actions array so _capabilities is always present (WP0 contract).
	collectionCaps := &wpCapabilities{Actions: []string{}}
	if actor != nil && s.capabilitiesService != nil {
		bc, err := s.capabilitiesService.ComputeCapabilities(r.Context(), *actor, ScopeTypeSystem, "")
		if err == nil {
			collectionCaps = toWPCapabilities(bc)
		}
	}

	writeJSON(w, http.StatusOK, accessBoundaryListResponse{
		Items:         items,
		NextPageToken: nextToken,
		TotalCount:    totalCount,
		Capabilities:  collectionCaps,
	})
}

// ---------------------------------------------------------------------------
// Detail
// ---------------------------------------------------------------------------

func (s *Server) getAccessConstraint(w http.ResponseWriter, r *http.Request, id string) {
	sc, err := s.store.GetAccessConstraint(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Access Constraint")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	actor := s.actorFromRequest(r)
	detail := s.buildBoundaryDetail(r.Context(), sc, actor)

	// If-Match revision support: set ETag header (opaque string per WP0).
	w.Header().Set("ETag", fmt.Sprintf(`"%s"`, strconv.FormatInt(sc.Revision, 10)))

	writeJSON(w, http.StatusOK, detail)
}

// ---------------------------------------------------------------------------
// Affected-principals subresource
// ---------------------------------------------------------------------------

func (s *Server) getAffectedPrincipals(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, "GET")
		return
	}

	sc, err := s.store.GetAccessConstraint(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Access Constraint")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	// Build the blast-radius preview and return the affected principals.
	preview := s.buildConstraintPreview(r, sc)
	if preview == nil {
		writeJSON(w, http.StatusOK, affectedPrincipalsResponse{
			Items:      []AffectedPrincipal{},
			TotalCount: 0,
		})
		return
	}

	// Keyset pagination based on principal ID.
	pageSize := parseIntOr(r.URL.Query().Get("pageSize"), 50)
	if pageSize > 200 {
		pageSize = 200
	}

	allPrincipals := preview.AffectedPrincipals
	total := len(allPrincipals)

	// Sort by PrincipalID for deterministic keyset ordering.
	sort.Slice(allPrincipals, func(i, j int) bool {
		return allPrincipals[i].PrincipalID < allPrincipals[j].PrincipalID
	})

	// Decode cursor: base64-encoded last-seen principal ID.
	var cursorID string
	if rawToken := r.URL.Query().Get("pageToken"); rawToken != "" {
		decoded, err := base64.RawURLEncoding.DecodeString(rawToken)
		if err != nil {
			writeInvalidCursor(w)
			return
		}
		cursorID = string(decoded)
	}

	// Filter: skip all items with PrincipalID <= cursorID.
	startIdx := 0
	if cursorID != "" {
		for i, ap := range allPrincipals {
			if ap.PrincipalID > cursorID {
				startIdx = i
				break
			}
			if i == len(allPrincipals)-1 {
				startIdx = len(allPrincipals) // all items consumed
			}
		}
	}

	end := startIdx + pageSize
	if end > total {
		end = total
	}

	var items []AffectedPrincipal
	if startIdx < total {
		items = allPrincipals[startIdx:end]
	}
	if items == nil {
		items = []AffectedPrincipal{}
	}

	var nextToken string
	if end < total && len(items) > 0 {
		lastID := items[len(items)-1].PrincipalID
		nextToken = base64.RawURLEncoding.EncodeToString([]byte(lastID))
	}

	writeJSON(w, http.StatusOK, affectedPrincipalsResponse{
		Items:         items,
		NextPageToken: nextToken,
		TotalCount:    total,
	})
}

// ---------------------------------------------------------------------------
// Audit subresource
// ---------------------------------------------------------------------------

const (
	constraintAuditCursorVersion = 1
	constraintAuditMaxPageSize   = 200
	constraintAuditRetentionRows = 1000
)

type constraintAuditCursor struct {
	Version      int    `json:"version"`
	ConstraintID string `json:"constraintId"`
	OccurredAt   string `json:"occurredAt"`
	EventID      string `json:"eventId"`
}

func (s *Server) handleAdminAccessConstraintAudit(w http.ResponseWriter, r *http.Request) {
	s.getConstraintAudit(w, r, r.PathValue("id"))
}

func (s *Server) getConstraintAudit(w http.ResponseWriter, r *http.Request, id string) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, "GET")
		return
	}

	// Resolve the live constraint before authorization. Every absent/denied
	// outcome below deliberately uses the same response to prevent enumeration.
	constraint, err := s.store.GetAccessConstraint(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Access Constraint")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	if !s.canReadConstraintAudit(r, constraint) {
		NotFound(w, "Access Constraint")
		return
	}

	cursor, err := decodeConstraintAuditCursor(r.URL.Query().Get("pageToken"), id)
	if err != nil {
		writeInvalidCursor(w)
		return
	}

	pageSize := parseIntOr(r.URL.Query().Get("pageSize"), 50)
	if pageSize <= 0 {
		pageSize = 50
	}
	if pageSize > constraintAuditMaxPageSize {
		pageSize = constraintAuditMaxPageSize
	}

	entries, err := s.store.ListConstraintHistory(r.Context(), id)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	total := len(entries)

	startIdx := 0
	if cursor != nil {
		for startIdx < len(entries) && !constraintHistoryOlderThan(entries[startIdx], cursor) {
			startIdx++
		}
	}

	end := startIdx + pageSize
	if end > total {
		end = total
	}

	var items []auditEventResponse
	if startIdx < total {
		for _, e := range entries[startIdx:end] {
			item, mapErr := constraintHistoryResponse(e)
			if mapErr != nil {
				writeErrorFromErr(w, mapErr, "")
				return
			}
			items = append(items, item)
		}
	}
	if items == nil {
		items = []auditEventResponse{}
	}

	var nextToken string
	if end < total && len(entries[startIdx:end]) > 0 {
		last := entries[end-1]
		nextToken, err = encodeConstraintAuditCursor(id, last)
		if err != nil {
			writeErrorFromErr(w, err, "")
			return
		}
	}

	writeJSON(w, http.StatusOK, auditListResponse{
		Items:           items,
		NextPageToken:   nextToken,
		TotalCount:      total,
		TotalCountExact: true,
		Retention: auditRetentionResponse{
			MaxRows: constraintAuditRetentionRows,
			Note:    "Current retained rows for this live access constraint; not a lifetime or pagination-snapshot total.",
		},
	})
}

func (s *Server) canReadConstraintAudit(r *http.Request, constraint *store.AccessConstraint) bool {
	identity := GetIdentityFromContext(r.Context())
	user, ok := identity.(UserIdentity)
	if !ok || user == nil || s.authzService == nil {
		return false
	}

	resource := Resource{Type: "access_constraint", ID: constraint.ID}
	if constraint.ScopeType == store.RoleScopeProject && constraint.ScopeID != "" {
		resource.ParentType = "project"
		resource.ParentID = constraint.ScopeID
	}
	// hub.audit.read is a hub-level permission: a user access token reads
	// any constraint's audit history only on a hub boundary, with the
	// hub_audit:read selector, through the hub-level constraint record.
	if IsScopedUserIdentity(user) {
		resource = hubScopedResource("access_constraint", constraint.ID)
	}
	decision := s.authzService.Decide(r.Context(), AuthzRequest{
		Principal:  principalContextForIdentity(user),
		Credential: credentialContextForIdentity(user),
		Resource:   resource,
		Action:     ActionRead,
		Permission: "hub.audit.read",
	})
	return decision.Allowed
}

func decodeConstraintAuditCursor(rawToken, constraintID string) (*constraintAuditCursor, error) {
	if rawToken == "" {
		return nil, nil
	}
	if len(rawToken) > 2048 {
		return nil, errors.New("audit cursor is too large")
	}
	decoded, err := base64.RawURLEncoding.DecodeString(rawToken)
	if err != nil {
		return nil, err
	}
	dec := json.NewDecoder(strings.NewReader(string(decoded)))
	dec.DisallowUnknownFields()
	var cursor constraintAuditCursor
	if err := dec.Decode(&cursor); err != nil {
		return nil, err
	}
	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return nil, errors.New("audit cursor must contain one object")
	}
	if cursor.Version != constraintAuditCursorVersion || cursor.ConstraintID != constraintID ||
		cursor.EventID == "" || cursor.OccurredAt == "" {
		return nil, errors.New("invalid audit cursor")
	}
	if _, err := time.Parse(time.RFC3339Nano, cursor.OccurredAt); err != nil {
		return nil, err
	}
	return &cursor, nil
}

func encodeConstraintAuditCursor(constraintID string, entry *store.AccessConstraintHistory) (string, error) {
	encoded, err := json.Marshal(constraintAuditCursor{
		Version:      constraintAuditCursorVersion,
		ConstraintID: constraintID,
		OccurredAt:   entry.OccurredAt.UTC().Format(time.RFC3339Nano),
		EventID:      entry.EventID,
	})
	if err != nil {
		return "", err
	}
	return base64.RawURLEncoding.EncodeToString(encoded), nil
}

func constraintHistoryOlderThan(entry *store.AccessConstraintHistory, cursor *constraintAuditCursor) bool {
	cursorTime, err := time.Parse(time.RFC3339Nano, cursor.OccurredAt)
	if err != nil {
		return false
	}
	return entry.OccurredAt.Before(cursorTime) ||
		(entry.OccurredAt.Equal(cursorTime) && entry.EventID < cursor.EventID)
}

func constraintHistoryResponse(entry *store.AccessConstraintHistory) (auditEventResponse, error) {
	response := auditEventResponse{
		ID:               entry.EventID,
		ConstraintID:     entry.ConstraintID,
		Operation:        entry.Operation,
		ActorKind:        entry.ActorKind,
		ActorID:          entry.ActorID,
		CorrelationID:    entry.CorrelationID,
		BatchOperationID: entry.BatchOperationID,
		BeforeRevision:   formatOptionalRevision(entry.BeforeRevision),
		AfterRevision:    formatOptionalRevision(entry.AfterRevision),
		Classification:   entry.Classification,
		PreviewID:        entry.PreviewID,
		DraftHash:        entry.DraftHash,
		Timestamp:        entry.OccurredAt,
	}
	if entry.ImpactCountsJSON != "" {
		var counts auditImpactCountsResponse
		if err := json.Unmarshal([]byte(entry.ImpactCountsJSON), &counts); err != nil {
			return auditEventResponse{}, fmt.Errorf("decode access constraint history impact counts: %w", err)
		}
		response.ImpactCounts = &counts
	}
	if entry.ChangedFieldsJSON != "" {
		if err := json.Unmarshal([]byte(entry.ChangedFieldsJSON), &response.ChangedFields); err != nil {
			return auditEventResponse{}, fmt.Errorf("decode access constraint history changed fields: %w", err)
		}
	}
	return response, nil
}

func formatOptionalRevision(revision *int64) *string {
	if revision == nil {
		return nil
	}
	formatted := strconv.FormatInt(*revision, 10)
	return &formatted
}

// ---------------------------------------------------------------------------
// Preview endpoint
// ---------------------------------------------------------------------------

func (s *Server) createPreview(w http.ResponseWriter, r *http.Request, user UserIdentity) {
	if s.previewService == nil {
		InternalError(w)
		return
	}

	var req previewCreateRequest
	if err := readJSONStrict(w, r, &req); err != nil {
		if apierr.IsMaxBytesError(err) {
			writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds maximum size", nil)
			return
		}
		BadRequest(w, "invalid request body: "+err.Error())
		return
	}

	// Build the preview request.
	actor := PrincipalContext{
		Kind: PrincipalKindUser,
		ID:   user.ID(),
	}

	// Parse BaseRevision from opaque string to int64.
	var baseRevision int64
	if req.BaseRevision != "" {
		var parseErr error
		baseRevision, parseErr = strconv.ParseInt(req.BaseRevision, 10, 64)
		if parseErr != nil {
			BadRequest(w, "invalid baseRevision: must be a numeric string")
			return
		}
	}

	previewReq := PreviewRequest{
		Operation:    req.Operation,
		ConstraintID: req.ConstraintID,
		BaseRevision: baseRevision,
		Actor:        actor,
	}

	// Build draft store constraint if provided.
	if req.Draft != nil {
		draft, err := s.draftToStoreConstraint(req.Draft, user)
		if err != nil {
			BadRequest(w, err.Error())
			return
		}
		if req.ConstraintID != "" {
			draft.ID = req.ConstraintID
		}
		previewReq.Draft = draft
	}

	// Generate preview.
	result, err := s.previewService.GeneratePreview(r.Context(), previewReq)
	if err != nil {
		s.handlePreviewError(w, err)
		return
	}

	writeJSON(w, http.StatusOK, result)
}

func (s *Server) getPreviewJob(w http.ResponseWriter, r *http.Request, jobID string) {
	if s.previewService == nil {
		InternalError(w)
		return
	}

	job, err := s.previewService.GetPreviewJob(r.Context(), jobID)
	if err != nil {
		NotFound(w, "Preview Job")
		return
	}

	writeJSON(w, http.StatusOK, job)
}

func (s *Server) getPreviewResult(w http.ResponseWriter, r *http.Request, jobID string) {
	if s.previewService == nil {
		InternalError(w)
		return
	}

	job, err := s.previewService.GetPreviewJob(r.Context(), jobID)
	if err != nil {
		NotFound(w, "Preview Job")
		return
	}

	if job.Status != JobStatusSucceeded {
		writeError(w, http.StatusConflict, ErrCodeConflict,
			fmt.Sprintf("preview job status is %s, not succeeded", job.Status), nil)
		return
	}

	writeJSON(w, http.StatusOK, job.Result)
}

// ---------------------------------------------------------------------------
// Create (preview-bound)
// ---------------------------------------------------------------------------

func (s *Server) createAccessConstraint(w http.ResponseWriter, r *http.Request, user UserIdentity) {
	if s.governanceService == nil {
		// Fall back behavior: governance not wired — reject mutations.
		writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable,
			"boundary governance service is not available", nil)
		return
	}

	var req accessConstraintCreateRequest
	if err := readJSONStrict(w, r, &req); err != nil {
		if apierr.IsMaxBytesError(err) {
			writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds maximum size", nil)
			return
		}
		BadRequest(w, "invalid request body: "+err.Error())
		return
	}

	// Preview token is required — no raw CRUD bypass.
	if req.PreviewToken == "" {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest,
			"previewToken is required; mutations must go through preview first", nil)
		return
	}

	// Validate required fields.
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		BadRequest(w, "name is required")
		return
	}

	// Purpose is required by the WP0 contract.
	req.Purpose = strings.TrimSpace(req.Purpose)
	if req.Purpose == "" {
		BadRequest(w, "purpose is required")
		return
	}

	// Validate subject.
	subject := SubjectSelector{
		Kind:          SubjectKind(req.Subject.Kind),
		PrincipalType: req.Subject.PrincipalType,
		PrincipalID:   req.Subject.PrincipalID,
		GroupID:       req.Subject.GroupID,
	}
	if err := subject.Validate(); err != nil {
		BadRequest(w, "invalid subject: "+err.Error())
		return
	}

	// Validate scope.
	scope := ConstraintScopeRef{
		Type: req.Scope.Type,
		ID:   req.Scope.ID,
	}
	if err := scope.Validate(); err != nil {
		BadRequest(w, "invalid scope: "+err.Error())
		return
	}

	// Validate maximum permissions.
	if len(req.MaximumPermissions) == 0 {
		BadRequest(w, "maximumPermissions must contain at least one permission")
		return
	}
	if err := validatePermissionIDs(req.MaximumPermissions); err != nil {
		BadRequest(w, err.Error())
		return
	}

	// Build store model.
	draft := &store.AccessConstraint{
		Name:               req.Name,
		Purpose:            req.Purpose,
		SubjectKind:        string(subject.Kind),
		ScopeType:          scope.Type,
		ScopeID:            scope.ID,
		MaximumPermissions: req.MaximumPermissions,
		CreatedBy:          user.ID(),
		UpdatedBy:          user.ID(),
	}

	// Set subject fields based on kind.
	switch subject.Kind {
	case SubjectKindPrincipal:
		draft.SubjectPrincipalType = &subject.PrincipalType
		draft.SubjectPrincipalID = &subject.PrincipalID
	case SubjectKindGroupClosure:
		draft.SubjectGroupID = &subject.GroupID
	}

	// Set time window (appliesWhen).
	if req.AppliesWhen != nil {
		draft.NotBefore, draft.ExpiresAt = req.AppliesWhen.utcWindow()
	}

	// Commit through governance service.
	actor := PrincipalContext{
		Kind: PrincipalKindUser,
		ID:   user.ID(),
	}

	commitRequest := CommitRequest{
		Operation:    "create",
		Draft:        draft,
		PreviewToken: req.PreviewToken,
		Actor:        actor,
		Credential:   user,
	}
	if requestID := logging.RequestIDFromContext(r.Context()); requestID != "" {
		commitRequest.AuditRequest = &auditevent.RequestRef{
			ID:      requestID,
			Method:  r.Method,
			Route:   "/api/v1/admin/access-constraints",
			Surface: "api",
			Client:  logging.RequestClientFromContext(r.Context()),
		}
	}
	result, err := s.governanceService.CommitBoundaryChange(r.Context(), commitRequest)
	if err != nil {
		s.handleGovernanceError(w, err)
		return
	}

	slog.Info("access constraint created via preview",
		"constraint_id", result.Constraint.ID,
		"name", result.Constraint.Name,
		"actor", user.Email(),
		"audit_id", result.AuditID,
	)

	detail := s.buildBoundaryDetail(r.Context(), result.Constraint, &actor)
	writeJSON(w, http.StatusCreated, mutationResponse{
		accessBoundaryDetail: detail,
		AuditID:              result.AuditID,
	})
}

// ---------------------------------------------------------------------------
// Update (preview-bound with If-Match)
// ---------------------------------------------------------------------------

func (s *Server) updateAccessConstraint(w http.ResponseWriter, r *http.Request, id string, user UserIdentity) {
	if s.governanceService == nil {
		writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable,
			"boundary governance service is not available", nil)
		return
	}

	// Require If-Match header for optimistic concurrency.
	ifMatch := r.Header.Get("If-Match")
	if ifMatch == "" {
		writeError(w, http.StatusPreconditionRequired, ErrCodeRevisionConflict,
			"If-Match header is required for updates", nil)
		return
	}
	expectedRevision, err := parseIfMatchRevision(ifMatch)
	if err != nil {
		BadRequest(w, "invalid If-Match header: "+err.Error())
		return
	}

	var req accessConstraintUpdateRequest
	if err := readJSONStrict(w, r, &req); err != nil {
		if apierr.IsMaxBytesError(err) {
			writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds maximum size", nil)
			return
		}
		BadRequest(w, "invalid request body: "+err.Error())
		return
	}

	// Preview token required.
	if req.PreviewToken == "" {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest,
			"previewToken is required; mutations must go through preview first", nil)
		return
	}

	// Check the constraint exists and is not recovery-disabled.
	existing, err := s.store.GetAccessConstraint(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Access Constraint")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}
	if existing.Disabled {
		writeError(w, http.StatusConflict, ErrCodeRecoveryDisabledImmutable,
			"constraint is recovery-disabled and cannot be modified", nil)
		return
	}

	// Validate fields.
	req.Name = strings.TrimSpace(req.Name)
	if req.Name == "" {
		BadRequest(w, "name is required")
		return
	}

	// Purpose is required by the WP0 contract.
	req.Purpose = strings.TrimSpace(req.Purpose)
	if req.Purpose == "" {
		BadRequest(w, "purpose is required")
		return
	}

	subject := SubjectSelector{
		Kind:          SubjectKind(req.Subject.Kind),
		PrincipalType: req.Subject.PrincipalType,
		PrincipalID:   req.Subject.PrincipalID,
		GroupID:       req.Subject.GroupID,
	}
	if err := subject.Validate(); err != nil {
		BadRequest(w, "invalid subject: "+err.Error())
		return
	}

	scope := ConstraintScopeRef{
		Type: req.Scope.Type,
		ID:   req.Scope.ID,
	}
	if err := scope.Validate(); err != nil {
		BadRequest(w, "invalid scope: "+err.Error())
		return
	}

	if len(req.MaximumPermissions) == 0 {
		BadRequest(w, "maximumPermissions must contain at least one permission")
		return
	}
	if err := validatePermissionIDs(req.MaximumPermissions); err != nil {
		BadRequest(w, err.Error())
		return
	}

	// Build full update draft.
	draft := &store.AccessConstraint{
		ID:                 id,
		Name:               req.Name,
		Purpose:            req.Purpose,
		SubjectKind:        string(subject.Kind),
		ScopeType:          scope.Type,
		ScopeID:            scope.ID,
		MaximumPermissions: req.MaximumPermissions,
		CreatedBy:          existing.CreatedBy,
		UpdatedBy:          user.ID(),
	}

	switch subject.Kind {
	case SubjectKindPrincipal:
		draft.SubjectPrincipalType = &subject.PrincipalType
		draft.SubjectPrincipalID = &subject.PrincipalID
	case SubjectKindGroupClosure:
		draft.SubjectGroupID = &subject.GroupID
	}

	if req.AppliesWhen != nil {
		draft.NotBefore, draft.ExpiresAt = req.AppliesWhen.utcWindow()
	}

	actor := PrincipalContext{
		Kind: PrincipalKindUser,
		ID:   user.ID(),
	}

	result, err := s.governanceService.CommitBoundaryChange(r.Context(), CommitRequest{
		Operation:    "update",
		Draft:        draft,
		ConstraintID: id,
		BaseRevision: expectedRevision,
		PreviewToken: req.PreviewToken,
		Actor:        actor,
		Credential:   user,
	})
	if err != nil {
		s.handleGovernanceError(w, err)
		return
	}

	slog.Info("access constraint updated via preview",
		"constraint_id", result.Constraint.ID,
		"name", result.Constraint.Name,
		"actor", user.Email(),
		"audit_id", result.AuditID,
	)

	detail := s.buildBoundaryDetail(r.Context(), result.Constraint, &actor)
	w.Header().Set("ETag", fmt.Sprintf(`"%s"`, strconv.FormatInt(result.Constraint.Revision, 10)))
	writeJSON(w, http.StatusOK, mutationResponse{
		accessBoundaryDetail: detail,
		AuditID:              result.AuditID,
	})
}

// ---------------------------------------------------------------------------
// Delete (preview-bound)
// ---------------------------------------------------------------------------

func (s *Server) deleteAccessConstraint(w http.ResponseWriter, r *http.Request, id string, user UserIdentity) {
	if s.governanceService == nil {
		writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable,
			"boundary governance service is not available", nil)
		return
	}

	// Deleting a boundary relaxes it, which needs an interactive session:
	// a user access token is refused before the preview token is used.
	if !sessionCredentialAllowed(r.Context()) {
		writeSessionOnlyDenial(w, ErrCodeForbidden,
			fmt.Sprintf("access constraint deletion requires an interactive session; credential kind %q is not allowed",
				GetCredentialContextFromContext(r.Context()).Kind),
			authzop.ReasonGovernancePending)
		return
	}

	// Accept preview token ONLY from request body (JSON) or
	// X-Preview-Token header. Never from query parameters — tokens are
	// HMAC credentials and must not appear in URLs.
	var previewToken string

	// Try reading from body first (when a body is present, including chunked).
	if r.Body != nil && (r.Header.Get("Content-Type") == "application/json" || r.ContentLength != 0) {
		var req accessConstraintDeleteRequest
		if err := readJSONStrict(w, r, &req); err == nil {
			previewToken = req.PreviewToken
		}
	}

	// Fall back to X-Preview-Token header.
	if previewToken == "" {
		previewToken = r.Header.Get("X-Preview-Token")
	}

	if previewToken == "" {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest,
			"previewToken is required; provide via request body or X-Preview-Token header", nil)
		return
	}

	// This pre-fetch checks the Disabled flag before calling
	// CommitBoundaryChange. The governance service will re-fetch internally,
	// but we need the early check to return the correct error code for
	// recovery-disabled constraints without consuming the preview token.
	existing, err := s.store.GetAccessConstraint(r.Context(), id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Access Constraint")
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}
	if existing.Disabled {
		writeError(w, http.StatusConflict, ErrCodeRecoveryDisabledImmutable,
			"constraint is recovery-disabled and cannot be deleted", nil)
		return
	}

	actor := PrincipalContext{
		Kind: PrincipalKindUser,
		ID:   user.ID(),
	}

	commitRequest := CommitRequest{
		Operation:    "delete",
		ConstraintID: id,
		BaseRevision: existing.Revision,
		PreviewToken: previewToken,
		Actor:        actor,
		Credential:   user,
	}
	if requestID := logging.RequestIDFromContext(r.Context()); requestID != "" {
		commitRequest.AuditRequest = &auditevent.RequestRef{
			ID:      requestID,
			Method:  r.Method,
			Route:   "/api/v1/admin/access-constraints/{id}",
			Surface: "api",
			Client:  logging.RequestClientFromContext(r.Context()),
		}
	}
	result, err := s.governanceService.CommitBoundaryChange(r.Context(), commitRequest)
	if err != nil {
		s.handleGovernanceError(w, err)
		return
	}

	slog.Info("access constraint deleted via preview",
		"constraint_id", id,
		"name", existing.Name,
		"actor", user.Email(),
		"audit_id", result.AuditID,
	)

	writeJSON(w, http.StatusOK, deleteResponse{
		AuditID: result.AuditID,
	})
}

// ---------------------------------------------------------------------------
// Authorization helpers
// ---------------------------------------------------------------------------

// requireConstraintAdminPermission checks that the authenticated user has
// the specified constraint administration permission.
func (s *Server) requireConstraintAdminPermission(w http.ResponseWriter, r *http.Request, permission string, action string) (UserIdentity, bool) {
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
		Resource:   hubScopedResource("access_constraint", "hub"),
		Action:     Action(action),
		Permission: permission,
	})
	if !decision.Allowed {
		Forbidden(w)
		return nil, false
	}
	return user, true
}

// ---------------------------------------------------------------------------
// Blast-radius preview (legacy — retained for affected-principals subresource)
// ---------------------------------------------------------------------------

// maxPreviewMembers caps group_closure expansion to avoid expensive queries.
const maxPreviewMembers = 50

// buildConstraintPreview builds a preview of the constraint's blast radius,
// including per-principal permission deltas.
func (s *Server) buildConstraintPreview(r *http.Request, sc *store.AccessConstraint) *ConstraintPreview {
	ctx := r.Context()

	maxPerms := make(map[string]struct{}, len(sc.MaximumPermissions))
	for _, p := range sc.MaximumPermissions {
		maxPerms[p] = struct{}{}
	}

	// Find permissions that would be restricted (permissions NOT in the
	// maximum set).
	var restricted []string
	for _, p := range permissions.Registry {
		if _, ok := maxPerms[p.ID]; !ok {
			restricted = append(restricted, p.ID)
		}
	}

	preview := &ConstraintPreview{
		ConstraintID:          sc.ID,
		ConstraintName:        sc.Name,
		RestrictedPermissions: restricted,
	}

	// Resolve affected principals and compute per-principal permission deltas.
	switch sc.SubjectKind {
	case store.ConstraintSubjectPrincipal:
		if sc.SubjectPrincipalType != nil && sc.SubjectPrincipalID != nil {
			ap := s.buildAffectedPrincipal(ctx, *sc.SubjectPrincipalType, *sc.SubjectPrincipalID,
				sc.ScopeType, sc.ScopeID, maxPerms)
			preview.AffectedPrincipals = []AffectedPrincipal{ap}
		}

	case store.ConstraintSubjectGroupClosure:
		if sc.SubjectGroupID != nil {
			// Include the group entity itself.
			groupDisplayName := s.resolveGroupMemberDisplayName(ctx, "group", *sc.SubjectGroupID)
			groupEntry := AffectedPrincipal{
				PrincipalType: "group",
				PrincipalID:   *sc.SubjectGroupID,
				DisplayName:   groupDisplayName + " (group closure)",
			}
			preview.AffectedPrincipals = []AffectedPrincipal{groupEntry}

			// Expand group members and compute per-member deltas.
			members, err := s.store.GetGroupMembers(ctx, *sc.SubjectGroupID)
			if err != nil {
				slog.Warn("preview: failed to get group members",
					"groupID", *sc.SubjectGroupID, "error", err)
				break
			}

			count := 0
			for _, m := range members {
				if m.MemberType != store.GroupMemberTypeUser {
					continue
				}
				if count >= maxPreviewMembers {
					preview.Truncated = true
					break
				}
				ap := s.buildAffectedPrincipal(ctx, m.MemberType, m.MemberID,
					sc.ScopeType, sc.ScopeID, maxPerms)
				preview.AffectedPrincipals = append(preview.AffectedPrincipals, ap)
				count++
			}
		}

	case store.ConstraintSubjectAllPrincipals:
		preview.AffectedPrincipals = []AffectedPrincipal{
			{
				PrincipalType: "all",
				PrincipalID:   "*",
				DisplayName:   "All principals",
			},
		}
		preview.Truncated = true
	}

	return preview
}

// buildAffectedPrincipal resolves a single principal's effective permissions
// at the given scope and computes the permission delta against the constraint.
func (s *Server) buildAffectedPrincipal(
	ctx context.Context,
	principalType, principalID string,
	scopeType, scopeID string,
	maxPerms map[string]struct{},
) AffectedPrincipal {
	displayName := s.resolveGroupMemberDisplayName(ctx, principalType, principalID)
	ap := AffectedPrincipal{
		PrincipalType: principalType,
		PrincipalID:   principalID,
		DisplayName:   displayName,
	}

	// Resolve effective permissions via the authz service.
	if s.authzService == nil {
		return ap
	}

	currentPerms, err := s.authzService.GetEffectivePermissions(ctx, principalType, principalID, scopeType, scopeID)
	if err != nil {
		slog.Warn("preview: failed to resolve effective permissions",
			"principalType", principalType, "principalID", principalID, "error", err)
		return ap
	}

	ap.CurrentPermissions = currentPerms

	// Compute proposed (intersection with constraint) and removed (set difference).
	var proposed, removed []string
	for _, p := range currentPerms {
		if _, ok := maxPerms[p]; ok {
			proposed = append(proposed, p)
		} else {
			removed = append(removed, p)
		}
	}
	ap.ProposedPermissions = proposed
	ap.RemovedPermissions = removed

	return ap
}

// ---------------------------------------------------------------------------
// Response builders
// ---------------------------------------------------------------------------

// buildBoundarySummary converts a store constraint into an API summary response.
// Response shape conforms to the frozen WP0 contract (type-shapes.ts §8).
func (s *Server) buildBoundarySummary(ctx context.Context, sc *store.AccessConstraint, actor *PrincipalContext) accessBoundarySummary {
	hc := storeToHubAccessConstraint(sc)

	// Resolve subject display name.
	subjectDisplayName := s.resolveSubjectDisplayName(ctx, sc)

	// Resolve scope display name.
	scopeDisplayName := s.resolveScopeDisplayName(ctx, sc.ScopeType, sc.ScopeID)

	// Compute status.
	status := computeConstraintStatus(sc, hc)

	// Compute health (WP0 shape).
	health := computeWPHealth(hc)

	// Build subject display (WP0 ConstraintSubjectDisplay shape).
	subjectDisp := buildSubjectDisplay(sc, subjectDisplayName)

	// Build scope display (WP0 ConstraintScopeDisplay shape).
	scopeDisp := buildScopeDisplay(sc, scopeDisplayName)

	// createdBy/updatedBy as PrincipalRef objects.
	createdByRef := s.resolvePrincipalRef(ctx, sc.CreatedBy)
	updatedByRef := s.resolvePrincipalRef(ctx, sc.UpdatedBy)

	summary := accessBoundarySummary{
		ID:                     sc.ID,
		Name:                   sc.Name,
		Purpose:                sc.Purpose,
		Subject:                resolvedSubjectFromStore(sc),
		SubjectDisplay:         subjectDisp,
		Scope:                  resolvedScopeFromStore(sc),
		ScopeDisplay:           scopeDisp,
		MaxPermissionCount:     len(sc.MaximumPermissions),
		AffectedPrincipalCnt:   0, // Populated from cached count; TODO: compute from preview cache.
		AffectedPrincipalExact: false,
		Status:                 status,
		Risk:                   []string{}, // Empty array; risk assessment not yet implemented.
		Health:                 health,
		AppliesWhen: appliesWhenResponse{
			NotBefore: sc.NotBefore,
			ExpiresAt: sc.ExpiresAt,
		},
		Revision:  strconv.FormatInt(sc.Revision, 10),
		CreatedBy: createdByRef,
		CreatedAt: sc.CreatedAt,
		UpdatedBy: updatedByRef,
		UpdatedAt: sc.UpdatedAt,
	}

	// Compute capabilities if actor is available (WP0 actions array).
	// Default to empty actions array so _capabilities is always present (WP0 contract).
	summary.Capabilities = &wpCapabilities{Actions: []string{}}
	if actor != nil && s.capabilitiesService != nil {
		caps, err := s.capabilitiesService.ComputeResourceCapabilities(ctx, *actor, sc.ID)
		if err == nil {
			summary.Capabilities = toWPCapabilities(caps)
		}
	}

	return summary
}

// buildBoundaryDetail converts a store constraint into a detailed API response.
func (s *Server) buildBoundaryDetail(ctx context.Context, sc *store.AccessConstraint, actor *PrincipalContext) accessBoundaryDetail {
	summary := s.buildBoundarySummary(ctx, sc, actor)
	detail := accessBoundaryDetail{
		accessBoundarySummary: summary,
	}

	// MaximumPermissions lives on detail only (WP0 contract: summary has count only).
	detail.MaximumPermissions = resolvePermissionDisplayNames(sc.MaximumPermissions)

	// Add provenance links.
	detail.Provenance = &provenanceLinks{
		AuditURL: fmt.Sprintf("/api/v1/admin/access-constraints/%s/audit", sc.ID),
	}

	return detail
}

// ---------------------------------------------------------------------------
// Resolution helpers
// ---------------------------------------------------------------------------

func (s *Server) resolveSubjectDisplayName(ctx context.Context, sc *store.AccessConstraint) string {
	switch sc.SubjectKind {
	case store.ConstraintSubjectPrincipal:
		if sc.SubjectPrincipalType != nil && sc.SubjectPrincipalID != nil {
			return s.resolveGroupMemberDisplayName(ctx, *sc.SubjectPrincipalType, *sc.SubjectPrincipalID)
		}
	case store.ConstraintSubjectGroupClosure:
		if sc.SubjectGroupID != nil {
			return s.resolveGroupMemberDisplayName(ctx, "group", *sc.SubjectGroupID)
		}
	case store.ConstraintSubjectAllPrincipals:
		return "All principals"
	}
	return ""
}

func (s *Server) resolveScopeDisplayName(ctx context.Context, scopeType, scopeID string) string {
	if scopeType == ScopeTypeSystem {
		return "System"
	}
	if scopeType == ScopeTypeProject && scopeID != "" {
		p, err := s.store.GetProject(ctx, scopeID)
		if err == nil && p != nil {
			return p.Name
		}
		return scopeID
	}
	return ""
}

func resolvedSubjectFromStore(sc *store.AccessConstraint) resolvedSubject {
	rs := resolvedSubject{
		Kind: sc.SubjectKind,
	}
	if sc.SubjectPrincipalType != nil {
		rs.PrincipalType = *sc.SubjectPrincipalType
	}
	if sc.SubjectPrincipalID != nil {
		rs.PrincipalID = *sc.SubjectPrincipalID
	}
	if sc.SubjectGroupID != nil {
		rs.GroupID = *sc.SubjectGroupID
	}
	return rs
}

func resolvedScopeFromStore(sc *store.AccessConstraint) resolvedScope {
	rs := resolvedScope{Type: sc.ScopeType}
	if sc.ScopeType == ScopeTypeProject {
		rs.ProjectID = sc.ScopeID
	}
	return rs
}

// buildSubjectDisplay creates the WP0 ConstraintSubjectDisplay shape.
func buildSubjectDisplay(sc *store.AccessConstraint, displayName string) subjectDisplayResp {
	d := subjectDisplayResp{
		Kind:     sc.SubjectKind,
		Label:    displayName,
		Resolved: displayName != "",
	}
	switch sc.SubjectKind {
	case store.ConstraintSubjectPrincipal:
		if sc.SubjectPrincipalType != nil {
			d.PrincipalType = *sc.SubjectPrincipalType
		}
		d.PrincipalName = displayName
	case store.ConstraintSubjectGroupClosure:
		d.GroupName = displayName
	case store.ConstraintSubjectAllPrincipals:
		d.Resolved = true
	}
	return d
}

// buildScopeDisplay creates the WP0 ConstraintScopeDisplay shape.
func buildScopeDisplay(sc *store.AccessConstraint, displayName string) scopeDisplayResp {
	d := scopeDisplayResp{
		Type:     sc.ScopeType,
		Label:    displayName,
		Resolved: displayName != "",
	}
	if sc.ScopeType == ScopeTypeProject && displayName != "" && displayName != sc.ScopeID {
		d.ProjectName = &displayName
	}
	return d
}

// resolvePrincipalRef resolves a bare user ID to a PrincipalRef.
// Falls back to showing the ID as display name if unresolvable.
func (s *Server) resolvePrincipalRef(_ context.Context, userID string) *principalRef {
	if userID == "" {
		return nil
	}
	// Default: use ID as display name. A full resolution would look up
	// the user from the store, but we use the ID as the fallback to avoid
	// extra queries on every list/detail call.
	return &principalRef{
		Type:        "user",
		ID:          userID,
		DisplayName: userID,
	}
}

// Uses cached lookup map instead of rebuilding per call.
func resolvePermissionDisplayNames(ids []string) []resolvedPermission {
	lookup := getPermissionDisplayNameLookup()
	result := make([]resolvedPermission, len(ids))
	for i, id := range ids {
		result[i] = resolvedPermission{
			ID:          id,
			DisplayName: lookup[id],
		}
	}
	return result
}

func computeConstraintStatus(sc *store.AccessConstraint, hc *AccessConstraint) string {
	if sc.Disabled {
		return "recovery_disabled"
	}
	now := time.Now()
	if sc.NotBefore != nil && now.Before(*sc.NotBefore) {
		return "scheduled"
	}
	if sc.ExpiresAt != nil && !now.Before(*sc.ExpiresAt) {
		return "expired"
	}
	return "active"
}

// computeWPHealth converts the internal health to the WP0 ResolutionHealth shape.
func computeWPHealth(hc *AccessConstraint) wpResolutionHealth {
	if hc == nil || hc.Degraded {
		return wpResolutionHealth{
			State: "degraded",
			UnresolvedReferences: []unresolvedReference{
				{
					Field:         "stored_data",
					ReferenceType: "unknown",
					ReferenceID:   "",
					Reason:        "resolution_failed",
				},
			},
		}
	}
	return wpResolutionHealth{
		State:                "healthy",
		UnresolvedReferences: []unresolvedReference{},
	}
}

// ---------------------------------------------------------------------------
// Error handling
// ---------------------------------------------------------------------------

// handleGovernanceError maps governance errors to HTTP responses.
func (s *Server) handleGovernanceError(w http.ResponseWriter, err error) {
	if errors.Is(err, accessconstraint.ErrTokenRelaxationSessionOnly) {
		writeSessionOnlyDenial(w, ErrCodeForbidden, err.Error(), authzop.ReasonGovernancePending)
		return
	}
	var govErr *GovernanceError
	if errors.As(err, &govErr) {
		statusCode := governanceErrorStatus(govErr.Code)
		writeError(w, statusCode, govErr.Code, govErr.Message, govErr.Details)
		return
	}

	var tokenErr *TokenValidationError
	if errors.As(err, &tokenErr) {
		statusCode := tokenErrorStatus(tokenErr.Code)
		writeError(w, statusCode, tokenErr.Code, tokenErr.Message, nil)
		return
	}

	// Check for store-level errors.
	if errors.Is(err, store.ErrRevisionConflict) {
		writeError(w, http.StatusConflict, ErrCodeRevisionConflict,
			"constraint was modified by another operation", nil)
		return
	}
	if errors.Is(err, store.ErrNotFound) {
		NotFound(w, "Access Constraint")
		return
	}

	slog.Error("governance commit failed", "error", err)
	InternalError(w)
}

// handlePreviewError maps preview errors to HTTP responses.
func (s *Server) handlePreviewError(w http.ResponseWriter, err error) {
	var tokenErr *TokenValidationError
	if errors.As(err, &tokenErr) {
		statusCode := tokenErrorStatus(tokenErr.Code)
		writeError(w, statusCode, tokenErr.Code, tokenErr.Message, nil)
		return
	}

	if errors.Is(err, store.ErrNotFound) {
		writeError(w, http.StatusUnprocessableEntity, ErrCodeResolutionFailed,
			"referenced constraint not found: "+err.Error(), nil)
		return
	}

	slog.Error("preview generation failed", "error", err)
	writeError(w, http.StatusUnprocessableEntity, ErrCodeResolutionFailed,
		"preview generation failed: "+err.Error(), nil)
}

// governanceErrorStatus maps governance error codes to HTTP status codes.
func governanceErrorStatus(code string) int {
	switch code {
	case ErrCodeConstraintAdminLockout:
		return http.StatusConflict
	case ErrCodeStaleAuthorizationPreview:
		return http.StatusConflict
	case ErrCodePreviewIncomplete:
		return http.StatusConflict
	case ErrCodeInsufficientRelaxationAuthority:
		return http.StatusForbidden
	case ErrCodeMutationPermissionLost:
		return http.StatusForbidden
	case ErrCodeRevisionConflict:
		return http.StatusConflict
	case ErrCodeRecoveryDisabledImmutable:
		return http.StatusConflict
	case ErrCodeInvalidRequest:
		return http.StatusBadRequest
	case ErrCodePreviewTokenExpired, ErrCodePreviewTokenReplay,
		ErrCodePreviewActorMismatch, ErrCodePreviewOperationMismatch,
		ErrCodePreviewConstraintMismatch, ErrCodePreviewDraftModified,
		ErrCodePreviewRevisionMismatch, ErrCodePreviewStateMismatch,
		ErrCodePreviewTokenInvalid:
		// A preview-token refusal carried by a governance error answers
		// the same status as on the token error path.
		return tokenErrorStatus(code)
	default:
		return http.StatusInternalServerError
	}
}

// tokenErrorStatus maps token validation error codes to HTTP status codes.
func tokenErrorStatus(code string) int {
	switch code {
	case ErrCodePreviewTokenExpired:
		return http.StatusConflict
	case ErrCodePreviewTokenReplay:
		return http.StatusConflict
	case ErrCodePreviewActorMismatch:
		return http.StatusForbidden
	case ErrCodePreviewOperationMismatch:
		return http.StatusBadRequest
	case ErrCodePreviewConstraintMismatch:
		return http.StatusBadRequest
	case ErrCodePreviewDraftModified:
		return http.StatusConflict
	case ErrCodePreviewRevisionMismatch:
		return http.StatusConflict
	case ErrCodePreviewStateMismatch:
		return http.StatusConflict
	case ErrCodePreviewIncomplete:
		return http.StatusConflict
	case ErrCodePreviewTokenInvalid:
		return http.StatusBadRequest
	default:
		return http.StatusBadRequest
	}
}

// ---------------------------------------------------------------------------
// Helper functions
// ---------------------------------------------------------------------------

// actorFromRequest extracts a PrincipalContext from the request identity.
func (s *Server) actorFromRequest(r *http.Request) *PrincipalContext {
	identity := GetIdentityFromContext(r.Context())
	if identity == nil {
		return nil
	}
	user, ok := identity.(UserIdentity)
	if !ok {
		return nil
	}
	actor := PrincipalContext{
		Kind: PrincipalKindUser,
		ID:   user.ID(),
	}
	return &actor
}

// draftToStoreConstraint converts a preview draft request into a store constraint.
func (s *Server) draftToStoreConstraint(draft *previewDraftRequest, user UserIdentity) (*store.AccessConstraint, error) {
	name := strings.TrimSpace(draft.Name)
	if name == "" {
		return nil, fmt.Errorf("name is required")
	}

	subject := SubjectSelector{
		Kind:          SubjectKind(draft.Subject.Kind),
		PrincipalType: draft.Subject.PrincipalType,
		PrincipalID:   draft.Subject.PrincipalID,
		GroupID:       draft.Subject.GroupID,
	}
	if err := subject.Validate(); err != nil {
		return nil, fmt.Errorf("invalid subject: %w", err)
	}

	scope := ConstraintScopeRef{
		Type: draft.Scope.Type,
		ID:   draft.Scope.ID,
	}
	if err := scope.Validate(); err != nil {
		return nil, fmt.Errorf("invalid scope: %w", err)
	}

	if len(draft.MaximumPermissions) == 0 {
		return nil, fmt.Errorf("maximumPermissions must contain at least one permission")
	}
	if err := validatePermissionIDs(draft.MaximumPermissions); err != nil {
		return nil, err
	}

	sc := &store.AccessConstraint{
		Name:               name,
		Purpose:            draft.Purpose,
		SubjectKind:        string(subject.Kind),
		ScopeType:          scope.Type,
		ScopeID:            scope.ID,
		MaximumPermissions: draft.MaximumPermissions,
		CreatedBy:          user.ID(),
		UpdatedBy:          user.ID(),
	}

	switch subject.Kind {
	case SubjectKindPrincipal:
		sc.SubjectPrincipalType = &subject.PrincipalType
		sc.SubjectPrincipalID = &subject.PrincipalID
	case SubjectKindGroupClosure:
		sc.SubjectGroupID = &subject.GroupID
	}

	if draft.AppliesWhen != nil {
		sc.NotBefore, sc.ExpiresAt = draft.AppliesWhen.utcWindow()
	}

	return sc, nil
}

// parseIfMatchRevision parses the If-Match header value as a revision number.
// Accepts formats: "42", `"42"` (quoted).
func parseIfMatchRevision(ifMatch string) (int64, error) {
	// Strip quotes.
	v := strings.Trim(ifMatch, `"`)
	v = strings.TrimSpace(v)
	if v == "" || v == "*" {
		return 0, fmt.Errorf("revision number required")
	}
	rev, err := strconv.ParseInt(v, 10, 64)
	if err != nil {
		return 0, fmt.Errorf("invalid revision number: %w", err)
	}
	if rev <= 0 {
		return 0, fmt.Errorf("revision must be a positive integer")
	}
	return rev, nil
}

// parseIntOr parses a string as an integer, returning a default on failure.
func parseIntOr(s string, defaultVal int) int {
	if s == "" {
		return defaultVal
	}
	v, err := strconv.Atoi(s)
	if err != nil {
		return defaultVal
	}
	return v
}

// readJSONStrict, which uses json.NewDecoder.DisallowUnknownFields(), is
// the primary decode path for all mutation and preview endpoints.

// ---------------------------------------------------------------------------
// Server field extensions (boundary service wiring)
// ---------------------------------------------------------------------------

// previewService provides access to the preview engine.
// Set via initBoundaryServices().
// Field declared here to document the handlers' dependency; the actual field lives
// on Server.

// governanceService provides access to the governance service.
// Set via initBoundaryServices().

// capabilitiesService provides access to the capabilities service.
// Set via initBoundaryServices().

// sharedAuditLogSink returns the structured-log audit sink over the server's
// shared asynchronous audit writer (s.auditWriter, built by
// initDecisionAuditLog). Records through it are async and best-effort, not
// persisted records: queue-full, oversize and closed-writer rejections are
// counted, and the writer bypasses the process-wide level filter so raising
// SCION_LOG_LEVEL above info does not drop audit events. It is not gated by
// the decision-audit experiment, which applies only to decision records. Nil
// when the writer was not initialized.
func (s *Server) sharedAuditLogSink() auditevent.Sink {
	if s.auditWriter == nil || s.decisionAuditLogger == nil || s.decisionAuditLogger.sink == nil {
		return nil
	}
	return s.decisionAuditLogger.sink
}

// initBoundaryServices initializes the preview, governance and
// capabilities services on the Server.
// Called during server startup after authzService is available.
func (s *Server) initBoundaryServices() {
	if s.authzService == nil {
		return
	}
	logger := slog.Default()

	perms := newAccessConstraintPermissionSource(s.authzService)
	s.previewService = NewPreviewService(s.store, perms, logger)
	s.capabilitiesService = NewCapabilitiesService(s.store, perms, logger)

	eventBus := NewInvalidationEventBus(logger)

	gs := NewGovernanceService(s.store, s.previewService, perms, logger)
	gs.SetDeleteAuditSink(s.sharedAuditLogSink())
	gs.SetEventBus(eventBus)
	s.governanceService = gs

	// A committed boundary or binding change can narrow what a principal
	// may do: re-check open conduit user streams on every node.
	eventBus.Subscribe("conduit-stream-authz", nil, func(InvalidationEvent) {
		s.publishConduitAuthzChanged(conduitAuthzMatch{})
	}, true)
}

// WarnStoredAccessConstraintsExperimentOff logs a startup warning when one or
// more access constraints are stored in the database while the
// hub.access_constraints experiment is off. Stored constraints remain
// unconditionally enforced regardless of the flag, so admins need to know to
// enable the experiment to view or manage them.
func (s *Server) WarnStoredAccessConstraintsExperimentOff(ctx context.Context) {
	if s == nil || s.store == nil || s.experimentEnabled(experiments.AccessConstraints) {
		return
	}
	count, err := s.store.CountAccessConstraints(ctx)
	if err != nil {
		slog.Warn("failed to check stored access constraints at startup while experiment is off",
			"experiment", experiments.AccessConstraints,
			"error", err)
		return
	}
	if count > 0 {
		slog.Warn("access constraints are stored and any active ones remain enforced while experiment hub.access_constraints is off — enable hub.access_constraints to view or manage them",
			"count", count,
			"experiment", experiments.AccessConstraints)
	}
}
