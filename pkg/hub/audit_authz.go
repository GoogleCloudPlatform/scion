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
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"

	"github.com/GoogleCloudPlatform/scion/pkg/ent"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// =============================================================================
// Decision Audit Emitter
// =============================================================================

// auditWriteTimeout is the maximum time a best-effort mutation audit INSERT
// (async or synchronous) may take before abandoning the attempt.
const auditWriteTimeout = 1 * time.Second

// auditCancelDrainGrace bounds how long CloseAuditWriter waits after cancelling
// stuck mutation-audit write contexts for those goroutines to unwind before
// returning, so cooperative writes exit before store.Close() runs without
// letting a non-cooperative store hang shutdown.
const auditCancelDrainGrace = 250 * time.Millisecond

// routeContextKey is the context key for the current HTTP route.
type routeContextKey struct{}

// ContextWithRoute adds the HTTP route to the context.
func ContextWithRoute(ctx context.Context, route string) context.Context {
	return context.WithValue(ctx, routeContextKey{}, route)
}

// routeFromContext retrieves the HTTP route from the context.
func routeFromContext(ctx context.Context) string {
	if route, ok := ctx.Value(routeContextKey{}).(string); ok {
		return route
	}
	return ""
}

// =============================================================================
// Mutation Audit Helper
// =============================================================================

// MetricMutationAuditDropped is the OTel counter name for best-effort
// mutation audit records dropped by recordMutationAudit.
const MetricMutationAuditDropped = "scion.hub.authz.mutation_audit.dropped"

// mutationAuditDropReason is the bounded, low-cardinality set of drop reasons
// recorded by recordMutationAudit.
type mutationAuditDropReason uint8

const (
	mutationAuditDropValidation mutationAuditDropReason = iota
	mutationAuditDropTimeout
	mutationAuditDropStoreError
	mutationAuditDropShutdown

	mutationAuditDropReasonCount
)

var mutationAuditDropReasonNames = [mutationAuditDropReasonCount]string{
	mutationAuditDropValidation: "validation",
	mutationAuditDropTimeout:    "timeout",
	mutationAuditDropStoreError: "store_error",
	mutationAuditDropShutdown:   "shutdown",
}

func (r mutationAuditDropReason) String() string {
	if r < mutationAuditDropReasonCount {
		return mutationAuditDropReasonNames[r]
	}
	return "store_error"
}

// MutationAuditMetricsRecorder mirrors mutation-audit drop counts into an
// external metrics system. Implementations must be cheap and non-blocking.
type MutationAuditMetricsRecorder interface {
	RecordMutationAuditDrop(reason string)
}

// OTelMutationAuditMetrics counts dropped best-effort mutation audit records
// as scion.hub.authz.mutation_audit.dropped{reason}.
type OTelMutationAuditMetrics struct {
	dropped metric.Int64Counter
}

// NewOTelMutationAuditMetrics creates the mutation-audit drop counter on mp.
func NewOTelMutationAuditMetrics(mp metric.MeterProvider) (*OTelMutationAuditMetrics, error) {
	if mp == nil {
		return nil, errors.New("otel mutation audit metrics: nil MeterProvider")
	}
	c, err := mp.Meter(instrumentationScope).Int64Counter(MetricMutationAuditDropped,
		metric.WithUnit("{record}"),
		metric.WithDescription("Best-effort mutation audit records dropped by recordMutationAudit, "+
			"labelled by drop reason (validation, timeout, store_error, shutdown)."))
	if err != nil {
		return nil, err
	}
	return &OTelMutationAuditMetrics{dropped: c}, nil
}

// RecordMutationAuditDrop implements MutationAuditMetricsRecorder.
func (m *OTelMutationAuditMetrics) RecordMutationAuditDrop(reason string) {
	m.dropped.Add(context.Background(), 1, metric.WithAttributes(
		attribute.String("reason", reason),
	))
}

type mutationAuditRecorderBox struct{ r MutationAuditMetricsRecorder }

// mutationAuditDropCounts holds always-present in-process drop counts by
// reason plus an optional external recorder. Its zero value is ready to use.
type mutationAuditDropCounts struct {
	counts   [mutationAuditDropReasonCount]atomic.Uint64
	recorder atomic.Pointer[mutationAuditRecorderBox]
}

func (c *mutationAuditDropCounts) add(r mutationAuditDropReason) {
	if c == nil {
		return
	}
	if r >= mutationAuditDropReasonCount {
		r = mutationAuditDropStoreError
	}
	c.counts[r].Add(1)
	if box := c.recorder.Load(); box != nil {
		box.r.RecordMutationAuditDrop(r.String())
	}
}

func (c *mutationAuditDropCounts) setRecorder(r MutationAuditMetricsRecorder) {
	if r == nil {
		c.recorder.Store(nil)
		return
	}
	c.recorder.Store(&mutationAuditRecorderBox{r: r})
}

// SetMutationAuditMetrics attaches an OTel mutation-audit drop counter to s.
// In-process atomic counts are maintained regardless.
func SetMutationAuditMetrics(s *Server, m *OTelMutationAuditMetrics) {
	if s == nil || m == nil {
		return
	}
	s.mutationAuditDrops.setRecorder(m)
}

func classifyMutationAuditDrop(writeCtx context.Context, err error) mutationAuditDropReason {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(writeCtx.Err(), context.DeadlineExceeded) {
		return mutationAuditDropTimeout
	}
	if errors.Is(err, context.Canceled) || errors.Is(writeCtx.Err(), context.Canceled) {
		return mutationAuditDropShutdown
	}
	if ent.IsValidationError(err) || errors.Is(err, store.ErrInvalidInput) {
		return mutationAuditDropValidation
	}
	return mutationAuditDropStoreError
}

