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

package accessconstraint

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/auditevent"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
)

// ---------------------------------------------------------------------------
// GovernanceService — transactional boundary mutation governance
// ---------------------------------------------------------------------------

// GovernanceService wraps PreviewService with transactional commit.
// Every boundary create/update/delete and every adjacent-domain change that
// could relax a boundary must go through this service to enforce:
//   - Preview token validation (single-use, actor/draft/state-bound)
//   - Optimistic concurrency (revision check)
//   - Re-authorization of the actor
//   - Lockout invariant (at least one admin survives)
//   - Server-classified relaxation authority
//   - Atomic commit or full rollback
type GovernanceService struct {
	store     store.Store
	preview   *PreviewService
	perms     PermissionSource
	logger    *slog.Logger
	auditSink auditevent.Sink

	// deleteAuditSink receives the access_boundary/delete structured-log
	// event after a delete commits. initBoundaryServices sets it to a sink
	// over the server's shared asynchronous audit writer. Records through it
	// are async and best-effort, not persisted: queue-full, oversize and
	// closed-writer rejections are counted, and the shared audit writer
	// bypasses the process-wide level filter so raising SCION_LOG_LEVEL
	// above info does not drop delete events. When nil (test constructions),
	// DELETE falls back to auditSink. CREATE always uses auditSink; UPDATE
	// and recovery write history only and emit nothing.
	deleteAuditSink auditevent.Sink

	// eventBus publishes invalidation events after successful mutations.
	// If nil, no events are published.
	eventBus *InvalidationEventBus

	// nowFunc is injectable for testing. Defaults to time.Now.
	nowFunc func() time.Time
}

// NewGovernanceService creates a new GovernanceService.
func NewGovernanceService(s store.Store, preview *PreviewService, perms PermissionSource, logger *slog.Logger) *GovernanceService {
	if logger == nil {
		logger = slog.Default()
	}
	auditSink, err := auditevent.NewSlogSink(slog.New(logging.UnwrapLevelFilter(logger.Handler())))
	if err != nil {
		panic(fmt.Sprintf("initialize access-boundary audit sink: %v", err))
	}
	return &GovernanceService{
		store:     s,
		preview:   preview,
		perms:     perms,
		logger:    logger,
		auditSink: auditSink,
		nowFunc:   time.Now,
	}
}

// SetDeleteAuditSink configures the structured-log sink for committed deletes.
func (gs *GovernanceService) SetDeleteAuditSink(sink auditevent.Sink) {
	gs.deleteAuditSink = sink
}

// DeleteAuditSink returns the configured delete audit sink.
func (gs *GovernanceService) DeleteAuditSink() auditevent.Sink {
	return gs.deleteAuditSink
}

// SetAuditSink configures the synchronous structured-log sink for creates (and
// fallback for deletes).
func (gs *GovernanceService) SetAuditSink(sink auditevent.Sink) {
	gs.auditSink = sink
}

// AuditSink returns the configured audit sink.
func (gs *GovernanceService) AuditSink() auditevent.Sink {
	return gs.auditSink
}

// SetEventBus configures the invalidation event bus.
func (gs *GovernanceService) SetEventBus(bus *InvalidationEventBus) {
	gs.eventBus = bus
}

// SetLogger overrides the logger used by GovernanceService.
func (gs *GovernanceService) SetLogger(logger *slog.Logger) {
	gs.logger = logger
}

// Logger returns the logger used by GovernanceService.
func (gs *GovernanceService) Logger() *slog.Logger {
	return gs.logger
}

// SetNowFunc overrides the clock function used by GovernanceService.
func (gs *GovernanceService) SetNowFunc(fn func() time.Time) {
	gs.nowFunc = fn
}

// NowFunc returns the clock function used by GovernanceService.
func (gs *GovernanceService) NowFunc() func() time.Time {
	return gs.nowFunc
}

// Now returns the current time from the service's clock.
func (gs *GovernanceService) Now() time.Time {
	return gs.nowFunc()
}

func (gs *GovernanceService) auditCredential(ctx context.Context) (*auditevent.CredentialRef, error) {
	if gs.perms != nil {
		return gs.perms.AuditCredential(ctx)
	}
	return defaultAuditCredential(ctx)
}

// ---------------------------------------------------------------------------
// CommitRequest / CommitResult
// ---------------------------------------------------------------------------

// commitEventTypes maps operation names to their corresponding event type
// constants. Used by the commit path instead of string concatenation to
// ensure we use the canonical constants.
var commitEventTypes = map[string]string{
	"create": EventBoundaryCreated,
	"update": EventBoundaryUpdated,
	"delete": EventBoundaryDeleted,
}

const accessBoundaryAuditSinkFailureCode = "audit_sink_emit_failed"

// accessBoundaryAuditBuildFailureCode marks a committed delete whose
// structured-log event could not be built (so nothing was dispatched).
const accessBoundaryAuditBuildFailureCode = "audit_event_build_failed"

// CommitRequest describes a boundary mutation to be committed after preview.
type CommitRequest struct {
	// Operation is "create", "update", or "delete".
	Operation string

	// Draft is the proposed constraint state. Nil for delete.
	Draft *store.AccessConstraint

	// ConstraintID is the existing constraint ID. Empty for create.
	ConstraintID string

	// BaseRevision is the expected current revision. 0 for create.
	BaseRevision int64

	// PreviewToken is the opaque token from GeneratePreview.
	PreviewToken string

	// PreviewID is the semantic preview identifier from the PreviewResult.
	// Populated from the preview token validation rather than being
	// extracted by slicing the opaque token.
	PreviewID string

	// DraftHash is the SHA-256 of the canonicalized draft at preview time.
	// Populated from the PreviewResult rather than being extracted by
	// slicing the opaque token.
	DraftHash string

	// Actor is the principal requesting the mutation.
	Actor authzkernel.PrincipalContext

	// AuditRequest is trusted request metadata for the structured audit
	// envelope. It is nil for non-HTTP operations and tests without request
	// middleware.
	AuditRequest *auditevent.RequestRef

	// Credential is the identity the request is sent with. The commit
	// re-checks judge the actor's authority within its limits (a user
	// access token's selectors), and a commit sent with a user access
	// token may not relax a boundary. Nil for a caller with no request
	// credential.
	Credential principal.Identity
}

// ErrTokenRelaxationSessionOnly refuses a commit that relaxes a boundary
// (delete, or an update that adds permissions, changes subject or scope,
// or narrows or adds its time window) when it is sent with a user access
// token: relaxing a boundary needs a session.
var ErrTokenRelaxationSessionOnly = errors.New("relaxing an access constraint requires an interactive session")

// commitSentWithToken reports whether the commit is sent with a user access
// token, by its credential identity or by the request credential kind.
func commitSentWithToken(ctx context.Context, req CommitRequest) bool {
	if req.Credential != nil && !principal.IsNilIdentity(req.Credential) && principal.IsScopedUserIdentity(req.Credential) {
		return true
	}
	return principal.GetCredentialContextFromContext(ctx).Kind == principal.CredentialKindUAT
}

