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
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubdeps"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// SchedulerEngine is the narrow subset of *Scheduler called by
// schedulerService. *Scheduler satisfies it.
type SchedulerEngine interface {
	ScheduleEvent(ctx context.Context, evt store.ScheduledEvent) error
	ScheduleEventVia(ctx context.Context, evt store.ScheduledEvent, create func(context.Context, *store.ScheduledEvent) error) error
	StopEventTimer(id string)
}

// SchedulerConfig carries the live recurring-schedule limits read from
// ServerConfig at call time.
type SchedulerConfig struct {
	ScheduleMinInterval         time.Duration
	ScheduleMaxActivePerProject int
}

// RunNowStatus reports the outcome of a manual schedule fire submitted through
// schedulerServiceDeps.RunScheduleNow. Its zero value fails closed as
// RunNowStatusUnavailable.
type RunNowStatus int

const (
	// RunNowStatusUnavailable indicates the server or store is unavailable
	// (e.g., nil *Server or hub shutting down during detached admission).
	RunNowStatusUnavailable RunNowStatus = iota
	// RunNowStatusConflict indicates another manual run is already in progress
	// for the schedule.
	RunNowStatusConflict
	// RunNowStatusStoreError indicates persisting the materialized
	// ScheduledEvent failed; RunNowOutcome.Err carries the store error.
	RunNowStatusStoreError
	// RunNowStatusAccepted indicates a detached fire was admitted and is
	// running asynchronously (HTTP 202).
	RunNowStatusAccepted
	// RunNowStatusCompleted indicates a synchronous fire completed (HTTP 200);
	// RunNowOutcome.Event holds the reloaded event (or the created event if
	// reload failed).
	RunNowStatusCompleted
)

// RunNowOutcome is the result of schedulerServiceDeps.RunScheduleNow.
type RunNowOutcome struct {
	Status  RunNowStatus
	Event   store.ScheduledEvent
	Err     error
	Message string
}

// schedulerServiceDeps is the hub-side dependency boundary for schedulerService
// (ptone/scion#4279, R2-2). Methods are added only when a consumer in the
// scheduler area calls them — no speculative methods.
//
// Production code implements this interface solely via schedulerDeps in
// pkg/hub/deps_scheduler.go (enforced by scheduler_deps_guard_test.go).
type schedulerServiceDeps interface {
	Store() store.Store
	Callers() hubdeps.Callers
	Engine() SchedulerEngine
	Config() SchedulerConfig
	ExecSchedulesEnabled() bool
	AuthorizeScheduleAuthoringCredential(w http.ResponseWriter, r *http.Request) bool
	AuthorizeScheduledEventAccess(w http.ResponseWriter, r *http.Request, projectID string, action authzkernel.Action) bool
	AuthorizeScheduledEventRow(w http.ResponseWriter, r *http.Request, projectID string, action authzkernel.Action, row firepayload.ScheduledRowView) bool
	ScheduledEventAccess(ctx context.Context, projectID string, action authzkernel.Action, row firepayload.ScheduledRowView) firepayload.ScheduledAccessView
	AuthorizeScheduledDispatchAgentAuthoring(w http.ResponseWriter, r *http.Request) bool
	AuthorizeAgentCreate(w http.ResponseWriter, r *http.Request, projectID string) bool
	AuthorizeScheduledMessageAuthoring(w http.ResponseWriter, r *http.Request, projectID, rawPayload, agentID, agentName string) bool
	AuthorizeScheduledExecAuthoring(w http.ResponseWriter, r *http.Request, projectID string, p *firepayload.ScheduledExecPayload) (*store.Agent, bool)
	RevisionAuthorityCeiling(w http.ResponseWriter, r *http.Request, projectID string, action authzkernel.Action) (store.EffectCeiling, bool)
	ValidateAndRejectScheduledPayload(w http.ResponseWriter, r *http.Request, eventType, payload string) bool
	TemplateRefAllowed(v string) bool
	TemplateRefRefusal() string
	NewInitiatorAttribution(ctx context.Context) store.InitiatorAttribution
	NewSchedulingAudit(ctx context.Context, mutationType, targetType, targetID string) *store.MutationAuditRecord
	AuditScheduledEventExecAuthoring(ctx context.Context, action, projectID, eventID string, p *firepayload.ScheduledExecPayload, fallbackTargetAgentID string)
	ScheduledExecMaxPerProject() int
	CheckScheduledExecQuota(snap store.ScheduledExecQuotaSnapshot, targetID, excludeScheduleID string) error
	IsScheduledExecQuotaError(err error) bool
	ListOptionsFromQuery(query url.Values) store.ListOptions
	NewExecRevealer(ctx context.Context) firepayload.Revealer
	Logger() *slog.Logger
	ScheduledInitiator(attr store.InitiatorAttribution) firepayload.ScheduledInitiator
	AuthorizeScheduledExecAuthoringOpts(w http.ResponseWriter, r *http.Request, projectID string, p *firepayload.ScheduledExecPayload, excludeScheduleID string, checkQuota bool) (*store.Agent, bool)
	AuthorizeStoredExecTargetForUpdate(w http.ResponseWriter, r *http.Request, projectID, prevTargetID string) (prevLive bool, ok bool)
	ReattributeInitiator(ctx context.Context, prev store.InitiatorAttribution) store.InitiatorAttribution
	AuditScheduleExecMutation(ctx context.Context, action string, sc store.Schedule)
	AuditScheduleExecAuthoring(ctx context.Context, action string, sc store.Schedule, p *firepayload.ScheduledExecPayload)
	StampSchedule(ctx context.Context, sc *store.Schedule) error
	WriteFixtureRootError(w http.ResponseWriter, err error) bool
	AuthorizeScheduledEventAccessOr(w http.ResponseWriter, r *http.Request, projectID string, action authzkernel.Action, fallback func() bool) bool
	SessionCredentialAllowed(ctx context.Context) bool
	ScheduleFireDetaches(sched store.Schedule, evt store.ScheduledEvent) bool
	RunScheduleNow(ctx context.Context, sched store.Schedule, evt store.ScheduledEvent, detachedFire bool) RunNowOutcome
}

