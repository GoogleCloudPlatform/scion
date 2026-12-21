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
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/secret"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Agent-written user-scope secrets wait for the owning user's approval
// before they are delivered. The agent route records them in the pending
// secret store (never in the secrets table every delivery path reads), and
// the owner lists, approves or rejects them through the endpoints below.

// pendingSecretState is the state reported for a pending secret.
const pendingSecretState = "pending"

// pendingSecretsPath is the prefix of the owner's pending secret endpoints.
const pendingSecretsPath = "/api/v1/pending-secrets"

// pendingSecretHeldByOtherAgentMessage is the refusal for a write to a name
// another agent's pending secret holds. It names neither that agent nor its
// project.
const pendingSecretHeldByOtherAgentMessage = "A pending secret with this name is awaiting the owner's decision. " +
	"It cannot be replaced until the owner approves or rejects it."

// pendingSecretExistingChangedMessage is the refusal of an approval when
// the approved secret of the same name changed after the agent wrote the
// pending secret.
const pendingSecretExistingChangedMessage = "The existing secret with this name changed after the agent saved this pending secret. " +
	"Reject it and have the agent save it again."

// pendingSecretRefusedHeldByOtherAgent is the audit reason of a write
// refused because another agent's pending secret holds the name. A write
// over a cap is refused with reason "cap_agent" or "cap_owner".
const pendingSecretRefusedHeldByOtherAgent = "held_by_other_agent"

// pendingSecretCapMessage is the refusal for a write over a pending secret
// cap.
func pendingSecretCapMessage(e *store.PendingSecretCapError) string {
	if e.Cap == store.PendingSecretCapAgent {
		return fmt.Sprintf("This agent already has %d secrets awaiting the owner's approval. "+
			"Ask the owner to approve or reject them before saving more.", e.Limit)
	}
	return fmt.Sprintf("The owner already has %d secrets awaiting approval. "+
		"Ask the owner to approve or reject them before saving more.", e.Limit)
}

// AgentPendingSecretResponse is the 202 Accepted body of an agent's
// user-scope secret write.
type AgentPendingSecretResponse struct {
	Key              string    `json:"key"`
	Scope            string    `json:"scope"`
	State            string    `json:"state"`
	PendingID        string    `json:"pendingId"`
	ExpiresAt        time.Time `json:"expiresAt"`
	ReplacesExisting bool      `json:"replacesExisting"`
	Message          string    `json:"message"`
}

// PendingSecretView is one pending secret as the owner sees it: metadata
// and provenance, never the value or its backend reference.
type PendingSecretView struct {
	ID               string    `json:"id"`
	Key              string    `json:"key"`
	Type             string    `json:"type"`
	Target           string    `json:"target"`
	Scope            string    `json:"scope"`
	AllowProgeny     bool      `json:"allowProgeny"`
	InjectionMode    string    `json:"injectionMode,omitempty"`
	Description      string    `json:"description,omitempty"`
	ValueLen         int       `json:"valueLen"`
	AgentID          string    `json:"agentId"`
	AgentSlug        string    `json:"agentSlug"`
	ProjectID        string    `json:"projectId"`
	ProjectName      string    `json:"projectName"`
	Created          time.Time `json:"created"`
	Updated          time.Time `json:"updated"`
	ExpiresAt        time.Time `json:"expiresAt"`
	ReplacesExisting bool      `json:"replacesExisting"`
	ReplacesSecretID string    `json:"replacesSecretId,omitempty"`
	ReplacesVersion  int       `json:"replacesVersion,omitempty"`
	State            string    `json:"state"`
}

// ListPendingSecretsResponse is the body of GET /api/v1/pending-secrets.
type ListPendingSecretsResponse struct {
	PendingSecrets []PendingSecretView `json:"pendingSecrets"`
}

// ApprovePendingSecretRequest is the optional body of an approval. The
// approval always writes the user-scope secret the agent asked for; the
// only change the owner can make is turning progeny access off.
type ApprovePendingSecretRequest struct {
	AllowProgeny *bool `json:"allowProgeny,omitempty"`
}