// commitActorPermissions returns the actor's effective permissions at the
// scope, within the limits of the request credential: a user access token's
// selectors are intersected as CanDelegate does
// (intersectCredentialCaveats); a session carries no limits.
func (gs *GovernanceService) commitActorPermissions(ctx context.Context, req CommitRequest, scopeType, scopeID string) ([]string, error) {
	perms, err := gs.perms.GetEffectivePermissions(
		ctx,
		NormalizePrincipalType(string(req.Actor.Kind)),
		req.Actor.ID,
		scopeType, scopeID,
	)
	if err != nil {
		return nil, err
	}
	if req.Credential != nil && !principal.IsNilIdentity(req.Credential) {
		perms = gs.perms.IntersectCredentialCaveats(req.Credential, perms)
	}
	return perms, nil
}

// CommitResult is the outcome of a successful commit.
type CommitResult struct {
	// Constraint is the resulting constraint record. Nil for delete.
	Constraint *store.AccessConstraint

	// Operation is the operation that was committed.
	Operation string

	// Classification is the server-determined mutation direction.
	Classification string

	// AuditID identifies the audit record of this mutation (a UUID).
	// For create and update it is the event ID of the
	// access_constraint_history row committed with the mutation. For delete
	// it is the event ID assigned to the post-commit structured-log event:
	// not a persisted record and not retrievable through any API, because the
	// constraint's history is deleted with it. A non-empty delete AuditID
	// does not guarantee the event was written: a dispatch failure is logged
	// with this event_id. For a delete it is empty if the event could not be
	// built or no sink is configured.
	AuditID string
}

// GovernanceError is a typed error for governance failures.
type GovernanceError struct {
	Code    string
	Message string
	Details map[string]interface{}
}

func (e *GovernanceError) Error() string {
	return e.Message
}

// ---------------------------------------------------------------------------
// CommitBoundaryChange — the core transactional commit
// ---------------------------------------------------------------------------

// CommitBoundaryChange validates the preview token, re-checks state in a
// transaction, enforces lockout, and applies the mutation atomically.
//
// Transaction steps:
//
//	a. Validate the preview token (PreviewService.ValidateToken)
//	b. Re-read the boundary (if update/delete) and verify revision matches
//	c. Re-read the constraint state the preview was bound to: the total
//	   constraint count and the (id, revision, updated_at) of every
//	   constraint in the draft's scope. Role bindings, group memberships and
//	   principal status are NOT part of this fingerprint.
//	d. Compare that constraint-state fingerprint to the preview's
//	e. If it changed: reject with preview_state_mismatch
//	f. Re-authorize the actor: verify they still hold access_constraint.admin
//	g. For relaxations and time-window changes: verify the actor holds
//	   authority over the permissions the change requires (server
//	   classification and the stored window choose the path). Order: a
//	   relaxation sent with a user access token is refused as session only;
//	   then the stored constraint of an update or delete is loaded once;
//	   then a token update whose window does not cover the stored one is
//	   refused as session only; then the authority check runs
//	h. Enforce lockout: at least one active direct user retains
//	   access_constraint.admin at the relevant scope
//	i. Apply the mutation (create/update/delete)
//	j. Commit the transaction
func (gs *GovernanceService) CommitBoundaryChange(ctx context.Context, req CommitRequest) (*CommitResult, error) {
	ctx = withAccessBoundaryAuditOperation(ctx)
	now := gs.nowFunc()

	// An update applies to the draft's ID, and every check below runs
	// against req.ConstraintID: the two must name the same constraint.
	// Refused before the token is validated, so the token is not consumed.
	if req.Operation == "update" && (req.Draft == nil || req.ConstraintID == "" || req.Draft.ID != req.ConstraintID) {
		return nil, &GovernanceError{
			Code:    apierr.ErrCodeInvalidRequest,
			Message: "an update draft must name the target constraint",
		}
	}

	// Step a: Validate the preview token.
	if err := gs.preview.ValidateToken(
		ctx, req.PreviewToken, req.Actor, req.Operation,
		req.ConstraintID, req.Draft, req.BaseRevision,
	); err != nil {
		if tve, ok := err.(*TokenValidationError); ok {
			return nil, &GovernanceError{
				Code:    tve.Code,
				Message: tve.Message,
			}
		}
		return nil, fmt.Errorf("token validation failed: %w", err)
	}

	// Step f: Re-authorize the actor — verify they still hold access_constraint.admin.
	if err := gs.reauthorizeActor(ctx, req); err != nil {
		return nil, err
	}

	// Determine scope for lockout check.
	scopeType, scopeID := gs.ResolveScope(ctx, req)

	// Compute server classification by re-running the preview engine logic.
	classification, err := gs.classifyOperation(ctx, req, now)
	if err != nil {
		return nil, fmt.Errorf("classification failed: %w", err)
	}

	// Step g: For relaxations and time-window changes, verify the actor has
	// sufficient authority. A relaxation sent with a user access token is
	// refused first: it needs a session.
	relaxes := classification == ClassificationRelax || classification == ClassificationMixed
	if relaxes && commitSentWithToken(ctx, req) {
		return nil, ErrTokenRelaxationSessionOnly
	}

	// The stored constraint of an update or delete, loaded once for the
	// time-window and authority checks below.
	var stored *store.AccessConstraint
	if req.ConstraintID != "" && (req.Operation == "update" || req.Operation == "delete") {
		stored, err = gs.store.GetAccessConstraint(ctx, req.ConstraintID)
		if err != nil {
			return nil, fmt.Errorf("failed to load stored constraint: %w", err)
		}
	}
	windowUpdate := req.Operation == "update" && req.Draft != nil && stored != nil

	// A user access token may not narrow or add a constraint's time window:
	// the constraint is inactive outside its window, so an update whose
	// window does not cover the stored one relaxes the boundary and needs a
	// session.
	if windowUpdate && commitSentWithToken(ctx, req) && !constraintWindowCovers(req.Draft, stored) {
		return nil, ErrTokenRelaxationSessionOnly
	}

	// Any change to the time window (a bound added, removed or moved, in
	// either direction) needs the relaxation authority whatever the
	// classification, for session and token commits alike.
	windowChanged := windowUpdate && constraintWindowChanged(req.Draft, stored)
	if relaxes || windowChanged {
		if err := gs.CheckRelaxationAuthority(ctx, req, stored, scopeType, scopeID); err != nil {
			return nil, err
		}
	}

	// Step h: Enforce lockout invariant (for create/update only — delete can only relax).
	if req.Operation != "delete" {
		if err := gs.enforceLockout(ctx, req, scopeType, scopeID, now); err != nil {
			return nil, err
		}
	}

	// Steps b, i, j: apply the mutation. CREATE and UPDATE persist their
	// purpose-specific history row from one typed envelope in the same
	// transaction as the mutation. DELETE cascades the constraint's history,
	// so it writes no row; it emits one structured-log event after commit.
	var deletedState *store.AccessConstraint
	var result *CommitResult
	var committedAuditEvent *auditevent.EnvelopeV1
	switch req.Operation {
	case "create":
		createResult, event, err := gs.CreateAccessConstraintWithAudit(ctx, req, classification)
		if err != nil {
			return nil, fmt.Errorf("create failed: %w", err)
		}
		result = createResult
		committedAuditEvent = &event

	case "update":
		updateResult, err := gs.updateAccessConstraintWithAudit(ctx, req, classification)
		if err != nil {
			if errors.Is(err, store.ErrRevisionConflict) {
				return nil, &GovernanceError{
					Code:    apierr.ErrCodeStaleAuthorizationPreview,
					Message: "constraint was modified by another operation since preview",
				}
			}
			return nil, fmt.Errorf("update failed: %w", err)
		}
		result = updateResult

	case "delete":
		// Atomically lock, verify revision, delete, and capture the deleted
		// state for the post-commit log event.
		deleted, err := gs.store.DeleteAccessConstraint(ctx, req.ConstraintID, req.BaseRevision)
		if err != nil {
			if errors.Is(err, store.ErrRevisionConflict) {
				return nil, &GovernanceError{
					Code:    apierr.ErrCodeStaleAuthorizationPreview,
					Message: "constraint was modified by another operation since preview",
				}
			}
			return nil, fmt.Errorf("delete failed: %w", err)
		}
		deletedState = deleted
		result = &CommitResult{
			Operation:      "delete",
			Classification: classification,
		}

	default:
		return nil, &GovernanceError{
			Code:    apierr.ErrCodeInvalidRequest,
			Message: fmt.Sprintf("invalid operation %q", req.Operation),
		}
	}

	// The create event crosses the configured structured-log boundary only
	// after the live row and history transaction commits. Dispatch failure is
	// observable but cannot make the committed command untrue.
	if committedAuditEvent != nil && gs.auditSink != nil {
		if err := gs.auditSink.Emit(ctx, *committedAuditEvent); err != nil {
			gs.logger.ErrorContext(ctx, "failed to dispatch committed access boundary audit event",
				"event_id", committedAuditEvent.EventID,
				"constraint_id", result.Constraint.ID,
				"failure_code", accessBoundaryAuditSinkFailureCode,
			)
		}
	}

	// The delete event is a structured-log record only. It is built and
	// dispatched after the delete commits, so neither a build nor a dispatch
	// failure can undo or compensate the delete; each is logged with its own
	// failure code. Its event ID is returned as the delete's AuditID:
	// it identifies a log event, is not retrievable through any API, and is
	// not backed by history (the constraint's history cascaded with it).
	if req.Operation == "delete" && deletedState != nil {
		gs.emitAccessConstraintDeleteEvent(ctx, req, deletedState, result)
	}

	// Publish invalidation event after successful commit (outside transaction).
	if gs.eventBus != nil {
		constraintID := req.ConstraintID
		if result.Constraint != nil && constraintID == "" {
			constraintID = result.Constraint.ID
		}
		eventType, ok := commitEventTypes[req.Operation]
		if !ok {
			gs.logger.Error("unknown operation for event publication — skipping event",
				"operation", req.Operation,
				"constraint_id", constraintID,
			)
		} else {
			gs.eventBus.Publish(InvalidationEvent{
				Type:      eventType,
				EntityID:  constraintID,
				Timestamp: gs.nowFunc(),
			})
		}
	}

	gs.logger.Info("boundary change committed",
		"operation", result.Operation,
		"classification", result.Classification,
		"actor", req.Actor.ID,
		"constraint_id", req.ConstraintID,
		"audit_id", result.AuditID,
	)

	return result, nil
}

