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

package voice

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"mime"
	"net/http"
	"strings"
	"time"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/authctx"
	"github.com/GoogleCloudPlatform/scion/pkg/voicememory"
)

const (
	maxVoiceMemoryBodyBytes = 16 * 1024

	// VoiceMemoryAccessActive indicates the entry's scope and ref are currently
	// authorized for the owner.
	VoiceMemoryAccessActive = "active"
	// VoiceMemoryAccessInaccessible indicates the entry's project or ref target
	// is no longer authorized or no longer exists; labels are redacted.
	VoiceMemoryAccessInaccessible = "inaccessible"

	unavailableProjectLabel = "Unavailable project"
	unavailableTargetLabel  = "Unavailable target"
)

// ProposalVerifyRequest carries the parameters for verifying a voice-initiated
// memory save proposal on POST /api/v1/voice/memory.
type ProposalVerifyRequest struct {
	OwnerUserID           string
	ProposalID            string
	ProposalMemoryVersion *int64
	CurrentMemoryVersion  int64
	Paused                bool
}

// ProposalVerifyOutcome classifies the result of verifying a proposal_id.
type ProposalVerifyOutcome int

const (
	// ProposalInvalidated indicates the proposal is missing (including cross-Hub
	// requests where this Hub does not hold the proposal), canceled, superseded,
	// expired, already saved, or bound to a stale memory_version.
	ProposalInvalidated ProposalVerifyOutcome = iota
	// ProposalValid indicates the proposal was verified and consumed.
	ProposalValid
	// ProposalPaused indicates memory is paused for this owner.
	ProposalPaused
)

// ProposalVerifier is the injectable seam used by POST /api/v1/voice/memory to
// atomically reserve voice-initiated proposals before assigning
// source_kind="voice_confirmed". BeginSave transitions pending -> saving so
// concurrent requests with the same proposal_id cannot both commit; MarkSaved
// finalizes saving -> saved strictly after 201 Created; ReleaseSave reverts
// saving -> pending on retryable at-limit/replace failures (only if the
// proposal was not canceled/superseded/paused/expired while saving).
type ProposalVerifier interface {
	BeginSave(ctx context.Context, req ProposalVerifyRequest) ProposalVerifyOutcome
	MarkSaved(ctx context.Context, ownerUserID, proposalID string)
	ReleaseSave(ctx context.Context, ownerUserID, proposalID string)
}

// MemoryAuditEvent carries strictly content-free structured audit metadata for
// a voice memory HTTP mutation.
type MemoryAuditEvent struct {
	Action        string
	OwnerUserID   string
	TargetID      string
	Scope         string
	Kind          string
	Revision      int64
	MemoryVersion int64
	DeletedCount  int
	Paused        *bool
	Outcome       string
}

// MemoryHandlerDeps bridges Hub store, experiment gating, human-only admission,
// live project/agent authorization, proposal verification, structured audit
// emission, and event publication into pkg/hub/voice without importing pkg/hub.
type MemoryHandlerDeps interface {
	Store() MemoryStore
	MemoryExperimentEnabled() bool
	AdmitUserRequest(r *http.Request) AdmitResult
	CheckOrigin(r *http.Request) bool
	RejectTestAdminWrite(w http.ResponseWriter, r *http.Request) bool
	AuditActor(r *http.Request, ownerUserID string) voicememory.AuditActor
	CheckProjectRead(ctx context.Context, r *http.Request, projectID string) (allowed bool, label string)
	CheckAgentRead(ctx context.Context, r *http.Request, agentID string) (allowed bool, label string)
	ProposalVerifier() ProposalVerifier
	PublishMemoryChanged(ctx context.Context, ownerUserID string, memoryVersion int64, reason string)
	EmitAuditEvent(r *http.Request, evt MemoryAuditEvent)
	Now() time.Time
}

// MemoryEntryDTO is the JSON representation of a Voice Mode memory entry.
// When AccessStatus is "inaccessible", ProjectLabel and RefLabel are redacted
// to "Unavailable project" / "Unavailable target".
type MemoryEntryDTO struct {
	ID           string `json:"id"`
	Scope        string `json:"scope"`
	ProjectID    string `json:"project_id,omitempty"`
	ProjectLabel string `json:"project_label,omitempty"`
	ScopeLabel   string `json:"scope_label"`
	Kind         string `json:"kind"`
	Key          string `json:"key"`
	Value        string `json:"value"`
	DisplayText  string `json:"display_text"`
	RefKind      string `json:"ref_kind"`
	RefID        string `json:"ref_id,omitempty"`
	RefLabel     string `json:"ref_label,omitempty"`
	SourceKind   string `json:"source_kind"`
	Pinned       bool   `json:"pinned"`
	ExpiresAt    string `json:"expires_at,omitempty"`
	Revision     int64  `json:"revision"`
	AccessStatus string `json:"access_status"`
	CreatedAt    string `json:"created_at"`
	UpdatedAt    string `json:"updated_at"`
}

// MemoryListResponse is returned by GET /api/v1/voice/memory.
type MemoryListResponse struct {
	MemoryVersion int64            `json:"memory_version"`
	Paused        bool             `json:"paused"`
	PausedAt      string           `json:"paused_at,omitempty"`
	Limit         int              `json:"limit"`
	StartupLimit  int              `json:"startup_limit"`
	Entries       []MemoryEntryDTO `json:"entries"`
}