// PendingSecretDecisionResponse is the body of an approval or rejection.
type PendingSecretDecisionResponse struct {
	ID    string `json:"id"`
	Key   string `json:"key"`
	Scope string `json:"scope"`
	State string `json:"state"` // "approved" or "rejected"
}

// RevealPendingSecretResponse is the body of a reveal: the held value of
// one of the owner's pending secrets, base64-encoded (a file secret may
// hold any bytes). It is sent with Cache-Control: no-store.
type RevealPendingSecretResponse struct {
	ID       string `json:"id"`
	Key      string `json:"key"`
	Type     string `json:"type"`
	Target   string `json:"target"`
	Value    string `json:"value"`
	Encoding string `json:"encoding"` // always "base64"
}

func pendingSecretToView(p store.PendingSecret) PendingSecretView {
	return PendingSecretView{
		ID:               p.ID,
		Key:              p.Key,
		Type:             p.SecretType,
		Target:           p.Target,
		Scope:            p.Scope,
		AllowProgeny:     p.AllowProgeny,
		InjectionMode:    p.InjectionMode,
		Description:      p.Description,
		ValueLen:         p.ValueLen,
		AgentID:          p.AgentID,
		AgentSlug:        p.AgentSlug,
		ProjectID:        p.ProjectID,
		ProjectName:      p.ProjectName,
		Created:          p.Created,
		Updated:          p.Updated,
		ExpiresAt:        p.ExpiresAt,
		ReplacesExisting: p.ReplacesSecretID != "",
		ReplacesSecretID: p.ReplacesSecretID,
		ReplacesVersion:  p.ReplacesVersion,
		State:            pendingSecretState,
	}
}

