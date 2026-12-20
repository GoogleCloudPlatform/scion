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
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/google/uuid"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubdeps"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/scheduler"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/util/logging"
)

// errNilSchedulerServer is returned by fail-closed error-returning
// schedulerDeps methods when *Server is nil.
var errNilSchedulerServer = errors.New("scheduler server is nil")

// schedulerDeps is the live view of *Server that implements schedulerServiceDeps
// (ptone/scion#4279, R2-2):
//   - reads *Server fields at call time (never snapshots);
//   - never returns a typed nil inside an interface;
//   - value receiver, zero allocations (except NewExecRevealer which allocates a
//     per-request revealer identically to Server.newExecRevealer);
//   - no package state or side effects;
//   - nil *Server fails closed.
type schedulerDeps struct {
	s *Server
}

var (
	_ schedulerServiceDeps = schedulerDeps{}
	_ SchedulerEngine      = (*Scheduler)(nil)
	_ firepayload.Revealer = (*execRevealer)(nil)
	_ firepayload.Revealer = noOpExecRevealer{}
)

// noOpExecRevealer is a zero-alloc fail-closed firepayload.Revealer returned
// when *Server or its store is nil. Its exec redaction matches noExecRevealer
// byte-for-byte.
type noOpExecRevealer struct{}

func (noOpExecRevealer) PayloadFor(eventType, raw string) string {
	if eventType != firepayload.ScheduledEventTypeExec && !firepayload.PayloadHasExecContent(raw) {
		return raw
	}
	return firepayload.RedactExecPayload(raw)
}

func (noOpExecRevealer) ResolveCreator(string) (string, string) { return "", "" }

func (noOpExecRevealer) PreloadCreators([]store.Schedule) {}

func (noOpExecRevealer) Reveals(string) bool { return false }

func (d schedulerDeps) Store() store.Store {
	if d.s == nil {
		return nil
	}
	return d.s.store
}

func (d schedulerDeps) Callers() hubdeps.Callers {
	return baseDeps{}
}

func (d schedulerDeps) Engine() SchedulerEngine {
	if d.s == nil || d.s.scheduler == nil {
		return nil
	}
	return d.s.scheduler
}

func (d schedulerDeps) Config() SchedulerConfig {
	if d.s == nil {
		return SchedulerConfig{}
	}
	return SchedulerConfig{
		ScheduleMinInterval:         d.s.config.ScheduleMinInterval,
		ScheduleMaxActivePerProject: d.s.config.ScheduleMaxActivePerProject,
	}
}

func (d schedulerDeps) ExecSchedulesEnabled() bool {
	if d.s == nil {
		return false
	}
	return d.s.execSchedulesEnabled()
}

func (d schedulerDeps) AuthorizeScheduleAuthoringCredential(w http.ResponseWriter, r *http.Request) bool {
	if d.s == nil {
		return false
	}
	return authorizeScheduleAuthoringCredential(w, r)
}

func (d schedulerDeps) AuthorizeScheduledEventAccess(w http.ResponseWriter, r *http.Request, projectID string, action authzkernel.Action) bool {
	if d.s == nil {
		return false
	}
	return d.s.authorizeScheduledEventAccess(w, r, projectID, action)
}

func (d schedulerDeps) AuthorizeScheduledEventRow(w http.ResponseWriter, r *http.Request, projectID string, action authzkernel.Action, row firepayload.ScheduledRowView) bool {
	if d.s == nil {
		return false
	}
	return d.s.authorizeScheduledEventRow(w, r, projectID, action, &scheduledEventRow{
		attribution: row.Attribution,
		edit:        row.Edit,
	})
}

func (d schedulerDeps) ScheduledEventAccess(ctx context.Context, projectID string, action authzkernel.Action, row firepayload.ScheduledRowView) firepayload.ScheduledAccessView {
	if d.s == nil {
		return firepayload.ScheduledAccessView{Reason: "scheduler server is nil"}
	}
	res := d.s.scheduledEventAccessDecision(ctx, projectID, action, &scheduledEventRow{
		attribution: row.Attribution,
		edit:        row.Edit,
	})
	return firepayload.ScheduledAccessView{
		Allowed:        res.allowed,
		Reason:         res.reason,
		ByPolicy:       res.byPolicy,
		NotHeldByAgent: res.notHeldByAgent,
	}
}

func (d schedulerDeps) AuthorizeScheduledDispatchAgentAuthoring(w http.ResponseWriter, r *http.Request) bool {
	if d.s == nil {
		return false
	}
	return d.s.authorizeScheduledDispatchAgentAuthoring(w, r)
}