// emitAccessConstraintDeleteEvent builds and dispatches the
// access_boundary/delete event for a committed delete and sets
// result.AuditID to its event ID. Failures are logged and never returned.
func (gs *GovernanceService) emitAccessConstraintDeleteEvent(ctx context.Context, req CommitRequest, deleted *store.AccessConstraint, result *CommitResult) {
	sink := gs.deleteAuditSink
	if sink == nil {
		sink = gs.auditSink
	}
	if sink == nil {
		return
	}
	event, err := buildAccessConstraintDeleteEvent(ctx, req, deleted, result.Classification, gs.auditCredential)
	if err != nil {
		gs.logger.ErrorContext(ctx, "failed to build committed access boundary delete audit event",
			"constraint_id", deleted.ID,
			"failure_code", accessBoundaryAuditBuildFailureCode,
		)
		return
	}
	result.AuditID = event.EventID
	if err := sink.Emit(ctx, event); err != nil {
		gs.logger.ErrorContext(ctx, "failed to dispatch committed access boundary audit event",
			"event_id", event.EventID,
			"constraint_id", deleted.ID,
			"failure_code", accessBoundaryAuditSinkFailureCode,
		)
	}
}

// ---------------------------------------------------------------------------
// Re-authorization
// ---------------------------------------------------------------------------

// reauthorizeActor verifies the actor still holds access_constraint.admin,
// within the limits of the request credential (commitActorPermissions).
// Uses getEffectivePermissions instead of Decide: the governance service
// operates at the principal level.
func (gs *GovernanceService) reauthorizeActor(ctx context.Context, req CommitRequest) error {
	scopeType, scopeID := gs.ResolveScope(ctx, req)
	actorPerms, err := gs.commitActorPermissions(ctx, req, scopeType, scopeID)
	if err != nil {
		return &GovernanceError{
			Code:    apierr.ErrCodeMutationPermissionLost,
			Message: fmt.Sprintf("failed to resolve actor permissions: %v", err),
		}
	}

	for _, p := range actorPerms {
		if p == PermissionConstraintAdmin {
			return nil
		}
	}

	return &GovernanceError{
		Code:    apierr.ErrCodeMutationPermissionLost,
		Message: "actor no longer holds access_constraint.admin permission",
	}
}

// ---------------------------------------------------------------------------
// Classification
// ---------------------------------------------------------------------------

// classifyOperation determines the server classification for the mutation.
func (gs *GovernanceService) classifyOperation(ctx context.Context, req CommitRequest, now time.Time) (string, error) {
	// For delete: always a relaxation (removing a boundary widens authority).
	if req.Operation == "delete" {
		return ClassificationRelax, nil
	}

	// For create: always a tightening (adding a boundary restricts authority).
	if req.Operation == "create" {
		// Check if the new constraint allows access_constraint.admin — a purely
		// administrative constraint that includes admin is "tighten" or "no_effect"
		// but never a relaxation.
		return ClassificationTighten, nil
	}

	// For update: compare existing and proposed to determine direction.
	if req.ConstraintID == "" {
		return ClassificationTighten, nil
	}

	existing, err := gs.store.GetAccessConstraint(ctx, req.ConstraintID)
	if err != nil {
		return "", fmt.Errorf("failed to load existing constraint: %w", err)
	}

	existingPerms := make(map[string]struct{}, len(existing.MaximumPermissions))
	for _, p := range existing.MaximumPermissions {
		existingPerms[p] = struct{}{}
	}

	proposedPerms := make(map[string]struct{}, len(req.Draft.MaximumPermissions))
	for _, p := range req.Draft.MaximumPermissions {
		proposedPerms[p] = struct{}{}
	}

	hasRemoved := false
	hasAdded := false
	for p := range existingPerms {
		if _, ok := proposedPerms[p]; !ok {
			hasRemoved = true // Permission removed from max set = tightening.
		}
	}
	for p := range proposedPerms {
		if _, ok := existingPerms[p]; !ok {
			hasAdded = true // Permission added to max set = relaxing.
		}
	}

	// Also consider subject/scope changes.
	existingHub := StoreToHubAccessConstraint(existing)
	proposedHub := StoreToHubAccessConstraint(req.Draft)
	if existingHub != nil && proposedHub != nil {
		if existingHub.Subject != proposedHub.Subject || existingHub.Scope != proposedHub.Scope {
			// Subject/scope change requires full re-evaluation — treat as mixed.
			return ClassificationMixed, nil
		}
	}

	if hasRemoved && hasAdded {
		return ClassificationMixed, nil
	}
	if hasAdded {
		return ClassificationRelax, nil
	}
	if hasRemoved {
		return ClassificationTighten, nil
	}
	return ClassificationTighten, nil // No permission changes = default to tighten.
}