// schedulerService holds schedule and scheduled-event handlers decoupled from
// *Server via schedulerServiceDeps. It is a stateless value struct; all mutable
// state stays on *Server and is read live through schedulerServiceDeps. A zero
// value (nil deps) fails closed on every method.
type schedulerService struct {
	d schedulerServiceDeps
}

// newSchedulerService constructs a schedulerService backed by d. In production
// code this constructor is called solely by (*Server).schedSvc in
// pkg/hub/deps_scheduler.go (enforced by scheduler_deps_guard_test.go).
func newSchedulerService(d schedulerServiceDeps) schedulerService {
	return schedulerService{d: d}
}

// identityFromContext returns the authenticated identity from ctx via
// Deps.Callers(), stripping typed-nil identities and failing closed on nil deps.
func (svc schedulerService) identityFromContext(ctx context.Context) principal.Identity {
	if svc.d == nil {
		return nil
	}
	callers := svc.d.Callers()
	if callers == nil {
		return nil
	}
	id := callers.Identity(ctx)
	if principal.IsNilIdentity(id) {
		return nil
	}
	return id
}

// agentIdentityFromContext returns the authenticated agent identity from ctx
// via Deps.Callers(), stripping typed-nil identities.
func (svc schedulerService) agentIdentityFromContext(ctx context.Context) principal.AgentIdentity {
	id := svc.identityFromContext(ctx)
	if id == nil {
		return nil
	}
	if agent, ok := id.(principal.AgentIdentity); ok {
		return agent
	}
	return nil
}

// checkAgentReadScope enforces that agent callers hold ScopeProjectRead.
func (svc schedulerService) checkAgentReadScope(w http.ResponseWriter, r *http.Request) bool {
	if agentIdent := svc.agentIdentityFromContext(r.Context()); agentIdent != nil {
		if !agentIdent.HasScope(principal.ScopeProjectRead) {
			writeError(w, http.StatusForbidden, ErrCodeForbidden,
				"Missing required scope: project:read", nil)
			return false
		}
	}
	return true
}

// isAgentCaller reports whether the authenticated identity in ctx is an agent.
func (svc schedulerService) isAgentCaller(ctx context.Context) bool {
	id := svc.identityFromContext(ctx)
	return id != nil && id.Type() == "agent"
}

// agentListFilter returns the agent ID an agent caller's list is narrowed to in
// the store ("" for any non-agent caller). ok is false when deps/callers are
// uninitialized (fail closed) or when an agent caller has an empty ID.
func (svc schedulerService) agentListFilter(ctx context.Context) (agentID string, ok bool) {
	if svc.d == nil {
		return "", false
	}
	callers := svc.d.Callers()
	if callers == nil {
		return "", false
	}
	id := callers.Identity(ctx)
	if principal.IsNilIdentity(id) || id.Type() != "agent" {
		return "", true
	}
	agentID = id.ID()
	return agentID, agentID != ""
}

// logger returns the configured lifecycle logger, falling back to slog.Default()
// when deps or the returned logger is nil.
func (svc schedulerService) logger() *slog.Logger {
	if svc.d != nil {
		if l := svc.d.Logger(); l != nil {
			return l
		}
	}
	return slog.Default()
}