func (d schedulerDeps) AuthorizeAgentCreate(w http.ResponseWriter, r *http.Request, projectID string) bool {
	if d.s == nil {
		return false
	}
	return d.s.authorizeAgentCreate(w, r, projectID)
}

func (d schedulerDeps) AuthorizeScheduledMessageAuthoring(w http.ResponseWriter, r *http.Request, projectID, rawPayload, agentID, agentName string) bool {
	if d.s == nil {
		return false
	}
	return d.s.authorizeScheduledMessageAuthoring(w, r, projectID, rawPayload, agentID, agentName)
}

func (d schedulerDeps) AuthorizeScheduledExecAuthoring(w http.ResponseWriter, r *http.Request, projectID string, p *firepayload.ScheduledExecPayload) (*store.Agent, bool) {
	if d.s == nil {
		return nil, false
	}
	return d.s.authorizeScheduledExecAuthoring(w, r, projectID, p)
}

func (d schedulerDeps) RevisionAuthorityCeiling(w http.ResponseWriter, r *http.Request, projectID string, action authzkernel.Action) (store.EffectCeiling, bool) {
	if d.s == nil {
		return store.EffectCeiling{}, false
	}
	return d.s.revisionAuthorityCeiling(w, r, projectID, action)
}

func (d schedulerDeps) ValidateAndRejectScheduledPayload(w http.ResponseWriter, r *http.Request, eventType, payload string) bool {
	if d.s == nil {
		return false
	}
	return d.s.validateAndRejectScheduledPayload(w, r, eventType, payload)
}

func (d schedulerDeps) TemplateRefAllowed(v string) bool {
	if d.s == nil {
		return false
	}
	return templateRefAllowed(v)
}

func (d schedulerDeps) TemplateRefRefusal() string {
	return templateRefRefusal
}

func (d schedulerDeps) NewInitiatorAttribution(ctx context.Context) store.InitiatorAttribution {
	if d.s == nil {
		return store.InitiatorAttribution{}
	}
	return newInitiatorAttribution(ctx)
}

func (d schedulerDeps) NewSchedulingAudit(ctx context.Context, mutationType, targetType, targetID string) *store.MutationAuditRecord {
	if d.s == nil {
		return nil
	}
	return newSchedulingAudit(ctx, mutationType, targetType, targetID)
}

func (d schedulerDeps) AuditScheduledEventExecAuthoring(ctx context.Context, action, projectID, eventID string, p *firepayload.ScheduledExecPayload, fallbackTargetAgentID string) {
	if d.s == nil {
		return
	}
	if p == nil {
		a := newScheduledExecAuthoringAudit(ctx, action, projectID, eventID, &scheduledExecPayload{AgentID: fallbackTargetAgentID})
		a.CommandSHA256, a.Argc, a.Argv0, a.ShellForm, a.TimeoutSeconds = "", 0, "", false, 0
		d.s.auditScheduledExec(ctx, a)
		return
	}
	d.s.auditScheduledExec(ctx, newScheduledExecAuthoringAudit(ctx, action, projectID, eventID, p))
}

func (d schedulerDeps) ScheduledExecMaxPerProject() int {
	return scheduledExecMaxPerProject
}

func (d schedulerDeps) CheckScheduledExecQuota(snap store.ScheduledExecQuotaSnapshot, targetID, excludeScheduleID string) error {
	if d.s == nil {
		return errNilSchedulerServer
	}
	return scheduledExecQuotaCheck(snap, targetID, excludeScheduleID)
}

func (d schedulerDeps) IsScheduledExecQuotaError(err error) bool {
	return errors.Is(err, errScheduledExecQuota)
}

func (d schedulerDeps) ListOptionsFromQuery(query url.Values) store.ListOptions {
	return listOptionsFromQuery(query)
}

func (d schedulerDeps) NewExecRevealer(ctx context.Context) firepayload.Revealer {
	if d.s == nil || d.s.store == nil {
		return noOpExecRevealer{}
	}
	return d.s.newExecRevealer(ctx)
}

func (d schedulerDeps) Logger() *slog.Logger {
	if d.s == nil || d.s.agentLifecycleLog == nil {
		return slog.Default()
	}
	return d.s.agentLifecycleLog
}

func (d schedulerDeps) ScheduledInitiator(attr store.InitiatorAttribution) firepayload.ScheduledInitiator {
	if d.s == nil {
		return firepayload.ScheduledInitiator{
			CredentialKind: store.InitiatorCredentialKindLegacyUnknown,
			LegacyUnknown:  true,
		}
	}
	return d.s.scheduledInitiator(attr)
}

