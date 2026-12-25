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

// Package hub provides the Scion Hub API server.
package hub

import (
	"context"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/auditevent"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/rebuildpreflight"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone"
	systemoneprovider "github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
)

// BrokerAuthEventType defines the type of broker authentication event.
type BrokerAuthEventType string

const (
	// BrokerAuthEventRegister is logged when a new broker is registered.
	BrokerAuthEventRegister BrokerAuthEventType = "register"
	// BrokerAuthEventDeregister is logged when a broker is deregistered.
	BrokerAuthEventDeregister BrokerAuthEventType = "deregister"
	// BrokerAuthEventJoin is logged when a broker completes join.
	BrokerAuthEventJoin BrokerAuthEventType = "join"
	// BrokerAuthEventAuthSuccess is logged when a broker successfully authenticates.
	BrokerAuthEventAuthSuccess BrokerAuthEventType = "auth_success"
	// BrokerAuthEventAuthFailure is logged when a broker fails to authenticate.
	BrokerAuthEventAuthFailure BrokerAuthEventType = "auth_failure"
	// BrokerAuthEventRotate is logged when a broker secret is rotated.
	BrokerAuthEventRotate BrokerAuthEventType = "rotate"
	// BrokerAuthEventRevoke is logged when a broker secret is revoked.
	BrokerAuthEventRevoke BrokerAuthEventType = "revoke"
	// BrokerAuthEventLink is logged when a broker is linked to a project.
	BrokerAuthEventLink BrokerAuthEventType = "link"
	// BrokerAuthEventUnlink is logged when a broker is unlinked from a project.
	BrokerAuthEventUnlink BrokerAuthEventType = "unlink"
	// BrokerAuthEventUpdateSettings is logged when the update API changes a
	// broker's name, labels or GCP host fields.
	BrokerAuthEventUpdateSettings BrokerAuthEventType = "update_settings"
)

// BrokerAuthEvent represents an auditable event related to broker authentication.
type BrokerAuthEvent struct {
	EventType  BrokerAuthEventType `json:"eventType"`
	BrokerID   string              `json:"brokerId"`
	BrokerName string              `json:"brokerName,omitempty"`
	IPAddress  string              `json:"ipAddress,omitempty"`
	UserAgent  string              `json:"userAgent,omitempty"`
	Success    bool                `json:"success"`
	FailReason string              `json:"failReason,omitempty"`
	ActorID    string              `json:"actorId,omitempty"`   // User ID if admin action
	ActorType  string              `json:"actorType,omitempty"` // "user", "broker", or "system"
	Timestamp  time.Time           `json:"timestamp"`
	Details    map[string]string   `json:"details,omitempty"`

	// The typed fields below feed the broker family audit envelope
	// (remaining-audit P4 slice 1; audit_broker_envelope.go). The converted
	// branch of LogAuditLogger.LogBrokerAuthEvent reads only these and the
	// fields above that have a declared leaf; it never reads FailReason or
	// Details, which stay populated for the legacy event types and the
	// existing mock-level assertions.

	// FailureCode classifies an auth_failure or a failed join.
	FailureCode auditevent.BrokerFailureCode `json:"-"`
	// ProjectID selects project scope for the project-scoped (embedded)
	// registration.
	ProjectID string `json:"-"`
	// RegisterOperation is register or reregister, for register events.
	RegisterOperation auditevent.BrokerRegisterOperation `json:"-"`
}

// InviteAuditEventType defines the type of invite/allow-list audit event.
type InviteAuditEventType string

const (
	InviteAuditAllowListAdd     InviteAuditEventType = "allow_list_add"
	InviteAuditAllowListRemove  InviteAuditEventType = "allow_list_remove"
	InviteAuditAllowListBulkAdd InviteAuditEventType = "allow_list_bulk_add"
	InviteAuditInviteCreated    InviteAuditEventType = "invite_created"
	InviteAuditInviteRedeemed   InviteAuditEventType = "invite_redeemed"
	InviteAuditInviteRevoked    InviteAuditEventType = "invite_revoked"
	InviteAuditInviteDeleted    InviteAuditEventType = "invite_deleted"
	InviteAuditLoginDenied      InviteAuditEventType = "login_denied"
	InviteAuditUserActivated    InviteAuditEventType = "user_activated"
	InviteAuditUserInvited      InviteAuditEventType = "user_invited"
	InviteAuditUserInvitedBulk  InviteAuditEventType = "user_invited_bulk"
	// InviteAuditUserProvisioned records a pending user created through
	// POST /api/v1/users (post-commit, best-effort).
	InviteAuditUserProvisioned InviteAuditEventType = "user_provisioned"
)

// InviteAuditEvent represents an auditable event for the invite/allow-list system.
type InviteAuditEvent struct {
	EventType  InviteAuditEventType `json:"eventType"`
	Email      string               `json:"email,omitempty"`
	InviteID   string               `json:"inviteId,omitempty"`
	ActorID    string               `json:"actorId,omitempty"`
	ActorEmail string               `json:"actorEmail,omitempty"`
	Success    bool                 `json:"success"`
	FailReason string               `json:"failReason,omitempty"`
	Count      int                  `json:"count,omitempty"`
	Timestamp  time.Time            `json:"timestamp"`
	Details    map[string]string    `json:"details,omitempty"`
}

// ---------------------------------------------------------------------------
// Lifecycle Hook admin audit events
// ---------------------------------------------------------------------------

// LifecycleHookEventType defines the type of lifecycle-hook admin event.
type LifecycleHookEventType string

const (
	LifecycleHookEventCreate  LifecycleHookEventType = "lifecycle_hook_create"
	LifecycleHookEventUpdate  LifecycleHookEventType = "lifecycle_hook_update"
	LifecycleHookEventEnable  LifecycleHookEventType = "lifecycle_hook_enable"
	LifecycleHookEventDisable LifecycleHookEventType = "lifecycle_hook_disable"
	LifecycleHookEventDelete  LifecycleHookEventType = "lifecycle_hook_delete"
)

// LifecycleHookEvent represents an auditable lifecycle-hook admin event.
type LifecycleHookEvent struct {
	EventType  LifecycleHookEventType `json:"eventType"`
	HookID     string                 `json:"hookId"`
	HookName   string                 `json:"hookName"`
	Actor      string                 `json:"actor"`
	Success    bool                   `json:"success"`
	FailReason string                 `json:"failReason,omitempty"`
	Timestamp  time.Time              `json:"timestamp"`
}

// ---------------------------------------------------------------------------
// Lifecycle Hook execution audit events (used by M5 evaluator)
// ---------------------------------------------------------------------------

// LifecycleHookExecutionEventType defines the type of lifecycle-hook execution event.
type LifecycleHookExecutionEventType string

const (
	LifecycleHookExecEventExecute LifecycleHookExecutionEventType = "lifecycle_hook_execute"
)

// LifecycleHookExecutionEvent represents an auditable lifecycle-hook execution event.
// Security: this event MUST NOT contain response bodies, rendered Authorization
// header values, or any secret material. Only request metadata (method, host,
// hook id) and outcome (status code, latency, error class) are recorded.
type LifecycleHookExecutionEvent struct {
	EventType         LifecycleHookExecutionEventType `json:"eventType"`
	HookID            string                          `json:"hookId"`
	HookName          string                          `json:"hookName"`
	Trigger           string                          `json:"trigger"`
	AgentID           string                          `json:"agentId"`
	ExecutionIdentity string                          `json:"executionIdentity"` // SA email or record ID
	ActionType        string                          `json:"actionType"`        // "http" | "webhook"
	Method            string                          `json:"method"`
	Host              string                          `json:"host"` // URL host only, not full URL (avoid leaking path tokens)
	Success           bool                            `json:"success"`
	HTTPStatusCode    int                             `json:"httpStatusCode,omitempty"`
	FailReason        string                          `json:"failReason,omitempty"`
	LatencyMs         int64                           `json:"latencyMs"`
	Attempt           int                             `json:"attempt"`
	Timestamp         time.Time                       `json:"timestamp"`
}

// ---------------------------------------------------------------------------
// Agent Secret Read audit events
// ---------------------------------------------------------------------------

// AgentSecretReadEvent represents an auditable agent secret read event.
type AgentSecretReadEvent struct {
	AgentID   string `json:"agentId"`
	ProjectID string `json:"projectId"`
	// Scope and ScopeID record the secret's scope and scope ID separately.
	// Earlier callers folded the scope ID into ProjectID; the material
	// selection compat path (logAgentSecretReadCompat) is the corrected
	// shape.
	Scope     string `json:"scope,omitempty"`
	ScopeID   string `json:"scopeId,omitempty"`
	SecretKey string `json:"secretKey"`
	Version   int    `json:"version,omitempty"`
	Success   bool   `json:"success"`
	// Derived is true when this event has a partner MaterialSelectionEvent
	// with the same CorrelationID.
	Derived       bool      `json:"derived,omitempty"`
	CorrelationID string    `json:"correlationId,omitempty"`
	FailReason    string    `json:"failReason,omitempty"`
	Timestamp     time.Time `json:"timestamp"`
}

