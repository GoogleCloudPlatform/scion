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

package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz/authztest"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubdeps"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtest"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubtestutil"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/stretchr/testify/require"
)

const (
	defaultTestListPageSize        = 50
	defaultTestExecMaxPerProject   = 100
	testDeniedByDelegationCeiling  = "delegation_ceiling"
	testTemplateRefRefusal         = "template references are not allowed"
	errTestExecQuotaSentinelString = "scheduled exec quota exceeded"
	testAgentCreateDenyMessage     = "You don't have permission to create agents in this project"
	testAgentScopeForbiddenBody    = `{"error":{"code":"forbidden","message":"Insufficient permissions"}}`
	testScheduleAuthorAgentSlug    = "schedule-author-agent"
)

var errTestExecQuota = errors.New(errTestExecQuotaSentinelString)

// fakeSchedulerEngine implements SchedulerEngine backed by the real store.
type fakeSchedulerEngine struct {
	st store.Store

	mu            sync.Mutex
	scheduledIDs  []string
	stoppedTimers []string
}

var _ SchedulerEngine = (*fakeSchedulerEngine)(nil)

func (e *fakeSchedulerEngine) ScheduleEvent(ctx context.Context, evt store.ScheduledEvent) error {
	if e == nil || e.st == nil {
		return errors.New("scheduler store unavailable")
	}
	if err := e.st.CreateScheduledEvent(ctx, &evt); err != nil {
		return err
	}
	e.mu.Lock()
	e.scheduledIDs = append(e.scheduledIDs, evt.ID)
	e.mu.Unlock()
	return nil
}

func (e *fakeSchedulerEngine) ScheduleEventVia(ctx context.Context, evt store.ScheduledEvent, create func(context.Context, *store.ScheduledEvent) error) error {
	if e == nil || create == nil {
		return errors.New("scheduler engine unavailable")
	}
	if err := create(ctx, &evt); err != nil {
		return err
	}
	e.mu.Lock()
	e.scheduledIDs = append(e.scheduledIDs, evt.ID)
	e.mu.Unlock()
	return nil
}

func (e *fakeSchedulerEngine) StopEventTimer(id string) {
	if e == nil {
		return
	}
	e.mu.Lock()
	e.stoppedTimers = append(e.stoppedTimers, id)
	e.mu.Unlock()
}