// MemoryMutationResponse is returned by POST /api/v1/voice/memory and
// PATCH /api/v1/voice/memory/{id}.
type MemoryMutationResponse struct {
	Entry         MemoryEntryDTO `json:"entry"`
	MemoryVersion int64          `json:"memory_version"`
}

// MemoryDeleteResponse is returned by DELETE /api/v1/voice/memory/{id}.
type MemoryDeleteResponse struct {
	DeletedID     string `json:"deleted_id"`
	MemoryVersion int64  `json:"memory_version"`
}

// MemoryClearResponse is returned by POST /api/v1/voice/memory/clear.
type MemoryClearResponse struct {
	DeletedCount  int   `json:"deleted_count"`
	MemoryVersion int64 `json:"memory_version"`
}

// MemoryPauseResponse is returned by PUT /api/v1/voice/memory/pause.
type MemoryPauseResponse struct {
	Paused        bool   `json:"paused"`
	PausedAt      string `json:"paused_at,omitempty"`
	MemoryVersion int64  `json:"memory_version"`
}

type createVoiceMemoryRequest struct {
	Kind                  string  `json:"kind"`
	Key                   string  `json:"key"`
	Value                 string  `json:"value"`
	DisplayText           string  `json:"display_text"`
	Scope                 string  `json:"scope"`
	ProjectID             string  `json:"project_id,omitempty"`
	RefKind               string  `json:"ref_kind,omitempty"`
	RefID                 string  `json:"ref_id,omitempty"`
	SourceKind            *string `json:"source_kind,omitempty"`
	Pinned                bool    `json:"pinned,omitempty"`
	ExpiresAt             *string `json:"expires_at,omitempty"`
	ProposalID            string  `json:"proposal_id,omitempty"`
	ProposalMemoryVersion *int64  `json:"proposal_memory_version,omitempty"`
	ReplaceEntryID        string  `json:"replace_entry_id,omitempty"`
	ReplaceRevision       *int64  `json:"replace_revision,omitempty"`
}

type updateVoiceMemoryRequest struct {
	ExpectedRevision int64   `json:"expected_revision"`
	Key              *string `json:"key,omitempty"`
	Value            *string `json:"value,omitempty"`
	DisplayText      *string `json:"display_text,omitempty"`
	Scope            *string `json:"scope,omitempty"`
	ProjectID        *string `json:"project_id,omitempty"`
	RefKind          *string `json:"ref_kind,omitempty"`
	RefID            *string `json:"ref_id,omitempty"`
	SourceKind       *string `json:"source_kind,omitempty"`
	Pinned           *bool   `json:"pinned,omitempty"`
	ExpiresAt        *string `json:"expires_at,omitempty"`
	ClearExpiresAt   bool    `json:"clear_expires_at,omitempty"`
}

type clearVoiceMemoryRequest struct {
	Confirm bool `json:"confirm"`
}

type pauseVoiceMemoryRequest struct {
	Paused *bool `json:"paused"`
}

// MemoryHandler serves the 6 /api/v1/voice/memory* REST endpoints.
type MemoryHandler struct {
	deps MemoryHandlerDeps
}

// NewMemoryHandler constructs a MemoryHandler.
func NewMemoryHandler(deps MemoryHandlerDeps) *MemoryHandler {
	return &MemoryHandler{deps: deps}
}

func (h *MemoryHandler) now() time.Time {
	if h.deps != nil {
		if t := h.deps.Now(); !t.IsZero() {
			return t.UTC().Truncate(time.Microsecond)
		}
	}
	return time.Now().UTC().Truncate(time.Microsecond)
}

func (h *MemoryHandler) gateRequest(w http.ResponseWriter, r *http.Request, isWrite, requireJSONBody bool) (string, bool) {
	if h.deps == nil || !h.deps.MemoryExperimentEnabled() {
		writeJSONError(w, http.StatusNotFound, "experiment_disabled", "voice memory is not enabled")
		return "", false
	}
	admit := h.deps.AdmitUserRequest(r)
	if admit.Status != http.StatusOK {
		status := admit.Status
		if status == 0 {
			status = http.StatusForbidden
		}
		code := admit.Code
		if code == "" {
			code = "forbidden"
		}
		msg := admit.Message
		if msg == "" {
			msg = "voice memory access denied"
		}
		writeJSONError(w, status, code, msg)
		return "", false
	}
	if admit.Snapshot.UserID == "" {
		writeJSONError(w, http.StatusUnauthorized, "unauthorized", "authenticated user required")
		return "", false
	}
	if isWrite {
		if h.deps.RejectTestAdminWrite(w, r) {
			return "", false
		}
		if r.Header.Get("Origin") != "" || r.Header.Get("Sec-Fetch-Site") != "" || authctx.IsCookieBridged(r.Context()) {
			if !h.deps.CheckOrigin(r) {
				writeJSONError(w, http.StatusForbidden, "origin_not_allowed", "cross-origin write rejected")
				return "", false
			}
		}
		if requireJSONBody {
			ct := r.Header.Get("Content-Type")
			mt, _, err := mime.ParseMediaType(ct)
			if err != nil || mt != "application/json" {
				writeJSONError(w, http.StatusUnsupportedMediaType, "unsupported_media_type", "Content-Type must be application/json")
				return "", false
			}
		}
	}
	if h.deps.Store() == nil {
		writeJSONError(w, http.StatusServiceUnavailable, "memory_unavailable", "voice memory storage is unavailable")
		return "", false
	}
	return admit.Snapshot.UserID, true
}