// AgentSecretWriteEvent represents an auditable agent secret write (set or delete) event.
// It covers write attempts that reached the secret backend; pre-backend refusals
// (validation, auth, standing, policy) are not recorded.
// Security: this event MUST NEVER contain secret values.
type AgentSecretWriteEvent struct {
	Operation  string    `json:"operation"` // "set" or "delete"
	AgentID    string    `json:"agentId"`
	ProjectID  string    `json:"projectId"`
	Scope      string    `json:"scope"`
	ScopeID    string    `json:"scopeId"`
	SecretKey  string    `json:"secretKey"`
	Version    int       `json:"version,omitempty"`
	Created    bool      `json:"created,omitempty"`
	Success    bool      `json:"success"`
	FailReason string    `json:"failReason,omitempty"`
	Timestamp  time.Time `json:"timestamp"`
}

// AuditLogger defines the interface for logging audit events.
type AuditLogger interface {
	// LogBrokerAuthEvent logs a broker authentication event.
	LogBrokerAuthEvent(ctx context.Context, event *BrokerAuthEvent) error
	// LogGCPTokenEvent logs a GCP token generation event.
	LogGCPTokenEvent(ctx context.Context, event *GCPTokenEvent) error
	// LogGCSLinkFetchEvent logs a gs:// link fetch decision (allow or deny).
	LogGCSLinkFetchEvent(ctx context.Context, event *GCSLinkFetchEvent) error
	// LogInviteAuditEvent logs an invite/allow-list audit event.
	LogInviteAuditEvent(ctx context.Context, event *InviteAuditEvent) error
	// LogLifecycleHookEvent logs a lifecycle-hook admin event.
	LogLifecycleHookEvent(ctx context.Context, event *LifecycleHookEvent) error
	// LogLifecycleHookExecutionEvent logs a lifecycle-hook execution event (M5).
	LogLifecycleHookExecutionEvent(ctx context.Context, event *LifecycleHookExecutionEvent) error
	// LogAgentSecretReadEvent logs an agent secret read event.
	LogAgentSecretReadEvent(ctx context.Context, event *AgentSecretReadEvent) error
	// LogAgentSecretWriteEvent logs an agent secret write (set or delete) event.
	LogAgentSecretWriteEvent(ctx context.Context, event *AgentSecretWriteEvent) error
	// LogPendingSecretEvent logs a pending secret event.
	LogPendingSecretEvent(ctx context.Context, event *PendingSecretEvent) error
	// LogMessageActionEvent logs a message-action lifecycle or refusal audit event.
	LogMessageActionEvent(ctx context.Context, event *MessageActionEvent) error
	// RecordSAAssignment logs a service-account assignment decision or binding
	// (svc-accnt design §7). Named to match store.SAAssignmentAuditSink, which
	// this method exists to satisfy: pkg/lifecyclehooks emits these too and
	// cannot import pkg/hub.
	RecordSAAssignment(ctx context.Context, event *store.SAAssignmentEvent) error
	// LogMaintenanceOverrideEvent logs a forced rebuild-server preflight
	// override to the hub.audit stream (S4-S6). The audit stream is an index
	// and may be incomplete; the maintenance run rows are authoritative.
	LogMaintenanceOverrideEvent(ctx context.Context, event *rebuildpreflight.MaintenanceOverrideEvent) error
	// LogMaintenanceAutoUpdateEvent logs a daily auto-update setting change or
	// scheduled run lifecycle event to the hub.audit stream.
	LogMaintenanceAutoUpdateEvent(ctx context.Context, event *MaintenanceAutoUpdateEvent) error
	// LogCLIReleaseEvent logs a Hub CLI release hosting audit event
	// (config_changed, mirror_*, asset_uploaded, release_deleted).
	LogCLIReleaseEvent(ctx context.Context, event *CLIReleaseEvent) error
}

// ---------------------------------------------------------------------------
// Maintenance auto-update audit events
// ---------------------------------------------------------------------------

// MaintenanceAutoUpdateEventKind defines the kind of maintenance auto-update audit event.
type MaintenanceAutoUpdateEventKind string

const (
	// MaintenanceAutoUpdateKindSettingChanged is emitted when an admin changes
	// the daily auto-update setting via PUT /api/v1/admin/maintenance/auto-update.
	MaintenanceAutoUpdateKindSettingChanged MaintenanceAutoUpdateEventKind = "setting_changed"
	// MaintenanceAutoUpdateKindRunStarted is emitted when the release-auto-update
	// job starts an update-binary run.
	MaintenanceAutoUpdateKindRunStarted MaintenanceAutoUpdateEventKind = "run_started"
	// MaintenanceAutoUpdateKindRunOutcome is emitted when the release-auto-update
	// job reconciles a terminal outcome (verified, failed, rolled_back) for a
	// previously started run.
	MaintenanceAutoUpdateKindRunOutcome MaintenanceAutoUpdateEventKind = "run_outcome"
)

// MaintenanceAutoUpdateEvent represents an auditable daily auto-update event.
type MaintenanceAutoUpdateEvent struct {
	Kind       MaintenanceAutoUpdateEventKind `json:"kind"`
	Actor      string                         `json:"actor"`
	ActorID    string                         `json:"actorId,omitempty"`
	OldEnabled bool                           `json:"oldEnabled"`
	NewEnabled bool                           `json:"newEnabled"`
	OldHourUTC int                            `json:"oldHourUtc"`
	NewHourUTC int                            `json:"newHourUtc"`
	From       string                         `json:"from,omitempty"`
	Target     string                         `json:"target,omitempty"`
	RunID      string                         `json:"runId,omitempty"`
	Outcome    string                         `json:"outcome,omitempty"`
	Timestamp  time.Time                      `json:"timestamp"`
}

// Compile-time assertion that an AuditLogger is usable as the store-side sink.
// If these drift, the lifecycle-hook surface silently loses its audit trail —
// it would fall back to the nil-sink warning path rather than fail to build.
var _ store.SAAssignmentAuditSink = AuditLogger(nil)

// Compile-time assertion that AuditLogger satisfies rebuildpreflight.OverrideSink.
var _ rebuildpreflight.OverrideSink = AuditLogger(nil)

// ---------------------------------------------------------------------------
// Pending secret audit events
// ---------------------------------------------------------------------------

// Pending secret audit event types (PendingSecretEvent.EventType).
const (
	PendingSecretEventCreate  = "secret_pending_create"
	PendingSecretEventReplace = "secret_pending_replace"
	PendingSecretEventRefused = "secret_pending_refused"
	PendingSecretEventApprove = "secret_pending_approve"
	PendingSecretEventReject  = "secret_pending_reject"
	PendingSecretEventExpire  = "secret_pending_expire"
	PendingSecretEventReveal  = "secret_pending_reveal"
)

// Actor kinds of a PendingSecretEvent.
const (
	PendingSecretActorAgent  = "agent"
	PendingSecretActorUser   = "user"
	PendingSecretActorSystem = "system"
)

// PendingSecretEvent is an auditable step in the life of a pending secret:
// an agent's write (create, replace or refused), the owner's decision
// (approve, reject), a reveal of the held value, or expiry. It carries
// metadata only, never the value or anything derived from it, its length
// included.
type PendingSecretEvent struct {
	EventType        string    `json:"eventType"`        // a PendingSecretEvent* constant
	Reason           string    `json:"reason,omitempty"` // refused writes: why
	PendingID        string    `json:"pendingId,omitempty"`
	Key              string    `json:"key"`
	SecretType       string    `json:"secretType,omitempty"`
	Target           string    `json:"target,omitempty"`
	Scope            string    `json:"scope"`
	ScopeID          string    `json:"scopeId"` // the owning user's ID
	AgentID          string    `json:"agentId"` // the writing agent
	ProjectID        string    `json:"projectId,omitempty"`
	ActorKind        string    `json:"actorKind"` // a PendingSecretActor* constant
	ActorID          string    `json:"actorId,omitempty"`
	ReplacesSecretID string    `json:"replacesSecretId,omitempty"`
	AllowProgeny     bool      `json:"allowProgeny"`
	Timestamp        time.Time `json:"timestamp"`
}