// mutationAuditTracker admits, tracks, and joins mutation audit writes started
// by Server.emitMutationAudit and Server.emitMutationAuditSync (ptone/scion#8111).
//
// Its zero value is ready to use, and admission allocates no long-lived
// channels so an emitMutationAudit call inside a testing/synctest bubble
// leaves no bubbled channel behind once the write completes.
type mutationAuditTracker struct {
	mu      sync.Mutex
	closed  bool
	nextID  uint64
	cancels map[uint64]context.CancelFunc
	drained chan struct{}
}

func (t *mutationAuditTracker) admit(parent context.Context, timeout time.Duration) (uint64, context.Context, context.CancelFunc, bool) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.closed {
		return 0, nil, nil, false
	}
	writeCtx, cancel := context.WithTimeout(parent, timeout)
	if t.cancels == nil {
		t.cancels = make(map[uint64]context.CancelFunc)
	}
	t.nextID++
	id := t.nextID
	t.cancels[id] = cancel
	return id, writeCtx, cancel, true
}

func (t *mutationAuditTracker) release(id uint64, cancel context.CancelFunc) {
	cancel()
	t.mu.Lock()
	delete(t.cancels, id)
	if len(t.cancels) == 0 && t.drained != nil {
		close(t.drained)
		t.drained = nil
	}
	t.mu.Unlock()
}

// goTracked admits one async mutation audit write with the given per-write
// timeout and runs fn on a tracked goroutine. Once stop has closed admission,
// goTracked returns false without starting a goroutine.
func (t *mutationAuditTracker) goTracked(timeout time.Duration, fn func(ctx context.Context)) bool {
	id, writeCtx, cancel, ok := t.admit(context.Background(), timeout)
	if !ok {
		return false
	}
	go func() {
		defer t.release(id, cancel)
		fn(writeCtx)
	}()
	return true
}

// runTracked admits one synchronous mutation audit write with the given
// per-write timeout and runs fn on the caller's goroutine while registered in
// the tracker so stop waits for it and cancels its context at the shutdown
// bound. Once stop has closed admission, runTracked returns false without
// running fn.
func (t *mutationAuditTracker) runTracked(parent context.Context, timeout time.Duration, fn func(ctx context.Context)) bool {
	id, writeCtx, cancel, ok := t.admit(context.WithoutCancel(parent), timeout)
	if !ok {
		return false
	}
	defer t.release(id, cancel)
	fn(writeCtx)
	return true
}

// stop closes admission for new mutation audit writes and waits for in-flight
// writes to finish, bounded by min(ctx deadline, grace). If that wait expires
// while writes are still running, stop cancels their contexts so blocked store
// calls abort promptly and waits up to cancelGrace for those goroutines to
// unwind before returning, so cooperative writes finish exiting before the
// store closes without letting a non-cooperative store hang shutdown. It
// returns how many writes were cancelled at the bound and how many remained
// running after cancelGrace. Safe to call more than once.
func (t *mutationAuditTracker) stop(ctx context.Context, grace, cancelGrace time.Duration) (cancelled, remaining int) {
	if ctx == nil {
		ctx = context.Background()
	}
	t.mu.Lock()
	t.closed = true
	if len(t.cancels) == 0 {
		t.mu.Unlock()
		return 0, 0
	}
	if t.drained == nil {
		t.drained = make(chan struct{})
	}
	drained := t.drained
	t.mu.Unlock()

	timer := time.NewTimer(grace)
	defer timer.Stop()
	select {
	case <-drained:
		return 0, 0
	case <-ctx.Done():
	case <-timer.C:
	}

	t.mu.Lock()
	cancelled = len(t.cancels)
	if cancelled == 0 {
		t.mu.Unlock()
		return 0, 0
	}
	for _, cancel := range t.cancels {
		cancel()
	}
	t.mu.Unlock()

	if cancelGrace > 0 {
		cancelTimer := time.NewTimer(cancelGrace)
		defer cancelTimer.Stop()
		select {
		case <-drained:
			return cancelled, 0
		case <-cancelTimer.C:
		}
	}

	t.mu.Lock()
	remaining = len(t.cancels)
	t.mu.Unlock()
	return cancelled, remaining
}

// emitMutationAudit creates a mutation audit record from a handler context.
// It extracts actor identity from the context and stores the record
// asynchronously so handlers are not blocked. Errors are logged via the logger
// captured at call time and do not fail the request (best-effort).
//
// Shutdown pending-records contract (ptone/scion#8111): CloseAuditWriter joins
// admitted writes up to min(ctx deadline, auditWriteTimeout) before the store
// closes. Writes still blocked at that bound have their contexts cancelled and
// are given up to auditCancelDrainGrace to exit before CloseAuditWriter
// returns; calls arriving after admission closes are dropped with a warning.
// Mutation audit emission is best-effort, so records cancelled at the shutdown
// bound or arriving after admission closes can be lost at shutdown rather than
// hanging shutdown or writing to a closed store.
func (s *Server) emitMutationAudit(ctx context.Context, record *store.MutationAuditRecord) {
	s.recordMutationAudit(ctx, record, true)
}