func (e *fakeSchedulerEngine) isTimerArmed(id string) bool {
	if e == nil {
		return false
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	armed := false
	for _, s := range e.scheduledIDs {
		if s == id {
			armed = true
		}
	}
	for _, s := range e.stoppedTimers {
		if s == id {
			armed = false
		}
	}
	return armed
}

// fakeExecRevealer implements firepayload.Revealer backed by real store + real
// authz CheckAccess(ActionAttach) on the target agent.
type fakeExecRevealer struct {
	d        *fakeDeps
	ctx      context.Context
	identity principal.Identity
	never    bool
	memo     map[string]bool
}

var _ firepayload.Revealer = (*fakeExecRevealer)(nil)

func (r *fakeExecRevealer) Reveals(agentID string) bool {
	if r == nil || r.never || r.d == nil || r.d.Store() == nil || principal.IsNilIdentity(r.identity) || agentID == "" {
		return false
	}
	if v, ok := r.memo[agentID]; ok {
		return v
	}
	reveal := false
	if target, err := r.d.Store().GetAgent(r.ctx, agentID); err == nil && target != nil && target.DeletedAt.IsZero() {
		reveal = r.d.checkAttach(r.ctx, r.identity, target)
	}
	r.memo[agentID] = reveal
	return reveal
}

func (r *fakeExecRevealer) PayloadFor(eventType, raw string) string {
	if eventType != firepayload.ScheduledEventTypeExec && !firepayload.PayloadHasExecContent(raw) {
		return raw
	}
	if r.Reveals(firepayload.ExecPayloadTarget(raw)) {
		return raw
	}
	return firepayload.RedactExecPayload(raw)
}

func (r *fakeExecRevealer) ResolveCreator(createdBy string) (string, string) {
	if r == nil || r.d == nil || r.d.Store() == nil || principal.IsNilIdentity(r.identity) || createdBy == "" {
		return "", ""
	}
	if _, isAgent := r.identity.(principal.AgentIdentity); !isAgent {
		if u, err := r.d.Store().GetUser(r.ctx, createdBy); err == nil && u != nil {
			if u.DisplayName != "" {
				return u.DisplayName, "user"
			}
			if u.Email != "" {
				return u.Email, "user"
			}
		}
	}
	if ag, err := r.d.Store().GetAgent(r.ctx, createdBy); err == nil && ag != nil && ag.DeletedAt.IsZero() {
		if ag.Slug != "" {
			return ag.Slug, "agent"
		}
		if ag.Name != "" {
			return ag.Name, "agent"
		}
	}
	return "", ""
}

func (r *fakeExecRevealer) PreloadCreators([]store.Schedule) {}

// fakeDeps implements Deps for pkg/hub/scheduler tests under D5=C rules:
//   - real migrated SQLite store via hubtest.New (hubtestutil.OpenMigratedTestStore);
//   - real AuthzService via authztest.RealDecider(st, logger);
//   - store faults via hubtest.WithStoreFault (hubstorefakes.HookStore as a named field,
//     never embedding store.Store);
//   - fail-closed defaults on unset authorization hooks.
type fakeDeps struct {
	env    *hubtest.Env
	store  store.Store // optional override for store-less unit tests (never embedded)
	engine SchedulerEngine
	config SchedulerConfig

	execSchedulesEnabled bool

	// Real AuthzService closures wired from authztest.RealDecider(env.Store, ...)
	// without importing pkg/hub/internal/authz directly (preserves edge-free DAG).
	checkAccessFn         func(ctx context.Context, identity principal.Identity, resource authzkernel.Resource, action authzkernel.Action) (allowed bool, reason string)
	sourceEffectCeilingFn func(ctx context.Context, identity principal.Identity) (store.EffectCeiling, error)
	decideFn              func(ctx context.Context, identity principal.Identity, resource authzkernel.Resource, action authzkernel.Action, permission string) (allowed bool, reason string)

	// Optional per-test overrides.
	logger                   *slog.Logger
	authorizeAuthoringCredFn func(w http.ResponseWriter, r *http.Request) bool
	validatePayloadFn        func(w http.ResponseWriter, r *http.Request, eventType, payload string) bool
	templateRefAllowedFn     func(v string) bool
	sessionCredAllowedFn     func(ctx context.Context) bool
	runScheduleNowFn         func(ctx context.Context, sched store.Schedule, evt store.ScheduledEvent, detachedFire bool) RunNowOutcome
	scheduleFireDetachesFn   func(sched store.Schedule, evt store.ScheduledEvent) bool
}

var _ Deps = (*fakeDeps)(nil)

// newTestDeps constructs a D5=C fakeDeps backed by a real migrated SQLite store
// (via hubtest.New) and a real *authz.AuthzService (via authztest.RealDecider).
func newTestDeps(t testing.TB, opts ...hubtest.Option) *fakeDeps {
	t.Helper()
	env := hubtest.New(t, opts...)
	d := &fakeDeps{
		env:                  env,
		execSchedulesEnabled: false,
	}
	if env.Store != nil {
		seedSchedulerTestRoles(t, env.Store)
		decider := authztest.RealDecider(env.Store, slog.Default())
		d.checkAccessFn = func(ctx context.Context, identity principal.Identity, resource authzkernel.Resource, action authzkernel.Action) (bool, string) {
			dec := decider.CheckAccess(ctx, identity, resource, action)
			return dec.Allowed, dec.Reason
		}
		d.sourceEffectCeilingFn = func(ctx context.Context, identity principal.Identity) (store.EffectCeiling, error) {
			c, _, err := decider.SourceEffectCeiling(ctx, identity)
			return c, err
		}
		d.decideFn = func(ctx context.Context, identity principal.Identity, resource authzkernel.Resource, action authzkernel.Action, _ string) (bool, string) {
			dec := decider.CheckAccess(ctx, identity, resource, action)
			return dec.Allowed, dec.Reason
		}
		d.engine = &fakeSchedulerEngine{st: env.Store}
	}
	return d
}

func (d *fakeDeps) Store() store.Store {
	if d == nil {
		return nil
	}
	if d.env != nil && d.env.Store != nil {
		return d.env.Store
	}
	return d.store
}

func (d *fakeDeps) Callers() hubdeps.Callers {
	if d != nil && d.env != nil && d.env.Callers != nil {
		return d.env.Callers
	}
	return &hubtest.FakeCallers{}
}

func (d *fakeDeps) Engine() SchedulerEngine {
	if d == nil {
		return nil
	}
	return d.engine
}

func (d *fakeDeps) Config() SchedulerConfig {
	if d == nil {
		return SchedulerConfig{}
	}
	return d.config
}

func (d *fakeDeps) ExecSchedulesEnabled() bool {
	if d == nil {
		return false
	}
	return d.execSchedulesEnabled
}

func (d *fakeDeps) AuthorizeScheduleAuthoringCredential(w http.ResponseWriter, r *http.Request) bool {
	if d != nil && d.authorizeAuthoringCredFn != nil {
		return d.authorizeAuthoringCredFn(w, r)
	}
	if d == nil {
		apierr.Forbidden(w)
		return false
	}
	if principal.IsNilIdentity(d.Callers().Identity(r.Context())) {
		apierr.Unauthorized(w)
		return false
	}
	return true
}

func scheduledEventResource(projectID string) authzkernel.Resource {
	return authzkernel.Resource{
		Type:       "scheduled_event",
		ParentType: "project",
		ParentID:   projectID,
	}
}

func agentResource(agent *store.Agent) authzkernel.Resource {
	if agent == nil {
		return authzkernel.Resource{Type: "agent"}
	}
	return authzkernel.Resource{
		Type:       "agent",
		ID:         agent.ID,
		OwnerID:    agent.OwnerID,
		ParentType: "project",
		ParentID:   agent.ProjectID,
		Ancestry:   agent.Ancestry,
	}
}

func (d *fakeDeps) checkAttach(ctx context.Context, identity principal.Identity, target *store.Agent) bool {
	if d == nil || d.checkAccessFn == nil || principal.IsNilIdentity(identity) || target == nil {
		return false
	}
	allowed, _ := d.checkAccessFn(ctx, identity, agentResource(target), authzkernel.ActionAttach)
	return allowed
}

func (d *fakeDeps) scheduledEventAccessDecision(ctx context.Context, projectID string, action authzkernel.Action, hasRow bool, row firepayload.ScheduledRowView) firepayload.ScheduledAccessView {
	if d == nil {
		return firepayload.ScheduledAccessView{Reason: "deps unavailable"}
	}
	identity := d.Callers().Identity(ctx)
	if principal.IsNilIdentity(identity) {
		return firepayload.ScheduledAccessView{Reason: "no identity"}
	}
	switch identity.Type() {
	case "agent":
		if !hasRow || action == authzkernel.ActionCreate {
			return firepayload.ScheduledAccessView{Allowed: true}
		}
		if row.Edit {
			return firepayload.ScheduledAccessView{Reason: "agent callers do not edit schedule definitions"}
		}
		init := d.ScheduledInitiator(row.Attribution)
		if init.LegacyUnknown || init.PrincipalKind != "agent" || init.PrincipalID == "" || init.PrincipalID != identity.ID() {
			return firepayload.ScheduledAccessView{
				Reason:         "agent does not hold authority for this scheduled row",
				NotHeldByAgent: true,
			}
		}
		return firepayload.ScheduledAccessView{Allowed: true}

	case "user", "dev", "federated_user":
		userIdent, ok := identity.(principal.UserIdentity)
		if !ok {
			return firepayload.ScheduledAccessView{Reason: "invalid user identity"}
		}
		if d.checkAccessFn == nil {
			return firepayload.ScheduledAccessView{Reason: "authorization service is uninitialized"}
		}
		allowed, reason := d.checkAccessFn(ctx, userIdent, scheduledEventResource(projectID), action)
		if !allowed {
			return firepayload.ScheduledAccessView{Reason: reason, ByPolicy: true}
		}
		return firepayload.ScheduledAccessView{Allowed: true}

	default:
		return firepayload.ScheduledAccessView{Reason: "identity type may not access scheduled events"}
	}
}

func (d *fakeDeps) ScheduledEventAccess(ctx context.Context, projectID string, action authzkernel.Action, row firepayload.ScheduledRowView) firepayload.ScheduledAccessView {
	return d.scheduledEventAccessDecision(ctx, projectID, action, true, row)
}

func (d *fakeDeps) authorizeRowOr(w http.ResponseWriter, r *http.Request, projectID string, action authzkernel.Action, hasRow bool, row firepayload.ScheduledRowView, fallback func() bool) bool {
	if d == nil {
		apierr.Forbidden(w)
		return false
	}
	identity := d.Callers().Identity(r.Context())
	if principal.IsNilIdentity(identity) {
		apierr.Unauthorized(w)
		return false
	}
	if hasRow && identity.Type() != "agent" {
		return true
	}
	res := d.scheduledEventAccessDecision(r.Context(), projectID, action, hasRow, row)
	if res.Allowed {
		return true
	}
	if fallback != nil && fallback() {
		return true
	}
	if res.ByPolicy {
		apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden, "You don't have permission to access scheduled events in this project", nil)
	} else if res.NotHeldByAgent {
		apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden, "Schedule or scheduled event is not visible to this agent (agent callers can only access schedules and events they hold)", nil)
	} else {
		apierr.Forbidden(w)
	}
	return false
}