// LogAuditLogger is a simple implementation that logs to the standard logger.
type LogAuditLogger struct {
	prefix string
	debug  bool
	log    *slog.Logger

	// brokerEnvelopes receives the converted broker family events
	// (register, successful join, rotate, deregister), and unauthenticated
	// broker events (auth_failure, failed join) when no dedicated
	// brokerUnauthenticatedEnvelopes sink is configured. The server sets it
	// to a SlogSink over the shared async audit writer
	// (setBrokerEnvelopeSink). Without one, a converted event is dropped
	// with the rate-limited warning.
	brokerEnvelopes auditevent.Sink
	// brokerUnauthenticatedEnvelopes receives unauthenticated broker
	// envelopes (broker/auth_failure and failed broker/join) through a
	// reserved-headroom view of the shared async audit writer
	// (setBrokerUnauthenticatedEnvelopeSink) so unauthenticated floods
	// cannot starve other audit records. When nil, those events fall back
	// to brokerEnvelopes.
	brokerUnauthenticatedEnvelopes auditevent.Sink
	// brokerDropWarn rate-limits the operational warning for a converted
	// event that could not be built; nil uses defaultBrokerAuditDropWarner.
	brokerDropWarn *auditDropWarner

	// scimEnvelopes receives authenticated scim family events (config_update,
	// token_create, token_revoke, token_delete, user_*, group_sync), and
	// scim/auth_failure when no dedicated scimUnauthenticatedEnvelopes sink is
	// configured.
	scimEnvelopes auditevent.Sink
	// scimUnauthenticatedEnvelopes receives unauthenticated scim/auth_failure
	// envelopes through a reserved-headroom view of the shared async audit
	// writer so unauthenticated floods cannot starve other audit records.
	scimUnauthenticatedEnvelopes auditevent.Sink
	// scimDropWarn rate-limits operational warnings for dropped scim events;
	// nil uses defaultSCIMAuditDropWarner.
	scimDropWarn *auditDropWarner
}

// NewLogAuditLogger creates a new log-based audit logger.
func NewLogAuditLogger(prefix string, debug bool) *LogAuditLogger {
	if prefix == "" {
		prefix = "[Audit]"
	}
	return &LogAuditLogger{
		prefix:         prefix,
		debug:          debug,
		log:            logging.Subsystem("hub.audit"),
		brokerDropWarn: newAuditDropWarner(),
		scimDropWarn:   newAuditDropWarner(),
	}
}

// logger returns the audit subsystem logger, falling back to slog.Default()
// when the field is nil (e.g. in tests that construct LogAuditLogger directly).
func (l *LogAuditLogger) logger() *slog.Logger {
	if l.log != nil {
		return l.log
	}
	return slog.Default()
}

// credentialLogAttr returns the "credential" attribute for a hub.audit event
// log line, when descriptive credential metadata (token name, boundary,
// issuer-supplied purpose/labels) is available on ctx. ok is false when
// there is nothing to add — no such metadata on ctx, e.g. a non-token
// credential or no request context at all — so callers append nothing
// rather than an empty group.
//
// This is a rendering helper only: it never changes an event's outcome or
// fields, and it does not touch any authentication middleware.
func credentialLogAttr(ctx context.Context) (slog.Attr, bool) {
	decoration, ok := CredentialDecorationFromContext(ctx)
	if !ok {
		return slog.Attr{}, false
	}
	return slog.Any("credential", decoration), true
}

// LogBrokerAuthEvent logs a broker authentication event to the standard logger.
//
// ⚠️ HISTORY, BECAUSE THE NO-OP THIS REPLACES WAS DELIBERATE. Commit 500efd1a
// ("fix: remove broker auth audit log") deleted the body of this method and
// left `return nil`. The commit message gives no rationale, but the cause is
// legible from the call graph: AuditableBrokerAuthMiddleware calls this on
// EVERY broker-authenticated request, and the deleted code logged success at
// LevelInfo. A broker polls the Hub continuously, so that was an INFO line per
// request — untenable, and worth fixing.
//
// The fix was over-broad. Nine event types route through this method, and only
// ONE of them — auth_success — is per-request. The other eight (register,
// deregister, join, rotate, revoke, link, unlink, and auth_FAILURE) are emitted
// by explicit helper calls at administrative moments, are low-volume, and are
// the security-relevant ones. Silencing the method silenced all nine to quiet
// one. The result was that broker authentication FAILURES left no trace
// anywhere, which is the single event here most worth having.
//
// So the volume problem is solved where it actually lives, at the level of the
// one noisy event type, rather than by discarding the other eight:
//
//   - auth_success  -> Debug. Per-request. Available when investigating,
//     absent from normal operation. This is the case 500efd1a was fixing.
//   - any failure   -> Warn. Includes auth_failure. Never suppressed: a
//     credential being rejected is the reason this event exists.
//   - everything else -> Info. Administrative, low-volume, and each one
//     changes who can talk to the Hub.
//
// Remaining-audit P4 slice 1 converts auth_failure, register, join, rotate
// and deregister: those are emitted as broker family audit envelopes
// through the shared async audit writer (emitBrokerEnvelope), replacing the
// legacy line one for one. auth_success, link, unlink, update_settings and
// the dead revoke constant keep the legacy path below unchanged.
func (l *LogAuditLogger) LogBrokerAuthEvent(ctx context.Context, event *BrokerAuthEvent) error {
	if event == nil {
		return nil
	}
	if action, ok := convertedBrokerAction(event.EventType); ok {
		return l.emitBrokerEnvelope(ctx, action, event)
	}

	level := slog.LevelInfo
	switch {
	case !event.Success:
		// Warn regardless of type. A failed rotate or a failed join is as
		// interesting as a failed auth.
		level = slog.LevelWarn
	case event.EventType == BrokerAuthEventAuthSuccess:
		level = slog.LevelDebug
	}

	attrs := []slog.Attr{
		slog.String("event_type", string(event.EventType)),
		slog.Bool("success", event.Success),
		slog.String("broker_id", event.BrokerID),
		slog.String("ip_address", event.IPAddress),
	}

	if event.BrokerName != "" {
		attrs = append(attrs, slog.String("broker_name", event.BrokerName))
	}
	if event.UserAgent != "" {
		attrs = append(attrs, slog.String("user_agent", event.UserAgent))
	}
	if event.FailReason != "" {
		attrs = append(attrs, slog.String("fail_reason", event.FailReason))
	}
	if event.ActorID != "" {
		// Emitted as a pair: an actor id without its type is ambiguous between
		// a user and a broker acting on its own behalf.
		attrs = append(attrs, slog.String("actor_id", event.ActorID))
		attrs = append(attrs, slog.String("actor_type", event.ActorType))
	}

	// Details is emitted unconditionally, NOT debug-gated as it was before
	// 500efd1a. That gating was a defect the no-op hid: LogLinkEvent and
	// LogUnlinkEvent set projectId, and debug-gating it means a link record
	// says "broker B was linked" without saying to what — an event stripped
	// of the one field that makes it mean anything. Registration, rotation,
	// link and unlink events also carry the credential attribution from
	// brokerAuditCredentialDetails.
	//
	// Security: Details is free-form and this method does not vet it. Callers
	// must not put secret material in it — the same rule that governs
	// LifecycleHookExecutionEvent.
	for k, v := range event.Details {
		attrs = append(attrs, slog.String(k, v))
	}
	if credAttr, ok := credentialLogAttr(ctx); ok {
		attrs = append(attrs, credAttr)
	}

	l.logger().LogAttrs(ctx, level, "Broker auth audit event", attrs...)

	return nil
}

// LogInviteAuditEvent logs an invite/allow-list audit event to the standard logger.
func (l *LogAuditLogger) LogInviteAuditEvent(ctx context.Context, event *InviteAuditEvent) error {
	level := slog.LevelInfo
	if !event.Success {
		level = slog.LevelWarn
	}

	attrs := []slog.Attr{
		slog.String("event_type", string(event.EventType)),
		slog.Bool("success", event.Success),
	}

	if event.Email != "" {
		attrs = append(attrs, slog.String("email", event.Email))
	}
	if event.InviteID != "" {
		attrs = append(attrs, slog.String("invite_id", event.InviteID))
	}
	if event.ActorID != "" {
		attrs = append(attrs, slog.String("actor_id", event.ActorID))
	}
	if event.ActorEmail != "" {
		attrs = append(attrs, slog.String("actor_email", event.ActorEmail))
	}
	if event.FailReason != "" {
		attrs = append(attrs, slog.String("fail_reason", event.FailReason))
	}
	if event.Count > 0 {
		attrs = append(attrs, slog.Int("count", event.Count))
	}
	for k, v := range event.Details {
		attrs = append(attrs, slog.String(k, v))
	}
	if credAttr, ok := credentialLogAttr(ctx); ok {
		attrs = append(attrs, credAttr)
	}

	l.logger().LogAttrs(ctx, level, "authz: "+string(event.EventType), attrs...)

	return nil
}

