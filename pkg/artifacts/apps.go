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

package artifacts

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	appSegment           = "app"
	appWaitMaxDuration   = 20 * time.Second
	appWaitPollInterval  = 200 * time.Millisecond
	maxAppLoadBodyBytes  = 4 * 1024
	maxAppReqBodyBytes   = MaxAppPayloadBytes + 8*1024
	maxAppRespBodyBytes  = 2*MaxAppPayloadBytes + 4*1024
	maxAppStateBodyBytes = MaxAppPayloadBytes + 4*1024
)

var (
	// ErrAppAgentTemporarilyUnavailable is returned by AppHost.CheckViewerCanInvoke
	// when the owning agent is stopped/suspended before request admission (503).
	ErrAppAgentTemporarilyUnavailable = errors.New("owning agent is temporarily unavailable")
	// ErrAppPolicyDenied is returned by AppHost.EvaluateAppInputPolicy when a
	// project message policy rejects or fails closed on an app action input.
	ErrAppPolicyDenied = errors.New("app action denied by message policy")
	// ErrAppForbidden is returned by AppHost.CheckViewerCanInvoke when the
	// caller is not permitted to message the owning agent.
	ErrAppForbidden = errors.New("viewer may not invoke owning agent")
	// ErrAppViewerIneligible is returned by AppHost.CheckViewerCanInvoke or
	// AppHost.SnapshotViewerAuthority when the viewer identity or credential
	// kind is ineligible for interactive app actions (403 viewer_ineligible),
	// distinct from authority_revoked and missing project/agent permissions.
	ErrAppViewerIneligible = errors.New("viewer identity is not eligible for interactive app actions")
)

const (
	// AppOwnerAvailabilityAvailable indicates the owning agent is running and
	// ready to accept interactive app requests.
	AppOwnerAvailabilityAvailable = "available"
	// AppOwnerAvailabilityAutoWake indicates the owning agent is suspended by
	// Hub idle/stalled suspension (or waking from it) and will auto-wake when
	// an action is invoked.
	AppOwnerAvailabilityAutoWake = "auto_wake"
	// AppOwnerAvailabilitySuspended indicates the owning agent is suspended
	// without auto-wake (for example user-suspended or held) and must be
	// manually resumed before actions can run.
	AppOwnerAvailabilitySuspended = "suspended"
	// AppOwnerAvailabilityUnavailable indicates the owning agent is stopped,
	// deleted, in error, or otherwise unable to serve interactive app actions.
	AppOwnerAvailabilityUnavailable = "unavailable"
)

// AppViewerCheckResult carries non-secret metadata returned by
// AppHost.CheckViewerCanInvoke.
type AppViewerCheckResult struct {
	OwnerDisplayName  string
	OwnerAvailability string
	OwnerWaking       bool
	CanResumeOwner    bool
}

// AppHost provides Hub-owned interactive app authorization, policy, signing,
// and dispatcher wakeup hooks to the artifact service without importing pkg/hub.
type AppHost interface {
	// AppFeatureEnabled reports whether hub.artifacts_apps is enabled.
	AppFeatureEnabled(ctx context.Context) bool

	// AppBindingKeys returns the dedicated signing keys for app bindings.
	AppBindingKeys() AppBindingKeys

	// CheckViewerCanInvoke checks ordinary viewer-to-owner message authorization
	// (authorizeAgentMessage with isSystemPlane=false) and project membership.
	// When requireRunning is true, returns ErrAppAgentTemporarilyUnavailable if
	// the owning agent is stopped/user-suspended or lacks compatible runtime
	// capability; Hub-managed idle/stalled suspensions under lifecycle.idle_suspend
	// are admitted and woken asynchronously via NotifyAppRequestAdmitted.
	CheckViewerCanInvoke(ctx context.Context, projectID, ownerAgentID string, requireRunning bool) (AppViewerCheckResult, error)

	// EvaluateAppInputPolicy evaluates project message policies (H2
	// evaluate-only seam) against canonical action and input under the real
	// viewer sender and owning agent recipient. Fails closed if any policy
	// requires copying content, visible history, or unsupported facts.
	EvaluateAppInputPolicy(ctx context.Context, projectID, ownerAgentID, action, canonicalInputJSON string) error

	// SnapshotViewerAuthority captures only non-secret deferred authority
	// fields for the current viewer credential. Never persists a bearer token.
	SnapshotViewerAuthority(ctx context.Context, projectID string) (AppAuthoritySnapshot, error)

	// RevalidateDeferredViewer reauthorizes the originating viewer from their
	// stored AppAuthoritySnapshot under current policy and original credential
	// bounds. Returns temporaryErr != nil on transient store failures so
	// callers withhold data without permanently canceling the request.
	RevalidateDeferredViewer(ctx context.Context, projectID, ownerAgentID string, snap AppAuthoritySnapshot) (allowed bool, temporaryErr error)

	// NotifyAppRequestAdmitted nudges the Hub dispatcher loop for targetAgentID.
	NotifyAppRequestAdmitted(targetAgentID string)
}

// appWaitTracker enforces at most one outstanding wait per (viewerID, requestID)
// and wakes active waiters when a request changes locally.
type appWaitTracker struct {
	mu      sync.Mutex
	active  map[string]struct{}
	waiters map[string][]chan struct{}
}

func newAppWaitTracker() *appWaitTracker {
	return &appWaitTracker{
		active:  make(map[string]struct{}),
		waiters: make(map[string][]chan struct{}),
	}
}

func (t *appWaitTracker) acquire(viewerID, requestID string) (func(), chan struct{}, bool) {
	key := viewerID + ":" + requestID
	t.mu.Lock()
	defer t.mu.Unlock()
	if _, busy := t.active[key]; busy {
		return nil, nil, false
	}
	t.active[key] = struct{}{}
	ch := make(chan struct{}, 1)
	t.waiters[requestID] = append(t.waiters[requestID], ch)
	release := func() {
		t.mu.Lock()
		defer t.mu.Unlock()
		delete(t.active, key)
		list := t.waiters[requestID]
		for i, c := range list {
			if c == ch {
				t.waiters[requestID] = append(list[:i], list[i+1:]...)
				break
			}
		}
		if len(t.waiters[requestID]) == 0 {
			delete(t.waiters, requestID)
		}
	}
	return release, ch, true
}

func (t *appWaitTracker) notify(requestID string) {
	if t == nil {
		return
	}
	t.mu.Lock()
	list := append([]chan struct{}(nil), t.waiters[requestID]...)
	t.mu.Unlock()
	for _, ch := range list {
		select {
		case ch <- struct{}{}:
		default:
		}
	}
}

// NotifyAppRequestChanged wakes any local long-poll waiter on requestID.
func (s *Service) NotifyAppRequestChanged(requestID string) {
	if s.appWaits != nil {
		s.appWaits.notify(requestID)
	}
}

func (s *Service) appFeatureEnabled(ctx context.Context) bool {
	return s.appHost != nil && s.appHost.AppFeatureEnabled(ctx)
}

// --- DTOs ---

type appLoadResponse struct {
	Seq               int                 `json:"seq"`
	CurrentSeq        int                 `json:"currentSeq,omitempty"`
	OwnerAgentID      string              `json:"ownerAgentId,omitempty"`
	OwnerDisplayName  string              `json:"ownerDisplayName,omitempty"`
	OwnerAvailability string              `json:"ownerAvailability,omitempty"`
	OwnerWaking       bool                `json:"ownerWaking,omitempty"`
	CanResumeOwner    bool                `json:"canResumeOwner,omitempty"`
	Digest            string              `json:"digest,omitempty"`
	Actions           []AppActionContract `json:"actions"`
	Enabled           bool                `json:"enabled"`
	CanModify         bool                `json:"canModify,omitempty"`
	Binding           string              `json:"binding,omitempty"`
	ExpiresAt         string              `json:"expiresAt,omitempty"`
	StateScope        string              `json:"stateScope,omitempty"`
	State             json.RawMessage     `json:"state,omitempty"`
	StateRevision     int                 `json:"stateRevision,omitempty"`
}

type appStateResponse struct {
	Seq       int             `json:"seq"`
	Scope     string          `json:"scope"`
	State     json.RawMessage `json:"state,omitempty"`
	Revision  int             `json:"revision"`
	UpdatedAt string          `json:"updatedAt,omitempty"`
}

type appCreateRequestResponse struct {
	ID       string `json:"id"`
	Seq      int    `json:"seq"`
	State    string `json:"state"`
	Revision int    `json:"revision"`
	Deadline string `json:"deadline"`
}

type appViewerRequestProjection struct {
	ID          string          `json:"id"`
	Seq         int             `json:"seq"`
	CurrentSeq  int             `json:"currentSeq,omitempty"`
	Action      string          `json:"action"`
	State       string          `json:"state"`
	Revision    int             `json:"revision"`
	CreatedAt   string          `json:"createdAt"`
	Deadline    string          `json:"deadline"`
	CompletedAt string          `json:"completedAt,omitempty"`
	Result      json.RawMessage `json:"result,omitempty"`
	Error       string          `json:"error,omitempty"`
}