// emitMutationAuditSync creates and stores a mutation audit record
// synchronously through the same record preparation, bounded timeout, and
// best-effort logging path as emitMutationAudit, detached from request
// cancellation so the write completes before the caller returns without
// changing the caller's response on store errors.
func (s *Server) emitMutationAuditSync(ctx context.Context, record *store.MutationAuditRecord) {
	s.recordMutationAudit(ctx, record, false)
}

// recordMutationAudit builds and persists a best-effort mutation audit record,
// shared between emitMutationAudit (async) and emitMutationAuditSync (sync).
func (s *Server) recordMutationAudit(ctx context.Context, record *store.MutationAuditRecord, async bool) {
	if record == nil {
		return
	}
	if ctx == nil {
		ctx = context.Background()
	}

	// E.2a: consolidated actor/credential-snapshot/correlation helper (plan
	// §3.3), replacing this function's own copy of the extraction logic.
	// ApplyActor only fills fields the caller has not already set explicitly.
	auditActorFromContext(ctx).ApplyActor(record)

	if record.Timestamp.IsZero() {
		record.Timestamp = time.Now().UTC()
	}

	st := s.store
	logger := slog.Default()
	write := func(writeCtx context.Context) {
		defer func() {
			if r := recover(); r != nil {
				s.mutationAuditDrops.add(mutationAuditDropStoreError)
				logger.Warn("recovered panic in mutation audit emit",
					"mutation_type", record.MutationType,
					"target_id", record.TargetID,
					"panic_type", fmt.Sprintf("%T", r))
			}
		}()
		if st == nil {
			s.mutationAuditDrops.add(mutationAuditDropStoreError)
			logger.Warn("failed to emit mutation audit record",
				"mutation_type", record.MutationType,
				"target_id", record.TargetID,
				"error", "no store")
			return
		}
		if err := st.CreateMutationAudit(writeCtx, record); err != nil {
			s.mutationAuditDrops.add(classifyMutationAuditDrop(writeCtx, err))
			logger.Warn("failed to emit mutation audit record",
				"mutation_type", record.MutationType,
				"target_id", record.TargetID,
				"error", err)
		}
	}

	timeout := auditWriteTimeout
	if s.mutationAuditWriteTimeout > 0 {
		timeout = s.mutationAuditWriteTimeout
	}

	if !async {
		if !s.mutationAuditWork.runTracked(ctx, timeout, write) {
			s.mutationAuditDrops.add(mutationAuditDropShutdown)
			logger.Warn("dropped mutation audit record after audit shutdown",
				"mutation_type", record.MutationType,
				"target_id", record.TargetID)
		}
		return
	}

	if !s.mutationAuditWork.goTracked(timeout, write) {
		s.mutationAuditDrops.add(mutationAuditDropShutdown)
		logger.Warn("dropped mutation audit record after audit shutdown",
			"mutation_type", record.MutationType,
			"target_id", record.TargetID)
	}
}

// =============================================================================
// Explain API Handler
// =============================================================================

// explainRequest is the JSON body for the explain endpoint.
type explainRequest struct {
	Resource struct {
		Type      string `json:"type"`
		ID        string `json:"id"`
		ProjectID string `json:"projectId"`
	} `json:"resource"`
	Action     string `json:"action"`
	Permission string `json:"permission,omitempty"` // Canonical permission ID (e.g. "user.read"); when set, bypasses resource.type + action derivation.

	PrincipalID   string `json:"principalId,omitempty"`
	PrincipalKind string `json:"principalKind,omitempty"`

	// Mode controls what the explain endpoint returns:
	//   - "" or "decision": explain a single permission decision (default)
	//   - "effective_permissions": return the full effective permission set
	//     with per-permission provenance
	Mode string `json:"mode,omitempty"`

	// ComparePrincipalID, when set with mode="effective_permissions",
	// returns a comparison of two principals' effective permission sets.
	ComparePrincipalID   string `json:"comparePrincipalId,omitempty"`
	ComparePrincipalKind string `json:"comparePrincipalKind,omitempty"`
}

// explainResponse is the JSON response for the explain endpoint.
type explainResponse struct {
	Allowed       bool                `json:"allowed"`
	Reason        string              `json:"reason"`
	MatchedPolicy string              `json:"matchedPolicy,omitempty"`
	MatchedGrant  string              `json:"matchedGrant,omitempty"`
	PolicyID      string              `json:"policyId,omitempty"`
	Trace         []DecisionStep      `json:"trace,omitempty"`
	Provenance    *DecisionProvenance `json:"provenance,omitempty"`

	// EffectivePermissions is populated in "effective_permissions" mode.
	// Each entry describes a permission in the effective set with its
	// source grant and any boundary that capped it.
	EffectivePermissions []PermissionProvenance `json:"effectivePermissions,omitempty"`

	// CompareResult is populated when ComparePrincipalID is set.
	CompareResult *PermissionCompareResult `json:"compareResult,omitempty"`
}

// PermissionProvenance describes which grant sourced a permission and which
// boundary (if any) capped it.
type PermissionProvenance struct {
	// PermissionID is the canonical permission identifier.
	PermissionID string `json:"permissionId"`

	// Granted is true if this permission is in the effective set.
	Granted bool `json:"granted"`

	// SourceGrant identifies the binding and role that sourced this permission.
	SourceGrant *GrantDetail `json:"sourceGrant,omitempty"`

	// CappedBy lists the restrictions that would remove this permission.
	// Empty when Granted is true.
	CappedBy []RestrictionProvenance `json:"cappedBy,omitempty"`
}

