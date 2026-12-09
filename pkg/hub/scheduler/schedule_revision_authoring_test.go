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

//go:build !no_sqlite

package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"sync/atomic"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubstorefakes"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtest"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A session-authored schedule records the principal ceiling together with
// its attribution, on create and on a one-shot event.
func TestScheduleAuthoringRecordsSessionCeiling(t *testing.T) {
	f := setupScheduleTest(t)
	owner := setupScopedDispatchAgentOwner(t, f.store, f.projectID, hubtestutil.TID("sched-ceiling-owner"))

	id := createOwnerSchedule(t, f, owner, "session-ceiling", "dispatch_agent")
	rev := loadScheduleRevision(t, f.store, id)
	assert.Equal(t, store.EffectCeiling{Kind: store.EffectCeilingPrincipal}, rev.Ceiling)
	assert.Equal(t, store.InitiatorCredentialKindSession, rev.Attribution.InitiatorCredentialKind)
	assert.Equal(t, owner.ID(), rev.Attribution.InitiatorPrincipalID)

	evtReq := CreateScheduledEventRequest{EventType: "dispatch_agent", FireIn: "1h", AgentName: "one-shot"}
	rec := f.doEvent(t, owner, http.MethodPost, "", evtReq)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var evt store.ScheduledEvent
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&evt))
	stored, err := f.store.GetScheduledEvent(context.Background(), evt.ID)
	require.NoError(t, err)
	assert.Equal(t, store.EffectCeiling{Kind: store.EffectCeilingPrincipal}, stored.AuthorityCeiling)
}

// A name-only edit changes neither the attribution, the ceiling nor the
// revision, even when made by another principal.
func TestSchedMetadataEditKeepsAuthority(t *testing.T) {
	f := setupScheduleTest(t)
	owner := setupScopedDispatchAgentOwner(t, f.store, f.projectID, hubtestutil.TID("sched-meta-owner"))
	id := createOwnerSchedule(t, f, owner, "meta-edit", "dispatch_agent")
	before := loadScheduleRevision(t, f.store, id)

	editor := setupScopedDispatchAgentOwner(t, f.store, f.projectID, hubtestutil.TID("sched-meta-editor"))
	rec := f.doSchedule(t, editor, http.MethodPatch, id, UpdateScheduleRequest{Name: "meta-edit-renamed"})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())

	after := loadScheduleRevision(t, f.store, id)
	assert.Equal(t, before, after)
	sc, err := f.store.GetSchedule(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, "meta-edit-renamed", sc.Name)
}

// Re-enabling a paused schedule through PATCH re-authorizes the caller and
// writes attribution, ceiling and revision together; a denied caller leaves
// all three unchanged.
func TestPatchEnableReauthorizes(t *testing.T) {
	f := setupScheduleTest(t)
	owner := setupScopedDispatchAgentOwner(t, f.store, f.projectID, hubtestutil.TID("sched-enable-owner"))
	id := createOwnerSchedule(t, f, owner, "patch-enable", "dispatch_agent")
	pauseSchedule(t, f, owner, id)
	before := loadScheduleRevision(t, f.store, id)

	// A user who may manage schedules but not create agents is denied,
	// and nothing changes.
	denied := scheduleOnlyUser(t, f.store, f.projectID, hubtestutil.TID("sched-enable-denied"))
	rec := f.doSchedule(t, denied, http.MethodPatch, id, UpdateScheduleRequest{Status: store.ScheduleStatusActive})
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), testAgentCreateDenyMessage)
	assert.Equal(t, before, loadScheduleRevision(t, f.store, id))
	sc, err := f.store.GetSchedule(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduleStatusPaused, sc.Status)

	// Another user who may create agents re-enables it and becomes the
	// revision.
	allowed := setupScopedDispatchAgentOwner(t, f.store, f.projectID, hubtestutil.TID("sched-enable-editor"))
	rec = f.doSchedule(t, allowed, http.MethodPatch, id, UpdateScheduleRequest{Status: store.ScheduleStatusActive})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	after := loadScheduleRevision(t, f.store, id)
	assert.Equal(t, allowed.ID(), after.Attribution.InitiatorPrincipalID)
	assert.NotEqual(t, before.Attribution.InitiatorPrincipalID, after.Attribution.InitiatorPrincipalID)
	assert.Equal(t, before.Attribution.AuthorizationRevision+1, after.Attribution.AuthorizationRevision)
	assert.Equal(t, store.EffectCeilingPrincipal, after.Ceiling.Kind)
}