func decodeStrictJSONBody(r *http.Request, dst any) error {
	if r.Body == nil {
		return errors.New("request body is required")
	}
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxVoiceMemoryBodyBytes+1))
	if err != nil {
		return err
	}
	if len(raw) > maxVoiceMemoryBodyBytes {
		return errors.New("request body too large")
	}
	if len(bytes.TrimSpace(raw)) == 0 {
		return errors.New("request body is required")
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return err
	}
	var trailing any
	if err := dec.Decode(&trailing); err != io.EOF {
		return errors.New("unexpected trailing data in request body")
	}
	return nil
}

func (h *MemoryHandler) projectEntryDTO(ctx context.Context, r *http.Request, e voicememory.Entry) MemoryEntryDTO {
	dto := MemoryEntryDTO{
		ID:           e.ID,
		Scope:        e.Scope(),
		ProjectID:    e.ProjectID,
		ScopeLabel:   "Global",
		Kind:         string(e.Kind),
		Key:          e.NormalizedKey,
		Value:        e.NormalizedValue,
		DisplayText:  e.DisplayText,
		RefKind:      string(e.RefKind),
		RefID:        e.RefID,
		SourceKind:   string(e.SourceKind),
		Pinned:       e.Pinned,
		Revision:     e.Revision,
		AccessStatus: VoiceMemoryAccessActive,
		CreatedAt:    e.CreatedAt.UTC().Format(time.RFC3339Nano),
		UpdatedAt:    e.UpdatedAt.UTC().Format(time.RFC3339Nano),
	}
	if e.ExpiresAt != nil {
		dto.ExpiresAt = e.ExpiresAt.UTC().Format(time.RFC3339Nano)
	}
	if e.ProjectID != "" {
		allowed, label := h.deps.CheckProjectRead(ctx, r, e.ProjectID)
		if allowed {
			if label == "" {
				label = "Project"
			}
			dto.ProjectLabel = label
			dto.ScopeLabel = label
		} else {
			dto.AccessStatus = VoiceMemoryAccessInaccessible
			dto.ProjectLabel = unavailableProjectLabel
			dto.ScopeLabel = unavailableProjectLabel
		}
	}
	if e.RefKind == voicememory.RefKindProject && e.RefID != "" {
		allowed, label := h.deps.CheckProjectRead(ctx, r, e.RefID)
		if allowed {
			dto.RefLabel = label
		} else {
			dto.AccessStatus = VoiceMemoryAccessInaccessible
			dto.RefLabel = unavailableProjectLabel
		}
	} else if e.RefKind == voicememory.RefKindAgent && e.RefID != "" {
		allowed, label := h.deps.CheckAgentRead(ctx, r, e.RefID)
		if allowed {
			dto.RefLabel = label
		} else {
			dto.AccessStatus = VoiceMemoryAccessInaccessible
			dto.RefLabel = unavailableTargetLabel
		}
	}
	return dto
}

func (h *MemoryHandler) projectEntryDTOs(ctx context.Context, r *http.Request, entries []voicememory.Entry) []MemoryEntryDTO {
	out := make([]MemoryEntryDTO, 0, len(entries))
	for _, e := range entries {
		out = append(out, h.projectEntryDTO(ctx, r, e))
	}
	return out
}

func writeMemoryJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(payload)
}

func writeMemoryErrorWithExtra(w http.ResponseWriter, status int, code, message string, extra map[string]any) {
	body := map[string]any{
		"error": map[string]any{
			"code":    code,
			"message": message,
		},
	}
	for k, v := range extra {
		body[k] = v
	}
	writeMemoryJSON(w, status, body)
}

// HandleList serves GET /api/v1/voice/memory.
func (h *MemoryHandler) HandleList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		w.Header().Set("Allow", http.MethodGet)
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	ownerUserID, ok := h.gateRequest(w, r, false, false)
	if !ok {
		return
	}

	res, err := h.deps.Store().ListVoiceMemory(r.Context(), ownerUserID, h.now())
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "memory_unavailable", "Unable to load saved memory right now.")
		return
	}

	resp := MemoryListResponse{
		MemoryVersion: res.State.MemoryVersion,
		Paused:        res.State.Paused,
		Limit:         voicememory.MaxSavedEntries,
		StartupLimit:  voicememory.DefaultStartupLimit,
		Entries:       h.projectEntryDTOs(r.Context(), r, res.Entries),
	}
	if res.State.PausedAt != nil {
		resp.PausedAt = res.State.PausedAt.UTC().Format(time.RFC3339Nano)
	}
	writeMemoryJSON(w, http.StatusOK, resp)
}