// PermissionCompareResult compares two principals' effective permission sets.
type PermissionCompareResult struct {
	// PrincipalAID is the first principal.
	PrincipalAID string `json:"principalAId"`

	// PrincipalBID is the second principal.
	PrincipalBID string `json:"principalBId"`

	// OnlyA lists permissions held only by principal A.
	OnlyA []string `json:"onlyA"`

	// OnlyB lists permissions held only by principal B.
	OnlyB []string `json:"onlyB"`

	// Both lists permissions held by both principals.
	Both []string `json:"both"`
}

// canonicalizeExplainPermission resolves a canonical permission ID from
// the (resourceType, action) pair supplied by an explain API caller.
//
// Production enforcement uses resolveResourcePermission
// (authz_permission_resolver.go), which resolves only pairs that name exactly
// one permission and denies every other pair. The explain API accepts
// arbitrary client input that may use non-canonical patterns:
//
//   - resource.type="hub", action="user.read" → canonical "user.read"
//   - resource.type="hub.user", action="read" → canonical "user.read"
//   - resource.type="hub", action="settings.read" → canonical "hub.settings.read"
//
// This helper applies three canonicalization passes (constructed-ID lookup,
// action-as-ID lookup, prefix-strip lookup) before returning the fallback.
// It is only called from the explain handler.
func canonicalizeExplainPermission(resourceType string, action string) string {
	// Primary lookup: exact match by Resource + Action.
	for _, p := range permissions.Registry {
		if p.Resource == resourceType && p.Action == action {
			return p.ID
		}
	}
	// Construct the concatenated ID for secondary lookups.
	constructedID := resourceType + "." + action
	// Secondary: check if the constructed ID is itself a canonical ID
	// (e.g. "hub" + "settings.read" → "hub.settings.read").
	if isKnownPermission(constructedID) {
		return constructedID
	}
	// Check if the action alone is a canonical permission ID
	// (e.g. "hub" + "user.read" → "user.read").
	if isKnownPermission(action) {
		return action
	}
	// Prefix-strip: if the constructed ID has 3+ segments, strip the first
	// and check the remainder (e.g. "hub.user" + "read" → strip "hub." →
	// "user.read").
	if idx := strings.Index(constructedID, "."); idx >= 0 {
		tail := constructedID[idx+1:]
		if strings.Contains(tail, ".") && isKnownPermission(tail) {
			return tail
		}
	}
	// Fallback: return the constructed ID (will not match any granted
	// permission, producing a truthful "denied" result).
	return constructedID
}