func (d schedulerDeps) AuthorizeScheduledExecAuthoringOpts(w http.ResponseWriter, r *http.Request, projectID string, p *firepayload.ScheduledExecPayload, excludeScheduleID string, checkQuota bool) (*store.Agent, bool) {
	if d.s == nil {
		return nil, false
	}
	return d.s.authorizeScheduledExecAuthoringOpts(w, r, projectID, p, excludeScheduleID, checkQuota)
}

func (d schedulerDeps) AuthorizeStoredExecTargetForUpdate(w http.ResponseWriter, r *http.Request, projectID, prevTargetID string) (bool, bool) {
	if d.s == nil {
		return false, false
	}
	return d.s.authorizeStoredExecTargetForUpdate(w, r, projectID, prevTargetID)
}

func (d schedulerDeps) ReattributeInitiator(ctx context.Context, prev store.InitiatorAttribution) store.InitiatorAttribution {
	if d.s == nil {
		return store.InitiatorAttribution{}
	}
	return reattributeInitiator(ctx, prev)
}

func (d schedulerDeps) AuditScheduleExecMutation(ctx context.Context, action string, sc store.Schedule) {
	if d.s == nil {
		return
	}
	d.s.auditScheduleExecMutation(ctx, action, sc)
}

func (d schedulerDeps) AuditScheduleExecAuthoring(ctx context.Context, action string, sc store.Schedule, p *firepayload.ScheduledExecPayload) {
	if d.s == nil {
		return
	}
	d.s.auditScheduledExec(ctx, newScheduleExecAuthoringAudit(ctx, action, sc, p))
}

func (d schedulerDeps) StampSchedule(ctx context.Context, sc *store.Schedule) error {
	if d.s == nil || d.s.store == nil {
		return errFixtureRootUnresolved
	}
	return stampSchedule(ctx, d.s.store, sc, fixturePrincipalFromContext(ctx))
}

func (d schedulerDeps) WriteFixtureRootError(w http.ResponseWriter, err error) bool {
	return writeFixtureRootError(w, err)
}

func (d schedulerDeps) AuthorizeScheduledEventAccessOr(w http.ResponseWriter, r *http.Request, projectID string, action authzkernel.Action, fallback func() bool) bool {
	if d.s == nil {
		return false
	}
	return d.s.authorizeScheduledEventRowOr(w, r, projectID, action, nil, fallback)
}

func (d schedulerDeps) SessionCredentialAllowed(ctx context.Context) bool {
	if d.s == nil {
		return false
	}
	return sessionCredentialAllowed(ctx)
}

func (d schedulerDeps) ScheduleFireDetaches(sched store.Schedule, evt store.ScheduledEvent) bool {
	if d.s == nil {
		return false
	}
	return d.s.scheduleFireDetaches(sched, evt)
}

func (d schedulerDeps) RunScheduleNow(ctx context.Context, sched store.Schedule, evt store.ScheduledEvent, detachedFire bool) RunNowOutcome {
	if d.s == nil || d.s.store == nil {
		return RunNowOutcome{
			Status:  RunNowStatusUnavailable,
			Message: "Scheduler service unavailable",
		}
	}
	return runManualScheduleFire(ctx, d.s, sched, evt, detachedFire)
}