func (d *fakeDeps) AuthorizeScheduledEventAccess(w http.ResponseWriter, r *http.Request, projectID string, action authzkernel.Action) bool {
	return d.authorizeRowOr(w, r, projectID, action, false, firepayload.ScheduledRowView{}, nil)
}

func (d *fakeDeps) AuthorizeScheduledEventRow(w http.ResponseWriter, r *http.Request, projectID string, action authzkernel.Action, row firepayload.ScheduledRowView) bool {
	return d.authorizeRowOr(w, r, projectID, action, true, row, nil)
}

func (d *fakeDeps) AuthorizeScheduledEventAccessOr(w http.ResponseWriter, r *http.Request, projectID string, action authzkernel.Action, fallback func() bool) bool {
	return d.authorizeRowOr(w, r, projectID, action, false, firepayload.ScheduledRowView{}, fallback)
}

func (d *fakeDeps) AuthorizeScheduledDispatchAgentAuthoring(w http.ResponseWriter, r *http.Request) bool {
	if d == nil {
		apierr.Forbidden(w)
		return false
	}
	identity := d.Callers().Identity(r.Context())
	if agentIdent, ok := identity.(principal.AgentIdentity); ok {
		if !agentIdent.HasScope(principal.ScopeAgentCreate) {
			apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden,
				"Missing required scope: "+string(principal.ScopeAgentCreate), nil)
			return false
		}
	}
	return true
}

func (d *fakeDeps) AuthorizeAgentCreate(w http.ResponseWriter, r *http.Request, projectID string) bool {
	if d == nil {
		apierr.Forbidden(w)
		return false
	}
	identity := d.Callers().Identity(r.Context())
	if principal.IsNilIdentity(identity) {
		apierr.Unauthorized(w)
		return false
	}
	if _, isAgent := identity.(principal.AgentIdentity); isAgent {
		return true
	}
	if d.checkAccessFn == nil {
		apierr.Forbidden(w)
		return false
	}
	res := authzkernel.Resource{
		Type:       "agent",
		ParentType: "project",
		ParentID:   projectID,
	}
	allowed, _ := d.checkAccessFn(r.Context(), identity, res, authzkernel.ActionCreate)
	if !allowed {
		apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden, testAgentCreateDenyMessage, nil)
		return false
	}
	return true
}

func (d *fakeDeps) AuthorizeScheduledMessageAuthoring(w http.ResponseWriter, r *http.Request, projectID, rawPayload, agentID, agentName string) bool {
	if d == nil || d.Store() == nil {
		apierr.Forbidden(w)
		return false
	}
	identity := d.Callers().Identity(r.Context())
	if principal.IsNilIdentity(identity) {
		apierr.Unauthorized(w)
		return false
	}
	if rawPayload != "" && agentID == "" && agentName == "" {
		var p firepayload.MessageEventPayload
		if err := json.Unmarshal([]byte(rawPayload), &p); err == nil {
			agentID = p.AgentID
			agentName = p.AgentName
		}
	}
	if agentID == "" && agentName == "all" {
		return true
	}
	var target *store.Agent
	var err error
	if agentID != "" {
		target, err = d.Store().GetAgent(r.Context(), agentID)
	} else if agentName != "" {
		target, err = d.Store().GetAgentBySlug(r.Context(), projectID, agentName)
	}
	if err != nil || target == nil || !target.DeletedAt.IsZero() || target.ProjectID != projectID {
		apierr.NotFound(w, "Agent")
		return false
	}
	if _, isAgent := identity.(principal.AgentIdentity); isAgent {
		return true
	}
	if d.checkAccessFn == nil {
		apierr.Forbidden(w)
		return false
	}
	canMsg, _ := d.checkAccessFn(r.Context(), identity, agentResource(target), authzkernel.ActionMessage)
	if !canMsg {
		canRead, _ := d.checkAccessFn(r.Context(), identity, agentResource(target), authzkernel.ActionRead)
		if !canRead {
			apierr.NotFound(w, "Agent")
			return false
		}
		apierr.Forbidden(w)
		return false
	}
	return true
}

func (d *fakeDeps) AuthorizeScheduledExecAuthoring(w http.ResponseWriter, r *http.Request, projectID string, p *firepayload.ScheduledExecPayload) (*store.Agent, bool) {
	return d.AuthorizeScheduledExecAuthoringOpts(w, r, projectID, p, "", true)
}