// LogGCPTokenEvent logs a GCP token generation event to the standard logger.
func (l *LogAuditLogger) LogGCPTokenEvent(ctx context.Context, event *GCPTokenEvent) error {
	level := slog.LevelDebug
	if !event.Success {
		level = slog.LevelWarn
	}

	attrs := []slog.Attr{
		slog.String("event_type", string(event.EventType)),
		slog.Bool("success", event.Success),
		slog.String("agent_id", event.AgentID),
		slog.String("project_id", event.ProjectID),
		slog.String("sa_email", event.ServiceAccountEmail),
		// sa_id is emitted unconditionally, like its siblings above. Every
		// caller of LogGCPTokenGeneration already supplies it and it was
		// populated on the struct all along — it was simply never written out,
		// so the field existed in the schema and in memory but not in any log
		// anyone could read. Emitting it only when non-empty would make the key
		// come and go between records and defeat the point of a stable schema.
		slog.String("sa_id", event.ServiceAccountID),
	}

	if event.Audience != "" {
		attrs = append(attrs, slog.String("audience", event.Audience))
	}

	if event.Member != "" {
		attrs = append(attrs, slog.String("member", event.Member))
	}

	if event.FailReason != "" {
		attrs = append(attrs, slog.String("fail_reason", event.FailReason))
	}

	l.logger().LogAttrs(ctx, level, "GCP token audit event", attrs...)

	return nil
}

// LogGCSLinkFetchEvent logs a gs:// link fetch decision to the standard
// logger. A deny is logged at INFO (these are expected, routine denials —
// wrong viewer, expired SA, and so on — not warnings), and an allow at DEBUG.
func (l *LogAuditLogger) LogGCSLinkFetchEvent(ctx context.Context, event *GCSLinkFetchEvent) error {
	level := slog.LevelDebug
	if event.Decision != "allow" {
		level = slog.LevelInfo
	}

	attrs := []slog.Attr{
		slog.String("decision", event.Decision),
		slog.String("reason", string(event.Reason)),
		slog.Int("status", event.Status),
		slog.String("viewer_user_id", event.ViewerUserID),
		slog.String("message_id", event.MessageID),
		slog.String("conversation_id", event.ConversationID),
		slog.String("sender_agent_id", event.SenderAgentID),
		slog.String("sa_email", event.SAEmail),
		slog.String("bucket", event.Bucket),
		slog.String("object", event.Object),
		slog.Int64("bytes", event.Bytes),
		slog.Int64("generation", event.Generation),
		slog.Int64("duration_ms", event.DurationMS),
	}

	l.logger().LogAttrs(ctx, level, "gcs link fetch audit event", attrs...)

	return nil
}

// LogMaintenanceOverrideEvent logs a forced rebuild-server preflight override
// to the hub.audit slog stream (S4-S6). The record and authoritative fields
// are always emitted from event.Authority() (never call-site literals).
func (l *LogAuditLogger) LogMaintenanceOverrideEvent(ctx context.Context, event *rebuildpreflight.MaintenanceOverrideEvent) error {
	if l == nil || event == nil {
		return nil
	}
	record, authoritative := event.Authority()
	eventType := event.EventType
	if eventType == "" {
		eventType = rebuildpreflight.MaintenanceOverrideEventType
	}
	op := event.Operation
	if op == "" {
		op = rebuildpreflight.RebuildServerKey
	}
	attrs := []slog.Attr{
		slog.String("event_type", eventType),
		slog.String("actor_id", event.ActorID),
		slog.String("actor_email", event.ActorEmail),
		slog.String("timestamp", event.Timestamp.UTC().Format(time.RFC3339)),
		slog.String("run_id", event.RunID),
		slog.String("rerun_of", event.RerunOf),
		slog.String("operation", op),
		slog.String("commit", event.Commit),
		slog.String("branch", event.Branch),
		slog.Int("blocking", event.Blocking),
		slog.String("record", record),
		slog.String("authoritative", authoritative),
	}
	if event.CouldNotRunKind != "" {
		attrs = append(attrs, slog.String("could_not_run_kind", event.CouldNotRunKind))
	}
	if event.CouldNotRunClass != "" {
		attrs = append(attrs, slog.String("could_not_run_class", event.CouldNotRunClass))
	}
	l.logger().LogAttrs(ctx, slog.LevelWarn, "maintenance preflight override audit event", attrs...)
	return nil
}

// LogMaintenanceAutoUpdateEvent logs a daily auto-update setting change or
// scheduled run lifecycle event to the hub.audit slog stream.
func (l *LogAuditLogger) LogMaintenanceAutoUpdateEvent(ctx context.Context, event *MaintenanceAutoUpdateEvent) error {
	if l == nil || event == nil {
		return nil
	}
	ts := event.Timestamp
	if ts.IsZero() {
		ts = time.Now().UTC()
	}

	level := slog.LevelInfo
	if event.Kind == MaintenanceAutoUpdateKindRunOutcome &&
		(event.Outcome == AutoUpdateOutcomeFailed || event.Outcome == AutoUpdateOutcomeRolledBack) {
		level = slog.LevelWarn
	}

	attrs := []slog.Attr{
		slog.String("event_type", "maintenance_auto_update"),
		slog.String("kind", string(event.Kind)),
		slog.String("actor", event.Actor),
		slog.String("timestamp", ts.UTC().Format(time.RFC3339)),
	}
	if event.ActorID != "" {
		attrs = append(attrs, slog.String("actor_id", event.ActorID))
	}
	switch event.Kind {
	case MaintenanceAutoUpdateKindSettingChanged:
		attrs = append(attrs,
			slog.Bool("old_enabled", event.OldEnabled),
			slog.Bool("new_enabled", event.NewEnabled),
			slog.Int("old_hour_utc", event.OldHourUTC),
			slog.Int("new_hour_utc", event.NewHourUTC),
		)
	case MaintenanceAutoUpdateKindRunStarted, MaintenanceAutoUpdateKindRunOutcome:
		attrs = append(attrs,
			slog.String("run_id", event.RunID),
			slog.String("from", event.From),
			slog.String("target", event.Target),
		)
		if event.Outcome != "" {
			attrs = append(attrs, slog.String("outcome", event.Outcome))
		}
	}
	if credAttr, ok := credentialLogAttr(ctx); ok {
		attrs = append(attrs, credAttr)
	}

	l.logger().LogAttrs(ctx, level, "maintenance auto-update audit event", attrs...)
	return nil
}

// ---------------------------------------------------------------------------
// Hub CLI release hosting audit events
// ---------------------------------------------------------------------------

// CLIReleaseEventKind defines the kind of CLI release hosting audit event.
type CLIReleaseEventKind string

const (
	CLIReleaseKindConfigChanged   CLIReleaseEventKind = "config_changed"
	CLIReleaseKindMirrorStarted   CLIReleaseEventKind = "mirror_started"
	CLIReleaseKindMirrorCompleted CLIReleaseEventKind = "mirror_completed"
	CLIReleaseKindMirrorFailed    CLIReleaseEventKind = "mirror_failed"
	CLIReleaseKindAssetUploaded   CLIReleaseEventKind = "asset_uploaded"
	CLIReleaseKindReleaseDeleted  CLIReleaseEventKind = "release_deleted"
)

// CLIReleaseEvent represents an auditable Hub CLI release hosting event.
type CLIReleaseEvent struct {
	Kind      CLIReleaseEventKind `json:"kind"`
	Actor     string              `json:"actor"`
	ActorID   string              `json:"actorId,omitempty"`
	Tag       string              `json:"tag,omitempty"`
	OS        string              `json:"os,omitempty"`
	Arch      string              `json:"arch,omitempty"`
	SHA256    string              `json:"sha256,omitempty"`
	Size      int64               `json:"size,omitempty"`
	Origin    string              `json:"origin,omitempty"`
	Force     bool                `json:"force,omitempty"`
	Error     string              `json:"error,omitempty"`
	Timestamp time.Time           `json:"timestamp"`
}