// agentWritePendingUserSecret records an agent's user-scope secret write as
// a pending secret for the owner (ownerID) to approve, and answers 202. It
// never writes the secrets table, so the request's force flag has no effect
// here: an existing approved secret of the same name stays in effect and
// the pending secret records that it would replace it.
//
// The provenance (agent, project, time) comes from the verified agent token
// (agentID, projectID, ownerID) and the server clock; the slug and project
// name are snapshots looked up by those IDs.
func (s *Server) agentWritePendingUserSecret(w http.ResponseWriter, r *http.Request, agentID, projectID, ownerID, key string, value []byte, secretType, target string, allowProgeny bool) {
	ctx := r.Context()

	agentSlug, projectName, err := s.pendingSecretProvenanceNames(ctx, agentID, projectID)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	var replacesID string
	var replacesVersion int
	existing, err := s.secretBackend.GetMeta(ctx, key, store.ScopeUser, ownerID)
	switch {
	case err == nil:
		if existing.SecretType == store.SecretTypeInternal {
			writeError(w, http.StatusConflict, ErrCodeInternalSecret,
				"internal secrets cannot be modified or deleted through the secrets API", nil)
			return
		}
		replacesID, replacesVersion = existing.ID, existing.Version
	case errors.Is(err, store.ErrNotFound):
		if s.refuseInternalSecretMutation(w, ctx, key, store.ScopeUser, ownerID) {
			return
		}
	default:
		writeErrorFromErr(w, err, "")
		return
	}
	if rejectWebhookEndpointReservedSecretWrite(w, key) {
		return
	}
	if rejectJiraReservedSecretWrite(w, key) {
		return
	}
	if rejectVoiceReservedSecretWrite(w, key) {
		return
	}

	refused := &store.PendingSecret{
		Key:          key,
		SecretType:   secretType,
		Target:       target,
		Scope:        store.ScopeUser,
		ScopeID:      ownerID,
		AllowProgeny: allowProgeny,
		ValueLen:     len(value),
		AgentID:      agentID,
		ProjectID:    projectID,
	}

	// A cheap check of the caps before the value is held, so a write over a
	// cap stores and releases nothing. The store's check in the write
	// transaction below is the authoritative one.
	if rows, err := s.store.ListPendingSecretsByOwner(ctx, store.ScopeUser, ownerID); err == nil {
		if capErr := pendingSecretCapPrecheck(rows, agentID, key, time.Now()); capErr != nil {
			s.refusePendingSecretOverCap(w, ctx, refused, capErr)
			return
		}
	}

	pendingID := api.NewUUID()
	var predictedRef string
	if predictor, ok := s.secretBackend.(secret.PendingRefPredictor); ok {
		var predErr error
		predictedRef, predErr = predictor.PredictPendingRef(pendingID)
		if predErr != nil {
			writeErrorFromErr(w, predErr, "")
			return
		}
		if isExternalPendingRef(predictedRef) {
			if err := s.store.RecordPendingSecretHeldRef(ctx, &store.PendingSecretHeldRef{
				PendingID: pendingID,
				ValueRef:  predictedRef,
				CreatedAt: time.Now().UTC(),
			}); err != nil {
				writeErrorFromErr(w, err, "")
				return
			}
		}
	}

	ref, err := s.secretBackend.HoldPending(ctx, pendingID, value)
	if err != nil {
		if predictedRef != "" {
			s.dropPendingValues(ctx, []string{predictedRef})
		}
		writeErrorFromErr(w, err, "")
		return
	}
	if ref != predictedRef && isExternalPendingRef(ref) {
		if err := s.store.RecordPendingSecretHeldRef(ctx, &store.PendingSecretHeldRef{
			PendingID: pendingID,
			ValueRef:  ref,
			CreatedAt: time.Now().UTC(),
		}); err != nil {
			s.dropPendingValues(ctx, []string{ref})
			writeErrorFromErr(w, err, "")
			return
		}
	}

	res, err := s.store.CreateOrReplacePendingSecret(ctx, &store.PendingSecret{
		ID:               pendingID,
		Key:              key,
		SecretType:       secretType,
		Target:           target,
		Scope:            store.ScopeUser,
		ScopeID:          ownerID,
		AllowProgeny:     allowProgeny,
		ValueRef:         ref,
		ValueLen:         len(value),
		AgentID:          agentID,
		AgentSlug:        agentSlug,
		ProjectID:        projectID,
		ProjectName:      projectName,
		ReplacesSecretID: replacesID,
		ReplacesVersion:  replacesVersion,
	}, time.Now())
	if err != nil {
		// The held value was never recorded; release it.
		s.dropPendingValues(ctx, []string{ref})
		s.auditRefusedPendingWrite(ctx, refused, err)
		writePendingSecretWriteError(w, key, err)
		return
	}
	// The write has committed: release the values of the rows it removed
	// (this agent's earlier pending write, or an expired one).
	s.dropPendingValues(ctx, res.DroppedValueRefs)

	eventType := PendingSecretEventCreate
	if res.Replaced {
		eventType = PendingSecretEventReplace
	}
	s.auditPendingSecret(ctx, eventType, res.Secret, PendingSecretActorAgent, agentID, "")
	s.notifyPendingSecret(ctx, res.Secret)

	writeJSON(w, http.StatusAccepted, AgentPendingSecretResponse{
		Key:              key,
		Scope:            store.ScopeUser,
		State:            pendingSecretState,
		PendingID:        res.Secret.ID,
		ExpiresAt:        res.Secret.ExpiresAt,
		ReplacesExisting: res.Secret.ReplacesSecretID != "",
		Message:          "awaiting user approval",
	})
}