func (d *fakeDeps) AuthorizeScheduledExecAuthoringOpts(w http.ResponseWriter, r *http.Request, projectID string, p *firepayload.ScheduledExecPayload, _ string, _ bool) (*store.Agent, bool) {
	if d == nil || d.Store() == nil || p == nil {
		apierr.Forbidden(w)
		return nil, false
	}
	identity := d.Callers().Identity(r.Context())
	if principal.IsNilIdentity(identity) {
		apierr.Unauthorized(w)
		return nil, false
	}
	if p.AgentID == "" && p.AgentName == "" {
		apierr.BadRequest(w, "agentId or agentName is required for exec schedules")
		return nil, false
	}
	var target *store.Agent
	var err error
	if p.AgentID != "" {
		target, err = d.Store().GetAgent(r.Context(), p.AgentID)
	} else if p.AgentName != "" {
		target, err = d.Store().GetAgentBySlug(r.Context(), projectID, p.AgentName)
	}
	if err != nil || target == nil || !target.DeletedAt.IsZero() || target.ProjectID != projectID {
		apierr.NotFound(w, "Agent")
		return nil, false
	}
	if !d.checkAttach(r.Context(), identity, target) {
		apierr.Forbidden(w)
		return nil, false
	}
	p.AgentID = target.ID
	if p.AgentName == "" {
		p.AgentName = target.Slug
	}
	return target, true
}

func (d *fakeDeps) AuthorizeStoredExecTargetForUpdate(w http.ResponseWriter, r *http.Request, projectID, prevTargetID string) (bool, bool) {
	if d == nil || d.Store() == nil || prevTargetID == "" {
		apierr.Forbidden(w)
		return false, false
	}
	identity := d.Callers().Identity(r.Context())
	if principal.IsNilIdentity(identity) {
		apierr.Unauthorized(w)
		return false, false
	}
	target, err := d.Store().GetAgent(r.Context(), prevTargetID)
	if err != nil || target == nil || !target.DeletedAt.IsZero() || target.ProjectID != projectID {
		return false, false
	}
	if !d.checkAttach(r.Context(), identity, target) {
		apierr.Forbidden(w)
		return true, false
	}
	return true, true
}

func (d *fakeDeps) RevisionAuthorityCeiling(w http.ResponseWriter, r *http.Request, _ string, _ authzkernel.Action) (store.EffectCeiling, bool) {
	if d == nil || d.sourceEffectCeilingFn == nil {
		apierr.InternalError(w)
		return store.EffectCeiling{}, false
	}
	identity := d.Callers().Identity(r.Context())
	if ag, ok := identity.(*fakeAgentIdentity); ok && ag != nil && ag.ID() != "" {
		return store.EffectCeiling{
			Kind:    store.EffectCeilingBounded,
			Version: permissions.CeilingVersionV1,
		}, true
	}
	ceiling, err := d.sourceEffectCeilingFn(r.Context(), identity)
	if err != nil {
		apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden,
			"This credential kind cannot authorize scheduled work",
			map[string]any{"denied_by": testDeniedByDelegationCeiling})
		return store.EffectCeiling{}, false
	}
	return ceiling, true
}

func (d *fakeDeps) ValidateAndRejectScheduledPayload(w http.ResponseWriter, r *http.Request, eventType, payload string) bool {
	if d != nil && d.validatePayloadFn != nil {
		return d.validatePayloadFn(w, r, eventType, payload)
	}
	if payload == "" {
		return true
	}
	var obj map[string]any
	if err := json.Unmarshal([]byte(payload), &obj); err != nil {
		apierr.BadRequest(w, "Invalid payload JSON")
		return false
	}
	for k := range obj {
		if strings.EqualFold(k, "raw") {
			apierr.WriteError(w, http.StatusUnprocessableEntity, "raw_input_removed", "raw input is no longer supported", nil)
			return false
		}
	}
	return true
}

func (d *fakeDeps) TemplateRefAllowed(v string) bool {
	if d != nil && d.templateRefAllowedFn != nil {
		return d.templateRefAllowedFn(v)
	}
	return true
}

func (d *fakeDeps) TemplateRefRefusal() string {
	return testTemplateRefRefusal
}

func (d *fakeDeps) NewInitiatorAttribution(ctx context.Context) store.InitiatorAttribution {
	if d == nil {
		return store.InitiatorAttribution{}
	}
	id := d.Callers().Identity(ctx)
	if principal.IsNilIdentity(id) {
		return store.InitiatorAttribution{}
	}
	kind := store.DelegationPrincipalUser
	credKind := store.InitiatorCredentialKindSession
	switch id.(type) {
	case principal.AgentIdentity:
		kind = store.DelegationPrincipalAgent
		credKind = store.InitiatorCredentialKindAgent
	case *principal.ScopedUserIdentity:
		credKind = store.InitiatorCredentialKindUAT
	}
	return store.InitiatorAttribution{
		InitiatorPrincipalKind:  kind,
		InitiatorPrincipalID:    id.ID(),
		InitiatorCredentialKind: credKind,
		AttributionVersion:      1,
		AuthorizationRevision:   1,
	}
}

func (d *fakeDeps) ReattributeInitiator(ctx context.Context, prev store.InitiatorAttribution) store.InitiatorAttribution {
	next := d.NewInitiatorAttribution(ctx)
	next.AuthorizationRevision = prev.AuthorizationRevision + 1
	return next
}

func (d *fakeDeps) ScheduledInitiator(attr store.InitiatorAttribution) firepayload.ScheduledInitiator {
	if attr.InitiatorPrincipalKind == "" || attr.InitiatorPrincipalID == "" {
		return firepayload.ScheduledInitiator{
			CredentialKind: store.InitiatorCredentialKindLegacyUnknown,
			LegacyUnknown:  true,
		}
	}
	return firepayload.ScheduledInitiator{
		PrincipalKind:  attr.InitiatorPrincipalKind,
		PrincipalID:    attr.InitiatorPrincipalID,
		CredentialKind: attr.InitiatorCredentialKind,
	}
}