// --- resume re-authorizes every schedule type ------------------------------

// A scoped UAT resuming a dispatch_agent schedule must also carry
// agent:create: with scheduled_event:update alone it is refused and the
// revision stays as it was.
func TestResumeScopedUATWithoutAgentCreateDenied_DispatchAgent(t *testing.T) {
	f := setupScheduleTest(t)
	owner := setupScopedDispatchAgentOwner(t, f.store, f.projectID, hubtestutil.TID("resume-uat-da-owner"))
	id := createOwnerSchedule(t, f, owner, "resume-uat-da", "dispatch_agent")
	pauseSchedule(t, f, owner, id)
	before := loadScheduleRevision(t, f.store, id)

	projBnd := principal.TokenBoundary{Kind: principal.BoundaryKindProject, ProjectID: f.projectID}
	scoped := scheduleTestUAT(t, owner, projBnd, "scheduled_event:update")
	rec := f.doSchedule(t, scoped, http.MethodPost, id+"/resume", nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.Equal(t, before, loadScheduleRevision(t, f.store, id))
}

// A scoped UAT resuming a message schedule is re-checked against the stored
// target: with scheduled_event:update alone it may not message the target
// and is refused, with the schedule still paused and its revision as it
// was; with agent:message too it resumes the schedule, and the revision
// records the token's attribution and bounded ceiling with its boundary.
func TestResumeScopedUATRecordsTokenCeiling_Message(t *testing.T) {
	f := setupScheduleTest(t)
	owner := setupScopedDispatchAgentOwner(t, f.store, f.projectID, hubtestutil.TID("resume-uat-msg-owner"))
	id := createOwnerSchedule(t, f, owner, "resume-uat-msg", "message")
	pauseSchedule(t, f, owner, id)
	before := loadScheduleRevision(t, f.store, id)

	projBnd := principal.TokenBoundary{Kind: principal.BoundaryKindProject, ProjectID: f.projectID}

	// Without agent:read or agent:message, the target is unreadable and masked as 404 (ptone/scion#8588).
	updateOnly := scheduleTestUAT(t, owner, projBnd, "scheduled_event:update")
	rec := f.doSchedule(t, updateOnly, http.MethodPost, id+"/resume", nil)
	assert.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	assert.Equal(t, before, loadScheduleRevision(t, f.store, id))
	sc, err := f.store.GetSchedule(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduleStatusPaused, sc.Status)

	// With agent:read but without agent:message, the target is readable-but-unauthorized -> 403.
	readOnly := scheduleTestUAT(t, owner, projBnd, "scheduled_event:update", "agent:read")
	rec = f.doSchedule(t, readOnly, http.MethodPost, id+"/resume", nil)
	assert.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.Equal(t, before, loadScheduleRevision(t, f.store, id))
	sc, err = f.store.GetSchedule(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduleStatusPaused, sc.Status)

	scoped := scheduleTestUAT(t, owner, projBnd, "scheduled_event:update", "agent:message")
	rec = f.doSchedule(t, scoped, http.MethodPost, id+"/resume", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	after := loadScheduleRevision(t, f.store, id)
	assert.Equal(t, store.InitiatorCredentialKindUAT, after.Attribution.InitiatorCredentialKind)
	assert.Equal(t, owner.ID(), after.Attribution.InitiatorPrincipalID)
	assert.Equal(t, before.Attribution.AuthorizationRevision+1, after.Attribution.AuthorizationRevision)
	assert.Equal(t, store.EffectCeilingBounded, after.Ceiling.Kind)
	assert.Equal(t, scoped.Ceiling().PermissionIDs, after.Ceiling.PermissionIDs)
	assert.Equal(t, string(principal.BoundaryKindProject), after.Ceiling.BoundaryKind)
	assert.Equal(t, f.projectID, after.Ceiling.BoundaryProjectID)
	sc, err = f.store.GetSchedule(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduleStatusActive, sc.Status)
}

func TestResumeNonAdmittedDenied_DispatchAgent(t *testing.T) {
	f := setupScheduleTest(t)
	owner := setupScopedDispatchAgentOwner(t, f.store, f.projectID, hubtestutil.TID("resume-na-da-owner"))
	id := createOwnerSchedule(t, f, owner, "resume-na-da", "dispatch_agent")
	pauseSchedule(t, f, owner, id)
	before := loadScheduleRevision(t, f.store, id)

	outsider := scheduleOnlyUser(t, f.store, f.projectID, hubtestutil.TID("resume-na-da-outsider"))
	rec := f.doSchedule(t, outsider, http.MethodPost, id+"/resume", nil)
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), testAgentCreateDenyMessage, "the denial is the resume's agent-create re-authorization")
	assert.Equal(t, before, loadScheduleRevision(t, f.store, id))
}