// HandleCreate serves POST /api/v1/voice/memory.
func (h *MemoryHandler) HandleCreate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	ownerUserID, ok := h.gateRequest(w, r, true, true)
	if !ok {
		return
	}

	var req createVoiceMemoryRequest
	if err := decodeStrictJSONBody(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "invalid JSON request body")
		return
	}
	if req.SourceKind != nil {
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_memory_entry", "source_kind is server-derived and cannot be supplied by clients")
		return
	}

	kind := voicememory.Kind(strings.TrimSpace(req.Kind))
	if !kind.Valid() {
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_memory_entry", "kind must be one of alias, preference, or fact")
		return
	}
	normKey, err := NormalizeMemoryKey(req.Key)
	if err != nil {
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_memory_entry", err.Error())
		return
	}
	normVal, err := NormalizeMemoryText(req.Value, MaxMemoryValueRunes, "Memory value")
	if err != nil {
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_memory_entry", err.Error())
		return
	}
	displayText, err := NormalizeMemoryText(req.DisplayText, MaxMemoryDisplayTextRunes, "Display text")
	if err != nil {
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_memory_entry", err.Error())
		return
	}
	if err := ValidateMemoryContent(normKey, normVal, displayText); err != nil {
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_memory_entry", err.Error())
		return
	}

	// Validate scope and live project/ref authorization.
	scope := strings.TrimSpace(req.Scope)
	var projectID string
	refKind := voicememory.RefKind(strings.TrimSpace(req.RefKind))
	if refKind == "" {
		refKind = voicememory.RefKindNone
	}
	if !refKind.Valid() {
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_memory_entry", "ref_kind must be none, project, or agent")
		return
	}
	refID := strings.TrimSpace(req.RefID)

	switch scope {
	case "global":
		if strings.TrimSpace(req.ProjectID) != "" {
			writeJSONError(w, http.StatusUnprocessableEntity, "invalid_memory_entry", "project_id is forbidden when scope is global")
			return
		}
		// Global scope drops any project-bound reference rather than widening it.
		refKind = voicememory.RefKindNone
		refID = ""
	case "project":
		pid := strings.TrimSpace(req.ProjectID)
		if pid == "" {
			writeJSONError(w, http.StatusUnprocessableEntity, "invalid_memory_entry", "project_id is required when scope is project")
			return
		}
		if _, err := uuid.Parse(pid); err != nil {
			writeJSONError(w, http.StatusUnprocessableEntity, "invalid_memory_entry", "project_id must be a valid UUID")
			return
		}
		allowed, _ := h.deps.CheckProjectRead(r.Context(), r, pid)
		if !allowed {
			writeJSONError(w, http.StatusNotFound, "project_unavailable", "project is unavailable")
			return
		}
		projectID = pid
	default:
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_memory_entry", "scope must be global or project")
		return
	}

	if refKind == voicememory.RefKindNone {
		refID = ""
	} else {
		if _, err := uuid.Parse(refID); err != nil {
			writeJSONError(w, http.StatusUnprocessableEntity, "invalid_memory_entry", "ref_id must be a valid UUID when ref_kind is set")
			return
		}
		switch refKind {
		case voicememory.RefKindProject:
			if allowed, _ := h.deps.CheckProjectRead(r.Context(), r, refID); !allowed {
				writeJSONError(w, http.StatusNotFound, "project_unavailable", "referenced project is unavailable")
				return
			}
		case voicememory.RefKindAgent:
			if allowed, _ := h.deps.CheckAgentRead(r.Context(), r, refID); !allowed {
				writeJSONError(w, http.StatusNotFound, "target_unavailable", "referenced target is unavailable")
				return
			}
		}
	}

	now := h.now()
	var expiresAt *time.Time
	if req.ExpiresAt != nil && strings.TrimSpace(*req.ExpiresAt) != "" {
		parsed, err := time.Parse(time.RFC3339, strings.TrimSpace(*req.ExpiresAt))
		if err != nil {
			writeJSONError(w, http.StatusUnprocessableEntity, "invalid_memory_entry", "expires_at must be an RFC3339 timestamp")
			return
		}
		parsed = parsed.UTC().Truncate(time.Microsecond)
		if !parsed.After(now) {
			writeJSONError(w, http.StatusUnprocessableEntity, "invalid_memory_entry", "expires_at must be in the future")
			return
		}
		expiresAt = &parsed
	}

	replaceEntryID := strings.TrimSpace(req.ReplaceEntryID)
	if replaceEntryID != "" {
		if _, err := uuid.Parse(replaceEntryID); err != nil {
			writeJSONError(w, http.StatusUnprocessableEntity, "invalid_memory_entry", "replace_entry_id must be a valid UUID")
			return
		}
		if req.ReplaceRevision == nil || *req.ReplaceRevision <= 0 {
			writeJSONError(w, http.StatusUnprocessableEntity, "invalid_memory_entry", "replace_revision is required when replace_entry_id is set")
			return
		}
	}

	// Proposal-bound Save seam: derive source_kind strictly on the Hub.
	// Atomically reserve pending -> saving via BeginSave before persistence;
	// finalize saving -> saved via MarkSaved strictly after 201 Created, or
	// ReleaseSave on retryable at-limit/replace errors so replacement retries
	// with the same proposal_id remain valid.
	proposalID := strings.TrimSpace(req.ProposalID)
	sourceKind := voicememory.SourceKindWebManual
	var verifiedProposalVerifier ProposalVerifier
	var expectedMemVer *int64
	if proposalID == "" {
		if req.ProposalMemoryVersion != nil {
			writeJSONError(w, http.StatusUnprocessableEntity, "invalid_memory_entry", "proposal_memory_version requires proposal_id")
			return
		}
	} else {
		st, err := h.deps.Store().GetVoiceMemoryVersion(r.Context(), ownerUserID)
		if err != nil {
			writeJSONError(w, http.StatusServiceUnavailable, "memory_unavailable", "Unable to verify memory state right now.")
			return
		}
		if st.Paused {
			writeJSONError(w, http.StatusConflict, "memory_paused", "Memory is paused. Resume it in Profile -> Voice -> Memory to save new memories.")
			return
		}
		if req.ProposalMemoryVersion != nil && *req.ProposalMemoryVersion != st.MemoryVersion {
			writeJSONError(w, http.StatusConflict, "proposal_invalidated", "This preview expired. Ask Voice to remember it again.")
			return
		}
		verifier := h.deps.ProposalVerifier()
		if verifier == nil {
			writeJSONError(w, http.StatusConflict, "proposal_invalidated", "This preview expired. Ask Voice to remember it again.")
			return
		}
		outcome := verifier.BeginSave(r.Context(), ProposalVerifyRequest{
			OwnerUserID:           ownerUserID,
			ProposalID:            proposalID,
			ProposalMemoryVersion: req.ProposalMemoryVersion,
			CurrentMemoryVersion:  st.MemoryVersion,
			Paused:                st.Paused,
		})
		switch outcome {
		case ProposalValid:
			sourceKind = voicememory.SourceKindVoiceConfirmed
			verifiedProposalVerifier = verifier
			v := st.MemoryVersion
			expectedMemVer = &v
		case ProposalPaused:
			writeJSONError(w, http.StatusConflict, "memory_paused", "Memory is paused. Resume it in Profile -> Voice -> Memory to save new memories.")
			return
		default:
			writeJSONError(w, http.StatusConflict, "proposal_invalidated", "This preview expired. Ask Voice to remember it again.")
			return
		}
	}

	res, err := h.deps.Store().CreateVoiceMemoryEntry(r.Context(), voicememory.CreateInput{
		OwnerUserID:           ownerUserID,
		ProjectID:             projectID,
		Kind:                  kind,
		NormalizedKey:         normKey,
		DisplayText:           displayText,
		NormalizedValue:       normVal,
		RefKind:               refKind,
		RefID:                 refID,
		SourceKind:            sourceKind,
		Pinned:                req.Pinned,
		ExpiresAt:             expiresAt,
		ReplaceEntryID:        replaceEntryID,
		ReplaceRevision:       req.ReplaceRevision,
		ExpectedMemoryVersion: expectedMemVer,
		Actor:                 h.deps.AuditActor(r, ownerUserID),
	}, now)
	if err != nil {
		if verifiedProposalVerifier != nil && proposalID != "" && isRetryableProposalCreateError(err) {
			verifiedProposalVerifier.ReleaseSave(r.Context(), ownerUserID, proposalID)
		}
		h.writeCreateError(w, r, err)
		return
	}
	if verifiedProposalVerifier != nil && proposalID != "" {
		verifiedProposalVerifier.MarkSaved(r.Context(), ownerUserID, proposalID)
	}

	h.deps.EmitAuditEvent(r, MemoryAuditEvent{
		Action:        "voice.memory.create",
		OwnerUserID:   ownerUserID,
		TargetID:      res.Entry.ID,
		Scope:         res.Entry.Scope(),
		Kind:          string(res.Entry.Kind),
		Revision:      res.Entry.Revision,
		MemoryVersion: res.MemoryVersion,
		Outcome:       "succeeded",
	})
	h.deps.PublishMemoryChanged(r.Context(), ownerUserID, res.MemoryVersion, "created")

	writeMemoryJSON(w, http.StatusCreated, MemoryMutationResponse{
		Entry:         h.projectEntryDTO(r.Context(), r, res.Entry),
		MemoryVersion: res.MemoryVersion,
	})
}