// handleAuthzExplain handles POST /api/v1/authz/explain.
func (s *Server) handleAuthzExplain(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		Unauthorized(w)
		return
	}

	// Only the credentials the user.self.explain catalog operation
	// declares are admitted here; an explain for another principal, or a
	// comparison with another principal (comparePrincipalId), is checked
	// again against hub.audit.explain below. A user access token explains
	// through its own ceiling and boundary.
	token, credentialOK := selfReadCredential(ctx, identity, "user.self.explain")
	if !credentialOK {
		refuseSelfReadCredential(w, r, identity, "hub")
		return
	}

	r.Body = http.MaxBytesReader(w, r.Body, apierr.DefaultMaxJSONBodyBytes)
	var req explainRequest
	if err := json.NewDecoder(r.Body).Decode(&req); err != nil {
		if apierr.IsMaxBytesError(err) {
			writeError(w, http.StatusRequestEntityTooLarge, "payload_too_large", "request body exceeds maximum size", nil)
			return
		}
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "Invalid request body", nil)
		return
	}

	if req.Resource.Type == "" || req.Action == "" {
		writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest, "resource.type and action are required", nil)
		return
	}

	// Determine the principal for the explain request.
	explainIdentity := identity
	isCrossPrincipal := req.PrincipalID != "" && req.PrincipalID != identity.ID()

	// Explaining for a different principal reveals authorization internals and
	// is restricted to users with hub.audit.read (super-admin only). The Decide
	// check evaluates via the AK1 kernel, so the super-admin role binding
	// grants this automatically.
	isSuperAdmin := false
	if user, ok := identity.(UserIdentity); ok {
		decision := s.authzService.Decide(ctx, AuthzRequest{
			Principal:  principalContextForIdentity(user),
			Credential: credentialContextForIdentity(user),
			Resource:   Resource{Type: "hub", ID: "hub"},
			Action:     ActionRead,
			Permission: "hub.audit.read",
		})
		isSuperAdmin = decision.Allowed
	}

	// An explain for another principal, or a comparison with another
	// principal, admits only the credentials the hub.audit.explain catalog
	// operation declares.
	if isCrossPrincipal || req.ComparePrincipalID != "" {
		if _, ok := selfReadCredential(ctx, identity, "hub.audit.explain"); !ok {
			refuseSelfReadCredential(w, r, identity, "hub")
			return
		}
	}

	// Non-admin cannot explain for a different principal.
	if isCrossPrincipal {
		if !isSuperAdmin {
			writeForbidden(w, "cannot explain for another principal without hub.audit.read")
			return
		}
		// Super-admin: resolve the target principal.
		if req.PrincipalKind == "agent" || req.PrincipalKind == string(PrincipalKindAgent) {
			agent, err := s.store.GetAgent(ctx, req.PrincipalID)
			if err != nil || agent == nil {
				writeError(w, http.StatusNotFound, ErrCodeNotFound, "Principal not found", nil)
				return
			}
			explainIdentity, err = explainAgentIdentityFromStore(ctx, s, agent)
			if err != nil {
				writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
					"failed to resolve agent scopes", nil)
				return
			}
		} else {
			user, err := s.store.GetUser(ctx, req.PrincipalID)
			if err != nil || user == nil {
				writeError(w, http.StatusNotFound, ErrCodeNotFound, "Principal not found", nil)
				return
			}
			explainIdentity = NewAuthenticatedUser(user.ID, user.Email, user.DisplayName, user.Role, "api")
		}
	}

	// Build the resource.
	resource := Resource{
		Type: req.Resource.Type,
		ID:   req.Resource.ID,
	}
	if req.Resource.ProjectID != "" {
		resource.ParentType = "project"
		resource.ParentID = req.Resource.ProjectID
	}
	// A skill's or template's authorization depends on its own scope
	// (ScopeKind and, for user-scoped records, the owning user), which the
	// request does not carry. Build it from the stored record the way the
	// read/write handlers do, so explain matches real decisions (including
	// *_global twins via catalogWriteAction). An unknown ID keeps the bare
	// resource, which every check denies.
	switch {
	case resource.Type == "skill" && resource.ID != "":
		if sk, err := s.store.GetSkill(ctx, resource.ID); err == nil {
			resource = skillResource(sk)
		}
	case resource.Type == "template" && resource.ID != "":
		if tmpl, err := s.store.GetTemplate(ctx, resource.ID); err == nil {
			resource = templateResource(tmpl)
		}
	}

	// A project-boundary token explains its holder's own access only inside
	// its boundary project, and only while the holder is a current member
	// of that project.
	if !isCrossPrincipal && token != nil && token.Boundary().Kind == BoundaryKindProject {
		if explainResourceProject(resource) != token.Boundary().ProjectID || !s.tokenBoundaryProjectMember(ctx, token) {
			writeForbidden(w, "a project token can explain access only inside its boundary project")
			return
		}
	}

	// Handle effective_permissions mode: return full effective permission set
	// with per-permission provenance. A token explaining its holder's own
	// access lists only the permissions the token may use.
	if req.Mode == "effective_permissions" {
		var ceilingToken *ScopedUserIdentity
		if !isCrossPrincipal {
			ceilingToken = token
		}
		s.handleExplainEffectivePermissions(w, ctx, req, explainIdentity, resource, isCrossPrincipal, isSuperAdmin, ceilingToken)
		return
	}

	// Resolve the permission ID for the explain request.
	// When the client provides an explicit permission, validate it against
	// the registry. When omitted, canonicalize from resource.type + action
	// using the explain-specific helper (not resolveResourcePermission, which
	// is reserved for production enforcement).
	permissionID := req.Permission
	explainAction := Action(req.Action)
	if permissionID != "" {
		// Explicit permission: validate against the canonical registry.
		if !isKnownPermission(permissionID) {
			writeError(w, http.StatusBadRequest, ErrCodeInvalidRequest,
				fmt.Sprintf("unknown permission %q: must be a canonical permission ID from the registry", permissionID), nil)
			return
		}
	} else {
		// No explicit permission: canonicalize from resource.type + action.
		// Enforcement checks the stored record's scope twin (for example
		// skill.update_global on a global skill), so explain must too:
		// resolve the action kind-aware from the loaded record before
		// canonicalizing, or it would report plain skill.update as allowed
		// where the real write is refused.
		explainAction = catalogWriteAction(resource.Type, resource.ScopeKind, explainAction)
		permissionID = canonicalizeExplainPermission(req.Resource.Type, string(explainAction))
	}

	// Build the authz request with Explain enabled.
	authzReq := AuthzRequest{
		Principal:  principalContextForIdentity(explainIdentity),
		Credential: credentialContextForIdentity(explainIdentity),
		Resource:   resource,
		Action:     explainAction,
		Permission: permissionID,
		Explain:    true,
	}

	decision := s.authzService.Decide(ctx, authzReq)

	// Apply field-level redaction for cross-principal explain.
	// When the requesting user is explaining another principal's access,
	// redact sensitive fields but preserve causal structure.
	provenance := decision.Provenance
	if isCrossPrincipal && provenance != nil {
		provenance = redactCrossPrincipalProvenance(provenance)
	}

	resp := explainResponse{
		Allowed:       decision.Allowed,
		Reason:        decision.Reason,
		MatchedPolicy: decision.MatchedPolicy,
		MatchedGrant:  decision.MatchedGrant,
		PolicyID:      decision.BindingID,
		Trace:         decision.ExplainTrace,
		Provenance:    provenance,
	}

	writeJSON(w, http.StatusOK, resp)
}

// explainResourceProject returns the project an explain target belongs to:
// its project parent, or its own ID for a project. A target with no
// project returns "".
func explainResourceProject(resource Resource) string {
	if resource.ParentType == "project" && resource.ParentID != "" {
		return resource.ParentID
	}
	if resource.Type == "project" {
		return resource.ID
	}
	return ""
}