func runManualScheduleFire(ctx context.Context, s *Server, sched store.Schedule, evt store.ScheduledEvent, detachedFire bool) RunNowOutcome {
	// Prevent concurrent manual runs on the same schedule from double-firing.
	// For exec schedules, CreateScheduledExecRun also enforces a DB-level
	// overlap lease across replicas and against concurrent cron ticks.
	if !s.acquireManualScheduleRun(sched.ID) {
		return RunNowOutcome{Status: RunNowStatusConflict}
	}
	released := false
	release := func() {
		if !released {
			released = true
			s.releaseManualScheduleRun(sched.ID)
		}
	}
	defer release()

	if err := s.store.CreateScheduledEvent(ctx, &evt); err != nil {
		return RunNowOutcome{Status: RunNowStatusStoreError, Err: err}
	}

	now := evt.FireAt
	execFire := sched.EventType == scheduledEventTypeExec
	execWakes := execFire && scheduledExecPayloadWakes(evt.Payload)
	log := slog.With("subsystem", "scheduler",
		"schedule_id", sched.ID, "schedule_name", sched.Name,
		"project_id", sched.ProjectID, "manual", true, "event_id", evt.ID)

	if detachedFire {
		run := &detachedFireRun{eventID: evt.ID, scheduleID: sched.ID, ranAt: now, isExec: execFire, isExecFiring: execWakes}
		s.runningDetachedFires.add(run)
		schedCopy := sched
		evtCopy := evt
		if s.scheduledDetachedFires.goTracked(func(trackCtx context.Context) {
			defer s.releaseManualScheduleRun(schedCopy.ID)
			defer s.runningDetachedFires.remove(run)
			fireCtx, cancelFire := context.WithCancel(context.Background())
			defer cancelFire()
			stop := context.AfterFunc(trackCtx, cancelFire)
			defer stop()
			s.runScheduleFire(withScheduledFireAbort(fireCtx, trackCtx), log, schedCopy, evtCopy, now, time.Time{}, run)
		}) {
			// Ownership of the manual-run slot passed to the detached goroutine.
			released = true
			return RunNowOutcome{Status: RunNowStatusAccepted, Event: evt}
		}
		s.runningDetachedFires.remove(run)
		recordCtx, cancelRecord := context.WithTimeout(context.WithoutCancel(ctx), scheduledEventRecordTimeout)
		defer cancelRecord()
		if execFire && !execWakes {
			log.Warn("manual schedule run: " + execReasonShuttingDown)
			_, _ = s.store.CompleteUnadmittedExecEvent(recordCtx, evt.ID, store.ScheduledEventFailed, execReasonShuttingDown, sched.ID, now)
		} else {
			msg := errScheduledWakeShuttingDown.Error()
			if execWakes {
				msg = execReasonShuttingDown
			}
			log.Warn("manual schedule run: " + msg)
			_, _ = s.store.CompleteFiringScheduledEvent(recordCtx, evt.ID, store.ScheduledEventFailed, now, msg, sched.ID, now)
		}
		return RunNowOutcome{Status: RunNowStatusUnavailable, Message: "hub is shutting down"}
	}

	// Detach from request cancellation so a client disconnect after the event
	// is persisted or delivered cannot abort status/run-count recording and
	// strand the manual event in "pending" (which loadPersistedTimers would
	// replay on restart). Values on ctx are preserved.
	fireCtx := context.WithoutCancel(ctx)
	s.runScheduleFire(fireCtx, log, sched, evt, now, time.Time{}, nil)
	reloaded, err := s.store.GetScheduledEvent(fireCtx, evt.ID)
	if err == nil && reloaded != nil {
		evt = *reloaded
	}
	return RunNowOutcome{Status: RunNowStatusCompleted, Event: evt}
}

func (s *Server) schedSvc() schedulerService {
	return newSchedulerService(schedulerDeps{s: s})
}

// --- Thin *Server forwarders to schedulerService ---

func (s *Server) handleSchedules(w http.ResponseWriter, r *http.Request, projectID, schedulePath string) {
	s.schedSvc().HandleSchedules(w, r, projectID, schedulePath)
}

func (s *Server) handleScheduledEvents(w http.ResponseWriter, r *http.Request, projectID, eventPath string) {
	s.schedSvc().HandleScheduledEvents(w, r, projectID, eventPath)
}

func (s *Server) scheduledEventResponses(ctx context.Context, rev firepayload.Revealer, events []store.ScheduledEvent) []ScheduledEventResponse {
	return s.schedSvc().ScheduledEventResponses(ctx, rev, events)
}

func (s *Server) scheduledEventResponse(ctx context.Context, rev firepayload.Revealer, evt store.ScheduledEvent) ScheduledEventResponse {
	return s.schedSvc().ScheduledEventResponse(ctx, rev, evt)
}

func (s *Server) pauseSchedulesAuthoredByAgent(ctx context.Context, agent *store.Agent) {
	s.schedSvc().PauseSchedulesAuthoredByAgent(ctx, agent)
}

func (s *Server) pauseSchedulesTargetingAgent(ctx context.Context, agent *store.Agent) {
	s.schedSvc().PauseSchedulesTargetingAgent(ctx, agent)
}

func (s *Server) pauseSchedulesAuthoredByUser(ctx context.Context, userID string) {
	s.schedSvc().PauseSchedulesAuthoredByUser(ctx, userID)
}

func (s *Server) pauseScheduleIfAuthorityGone(ctx context.Context, sched store.Schedule, log *slog.Logger) bool {
	return s.schedSvc().PauseScheduleIfAuthorityGone(ctx, sched, log)
}

func (s *Server) pauseScheduleIfTargetGone(ctx context.Context, sched store.Schedule, log *slog.Logger) bool {
	return s.schedSvc().PauseScheduleIfTargetGone(ctx, sched, log)
}

func (s *Server) pauseZonePrefixedSchedules(ctx context.Context) {
	s.schedSvc().PauseZonePrefixedSchedules(ctx)
}