func isRetryableProposalCreateError(err error) bool {
	var limitErr *voicememory.MemoryLimitReachedError
	if errors.As(err, &limitErr) {
		return true
	}
	var conflictErr *voicememory.VersionConflictError
	if errors.As(err, &conflictErr) {
		return true
	}
	var notFoundErr *voicememory.ReplaceTargetNotFoundError
	return errors.As(err, &notFoundErr)
}

func (h *MemoryHandler) writeCreateError(w http.ResponseWriter, r *http.Request, err error) {
	if errors.Is(err, voicememory.ErrProposalInvalidated) {
		writeJSONError(w, http.StatusConflict, "proposal_invalidated", "This preview expired. Ask Voice to remember it again.")
		return
	}
	var limitErr *voicememory.MemoryLimitReachedError
	if errors.As(err, &limitErr) {
		writeMemoryErrorWithExtra(w, http.StatusConflict, "memory_limit_reached",
			"You've reached the 20-memory limit. Choose an entry to replace, or cancel.",
			map[string]any{
				"limit":   limitErr.Limit,
				"entries": h.projectEntryDTOs(r.Context(), r, limitErr.Candidates),
			})
		return
	}
	var dupErr *voicememory.AlreadyExistsError
	if errors.As(err, &dupErr) {
		writeMemoryErrorWithExtra(w, http.StatusConflict, "memory_duplicate_key",
			"A memory with that key already exists in this scope.",
			map[string]any{
				"existing_entry": h.projectEntryDTO(r.Context(), r, dupErr.Existing),
			})
		return
	}
	if errors.Is(err, voicememory.ErrAlreadyExists) {
		writeJSONError(w, http.StatusConflict, "memory_duplicate_key", "A memory with that key already exists in this scope.")
		return
	}
	if errors.Is(err, voicememory.ErrMemoryPaused) {
		writeJSONError(w, http.StatusConflict, "memory_paused", "Memory is paused. Resume it in Profile -> Voice -> Memory to save new memories.")
		return
	}
	var conflictErr *voicememory.VersionConflictError
	if errors.As(err, &conflictErr) {
		extra := map[string]any{
			"entries": h.projectEntryDTOs(r.Context(), r, conflictErr.Candidates),
		}
		if conflictErr.CurrentEntry != nil {
			extra["current_entry"] = h.projectEntryDTO(r.Context(), r, *conflictErr.CurrentEntry)
		}
		writeMemoryErrorWithExtra(w, http.StatusConflict, "version_conflict",
			"The replacement target was updated elsewhere. Review the refreshed entries and try again.", extra)
		return
	}
	var notFoundErr *voicememory.ReplaceTargetNotFoundError
	if errors.As(err, &notFoundErr) {
		writeMemoryErrorWithExtra(w, http.StatusNotFound, "replace_target_not_found",
			"The replacement target is no longer available.",
			map[string]any{
				"entries": h.projectEntryDTOs(r.Context(), r, notFoundErr.Candidates),
			})
		return
	}
	if errors.Is(err, voicememory.ErrReplaceRevisionRequired) {
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_memory_entry", err.Error())
		return
	}
	writeJSONError(w, http.StatusServiceUnavailable, "memory_unavailable", "Unable to save memory right now.")
}