// handleExplainEffectivePermissions handles the effective_permissions mode
// of the explain endpoint. It returns the full effective permission set
// with per-permission provenance showing which grant sourced each permission
// and which boundary (if any) capped it.
//
// NOTE: Performance — this runs a full Decide() call for each permission in
// the effective set. For principals with many permissions (e.g., super-admin
// with 50+ permissions), this results in N full authz pipeline evaluations.
// The shared work (principal closure, bindings, roles, restrictions) is
// identical across all N calls and could be cached. This is acceptable for
// the explain API (low-volume diagnostic endpoint) but should be optimized
// if usage patterns change. TODO: cache shared authz context across the
// per-permission Decide loop.
func (s *Server) handleExplainEffectivePermissions(
	w http.ResponseWriter,
	ctx context.Context,
	req explainRequest,
	explainIdentity Identity,
	resource Resource,
	isCrossPrincipal bool,
	isSuperAdmin bool,
	ceilingToken *ScopedUserIdentity,
) {
	// C1 fix: ComparePrincipalID reveals another principal's effective
	// permissions. Require the same hub.audit.read gate used for PrincipalID.
	if req.ComparePrincipalID != "" {
		if !isSuperAdmin {
			writeForbidden(w, "comparison requires hub.audit.read")
			return
		}
	}
	scopeType := ""
	scopeID := ""
	if resource.ParentType == "project" && resource.ParentID != "" {
		scopeType = ScopeTypeProject
		scopeID = resource.ParentID
	} else if resource.Type == "project" && resource.ID != "" {
		scopeType = ScopeTypeProject
		scopeID = resource.ID
	} else {
		scopeType = ScopeTypeSystem
	}

	// Normalize the principal type for effective permission lookup.
	// Identity types like "dev", "federated_user" need to map to the
	// store principal type ("user") for binding queries.
	principalType := normalizePrincipalType(explainIdentity.Type())

	// Get effective permissions for the principal.
	effectivePerms, err := s.authzService.GetEffectivePermissions(
		ctx,
		principalType,
		explainIdentity.ID(),
		scopeType, scopeID,
	)
	if err != nil {
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
			"failed to compute effective permissions", nil)
		return
	}
	if ceilingToken != nil {
		effectivePerms = filterPermissionsForToken(ceilingToken, effectivePerms)
	}

	// Build per-permission provenance by running a Decide for each
	// permission in the effective set.
	var permProvenance []PermissionProvenance
	effectiveSet := make(map[string]bool, len(effectivePerms))
	for _, permID := range effectivePerms {
		effectiveSet[permID] = true

		authzReq := AuthzRequest{
			Principal:  principalContextForIdentity(explainIdentity),
			Credential: credentialContextForIdentity(explainIdentity),
			Resource:   resource,
			Permission: permID,
			Action:     Action(req.Action),
			Explain:    true,
		}
		decision := s.authzService.Decide(ctx, authzReq)

		pp := PermissionProvenance{
			PermissionID: permID,
			Granted:      decision.Allowed,
		}

		// Extract source grant from provenance.
		if decision.Provenance != nil && len(decision.Provenance.Grants) > 0 {
			g := decision.Provenance.Grants[0]
			// Prefer a grant that contains the requested permission.
			for _, candidate := range decision.Provenance.Grants {
				if candidate.ContainsRequested {
					g = candidate
					break
				}
			}
			pp.SourceGrant = &g
		}

		// Extract capping restrictions.
		if decision.Provenance != nil {
			for _, r := range decision.Provenance.Restrictions {
				if r.Applied {
					pp.CappedBy = append(pp.CappedBy, r)
				}
			}
		}

		if isCrossPrincipal && pp.SourceGrant != nil {
			redacted := redactGrantDetail(*pp.SourceGrant)
			pp.SourceGrant = &redacted
		}

		permProvenance = append(permProvenance, pp)
	}

	resp := explainResponse{
		Allowed:              len(effectivePerms) > 0,
		Reason:               fmt.Sprintf("%d effective permissions", len(effectivePerms)),
		EffectivePermissions: permProvenance,
	}

	// Handle comparison with another principal.
	if req.ComparePrincipalID != "" {
		compareIdentity, err := s.resolveExplainPrincipal(ctx, req.ComparePrincipalID, req.ComparePrincipalKind)
		if err != nil {
			writeError(w, http.StatusNotFound, ErrCodeNotFound, "Compare principal not found", nil)
			return
		}

		comparePerms, err := s.authzService.GetEffectivePermissions(
			ctx,
			normalizePrincipalType(compareIdentity.Type()),
			compareIdentity.ID(),
			scopeType, scopeID,
		)
		if err != nil {
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
				"failed to compute compare principal's effective permissions", nil)
			return
		}

		compareSet := make(map[string]bool, len(comparePerms))
		for _, p := range comparePerms {
			compareSet[p] = true
		}

		principalBID := req.ComparePrincipalID
		if isCrossPrincipal {
			// N3 fix: redact the comparison principal ID in cross-principal
			// requests for defense in depth.
			principalBID = "[redacted]"
		}
		result := &PermissionCompareResult{
			PrincipalAID: explainIdentity.ID(),
			PrincipalBID: principalBID,
		}

		for _, p := range effectivePerms {
			if compareSet[p] {
				result.Both = append(result.Both, p)
			} else {
				result.OnlyA = append(result.OnlyA, p)
			}
		}
		for _, p := range comparePerms {
			if !effectiveSet[p] {
				result.OnlyB = append(result.OnlyB, p)
			}
		}

		resp.CompareResult = result
	}

	writeJSON(w, http.StatusOK, resp)
}