// writePendingSecretWriteError answers a failed pending secret write: a
// name another agent's pending secret holds is a 409 that names neither
// that agent nor its project, a write over a pending secret cap is a 429
// (secret_pending_cap, details cap and limit), and a write that kept
// losing to concurrent writes of the same name is a retryable 503.
func writePendingSecretWriteError(w http.ResponseWriter, key string, err error) {
	var capErr *store.PendingSecretCapError
	switch {
	case errors.Is(err, store.ErrPendingSecretHeldByOtherAgent):
		writeError(w, http.StatusConflict, ErrCodeSecretPendingHeldByOtherAgent,
			pendingSecretHeldByOtherAgentMessage, map[string]interface{}{
				"key":   key,
				"scope": store.ScopeUser,
			})
	case errors.Is(err, store.ErrTransient):
		writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable,
			"The save conflicted with a concurrent save of the same name and stored nothing. Retry it.", nil)
	case errors.As(err, &capErr):
		writeError(w, http.StatusTooManyRequests, ErrCodeSecretPendingCap,
			pendingSecretCapMessage(capErr), map[string]interface{}{
				"key":   key,
				"scope": store.ScopeUser,
				"cap":   capErr.Cap,
				"limit": capErr.Limit,
			})
	default:
		writeErrorFromErr(w, err, "")
	}
}

// auditRefusedPendingWrite logs a secret_pending_refused event for a
// write the store refused because another agent's pending secret holds
// the name or a cap is reached. Other errors are not refusals and are not
// logged here.
func (s *Server) auditRefusedPendingWrite(ctx context.Context, refused *store.PendingSecret, err error) {
	var capErr *store.PendingSecretCapError
	switch {
	case errors.Is(err, store.ErrPendingSecretHeldByOtherAgent):
		s.auditPendingSecret(ctx, PendingSecretEventRefused, refused,
			PendingSecretActorAgent, refused.AgentID, pendingSecretRefusedHeldByOtherAgent)
	case errors.As(err, &capErr):
		s.auditPendingSecret(ctx, PendingSecretEventRefused, refused,
			PendingSecretActorAgent, refused.AgentID, "cap_"+capErr.Cap)
	}
}

// pendingSecretCapPrecheck returns the cap a new pending secret key by
// agentID would exceed, judged from the owner's rows, or nil. A live row
// of the same key by the same agent is a replacement, which never counts
// again; any other live row of the key is left to the store to decide.
// The result is advisory: the store checks the caps again in the write
// transaction.
func pendingSecretCapPrecheck(rows []store.PendingSecret, agentID, key string, now time.Time) *store.PendingSecretCapError {
	agentCount, ownerCount := 0, 0
	for _, row := range rows {
		if row.Expired(now) {
			continue
		}
		if row.Key == key {
			return nil
		}
		ownerCount++
		if row.AgentID == agentID {
			agentCount++
		}
	}
	if agentCount >= store.PendingSecretAgentCap {
		return &store.PendingSecretCapError{Cap: store.PendingSecretCapAgent, Limit: store.PendingSecretAgentCap}
	}
	if ownerCount >= store.PendingSecretOwnerCap {
		return &store.PendingSecretCapError{Cap: store.PendingSecretCapOwner, Limit: store.PendingSecretOwnerCap}
	}
	return nil
}

// refusePendingSecretOverCap audits and answers a write over a pending
// secret cap (429 secret_pending_cap).
func (s *Server) refusePendingSecretOverCap(w http.ResponseWriter, ctx context.Context, refused *store.PendingSecret, capErr *store.PendingSecretCapError) {
	s.auditRefusedPendingWrite(ctx, refused, capErr)
	writePendingSecretWriteError(w, refused.Key, capErr)
}

// pendingSecretProvenanceNames returns the writing agent's slug and its
// project's name at write time, falling back to the IDs when a record has
// no name, so the pending secret stays readable after either is deleted.
func (s *Server) pendingSecretProvenanceNames(ctx context.Context, agentID, projectID string) (agentSlug, projectName string, err error) {
	agentSlug, projectName = agentID, projectID
	agent, err := s.store.GetAgent(ctx, agentID)
	switch {
	case err == nil:
		if agent.Slug != "" {
			agentSlug = agent.Slug
		} else if agent.Name != "" {
			agentSlug = agent.Name
		}
	case errors.Is(err, store.ErrNotFound):
	default:
		return "", "", err
	}
	project, err := s.store.GetProject(ctx, projectID)
	switch {
	case err == nil:
		if project.Name != "" {
			projectName = project.Name
		}
	case errors.Is(err, store.ErrNotFound):
	default:
		return "", "", err
	}
	return agentSlug, projectName, nil
}