// LogCLIReleaseEvent logs a Hub CLI release hosting event to the hub.audit slog stream.
func (l *LogAuditLogger) LogCLIReleaseEvent(ctx context.Context, event *CLIReleaseEvent) error {
	if l == nil || event == nil {
		return nil
	}
	ts := event.Timestamp
	if ts.IsZero() {
		ts = time.Now().UTC()
	}

	level := slog.LevelInfo
	if event.Kind == CLIReleaseKindMirrorFailed {
		level = slog.LevelWarn
	}

	attrs := []slog.Attr{
		slog.String("event_type", "cli_release"),
		slog.String("kind", string(event.Kind)),
		slog.String("actor", event.Actor),
		slog.String("timestamp", ts.UTC().Format(time.RFC3339)),
	}
	if event.ActorID != "" {
		attrs = append(attrs, slog.String("actor_id", event.ActorID))
	}
	if event.Tag != "" {
		attrs = append(attrs, slog.String("tag", event.Tag))
	}
	if event.OS != "" {
		attrs = append(attrs, slog.String("os", event.OS))
	}
	if event.Arch != "" {
		attrs = append(attrs, slog.String("arch", event.Arch))
	}
	if event.SHA256 != "" {
		attrs = append(attrs, slog.String("sha256", event.SHA256))
	}
	if event.Size > 0 {
		attrs = append(attrs, slog.Int64("size", event.Size))
	}
	if event.Origin != "" {
		attrs = append(attrs, slog.String("origin", event.Origin))
	}
	if event.Force {
		attrs = append(attrs, slog.Bool("force", true))
	}
	if event.Error != "" {
		attrs = append(attrs, slog.String("error", event.Error))
	}
	if credAttr, ok := credentialLogAttr(ctx); ok {
		attrs = append(attrs, credAttr)
	}

	l.logger().LogAttrs(ctx, level, "cli release audit event", attrs...)
	return nil
}

// LogLifecycleHookEvent logs a lifecycle-hook admin event to the standard logger.
func (l *LogAuditLogger) LogLifecycleHookEvent(ctx context.Context, event *LifecycleHookEvent) error {
	level := slog.LevelInfo
	if !event.Success {
		level = slog.LevelWarn
	}

	attrs := []slog.Attr{
		slog.String("event_type", string(event.EventType)),
		slog.String("hook_id", event.HookID),
		slog.String("hook_name", event.HookName),
		slog.String("actor", event.Actor),
		slog.Bool("success", event.Success),
	}
	if event.FailReason != "" {
		attrs = append(attrs, slog.String("fail_reason", event.FailReason))
	}
	if credAttr, ok := credentialLogAttr(ctx); ok {
		attrs = append(attrs, credAttr)
	}

	l.logger().LogAttrs(ctx, level, "lifecycle hook audit event", attrs...)

	return nil
}

// LogLifecycleHookExecutionEvent logs a lifecycle-hook execution event to the standard logger.
func (l *LogAuditLogger) LogLifecycleHookExecutionEvent(ctx context.Context, event *LifecycleHookExecutionEvent) error {
	level := slog.LevelInfo
	if !event.Success {
		level = slog.LevelWarn
	}

	attrs := []slog.Attr{
		slog.String("event_type", string(event.EventType)),
		slog.String("hook_id", event.HookID),
		slog.String("hook_name", event.HookName),
		slog.String("trigger", event.Trigger),
		slog.String("agent_id", event.AgentID),
		slog.String("execution_identity", event.ExecutionIdentity),
		slog.String("action_type", event.ActionType),
		slog.String("method", event.Method),
		slog.String("host", event.Host),
		slog.Bool("success", event.Success),
		slog.Int("http_status_code", event.HTTPStatusCode),
		slog.Int64("latency_ms", event.LatencyMs),
		slog.Int("attempt", event.Attempt),
	}
	if event.FailReason != "" {
		attrs = append(attrs, slog.String("fail_reason", event.FailReason))
	}

	l.logger().LogAttrs(ctx, level, "lifecycle hook execution event", attrs...)

	return nil
}

// LogAgentSecretReadEvent logs an agent secret read event to the standard logger.
func (l *LogAuditLogger) LogAgentSecretReadEvent(ctx context.Context, event *AgentSecretReadEvent) error {
	level := slog.LevelInfo
	if !event.Success {
		level = slog.LevelWarn
	}

	attrs := []slog.Attr{
		slog.String("event_type", "agent_secret_read"),
		slog.String("agent_id", event.AgentID),
		slog.String("project_id", event.ProjectID),
		slog.String("secret_key", event.SecretKey),
		slog.Bool("success", event.Success),
	}
	if event.Scope != "" {
		attrs = append(attrs, slog.String("scope", event.Scope))
	}
	if event.ScopeID != "" {
		attrs = append(attrs, slog.String("scope_id", event.ScopeID))
	}
	if event.Version > 0 {
		attrs = append(attrs, slog.Int("version", event.Version))
	}
	if event.Derived {
		attrs = append(attrs, slog.Bool("derived", event.Derived))
	}
	if event.CorrelationID != "" {
		attrs = append(attrs, slog.String("correlation_id", event.CorrelationID))
	}
	if event.FailReason != "" {
		attrs = append(attrs, slog.String("fail_reason", event.FailReason))
	}
	if credAttr, ok := credentialLogAttr(ctx); ok {
		attrs = append(attrs, credAttr)
	}

	l.logger().LogAttrs(ctx, level, "agent secret read event", attrs...)

	return nil
}

// LogAgentSecretWriteEvent logs an agent secret write (set or delete) event to the standard logger.
// Security: this method never logs secret values.
func (l *LogAuditLogger) LogAgentSecretWriteEvent(ctx context.Context, event *AgentSecretWriteEvent) error {
	if event == nil {
		return nil
	}
	level := slog.LevelInfo
	if !event.Success {
		level = slog.LevelWarn
	}

	attrs := []slog.Attr{
		slog.String("event_type", "agent_secret_write"),
		slog.String("operation", event.Operation),
		slog.String("agent_id", event.AgentID),
		slog.String("project_id", event.ProjectID),
		slog.String("secret_key", event.SecretKey),
		slog.Bool("success", event.Success),
	}
	if event.Scope != "" {
		attrs = append(attrs, slog.String("scope", event.Scope))
	}
	if event.ScopeID != "" {
		attrs = append(attrs, slog.String("scope_id", event.ScopeID))
	}
	if event.Version > 0 {
		attrs = append(attrs, slog.Int("version", event.Version))
	}
	if event.Operation == "set" {
		attrs = append(attrs, slog.Bool("secret_created", event.Created))
	}
	if event.FailReason != "" {
		attrs = append(attrs, slog.String("fail_reason", event.FailReason))
	}
	if credAttr, ok := credentialLogAttr(ctx); ok {
		attrs = append(attrs, credAttr)
	}

	l.logger().LogAttrs(ctx, level, "agent secret write event", attrs...)

	return nil
}

// LogPendingSecretEvent logs a pending secret event to the standard logger.
// A refused write is logged at warning level.
func (l *LogAuditLogger) LogPendingSecretEvent(ctx context.Context, event *PendingSecretEvent) error {
	level := slog.LevelInfo
	if event.EventType == PendingSecretEventRefused {
		level = slog.LevelWarn
	}
	ts := event.Timestamp
	if ts.IsZero() {
		ts = time.Now()
	}

	attrs := []slog.Attr{
		slog.String("event_type", event.EventType),
		slog.String("pending_id", event.PendingID),
		slog.String("key", event.Key),
		slog.String("secret_type", event.SecretType),
		slog.String("target", event.Target),
		slog.String("scope", event.Scope),
		slog.String("scope_id", event.ScopeID),
		slog.String("agent_id", event.AgentID),
		slog.String("project_id", event.ProjectID),
		slog.String("actor_kind", event.ActorKind),
		slog.String("actor_id", event.ActorID),
		slog.Bool("allow_progeny", event.AllowProgeny),
		slog.Time("timestamp", ts),
	}
	if event.ReplacesSecretID != "" {
		attrs = append(attrs, slog.String("replaces_secret_id", event.ReplacesSecretID))
	}
	if event.Reason != "" {
		attrs = append(attrs, slog.String("reason", event.Reason))
	}
	if credAttr, ok := credentialLogAttr(ctx); ok {
		attrs = append(attrs, credAttr)
	}

	l.logger().LogAttrs(ctx, level, "pending secret event", attrs...)

	return nil
}