// constraintWindowChanged reports whether proposed and existing differ in
// NotBefore or ExpiresAt: a bound set on one side only, or set to different
// instants. Instants are compared exactly (time.Equal, any time zone), so a
// bound moved by less than a second is a change; no rounding is applied.
func constraintWindowChanged(proposed, existing *store.AccessConstraint) bool {
	return !TimeBoundEqual(proposed.NotBefore, existing.NotBefore) ||
		!TimeBoundEqual(proposed.ExpiresAt, existing.ExpiresAt)
}

// TimeBoundEqual reports whether two optional time bounds are both unset or
// both set to the same instant.
func TimeBoundEqual(a, b *time.Time) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return a.Equal(*b)
}

// ---------------------------------------------------------------------------
// Relaxation authority
// ---------------------------------------------------------------------------

// CheckRelaxationAuthority verifies the actor holds every permission a
// relaxation or a time-window change requires. stored is the constraint
// being updated or deleted (nil for create).
func (gs *GovernanceService) CheckRelaxationAuthority(ctx context.Context, req CommitRequest, stored *store.AccessConstraint, scopeType, scopeID string) error {
	// Get the actor's effective permissions at the relevant scope, within
	// the request credential's limits.
	actorPerms, err := gs.commitActorPermissions(ctx, req, scopeType, scopeID)
	if err != nil {
		return &GovernanceError{
			Code:    apierr.ErrCodeInsufficientRelaxationAuthority,
			Message: fmt.Sprintf("failed to resolve actor permissions: %v", err),
		}
	}

	actorPermSet := make(map[string]struct{}, len(actorPerms))
	for _, p := range actorPerms {
		actorPermSet[p] = struct{}{}
	}

	// Determine which permissions the change requires authority over.
	var requiredPerms []string
	if req.Operation == "delete" {
		// Delete restores all permissions the boundary was removing. Ideally
		// requiredPerms would contain every permission NOT in the boundary's
		// max set (the permissions the boundary was restricting), but we lack
		// a full permission registry to enumerate "everything else."
		//
		// Conservative approach: require the actor to hold authority over all
		// permissions in the boundary's max set. Rationale: the boundary
		// governs these permissions; deleting it restores unrestricted access
		// to them (and more). If the actor does not even hold authority over
		// the permissions the boundary explicitly allows, they should not be
		// able to remove the boundary.
		if stored != nil {
			requiredPerms = append(requiredPerms, stored.MaximumPermissions...)
		}
	} else if req.Operation == "update" && req.Draft != nil && stored != nil {
		// Permissions being added to the max set are being "relaxed" (restored).
		storedSet := make(map[string]struct{}, len(stored.MaximumPermissions))
		for _, p := range stored.MaximumPermissions {
			storedSet[p] = struct{}{}
		}
		for _, p := range req.Draft.MaximumPermissions {
			if _, ok := storedSet[p]; !ok {
				requiredPerms = append(requiredPerms, p)
			}
		}
		// Any change to the time window, in either direction, needs the
		// same authority as delete: every permission in the stored
		// constraint's max set. One rule covers every change to when a
		// boundary applies; a narrowed or added window lifts the boundary
		// outside it, and a widened or removed window re-times it.
		if constraintWindowChanged(req.Draft, stored) {
			requiredPerms = append(requiredPerms, stored.MaximumPermissions...)
		}
	}

	// The actor must hold each permission the change requires.
	var missingPerms []string
	for _, p := range requiredPerms {
		if _, ok := actorPermSet[p]; !ok {
			missingPerms = append(missingPerms, p)
		}
	}

	if len(missingPerms) > 0 {
		return &GovernanceError{
			Code:    apierr.ErrCodeInsufficientRelaxationAuthority,
			Message: fmt.Sprintf("actor lacks authority over %d permission(s) this change requires", len(missingPerms)),
			Details: map[string]interface{}{
				"missingPermissionIds": missingPerms,
			},
		}
	}

	return nil
}

// ---------------------------------------------------------------------------
// Lockout invariant
// ---------------------------------------------------------------------------

// enforceLockout verifies that at least one active direct user retains
// access_constraint.admin at the relevant scope after the proposed change.
// Zero resolved admins = conflict error, NEVER a degraded-state pass.
func (gs *GovernanceService) enforceLockout(ctx context.Context, req CommitRequest, scopeType, scopeID string, now time.Time) error {
	// Use PreviewService's lockout assessment (which uses the proposed state).
	var existing, proposed *AccessConstraint
	if req.ConstraintID != "" {
		sc, err := gs.store.GetAccessConstraint(ctx, req.ConstraintID)
		if err != nil {
			return fmt.Errorf("failed to load constraint for lockout check: %w", err)
		}
		existing = StoreToHubAccessConstraint(sc)
	}
	if req.Draft != nil {
		proposed = StoreToHubAccessConstraint(req.Draft)
		if req.ConstraintID != "" {
			proposed.ID = req.ConstraintID
		}
	}

	assessment := gs.preview.AssessLockout(ctx, PreviewRequest{
		Operation:    req.Operation,
		Draft:        req.Draft,
		ConstraintID: req.ConstraintID,
		BaseRevision: req.BaseRevision,
		Actor:        req.Actor,
	}, existing, proposed, now)

	if assessment.Safe == nil {
		// Undetermined lockout = conflict, not pass.
		return &GovernanceError{
			Code:    ErrCodeConstraintAdminLockout,
			Message: fmt.Sprintf("lockout assessment undetermined: %s", assessment.UndeterminedReason),
		}
	}

	if !*assessment.Safe {
		remaining := 0
		if assessment.RemainingActiveDirectAdmins != nil {
			remaining = *assessment.RemainingActiveDirectAdmins
		}
		return &GovernanceError{
			Code:    ErrCodeConstraintAdminLockout,
			Message: fmt.Sprintf("mutation would leave %d constraint admin(s); at least one active direct user must retain access_constraint.admin", remaining),
			Details: map[string]interface{}{
				"remainingAdmins": remaining,
			},
		}
	}

	return nil
}

// ---------------------------------------------------------------------------
// Adjacent-domain governance gates
// ---------------------------------------------------------------------------

// AdjacentDomainCheck is the result of checking whether an adjacent-domain
// operation requires boundary review.
type AdjacentDomainCheck struct {
	// ReviewRequired is true when the operation affects a boundary-relevant entity.
	ReviewRequired bool

	// ImpactURL is the URL to preview the impact of this operation.
	ImpactURL string

	// AffectedBoundaryIDs lists the boundary IDs affected.
	AffectedBoundaryIDs []string

	// Message is a human-readable explanation.
	Message string
}