func TestResumeNonAdmittedDenied_Message(t *testing.T) {
	f := setupScheduleTest(t)
	owner := setupScopedDispatchAgentOwner(t, f.store, f.projectID, hubtestutil.TID("resume-na-msg-owner"))
	id := createOwnerSchedule(t, f, owner, "resume-na-msg", "message")
	pauseSchedule(t, f, owner, id)
	before := loadScheduleRevision(t, f.store, id)

	outsider := scheduleOnlyUser(t, f.store, f.projectID, hubtestutil.TID("resume-na-msg-outsider"))
	rec := f.doSchedule(t, outsider, http.MethodPost, id+"/resume", nil)
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "Agent not found", "unreadable target is masked as 404 (ptone/scion#8588)")
	assert.Equal(t, before, loadScheduleRevision(t, f.store, id))
}

// A dispatch-changing update of a message schedule re-checks the caller against
// the existing schedule's target (ptone/scion#8588): a caller who may manage
// schedules but cannot read or message the target is refused with masked 404
// and the stored revision is unchanged, while a metadata-only rename stays
// accepted without bumping the revision.
func TestUpdateNonAdmittedDenied_Message(t *testing.T) {
	f := setupScheduleTest(t)
	owner := setupScopedDispatchAgentOwner(t, f.store, f.projectID, hubtestutil.TID("update-na-msg-owner"))
	id := createOwnerSchedule(t, f, owner, "update-na-msg", "message")
	before := loadScheduleRevision(t, f.store, id)

	outsider := scheduleOnlyUser(t, f.store, f.projectID, hubtestutil.TID("update-na-msg-outsider"))
	// Name-only PATCH does not bump the revision and stays accepted.
	rec := f.doSchedule(t, outsider, http.MethodPatch, id, UpdateScheduleRequest{Name: "update-na-msg-renamed"})
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	assert.Equal(t, before, loadScheduleRevision(t, f.store, id))

	// A dispatch-changing PATCH (cron change) re-checks the target and refuses
	// an unreadable target with masked 404.
	rec = f.doSchedule(t, outsider, http.MethodPatch, id, UpdateScheduleRequest{CronExpr: "30 * * * *"})
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "Agent not found", "unreadable target is masked as 404 (ptone/scion#8588)")
	assert.Equal(t, before, loadScheduleRevision(t, f.store, id))
}