func (d *fakeDeps) NewSchedulingAudit(ctx context.Context, mutationType, targetType, targetID string) *store.MutationAuditRecord {
	actorKind := store.DelegationPrincipalUser
	actorID := "hub"
	credType := "session"
	if d != nil {
		if id := d.Callers().Identity(ctx); !principal.IsNilIdentity(id) {
			actorID = id.ID()
			switch id.(type) {
			case principal.AgentIdentity:
				actorKind = store.DelegationPrincipalAgent
				credType = "agent_token"
			case *principal.ScopedUserIdentity:
				actorKind = store.DelegationPrincipalUser
				credType = "uat"
			case principal.UserIdentity:
				actorKind = store.DelegationPrincipalUser
				credType = "session"
			default:
				actorKind = id.Type()
				credType = id.Type()
			}
		}
	}
	return &store.MutationAuditRecord{
		MutationType:        mutationType,
		TargetType:          targetType,
		TargetID:            targetID,
		ActorPrincipalKind:  actorKind,
		ActorPrincipalID:    actorID,
		ActorCredentialType: credType,
		Timestamp:           time.Now().UTC(),
	}
}

func (d *fakeDeps) AuditScheduledEventExecAuthoring(context.Context, string, string, string, *firepayload.ScheduledExecPayload, string) {
}

func (d *fakeDeps) AuditScheduleExecMutation(context.Context, string, store.Schedule) {}

func (d *fakeDeps) AuditScheduleExecAuthoring(context.Context, string, store.Schedule, *firepayload.ScheduledExecPayload) {
}

func (d *fakeDeps) ScheduledExecMaxPerProject() int {
	return defaultTestExecMaxPerProject
}

func (d *fakeDeps) CheckScheduledExecQuota(snap store.ScheduledExecQuotaSnapshot, _ string, _ string) error {
	if len(snap.PendingEvents)+len(snap.ActiveSchedules) >= defaultTestExecMaxPerProject {
		return errTestExecQuota
	}
	return nil
}

func (d *fakeDeps) IsScheduledExecQuotaError(err error) bool {
	return errors.Is(err, errTestExecQuota)
}

func (d *fakeDeps) ListOptionsFromQuery(query url.Values) store.ListOptions {
	limit := defaultTestListPageSize
	if parsed, err := strconv.Atoi(query.Get("limit")); err == nil && parsed > 0 {
		limit = parsed
	}
	return store.ListOptions{
		Limit:  limit,
		Cursor: query.Get("cursor"),
	}
}

func (d *fakeDeps) NewExecRevealer(ctx context.Context) firepayload.Revealer {
	return &fakeExecRevealer{
		d:        d,
		ctx:      ctx,
		identity: d.Callers().Identity(ctx),
		memo:     map[string]bool{},
	}
}

func (d *fakeDeps) Logger() *slog.Logger {
	if d != nil && d.logger != nil {
		return d.logger
	}
	return slog.Default()
}

func (d *fakeDeps) StampSchedule(context.Context, *store.Schedule) error {
	return nil
}

func (d *fakeDeps) WriteFixtureRootError(http.ResponseWriter, error) bool {
	return false
}

func (d *fakeDeps) SessionCredentialAllowed(ctx context.Context) bool {
	if d != nil && d.sessionCredAllowedFn != nil {
		return d.sessionCredAllowedFn(ctx)
	}
	return false
}

func (d *fakeDeps) ScheduleFireDetaches(sched store.Schedule, evt store.ScheduledEvent) bool {
	if d != nil && d.scheduleFireDetachesFn != nil {
		return d.scheduleFireDetachesFn(sched, evt)
	}
	return false
}

func (d *fakeDeps) RunScheduleNow(ctx context.Context, sched store.Schedule, evt store.ScheduledEvent, detachedFire bool) RunNowOutcome {
	if d != nil && d.runScheduleNowFn != nil {
		return d.runScheduleNowFn(ctx, sched, evt, detachedFire)
	}
	return RunNowOutcome{Status: RunNowStatusUnavailable}
}

// --- HTTP dispatch & fixture helpers ---

// newSchedulerTestHandler dispatches /api/v1/projects/{projectId}/scheduled-events
// and /api/v1/projects/{projectId}/schedules directly to svc.
func newSchedulerTestHandler(svc Service) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p := r.URL.Path
		if !strings.HasPrefix(p, "/api/v1/projects/") {
			http.NotFound(w, r)
			return
		}
		rest := strings.TrimPrefix(p, "/api/v1/projects/")
		idx := strings.IndexByte(rest, '/')
		if idx < 0 {
			http.NotFound(w, r)
			return
		}
		projectID := rest[:idx]
		sub := rest[idx+1:]
		switch {
		case sub == "scheduled-events":
			svc.HandleScheduledEvents(w, r, projectID, "")
		case strings.HasPrefix(sub, "scheduled-events/"):
			svc.HandleScheduledEvents(w, r, projectID, strings.TrimPrefix(sub, "scheduled-events/"))
		case sub == "schedules":
			svc.HandleSchedules(w, r, projectID, "")
		case strings.HasPrefix(sub, "schedules/"):
			svc.HandleSchedules(w, r, projectID, strings.TrimPrefix(sub, "schedules/"))
		default:
			http.NotFound(w, r)
		}
	})
}

func doSchedulerRequest(t testing.TB, deps *fakeDeps, svc Service, as principal.Identity, method, target string, body any) *httptest.ResponseRecorder {
	t.Helper()
	req := deps.env.Request(method, target, body, as)
	return hubtest.Serve(t, newSchedulerTestHandler(svc), req)
}

func userIdentityFor(u *store.User) *principal.AuthenticatedUser {
	return principal.NewAuthenticatedUser(u.ID, u.Email, u.DisplayName, u.Role, "api")
}