type appViewerHistoryResponse struct {
	Requests   []appViewerRequestProjection `json:"requests"`
	NextCursor string                       `json:"nextCursor,omitempty"`
}

type appAgentActiveProjection struct {
	ID       string          `json:"id"`
	Seq      int             `json:"seq"`
	Action   string          `json:"action"`
	Input    json.RawMessage `json:"input"`
	State    string          `json:"state"`
	Revision int             `json:"revision"`
	Deadline string          `json:"deadline"`
}

type appAgentTerminalProjection struct {
	ID       string `json:"id"`
	Seq      int    `json:"seq"`
	State    string `json:"state"`
	Revision int    `json:"revision"`
}

type appRespondReceipt struct {
	ID          string `json:"id"`
	Seq         int    `json:"seq"`
	State       string `json:"state"`
	Revision    int    `json:"revision"`
	CompletedAt string `json:"completedAt,omitempty"`
}

func projectViewerAppRequest(req *AppRequest, currentSeq int, now time.Time) appViewerRequestProjection {
	state := req.State
	errCode := req.ErrorCode
	if !IsTerminalAppRequestState(state) && !req.Deadline.After(now) {
		state = AppRequestStateExpired
		errCode = AppErrorExpired
	}
	p := appViewerRequestProjection{
		ID:         req.ID,
		Seq:        req.Seq,
		CurrentSeq: currentSeq,
		Action:     req.Action,
		State:      state,
		Revision:   req.Revision,
		CreatedAt:  req.CreatedAt.UTC().Format(time.RFC3339),
		Deadline:   req.Deadline.UTC().Format(time.RFC3339),
		Error:      errCode,
	}
	if req.CompletedAt != nil {
		p.CompletedAt = req.CompletedAt.UTC().Format(time.RFC3339)
	}
	if state == AppRequestStateCompleted && req.ResultJSON != "" {
		p.Result = json.RawMessage(req.ResultJSON)
	}
	return p
}

// --- Route Dispatcher ---

// handleApp routes /api/v1/artifacts/{id}/app/* requests.
func (s *Service) handleApp(w http.ResponseWriter, r *http.Request, id string, tail []string) {
	ctx := r.Context()
	// Always authenticate before revealing lifecycle, experiment, or idempotency results.
	kind, ref, homeScope, ok := s.host.Principal(ctx)
	if !ok {
		writeError(w, http.StatusUnauthorized, "unauthorized", "authentication required")
		return
	}
	if !s.appFeatureEnabled(ctx) {
		writeError(w, http.StatusNotFound, "experiment_disabled", "interactive artifact apps are not enabled")
		return
	}

	switch {
	case len(tail) == 1 && tail[0] == "load":
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		s.handleAppLoad(w, r, id, kind, ref)

	case len(tail) == 1 && tail[0] == "modify":
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		s.handleAppModifyRequest(w, r, id, kind, ref)

	case len(tail) == 1 && tail[0] == "state":
		switch {
		case isRead(r.Method):
			s.handleAppGetState(w, r, id, kind, ref, homeScope)
		case r.Method == http.MethodPut:
			s.handleAppPutState(w, r, id, kind, ref, homeScope)
		default:
			writeMethodNotAllowed(w, http.MethodGet, http.MethodHead, http.MethodPut)
		}

	case len(tail) == 1 && tail[0] == "requests":
		switch {
		case r.Method == http.MethodPost:
			s.handleAppCreateRequest(w, r, id, kind, ref)
		case isRead(r.Method):
			s.handleAppListRequests(w, r, id, kind, ref)
		default:
			writeMethodNotAllowed(w, http.MethodGet, http.MethodHead, http.MethodPost)
		}

	case len(tail) == 2 && tail[0] == "requests":
		if !isRead(r.Method) {
			writeMethodNotAllowed(w, http.MethodGet, http.MethodHead)
			return
		}
		if !canonicalID(tail[1]) {
			writeNotFound(w)
			return
		}
		s.handleAppGetRequest(w, r, id, tail[1], kind, ref, homeScope)

	case len(tail) == 3 && tail[0] == "requests" && tail[2] == "wait":
		if r.Method != http.MethodGet {
			writeMethodNotAllowed(w, http.MethodGet)
			return
		}
		if !canonicalID(tail[1]) {
			writeNotFound(w)
			return
		}
		s.handleAppWaitRequest(w, r, id, tail[1], kind, ref)

	case len(tail) == 3 && tail[0] == "requests" && tail[2] == "response":
		if r.Method != http.MethodPost {
			writeMethodNotAllowed(w, http.MethodPost)
			return
		}
		if !canonicalID(tail[1]) {
			writeNotFound(w)
			return
		}
		s.handleAppRespondRequest(w, r, id, tail[1], kind, ref, homeScope)

	case len(tail) == 1 && tail[0] == "handlers":
		switch {
		case r.Method == http.MethodPut:
			s.handleAppUpsertHandler(w, r, id, kind, ref, homeScope)
		case isRead(r.Method):
			s.handleAppListHandlers(w, r, id, kind, ref, homeScope)
		default:
			writeMethodNotAllowed(w, http.MethodGet, http.MethodHead, http.MethodPut)
		}

	case len(tail) == 2 && tail[0] == "handlers" && tail[1] == "test":
		switch r.Method {
		case http.MethodPost:
			s.handleAppTestHandler(w, r, id, kind, ref, homeScope)
		case http.MethodDelete:
			s.handleAppDeleteHandler(w, r, id, tail[1], kind, ref, homeScope)
		default:
			writeMethodNotAllowed(w, http.MethodDelete, http.MethodPost)
		}

	case len(tail) == 2 && tail[0] == "handlers":
		if r.Method != http.MethodDelete {
			writeMethodNotAllowed(w, http.MethodDelete)
			return
		}
		s.handleAppDeleteHandler(w, r, id, tail[1], kind, ref, homeScope)

	default:
		writeNotFound(w)
	}
}

func readBoundedBody(w http.ResponseWriter, r *http.Request, maxBytes int64) ([]byte, bool) {
	raw, err := io.ReadAll(io.LimitReader(r.Body, maxBytes+1))
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "could not read request body")
		return nil, false
	}
	if int64(len(raw)) > maxBytes {
		writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds size limit")
		return nil, false
	}
	return raw, true
}