// HandleUpdate serves PATCH /api/v1/voice/memory/{id}.
func (h *MemoryHandler) HandleUpdate(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPatch {
		w.Header().Set("Allow", http.MethodPatch)
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	ownerUserID, ok := h.gateRequest(w, r, true, true)
	if !ok {
		return
	}
	entryID := strings.TrimSpace(r.PathValue("id"))
	if _, err := uuid.Parse(entryID); err != nil {
		writeJSONError(w, http.StatusNotFound, "not_found", "memory entry not found")
		return
	}

	var req updateVoiceMemoryRequest
	if err := decodeStrictJSONBody(r, &req); err != nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "invalid JSON request body")
		return
	}
	if req.SourceKind != nil {
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_memory_entry", "source_kind is server-derived and cannot be supplied by clients")
		return
	}
	if req.ExpectedRevision <= 0 {
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_memory_entry", "expected_revision is required")
		return
	}

	in := voicememory.UpdateInput{
		ID:               entryID,
		OwnerUserID:      ownerUserID,
		ExpectedRevision: req.ExpectedRevision,
		Actor:            h.deps.AuditActor(r, ownerUserID),
	}

	var checkKey, checkVal, checkDisplay string
	if req.Key != nil {
		k, err := NormalizeMemoryKey(*req.Key)
		if err != nil {
			writeJSONError(w, http.StatusUnprocessableEntity, "invalid_memory_entry", err.Error())
			return
		}
		in.HasKey = true
		in.NormalizedKey = k
		checkKey = k
	}
	if req.Value != nil {
		v, err := NormalizeMemoryText(*req.Value, MaxMemoryValueRunes, "Memory value")
		if err != nil {
			writeJSONError(w, http.StatusUnprocessableEntity, "invalid_memory_entry", err.Error())
			return
		}
		in.HasValue = true
		in.NormalizedValue = v
		checkVal = v
	}
	if req.DisplayText != nil {
		d, err := NormalizeMemoryText(*req.DisplayText, MaxMemoryDisplayTextRunes, "Display text")
		if err != nil {
			writeJSONError(w, http.StatusUnprocessableEntity, "invalid_memory_entry", err.Error())
			return
		}
		in.HasDisplayText = true
		in.DisplayText = d
		checkDisplay = d
	}
	if err := ValidateMemoryContent(checkKey, checkVal, checkDisplay); err != nil {
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_memory_entry", err.Error())
		return
	}

	now := h.now()
	// Check live access on the existing entry's project_id and (ref_kind, ref_id)
	// before applying updates, and determine the entry's effective scope.
	listed, err := h.deps.Store().ListVoiceMemory(r.Context(), ownerUserID, now)
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "memory_unavailable", "Unable to update memory right now.")
		return
	}
	var existing *voicememory.Entry
	for i := range listed.Entries {
		if listed.Entries[i].ID == entryID {
			existing = &listed.Entries[i]
			break
		}
	}
	if existing == nil {
		writeJSONError(w, http.StatusNotFound, "not_found", "This memory is no longer available.")
		return
	}

	clearingToGlobal := req.Scope != nil && strings.TrimSpace(*req.Scope) == "global"
	if !clearingToGlobal {
		if existing.ProjectID != "" {
			if allowed, _ := h.deps.CheckProjectRead(r.Context(), r, existing.ProjectID); !allowed {
				writeJSONError(w, http.StatusNotFound, "not_found", "This memory is no longer available.")
				return
			}
		}
		if existing.RefKind == voicememory.RefKindProject && existing.RefID != "" {
			if allowed, _ := h.deps.CheckProjectRead(r.Context(), r, existing.RefID); !allowed {
				writeJSONError(w, http.StatusNotFound, "not_found", "This memory is no longer available.")
				return
			}
		} else if existing.RefKind == voicememory.RefKindAgent && existing.RefID != "" {
			if allowed, _ := h.deps.CheckAgentRead(r.Context(), r, existing.RefID); !allowed {
				writeJSONError(w, http.StatusNotFound, "not_found", "This memory is no longer available.")
				return
			}
		}
	}

	effectiveScope := existing.Scope()
	droppedRefForGlobal := false
	if req.Scope != nil {
		scope := strings.TrimSpace(*req.Scope)
		switch scope {
		case "global":
			if req.ProjectID != nil && strings.TrimSpace(*req.ProjectID) != "" {
				writeJSONError(w, http.StatusUnprocessableEntity, "invalid_memory_entry", "project_id is forbidden when scope is global")
				return
			}
			in.HasScope = true
			in.ProjectID = ""
			// Explicit scope: "global" drops any project-bound ref_kind/ref_id.
			in.HasRef = true
			in.RefKind = voicememory.RefKindNone
			in.RefID = ""
			droppedRefForGlobal = true
			effectiveScope = "global"
		case "project":
			pid := ""
			if req.ProjectID != nil {
				pid = strings.TrimSpace(*req.ProjectID)
			}
			if _, err := uuid.Parse(pid); err != nil {
				writeJSONError(w, http.StatusUnprocessableEntity, "invalid_memory_entry", "project_id must be a valid UUID when scope is project")
				return
			}
			if allowed, _ := h.deps.CheckProjectRead(r.Context(), r, pid); !allowed {
				writeJSONError(w, http.StatusNotFound, "project_unavailable", "project is unavailable")
				return
			}
			in.HasScope = true
			in.ProjectID = pid
			effectiveScope = "project"
		default:
			writeJSONError(w, http.StatusUnprocessableEntity, "invalid_memory_entry", "scope must be global or project")
			return
		}
	} else if req.ProjectID != nil {
		writeJSONError(w, http.StatusUnprocessableEntity, "invalid_memory_entry", "scope must be provided when changing project_id")
		return
	}

	if !droppedRefForGlobal && req.RefKind != nil {
		rk := voicememory.RefKind(strings.TrimSpace(*req.RefKind))
		if !rk.Valid() {
			writeJSONError(w, http.StatusUnprocessableEntity, "invalid_memory_entry", "ref_kind must be none, project, or agent")
			return
		}
		if effectiveScope == "global" && rk != voicememory.RefKindNone {
			writeJSONError(w, http.StatusUnprocessableEntity, "invalid_memory_entry", "project or agent references are not allowed on global memories")
			return
		}
		in.HasRef = true
		in.RefKind = rk
		if rk == voicememory.RefKindNone {
			in.RefID = ""
		} else {
			rid := ""
			if req.RefID != nil {
				rid = strings.TrimSpace(*req.RefID)
			}
			if _, err := uuid.Parse(rid); err != nil {
				writeJSONError(w, http.StatusUnprocessableEntity, "invalid_memory_entry", "ref_id must be a valid UUID when ref_kind is set")
				return
			}
			switch rk {
			case voicememory.RefKindProject:
				if allowed, _ := h.deps.CheckProjectRead(r.Context(), r, rid); !allowed {
					writeJSONError(w, http.StatusNotFound, "project_unavailable", "referenced project is unavailable")
					return
				}
			case voicememory.RefKindAgent:
				if allowed, _ := h.deps.CheckAgentRead(r.Context(), r, rid); !allowed {
					writeJSONError(w, http.StatusNotFound, "target_unavailable", "referenced target is unavailable")
					return
				}
			}
			in.RefID = rid
		}
	}

	if req.Pinned != nil {
		in.HasPinned = true
		in.Pinned = *req.Pinned
	}

	if req.ClearExpiresAt {
		in.HasExpiresAt = true
		in.ExpiresAt = nil
	} else if req.ExpiresAt != nil {
		raw := strings.TrimSpace(*req.ExpiresAt)
		in.HasExpiresAt = true
		if raw == "" {
			in.ExpiresAt = nil
		} else {
			parsed, err := time.Parse(time.RFC3339, raw)
			if err != nil {
				writeJSONError(w, http.StatusUnprocessableEntity, "invalid_memory_entry", "expires_at must be an RFC3339 timestamp")
				return
			}
			parsed = parsed.UTC().Truncate(time.Microsecond)
			if !parsed.After(now) {
				writeJSONError(w, http.StatusUnprocessableEntity, "invalid_memory_entry", "expires_at must be in the future")
				return
			}
			in.ExpiresAt = &parsed
		}
	}

	res, err := h.deps.Store().UpdateVoiceMemoryEntry(r.Context(), in, now)
	if err != nil {
		if errors.Is(err, voicememory.ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", "This memory is no longer available.")
			return
		}
		var conflictErr *voicememory.VersionConflictError
		if errors.As(err, &conflictErr) {
			extra := map[string]any{}
			if conflictErr.CurrentEntry != nil {
				extra["current_entry"] = h.projectEntryDTO(r.Context(), r, *conflictErr.CurrentEntry)
			}
			writeMemoryErrorWithExtra(w, http.StatusConflict, "version_conflict",
				"This memory was updated elsewhere. Review the latest saved version below before reloading or overwriting.", extra)
			return
		}
		var dupErr *voicememory.AlreadyExistsError
		if errors.As(err, &dupErr) {
			writeMemoryErrorWithExtra(w, http.StatusConflict, "memory_duplicate_key",
				"A memory with that key already exists in this scope.",
				map[string]any{
					"existing_entry": h.projectEntryDTO(r.Context(), r, dupErr.Existing),
				})
			return
		}
		if errors.Is(err, voicememory.ErrAlreadyExists) {
			writeJSONError(w, http.StatusConflict, "memory_duplicate_key", "A memory with that key already exists in this scope.")
			return
		}
		writeJSONError(w, http.StatusServiceUnavailable, "memory_unavailable", "Unable to update memory right now.")
		return
	}

	h.deps.EmitAuditEvent(r, MemoryAuditEvent{
		Action:        "voice.memory.update",
		OwnerUserID:   ownerUserID,
		TargetID:      res.Entry.ID,
		Scope:         res.Entry.Scope(),
		Kind:          string(res.Entry.Kind),
		Revision:      res.Entry.Revision,
		MemoryVersion: res.MemoryVersion,
		Outcome:       "succeeded",
	})
	h.deps.PublishMemoryChanged(r.Context(), ownerUserID, res.MemoryVersion, "updated")

	writeMemoryJSON(w, http.StatusOK, MemoryMutationResponse{
		Entry:         h.projectEntryDTO(r.Context(), r, res.Entry),
		MemoryVersion: res.MemoryVersion,
	})
}