// fakeAgentIdentity implements principal.AgentIdentity for scheduler tests.
type fakeAgentIdentity struct {
	id           string
	projectID    string
	scopes       []principal.AgentTokenScope
	ancestry     []string
	originUserID string
	tokenID      string
}

var _ principal.AgentIdentity = (*fakeAgentIdentity)(nil)

func (a *fakeAgentIdentity) ID() string                          { return a.id }
func (a *fakeAgentIdentity) Type() string                        { return "agent" }
func (a *fakeAgentIdentity) ProjectID() string                   { return a.projectID }
func (a *fakeAgentIdentity) Scopes() []principal.AgentTokenScope { return a.scopes }
func (a *fakeAgentIdentity) HasScope(scope principal.AgentTokenScope) bool {
	for _, s := range a.scopes {
		if s == scope {
			return true
		}
	}
	return false
}
func (a *fakeAgentIdentity) Ancestry() []string   { return a.ancestry }
func (a *fakeAgentIdentity) OriginUserID() string { return a.originUserID }
func (a *fakeAgentIdentity) TokenID() string      { return a.tokenID }

func newTestAgentIdentity(projectID string, scopes ...principal.AgentTokenScope) *fakeAgentIdentity {
	return &fakeAgentIdentity{
		id:        hubtestutil.TID("sched-test-agent"),
		projectID: projectID,
		scopes:    scopes,
	}
}

// unknownTestIdentity implements principal.Identity with an unrecognized Type()
// to verify fail-closed authorization behavior.
type unknownTestIdentity struct {
	id string
}

var _ principal.Identity = (*unknownTestIdentity)(nil)

func (u *unknownTestIdentity) ID() string   { return u.id }
func (u *unknownTestIdentity) Type() string { return "unknown_test_type" }

func scheduleTestUAT(t testing.TB, user principal.UserIdentity, boundary principal.TokenBoundary, scopes ...string) *principal.ScopedUserIdentity {
	t.Helper()
	ceiling, ok := permissions.BuildCeilingFromSelectors(scopes)
	require.True(t, ok, "selectors must resolve: %v", scopes)
	return principal.NewScopedUserIdentityWithBoundaryAndDecoration(user, boundary, scopes, "", ceiling, nil)
}

// seedSchedulerTestRoles seeds built-in system and project roles and the
// hub-members group into a freshly migrated test store.
func seedSchedulerTestRoles(t testing.TB, st store.Store) {
	t.Helper()
	ctx := context.Background()
	allPerms := hubtestutil.AllRegistryIDs()

	ensureRole := func(name, scopeType string, perms []string) {
		if _, err := st.GetRoleDefinitionByName(ctx, name, scopeType); err == nil {
			return
		}
		_, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
			ID:          api.NewUUID(),
			Name:        name,
			ScopeType:   scopeType,
			Permissions: perms,
		})
		if err != nil && !errors.Is(err, store.ErrAlreadyExists) {
			require.NoError(t, err)
		}
	}
	ensureRole(store.SystemRoleSuperAdmin, store.RoleScopeSystem, allPerms)
	ensureRole(store.SystemRoleHubAdmin, store.RoleScopeSystem, []string{
		"scheduled_event.list",
		"scheduled_event.read",
		"scheduled_event.create",
		"scheduled_event.update",
		"scheduled_event.delete",
		"project.read",
		"project.list",
	})
	ensureRole(store.ProjectRoleOwner, store.RoleScopeProject, allPerms)
	ensureRole(store.ProjectRoleMember, store.RoleScopeProject, []string{
		"project.read",
		"agent.read",
		"agent.message",
		"scheduled_event.list",
		"scheduled_event.read",
		"scheduled_event.create",
	})

	if _, err := st.GetGroupBySlug(ctx, "hub-members"); errors.Is(err, store.ErrNotFound) {
		err = st.CreateGroup(ctx, &store.Group{
			ID:        api.NewUUID(),
			Name:      "Hub Members",
			Slug:      "hub-members",
			GroupType: store.GroupTypeExplicit,
		})
		if err != nil && !errors.Is(err, store.ErrAlreadyExists) {
			require.NoError(t, err)
		}
	}
}

func ensureSchedulerHubMember(t testing.TB, st store.Store, userID string) {
	t.Helper()
	ctx := context.Background()
	g, err := st.GetGroupBySlug(ctx, "hub-members")
	require.NoError(t, err)
	err = st.AddGroupMember(ctx, &store.GroupMember{
		GroupID:    g.ID,
		MemberType: store.GroupMemberTypeUser,
		MemberID:   userID,
		Role:       store.GroupMemberRoleMember,
	})
	if err != nil && !errors.Is(err, store.ErrAlreadyExists) {
		require.NoError(t, err)
	}
}

func seedSchedulerAdminUser(t *testing.T, st store.Store) (*store.User, *principal.AuthenticatedUser) {
	t.Helper()
	id := hubtestutil.TID("sched-admin-" + t.Name())
	email := "sched-admin-" + hubtestutil.TIDSlugSafe(t.Name()) + "@test.com"
	hubtestutil.CreateTestUserWithRole(t, st, id, email, store.UserRoleAdmin, store.SystemRoleSuperAdmin)
	ensureSchedulerHubMember(t, st, id)
	u, err := st.GetUser(context.Background(), id)
	require.NoError(t, err)
	return u, userIdentityFor(u)
}

func seedSchedulerProject(t testing.TB, st store.Store, id, name, slug, ownerID string) *store.Project {
	t.Helper()
	ctx := context.Background()
	now := time.Now().UTC()
	p := &store.Project{
		ID:        id,
		Name:      name,
		Slug:      slug,
		OwnerID:   ownerID,
		CreatedBy: ownerID,
		Created:   now,
		Updated:   now,
	}
	require.NoError(t, st.CreateProject(ctx, p))
	g := &store.Group{
		ID:        api.NewUUID(),
		Name:      "Project " + name + " Members",
		Slug:      "project:" + slug + ":members",
		GroupType: store.GroupTypeExplicit,
		ProjectID: p.ID,
	}
	require.NoError(t, st.CreateGroup(ctx, g))
	require.NoError(t, st.AddGroupMember(ctx, &store.GroupMember{
		GroupID:    g.ID,
		MemberType: store.GroupMemberTypeUser,
		MemberID:   ownerID,
		Role:       store.GroupMemberRoleOwner,
	}))
	ownerRD, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: ownerRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      ownerID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          p.ID,
		CreatedBy:        ownerID,
	})
	require.NoError(t, err)
	return p
}