func (s *Service) handleAppLoad(w http.ResponseWriter, r *http.Request, id, kind, ref string) {
	ctx := r.Context()
	if kind != PrincipalKindUser {
		writeError(w, http.StatusForbidden, "forbidden", "only authenticated human users may load app bindings")
		return
	}
	raw, ok := readBoundedBody(w, r, maxAppLoadBodyBytes)
	if !ok {
		return
	}
	obj, err := decodeStrictJSONObject(raw)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid load request body")
		return
	}
	for k := range obj {
		switch k {
		case "seq", "mountId", "surface", "capabilities":
		default:
			writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("unknown field %q", k))
			return
		}
	}
	hasConfirmationCap := false
	if capsRaw, present := obj["capabilities"]; present && capsRaw != nil {
		capsSlice, ok := capsRaw.([]any)
		if !ok || len(capsSlice) > 16 {
			writeError(w, http.StatusBadRequest, "bad_request", "capabilities must be an array of at most 16 strings")
			return
		}
		for _, item := range capsSlice {
			capName, ok := item.(string)
			if !ok || strings.TrimSpace(capName) == "" || len(capName) > 64 {
				writeError(w, http.StatusBadRequest, "bad_request", "capabilities entries must be nonempty strings")
				return
			}
			if capName == AppLoadCapabilityActionConfirmation {
				hasConfirmationCap = true
			}
		}
	}
	var seq int
	if seqRaw, present := obj["seq"]; present && seqRaw != nil {
		n, err := strictJSONInt64(seqRaw)
		if err != nil || n < 0 {
			writeError(w, http.StatusBadRequest, "bad_request", "seq must be a non-negative integer")
			return
		}
		seq = int(n)
	}
	mountID, ok := obj["mountId"].(string)
	if !ok || strings.TrimSpace(mountID) == "" || len(mountID) > 128 {
		writeError(w, http.StatusBadRequest, "bad_request", "mountId is required")
		return
	}
	expectedSurface := ExpectedAppSurfaceFromContext(ctx)
	surface, ok := obj["surface"].(string)
	if !ok || surface != expectedSurface {
		writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("surface must be %q", expectedSurface))
		return
	}

	b, a, ok := s.readableArtifact(w, r, id)
	if !ok {
		return
	}
	if a.ScopeKind != ScopeKindProject || a.OwnerKind != PrincipalKindAgent {
		writeJSON(w, http.StatusOK, appLoadResponse{Seq: a.CurrentSeq, CurrentSeq: a.CurrentSeq, Actions: []AppActionContract{}, Enabled: false})
		return
	}
	if !s.host.Authorize(ctx, a.ScopeRef, PermissionAppInvoke) {
		writeError(w, http.StatusForbidden, "forbidden", "missing artifact.app.invoke permission")
		return
	}
	checkRes, err := s.appHost.CheckViewerCanInvoke(ctx, a.ScopeRef, a.OwnerRef, false)
	if err != nil {
		if errors.Is(err, ErrAppViewerIneligible) {
			writeError(w, http.StatusForbidden, "viewer_ineligible", "viewer identity is not eligible for interactive app actions")
			return
		}
		if errors.Is(err, ErrAppForbidden) {
			writeError(w, http.StatusForbidden, "forbidden", "not authorized to invoke owning agent")
			return
		}
		slog.ErrorContext(ctx, "artifacts: app load viewer check failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not verify invocation authority")
		return
	}

	targetSeq := seq
	if targetSeq == 0 {
		targetSeq = a.CurrentSeq
	}
	if targetSeq <= 0 {
		writeNotFound(w)
		return
	}
	v, err := b.store.GetVersion(ctx, a.ID, targetSeq)
	if errors.Is(err, ErrNotFound) || (err == nil && v.State != VersionStateReady) {
		writeNotFound(w)
		return
	}
	if err != nil {
		slog.ErrorContext(ctx, "artifacts: app load get version failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not read artifact version")
		return
	}

	// Old or inert versions return enabled=false with no actions and no binding.
	appVer, err := b.store.GetAppVersion(ctx, a.ID, targetSeq)
	if errors.Is(err, ErrNotFound) || (err == nil && (appVer.DisabledAt != nil || targetSeq != a.CurrentSeq || appVer.OwnerAgentID != a.OwnerRef || appVer.ProjectID != a.ScopeRef)) {
		writeJSON(w, http.StatusOK, appLoadResponse{
			Seq:               targetSeq,
			CurrentSeq:        a.CurrentSeq,
			OwnerAgentID:      a.OwnerRef,
			OwnerDisplayName:  checkRes.OwnerDisplayName,
			OwnerAvailability: checkRes.OwnerAvailability,
			OwnerWaking:       checkRes.OwnerWaking,
			CanResumeOwner:    checkRes.CanResumeOwner,
			Actions:           []AppActionContract{},
			Enabled:           false,
		})
		return
	}
	if err != nil {
		slog.ErrorContext(ctx, "artifacts: app load get app version failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not read app version")
		return
	}

	contract, err := appVer.ParseContract()
	if err != nil {
		slog.ErrorContext(ctx, "artifacts: app load parse contract failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "stored app contract is invalid")
		return
	}

	// Compatibility gate (ptone/scion#13228): do not issue an actionable binding
	// to an older/cached client that does not advertise action confirmation policy
	// support when the manifest declares non-default confirmation policies.
	if contract.RequiresActionConfirmationCapability() && !hasConfirmationCap {
		writeJSON(w, http.StatusOK, appLoadResponse{
			Seq:               appVer.Seq,
			CurrentSeq:        a.CurrentSeq,
			OwnerDisplayName:  checkRes.OwnerDisplayName,
			OwnerAvailability: checkRes.OwnerAvailability,
			Actions:           []AppActionContract{},
			Enabled:           false,
		})
		return
	}

	binding, exp, err := SignAppBinding(s.appHost.AppBindingKeys(), AppBindingClaims{
		ViewerID:       ref,
		ProjectID:      a.ScopeRef,
		OwnerAgentID:   appVer.OwnerAgentID,
		ArtifactID:     a.ID,
		VersionID:      appVer.VersionID,
		Seq:            appVer.Seq,
		ManifestDigest: appVer.ManifestDigest,
		MountID:        mountID,
		Surface:        surface,
	})
	if err != nil {
		slog.ErrorContext(ctx, "artifacts: sign app binding failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not issue app binding")
		return
	}

	resp := appLoadResponse{
		Seq:               appVer.Seq,
		CurrentSeq:        a.CurrentSeq,
		OwnerAgentID:      a.OwnerRef,
		OwnerDisplayName:  checkRes.OwnerDisplayName,
		OwnerAvailability: checkRes.OwnerAvailability,
		OwnerWaking:       checkRes.OwnerWaking,
		CanResumeOwner:    checkRes.CanResumeOwner,
		Digest:            appVer.ManifestDigest,
		Actions:           contract.Actions,
		Enabled:           true,
		Binding:           binding,
		ExpiresAt:         exp.UTC().Format(time.RFC3339),
	}
	if access, werr := s.canWriteErr(ctx, b, a); werr == nil && access == accessWriteGrant {
		resp.CanModify = true
	} else if werr != nil {
		slog.ErrorContext(ctx, "artifacts: app load write check failed", "error", werr)
	}

	// SEC-12473-2: single fail-closed projection path for artifact_app_state.
	// Only included when enabled, current ready version, state declared, row
	// exists for scope_key, and ValidateAppStatePayload passes against the
	// current version's state.fields.
	if contract.State != nil {
		resp.StateScope = contract.State.Scope
		var scopeKey string
		switch contract.State.Scope {
		case AppStateScopeShared:
			scopeKey = ""
		case AppStateScopeViewer:
			scopeKey = ref
		}
		if st, err := b.store.GetAppState(ctx, a.ID, scopeKey); err == nil {
			if canonical, _, verr := ValidateAppStatePayload([]byte(st.StateJSON), contract.State.Fields); verr == nil {
				resp.State = json.RawMessage(canonical)
				resp.StateRevision = st.Revision
			}
		} else if !errors.Is(err, ErrNotFound) {
			slog.ErrorContext(ctx, "artifacts: app load get state failed", "error", err)
		}
	}

	writeJSON(w, http.StatusOK, resp)
}

func (s *Service) handleAppGetState(w http.ResponseWriter, r *http.Request, id, kind, ref, homeScope string) {
	ctx := r.Context()
	if kind != PrincipalKindAgent {
		writeError(w, http.StatusForbidden, "forbidden", "only the owning agent may read app state")
		return
	}
	b, a, ok := s.authorizeAppOwnerAgent(w, r, id, ref, homeScope)
	if !ok {
		return
	}
	if a.CurrentSeq <= 0 {
		writeError(w, http.StatusConflict, "app_disabled", "artifact has no ready app version")
		return
	}
	appVer, err := b.store.GetAppVersion(ctx, a.ID, a.CurrentSeq)
	if errors.Is(err, ErrNotFound) || (err == nil && (appVer.DisabledAt != nil || appVer.OwnerAgentID != ref || appVer.ProjectID != a.ScopeRef)) {
		writeError(w, http.StatusConflict, "app_disabled", "app version is disabled")
		return
	}
	if err != nil {
		slog.ErrorContext(ctx, "artifacts: app get state get version failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not read app version")
		return
	}
	contract, err := appVer.ParseContract()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "stored app contract is invalid")
		return
	}
	if contract.State == nil || contract.State.Scope != AppStateScopeShared {
		writeError(w, http.StatusConflict, "state_not_configured", "app does not declare shared state")
		return
	}

	resp := appStateResponse{
		Seq:      appVer.Seq,
		Scope:    AppStateScopeShared,
		Revision: 0,
	}
	st, err := b.store.GetAppState(ctx, a.ID, "")
	if err == nil {
		if canonical, _, verr := ValidateAppStatePayload([]byte(st.StateJSON), contract.State.Fields); verr == nil {
			resp.State = json.RawMessage(canonical)
			resp.Revision = st.Revision
			resp.UpdatedAt = st.UpdatedAt.UTC().Format(time.RFC3339)
		}
	} else if !errors.Is(err, ErrNotFound) {
		slog.ErrorContext(ctx, "artifacts: app get state failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not read app state")
		return
	}
	writeJSON(w, http.StatusOK, resp)
}

func (s *Service) handleAppPutState(w http.ResponseWriter, r *http.Request, id, kind, ref, homeScope string) {
	ctx := r.Context()
	if kind != PrincipalKindAgent {
		writeError(w, http.StatusForbidden, "forbidden", "only the owning agent may write app state")
		return
	}
	raw, ok := readBoundedBody(w, r, maxAppStateBodyBytes)
	if !ok {
		return
	}
	obj, err := decodeStrictJSONObject(raw)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid state body")
		return
	}
	b, a, ok := s.authorizeAppOwnerAgent(w, r, id, ref, homeScope)
	if !ok {
		return
	}
	now := time.Now().UTC()
	st, err := b.store.PutSharedAppState(ctx, a.ID, ref, a.ScopeRef, obj, now)
	switch {
	case errors.Is(err, ErrNotFound):
		writeNotFound(w)
		return
	case errors.Is(err, ErrAppVersionDisabled):
		writeError(w, http.StatusConflict, "app_disabled", "app version is disabled")
		return
	case errors.Is(err, ErrAppStateNotConfigured):
		writeError(w, http.StatusConflict, "state_not_configured", "app does not declare shared state")
		return
	case errors.Is(err, ErrAppPayloadTooLarge):
		writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "state payload exceeds size limit")
		return
	case errors.Is(err, ErrInvalidAppPayload):
		writeError(w, http.StatusBadRequest, "invalid_state", "state payload failed schema validation")
		return
	case err != nil:
		slog.ErrorContext(ctx, "artifacts: put app state failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not save app state")
		return
	}
	writeJSON(w, http.StatusOK, appStateResponse{
		Seq:       a.CurrentSeq,
		Scope:     AppStateScopeShared,
		State:     json.RawMessage(st.StateJSON),
		Revision:  st.Revision,
		UpdatedAt: st.UpdatedAt.UTC().Format(time.RFC3339),
	})
}