// isExternalPendingRef reports whether ref names a value held outside the
// pending_secrets table (e.g., in GCP Secret Manager) rather than inline.
func isExternalPendingRef(ref string) bool {
	return strings.HasPrefix(ref, "gcpsm:")
}

// dropPendingValuesWithBackend releases held pending values after the pending
// rows that referenced them are gone, then removes their tracking rows from
// pending_secret_held_refs. When dropping an external ref fails transiently,
// the ref is recorded (idempotently) in pending_secret_held_refs so the hourly
// orphan sweep can retry it. It runs on a context that the request's
// cancellation does not end, since the rows are already gone. A failure is
// logged (never the value or its reference) and does not fail the request.
func dropPendingValuesWithBackend(ctx context.Context, backend secret.SecretBackend, st store.Store, refs []string) {
	if backend == nil {
		if n := countNonEmpty(refs); n > 0 {
			slog.Warn("pending secret: no secret backend configured; held values were not released", "count", n)
		}
		return
	}
	ctx = context.WithoutCancel(ctx)
	var droppedExternal []string
	for _, ref := range refs {
		if ref == "" {
			continue
		}
		if err := backend.DropPending(ctx, ref); err != nil {
			slog.Warn("pending secret: releasing a held value failed", "error", err)
			if st != nil && isExternalPendingRef(ref) {
				if recErr := st.RecordPendingSecretHeldRef(ctx, &store.PendingSecretHeldRef{
					PendingID: "drop-retry",
					ValueRef:  ref,
					CreatedAt: time.Now().UTC(),
				}); recErr != nil {
					slog.Warn("pending secret: recording held value for sweep retry failed", "error", recErr)
				}
			}
			continue
		}
		if isExternalPendingRef(ref) {
			droppedExternal = append(droppedExternal, ref)
		}
	}
	if st != nil && len(droppedExternal) > 0 {
		if err := st.DeletePendingSecretHeldRefs(ctx, droppedExternal); err != nil {
			slog.Warn("pending secret: removing held-value tracking rows failed", "count", len(droppedExternal), "error", err)
		}
	}
}

// dropPendingValues releases held pending values after the pending rows
// that referenced them are gone. It runs on a context that the request's
// cancellation does not end, since the rows are already gone. A failure
// is logged (never the value or its reference) and does not fail the
// request. With no secret backend configured nothing is released: a
// warning with the number of values is logged.
func (s *Server) dropPendingValues(ctx context.Context, refs []string) {
	dropPendingValuesWithBackend(ctx, s.secretBackend, s.store, refs)
}

// countNonEmpty returns the number of non-empty strings in refs.
func countNonEmpty(refs []string) int {
	n := 0
	for _, ref := range refs {
		if ref != "" {
			n++
		}
	}
	return n
}

// handlePendingSecrets serves the owner's pending secret endpoints:
//
//	GET  /api/v1/pending-secrets              list own pending secrets
//	POST /api/v1/pending-secrets/{id}/approve approve (body {allowProgeny?})
//	POST /api/v1/pending-secrets/{id}/reject  reject
//	POST /api/v1/pending-secrets/{id}/reveal  return the held value
//
// Only the owning user, on an interactive session or dev credential, is
// served (resolveEnvSecretAccess for a user-scope write): agents, user
// access tokens and federated callers are refused, and every request
// resolves the caller's own user ID only, so no other user, hub admins
// included, can see or decide on a pending secret. A pending secret past
// its expiry is treated as gone.
func (s *Server) handlePendingSecrets(w http.ResponseWriter, r *http.Request) {
	rest := strings.TrimPrefix(r.URL.Path, pendingSecretsPath)
	rest = strings.Trim(rest, "/")

	if rest == "" {
		if r.Method != http.MethodGet {
			MethodNotAllowed(w, http.MethodGet)
			return
		}
		ownerID, ok := s.resolveEnvSecretAccess(w, r, store.ScopeUser, "", true)
		if !ok {
			return
		}
		s.listPendingSecrets(w, r, ownerID)
		return
	}

	parts := strings.Split(rest, "/")
	if len(parts) != 2 || parts[0] == "" || (parts[1] != "approve" && parts[1] != "reject" && parts[1] != "reveal") {
		NotFound(w, "Pending secret")
		return
	}
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}
	if pendingSecretBrowserRequestRefused(w, r) {
		return
	}
	ownerID, ok := s.resolveEnvSecretAccess(w, r, store.ScopeUser, "", true)
	if !ok {
		return
	}
	if s.secretBackend == nil {
		writeErrorFromErr(w, secret.ErrNoSecretBackend, "")
		return
	}
	id, action := parts[0], parts[1]
	switch action {
	case "approve":
		s.approvePendingSecret(w, r, ownerID, id)
	case "reject":
		s.rejectPendingSecret(w, r, ownerID, id)
	default:
		s.revealPendingSecret(w, r, ownerID, id)
	}
}