// An update whose replacement payload keeps the stored target (only the
// message text changes) is dispatch-changing and re-checked against that
// target: a caller who cannot read or message it is refused with masked 404
// and the stored revision is unchanged.
func TestUpdateNonAdmittedDenied_MessageReplacementKeepsTarget(t *testing.T) {
	f := setupScheduleTest(t)
	owner := setupScopedDispatchAgentOwner(t, f.store, f.projectID, hubtestutil.TID("update-keep-msg-owner"))
	id := createOwnerSchedule(t, f, owner, "update-keep-msg", "message")
	before := loadScheduleRevision(t, f.store, id)

	stored, err := f.store.GetSchedule(context.Background(), id)
	require.NoError(t, err)
	var payload map[string]interface{}
	require.NoError(t, json.Unmarshal([]byte(stored.Payload), &payload))
	payload["message"] = "new text, same target"
	replacement, err := json.Marshal(payload)
	require.NoError(t, err)

	outsider := scheduleOnlyUser(t, f.store, f.projectID, hubtestutil.TID("update-keep-msg-outsider"))
	rec := f.doSchedule(t, outsider, http.MethodPatch, id, UpdateScheduleRequest{Payload: string(replacement)})
	require.Equal(t, http.StatusNotFound, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), "Agent not found", "unreadable target is masked as 404 (ptone/scion#8588)")
	assert.Equal(t, before, loadScheduleRevision(t, f.store, id))
}

// Resuming a dispatch_agent schedule requires agent creation in the project:
// the agent holding the schedule is denied without agent:create; with
// agent:create it resumes and stays the revision.
func TestResumeDispatchAgentRequiresAgentCreate(t *testing.T) {
	f := setupScheduleTest(t)
	holder := f.authorAgentIdentity(principal.ScopeProjectRead, principal.ScopeAgentCreate)
	id := createOwnerSchedule(t, f, holder, "resume-create", "dispatch_agent")
	pauseSchedule(t, f, holder, id)

	rec := f.doSchedule(t, f.authorAgentIdentity(principal.ScopeProjectRead), http.MethodPost, id+"/resume", nil)
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), string(principal.ScopeAgentCreate))

	rec = f.doSchedule(t, f.authorAgentIdentity(principal.ScopeProjectRead, principal.ScopeAgentCreate), http.MethodPost, id+"/resume", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	after := loadScheduleRevision(t, f.store, id)
	assert.Equal(t, f.authorAgent.ID, after.Attribution.InitiatorPrincipalID)
	assert.Equal(t, store.EffectCeilingBounded, after.Ceiling.Kind)
}