func (s *Service) handleAppCreateRequest(w http.ResponseWriter, r *http.Request, id, kind, ref string) {
	ctx := r.Context()
	if kind != PrincipalKindUser {
		writeError(w, http.StatusForbidden, "forbidden", "only authenticated human users may invoke app actions")
		return
	}
	raw, ok := readBoundedBody(w, r, maxAppReqBodyBytes)
	if !ok {
		return
	}
	obj, err := decodeStrictJSONObject(raw)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid request body")
		return
	}
	for k := range obj {
		switch k {
		case "binding", "mountId", "operationId", "action", "input":
		default:
			writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("unknown field %q", k))
			return
		}
	}
	bindingToken, ok := obj["binding"].(string)
	if !ok || bindingToken == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "binding is required")
		return
	}
	mountID, ok := obj["mountId"].(string)
	if !ok || strings.TrimSpace(mountID) == "" || len(mountID) > 128 {
		writeError(w, http.StatusBadRequest, "bad_request", "mountId is required")
		return
	}
	opIDRaw, ok := obj["operationId"].(string)
	if !ok {
		writeError(w, http.StatusBadRequest, "bad_request", "operationId is required")
		return
	}
	if !canonicalID(opIDRaw) {
		writeError(w, http.StatusBadRequest, "bad_request", "operationId must be a canonical lowercase UUID")
		return
	}
	opID := opIDRaw
	actionName, ok := obj["action"].(string)
	if !ok || actionName == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "action is required")
		return
	}
	inputObj, ok := obj["input"].(map[string]any)
	if !ok {
		writeError(w, http.StatusBadRequest, "bad_request", "input must be a JSON object")
		return
	}

	b, a, ok := s.readableArtifact(w, r, id)
	if !ok {
		return
	}
	if a.ScopeKind != ScopeKindProject || a.OwnerKind != PrincipalKindAgent {
		writeError(w, http.StatusConflict, "app_disabled", "artifact does not support interactive apps")
		return
	}
	if !s.host.Authorize(ctx, a.ScopeRef, PermissionAppInvoke) {
		writeError(w, http.StatusForbidden, "forbidden", "missing artifact.app.invoke permission")
		return
	}

	claims, err := VerifyAppBinding(s.appHost.AppBindingKeys(), bindingToken)
	switch {
	case errors.Is(err, ErrAppBindingExpired):
		writeError(w, http.StatusConflict, "binding_expired", "app binding expired; reload to refresh")
		return
	case err != nil:
		writeError(w, http.StatusForbidden, "invalid_binding", "app binding is invalid")
		return
	}
	expectedSurface := ExpectedAppSurfaceFromContext(ctx)
	if claims.ViewerID != ref || claims.ArtifactID != a.ID || claims.ProjectID != a.ScopeRef ||
		claims.OwnerAgentID != a.OwnerRef || claims.MountID != mountID || claims.Surface != expectedSurface {
		writeError(w, http.StatusForbidden, "invalid_binding", "app binding does not match current viewer, mount, or artifact")
		return
	}

	appVer, err := b.store.GetAppVersionByID(ctx, claims.VersionID)
	if errors.Is(err, ErrNotFound) {
		writeError(w, http.StatusConflict, "app_disabled", "app version not found")
		return
	}
	if err != nil {
		slog.ErrorContext(ctx, "artifacts: get app version failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not read app version")
		return
	}
	if appVer.DisabledAt != nil || appVer.ArtifactID != a.ID || appVer.Seq != claims.Seq ||
		appVer.ProjectID != a.ScopeRef || appVer.OwnerAgentID != a.OwnerRef ||
		appVer.ManifestDigest != claims.ManifestDigest {
		writeError(w, http.StatusConflict, "app_disabled", "app version is disabled or mismatched")
		return
	}

	contract, err := appVer.ParseContract()
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "stored app contract is invalid")
		return
	}
	action, ok := contract.ActionByName(actionName)
	if !ok {
		writeError(w, http.StatusBadRequest, "unknown_action", "action is not declared in this app version")
		return
	}
	canonicalInput, _, err := ValidateAppPayloadMap(inputObj, action.Input)
	if err != nil {
		if errors.Is(err, ErrAppPayloadTooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "action input exceeds size limit")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid_input", "action input failed schema validation")
		return
	}

	intentDigest := ComputeAppIntentDigest(appVer.VersionID, appVer.OwnerAgentID, appVer.ManifestDigest, actionName, canonicalInput)

	// Check whether this action has a registered deterministic exec handler
	// before checking runtime availability so handled actions require exec
	// capability and never silently fall back to LLM delivery.
	execHandler, herr := b.store.ResolveAppHandler(ctx, a.ID, actionName)
	if herr != nil && !errors.Is(herr, ErrNotFound) {
		slog.ErrorContext(ctx, "artifacts: resolve app handler failed", "error", herr)
		writeError(w, http.StatusInternalServerError, "internal", "could not resolve app handler")
		return
	}
	if execHandler != nil && (execHandler.OwnerAgentID != appVer.OwnerAgentID || execHandler.ProjectID != a.ScopeRef) {
		writeError(w, http.StatusConflict, "app_disabled", "app handler ownership is invalid")
		return
	}

	// Check ordinary viewer-to-owner message authorization + running owner.
	_, checkErr := s.appHost.CheckViewerCanInvoke(ctx, a.ScopeRef, appVer.OwnerAgentID, true)
	ownerUnavailable := errors.Is(checkErr, ErrAppAgentTemporarilyUnavailable)
	if checkErr != nil && !ownerUnavailable {
		if errors.Is(checkErr, ErrAppViewerIneligible) {
			writeError(w, http.StatusForbidden, "viewer_ineligible", "viewer identity is not eligible for interactive app actions")
			return
		}
		if errors.Is(checkErr, ErrAppForbidden) {
			writeError(w, http.StatusForbidden, "forbidden", "not authorized to invoke owning agent")
			return
		}
		slog.ErrorContext(ctx, "artifacts: app invoke viewer check failed", "error", checkErr)
		writeError(w, http.StatusInternalServerError, "internal", "could not verify invocation authority")
		return
	}
	if !ownerUnavailable && execHandler != nil {
		if checker, ok := s.appHost.(AppExecAdmissionChecker); ok {
			if eerr := checker.CheckExecTargetReady(ctx, a.ScopeRef, appVer.OwnerAgentID); eerr != nil {
				if errors.Is(eerr, ErrAppAgentTemporarilyUnavailable) {
					ownerUnavailable = true
				} else {
					slog.ErrorContext(ctx, "artifacts: app exec target check failed", "error", eerr)
					writeError(w, http.StatusInternalServerError, "internal", "could not verify exec handler target")
					return
				}
			}
		}
	}

	// If owner is stopped, still allow an idempotent replay of an already
	// admitted request; refuse first admission with 503 without waking.
	if ownerUnavailable {
		if _, err := s.appHost.CheckViewerCanInvoke(ctx, a.ScopeRef, appVer.OwnerAgentID, false); err != nil {
			if errors.Is(err, ErrAppViewerIneligible) {
				writeError(w, http.StatusForbidden, "viewer_ineligible", "viewer identity is not eligible for interactive app actions")
				return
			}
			writeError(w, http.StatusForbidden, "forbidden", "not authorized to invoke owning agent")
			return
		}
		// Check if this (artifact, viewer, operationId) was already admitted.
		existing, gerr := b.store.GetAppRequestByOperation(ctx, a.ID, ref, opID)
		if gerr == nil {
			if existing.IntentDigest != intentDigest {
				writeError(w, http.StatusConflict, "conflict", "operationId already used with different intent")
				return
			}
			writeJSON(w, http.StatusAccepted, appCreateRequestResponse{
				ID:       existing.ID,
				Seq:      existing.Seq,
				State:    existing.State,
				Revision: existing.Revision,
				Deadline: existing.Deadline.UTC().Format(time.RFC3339),
			})
			return
		}
		if !errors.Is(gerr, ErrNotFound) {
			slog.ErrorContext(ctx, "artifacts: lookup app request by operation failed", "error", gerr)
			writeError(w, http.StatusInternalServerError, "internal", "could not look up existing app request")
			return
		}
		writeError(w, http.StatusServiceUnavailable, "agent_temporarily_unavailable", "owning agent is not currently running")
		return
	}

	// Evaluate project message policies (H2 evaluate-only seam) before admission.
	if err := s.appHost.EvaluateAppInputPolicy(ctx, a.ScopeRef, appVer.OwnerAgentID, actionName, canonicalInput); err != nil {
		if errors.Is(err, ErrAppPolicyDenied) {
			writeError(w, http.StatusForbidden, "policy_denied", "action input denied by project message policy")
			return
		}
		slog.ErrorContext(ctx, "artifacts: app input policy evaluation failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not evaluate message policy")
		return
	}

	authSnap, err := s.appHost.SnapshotViewerAuthority(ctx, a.ScopeRef)
	if err != nil {
		if errors.Is(err, ErrAppViewerIneligible) {
			writeError(w, http.StatusForbidden, "viewer_ineligible", "viewer identity is not eligible for interactive app actions")
			return
		}
		if errors.Is(err, ErrAppForbidden) {
			writeError(w, http.StatusForbidden, "forbidden", "not authorized to invoke owning agent")
			return
		}
		slog.ErrorContext(ctx, "artifacts: snapshot viewer authority failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not snapshot viewer authority")
		return
	}
	authSnapBytes, err := json.Marshal(authSnap)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "could not encode authority snapshot")
		return
	}

	admitted, replayed, err := b.store.AdmitAppRequest(ctx, AdmitAppRequestInput{
		ArtifactID:        a.ID,
		VersionID:         appVer.VersionID,
		Seq:               appVer.Seq,
		ProjectID:         a.ScopeRef,
		ViewerID:          ref,
		TargetAgentID:     appVer.OwnerAgentID,
		ManifestDigest:    appVer.ManifestDigest,
		AuthoritySnapshot: string(authSnapBytes),
		OperationID:       opID,
		IntentDigest:      intentDigest,
		Action:            actionName,
		InputJSON:         canonicalInput,
		Now:               time.Now().UTC(),
	})
	switch {
	case errors.Is(err, ErrNotFound):
		writeNotFound(w)
		return
	case errors.Is(err, ErrConflict):
		writeError(w, http.StatusConflict, "conflict", "operationId already used with different intent")
		return
	case errors.Is(err, ErrAppVersionStale):
		writeError(w, http.StatusConflict, "stale_version", "a newer version of this artifact has been published")
		return
	case errors.Is(err, ErrAppVersionDisabled):
		writeError(w, http.StatusConflict, "app_disabled", "app version is disabled")
		return
	case errors.Is(err, ErrAppQuotaExceeded):
		writeError(w, http.StatusTooManyRequests, "quota_exceeded", "too many app requests for this artifact")
		return
	case err != nil:
		slog.ErrorContext(ctx, "artifacts: admit app request failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not admit app request")
		return
	}

	if !replayed {
		s.appHost.NotifyAppRequestAdmitted(appVer.OwnerAgentID)
	}
	writeJSON(w, http.StatusAccepted, appCreateRequestResponse{
		ID:       admitted.ID,
		Seq:      admitted.Seq,
		State:    admitted.State,
		Revision: admitted.Revision,
		Deadline: admitted.Deadline.UTC().Format(time.RFC3339),
	})
}