func bindProjectOwnerRole(t testing.TB, st store.Store, projectID, userID string) {
	t.Helper()
	ctx := context.Background()
	ownerRD, err := st.GetRoleDefinitionByName(ctx, store.ProjectRoleOwner, store.RoleScopeProject)
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: ownerRD.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      userID,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		CreatedBy:        userID,
	})
	require.NoError(t, err)
}

func setupNonAdminUserWithPerms(t testing.TB, st store.Store, perms []string) *principal.AuthenticatedUser {
	t.Helper()
	ctx := context.Background()
	id := hubtestutil.TID("sched-user-" + api.NewUUID())
	email := "sched-user-" + id[:8] + "@test.com"
	u := &store.User{
		ID:          id,
		Email:       email,
		DisplayName: "Sched User",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now().UTC(),
	}
	require.NoError(t, st.CreateUser(ctx, u))
	ensureSchedulerHubMember(t, st, u.ID)
	rd, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		ID:          api.NewUUID(),
		Name:        "sched-custom-" + api.NewUUID()[:8],
		ScopeType:   store.RoleScopeSystem,
		Permissions: perms,
	})
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: rd.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      u.ID,
		ScopeType:        store.RoleScopeSystem,
		CreatedBy:        "test-setup",
	})
	require.NoError(t, err)
	return userIdentityFor(u)
}

type scheduledEventFixture struct {
	deps      *fakeDeps
	svc       Service
	store     store.Store
	admin     *principal.AuthenticatedUser
	projectID string
	agent     *store.Agent
}

func setupScheduledEventTest(t *testing.T) *scheduledEventFixture {
	t.Helper()
	deps := newTestDeps(t)
	svc := New(deps)
	st := deps.Store()
	adminUser, adminIdent := seedSchedulerAdminUser(t, st)
	projectID := hubtestutil.TID("project-sched-test")
	seedSchedulerProject(t, st, projectID, "Scheduler Test Project", "sched-test-project", adminUser.ID)

	agent := &store.Agent{
		ID:        hubtestutil.TID("sched-test-target-agent"),
		Slug:      "test-agent",
		Name:      "test-agent",
		ProjectID: projectID,
		Phase:     "running",
		OwnerID:   adminUser.ID,
		CreatedBy: adminUser.ID,
		Ancestry:  []string{adminUser.ID},
		Runtime:   "docker",
	}
	require.NoError(t, st.CreateAgent(context.Background(), agent))

	return &scheduledEventFixture{
		deps:      deps,
		svc:       svc,
		store:     st,
		admin:     adminIdent,
		projectID: projectID,
		agent:     agent,
	}
}

type execAuthoringTestFixture struct {
	deps    *fakeDeps
	svc     Service
	store   store.Store
	proj    *store.Project
	owner   *store.User
	sibling *store.Agent
}

func setupExecAuthoringFixture(t *testing.T) *execAuthoringTestFixture {
	t.Helper()
	ctx := context.Background()
	deps := newTestDeps(t)
	deps.execSchedulesEnabled = true
	svc := New(deps)
	st := deps.Store()

	owner := &store.User{
		ID:          hubtestutil.TID("exec-author-owner"),
		Email:       "exec-author-owner@test.com",
		DisplayName: "Exec Owner",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now().UTC(),
	}
	require.NoError(t, st.CreateUser(ctx, owner))
	ensureSchedulerHubMember(t, st, owner.ID)

	proj := seedSchedulerProject(t, st, hubtestutil.TID("exec-author-proj"), "Exec Author Project", "exec-author-proj", owner.ID)
	sibling := &store.Agent{
		ID:        hubtestutil.TID("exec-author-sibling"),
		Slug:      "sibling-agent",
		Name:      "sibling-agent",
		ProjectID: proj.ID,
		Phase:     "running",
		OwnerID:   owner.ID,
		CreatedBy: owner.ID,
		Ancestry:  []string{owner.ID},
		Runtime:   "docker",
	}
	require.NoError(t, st.CreateAgent(ctx, sibling))

	return &execAuthoringTestFixture{
		deps:    deps,
		svc:     svc,
		store:   st,
		proj:    proj,
		owner:   owner,
		sibling: sibling,
	}
}

type scheduleTestFixture struct {
	deps        *fakeDeps
	svc         Service
	store       store.Store
	engine      *fakeSchedulerEngine
	admin       *principal.AuthenticatedUser
	projectID   string
	authorAgent *store.Agent
	workerAgent *store.Agent
}

func setupScheduleTest(t *testing.T, opts ...hubtest.Option) *scheduleTestFixture {
	t.Helper()
	ctx := context.Background()
	deps := newTestDeps(t, opts...)
	svc := New(deps)
	st := deps.Store()
	adminUser, adminIdent := seedSchedulerAdminUser(t, st)
	projectID := hubtestutil.TID("project-sched-" + t.Name())
	seedSchedulerProject(t, st, projectID, "Schedule Test Project", "sched-proj-"+hubtestutil.TIDSlugSafe(t.Name()), adminUser.ID)

	authorAgent := &store.Agent{
		ID:          hubtestutil.TID("sched-author-agent-" + t.Name()),
		Slug:        testScheduleAuthorAgentSlug,
		Name:        "Schedule Author Agent",
		ProjectID:   projectID,
		Phase:       "running",
		OwnerID:     adminUser.ID,
		CreatedBy:   adminUser.ID,
		Ancestry:    []string{adminUser.ID},
		Runtime:     "docker",
		MessageMode: store.MessageModeProject,
	}
	require.NoError(t, st.CreateAgent(ctx, authorAgent))

	workerAgent := &store.Agent{
		ID:          hubtestutil.TID("sched-worker-agent-" + t.Name()),
		Slug:        "worker",
		Name:        "Worker Agent",
		ProjectID:   projectID,
		Phase:       "running",
		OwnerID:     adminUser.ID,
		CreatedBy:   adminUser.ID,
		Ancestry:    []string{adminUser.ID},
		Runtime:     "docker",
		MessageMode: store.MessageModeProject,
	}
	require.NoError(t, st.CreateAgent(ctx, workerAgent))

	eng, _ := deps.engine.(*fakeSchedulerEngine)
	return &scheduleTestFixture{
		deps:        deps,
		svc:         svc,
		store:       st,
		engine:      eng,
		admin:       adminIdent,
		projectID:   projectID,
		authorAgent: authorAgent,
		workerAgent: workerAgent,
	}
}