// CheckGroupMemberRemoval checks whether removing a member from a group
// requires boundary review. Returns security_review_required if the group is
// a constraint-bearing group (appears as a boundary subject).
func (gs *GovernanceService) CheckGroupMemberRemoval(ctx context.Context, groupID, memberType, memberID string) (*AdjacentDomainCheck, error) {
	boundaryIDs, err := gs.findConstraintBearingGroupBoundaries(ctx, groupID)
	if err != nil {
		return nil, fmt.Errorf("failed to check constraint-bearing group: %w", err)
	}

	if len(boundaryIDs) == 0 {
		return &AdjacentDomainCheck{ReviewRequired: false}, nil
	}

	return &AdjacentDomainCheck{
		ReviewRequired:      true,
		AffectedBoundaryIDs: boundaryIDs,
		Message:             fmt.Sprintf("group %s is referenced by %d access boundary(ies); removing member %s:%s requires impact review", groupID, len(boundaryIDs), memberType, memberID),
	}, nil
}

// CheckGroupDeletion checks whether deleting a group requires boundary review.
func (gs *GovernanceService) CheckGroupDeletion(ctx context.Context, groupID string) (*AdjacentDomainCheck, error) {
	boundaryIDs, err := gs.findConstraintBearingGroupBoundaries(ctx, groupID)
	if err != nil {
		return nil, fmt.Errorf("failed to check constraint-bearing group: %w", err)
	}

	if len(boundaryIDs) == 0 {
		return &AdjacentDomainCheck{ReviewRequired: false}, nil
	}

	return &AdjacentDomainCheck{
		ReviewRequired:      true,
		AffectedBoundaryIDs: boundaryIDs,
		Message:             fmt.Sprintf("group %s is referenced by %d access boundary(ies); deletion requires impact review", groupID, len(boundaryIDs)),
	}, nil
}

// CheckRoleBindingChange checks whether creating, replacing, removing, or
// expiring a role binding requires boundary review. This applies when the
// role includes access_constraint.admin — the lockout invariant must survive.
func (gs *GovernanceService) CheckRoleBindingChange(ctx context.Context, bindingID string, roleDefID string, isRemoval bool) (*AdjacentDomainCheck, error) {
	// Check if the role includes access_constraint.admin.
	rd, err := gs.store.GetRoleDefinition(ctx, roleDefID)
	if err != nil {
		return nil, fmt.Errorf("failed to load role definition: %w", err)
	}

	if !RoleHasConstraintAdmin(rd) {
		return &AdjacentDomainCheck{ReviewRequired: false}, nil
	}

	return &AdjacentDomainCheck{
		ReviewRequired: true,
		Message:        fmt.Sprintf("role %q includes %s; this change requires lockout invariant verification", rd.Name, PermissionConstraintAdmin),
	}, nil
}

// ---------------------------------------------------------------------------
// RoleBinding replacement in one transaction
// ---------------------------------------------------------------------------

// ReplaceRoleBindingOptions configures optional transactional hooks for
// ReplaceRoleBindingWithOptions.
type ReplaceRoleBindingOptions struct {
	// PreMutationCheck runs inside WithTx after LockInvitedHubRoleGuard (if
	// taken) and before binding creation/deletion. Callers use it for
	// serialized invariants such as checkLastSuperAdminTx.
	PreMutationCheck func(ctx context.Context, tx store.Store, existing *store.RoleBinding, oldRD, newRD *store.RoleDefinition) error
	// AuditHook runs inside WithTx after the replacement binding is created
	// and the old binding is deleted, so the mutation and its audit record
	// commit or roll back together.
	AuditHook func(ctx context.Context, tx store.Store, existing, created *store.RoleBinding, oldRD, newRD *store.RoleDefinition) error
}

// ReplaceRoleBinding replaces a role binding in one transaction, so a
// grant downgrade never leaves both the old and the new binding active.
// When the old role carries access_constraint.admin, the replacement runs
// the lockout check (CheckRoleBindingRemovalAdminLockout) on the old
// binding's scope unless the new binding keeps that admin: its role
// carries access_constraint.admin, it names the same principal at the
// same scope, and its validity window covers the old one
// (bindingWindowCovers). The check takes the admin-guard lock, the same
// lock the user and role-binding removal paths take, so it reads the
// state the transaction then writes. As with a binding delete, the new
// binding does not count as a remaining admin: to hand the only admin
// role at a scope to another principal or scope, add the new binding
// first, then remove the old one.
func (gs *GovernanceService) ReplaceRoleBinding(ctx context.Context, oldBindingID string, newBinding *store.RoleBinding, previewToken string) (*store.RoleBinding, error) {
	return gs.ReplaceRoleBindingWithOptions(ctx, oldBindingID, newBinding, previewToken, ReplaceRoleBindingOptions{})
}

// ReplaceRoleBindingWithOptions is ReplaceRoleBinding with optional
// transactional pre-mutation and audit hooks.
func (gs *GovernanceService) ReplaceRoleBindingWithOptions(ctx context.Context, oldBindingID string, newBinding *store.RoleBinding, previewToken string, opts ReplaceRoleBindingOptions) (*store.RoleBinding, error) {
	var created *store.RoleBinding
	err := gs.store.WithTx(ctx, func(tx store.Store) error {
		var txErr error
		created, txErr = gs.ReplaceRoleBindingTx(ctx, tx, oldBindingID, newBinding, opts)
		return txErr
	})
	if err != nil {
		return nil, err
	}
	return created, nil
}

// ReplaceRoleBindingTx performs an atomic role-binding replacement inside a
// caller-managed transaction (tx). Callers that need to commit the replacement
// atomically alongside another store write (such as updating
// server.auth.default_user_role in hub_settings) invoke this inside WithTx.
func (gs *GovernanceService) ReplaceRoleBindingTx(ctx context.Context, tx store.Store, oldBindingID string, newBinding *store.RoleBinding, opts ReplaceRoleBindingOptions) (*store.RoleBinding, error) {
	existing, err := tx.GetRoleBinding(ctx, oldBindingID)
	if err != nil {
		return nil, fmt.Errorf("failed to load existing binding: %w", err)
	}

	oldRD, err := tx.GetRoleDefinition(ctx, existing.RoleDefinitionID)
	if err != nil {
		return nil, fmt.Errorf("failed to load old role definition: %w", err)
	}
	newRD, err := tx.GetRoleDefinition(ctx, newBinding.RoleDefinitionID)
	if err != nil {
		return nil, fmt.Errorf("failed to load new role definition: %w", err)
	}

	// Acquire LockInvitedHubRoleGuard (when replacing with a group-scoped
	// built-in system hub role) first in transaction lock order, before
	// LockConstraintAdminGuard or row writes (ptone/scion#8081).
	if err := gs.perms.RejectInvitedHubRoleBinding(ctx, tx, newBinding); err != nil {
		return nil, err
	}

	if opts.PreMutationCheck != nil {
		if err := opts.PreMutationCheck(ctx, tx, existing, oldRD, newRD); err != nil {
			return nil, err
		}
	}

	// Removing or moving an admin binding must leave a constraint
	// admin at the old binding's scope.
	keepsAdmin := RoleHasConstraintAdmin(newRD) &&
		newBinding.PrincipalType == existing.PrincipalType &&
		newBinding.PrincipalID == existing.PrincipalID &&
		newBinding.ScopeType == existing.ScopeType &&
		newBinding.ScopeID == existing.ScopeID &&
		bindingWindowCovers(newBinding, existing)
	if RoleHasConstraintAdmin(oldRD) && !keepsAdmin {
		if err := CheckRoleBindingRemovalAdminLockout(ctx, tx, gs.nowFunc(), existing); err != nil {
			return nil, err
		}
	}

	// For project-scoped replacements, acquire the project membership lock
	// after the constraint-admin guard (matching UpdateMemberRole and
	// RemoveMember lock order: admin guard -> project lock) so concurrent
	// project membership changes and membership-loss checks serialize cleanly.
	if existing.ScopeType == store.RoleScopeProject && existing.ScopeID != "" {
		if err := tx.LockProjectForMembership(ctx, existing.ScopeID); err != nil {
			return nil, fmt.Errorf("lock project: %w", err)
		}
	}

	// Carry forward continuous effective start across an atomic
	// qualifying -> qualifying project role replacement for the same principal
	// and scope so desktop grants backed by existing do not suffer a synthetic
	// continuity gap.
	if existing.ScopeType == store.RoleScopeProject &&
		newBinding.ScopeType == store.RoleScopeProject &&
		newBinding.ScopeID == existing.ScopeID &&
		newBinding.PrincipalType == existing.PrincipalType &&
		newBinding.PrincipalID == existing.PrincipalID &&
		oldRD != nil && newRD != nil &&
		oldRD.ConfersProjectMembership() && newRD.ConfersProjectMembership() &&
		authzkernel.BindingActivationOK(existing, gs.nowFunc()) {
		cp := *newBinding
		cp.EffectiveSince = existing.EffectiveStart()
		newBinding = &cp
	}

	// The create and the delete commit together or not at all.
	created, err := tx.CreateRoleBinding(ctx, newBinding)
	if err != nil {
		return nil, fmt.Errorf("failed to create replacement binding: %w", err)
	}
	if err := tx.DeleteRoleBinding(ctx, oldBindingID); err != nil {
		return nil, fmt.Errorf("failed to delete old binding: %w", err)
	}

	if opts.AuditHook != nil {
		if err := opts.AuditHook(ctx, tx, existing, created, oldRD, newRD); err != nil {
			return nil, err
		}
	}
	return created, nil
}