// handleAppModifyRequest implements POST /api/v1/artifacts/{id}/app/modify.
// It admits a Hub-owned reserved modification request ($scion_modify_app) on
// behalf of an authenticated human user who holds write (or admin) grant
// access on the artifact via the existing grant ladder (read < review < write < admin).
func (s *Service) handleAppModifyRequest(w http.ResponseWriter, r *http.Request, id, kind, ref string) {
	ctx := r.Context()
	if kind != PrincipalKindUser {
		writeError(w, http.StatusForbidden, "forbidden", "only authenticated human users may request app modifications")
		return
	}
	raw, ok := readBoundedBody(w, r, maxAppReqBodyBytes)
	if !ok {
		return
	}
	obj, err := decodeStrictJSONObject(raw)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid modify request body")
		return
	}
	for k := range obj {
		switch k {
		case "binding", "mountId", "operationId", "instructions":
		default:
			writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("unknown field %q", k))
			return
		}
	}
	bindingToken, ok := obj["binding"].(string)
	if !ok || bindingToken == "" {
		writeError(w, http.StatusBadRequest, "bad_request", "binding is required")
		return
	}
	mountID, ok := obj["mountId"].(string)
	if !ok || strings.TrimSpace(mountID) == "" || len(mountID) > 128 {
		writeError(w, http.StatusBadRequest, "bad_request", "mountId is required")
		return
	}
	opIDRaw, ok := obj["operationId"].(string)
	if !ok {
		writeError(w, http.StatusBadRequest, "bad_request", "operationId is required")
		return
	}
	if !canonicalID(opIDRaw) {
		writeError(w, http.StatusBadRequest, "bad_request", "operationId must be a canonical lowercase UUID")
		return
	}
	opID := opIDRaw
	instructions, ok := obj["instructions"].(string)
	if !ok || strings.TrimSpace(instructions) == "" {
		writeError(w, http.StatusBadRequest, "invalid_input", "instructions must be a non-empty string")
		return
	}

	b, a, ok := s.readableArtifact(w, r, id)
	if !ok {
		return
	}
	if a.ScopeKind != ScopeKindProject || a.OwnerKind != PrincipalKindAgent {
		writeError(w, http.StatusConflict, "app_disabled", "artifact does not support interactive apps")
		return
	}
	if !s.host.Authorize(ctx, a.ScopeRef, PermissionAppInvoke) {
		writeError(w, http.StatusForbidden, "forbidden", "missing artifact.app.invoke permission")
		return
	}
	access, err := s.canWriteErr(ctx, b, a)
	if err != nil {
		writeGrantsReadFailed(w, r, err)
		return
	}
	if access != accessWriteGrant {
		writeError(w, http.StatusForbidden, "forbidden", "write grant on this artifact is required to request in-app edits")
		return
	}

	claims, err := VerifyAppBinding(s.appHost.AppBindingKeys(), bindingToken)
	switch {
	case errors.Is(err, ErrAppBindingExpired):
		writeError(w, http.StatusConflict, "binding_expired", "app binding expired; reload to refresh")
		return
	case err != nil:
		writeError(w, http.StatusForbidden, "invalid_binding", "app binding is invalid")
		return
	}
	expectedSurface := ExpectedAppSurfaceFromContext(ctx)
	if claims.ViewerID != ref || claims.ArtifactID != a.ID || claims.ProjectID != a.ScopeRef ||
		claims.OwnerAgentID != a.OwnerRef || claims.MountID != mountID || claims.Surface != expectedSurface {
		writeError(w, http.StatusForbidden, "invalid_binding", "app binding does not match current viewer, mount, or artifact")
		return
	}

	appVer, err := b.store.GetAppVersionByID(ctx, claims.VersionID)
	if errors.Is(err, ErrNotFound) {
		writeError(w, http.StatusConflict, "app_disabled", "app version not found")
		return
	}
	if err != nil {
		slog.ErrorContext(ctx, "artifacts: get app version for modify failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not read app version")
		return
	}
	if appVer.DisabledAt != nil || appVer.ArtifactID != a.ID || appVer.Seq != claims.Seq ||
		appVer.ProjectID != a.ScopeRef || appVer.OwnerAgentID != a.OwnerRef ||
		appVer.ManifestDigest != claims.ManifestDigest {
		writeError(w, http.StatusConflict, "app_disabled", "app version is disabled or mismatched")
		return
	}

	modifyContract := ModifyAppActionContract()
	canonicalInput, _, err := ValidateAppPayloadMap(map[string]any{"instructions": instructions}, modifyContract.Input)
	if err != nil {
		if errors.Is(err, ErrAppPayloadTooLarge) {
			writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "modify instructions exceed size limit")
			return
		}
		writeError(w, http.StatusBadRequest, "invalid_input", "modify instructions failed validation")
		return
	}

	intentDigest := ComputeAppIntentDigest(appVer.VersionID, appVer.OwnerAgentID, appVer.ManifestDigest, AppActionModify, canonicalInput)

	_, checkErr := s.appHost.CheckViewerCanInvoke(ctx, a.ScopeRef, appVer.OwnerAgentID, true)
	ownerUnavailable := errors.Is(checkErr, ErrAppAgentTemporarilyUnavailable)
	if checkErr != nil && !ownerUnavailable {
		if errors.Is(checkErr, ErrAppViewerIneligible) {
			writeError(w, http.StatusForbidden, "viewer_ineligible", "viewer identity is not eligible for interactive app actions")
			return
		}
		if errors.Is(checkErr, ErrAppForbidden) {
			writeError(w, http.StatusForbidden, "forbidden", "not authorized to invoke owning agent")
			return
		}
		slog.ErrorContext(ctx, "artifacts: app modify viewer check failed", "error", checkErr)
		writeError(w, http.StatusInternalServerError, "internal", "could not verify invocation authority")
		return
	}

	if ownerUnavailable {
		if _, err := s.appHost.CheckViewerCanInvoke(ctx, a.ScopeRef, appVer.OwnerAgentID, false); err != nil {
			if errors.Is(err, ErrAppViewerIneligible) {
				writeError(w, http.StatusForbidden, "viewer_ineligible", "viewer identity is not eligible for interactive app actions")
				return
			}
			writeError(w, http.StatusForbidden, "forbidden", "not authorized to invoke owning agent")
			return
		}
		existing, gerr := b.store.GetAppRequestByOperation(ctx, a.ID, ref, opID)
		if gerr == nil {
			if existing.IntentDigest != intentDigest {
				writeError(w, http.StatusConflict, "conflict", "operationId already used with different intent")
				return
			}
			writeJSON(w, http.StatusAccepted, appCreateRequestResponse{
				ID:       existing.ID,
				Seq:      existing.Seq,
				State:    existing.State,
				Revision: existing.Revision,
				Deadline: existing.Deadline.UTC().Format(time.RFC3339),
			})
			return
		}
		if !errors.Is(gerr, ErrNotFound) {
			slog.ErrorContext(ctx, "artifacts: lookup app modify request by operation failed", "error", gerr)
			writeError(w, http.StatusInternalServerError, "internal", "could not look up existing app request")
			return
		}
		writeError(w, http.StatusServiceUnavailable, "agent_temporarily_unavailable", "owning agent is not currently running")
		return
	}

	if err := s.appHost.EvaluateAppInputPolicy(ctx, a.ScopeRef, appVer.OwnerAgentID, AppActionModify, canonicalInput); err != nil {
		if errors.Is(err, ErrAppPolicyDenied) {
			writeError(w, http.StatusForbidden, "policy_denied", "modify instructions denied by project message policy")
			return
		}
		slog.ErrorContext(ctx, "artifacts: app modify policy evaluation failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not evaluate message policy")
		return
	}

	authSnap, err := s.appHost.SnapshotViewerAuthority(ctx, a.ScopeRef)
	if err != nil {
		if errors.Is(err, ErrAppViewerIneligible) {
			writeError(w, http.StatusForbidden, "viewer_ineligible", "viewer identity is not eligible for interactive app actions")
			return
		}
		if errors.Is(err, ErrAppForbidden) {
			writeError(w, http.StatusForbidden, "forbidden", "not authorized to invoke owning agent")
			return
		}
		slog.ErrorContext(ctx, "artifacts: snapshot viewer authority for modify failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not snapshot viewer authority")
		return
	}
	authSnapBytes, err := json.Marshal(authSnap)
	if err != nil {
		writeError(w, http.StatusInternalServerError, "internal", "could not encode authority snapshot")
		return
	}

	admitted, replayed, err := b.store.AdmitAppRequest(ctx, AdmitAppRequestInput{
		ArtifactID:        a.ID,
		VersionID:         appVer.VersionID,
		Seq:               appVer.Seq,
		ProjectID:         a.ScopeRef,
		ViewerID:          ref,
		TargetAgentID:     appVer.OwnerAgentID,
		ManifestDigest:    appVer.ManifestDigest,
		AuthoritySnapshot: string(authSnapBytes),
		OperationID:       opID,
		IntentDigest:      intentDigest,
		Action:            AppActionModify,
		InputJSON:         canonicalInput,
		Now:               time.Now().UTC(),
	})
	switch {
	case errors.Is(err, ErrNotFound):
		writeNotFound(w)
		return
	case errors.Is(err, ErrConflict):
		writeError(w, http.StatusConflict, "conflict", "operationId already used with different intent")
		return
	case errors.Is(err, ErrAppVersionStale):
		writeError(w, http.StatusConflict, "stale_version", "a newer version of this artifact has been published")
		return
	case errors.Is(err, ErrAppVersionDisabled):
		writeError(w, http.StatusConflict, "app_disabled", "app version is disabled")
		return
	case errors.Is(err, ErrAppQuotaExceeded):
		writeError(w, http.StatusTooManyRequests, "quota_exceeded", "too many app requests for this artifact")
		return
	case err != nil:
		slog.ErrorContext(ctx, "artifacts: admit app modify request failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not admit app modify request")
		return
	}

	if !replayed {
		s.appHost.NotifyAppRequestAdmitted(appVer.OwnerAgentID)
	}
	writeJSON(w, http.StatusAccepted, appCreateRequestResponse{
		ID:       admitted.ID,
		Seq:      admitted.Seq,
		State:    admitted.State,
		Revision: admitted.Revision,
		Deadline: admitted.Deadline.UTC().Format(time.RFC3339),
	})
}