func (f *scheduleTestFixture) authorAgentIdentity(scopes ...principal.AgentTokenScope) *fakeAgentIdentity {
	return &fakeAgentIdentity{
		id:           f.authorAgent.ID,
		projectID:    f.projectID,
		scopes:       scopes,
		ancestry:     f.authorAgent.Ancestry,
		originUserID: f.authorAgent.OwnerID,
	}
}

func (f *scheduleTestFixture) doSchedule(t testing.TB, as principal.Identity, method, schedulePath string, body any) *httptest.ResponseRecorder {
	t.Helper()
	target := "/api/v1/projects/" + f.projectID + "/schedules"
	if schedulePath != "" {
		target += "/" + schedulePath
	}
	return doSchedulerRequest(t, f.deps, f.svc, as, method, target, body)
}

func (f *scheduleTestFixture) doEvent(t testing.TB, as principal.Identity, method, eventPath string, body any) *httptest.ResponseRecorder {
	t.Helper()
	target := "/api/v1/projects/" + f.projectID + "/scheduled-events"
	if eventPath != "" {
		target += "/" + eventPath
	}
	return doSchedulerRequest(t, f.deps, f.svc, as, method, target, body)
}

func setupScopedDispatchAgentOwner(t testing.TB, st store.Store, projectID, id string) *principal.AuthenticatedUser {
	t.Helper()
	ctx := context.Background()
	u := &store.User{
		ID:          id,
		Email:       id + "@test.com",
		DisplayName: "Scoped Owner",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now().UTC(),
	}
	require.NoError(t, st.CreateUser(ctx, u))
	ensureSchedulerHubMember(t, st, id)
	bindProjectOwnerRole(t, st, projectID, id)
	return userIdentityFor(u)
}

func scheduleOnlyUser(t testing.TB, st store.Store, projectID, id string) *principal.AuthenticatedUser {
	t.Helper()
	ctx := context.Background()
	u := &store.User{
		ID:          id,
		Email:       id + "@test.com",
		DisplayName: "Outsider",
		Role:        store.UserRoleMember,
		Status:      "active",
		Created:     time.Now().UTC(),
	}
	require.NoError(t, st.CreateUser(ctx, u))
	rd, err := st.CreateRoleDefinition(ctx, &store.RoleDefinition{
		ID:          api.NewUUID(),
		Name:        id + "-schedules",
		Description: "scheduled events only",
		ScopeType:   store.RoleScopeProject,
		Permissions: []string{"scheduled_event.list", "scheduled_event.read", "scheduled_event.update"},
	})
	require.NoError(t, err)
	_, err = st.CreateRoleBinding(ctx, &store.RoleBinding{
		RoleDefinitionID: rd.ID,
		PrincipalType:    store.RoleBindingPrincipalUser,
		PrincipalID:      id,
		ScopeType:        store.RoleScopeProject,
		ScopeID:          projectID,
		CreatedBy:        "test",
	})
	require.NoError(t, err)
	return userIdentityFor(u)
}

type scheduleRevision struct {
	Attribution store.InitiatorAttribution
	Ceiling     store.EffectCeiling
}

func loadScheduleRevision(t testing.TB, st store.Store, id string) scheduleRevision {
	t.Helper()
	sc, err := st.GetSchedule(context.Background(), id)
	require.NoError(t, err)
	return scheduleRevision{Attribution: sc.InitiatorAttribution, Ceiling: sc.AuthorityCeiling}
}

func createOwnerSchedule(t testing.TB, f *scheduleTestFixture, owner principal.Identity, name, eventType string) string {
	t.Helper()
	req := CreateScheduleRequest{Name: name, CronExpr: "0 * * * *", EventType: eventType, AgentName: "worker"}
	if eventType == "message" {
		req.AgentName = testScheduleAuthorAgentSlug
		req.Message = "ping"
	}
	rec := f.doSchedule(t, owner, http.MethodPost, "", req)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var created store.Schedule
	require.NoError(t, json.NewDecoder(rec.Body).Decode(&created))
	return created.ID
}

func pauseSchedule(t testing.TB, f *scheduleTestFixture, owner principal.Identity, id string) {
	t.Helper()
	rec := f.doSchedule(t, owner, http.MethodPost, id+"/pause", nil)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
}

func holdScheduleFor(t testing.TB, st store.Store, id string, identity principal.Identity) {
	t.Helper()
	if identity.Type() != "agent" {
		return
	}
	ctx := context.Background()
	sc, err := st.GetSchedule(ctx, id)
	require.NoError(t, err)
	attr := sc.InitiatorAttribution
	attr.InitiatorPrincipalKind = store.DelegationPrincipalAgent
	attr.InitiatorPrincipalID = identity.ID()
	attr.InitiatorCredentialKind = store.InitiatorCredentialKindAgent
	attr.InitiatorCredentialID = ""
	attr.InitiatorCredentialSnapshot = ""
	attr.AttributionVersion = 1
	require.NoError(t, st.UpdateSchedule(ctx, sc, store.ScheduleFieldMask{}, sc.AuthorizationRevision, sc.AuthorizationRevision != 0, &attr))
}