// resolveExplainPrincipal resolves a principal ID and kind to an Identity.
func (s *Server) resolveExplainPrincipal(ctx context.Context, principalID, principalKind string) (Identity, error) {
	if principalKind == "agent" || principalKind == string(PrincipalKindAgent) {
		agent, err := s.store.GetAgent(ctx, principalID)
		if err != nil {
			return nil, err
		}
		if agent == nil {
			return nil, store.ErrNotFound
		}
		return newAgentIdentityFromStore(agent), nil
	}
	user, err := s.store.GetUser(ctx, principalID)
	if err != nil {
		return nil, err
	}
	if user == nil {
		return nil, store.ErrNotFound
	}
	return NewAuthenticatedUser(user.ID, user.Email, user.DisplayName, user.Role, "api"), nil
}

// normalizePrincipalType maps identity types to store principal types for
// binding queries. Identity types "dev" and "federated_user" are treated
// as "user" by the authorization system.
func normalizePrincipalType(identityType string) string {
	switch identityType {
	case "user", "dev", "federated_user":
		return "user"
	case "agent", "federated_agent":
		return "agent"
	default:
		return identityType
	}
}

// redactCrossPrincipalProvenance redacts sensitive fields from provenance
// for cross-principal explain requests. It preserves causal structure
// (the reader learns THAT something is hidden and WHY) but removes
// sensitive names and display names.
func redactCrossPrincipalProvenance(dp *DecisionProvenance) *DecisionProvenance {
	if dp == nil {
		return nil
	}

	redacted := &DecisionProvenance{
		Permission:           dp.Permission,
		EffectivePermissions: dp.EffectivePermissions,
		DenyReasons:          dp.DenyReasons,
		Errors:               dp.Errors,
	}

	// Redact grant details: preserve binding/role IDs, redact principal names.
	for _, g := range dp.Grants {
		redacted.Grants = append(redacted.Grants, redactGrantDetail(g))
	}
	for _, g := range dp.InactiveGrants {
		redacted.InactiveGrants = append(redacted.InactiveGrants, redactGrantDetail(g))
	}

	// Copy restrictions: boundary IDs are stable identifiers the reader
	// can follow, but names may be sensitive.
	for _, r := range dp.Restrictions {
		rr := r
		rr.BoundaryName = "[redacted]"
		redacted.Restrictions = append(redacted.Restrictions, rr)
	}

	// Copy status restrictions.
	redacted.StatusRestrictions = dp.StatusRestrictions

	// Redact membership paths: preserve structure (path length) and typed
	// target IDs but redact group names within paths.
	for _, mp := range dp.MembershipPaths {
		rmp := MembershipPathDetail{
			TargetID: mp.TargetID,
			Kind:     mp.Kind,
		}
		for _, p := range mp.Path {
			rmp.Path = append(rmp.Path, redactPathElement(p))
		}
		redacted.MembershipPaths = append(redacted.MembershipPaths, rmp)
	}

	// Ensure non-nil slices.
	if redacted.Grants == nil {
		redacted.Grants = []GrantDetail{}
	}
	if redacted.InactiveGrants == nil {
		redacted.InactiveGrants = []GrantDetail{}
	}
	if redacted.Restrictions == nil {
		redacted.Restrictions = []RestrictionProvenance{}
	}
	if redacted.MembershipPaths == nil {
		redacted.MembershipPaths = []MembershipPathDetail{}
	}

	return redacted
}

// redactGrantDetail redacts sensitive fields from a GrantDetail while
// preserving the causal structure (binding IDs, role IDs, scope info).
func redactGrantDetail(g GrantDetail) GrantDetail {
	return GrantDetail{
		BindingID:         g.BindingID,
		RoleID:            g.RoleID,
		RoleName:          g.RoleName, // Role names are not sensitive (they are system-defined).
		ScopeType:         g.ScopeType,
		ScopeID:           g.ScopeID,
		PrincipalType:     g.PrincipalType,
		PrincipalID:       "[redacted]",
		ContainsRequested: g.ContainsRequested,
		MembershipPath:    nil, // Redact path details in cross-principal.
		Permissions:       g.Permissions,
		InactiveReason:    g.InactiveReason,
		RejectReasons:     g.RejectReasons,
	}
}

// redactPathElement redacts the ID part of a typed path element (e.g.,
// "group:engineers" → "group:[redacted]") while preserving the type prefix.
func redactPathElement(element string) string {
	for _, prefix := range []string{"user:", "agent:", "group:", "dev:", "federated_user:", "federated_agent:"} {
		if len(element) > len(prefix) && element[:len(prefix)] == prefix {
			return prefix + "[redacted]"
		}
	}
	return "[redacted]"
}

// explainAgentIdentity is a minimal AgentIdentity for the explain endpoint.
type explainAgentIdentity struct {
	id        string
	projectID string
	ancestry  []string
	scopes    []AgentTokenScope
}

func (a *explainAgentIdentity) ID() string {
	if a == nil {
		return ""
	}
	return a.id
}

func (a *explainAgentIdentity) Type() string { return "agent" }

func (a *explainAgentIdentity) ProjectID() string {
	if a == nil {
		return ""
	}
	return a.projectID
}

func (a *explainAgentIdentity) Scopes() []AgentTokenScope {
	if a == nil || len(a.scopes) == 0 {
		return nil
	}
	out := make([]AgentTokenScope, len(a.scopes))
	copy(out, a.scopes)
	return out
}

func (a *explainAgentIdentity) HasScope(scope AgentTokenScope) bool {
	if a == nil {
		return false
	}
	return slices.Contains(a.scopes, scope)
}

func (a *explainAgentIdentity) Ancestry() []string {
	if a == nil || len(a.ancestry) == 0 {
		return nil
	}
	out := make([]string, len(a.ancestry))
	copy(out, a.ancestry)
	return out
}