// pendingSecretBrowserRequestRefused refuses a decision request a browser
// sent from another site, in every auth mode, and reports whether it did
// (the response is then written and nothing is changed). It applies the
// checks proxyModeWriteGuard applies in proxy auth mode: a cross-site
// request (requestIsCrossSite) gets 403, and a request with a browser
// signal (Origin or Sec-Fetch-Site) whose body is not JSON
// (acceptableWriteBody) gets 415. First it removes any CORS response
// headers corsMiddleware has set, so these routes never grant another
// origin access to their responses.
func pendingSecretBrowserRequestRefused(w http.ResponseWriter, r *http.Request) bool {
	h := w.Header()
	for name := range h {
		if strings.HasPrefix(http.CanonicalHeaderKey(name), "Access-Control-Allow-") {
			h.Del(name)
		}
	}
	if requestIsCrossSite(r) {
		writeError(w, http.StatusForbidden, ErrCodeForbidden,
			"this request is not accepted on this endpoint", nil)
		return true
	}
	if requestHasOriginSignal(r) && !acceptableWriteBody(r) {
		writeError(w, http.StatusUnsupportedMediaType, errCodeUnsupportedMediaType,
			"this endpoint requires an application/json request body", nil)
		return true
	}
	return false
}

func (s *Server) listPendingSecrets(w http.ResponseWriter, r *http.Request, ownerID string) {
	rows, err := s.store.ListPendingSecretsByOwner(r.Context(), store.ScopeUser, ownerID)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	now := time.Now()
	out := ListPendingSecretsResponse{PendingSecrets: make([]PendingSecretView, 0, len(rows))}
	for _, p := range rows {
		if p.Expired(now) {
			continue
		}
		out.PendingSecrets = append(out.PendingSecrets, pendingSecretToView(p))
	}
	writeJSON(w, http.StatusOK, out)
}

// ownPendingSecret returns the live pending secret id of ownerID, or writes
// 404 when there is none (absent, another user's, or expired: the three are
// indistinguishable).
func (s *Server) ownPendingSecret(w http.ResponseWriter, ctx context.Context, ownerID, id string) (*store.PendingSecret, bool) {
	p, err := s.store.GetPendingSecret(ctx, id)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Pending secret")
		} else {
			writeErrorFromErr(w, err, "")
		}
		return nil, false
	}
	if p.Scope != store.ScopeUser || p.ScopeID != ownerID || p.Expired(time.Now()) {
		NotFound(w, "Pending secret")
		return nil, false
	}
	return p, true
}