// RecordSAAssignment logs a service-account assignment record (design §7).
//
// Both record kinds come through here and they are NOT the same event, so the
// attributes differ rather than being padded to a common shape:
//
//   - A DECISION record carries the permission that was checked and the verdict.
//   - A BINDING record carries neither, because neither exists. Nothing was
//     checked and nothing was decided — the account came from project settings,
//     not from the caller. Emitting decision="indeterminate" to fill the slot
//     would be a fabricated verdict, and worse, ActAsIndeterminate DENIES, so
//     anyone later driving enforcement from these records would break routine
//     agent creation. The absence of the attribute is the honest encoding.
//
// The nil-receiver case is safe: nothing here dereferences l.
func (l *LogAuditLogger) RecordSAAssignment(ctx context.Context, event *store.SAAssignmentEvent) error {
	if event == nil {
		return nil
	}

	// Denials and indeterminates are warnings; allows and plain bindings are
	// informational. A binding has no decision and is never a warning — nothing
	// was refused.
	level := slog.LevelInfo
	if event.Decision != nil && *event.Decision != store.ActAsAllowed {
		level = slog.LevelWarn
	}

	attrs := []slog.Attr{
		slog.String("event_type", string(event.Type)),
		slog.String("surface", event.Surface),
		slog.String("caller_kind", event.Caller.Kind.String()),
		slog.String("caller_id", event.Caller.ID),
		slog.String("target_sa_id", event.TargetSAID),
		slog.String("target_sa_email", event.TargetSAEmail),
		slog.String("mechanism", event.Mechanism),
	}

	// The caller's own GCP principal, when it has one. This is what an IAM
	// binding would have to name, so it is the field that makes a denial
	// actionable.
	if principal := event.Caller.GCPPrincipalID(); principal != "" {
		attrs = append(attrs, slog.String("caller_gcp_principal", principal))
	}
	if event.Permission != "" {
		attrs = append(attrs, slog.String("permission", event.Permission))
	}
	if event.Decision != nil {
		attrs = append(attrs, slog.String("decision", event.Decision.String()))
	}
	if event.Reason != "" {
		attrs = append(attrs, slog.String("reason", event.Reason))
	}
	// ⚠️ Omitted entirely when nil. Not serialised as null and not coerced to
	// false: false asserts that a cache was consulted and missed, which would
	// be a fabricated live IAM call. See store.SAAssignmentEvent.CacheHit.
	if event.CacheHit != nil {
		attrs = append(attrs, slog.Bool("cache_hit", *event.CacheHit))
	}

	slog.LogAttrs(ctx, level, "SA assignment audit event", attrs...)

	return nil
}

// AuditableBrokerAuthMiddleware creates middleware that logs authentication events.
// This wraps BrokerAuthMiddleware with audit logging. clientIP resolves the
// request's client address (typically Server.clientIP); when nil, the peer
// host from RemoteAddr is used.
func AuditableBrokerAuthMiddleware(svc *BrokerAuthService, logger AuditLogger, clientIP func(*http.Request) string) func(http.Handler) http.Handler {
	if clientIP == nil {
		clientIP = func(r *http.Request) string { return trustedClientIP(r, nil) }
	}
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			// Layer 4 hard-stop (ptone/scion#11037): never execute broker HMAC
			// authentication on public-ingress requests.
			if IsPublicIngressRequest(r.Context()) {
				next.ServeHTTP(w, r)
				return
			}

			// Skip if broker auth service is not configured
			if svc == nil || !svc.config.Enabled {
				next.ServeHTTP(w, r)
				return
			}

			// Skip if not a broker-authenticated request, or if targeting SCIM 2.0
			// (which is authenticated exclusively by UnifiedAuthMiddleware Step 0).
			if isSCIMPath(r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}
			brokerID := r.Header.Get(HeaderBrokerID)
			if brokerID == "" {
				next.ServeHTTP(w, r)
				return
			}

			// Create base event
			event := &BrokerAuthEvent{
				BrokerID:  brokerID,
				IPAddress: clientIP(r),
				UserAgent: r.UserAgent(),
				Timestamp: time.Now(),
			}

			// Validate HMAC signature
			identity, err := svc.ValidateBrokerSignature(r.Context(), r)
			if err != nil {
				event.EventType = BrokerAuthEventAuthFailure
				event.Success = false
				event.FailReason = err.Error()
				event.FailureCode = brokerAuthFailureCode(err)

				if logger != nil {
					_ = logger.LogBrokerAuthEvent(r.Context(), event)
				}

				writeBrokerAuthFailure(w, err)
				return
			}

			// Install the authenticated broker/on-behalf-of context through
			// the same shared helper BrokerAuthMiddleware uses, so both
			// variants install an identical broker identity, effective user
			// (when OBO resolves), OBO marker, and broker credential for the
			// same request.
			ctx, userIdent, ok := svc.applyOnBehalfOf(r.Context(), w, r, identity)
			if !ok {
				return
			}

			// Populate on-behalf-of details in the audit event before logging
			event.EventType = BrokerAuthEventAuthSuccess
			event.Success = true
			if userIdent != nil {
				if event.Details == nil {
					event.Details = make(map[string]string)
				}
				event.Details["on_behalf_of_email"] = userIdent.Email()
				event.Details["on_behalf_of_user_id"] = userIdent.ID()
			}

			// A conduit dial whose nonce Admit records is a success with the
			// nonce deferred, not a replay check that ran.
			if svc.defersNonce(r) {
				if event.Details == nil {
					event.Details = make(map[string]string)
				}
				event.Details["nonce_reason"] = "broker_nonce_deferred_to_admit"
			}

			if logger != nil {
				_ = logger.LogBrokerAuthEvent(ctx, event)
			}

			serveAfterAuth(w, next, r.WithContext(ctx))
		})
	}
}

// brokerAuditCredentialDetails returns the credential attribution recorded
// on broker registration, rotation, link and unlink audit events, next to
// the acting principal:
//   - credential_kind: the request credential kind (interactive, dev, uat,
//     broker, ...);
//   - credential_id: the credential's identifier when it has one (a user
//     access token ID or a broker ID), never a token, secret or hash;
//   - credential_boundary_kind: the boundary kind (project or hub) of a
//     user access token.
//
// Keys with no value are omitted. The returned map is freshly allocated, so
// callers may add event-specific keys to it.
func brokerAuditCredentialDetails(ctx context.Context) map[string]string {
	details := map[string]string{}
	actor := auditActorFromContext(ctx)
	if actor.CredentialKind != "" {
		details["credential_kind"] = actor.CredentialKind
	}
	if actor.CredentialID != "" {
		details["credential_id"] = actor.CredentialID
	}
	if actor.CredentialKind == string(CredentialKindUAT) {
		boundary := actor.CredentialBoundaryKind
		if boundary == "" {
			if b := GetCredentialContextFromContext(ctx).Boundary; b != nil {
				boundary = string(b.Kind)
			}
		}
		if boundary != "" {
			details["credential_boundary_kind"] = boundary
		}
	}
	return details
}