// HandleDelete serves DELETE /api/v1/voice/memory/{id}.
func (h *MemoryHandler) HandleDelete(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodDelete {
		w.Header().Set("Allow", http.MethodDelete)
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	ownerUserID, ok := h.gateRequest(w, r, true, false)
	if !ok {
		return
	}
	entryID := strings.TrimSpace(r.PathValue("id"))
	if _, err := uuid.Parse(entryID); err != nil {
		writeJSONError(w, http.StatusNotFound, "not_found", "memory entry not found")
		return
	}

	res, err := h.deps.Store().DeleteVoiceMemoryEntry(r.Context(), ownerUserID, entryID, h.deps.AuditActor(r, ownerUserID), h.now())
	if err != nil {
		if errors.Is(err, voicememory.ErrNotFound) {
			writeJSONError(w, http.StatusNotFound, "not_found", "memory entry not found")
			return
		}
		writeJSONError(w, http.StatusServiceUnavailable, "memory_unavailable", "Unable to forget memory right now.")
		return
	}

	h.deps.EmitAuditEvent(r, MemoryAuditEvent{
		Action:        "voice.memory.delete",
		OwnerUserID:   ownerUserID,
		TargetID:      res.DeletedID,
		MemoryVersion: res.MemoryVersion,
		Outcome:       "succeeded",
	})
	h.deps.PublishMemoryChanged(r.Context(), ownerUserID, res.MemoryVersion, "forgotten")

	writeMemoryJSON(w, http.StatusOK, MemoryDeleteResponse{
		DeletedID:     res.DeletedID,
		MemoryVersion: res.MemoryVersion,
	})
}

// HandleClear serves POST /api/v1/voice/memory/clear.
func (h *MemoryHandler) HandleClear(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", http.MethodPost)
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	ownerUserID, ok := h.gateRequest(w, r, true, true)
	if !ok {
		return
	}
	var req clearVoiceMemoryRequest
	if err := decodeStrictJSONBody(r, &req); err != nil || !req.Confirm {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "confirm: true is required to clear all memory")
		return
	}

	res, err := h.deps.Store().ClearVoiceMemory(r.Context(), ownerUserID, h.deps.AuditActor(r, ownerUserID), h.now())
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "memory_unavailable", "Unable to clear memory right now.")
		return
	}

	h.deps.EmitAuditEvent(r, MemoryAuditEvent{
		Action:        "voice.memory.clear",
		OwnerUserID:   ownerUserID,
		TargetID:      ownerUserID,
		DeletedCount:  res.DeletedCount,
		MemoryVersion: res.MemoryVersion,
		Outcome:       "succeeded",
	})
	h.deps.PublishMemoryChanged(r.Context(), ownerUserID, res.MemoryVersion, "cleared")

	writeMemoryJSON(w, http.StatusOK, MemoryClearResponse{
		DeletedCount:  res.DeletedCount,
		MemoryVersion: res.MemoryVersion,
	})
}