func (s *Server) approvePendingSecret(w http.ResponseWriter, r *http.Request, ownerID, id string) {
	ctx := r.Context()

	p, ok := s.ownPendingSecret(w, ctx, ownerID, id)
	if !ok {
		return
	}

	var req ApprovePendingSecretRequest
	if r.ContentLength != 0 {
		r.Body = http.MaxBytesReader(w, r.Body, 4*1024)
		if err := readJSON(r, &req); err != nil {
			BadRequest(w, "Invalid request body: "+err.Error())
			return
		}
	}
	if s.refuseInternalSecretMutation(w, ctx, p.Key, store.ScopeUser, ownerID) {
		return
	}
	if rejectWebhookEndpointReservedSecretWrite(w, p.Key) {
		return
	}
	if rejectJiraReservedSecretWrite(w, p.Key) {
		return
	}
	if rejectVoiceReservedSecretWrite(w, p.Key) {
		return
	}

	allowProgeny := p.AllowProgeny
	if req.AllowProgeny != nil {
		if *req.AllowProgeny && !p.AllowProgeny {
			ValidationError(w, "allowProgeny can only be turned off at approval", map[string]interface{}{
				"field": "allowProgeny",
			})
			return
		}
		allowProgeny = *req.AllowProgeny
	}

	if p.SecretType != store.SecretTypeEnvironment && p.SecretType != store.SecretTypeFile && p.SecretType != "" {
		ValidationError(w, "pending secrets only support environment and file types", map[string]interface{}{
			"field": "type",
			"value": p.SecretType,
		})
		return
	}
	if !s.validateReservedTelemetrySecret(w, store.ScopeUser, p.Key, p.SecretType, p.Target) {
		return
	}

	// Read the held value before claiming the row, so a read failure
	// changes nothing.
	value, err := s.secretBackend.ReadPending(ctx, p.ValueRef)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}

	// Claim the row: of a concurrent approval and rejection exactly one
	// claims it, and the other answers 404. The claim also checks that the
	// approved secret of this name is still the one recorded when the
	// agent wrote the pending secret; if not, nothing is written and the
	// pending secret is kept.
	claimed, err := s.store.ClaimPendingSecretForApproval(ctx, p.ID, store.ScopeUser, ownerID, time.Now())
	switch {
	case err == nil:
	case errors.Is(err, store.ErrNotFound):
		NotFound(w, "Pending secret")
		return
	case errors.Is(err, store.ErrPendingSecretExistingChanged):
		writeError(w, http.StatusConflict, ErrCodeSecretPendingExistingChanged,
			pendingSecretExistingChangedMessage, map[string]interface{}{
				"id":    p.ID,
				"key":   p.Key,
				"scope": store.ScopeUser,
			})
		return
	default:
		writeErrorFromErr(w, err, "")
		return
	}

	// Attribution. The approved secret belongs to the owner whose scope it
	// lives in, even though an agent wrote it. Progeny lookup matches
	// created_by against the agent's ancestry chain (ListProgenySecrets ->
	// CreatedByIn), whose entries are bare UUIDs, so an "agent:<uuid>"
	// creator could never be inherited, and an agent creator would only
	// reach that one agent's descendants rather than the owner's agents.
	// The writing agent is recorded as the updater.
	input := &secret.SetSecretInput{
		Name:          claimed.Key,
		Value:         string(value),
		SecretType:    claimed.SecretType,
		Target:        claimed.Target,
		Scope:         store.ScopeUser,
		ScopeID:       ownerID,
		Description:   claimed.Description,
		InjectionMode: claimed.InjectionMode,
		AllowProgeny:  allowProgeny,
		CreatedBy:     ownerID,
		UpdatedBy:     "agent:" + claimed.AgentID,
	}
	if userIdent := GetUserIdentityFromContext(ctx); userIdent != nil {
		input.UserEmail = userIdent.Email()
	}
	if _, _, err := s.secretBackend.Set(ctx, input); err != nil {
		// Put the pending secret back so the owner can try again.
		s.restoreClaimedPendingSecret(ctx, claimed)
		writeErrorFromErr(w, err, "")
		return
	}
	// The approved secret is written: release the held value.
	s.dropPendingValues(ctx, []string{claimed.ValueRef})

	approved := *claimed
	approved.AllowProgeny = allowProgeny
	s.auditPendingSecret(ctx, PendingSecretEventApprove, &approved, PendingSecretActorUser, ownerID, "")
	s.publishInboxHint(ctx, ownerID, InboxHint{Category: InboxCategoryPendingSecrets})

	writeJSON(w, http.StatusOK, PendingSecretDecisionResponse{
		ID:    claimed.ID,
		Key:   claimed.Key,
		Scope: store.ScopeUser,
		State: "approved",
	})
}