// bindingWindowCovers reports whether outer is active (isBindingActive)
// at every time inner is: outer's NotBefore is unset or no later than
// inner's, and outer's ExpiresAt is unset or no earlier than inner's,
// where an inner binding with no expiry needs an outer one with none.
func bindingWindowCovers(outer, inner *store.RoleBinding) bool {
	return timeWindowCovers(outer.NotBefore, outer.ExpiresAt, inner.NotBefore, inner.ExpiresAt)
}

// constraintWindowCovers reports whether the outer constraint's time window
// covers the inner one: the outer constraint is active whenever the inner
// one is. A nil bound is unbounded.
func constraintWindowCovers(outer, inner *store.AccessConstraint) bool {
	return timeWindowCovers(outer.NotBefore, outer.ExpiresAt, inner.NotBefore, inner.ExpiresAt)
}

// timeWindowCovers reports whether the window [outerNotBefore, outerExpiresAt]
// covers [innerNotBefore, innerExpiresAt]. A nil bound is unbounded.
func timeWindowCovers(outerNotBefore, outerExpiresAt, innerNotBefore, innerExpiresAt *time.Time) bool {
	if outerNotBefore != nil && (innerNotBefore == nil || outerNotBefore.After(*innerNotBefore)) {
		return false
	}
	if outerExpiresAt != nil && (innerExpiresAt == nil || outerExpiresAt.Before(*innerExpiresAt)) {
		return false
	}
	return true
}

// AdminRemoval describes the constraint-admin authority a mutation takes
// away. Exactly one field is set.
type AdminRemoval struct {
	// userID is a user who loses all authority (suspension or deletion).
	userID string
	// userAction names the user change for the refusal message.
	userAction UserRemovalAction
	// bindings are role bindings at one scope, each carrying
	// access_constraint.admin, being removed or downgraded together.
	bindings []*store.RoleBinding
}

// NewUserAdminRemoval constructs an AdminRemoval describing a user removal
// (suspend or delete) for lockout checks.
func NewUserAdminRemoval(userID string, action UserRemovalAction) AdminRemoval {
	return AdminRemoval{userID: userID, userAction: action}
}

// CheckConstraintAdminLockout is the single lockout check for the
// changes that can remove a constraint admin: suspending a user, deleting
// a user, and removing or downgrading an admin role binding. It returns a
// *GovernanceError with ErrCodeConstraintAdminLockout when the change
// would leave the scope with no active user holding
// access_constraint.admin, now or once scheduled constraints activate.
// Only active users with a binding active at now count
// (ResolveConstraintAdminUsers). At the activation time of a scheduled
// constraint, an admin counts only through an admin binding at the scope
// still valid at that time.
//
// st may be a transaction handle so the check reads the same state the
// caller then writes.
func CheckConstraintAdminLockout(ctx context.Context, st store.Store, now time.Time, scopeType, scopeID string, rm AdminRemoval) error {
	adminUsers, inactiveOnly, err := ResolveConstraintAdmins(ctx, st, now, scopeType, scopeID)
	if err != nil {
		return &GovernanceError{
			Code:    ErrCodeConstraintAdminLockout,
			Message: fmt.Sprintf("failed to resolve admin users for lockout check: %v", err),
		}
	}

	if rm.userID != "" {
		// A user who is not an active admin here removes no admin
		// authority from this scope. A user whose admin bindings here
		// are all outside their activation window (inactiveOnly) still
		// has the scope judged, over the active admins.
		isAdmin := inactiveOnly[rm.userID]
		for _, au := range adminUsers {
			if au.userID == rm.userID {
				isAdmin = true
				break
			}
		}
		if !isAdmin {
			return nil
		}
	} else if len(adminUsers) == 0 {
		// Zero admins = conflict, not pass.
		return &GovernanceError{
			Code:    ErrCodeConstraintAdminLockout,
			Message: "no constraint admins found; cannot remove admin role binding",
		}
	}

	// A binding removal is judged against the other bindings at the
	// binding's own scope. A read failure counts every admin as losing
	// authority, so the check fails closed.
	var scopeBindings []*store.RoleBinding
	scopeReadOK := true
	if len(rm.bindings) > 0 {
		if scopeBindings, err = st.ListRoleBindingsForScope(ctx, scopeType, scopeID); err != nil {
			scopeReadOK = false
		}
	}

	// Admins that keep access_constraint.admin after the change.
	var surviving []AdminUserInfo
	for _, au := range adminUsers {
		if !adminLosesAuthority(ctx, st, now, au, rm, scopeBindings, scopeReadOK) {
			surviving = append(surviving, au)
		}
	}

	if len(surviving) == 0 {
		return &GovernanceError{
			Code:    ErrCodeConstraintAdminLockout,
			Message: rm.lockoutMessage(""),
		}
	}

	// Check scheduled state: constraints with future activation windows
	// (NotBefore in the future) or those currently active may further
	// restrict admin permissions. Use IsActiveInMostRestrictiveState to
	// include future-activating constraints in the evaluation, matching
	// the approach in AssessLockout.
	constraints, err := st.ListConstraintsForScope(ctx, scopeType, scopeID)
	if err != nil {
		return &GovernanceError{
			Code:    ErrCodeConstraintAdminLockout,
			Message: fmt.Sprintf("failed to load constraints for scheduled-state lockout check: %v", err),
		}
	}

	// Filter to constraints that restrict admin in most-restrictive state
	// (including future-activating ones that have not yet expired).
	var restricting []*store.AccessConstraint
	for _, c := range constraints {
		if c.Disabled {
			continue
		}
		cond := ConstraintCondition{}
		if c.NotBefore != nil {
			cond.NotBefore = *c.NotBefore
		}
		if c.ExpiresAt != nil {
			cond.ExpiresAt = *c.ExpiresAt
		}
		if !cond.IsActiveInMostRestrictiveState(now) {
			continue
		}
		if ConstraintAllowsPermissionStore(c, PermissionConstraintAdmin) {
			continue
		}
		restricting = append(restricting, c)
	}

	if len(restricting) == 0 {
		return nil
	}
	scheduledSurviving := 0
	for _, au := range surviving {
		if !ConstraintsBlockUser(restricting, au) {
			scheduledSurviving++
		}
	}
	if scheduledSurviving == 0 {
		return &GovernanceError{
			Code:    ErrCodeConstraintAdminLockout,
			Message: rm.lockoutMessage(" when scheduled constraints activate"),
		}
	}

	// At each later activation time, a remaining admin counts only
	// through an admin binding at the scope still valid at that time
	// (isBindingActive at the activation time).
	var activations []time.Time
	for _, c := range restricting {
		if c.NotBefore == nil || !c.NotBefore.After(now) {
			continue
		}
		dup := false
		for _, at := range activations {
			dup = dup || at.Equal(*c.NotBefore)
		}
		if !dup {
			activations = append(activations, *c.NotBefore)
		}
	}
	if len(activations) == 0 {
		return nil
	}
	if len(rm.bindings) == 0 {
		scopeBindings, err = st.ListRoleBindingsForScope(ctx, scopeType, scopeID)
		scopeReadOK = err == nil
	}
	if !scopeReadOK {
		return &GovernanceError{
			Code:    ErrCodeConstraintAdminLockout,
			Message: "failed to load role bindings for scheduled-state lockout check",
		}
	}
	removed := removedBindingIDs(rm)
	for _, at := range activations {
		survivesAt := false
		for _, au := range surviving {
			if adminHoldsAt(ctx, st, at, au, removed, scopeBindings) &&
				!ConstraintsBlockUser(restricting, au) {
				survivesAt = true
				break
			}
		}
		if !survivesAt {
			return &GovernanceError{
				Code:    ErrCodeConstraintAdminLockout,
				Message: rm.lockoutMessage(" when scheduled constraints activate"),
			}
		}
	}
	return nil
}