func (s *Service) authorizeAppViewerRead(w http.ResponseWriter, r *http.Request, id string) (backend, *Artifact, bool) {
	ctx := r.Context()
	b, a, ok := s.readableArtifact(w, r, id)
	if !ok {
		return backend{}, nil, false
	}
	if a.ScopeKind != ScopeKindProject || a.OwnerKind != PrincipalKindAgent {
		writeNotFound(w)
		return backend{}, nil, false
	}
	if !s.host.Authorize(ctx, a.ScopeRef, PermissionAppInvoke) {
		writeError(w, http.StatusForbidden, "forbidden", "missing artifact.app.invoke permission")
		return backend{}, nil, false
	}
	if _, err := s.appHost.CheckViewerCanInvoke(ctx, a.ScopeRef, a.OwnerRef, false); err != nil {
		if errors.Is(err, ErrAppViewerIneligible) {
			writeError(w, http.StatusForbidden, "viewer_ineligible", "viewer identity is not eligible for interactive app actions")
			return backend{}, nil, false
		}
		if errors.Is(err, ErrAppForbidden) {
			writeError(w, http.StatusForbidden, "forbidden", "not authorized to invoke owning agent")
			return backend{}, nil, false
		}
		slog.ErrorContext(ctx, "artifacts: app viewer read check failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not verify invocation authority")
		return backend{}, nil, false
	}
	return b, a, true
}

func (s *Service) authorizeAppOwnerAgent(w http.ResponseWriter, r *http.Request, id, agentID, homeScope string) (backend, *Artifact, bool) {
	ctx := r.Context()
	b, a, ok := s.readableArtifact(w, r, id)
	if !ok {
		return backend{}, nil, false
	}
	if a.ScopeKind != ScopeKindProject || homeScope != a.ScopeRef ||
		a.OwnerKind != PrincipalKindAgent || a.OwnerRef != agentID {
		writeError(w, http.StatusForbidden, "forbidden", "caller is not the owning agent in this project")
		return backend{}, nil, false
	}
	if !s.host.Authorize(ctx, a.ScopeRef, PermissionRead) || !s.host.Authorize(ctx, a.ScopeRef, PermissionAppRespond) {
		writeError(w, http.StatusForbidden, "forbidden", "missing project:artifact:app:respond scope")
		return backend{}, nil, false
	}
	return b, a, true
}

func (s *Service) revalidateAppRequestViewer(ctx context.Context, b backend, a *Artifact, req *AppRequest, now time.Time) (int, string, string, bool) {
	if req.AuthoritySnapshot == "" {
		return http.StatusForbidden, "authority_revoked", "originating viewer authority snapshot missing", false
	}
	var snap AppAuthoritySnapshot
	if err := json.Unmarshal([]byte(req.AuthoritySnapshot), &snap); err != nil {
		return http.StatusForbidden, "authority_revoked", "originating viewer authority snapshot invalid", false
	}
	allowed, tempErr := s.appHost.RevalidateDeferredViewer(ctx, a.ScopeRef, req.TargetAgentID, snap)
	if tempErr != nil {
		return http.StatusServiceUnavailable, "temporarily_unavailable", "could not revalidate viewer authority", false
	}
	if !allowed {
		_, _ = b.store.FailOrCancelAppRequest(ctx, req.ID, 0, AppRequestStateCanceled, AppErrorAuthorityRevoked, now)
		s.NotifyAppRequestChanged(req.ID)
		return http.StatusForbidden, "authority_revoked", "originating viewer is no longer authorized", false
	}
	return 0, "", "", true
}