// A denied resume leaves attribution, ceiling, revision and status
// unchanged; an allowed one writes all of them together.
func TestResumeDenyLeavesAttributionCeilingRevision(t *testing.T) {
	f := setupScheduleTest(t)
	owner := setupScopedDispatchAgentOwner(t, f.store, f.projectID, hubtestutil.TID("resume-deny-owner"))
	id := createOwnerSchedule(t, f, owner, "resume-deny", "dispatch_agent")
	pauseSchedule(t, f, owner, id)
	holdScheduleFor(t, f.store, id, f.authorAgentIdentity(principal.ScopeProjectRead))
	beforeRow, err := f.store.GetSchedule(context.Background(), id)
	require.NoError(t, err)

	rec := f.doSchedule(t, f.authorAgentIdentity(principal.ScopeProjectRead), http.MethodPost, id+"/resume", nil)
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	assert.Contains(t, rec.Body.String(), string(principal.ScopeAgentCreate), "the denial is the resume's agent-create reauthorization")
	afterRow, err := f.store.GetSchedule(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, beforeRow.InitiatorAttribution, afterRow.InitiatorAttribution)
	assert.Equal(t, beforeRow.AuthorityCeiling, afterRow.AuthorityCeiling)
	assert.Equal(t, beforeRow.Status, afterRow.Status)
	assert.Equal(t, beforeRow.NextRunAt, afterRow.NextRunAt)

	rec = f.doSchedule(t, owner, http.MethodPost, id+"/resume", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	resumed, err := f.store.GetSchedule(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduleStatusActive, resumed.Status)
	assert.Equal(t, beforeRow.AuthorizationRevision+1, resumed.AuthorizationRevision)
	assert.Equal(t, store.EffectCeiling{Kind: store.EffectCeilingPrincipal}, resumed.AuthorityCeiling)
}

// A resume racing a concurrent re-attribution answers 409 and writes
// nothing of its own.
func TestResumeConcurrent409(t *testing.T) {
	var armed, fired atomic.Bool
	f := setupScheduleTest(t, hubtest.WithStoreFault(func(h *hubstorefakes.HookStore) {
		h.OnGetSchedule = func(ctx context.Context, id string) (*store.Schedule, error) {
			sc, err := h.Store.GetSchedule(ctx, id)
			if err != nil || !armed.Load() || !fired.CompareAndSwap(false, true) {
				return sc, err
			}
			// Land one competing re-attribution before ResumeSchedule's UpdateScheduleChecked runs.
			competing := *sc
			attr := competing.InitiatorAttribution
			attr.AuthorizationRevision++
			competing.AuthorityCeiling = store.EffectCeiling{Kind: store.EffectCeilingPrincipal}
			if uerr := h.UpdateSchedule(ctx, &competing, store.ScheduleFieldMask{}, sc.AuthorizationRevision, sc.AuthorizationRevision != 0, &attr); uerr != nil {
				return nil, uerr
			}
			return sc, nil
		}
	}))
	owner := setupScopedDispatchAgentOwner(t, f.store, f.projectID, hubtestutil.TID("resume-409-owner"))
	id := createOwnerSchedule(t, f, owner, "resume-409", "dispatch_agent")
	pauseSchedule(t, f, owner, id)
	before := loadScheduleRevision(t, f.store, id)

	armed.Store(true)
	rec := f.doSchedule(t, owner, http.MethodPost, id+"/resume", nil)
	armed.Store(false)
	require.Equal(t, http.StatusConflict, rec.Code, rec.Body.String())

	after, err := f.store.GetSchedule(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, before.Attribution.AuthorizationRevision+1, after.AuthorizationRevision, "only the competing write landed")
	assert.Equal(t, before.Attribution.InitiatorPrincipalID, after.InitiatorPrincipalID)
	assert.Equal(t, store.ScheduleStatusPaused, after.Status)
}

// Pause and delete write their audit record in the same transaction as the
// change: an injected audit failure rolls the change back.
func TestSchedulePauseDeleteAuditInTransaction(t *testing.T) {
	var failAuditFor atomic.Value
	f := setupScheduleTest(t, hubtest.WithStoreFault(func(h *hubstorefakes.HookStore) {
		h.OnWithTx = func(ctx context.Context, fn func(tx store.Store) error) error {
			return h.Store.WithTx(ctx, func(tx store.Store) error {
				txHook := &hubstorefakes.HookStore{
					Store: tx,
					Fault: h.Fault,
					OnCreateMutationAudit: func(ctx context.Context, r *store.MutationAuditRecord) error {
						if target, _ := failAuditFor.Load().(string); target != "" && r.MutationType == target {
							return errors.New("injected audit failure for " + target)
						}
						return tx.CreateMutationAudit(ctx, r)
					},
				}
				return fn(txHook)
			})
		}
	}))
	owner := setupScopedDispatchAgentOwner(t, f.store, f.projectID, hubtestutil.TID("sched-audit-tx-owner"))
	id := createOwnerSchedule(t, f, owner, "audit-tx", "message")

	failAuditFor.Store(firepayload.MutationTypeSchedulePause)
	rec := f.doSchedule(t, owner, http.MethodPost, id+"/pause", nil)
	assert.NotEqual(t, http.StatusOK, rec.Code)
	sc, err := f.store.GetSchedule(context.Background(), id)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduleStatusActive, sc.Status, "a failed pause audit rolls the pause back")

	failAuditFor.Store(firepayload.MutationTypeScheduleDelete)
	rec = f.doSchedule(t, owner, http.MethodDelete, id, nil)
	assert.NotEqual(t, http.StatusNoContent, rec.Code)
	_, err = f.store.GetSchedule(context.Background(), id)
	require.NoError(t, err, "a failed delete audit rolls the delete back")
	failAuditFor.Store("")

	rec = f.doSchedule(t, owner, http.MethodPost, id+"/pause", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	recs, _, err := f.store.ListMutationAudits(context.Background(), store.MutationAuditFilter{TargetType: "schedule", MutationType: firepayload.MutationTypeSchedulePause})
	require.NoError(t, err)
	require.Len(t, recs, 1)
	assert.Equal(t, id, recs[0].TargetID)
	assert.Equal(t, owner.ID(), recs[0].ActorPrincipalID)
}

// A cancel's audit is written in the cancel's transaction: a failed audit
// write fails the cancel and leaves the event pending with its timer armed.
// The record has the same shape as before: mutation type, target and the
// request's actor and credential, matching a pause audit by the same
// caller.
func TestCancelScheduledEventAuditInTransaction(t *testing.T) {
	var failAuditFor atomic.Value
	f := setupScheduleTest(t, hubtest.WithStoreFault(func(h *hubstorefakes.HookStore) {
		h.OnWithTx = func(ctx context.Context, fn func(tx store.Store) error) error {
			return h.Store.WithTx(ctx, func(tx store.Store) error {
				txHook := &hubstorefakes.HookStore{
					Store: tx,
					Fault: h.Fault,
					OnCreateMutationAudit: func(ctx context.Context, r *store.MutationAuditRecord) error {
						if target, _ := failAuditFor.Load().(string); target != "" && r.MutationType == target {
							return errors.New("injected audit failure for " + target)
						}
						return tx.CreateMutationAudit(ctx, r)
					},
				}
				return fn(txHook)
			})
		}
	}))
	ctx := context.Background()
	owner := setupScopedDispatchAgentOwner(t, f.store, f.projectID, hubtestutil.TID("sched-cancel-tx-owner"))

	rec := f.doEvent(t, owner, http.MethodPost, "",
		CreateScheduledEventRequest{EventType: "message", FireIn: "1h", AgentName: testScheduleAuthorAgentSlug, Message: "ping"})
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var created store.ScheduledEvent
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&created))
	require.True(t, f.engine.isTimerArmed(created.ID))

	failAuditFor.Store(firepayload.MutationTypeScheduledEventCancel)
	rec = f.doEvent(t, owner, http.MethodDelete, created.ID, nil)
	assert.NotEqual(t, http.StatusNoContent, rec.Code)
	evt, err := f.store.GetScheduledEvent(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventPending, evt.Status, "a failed cancel audit rolls the cancel back")
	assert.True(t, f.engine.isTimerArmed(created.ID), "a failed cancel leaves the timer armed")
	failAuditFor.Store("")

	rec = f.doEvent(t, owner, http.MethodDelete, created.ID, nil)
	require.Equal(t, http.StatusNoContent, rec.Code, rec.Body.String())
	evt, err = f.store.GetScheduledEvent(ctx, created.ID)
	require.NoError(t, err)
	assert.Equal(t, store.ScheduledEventCancelled, evt.Status)
	assert.False(t, f.engine.isTimerArmed(created.ID), "a committed cancel stops the timer")

	recs, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{MutationType: firepayload.MutationTypeScheduledEventCancel})
	require.NoError(t, err)
	require.Len(t, recs, 1)
	got := recs[0]
	assert.Equal(t, "scheduled_event_cancel", got.MutationType)
	assert.Equal(t, "scheduled_event", got.TargetType)
	assert.Equal(t, created.ID, got.TargetID)
	assert.Equal(t, owner.ID(), got.ActorPrincipalID)

	// The actor and credential fields match a pause audit by the same caller.
	id := createOwnerSchedule(t, f, owner, "cancel-shape", "message")
	pauseSchedule(t, f, owner, id)
	pauses, _, err := f.store.ListMutationAudits(ctx, store.MutationAuditFilter{MutationType: firepayload.MutationTypeSchedulePause, TargetID: id})
	require.NoError(t, err)
	require.Len(t, pauses, 1)
	assert.Equal(t, pauses[0].ActorPrincipalKind, got.ActorPrincipalKind)
	assert.Equal(t, pauses[0].ActorPrincipalID, got.ActorPrincipalID)
	assert.Equal(t, pauses[0].ActorCredentialType, got.ActorCredentialType)
	assert.Equal(t, pauses[0].ActorCredentialID, got.ActorCredentialID)
	assert.NotEmpty(t, got.ActorCredentialType)
}