// UserRemovalAction is the user change that removes admin authority.
type UserRemovalAction int

const (
	UserRemovalSuspend UserRemovalAction = iota
	UserRemovalDelete
)

// lockoutMessage returns the refusal message, naming the action.
func (rm AdminRemoval) lockoutMessage(suffix string) string {
	action := "removing this role binding"
	if rm.userID != "" {
		action = "suspending this user"
		if rm.userAction == UserRemovalDelete {
			action = "deleting this user"
		}
	}
	return action + " would leave zero constraint admins" + suffix
}

// adminLosesAuthority reports whether the admin au loses
// access_constraint.admin through the removal rm. For a binding removal,
// au loses it when a removed binding covers au (a user binding for au, or
// a group binding for one of au's effective groups) and no binding in
// scopeBindings, the bindings at the removed bindings' scope, that is not
// itself removed, is active at now (isBindingActive), covers au and
// carries access_constraint.admin. A binding that is not yet valid or
// has expired keeps no admin. When scopeReadOK is false the scope
// bindings could not be read and every covered admin counts as a loss,
// so the check fails closed.
func adminLosesAuthority(ctx context.Context, st store.Store, now time.Time, au AdminUserInfo, rm AdminRemoval, scopeBindings []*store.RoleBinding, scopeReadOK bool) bool {
	if rm.userID != "" {
		return au.userID == rm.userID
	}
	covered := false
	for _, b := range rm.bindings {
		covered = covered || bindingCoversAdmin(b, au)
	}
	if !covered {
		return false
	}
	if !scopeReadOK {
		return true
	}
	return !adminHoldsAt(ctx, st, now, au, removedBindingIDs(rm), scopeBindings)
}

// removedBindingIDs returns the IDs of the bindings rm removes.
func removedBindingIDs(rm AdminRemoval) map[string]bool {
	removed := make(map[string]bool, len(rm.bindings))
	for _, b := range rm.bindings {
		removed[b.ID] = true
	}
	return removed
}

// adminHoldsAt reports whether a binding in scopeBindings that is not in
// removed is active at at (isBindingActive), covers au and carries
// access_constraint.admin. A binding whose role cannot be read keeps no
// admin, so the check fails closed.
func adminHoldsAt(ctx context.Context, st store.Store, at time.Time, au AdminUserInfo, removed map[string]bool, scopeBindings []*store.RoleBinding) bool {
	for _, b := range scopeBindings {
		if removed[b.ID] || !authzkernel.BindingActivationOK(b, at) || !bindingCoversAdmin(b, au) {
			continue
		}
		rd, err := st.GetRoleDefinition(ctx, b.RoleDefinitionID)
		if err != nil {
			continue // fail closed: an unreadable role keeps no admin
		}
		if RoleHasConstraintAdmin(rd) {
			return true
		}
	}
	return false
}

// bindingCoversAdmin reports whether b grants its role to au, directly or
// through one of au's effective groups.
func bindingCoversAdmin(b *store.RoleBinding, au AdminUserInfo) bool {
	switch b.PrincipalType {
	case "user":
		return b.PrincipalID == au.userID
	case "group":
		for _, gid := range au.groupIDs {
			if gid == b.PrincipalID {
				return true
			}
		}
	}
	return false
}

// CheckUserRemovalAdminLockout runs CheckConstraintAdminLockout for every
// scope at which userID holds access_constraint.admin, directly or through
// a group. The suspend and delete user paths call it before the change.
//
// st must be the WithTx handle. The check first takes the admin-guard
// lock (LockConstraintAdminGuard) so that it reads admin bindings and
// user status only after any concurrent suspend or delete commits.
func CheckUserRemovalAdminLockout(ctx context.Context, st store.Store, now time.Time, userID string, action UserRemovalAction, clamp BindingsClamper) error {
	if clamp == nil {
		return errors.New("test-identity bindings clamper is required")
	}
	if err := LockConstraintAdminGuard(ctx, st); err != nil {
		return err
	}

	principals := []store.PrincipalRef{{Type: "user", ID: userID}}
	groups, err := st.GetEffectiveGroups(ctx, userID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return fmt.Errorf("resolve groups for constraint-admin lockout check: %w", err)
	}
	for _, gid := range groups {
		principals = append(principals, store.PrincipalRef{Type: "group", ID: gid})
	}

	bindings, err := st.ListRoleBindingsForPrincipals(ctx, principals, nil, nil)
	if err != nil {
		return fmt.Errorf("list bindings for constraint-admin lockout check: %w", err)
	}
	// Unclamped read: a test identity is never a constraint admin through
	// a system-scoped grant. No authorization service is wired here, so an
	// admin-kind test identity gets no authority from the clamps either
	// (it never counts as a constraint admin).
	bindings, err = clamp(ctx, st, principals, bindings)
	if err != nil {
		return err
	}

	type scopeKey struct{ scopeType, scopeID string }
	checked := make(map[scopeKey]bool)
	for _, b := range bindings {
		key := scopeKey{b.ScopeType, b.ScopeID}
		if checked[key] {
			continue
		}
		// A binding whose role definition no longer exists grants
		// nothing; any other read error refuses the change.
		rd, err := st.GetRoleDefinition(ctx, b.RoleDefinitionID)
		if errors.Is(err, store.ErrNotFound) {
			continue
		}
		if err != nil {
			return fmt.Errorf("resolve role for constraint-admin lockout check: %w", err)
		}
		if !RoleHasConstraintAdmin(rd) {
			continue
		}
		checked[key] = true
		if err := CheckConstraintAdminLockout(ctx, st, now, b.ScopeType, b.ScopeID, AdminRemoval{userID: userID, userAction: action}); err != nil {
			return err
		}
	}
	return nil
}