func (s *Service) handleAppGetRequest(w http.ResponseWriter, r *http.Request, id, reqID, kind, ref, homeScope string) {
	ctx := r.Context()
	now := time.Now().UTC()

	if kind == PrincipalKindUser {
		b, a, ok := s.authorizeAppViewerRead(w, r, id)
		if !ok {
			return
		}
		req, err := b.store.GetAppRequest(ctx, a.ID, reqID)
		if errors.Is(err, ErrNotFound) || (err == nil && req.ViewerID != ref) {
			writeNotFound(w)
			return
		}
		if err != nil {
			slog.ErrorContext(ctx, "artifacts: get app request failed", "error", err)
			writeError(w, http.StatusInternalServerError, "internal", "could not read app request")
			return
		}
		if req.ScrubbedAt != nil {
			writeError(w, http.StatusGone, "record_expired", "app request payload has expired")
			return
		}
		appVer, err := b.store.GetAppVersionByID(ctx, req.VersionID)
		if errors.Is(err, ErrNotFound) {
			writeNotFound(w)
			return
		}
		if err != nil {
			slog.ErrorContext(ctx, "artifacts: get app version for viewer read failed", "error", err)
			writeError(w, http.StatusInternalServerError, "internal", "could not read app version")
			return
		}
		if appVer.ProjectID != a.ScopeRef {
			writeError(w, http.StatusForbidden, "forbidden", "app version belongs to another project")
			return
		}
		writeJSON(w, http.StatusOK, projectViewerAppRequest(req, a.CurrentSeq, now))
		return
	}

	if kind == PrincipalKindAgent {
		b, a, ok := s.authorizeAppOwnerAgent(w, r, id, ref, homeScope)
		if !ok {
			return
		}
		// Read first to check existence, scrub, and originating viewer authority
		// before mutating claimed -> sent.
		existing, err := b.store.GetAppRequest(ctx, a.ID, reqID)
		if errors.Is(err, ErrNotFound) || (err == nil && existing.TargetAgentID != ref) {
			writeNotFound(w)
			return
		}
		if err != nil {
			slog.ErrorContext(ctx, "artifacts: agent get app request failed", "error", err)
			writeError(w, http.StatusInternalServerError, "internal", "could not read app request")
			return
		}
		if existing.ScrubbedAt != nil {
			writeError(w, http.StatusGone, "record_expired", "app request payload has expired")
			return
		}
		appVer, err := b.store.GetAppVersionByID(ctx, existing.VersionID)
		if err != nil || appVer.DisabledAt != nil || appVer.ProjectID != a.ScopeRef || appVer.OwnerAgentID != ref {
			writeError(w, http.StatusConflict, "app_disabled", "app version is disabled")
			return
		}
		if IsTerminalAppRequestState(existing.State) {
			writeJSON(w, http.StatusOK, appAgentTerminalProjection{
				ID:       existing.ID,
				Seq:      existing.Seq,
				State:    existing.State,
				Revision: existing.Revision,
			})
			return
		}
		if status, code, msg, ok := s.revalidateAppRequestViewer(ctx, b, a, existing, now); !ok {
			writeError(w, status, code, msg)
			return
		}

		req, err := b.store.FetchAppRequestForOwner(ctx, a.ID, reqID, ref, now)
		switch {
		case errors.Is(err, ErrNotFound):
			writeNotFound(w)
			return
		case errors.Is(err, ErrConflict):
			writeError(w, http.StatusConflict, "conflict", "request is not in active delivery")
			return
		case errors.Is(err, ErrAppRequestExpired):
			writeError(w, http.StatusConflict, "request_expired", "app request deadline has passed")
			return
		case err != nil:
			slog.ErrorContext(ctx, "artifacts: agent fetch app request failed", "error", err)
			writeError(w, http.StatusInternalServerError, "internal", "could not fetch app request")
			return
		}
		if IsTerminalAppRequestState(req.State) {
			writeJSON(w, http.StatusOK, appAgentTerminalProjection{
				ID:       req.ID,
				Seq:      req.Seq,
				State:    req.State,
				Revision: req.Revision,
			})
			return
		}
		writeJSON(w, http.StatusOK, appAgentActiveProjection{
			ID:       req.ID,
			Seq:      req.Seq,
			Action:   req.Action,
			Input:    json.RawMessage(req.InputJSON),
			State:    req.State,
			Revision: req.Revision,
			Deadline: req.Deadline.UTC().Format(time.RFC3339),
		})
		return
	}

	writeError(w, http.StatusForbidden, "forbidden", "caller not permitted")
}

func (s *Service) handleAppListRequests(w http.ResponseWriter, r *http.Request, id, kind, ref string) {
	ctx := r.Context()
	if kind != PrincipalKindUser {
		writeError(w, http.StatusForbidden, "forbidden", "only viewers may list app request history")
		return
	}
	b, a, ok := s.authorizeAppViewerRead(w, r, id)
	if !ok {
		return
	}
	q := r.URL.Query()
	verStr := q.Get("version")
	seq, err := strconv.Atoi(verStr)
	if err != nil || seq <= 0 {
		writeError(w, http.StatusBadRequest, "bad_request", "version query parameter must be a positive integer")
		return
	}
	limit := 20
	if limStr := q.Get("limit"); limStr != "" {
		n, err := strconv.Atoi(limStr)
		if err != nil || n <= 0 || n > 50 {
			writeError(w, http.StatusBadRequest, "bad_request", "limit must be between 1 and 50")
			return
		}
		limit = n
	}

	cursorBinding := fmt.Sprintf("app-history:%s:%d:%s", a.ID, seq, ref)
	var beforeAt *time.Time
	var beforeID string
	if cur := q.Get("cursor"); cur != "" {
		pos, err := s.host.OpenCursor(ctx, cur, cursorBinding)
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_cursor", "cursor is invalid or expired")
			return
		}
		parts := strings.SplitN(pos, "|", 2)
		if len(parts) != 2 {
			writeError(w, http.StatusBadRequest, "invalid_cursor", "cursor is malformed")
			return
		}
		ts, err := time.Parse(time.RFC3339Nano, parts[0])
		if err != nil {
			writeError(w, http.StatusBadRequest, "invalid_cursor", "cursor timestamp is malformed")
			return
		}
		beforeAt = &ts
		beforeID = parts[1]
	}

	appVer, err := b.store.GetAppVersion(ctx, a.ID, seq)
	if errors.Is(err, ErrNotFound) {
		writeJSON(w, http.StatusOK, appViewerHistoryResponse{Requests: []appViewerRequestProjection{}})
		return
	}
	if err != nil {
		slog.ErrorContext(ctx, "artifacts: list app requests get version failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not read app version")
		return
	}
	if appVer.ProjectID != a.ScopeRef {
		writeError(w, http.StatusForbidden, "forbidden", "app version belongs to another project")
		return
	}

	rows, hasMore, err := b.store.ListViewerAppRequests(ctx, a.ID, appVer.VersionID, ref, limit, beforeAt, beforeID)
	if err != nil {
		slog.ErrorContext(ctx, "artifacts: list viewer app requests failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not list app requests")
		return
	}
	now := time.Now().UTC()
	out := make([]appViewerRequestProjection, 0, len(rows))
	for i := range rows {
		if rows[i].ScrubbedAt != nil {
			continue
		}
		out = append(out, projectViewerAppRequest(&rows[i], a.CurrentSeq, now))
	}
	var nextCursor string
	if hasMore && len(rows) > 0 {
		last := rows[len(rows)-1]
		pos := last.CreatedAt.UTC().Format(time.RFC3339Nano) + "|" + last.ID
		if sealed, serr := s.host.SealCursor(ctx, pos, cursorBinding); serr == nil {
			nextCursor = sealed
		}
	}
	writeJSON(w, http.StatusOK, appViewerHistoryResponse{Requests: out, NextCursor: nextCursor})
}

func (s *Service) handleAppWaitRequest(w http.ResponseWriter, r *http.Request, id, reqID, kind, ref string) {
	ctx := r.Context()
	if kind != PrincipalKindUser {
		writeError(w, http.StatusForbidden, "forbidden", "only viewers may wait on app requests")
		return
	}
	afterStr := r.URL.Query().Get("after")
	afterRev := 0
	if afterStr != "" {
		n, err := strconv.Atoi(afterStr)
		if err != nil || n < 0 {
			writeError(w, http.StatusBadRequest, "bad_request", "after must be a non-negative integer")
			return
		}
		afterRev = n
	}

	b, a, ok := s.authorizeAppViewerRead(w, r, id)
	if !ok {
		return
	}
	req, err := b.store.GetAppRequest(ctx, a.ID, reqID)
	if errors.Is(err, ErrNotFound) || (err == nil && req.ViewerID != ref) {
		writeNotFound(w)
		return
	}
	if err != nil {
		slog.ErrorContext(ctx, "artifacts: wait get app request failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not read app request")
		return
	}
	if req.ScrubbedAt != nil {
		writeError(w, http.StatusGone, "record_expired", "app request payload has expired")
		return
	}
	appVer, err := b.store.GetAppVersionByID(ctx, req.VersionID)
	if errors.Is(err, ErrNotFound) {
		writeNotFound(w)
		return
	}
	if err != nil {
		slog.ErrorContext(ctx, "artifacts: wait get app version failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not read app version")
		return
	}
	if appVer.ProjectID != a.ScopeRef {
		writeError(w, http.StatusForbidden, "forbidden", "app version belongs to another project")
		return
	}
	if req.Revision > afterRev {
		writeJSON(w, http.StatusOK, projectViewerAppRequest(req, a.CurrentSeq, time.Now().UTC()))
		return
	}

	if s.appWaits == nil {
		s.appWaits = newAppWaitTracker()
	}
	release, wakeCh, acquired := s.appWaits.acquire(ref, reqID)
	if !acquired {
		writeError(w, http.StatusTooManyRequests, "wait_already_active", "another wait is already active for this request")
		return
	}
	defer release()

	timer := time.NewTimer(appWaitMaxDuration)
	defer timer.Stop()
	ticker := time.NewTicker(appWaitPollInterval)
	defer ticker.Stop()

	for {
		select {
		case <-ctx.Done():
			// Disconnect never cancels work.
			return
		case <-timer.C:
			// Recheck authority immediately before returning.
			if !s.appFeatureEnabled(ctx) {
				writeError(w, http.StatusNotFound, "experiment_disabled", "interactive artifact apps are not enabled")
				return
			}
			_, curArt, ok := s.authorizeAppViewerRead(w, r, id)
			if !ok {
				return
			}
			if appVer.ProjectID != curArt.ScopeRef {
				writeError(w, http.StatusForbidden, "forbidden", "app version belongs to another project")
				return
			}
			w.Header().Set("Cache-Control", "private, no-store")
			w.WriteHeader(http.StatusNoContent)
			return
		case <-wakeCh:
		case <-ticker.C:
		}

		if !s.appFeatureEnabled(ctx) {
			writeError(w, http.StatusNotFound, "experiment_disabled", "interactive artifact apps are not enabled")
			return
		}
		cur, err := b.store.GetAppRequest(ctx, a.ID, reqID)
		if errors.Is(err, ErrNotFound) || (err == nil && cur.ViewerID != ref) {
			writeNotFound(w)
			return
		}
		if err != nil {
			slog.ErrorContext(ctx, "artifacts: wait poll app request failed", "error", err)
			writeError(w, http.StatusInternalServerError, "internal", "could not read app request")
			return
		}
		now := time.Now().UTC()
		if cur.Revision > afterRev || (!IsTerminalAppRequestState(cur.State) && !cur.Deadline.After(now)) {
			// Recheck authority immediately before returning changed projection.
			_, curArt, ok := s.authorizeAppViewerRead(w, r, id)
			if !ok {
				return
			}
			if appVer.ProjectID != curArt.ScopeRef {
				writeError(w, http.StatusForbidden, "forbidden", "app version belongs to another project")
				return
			}
			if cur.ScrubbedAt != nil {
				writeError(w, http.StatusGone, "record_expired", "app request payload has expired")
				return
			}
			writeJSON(w, http.StatusOK, projectViewerAppRequest(cur, curArt.CurrentSeq, now))
			return
		}
	}
}