// initWakeRetryManager constructs the hub's schedule.wake_retry manager over
// Server.durableQueue and Server.fireAction.
func initWakeRetryManager(s *Server, dqs store.DurableQueueStore) *scheduler.WakeRetryManager {
	if s == nil || s.store == nil || s.durableQueue == nil || dqs == nil {
		return nil
	}
	log := logging.Subsystem("hub.scheduler")
	notifier := scheduler.NewWakeRetryNotifier(scheduler.WakeRetryNotifyDeps{
		Store: s.store,
		ResolveCreatorUser: func(ctx context.Context, createdBy string) *store.User {
			return s.fireNotificationRecipientUser(ctx, createdBy, "schedule")
		},
		WriteUserNotification: func(ctx context.Context, n scheduler.WakeFailureUserNotice) error {
			return s.writeUserNotification(ctx, userNotice{
				Kind:             n.Kind,
				ResourceType:     n.ResourceType,
				ResourceID:       n.ResourceID,
				Status:           n.Status,
				ProjectID:        n.ProjectID,
				SubscriberUserID: n.SubscriberUserID,
				AgentID:          n.AgentID,
				Message:          n.Message,
			})
		},
		DispatchAgentNotification: func(ctx context.Context, creatorAgent *store.Agent, targetAgent *store.Agent, targetSlug string, evt store.ScheduledEvent, message string) {
			dispatchWakeFailureToCreatorAgent(ctx, s, creatorAgent, targetAgent, targetSlug, evt, message)
		},
		Logger: log,
	})
	return scheduler.NewWakeRetryManager(scheduler.WakeRetryConfig{
		Store:      s.store,
		Queue:      s.durableQueue,
		QueueStore: dqs,
		ExecuteRetry: func(ctx context.Context, evt store.ScheduledEvent, sched *store.Schedule, exec principal.ExecutorContext) hubfire.FireOutcome {
			return fireScheduledWakeRetry(ctx, s, evt, sched, exec)
		},
		CancelIfCreatorGone: func(ctx context.Context, evt store.ScheduledEvent) bool {
			gone, err := s.eventAuthorityAgentGone(ctx, evt)
			if err != nil {
				log.Warn("Scheduler: creating agent lookup failed during wake retry; proceeding",
					"eventID", evt.ID, "type", evt.EventType, "error", err)
				return false
			}
			if !gone {
				return false
			}
			if err := s.store.CancelScheduledEventWithReason(ctx, evt.ID, scheduledEventReasonCreatorDeleted); err != nil {
				if errors.Is(err, store.ErrNotFound) {
					return true
				}
				log.Warn("Scheduler: failed to cancel waiting event whose creating agent was deleted",
					"eventID", evt.ID, "error", err)
				return false
			}
			log.Warn("Scheduler: cancelled waiting scheduled event because its creating agent was deleted",
				"eventID", evt.ID, "reason", scheduledEventReasonCreatorDeleted)
			return true
		},
		OnCapacityExhausted: notifier.Notify,
		Logger:              log,
	})
}

func dispatchWakeFailureToCreatorAgent(
	ctx context.Context,
	s *Server,
	creatorAgent *store.Agent,
	targetAgent *store.Agent,
	targetSlug string,
	evt store.ScheduledEvent,
	message string,
) {
	if s == nil || creatorAgent == nil {
		return
	}
	s.mu.RLock()
	nd := s.notificationDispatcher
	s.mu.RUnlock()
	if nd == nil {
		return
	}
	targetID := uuid.Nil.String()
	watched := &store.Agent{
		ID:        "",
		Slug:      targetSlug,
		ProjectID: evt.ProjectID,
	}
	if targetAgent != nil {
		targetID = uuidOrNil(targetAgent.ID)
		watched = targetAgent
	}
	sub := &store.NotificationSubscription{
		ID:                store.CreatorFallbackSubscriptionID,
		Scope:             store.SubscriptionScopeAgent,
		AgentID:           targetID,
		ProjectID:         evt.ProjectID,
		SubscriberType:    store.SubscriberTypeAgent,
		SubscriberID:      creatorAgent.Slug,
		TriggerActivities: []string{store.NotificationStatusScheduleWakeFailed},
	}
	statusEvt := AgentStatusEvent{
		AgentID:   targetID,
		ProjectID: evt.ProjectID,
		Activity:  store.NotificationStatusScheduleWakeFailed,
	}
	dctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), 15*time.Second)
	defer cancel()
	nd.storeAndDispatchMessage(dctx, sub, statusEvt, watched, message)
}