// mergeBrokerAuditDetails returns a new map holding details plus the given
// event-specific key/value pairs; the pairs win on a key collision.
func mergeBrokerAuditDetails(details map[string]string, kv ...string) map[string]string {
	out := make(map[string]string, len(details)+len(kv)/2)
	for k, v := range details {
		out[k] = v
	}
	for i := 0; i+1 < len(kv); i += 2 {
		out[kv[i]] = kv[i+1]
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// LogRegistrationEvent logs a broker registration or re-registration event.
// operation is register or reregister. details carries the credential
// attribution, the operation and the issued join token's details
// (brokerAuditCredentialDetails, "operation" and joinTokenAuditDetails);
// it must not hold secret material, the join token or its hash.
func LogRegistrationEvent(ctx context.Context, logger AuditLogger, brokerID, brokerName, actorID, ipAddress string, operation auditevent.BrokerRegisterOperation, details map[string]string) {
	if logger == nil {
		return
	}

	event := &BrokerAuthEvent{
		EventType:         BrokerAuthEventRegister,
		BrokerID:          brokerID,
		BrokerName:        brokerName,
		IPAddress:         ipAddress,
		Success:           true,
		ActorID:           actorID,
		ActorType:         "user",
		Timestamp:         time.Now(),
		Details:           mergeBrokerAuditDetails(details),
		RegisterOperation: operation,
	}

	_ = logger.LogBrokerAuthEvent(ctx, event)
}

// LogEmbeddedRegistrationEvent logs the project-scoped registration made by
// the deprecated embedded-broker branch of project registration. The
// envelope is project-scoped with projectID. actorID is the caller user's
// ID. The branch requires an authenticated session user, so an empty
// actorID is a bug path: like every empty actor, the envelope is dropped
// with the rate-limited warning (architect ruling R14). A user-initiated
// registration is never attributed to the hub.
func LogEmbeddedRegistrationEvent(ctx context.Context, logger AuditLogger, brokerID, brokerName, projectID, actorID, ipAddress string, operation auditevent.BrokerRegisterOperation, details map[string]string) {
	if logger == nil {
		return
	}

	event := &BrokerAuthEvent{
		EventType:         BrokerAuthEventRegister,
		BrokerID:          brokerID,
		BrokerName:        brokerName,
		IPAddress:         ipAddress,
		Success:           true,
		ActorID:           actorID,
		ActorType:         "user",
		Timestamp:         time.Now(),
		Details:           mergeBrokerAuditDetails(details),
		ProjectID:         projectID,
		RegisterOperation: operation,
	}

	_ = logger.LogBrokerAuthEvent(ctx, event)
}

// LogBrokerSettingsEvent logs a change made through the broker update API.
// details carries the credential attribution and brokerSettingsChangeDetails.
func LogBrokerSettingsEvent(ctx context.Context, logger AuditLogger, brokerID, brokerName, actorID, ipAddress string, details map[string]string) {
	if logger == nil {
		return
	}

	event := &BrokerAuthEvent{
		EventType:  BrokerAuthEventUpdateSettings,
		BrokerID:   brokerID,
		BrokerName: brokerName,
		IPAddress:  ipAddress,
		Success:    true,
		ActorID:    actorID,
		ActorType:  "user",
		Timestamp:  time.Now(),
		Details:    mergeBrokerAuditDetails(details),
	}

	_ = logger.LogBrokerAuthEvent(ctx, event)
}

// brokerSettingsChangeDetails returns the audit details for what changed
// between two reads of a broker record (name, labels, GCP host fields and
// their source), as key/value pairs, or nil when nothing changed.
func brokerSettingsChangeDetails(before, after *store.RuntimeBroker) []string {
	var kv []string
	if before.Name != after.Name {
		kv = append(kv, "name.old", sanitizeForLog(before.Name, 256), "name.new", sanitizeForLog(after.Name, 256))
	}
	var added, removed, changed []string
	for k, v := range after.Labels {
		old, ok := before.Labels[k]
		switch {
		case !ok:
			added = append(added, k)
		case old != v:
			changed = append(changed, k)
		}
	}
	for k := range before.Labels {
		if _, ok := after.Labels[k]; !ok {
			removed = append(removed, k)
		}
	}
	for _, l := range []struct {
		key  string
		keys []string
	}{{"labels.added", added}, {"labels.removed", removed}, {"labels.changed", changed}} {
		if len(l.keys) > 0 {
			sort.Strings(l.keys)
			kv = append(kv, l.key, sanitizeForLog(strings.Join(l.keys, ","), 1024))
		}
	}
	if before.GCPHostServiceAccountEmail != after.GCPHostServiceAccountEmail || before.GCPHostProjectID != after.GCPHostProjectID {
		kv = append(kv,
			"gcp_host_service_account_email.old", sanitizeForLog(before.GCPHostServiceAccountEmail, 256),
			"gcp_host_service_account_email.new", sanitizeForLog(after.GCPHostServiceAccountEmail, 256),
			"gcp_host_project_id.old", sanitizeForLog(before.GCPHostProjectID, 256),
			"gcp_host_project_id.new", sanitizeForLog(after.GCPHostProjectID, 256),
		)
	}
	if before.GCPHostSource != after.GCPHostSource {
		kv = append(kv, "gcp_host_source.old", before.GCPHostSource, "gcp_host_source.new", after.GCPHostSource)
	}
	if before.AdminManaged != after.AdminManaged {
		kv = append(kv,
			"admin_managed.old", strconv.FormatBool(before.AdminManaged),
			"admin_managed.new", strconv.FormatBool(after.AdminManaged),
		)
	}
	return kv
}

// LogJoinEvent logs a broker join event. failureCode classifies a failed
// join (brokerJoinFailureCode) and is empty on success.
func LogJoinEvent(ctx context.Context, logger AuditLogger, brokerID, ipAddress string, success bool, failReason string, failureCode auditevent.BrokerFailureCode) {
	if logger == nil {
		return
	}

	event := &BrokerAuthEvent{
		EventType:   BrokerAuthEventJoin,
		BrokerID:    brokerID,
		IPAddress:   ipAddress,
		Success:     success,
		FailReason:  failReason,
		FailureCode: failureCode,
		Timestamp:   time.Now(),
	}

	_ = logger.LogBrokerAuthEvent(ctx, event)
}

// LogRotateEvent logs a secret rotation event. details carries the
// credential attribution (brokerAuditCredentialDetails); it must not hold
// secret material.
func LogRotateEvent(ctx context.Context, logger AuditLogger, brokerID, actorID, actorType, ipAddress string, details map[string]string) {
	if logger == nil {
		return
	}

	event := &BrokerAuthEvent{
		EventType: BrokerAuthEventRotate,
		BrokerID:  brokerID,
		IPAddress: ipAddress,
		Success:   true,
		ActorID:   actorID,
		ActorType: actorType,
		Timestamp: time.Now(),
		Details:   mergeBrokerAuditDetails(details),
	}

	_ = logger.LogBrokerAuthEvent(ctx, event)
}

// LogDeregisterEvent logs a broker deregistration event.
func LogDeregisterEvent(ctx context.Context, logger AuditLogger, brokerID, brokerName, actorID, ipAddress string) {
	if logger == nil {
		return
	}

	event := &BrokerAuthEvent{
		EventType:  BrokerAuthEventDeregister,
		BrokerID:   brokerID,
		BrokerName: brokerName,
		IPAddress:  ipAddress,
		Success:    true,
		ActorID:    actorID,
		ActorType:  "user",
		Timestamp:  time.Now(),
	}

	_ = logger.LogBrokerAuthEvent(ctx, event)
}

// LogLinkEvent logs a project link event (broker linked to project).
// details carries the credential attribution (brokerAuditCredentialDetails);
// it must not hold secret material. projectId is always set from projectID.
func LogLinkEvent(ctx context.Context, logger AuditLogger, brokerID, brokerName, projectID, actorID, ipAddress string, details map[string]string) {
	if logger == nil {
		return
	}

	event := &BrokerAuthEvent{
		EventType:  BrokerAuthEventLink,
		BrokerID:   brokerID,
		BrokerName: brokerName,
		IPAddress:  ipAddress,
		Success:    true,
		ActorID:    actorID,
		ActorType:  "user",
		Timestamp:  time.Now(),
		Details:    mergeBrokerAuditDetails(details, "projectId", projectID),
	}

	_ = logger.LogBrokerAuthEvent(ctx, event)
}

// LogUnlinkEvent logs a project unlink event (broker unlinked from project).
// details carries the credential attribution (brokerAuditCredentialDetails);
// it must not hold secret material. projectId is always set from projectID.
func LogUnlinkEvent(ctx context.Context, logger AuditLogger, brokerID, projectID, actorID, ipAddress string, details map[string]string) {
	if logger == nil {
		return
	}

	event := &BrokerAuthEvent{
		EventType: BrokerAuthEventUnlink,
		BrokerID:  brokerID,
		IPAddress: ipAddress,
		Success:   true,
		ActorID:   actorID,
		ActorType: "user",
		Timestamp: time.Now(),
		Details:   mergeBrokerAuditDetails(details, "projectId", projectID),
	}

	_ = logger.LogBrokerAuthEvent(ctx, event)
}

// LogInviteAudit logs an invite/allow-list audit event.
func LogInviteAudit(ctx context.Context, logger AuditLogger, eventType InviteAuditEventType, email, inviteID, actorID, actorEmail string, details map[string]string) {
	if logger == nil {
		return
	}

	event := &InviteAuditEvent{
		EventType:  eventType,
		Email:      email,
		InviteID:   inviteID,
		ActorID:    actorID,
		ActorEmail: actorEmail,
		Success:    true,
		Timestamp:  time.Now(),
		Details:    details,
	}

	_ = logger.LogInviteAuditEvent(ctx, event)
}

// LogInviteAuditFailure logs a failed invite/allow-list audit event.
func LogInviteAuditFailure(ctx context.Context, logger AuditLogger, eventType InviteAuditEventType, email, failReason string) {
	if logger == nil {
		return
	}

	event := &InviteAuditEvent{
		EventType:  eventType,
		Email:      email,
		Success:    false,
		FailReason: failReason,
		Timestamp:  time.Now(),
	}

	_ = logger.LogInviteAuditEvent(ctx, event)
}

// LogLifecycleHookEvent logs a lifecycle-hook admin event through the
// AuditLogger interface so custom logger implementations can capture it.
func LogLifecycleHookEvent(ctx context.Context, logger AuditLogger, eventType LifecycleHookEventType, hookID, hookName, actor string, success bool, failReason string) {
	if logger == nil {
		return
	}

	event := &LifecycleHookEvent{
		EventType:  eventType,
		HookID:     hookID,
		HookName:   hookName,
		Actor:      actor,
		Success:    success,
		FailReason: failReason,
		Timestamp:  time.Now(),
	}

	_ = logger.LogLifecycleHookEvent(ctx, event)
}

// LogLifecycleHookExecutionEvent logs a lifecycle-hook execution event through
// the AuditLogger interface. Used by M5 evaluator.
func LogLifecycleHookExecutionEvent(ctx context.Context, logger AuditLogger, event *LifecycleHookExecutionEvent) {
	if logger == nil {
		return
	}
	_ = logger.LogLifecycleHookExecutionEvent(ctx, event)
}

// ---------------------------------------------------------------------------
// Standalone System One evaluation audit events (ptone/scion#10138, design §4.10)
// ---------------------------------------------------------------------------

// SystemOneEvaluationEvent is the typed, content-free audit record emitted for
// every executed standalone System One evaluation (design §§4.8, 4.10, D5).
//
// Security invariants:
//   - Never carries rule text, instructions, input text/JSON, or answers.
//   - ContentHash (in Rule.ContentHash) is the only content-derived value
//     (seam condition 3(c)).
//   - CallerKind and CallerID record the attributed/egress principal (seam 3(b)).
//   - Auth provenance is server-side only and stripped from the HTTP response.
type SystemOneEvaluationEvent struct {
	EvalID           string                     `json:"eval_id"`
	ProjectID        string                     `json:"project_id"`
	Consumer         string                     `json:"consumer"`
	CallerKind       string                     `json:"caller_kind"`
	CallerID         string                     `json:"caller_id"`
	CredentialKind   string                     `json:"credential_kind,omitempty"`
	CredentialID     string                     `json:"credential_id,omitempty"`
	InstanceName     string                     `json:"instance_name,omitempty"`
	InstanceRevision int64                      `json:"instance_revision,omitempty"`
	Adapter          string                     `json:"adapter,omitempty"`
	ConfiguredModel  string                     `json:"configured_model,omitempty"`
	ResolvedModel    string                     `json:"resolved_model,omitempty"`
	Rule             systemone.RuleRef          `json:"rule"`
	Input            systemone.InputFingerprint `json:"input"`
	Class            string                     `json:"class"`
	Reason           string                     `json:"reason,omitempty"`
	Usage            *systemoneprovider.Usage   `json:"usage,omitempty"`
	ElapsedMS        int64                      `json:"elapsed_ms"`
	Auth             *systemone.AuthProvenance  `json:"auth,omitempty"`
	RequestID        string                     `json:"request_id,omitempty"`
	Timestamp        time.Time                  `json:"timestamp"`
}

// systemOneEvaluationAuditor is implemented by audit loggers that record
// standalone System One evaluation events (LogAuditLogger does). It is
// separate from AuditLogger so unrelated mock loggers need no change.
type systemOneEvaluationAuditor interface {
	LogSystemOneEvaluationEvent(ctx context.Context, event *SystemOneEvaluationEvent) error
}

// LogSystemOneEvaluationEvent logs a content-free standalone System One
// evaluation audit record to the structured audit logger.
func (l *LogAuditLogger) LogSystemOneEvaluationEvent(ctx context.Context, event *SystemOneEvaluationEvent) error {
	if l == nil || event == nil {
		return nil
	}
	ts := event.Timestamp
	if ts.IsZero() {
		ts = time.Now().UTC()
	}

	level := slog.LevelInfo
	if event.Class == string(systemone.ClassFailed) {
		level = slog.LevelWarn
	}

	attrs := []slog.Attr{
		slog.String("event_type", "system_one_evaluation"),
		slog.String("audit_action", "system_one.evaluate"),
		slog.String("eval_id", event.EvalID),
		slog.String("project_id", event.ProjectID),
		slog.String("consumer", event.Consumer),
		slog.String("caller_kind", event.CallerKind),
		slog.String("caller_id", event.CallerID),
		slog.String("rule_content_hash", event.Rule.ContentHash),
		slog.String("class", event.Class),
		slog.Int64("elapsed_ms", event.ElapsedMS),
		slog.String("timestamp", ts.UTC().Format(time.RFC3339)),
	}
	add := func(key, val string) {
		if val != "" {
			attrs = append(attrs, slog.String(key, val))
		}
	}
	add("credential_kind", event.CredentialKind)
	add("credential_id", event.CredentialID)
	add("instance_name", event.InstanceName)
	if event.InstanceRevision > 0 {
		attrs = append(attrs, slog.Int64("instance_revision", event.InstanceRevision))
	}
	add("adapter", event.Adapter)
	add("configured_model", event.ConfiguredModel)
	add("resolved_model", event.ResolvedModel)
	add("reason", event.Reason)
	add("input_sha256", event.Input.SHA256)
	if len(event.Input.Fields) > 0 {
		attrs = append(attrs, slog.Int("input_field_count", len(event.Input.Fields)))
	}
	if event.Usage != nil {
		attrs = append(attrs,
			slog.Int("input_tokens", event.Usage.InputTokens),
			slog.Int("output_tokens", event.Usage.OutputTokens),
		)
	}
	if event.Auth != nil {
		add("auth_kind", event.Auth.AuthKind)
		if event.Auth.SecretRef != nil {
			add("auth_secret_ref_name", event.Auth.SecretRef.Name)
			add("auth_secret_ref_scope", event.Auth.SecretRef.Scope)
			add("auth_secret_ref_scope_used", event.Auth.SecretRef.ScopeUsed)
		}
		if event.Auth.SecretVersion > 0 {
			attrs = append(attrs, slog.Int("auth_secret_version", event.Auth.SecretVersion))
		}
		add("auth_service_account_email", event.Auth.ServiceAccountEmail)
		add("auth_quota_project", event.Auth.QuotaProject)
		add("auth_credential_type", event.Auth.CredentialType)
	}
	add("request_id", event.RequestID)

	l.logger().LogAttrs(ctx, level, "system_one evaluation", attrs...)
	return nil
}

// LogSystemOneEvaluationEvent emits event through logger when logger supports
// standalone System One evaluation audit events.
func LogSystemOneEvaluationEvent(ctx context.Context, logger AuditLogger, event *SystemOneEvaluationEvent) {
	if logger == nil || event == nil {
		return
	}
	if a, ok := logger.(systemOneEvaluationAuditor); ok {
		_ = a.LogSystemOneEvaluationEvent(ctx, event)
	}
}

// ---------------------------------------------------------------------------
// MCP OAuth 2.1 audit events
// ---------------------------------------------------------------------------

// MCPOAuthAuditEvent represents a secret-free MCP OAuth 2.1 security audit event.
type MCPOAuthAuditEvent struct {
	EventType   string         `json:"eventType"`
	ActorUserID string         `json:"actorUserId,omitempty"`
	Details     map[string]any `json:"details,omitempty"`
	Timestamp   time.Time      `json:"timestamp"`
}

type mcpOAuthAuditor interface {
	LogMCPOAuthEvent(ctx context.Context, event *MCPOAuthAuditEvent) error
}

// LogMCPOAuthEvent logs a secret-free MCP OAuth 2.1 audit event through the
// structured hub.audit logger pipeline.
func (l *LogAuditLogger) LogMCPOAuthEvent(ctx context.Context, event *MCPOAuthAuditEvent) error {
	if l == nil || event == nil {
		return nil
	}
	ts := event.Timestamp
	if ts.IsZero() {
		ts = time.Now().UTC()
	}
	level := slog.LevelInfo
	if strings.Contains(event.EventType, "replay") || strings.Contains(event.EventType, "reuse") {
		level = slog.LevelWarn
	}
	prefix := l.prefix
	if prefix == "" {
		prefix = "[Hub Audit]"
	}
	attrs := []slog.Attr{
		slog.String("audit_prefix", prefix),
		slog.String("event_type", event.EventType),
		slog.String("actor_user_id", event.ActorUserID),
		slog.String("timestamp", ts.UTC().Format(time.RFC3339)),
	}
	if len(event.Details) > 0 {
		keys := make([]string, 0, len(event.Details))
		for k := range event.Details {
			keys = append(keys, k)
		}
		sort.Strings(keys)
		for _, k := range keys {
			if isSecretMCPOAuthAuditKey(k) {
				continue
			}
			attrs = append(attrs, slog.Any("detail_"+k, event.Details[k]))
		}
	}
	l.logger().LogAttrs(ctx, level, prefix+" mcp_oauth audit event", attrs...)
	return nil
}

func isSecretMCPOAuthAuditKey(key string) bool {
	lower := strings.ToLower(key)
	switch lower {
	case "token_id", "token_type", "token_type_hint":
		return false
	}
	for _, forbidden := range []string{"token", "code", "verifier", "secret", "password", "hash"} {
		if strings.Contains(lower, forbidden) {
			return true
		}
	}
	return false
}

// LogMCPOAuthAuditEvent emits event through logger when logger supports MCP
// OAuth 2.1 audit events.
func LogMCPOAuthAuditEvent(ctx context.Context, logger AuditLogger, event *MCPOAuthAuditEvent) {
	if logger == nil || event == nil {
		return
	}
	if a, ok := logger.(mcpOAuthAuditor); ok {
		_ = a.LogMCPOAuthEvent(ctx, event)
	}
}