func (s *Service) handleAppRespondRequest(w http.ResponseWriter, r *http.Request, id, reqID, kind, ref, homeScope string) {
	ctx := r.Context()
	if kind != PrincipalKindAgent {
		writeError(w, http.StatusForbidden, "forbidden", "only the owning agent may respond to app requests")
		return
	}
	raw, ok := readBoundedBody(w, r, maxAppRespBodyBytes)
	if !ok {
		return
	}
	obj, err := decodeStrictJSONObject(raw)
	if err != nil {
		writeError(w, http.StatusBadRequest, "bad_request", "invalid response body")
		return
	}
	for k := range obj {
		if k != "result" && k != "error" && k != "state" {
			writeError(w, http.StatusBadRequest, "bad_request", fmt.Sprintf("unknown field %q", k))
			return
		}
	}
	rawResult, hasResult := obj["result"]
	rawErr, hasErr := obj["error"]
	rawState, hasState := obj["state"]
	if hasResult == hasErr {
		writeError(w, http.StatusBadRequest, "bad_request", "provide exactly one of result or error")
		return
	}
	// SEC-12473-3: forbid combining "state" with "error".
	if hasState && hasErr {
		writeError(w, http.StatusBadRequest, "bad_request", "state cannot be combined with error")
		return
	}

	var resultMap map[string]any
	var stateMap map[string]any
	var errCode string
	if hasResult {
		m, ok := rawResult.(map[string]any)
		if !ok {
			writeError(w, http.StatusBadRequest, "bad_request", "result must be a JSON object")
			return
		}
		resultMap = m
	} else {
		code, ok := rawErr.(string)
		if !ok || code != AppErrorCannotAnswer {
			writeError(w, http.StatusBadRequest, "bad_request", "error must be \"cannot_answer\"")
			return
		}
		errCode = code
	}
	if hasState {
		m, ok := rawState.(map[string]any)
		if !ok {
			writeError(w, http.StatusBadRequest, "bad_request", "state must be a JSON object")
			return
		}
		stateMap = m
	}

	b, a, ok := s.authorizeAppOwnerAgent(w, r, id, ref, homeScope)
	if !ok {
		return
	}
	now := time.Now().UTC()
	existing, err := b.store.GetAppRequest(ctx, a.ID, reqID)
	if errors.Is(err, ErrNotFound) || (err == nil && existing.TargetAgentID != ref) {
		writeNotFound(w)
		return
	}
	if err != nil {
		slog.ErrorContext(ctx, "artifacts: respond get app request failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not read app request")
		return
	}
	if existing.ScrubbedAt != nil {
		writeError(w, http.StatusGone, "record_expired", "app request payload has expired")
		return
	}
	appVer, err := b.store.GetAppVersionByID(ctx, existing.VersionID)
	if err != nil || appVer.DisabledAt != nil || appVer.ProjectID != a.ScopeRef || appVer.OwnerAgentID != ref {
		writeError(w, http.StatusConflict, "app_disabled", "app version is disabled")
		return
	}
	// Only revalidate originating viewer authority on active (non-terminal)
	// requests. For already-terminal requests, identical idempotent replays
	// return 200 (and conflicting payloads return 409) without failing on
	// post-completion viewer access loss, matching GET terminal behavior.
	if !IsTerminalAppRequestState(existing.State) {
		if status, code, msg, ok := s.revalidateAppRequestViewer(ctx, b, a, existing, now); !ok {
			writeError(w, status, code, msg)
			return
		}
	}

	var canonicalResult string
	var canonicalState string
	var stateWrite *AppStateWrite
	if hasResult {
		var action AppActionContract
		var contract *AppManifestContract
		if existing.Action == AppActionModify {
			if hasState {
				writeError(w, http.StatusBadRequest, "bad_request", "state updates are not supported on modify responses; use PUT /app/state against the new version")
				return
			}
			action = ModifyAppActionContract()
		} else {
			var cerr error
			contract, cerr = appVer.ParseContract()
			if cerr != nil {
				writeError(w, http.StatusInternalServerError, "internal", "stored app contract is invalid")
				return
			}
			var found bool
			action, found = contract.ActionByName(existing.Action)
			if !found {
				writeError(w, http.StatusInternalServerError, "internal", "action missing from stored contract")
				return
			}
		}
		canonicalResult, _, err = ValidateAppPayloadMap(resultMap, action.Output)
		if err != nil {
			if IsAppSelfTestViewer(existing.ViewerID) {
				code := "invalid_output"
				if errors.Is(err, ErrAppPayloadTooLarge) {
					code = "payload_too_large"
				}
				s.recordAppSelfTestError(reqID, code, err.Error())
			}
			if errors.Is(err, ErrAppPayloadTooLarge) {
				writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "response result exceeds size limit")
				return
			}
			writeError(w, http.StatusBadRequest, "invalid_output", "response result failed output schema validation")
			return
		}
		if hasState {
			if contract.State == nil {
				if IsAppSelfTestViewer(existing.ViewerID) {
					s.recordAppSelfTestError(reqID, "state_not_configured", "app does not declare a state schema")
				}
				writeError(w, http.StatusConflict, "state_not_configured", "app does not declare a state schema")
				return
			}
			canonicalState, _, err = ValidateAppStatePayloadMap(stateMap, contract.State.Fields)
			if err != nil {
				if IsAppSelfTestViewer(existing.ViewerID) {
					code := "invalid_state"
					if errors.Is(err, ErrAppPayloadTooLarge) {
						code = "payload_too_large"
					}
					s.recordAppSelfTestError(reqID, code, err.Error())
				}
				if errors.Is(err, ErrAppPayloadTooLarge) {
					writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "response state exceeds size limit")
					return
				}
				writeError(w, http.StatusBadRequest, "invalid_state", "response state failed state schema validation")
				return
			}
			if !IsAppSelfTestViewer(existing.ViewerID) {
				stateWrite = &AppStateWrite{
					Scope:              contract.State.Scope,
					CanonicalStateJSON: canonicalState,
					ExpectedVersionID:  existing.VersionID,
				}
			}
		}
	}

	respDigest := ComputeAppResponseDigest(canonicalResult, errCode, canonicalState)
	updated, _, err := b.store.RespondAppRequestWithState(ctx, a.ID, reqID, ref, canonicalResult, errCode, respDigest, stateWrite, now)
	switch {
	case errors.Is(err, ErrNotFound):
		writeNotFound(w)
		return
	case errors.Is(err, ErrAppVersionStale):
		writeError(w, http.StatusConflict, "stale_version", "a newer version of this artifact was published")
		return
	case errors.Is(err, ErrAppVersionDisabled):
		writeError(w, http.StatusConflict, "app_disabled", "app version is disabled")
		return
	case errors.Is(err, ErrAppStateNotConfigured):
		writeError(w, http.StatusConflict, "state_not_configured", "app does not declare a state schema")
		return
	case errors.Is(err, ErrConflict):
		writeError(w, http.StatusConflict, "conflict", "request is not in active delivery or already answered with different content")
		return
	case errors.Is(err, ErrAppRequestExpired):
		writeError(w, http.StatusConflict, "request_expired", "app request deadline has passed")
		return
	case err != nil:
		slog.ErrorContext(ctx, "artifacts: respond app request failed", "error", err)
		writeError(w, http.StatusInternalServerError, "internal", "could not save app response")
		return
	}

	s.NotifyAppRequestChanged(updated.ID)
	receipt := appRespondReceipt{
		ID:       updated.ID,
		Seq:      updated.Seq,
		State:    updated.State,
		Revision: updated.Revision,
	}
	if updated.CompletedAt != nil {
		receipt.CompletedAt = updated.CompletedAt.UTC().Format(time.RFC3339)
	}
	writeJSON(w, http.StatusOK, receipt)
}