// restoreClaimedPendingSecret puts back a pending secret an approval
// claimed but could not write, with its ID and held value. When the key
// has been taken since (the same agent wrote a replacement), the claimed
// value is no longer referenced by any row and is released.
func (s *Server) restoreClaimedPendingSecret(ctx context.Context, p *store.PendingSecret) {
	ctx = context.WithoutCancel(ctx)
	err := s.store.RestorePendingSecret(ctx, p)
	switch {
	case err == nil:
	case errors.Is(err, store.ErrAlreadyExists):
		slog.Warn("pending secret: a newer pending secret took the key; releasing the claimed value",
			"pending_id", p.ID)
		s.dropPendingValues(ctx, []string{p.ValueRef})
	default:
		slog.Warn("pending secret: putting back a claimed pending secret failed",
			"pending_id", p.ID, "error", err)
	}
}

func (s *Server) rejectPendingSecret(w http.ResponseWriter, r *http.Request, ownerID, id string) {
	ctx := r.Context()
	// Claim the row: of a concurrent approval and rejection exactly one
	// claims it, and the other answers 404.
	p, err := s.store.ClaimPendingSecret(ctx, id, store.ScopeUser, ownerID, time.Now())
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			NotFound(w, "Pending secret")
		} else {
			writeErrorFromErr(w, err, "")
		}
		return
	}
	s.dropPendingValues(ctx, []string{p.ValueRef})
	s.auditPendingSecret(ctx, PendingSecretEventReject, p, PendingSecretActorUser, ownerID, "")
	s.publishInboxHint(ctx, ownerID, InboxHint{Category: InboxCategoryPendingSecrets})
	writeJSON(w, http.StatusOK, PendingSecretDecisionResponse{
		ID:    p.ID,
		Key:   p.Key,
		Scope: store.ScopeUser,
		State: "rejected",
	})
}

// revealPendingSecret returns the held value of one of ownerID's live
// pending secrets and audits the reveal. It changes nothing; the response
// is not cached.
func (s *Server) revealPendingSecret(w http.ResponseWriter, r *http.Request, ownerID, id string) {
	ctx := r.Context()
	w.Header().Set("Cache-Control", "no-store")
	p, ok := s.ownPendingSecret(w, ctx, ownerID, id)
	if !ok {
		return
	}
	value, err := s.secretBackend.ReadPending(ctx, p.ValueRef)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	s.auditPendingSecret(ctx, PendingSecretEventReveal, p, PendingSecretActorUser, ownerID, "")
	writeJSON(w, http.StatusOK, RevealPendingSecretResponse{
		ID:       p.ID,
		Key:      p.Key,
		Type:     p.SecretType,
		Target:   p.Target,
		Value:    base64.StdEncoding.EncodeToString(value),
		Encoding: "base64",
	})
}

// auditPendingSecret logs a pending secret event for p through the audit
// logger, if one is configured. reason is set on refused writes only.
func (s *Server) auditPendingSecret(ctx context.Context, eventType string, p *store.PendingSecret, actorKind, actorID, reason string) {
	if s.auditLogger == nil || p == nil {
		return
	}
	_ = s.auditLogger.LogPendingSecretEvent(ctx, &PendingSecretEvent{
		EventType:        eventType,
		Reason:           reason,
		PendingID:        p.ID,
		Key:              p.Key,
		SecretType:       p.SecretType,
		Target:           p.Target,
		Scope:            p.Scope,
		ScopeID:          p.ScopeID,
		AgentID:          p.AgentID,
		ProjectID:        p.ProjectID,
		ActorKind:        actorKind,
		ActorID:          actorID,
		ReplacesSecretID: p.ReplacesSecretID,
		AllowProgeny:     p.AllowProgeny,
		Timestamp:        time.Now(),
	})
}