func (a *explainAgentIdentity) TokenID() string { return "" }

// localAncestryProvenance reports that this ancestry chain was read back
// from a hub-persisted store.Agent record, not from a JWT.
func (a *explainAgentIdentity) localAncestryProvenance() ancestryProvenance {
	return ancestryProvenanceStoreAgent
}

func (a *explainAgentIdentity) OriginUserID() string {
	if a == nil || len(a.ancestry) == 0 {
		return ""
	}
	return a.ancestry[0]
}

func newExplainAgentIdentity(agent *store.Agent, scopes []AgentTokenScope) AgentIdentity {
	if agent == nil {
		return nil
	}
	var clonedScopes []AgentTokenScope
	if len(scopes) > 0 {
		clonedScopes = make([]AgentTokenScope, len(scopes))
		copy(clonedScopes, scopes)
	}
	var ancestry []string
	if len(agent.Ancestry) > 0 {
		ancestry = make([]string, len(agent.Ancestry))
		copy(ancestry, agent.Ancestry)
	}
	return &explainAgentIdentity{
		id:        agent.ID,
		projectID: agent.ProjectID,
		ancestry:  ancestry,
		scopes:    clonedScopes,
	}
}

// newAgentIdentityFromStore creates an AgentIdentity from a store Agent record
// using the canonical role- and config-derived candidate scopes (including the
// shell runtime scope cap), without server-level mint overrides or chain
// ceiling filtering. Returns nil when agent is nil.
func newAgentIdentityFromStore(agent *store.Agent) AgentIdentity {
	if agent == nil {
		return nil
	}
	return newExplainAgentIdentity(agent, (&AuthzService{}).MintCandidateScopes(agent))
}

// explainAgentIdentityFromStore resolves an explainAgentIdentity for agent
// through the canonical runtime scope derivation pipeline (MintCandidateScopes
// -> withoutNativeIdentityGCPScopes -> CeilingFilteredAgentScopes), matching
// AuthorizeAgentToken (including OIDC identity-token opt-in, dev-auth
// override, shell runtime scope cap, native Cloud Run identity filtering,
// bounded chain ceilings, active SA assignment validation, and test-admin
// clamping).
//
// Structural provenance errors fail closed with nil scopes so cross-principal
// explain still produces a diagnostic deny rather than a 500; transient
// lookup errors are returned to the caller.
func explainAgentIdentityFromStore(ctx context.Context, s *Server, agent *store.Agent) (AgentIdentity, error) {
	if agent == nil {
		return nil, nil
	}
	if s == nil || s.authzService == nil {
		return newAgentIdentityFromStore(agent), nil
	}
	candidates := s.authzService.MintCandidateScopes(agent)
	candidates, err := s.withoutNativeIdentityGCPScopes(ctx, agent, candidates)
	if err != nil {
		return nil, fmt.Errorf("evaluate native identity scopes: %w", err)
	}
	scopes, err := s.authzService.CeilingFilteredAgentScopes(ctx, agent, candidates)
	if err != nil {
		if !isStructuralProvenanceError(err) {
			return nil, fmt.Errorf("evaluate agent scope ceiling: %w", err)
		}
		scopes = nil
	}
	return newExplainAgentIdentity(agent, scopes), nil
}

// =============================================================================
// Audit Retention Controls
// =============================================================================

// auditRecordCleanupTimeout bounds one run of the periodic audit record cleanup.
const auditRecordCleanupTimeout = 30 * time.Second

// auditRetentionDays returns the effective mutation audit retention window in
// days: DefaultAuditRetentionDays (90) when unset, or the configured value
// (0 disables automatic cleanup).
func (s *Server) auditRetentionDays() int {
	if s.config.AuditRetentionDays == nil {
		return DefaultAuditRetentionDays
	}
	return *s.config.AuditRetentionDays
}

// auditRecordCleanupHandler returns the recurring singleton handler that
// deletes mutation audit records older than server.hub.audit_retention_days.
// When retention is 0 (disabled), the handler is a no-op.
func (s *Server) auditRecordCleanupHandler() func(ctx context.Context) {
	return func(ctx context.Context) {
		retentionDays := s.auditRetentionDays()
		if retentionDays <= 0 {
			return
		}
		ctx, cancel := context.WithTimeout(ctx, auditRecordCleanupTimeout)
		defer cancel()
		if err := s.CleanupAuditRecords(ctx, retentionDays); err != nil {
			slog.Error("audit-record-cleanup: failed to clean up audit records",
				"error", err,
				"retention_days", retentionDays)
		}
	}
}

// CleanupAuditRecords removes mutation audit records older than the specified
// retention period in days. A retentionDays of 0 disables cleanup (no-op);
// negative values return an error.
func (s *Server) CleanupAuditRecords(ctx context.Context, retentionDays int) error {
	if retentionDays < 0 {
		return fmt.Errorf("invalid audit retention days %d: must be >= 0", retentionDays)
	}
	if retentionDays == 0 {
		return nil
	}

	cutoff := time.Now().UTC().AddDate(0, 0, -retentionDays)

	mutationCount, err := s.store.DeleteMutationAuditsBefore(ctx, cutoff)
	if err != nil {
		return fmt.Errorf("failed to cleanup mutation audit records: %w", err)
	}

	slog.Info("audit records cleaned up",
		"mutation_records_deleted", mutationCount,
		"retention_days", retentionDays,
		"cutoff", cutoff)

	return nil
}