// HandlePause serves PUT /api/v1/voice/memory/pause.
func (h *MemoryHandler) HandlePause(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPut {
		w.Header().Set("Allow", http.MethodPut)
		writeJSONError(w, http.StatusMethodNotAllowed, "method_not_allowed", "method not allowed")
		return
	}
	ownerUserID, ok := h.gateRequest(w, r, true, true)
	if !ok {
		return
	}
	var req pauseVoiceMemoryRequest
	if err := decodeStrictJSONBody(r, &req); err != nil || req.Paused == nil {
		writeJSONError(w, http.StatusBadRequest, "invalid_request", "paused boolean is required")
		return
	}
	paused := *req.Paused

	res, err := h.deps.Store().SetVoiceMemoryPaused(r.Context(), ownerUserID, paused, h.deps.AuditActor(r, ownerUserID), h.now())
	if err != nil {
		writeJSONError(w, http.StatusServiceUnavailable, "memory_unavailable", "Unable to update memory pause state right now.")
		return
	}

	action := "voice.memory.resume"
	reason := "resumed"
	if res.Paused {
		action = "voice.memory.pause"
		reason = "paused"
	}
	pVal := res.Paused
	h.deps.EmitAuditEvent(r, MemoryAuditEvent{
		Action:        action,
		OwnerUserID:   ownerUserID,
		TargetID:      ownerUserID,
		Paused:        &pVal,
		MemoryVersion: res.MemoryVersion,
		Outcome:       "succeeded",
	})
	h.deps.PublishMemoryChanged(r.Context(), ownerUserID, res.MemoryVersion, reason)

	resp := MemoryPauseResponse{
		Paused:        res.Paused,
		MemoryVersion: res.MemoryVersion,
	}
	if res.PausedAt != nil {
		resp.PausedAt = res.PausedAt.UTC().Format(time.RFC3339Nano)
	}
	writeMemoryJSON(w, http.StatusOK, resp)
}