// CheckRoleBindingRemovalAdminLockout runs CheckConstraintAdminLockout
// for role bindings at one scope about to be deleted together. Only the
// bindings whose role carries access_constraint.admin are counted; with
// none it is a no-op. Otherwise it first takes the admin-guard lock
// (LockConstraintAdminGuard) so the check serializes with user suspend
// and delete; a caller that took it already re-takes it at no cost. The
// role-binding delete and replace paths call it inside their transaction,
// before the write; st must be that handle.
func CheckRoleBindingRemovalAdminLockout(ctx context.Context, st store.Store, now time.Time, bs ...*store.RoleBinding) error {
	var adminBindings []*store.RoleBinding
	for _, b := range bs {
		rd, err := st.GetRoleDefinition(ctx, b.RoleDefinitionID)
		if err != nil {
			return fmt.Errorf("resolve role for constraint-admin lockout check: %w", err)
		}
		if RoleHasConstraintAdmin(rd) {
			adminBindings = append(adminBindings, b)
		}
	}
	if len(adminBindings) == 0 {
		return nil
	}
	if err := LockConstraintAdminGuard(ctx, st); err != nil {
		return err
	}
	b := adminBindings[0]
	return CheckConstraintAdminLockout(ctx, st, now, b.ScopeType, b.ScopeID, AdminRemoval{bindings: adminBindings})
}

// ---------------------------------------------------------------------------
// Helpers
// ---------------------------------------------------------------------------

// LockConstraintAdminGuard takes the transaction-scoped admin-guard lock
// on the super-admin role definition row before a user-removal lockout
// check.
//
// Why: Ent transactions run at READ COMMITTED on PostgreSQL, so two
// concurrent suspends (or a suspend and a delete) of the last two admins
// at a scope could each see the other admin still active and both
// commit. Holding this lock until commit serializes them. It is the same
// lock checkLastSuperAdminTx takes, so suspend, delete and super-admin
// demotion serialize together. Lock order: it is the only lock these
// paths take, and each takes it before writing any row; deleteUser takes
// it first in checkLastSuperAdminTx and again here, which is a no-op for
// the same transaction. On SQLite writes are already serialized and the
// call is an existence check.
func LockConstraintAdminGuard(ctx context.Context, st store.Store) error {
	rd, err := st.GetRoleDefinitionByName(ctx, store.SystemRoleSuperAdmin, store.RoleScopeSystem)
	if err != nil {
		return fmt.Errorf("resolve admin-guard role definition: %w", err)
	}
	if rd == nil {
		return fmt.Errorf("resolve admin-guard role definition: %w", store.ErrNotFound)
	}
	if err := st.LockRoleDefinitionForAdminGuard(ctx, rd.ID); err != nil {
		return fmt.Errorf("acquire admin-guard lock: %w", err)
	}
	return nil
}

// RoleHasConstraintAdmin checks whether a role definition includes the
// access_constraint.admin permission.
func RoleHasConstraintAdmin(rd *store.RoleDefinition) bool {
	for _, p := range rd.Permissions {
		if p == PermissionConstraintAdmin {
			return true
		}
	}
	return false
}

// ResolveScope determines the scope for a commit request.
func (gs *GovernanceService) ResolveScope(ctx context.Context, req CommitRequest) (string, string) {
	if req.Draft != nil {
		return req.Draft.ScopeType, req.Draft.ScopeID
	}
	if req.ConstraintID != "" {
		sc, err := gs.store.GetAccessConstraint(ctx, req.ConstraintID)
		if err == nil {
			return sc.ScopeType, sc.ScopeID
		}
	}
	return authzkernel.ScopeTypeSystem, ""
}

// findConstraintBearingGroupBoundaries finds all boundary IDs that reference
// the given group as a subject (group closure, or legacy exact-group rows
// which are deprecated but still evaluated fail-closed).
func (gs *GovernanceService) findConstraintBearingGroupBoundaries(ctx context.Context, groupID string) ([]string, error) {
	const pageSize = 500
	offset := 0
	var boundaryIDs []string

	for {
		constraints, err := gs.store.ListAccessConstraints(ctx, pageSize, offset)
		if err != nil {
			return nil, err
		}
		for _, c := range constraints {
			if c.SubjectKind == store.ConstraintSubjectPrincipal &&
				c.SubjectPrincipalType != nil && *c.SubjectPrincipalType == "group" &&
				c.SubjectPrincipalID != nil && *c.SubjectPrincipalID == groupID {
				boundaryIDs = append(boundaryIDs, c.ID)
			}
			if c.SubjectKind == store.ConstraintSubjectGroupClosure &&
				c.SubjectGroupID != nil && *c.SubjectGroupID == groupID {
				boundaryIDs = append(boundaryIDs, c.ID)
			}
		}
		if len(constraints) < pageSize {
			break
		}
		offset += len(constraints)
	}

	return boundaryIDs, nil
}

// IsConstraintAdmin checks if a user holds access_constraint.admin via any
// role binding.
func (gs *GovernanceService) IsConstraintAdmin(ctx context.Context, userID string) (bool, error) {
	// Get role bindings for this user.
	principals := []store.PrincipalRef{{Type: "user", ID: userID}}

	// Also include group-expanded bindings. A group-resolution failure is
	// returned rather than ignored: evaluating only the direct bindings
	// would understate (or, with the test-identity clamp, misjudge) the
	// user's authority. A user with no groups is not an error.
	groups, err := gs.store.GetEffectiveGroups(ctx, userID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return false, fmt.Errorf("resolve groups for constraint-admin check: %w", err)
	}
	for _, gid := range groups {
		principals = append(principals, store.PrincipalRef{Type: "group", ID: gid})
	}

	bindings, err := gs.store.ListRoleBindingsForPrincipals(ctx, principals, nil, nil)
	if err != nil {
		return false, err
	}
	// Unclamped read: apply the test-identity grant clamp, so a test
	// identity is never a constraint admin through a system-scoped grant.
	bindings, err = gs.perms.ClampTestIdentityBindings(ctx, gs.store, principals, bindings)
	if err != nil {
		return false, err
	}

	// Only active bindings count (activation window: BindingActivationOK).
	now := time.Now()
	for _, b := range bindings {
		if !authzkernel.BindingActivationOK(b, now) {
			continue
		}
		rd, err := gs.store.GetRoleDefinition(ctx, b.RoleDefinitionID)
		if err != nil {
			continue
		}
		if RoleHasConstraintAdmin(rd) {
			return true, nil
		}
	}

	return false, nil
}
