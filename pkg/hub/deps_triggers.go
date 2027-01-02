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

	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/agentrole"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/firepayload"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubdeps"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/triggerhandlers"
	"github.com/GoogleCloudPlatform/scion/pkg/ruleengine"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/triggerrule"
	"github.com/GoogleCloudPlatform/scion/pkg/triggertemplate"
)

// triggerDeps is the live view of *Server that implements triggerServiceDeps
// (ptone/scion#11464, R2-3):
//   - reads *Server fields at call time (never snapshots);
//   - never returns a typed nil inside an interface;
//   - value receiver, zero allocations;
//   - no package state or side effects;
//   - nil *Server fails closed.
type triggerDeps struct {
	s *Server
}

var (
	_ triggerServiceDeps    = triggerDeps{}
	_ triggerAuthz          = (*AuthzService)(nil)
	_ TriggerRevealer       = (*execRevealer)(nil)
	_ TriggerRevealer       = noOpTriggerRevealer{}
	_ TriggerEventPublisher = (*ChannelEventPublisher)(nil)
	_ TriggerEventPublisher = (*PostgresEventPublisher)(nil)
	_ TriggerEventPublisher = noopEventPublisher{}

	// Re-export sentinel errors from pkg/hub/triggerhandlers so staying hub
	// callers (e.g. handlers_webhook_endpoints.go) do not import
	// pkg/hub/triggerhandlers directly.
	errTriggerProjectLimitExceeded = triggerhandlers.ErrTriggerProjectLimitExceeded
	errTriggerSourceLimitExceeded  = triggerhandlers.ErrTriggerSourceLimitExceeded
)

func (d triggerDeps) Store() store.Store {
	if d.s == nil {
		return nil
	}
	return d.s.store
}

func (d triggerDeps) Authz() triggerAuthz {
	if d.s == nil || d.s.authzService == nil {
		return nil
	}
	return d.s.authzService
}

func (d triggerDeps) Callers() hubdeps.Callers {
	return baseDeps{}
}

func (d triggerDeps) Storage() storage.Storage {
	if d.s == nil {
		return nil
	}
	return d.s.GetStorage()
}

func (d triggerDeps) ExperimentEnabled(name string) bool {
	if d.s == nil {
		return false
	}
	return d.s.experimentEnabled(name)
}

func (d triggerDeps) ListOptionsFromQuery(query url.Values) store.ListOptions {
	return listOptionsFromQuery(query)
}

func (d triggerDeps) RefuseVisitor(w http.ResponseWriter, identity principal.Identity) bool {
	if d.s == nil {
		if w != nil {
			Forbidden(w)
		}
		return true
	}
	if isVisitorIdentity(identity) {
		writeVisitorRefusal(w)
		return true
	}
	return false
}

func (d triggerDeps) SourceKindPolicyEnabled(ctx context.Context, policy trigger.SourceKindPolicy) bool {
	if d.s == nil {
		return false
	}
	return d.s.sourceKindPolicyEnabled(ctx, policy)
}

func (d triggerDeps) RegisteredTriggerSourcePresetKinds() []string {
	if d.s == nil {
		return nil
	}
	return registeredTriggerSourcePresetKinds()
}

func (d triggerDeps) LookupTriggerPresetCatalog(kind string) source.Presets {
	if d.s == nil {
		return nil
	}
	if reg, ok := LookupTriggerSourceHub(kind); ok && reg.Presets != nil && reg.Presets.Catalog != nil {
		return reg.Presets.Catalog
	}
	return nil
}

func (d triggerDeps) CompileTriggerPreset(ctx context.Context, kind, projectID, presetID string, fields map[string]any) (any, *TriggerPresetCompileErrorView, bool, error) {
	if d.s == nil {
		return nil, nil, false, nil
	}
	reg, ok := LookupTriggerSourceHub(kind)
	if !ok || reg.Presets == nil || reg.Presets.Compile == nil {
		return nil, nil, false, nil
	}
	resolvedFields := fields
	if projectID != "" && reg.Presets.ResolveFields != nil {
		var cErr *TriggerPresetCompileError
		var resolveErr error
		resolvedFields, cErr, resolveErr = reg.Presets.ResolveFields(ctx, d.s, projectID, presetID, fields)
		if resolveErr != nil {
			return nil, nil, true, resolveErr
		}
		if cErr != nil {
			return nil, triggerPresetCompileErrorView(cErr), true, nil
		}
	}
	compiled, cErr := reg.Presets.Compile(presetID, resolvedFields)
	if cErr != nil {
		return nil, triggerPresetCompileErrorView(cErr), true, nil
	}
	return compiled, nil, true, nil
}

func (d triggerDeps) AuthorizeTriggerAccess(w http.ResponseWriter, r *http.Request, projectID string, action authzkernel.Action) bool {
	if d.s == nil {
		return false
	}
	return d.s.authorizeTriggerAccess(w, r, projectID, action)
}

func (d triggerDeps) TriggerAccessDecision(ctx context.Context, projectID string, action authzkernel.Action, tr *store.Trigger) bool {
	if d.s == nil {
		return false
	}
	var row *triggerRow
	if tr != nil {
		r := triggerRow{attribution: tr.InitiatorAttribution}
		row = &r
	}
	return d.s.triggerAccessDecision(ctx, projectID, action, row).allowed
}

func (d triggerDeps) AuthorizeTriggerEventAccess(w http.ResponseWriter, r *http.Request, projectID string, action authzkernel.Action) bool {
	if d.s == nil {
		return false
	}
	return d.s.authorizeTriggerEventAccess(w, r, projectID, action)
}

func (d triggerDeps) AuthorizeTriggerEventRow(w http.ResponseWriter, r *http.Request, projectID string, action authzkernel.Action, ev *store.TriggerEvent) bool {
	if d.s == nil {
		return false
	}
	return d.s.authorizeTriggerEventRow(w, r, projectID, action, ev)
}

func (d triggerDeps) TriggerEventAccessDecision(ctx context.Context, projectID string, action authzkernel.Action, ev *store.TriggerEvent) bool {
	if d.s == nil {
		return false
	}
	return d.s.triggerEventAccessDecision(ctx, projectID, action, ev).allowed
}

func (d triggerDeps) WebhookEndpointAccessDecision(ctx context.Context, projectID string, action authzkernel.Action, ep *store.WebhookEndpoint) bool {
	if d.s == nil {
		return false
	}
	return d.s.webhookEndpointAccessDecision(ctx, projectID, action, ep).allowed
}

func (d triggerDeps) AuthorizeWebhookEndpointRow(w http.ResponseWriter, r *http.Request, projectID string, action authzkernel.Action, ep *store.WebhookEndpoint) bool {
	if d.s == nil {
		return false
	}
	return d.s.authorizeWebhookEndpointRow(w, r, projectID, action, ep)
}

func (d triggerDeps) SendWebhookTest(ctx context.Context, req trigger.TestSendRequest) (trigger.DeliverResult, *trigger.DeliverError) {
	if d.s == nil || d.s.webhookIngress == nil {
		return trigger.DeliverResult{}, &trigger.DeliverError{
			Status:  http.StatusServiceUnavailable,
			Code:    ErrCodeUnavailable,
			Message: "webhook ingress is not available",
		}
	}
	return d.s.webhookIngress.SendTest(ctx, req)
}

func (d triggerDeps) NewTriggerRevealer(ctx context.Context) TriggerRevealer {
	if d.s == nil || d.s.store == nil {
		return noOpTriggerRevealer{}
	}
	return d.s.newExecRevealer(ctx)
}

func (d triggerDeps) Logger() *slog.Logger {
	if d.s == nil || d.s.agentLifecycleLog == nil {
		return slog.Default()
	}
	return d.s.agentLifecycleLog
}

func (d triggerDeps) ScheduledInitiator(attr store.InitiatorAttribution) firepayload.ScheduledInitiator {
	if d.s == nil {
		return firepayload.ScheduledInitiator{
			CredentialKind: store.InitiatorCredentialKindLegacyUnknown,
			LegacyUnknown:  true,
		}
	}
	return d.s.scheduledInitiator(attr)
}

func (d triggerDeps) TriggerRules() *triggerrule.Rules {
	if d.s == nil {
		return nil
	}
	return d.s.TriggerRules()
}

func (d triggerDeps) RuleEngine() *ruleengine.Engine {
	if d.s == nil {
		return nil
	}
	return d.s.rules
}

func (d triggerDeps) RuleProposalsEnabled() bool {
	if d.s == nil {
		return false
	}
	return d.s.ruleProposalsEnabled()
}

func (d triggerDeps) AgentHoldsDirectRuleAuthoring(ctx context.Context, projectID, opPerm string) bool {
	if d.s == nil {
		return false
	}
	return d.s.agentHoldsDirectRuleAuthoring(ctx, projectID, opPerm)
}

func (d triggerDeps) ReattributeInitiator(ctx context.Context, prev store.InitiatorAttribution) store.InitiatorAttribution {
	if d.s == nil {
		return store.InitiatorAttribution{}
	}
	return reattributeInitiator(ctx, prev)
}

func (d triggerDeps) AgentAuthoringFlip(w http.ResponseWriter, r *http.Request, req AgentAuthoringFlipRequest) AgentAuthoringFlipOutcome {
	if d.s == nil || r == nil {
		if w != nil {
			writeError(w, http.StatusServiceUnavailable, ErrCodeUnavailable, "Trigger service unavailable", nil)
		}
		return AgentAuthoringFlipHandled
	}
	out := d.s.agentAuthoringFlip(w, r, req.ProjectID, agentAuthoringFlipRequest{
		Verb:               req.Verb,
		Target:             req.Target,
		RawPayload:         req.RawPayload,
		MatchRules:         req.MatchRules,
		ActionSpecs:        req.ActionSpecs,
		Notify:             req.Notify,
		CreateReq:          req.CreateReq,
		UpdateReq:          req.UpdateReq,
		EnableTarget:       req.EnableTarget,
		RequireCreateCheck: req.RequireCreateCheck,
		DeferredDirectAuth: req.DeferredDirectAuth,
		RefuseIfNotDirect:  req.RefuseIfNotDirect,
		RefuseField:        req.RefuseField,
		RefuseMessage:      req.RefuseMessage,
	})
	if out == agentAuthoringFlipDirect {
		return AgentAuthoringFlipContinue
	}
	return AgentAuthoringFlipHandled
}

// --- P2b: render, simulate, GitHub trigger settings ---

var (
	errTriggerSimulateServerNil     = errors.New("trigger recorded authority checker unavailable")
	errTriggerEnrichmentServerNil   = errors.New("github enrichment: hub unavailable")
	errTriggerLiveAgentsStoreNil    = errors.New("trigger store unavailable")
	errTriggerAuthorizeSourceFailed = errors.New("trigger source authorizer unavailable")
)

func (d triggerDeps) AuthorizeTriggerRow(w http.ResponseWriter, r *http.Request, projectID string, action authzkernel.Action, tr *store.Trigger) bool {
	if d.s == nil {
		return false
	}
	return d.s.authorizeTriggerRow(w, r, projectID, action, triggerRowOf(tr))
}

func (d triggerDeps) AuthorizeTriggerTargetRead(w http.ResponseWriter, r *http.Request, projectID string, tr *store.Trigger) bool {
	if d.s == nil {
		return false
	}
	return d.s.authorizeTriggerTargetRead(w, r, projectID, tr)
}

func (d triggerDeps) TriggerTargetReadDecision(ctx context.Context, projectID string, tr *store.Trigger) bool {
	if d.s == nil {
		return false
	}
	return d.s.triggerTargetReadDecision(ctx, projectID, tr).allowed
}

func (d triggerDeps) BuildDispatchTemplateVars(req hubfire.FireRequest, projectName, sourceName, signatureMode string) triggertemplate.Vars {
	if d.s == nil {
		return nil
	}
	return buildDispatchTemplateVars(req, &dispatchAgentAuthorized{
		projectName:   projectName,
		sourceName:    sourceName,
		signatureMode: signatureMode,
	})
}

func (d triggerDeps) BuildDispatchFrameContext(sourceKind, sourceName, signatureMode, eventID string, githubAccessUnavailable bool) triggertemplate.FrameContext {
	if d.s == nil {
		return triggertemplate.FrameContext{}
	}
	return buildDispatchFrameContext(sourceKind, sourceName, signatureMode, eventID, githubAccessUnavailable)
}

func (d triggerDeps) BuildGitHubCommentTemplateVars(ev *hubfire.FireEvent, project *store.Project) triggertemplate.Vars {
	if d.s == nil {
		return nil
	}
	return buildGitHubCommentTemplateVars(ev, project)
}

func (d triggerDeps) ResolveEffectiveDispatchGitHubToken(stored, sourceKind string) string {
	if d.s == nil {
		return noOpTriggerRevealer{}.ResolveEffectiveDispatchGitHubToken(stored, sourceKind)
	}
	return resolveEffectiveDispatchGitHubToken(stored, sourceKind)
}

func (d triggerDeps) ResolveEffectiveDispatchRole(project *store.Project, payload DispatchAgentEventPayload, effectiveGitHubToken string) (effective, stored, source string) {
	if d.s == nil {
		if payload.NoAuth {
			return string(agentrole.AgentRoleNone), string(agentrole.AgentRoleNone), firepayload.AgentRoleSourceExplicit
		}
		return "", payload.AgentRole, ""
	}
	if payload.NoAuth {
		return string(AgentRoleNone), string(AgentRoleNone), firepayload.AgentRoleSourceExplicit
	}
	if payload.AgentRole != "" {
		src := payload.AgentRoleSource
		if src == "" {
			src = firepayload.AgentRoleSourceExplicit
		}
		if src == firepayload.AgentRoleSourceInstallationDefault || src == firepayload.AgentRoleSourceLadder {
			return string(minRole(AgentRole(payload.AgentRole), d.s.effectiveMaxAgentRole(project))), payload.AgentRole, src
		}
		return payload.AgentRole, payload.AgentRole, src
	}
	if effectiveGitHubToken == firepayload.DispatchAgentGitHubTokenInstallation {
		return string(minRole(d.s.projectDefaultInstallationAgentRole(project), d.s.effectiveMaxAgentRole(project))), "", firepayload.AgentRoleSourceInstallationDefault
	}
	return string(minRole(d.s.projectDefaultAgentRole(project), d.s.effectiveMaxAgentRole(project))), "", firepayload.AgentRoleSourceLadder
}

func (d triggerDeps) HasProjectGitHubMintInstallation(project *store.Project) bool {
	if d.s == nil {
		return false
	}
	return d.s.hasProjectGitHubMintInstallation(project)
}

func (d triggerDeps) SetTriggerSimulateAuditSink(sink trigger.SimulateAuditSink) {
	if d.s == nil {
		return
	}
	d.s.triggers.mu.Lock()
	d.s.triggers.simulateAudit = sink
	d.s.triggers.mu.Unlock()
}

func (d triggerDeps) TriggerSimulateAudit() trigger.SimulateAuditSink {
	if d.s != nil {
		d.s.triggers.mu.Lock()
		sink := d.s.triggers.simulateAudit
		if sink == nil {
			sink = trigger.NewSlogAuditSink(trigger.SlogAuditConfig{})
			d.s.triggers.simulateAudit = sink
		}
		d.s.triggers.mu.Unlock()
		return sink
	}
	return trigger.NewSlogAuditSink(trigger.SlogAuditConfig{})
}

func (d triggerDeps) SetTriggerSimulateRateWindow(dur time.Duration) {
	if d.s == nil {
		return
	}
	d.s.triggers.mu.Lock()
	d.s.triggers.simulateRateWindow = dur
	d.s.triggers.simulateLastAt = nil
	d.s.triggers.mu.Unlock()
}

const (
	maxTriggerSimulateRateEntries       = 1000
	maxTriggerSimulatePerProjectPerWin  = 10
	triggerSimulateSlotPrefix           = "s\x00"
	triggerSimulateProjectCeilingPrefix = "c\x00"
)

func (d triggerDeps) AllowTriggerSimulate(projectID, principalID string) bool {
	if d.s == nil {
		return false
	}
	if projectID == "" {
		return true
	}
	d.s.triggers.mu.Lock()
	defer d.s.triggers.mu.Unlock()

	win := d.s.triggers.simulateRateWindow
	if win < 0 {
		return true
	}
	if win == 0 {
		win = defaultTriggerSimulateRateWindow
	}
	now := time.Now()
	if d.s.triggers.simulateLastAt == nil {
		d.s.triggers.simulateLastAt = make(map[string]triggerSimulateRateEntry)
	}

	slotKey := triggerSimulateSlotPrefix + projectID
	if principalID != "" {
		slotKey = triggerSimulateSlotPrefix + projectID + "\x00" + principalID
	}
	ceilingKey := triggerSimulateProjectCeilingPrefix + projectID

	slot, slotExists := d.s.triggers.simulateLastAt[slotKey]
	if slotExists && now.Sub(slot.windowStart) < win {
		return false
	}
	ceiling, ceilingExists := d.s.triggers.simulateLastAt[ceilingKey]
	ceilingActive := ceilingExists && now.Sub(ceiling.windowStart) < win
	if ceilingActive && ceiling.count >= maxTriggerSimulatePerProjectPerWin {
		return false
	}

	needed := 0
	if !slotExists {
		needed++
	}
	if !ceilingExists {
		needed++
	}
	if needed > 0 && len(d.s.triggers.simulateLastAt)+needed > maxTriggerSimulateRateEntries {
		for k, e := range d.s.triggers.simulateLastAt {
			if now.Sub(e.windowStart) >= win {
				delete(d.s.triggers.simulateLastAt, k)
			}
		}
		_, slotExists = d.s.triggers.simulateLastAt[slotKey]
		ceiling, ceilingExists = d.s.triggers.simulateLastAt[ceilingKey]
		ceilingActive = ceilingExists && now.Sub(ceiling.windowStart) < win
		needed = 0
		if !slotExists {
			needed++
		}
		if !ceilingExists {
			needed++
		}
		if len(d.s.triggers.simulateLastAt)+needed > maxTriggerSimulateRateEntries {
			return false
		}
	}

	d.s.triggers.simulateLastAt[slotKey] = triggerSimulateRateEntry{windowStart: now}
	if ceilingActive {
		ceiling.count++
		d.s.triggers.simulateLastAt[ceilingKey] = ceiling
	} else {
		d.s.triggers.simulateLastAt[ceilingKey] = triggerSimulateRateEntry{
			windowStart: now,
			count:       1,
		}
	}
	return true
}

const triggerSimulateSyntheticPrefix = "sim_synth:"

// AllowTriggerSimulateSynthetic enforces the dedicated per-project synthetic
// simulate cap (1 request per 250ms per project replica) inside the same
// bounded simulateLastAt map as AllowTriggerSimulate (shared entry cap, sweep,
// and fail-closed semantics; R3').
func (d triggerDeps) AllowTriggerSimulateSynthetic(projectID, principalID string) bool {
	if d.s == nil {
		return false
	}
	d.s.triggers.mu.Lock()
	defer d.s.triggers.mu.Unlock()

	win := d.s.triggers.simulateRateWindow
	if win < 0 {
		return true
	}
	if win == 0 {
		win = defaultTriggerSimulateRateWindow
	}
	now := time.Now()
	if d.s.triggers.simulateLastAt == nil {
		d.s.triggers.simulateLastAt = make(map[string]triggerSimulateRateEntry)
	}

	synthKey := triggerSimulateSyntheticPrefix + projectID
	slotKey := triggerSimulateSlotPrefix + projectID
	if principalID != "" {
		slotKey = triggerSimulateSlotPrefix + projectID + "\x00" + principalID
	}
	ceilingKey := triggerSimulateProjectCeilingPrefix + projectID

	if synth, ok := d.s.triggers.simulateLastAt[synthKey]; ok && now.Sub(synth.windowStart) < win {
		return false
	}
	if slot, ok := d.s.triggers.simulateLastAt[slotKey]; ok && now.Sub(slot.windowStart) < win {
		return false
	}
	ceiling, ceilingExists := d.s.triggers.simulateLastAt[ceilingKey]
	ceilingActive := ceilingExists && now.Sub(ceiling.windowStart) < win
	if ceilingActive && ceiling.count >= maxTriggerSimulatePerProjectPerWin {
		return false
	}

	countNeeded := func() int {
		n := 0
		if _, ok := d.s.triggers.simulateLastAt[synthKey]; !ok {
			n++
		}
		if _, ok := d.s.triggers.simulateLastAt[slotKey]; !ok {
			n++
		}
		if _, ok := d.s.triggers.simulateLastAt[ceilingKey]; !ok {
			n++
		}
		return n
	}

	if needed := countNeeded(); needed > 0 && len(d.s.triggers.simulateLastAt)+needed > maxTriggerSimulateRateEntries {
		for k, e := range d.s.triggers.simulateLastAt {
			if now.Sub(e.windowStart) >= win {
				delete(d.s.triggers.simulateLastAt, k)
			}
		}
		ceiling, ceilingExists = d.s.triggers.simulateLastAt[ceilingKey]
		ceilingActive = ceilingExists && now.Sub(ceiling.windowStart) < win
		if len(d.s.triggers.simulateLastAt)+countNeeded() > maxTriggerSimulateRateEntries {
			return false
		}
	}

	d.s.triggers.simulateLastAt[synthKey] = triggerSimulateRateEntry{windowStart: now}
	d.s.triggers.simulateLastAt[slotKey] = triggerSimulateRateEntry{windowStart: now}
	if ceilingActive {
		ceiling.count++
		d.s.triggers.simulateLastAt[ceilingKey] = ceiling
	} else {
		d.s.triggers.simulateLastAt[ceilingKey] = triggerSimulateRateEntry{
			windowStart: now,
			count:       1,
		}
	}
	return true
}

func (d triggerDeps) SynthesizeTriggerSourceEvent(
	ctx context.Context,
	roStore store.Store,
	projectID, sourceKind, sourceID string,
	sample source.Sample,
) (*hubfire.FireEvent, *triggerhandlers.TriggerSimulateErrorView, bool, error) {
	if d.s == nil {
		return nil, nil, false, nil
	}
	reg, ok := LookupTriggerSourceHub(sourceKind)
	if !ok || reg.Tester == nil {
		return nil, nil, false, nil
	}
	inst, simErr, infraErr := reg.Tester.ResolveInstance(ctx, d.s, roStore, projectID, sourceID)
	if infraErr != nil {
		return nil, nil, true, infraErr
	}
	if simErr != nil {
		return nil, triggerSimulateErrorView(simErr), true, nil
	}
	ev, err := reg.Tester.Tester.Synthesize(ctx, inst, sample)
	if err != nil {
		if ctx.Err() != nil && (errors.Is(err, context.Canceled) || errors.Is(err, context.DeadlineExceeded)) {
			return nil, nil, true, err
		}
		mapped := reg.Tester.MapError(err)
		return nil, triggerSimulateErrorView(mapped), true, nil
	}
	return ev, nil, true, nil
}

func triggerSimulateErrorView(e *TriggerSourceSimulateError) *triggerhandlers.TriggerSimulateErrorView {
	if e == nil {
		return &triggerhandlers.TriggerSimulateErrorView{
			Status:  http.StatusBadRequest,
			Code:    ErrCodeValidationError,
			Message: "failed to synthesize trigger event",
		}
	}
	return &triggerhandlers.TriggerSimulateErrorView{
		Status:  e.Status,
		Code:    e.Code,
		Message: e.Message,
		Field:   e.Field,
	}
}

func (d triggerDeps) TriggerPreFireRefuser() trigger.PreFireRefuser {
	if d.s == nil {
		return nil
	}
	return serverTriggerCore{srv: d.s}
}

func (d triggerDeps) AuthorizeEventSource(ctx context.Context, ev *store.TriggerEvent) (bool, error) {
	if d.s == nil {
		return false, errTriggerAuthorizeSourceFailed
	}
	return (serverTriggerCore{srv: d.s}).AuthorizeEventSource(ctx, ev)
}

func (d triggerDeps) NeedsTriggerEventEnrichment(ev *hubfire.FireEvent) bool {
	if d.s == nil {
		return false
	}
	return (serverTriggerCore{srv: d.s}).NeedsEnrichment(ev)
}

func (d triggerDeps) EnrichTriggerEvent(ctx context.Context, ev *hubfire.FireEvent) (map[string]string, map[string][]string, error) {
	if d.s == nil {
		return nil, nil, errTriggerEnrichmentServerNil
	}
	return (serverTriggerCore{srv: d.s}).Enrich(ctx, ev)
}

func (d triggerDeps) CheckTriggerRecordedAuthority(ctx context.Context, tr *store.Trigger) (string, error) {
	if d.s == nil {
		return "", errTriggerSimulateServerNil
	}
	return (serverTriggerCore{srv: d.s}).CheckRecordedAuthority(ctx, tr)
}

func (d triggerDeps) PreviewFireAction(ctx context.Context, req hubfire.FireRequest) FireActionPreview {
	if d.s == nil {
		return FireActionPreview{
			Validate: "failed",
			Note:     "server not configured",
		}
	}
	return FireActionPreview(d.s.previewFireAction(ctx, req))
}

func (d triggerDeps) CountLiveAgentsMatching(ctx context.Context, filter store.AgentFilter) (int, error) {
	if d.s == nil || d.s.store == nil {
		return 0, errTriggerLiveAgentsStoreNil
	}
	return d.s.countLiveAgentsMatching(ctx, filter)
}

func (d triggerDeps) Now() time.Time {
	return timeNow()
}

func (d triggerDeps) Authorize(w http.ResponseWriter, r *http.Request, resource authzkernel.Resource, action authzkernel.Action) bool {
	if d.s == nil {
		return false
	}
	return d.s.authorize(w, r, resource, action)
}

func (d triggerDeps) AuditActorPrincipal(ctx context.Context) (kind, id string) {
	if d.s == nil {
		return "", ""
	}
	actor := auditActorFromContext(ctx)
	return actor.PrincipalKind, actor.PrincipalID
}

func (d triggerDeps) ApplyAuditActor(ctx context.Context, rec *store.MutationAuditRecord) {
	if d.s == nil || rec == nil {
		return
	}
	auditActorFromContext(ctx).ApplyActor(rec)
}

func (d triggerDeps) Events() TriggerEventPublisher {
	if d.s == nil || d.s.events == nil {
		return nil
	}
	switch ep := d.s.events.(type) {
	case *ChannelEventPublisher:
		if ep == nil {
			return nil
		}
	case *PostgresEventPublisher:
		if ep == nil {
			return nil
		}
	}
	return d.s.events
}

func (d triggerDeps) GitHubTriggersProjectReadiness(ctx context.Context) firepayload.GitHubTriggersProjectReadiness {
	if d.s == nil {
		return firepayload.GitHubTriggersProjectReadiness{}
	}
	return d.s.GitHubTriggersProjectReadiness(ctx)
}

func (d triggerDeps) GitHubOwnerRepo(remote string) string {
	if d.s == nil {
		return ""
	}
	return d.s.githubOwnerRepo(remote)
}

func (d triggerDeps) IsGitHubTriggerCandidate(installationID int64, proj *store.Project, repo string) bool {
	if d.s == nil {
		return false
	}
	return d.s.IsGitHubTriggerCandidate(installationID, proj, repo)
}

func (d triggerDeps) ApplyGitHubPrimaryRouting(candidates []store.Project, routing map[string]store.GitHubTriggerRoute, repo string) (selected []store.Project, bypassed []string, status string, isOK bool) {
	if d.s == nil {
		return nil, nil, "", false
	}
	selected, bypassed, status = ApplyPrimaryRouting(candidates, routing, repo)
	return selected, bypassed, status, status == GitHubTriggerRoutingStatusOK
}

// --- P2d: core trigger authoring CRUD (handlers_triggers.go) ---

var (
	errTriggerExecCapsServerNil = errors.New("trigger exec cap checker unavailable")
)

func (d triggerDeps) AuthorizeTriggerEditRow(w http.ResponseWriter, r *http.Request, projectID string, action authzkernel.Action, tr *store.Trigger) bool {
	if d.s == nil {
		return false
	}
	return d.s.authorizeTriggerRow(w, r, projectID, action, triggerEditRowOf(tr))
}

func (d triggerDeps) IsRuleProposalAgentCaller(ctx context.Context) bool {
	if d.s == nil {
		return false
	}
	return isRuleProposalAgentCaller(ctx)
}

func (d triggerDeps) CheckAgentAuthoringFloor(w http.ResponseWriter, r *http.Request) bool {
	if d.s == nil {
		return false
	}
	return checkAgentAuthoringFloor(w, r)
}

func (d triggerDeps) AuthorizeDeferredAuthoringCredential(w http.ResponseWriter, r *http.Request) bool {
	if d.s == nil {
		return false
	}
	return authorizeDeferredAuthoringCredential(w, r)
}

func (d triggerDeps) ReadRawTriggerRequestJSON(w http.ResponseWriter, r *http.Request, v any) ([]byte, bool) {
	if d.s == nil {
		return nil, false
	}
	return readRawTriggerRequestJSON(w, r, v)
}

func (d triggerDeps) TriggerRevisionAuthorityCeiling(w http.ResponseWriter, r *http.Request, projectID string, action authzkernel.Action) (store.EffectCeiling, store.AuthorityProvenance, bool) {
	if d.s == nil {
		return store.EffectCeiling{}, store.AuthorityProvenance{}, false
	}
	return d.s.triggerRevisionAuthorityCeiling(w, r, projectID, action)
}

func (d triggerDeps) ResolveTriggerWebhookSource(w http.ResponseWriter, r *http.Request, projectID, idOrName string) (*store.WebhookEndpoint, bool) {
	if d.s == nil {
		return nil, false
	}
	return d.s.resolveTriggerWebhookSource(w, r, projectID, idOrName)
}

func (d triggerDeps) AuthorizeTriggerNotifyAuthoring(w http.ResponseWriter, r *http.Request, projectID, sourceKind string, spec *TriggerNotifySpec) (*store.TriggerNotifyPolicy, bool) {
	if d.s == nil {
		return nil, false
	}
	return d.s.authorizeTriggerNotifyAuthoring(w, r, projectID, sourceKind, spec)
}

func (d triggerDeps) AuthorizeStoredExecTargetForUpdate(w http.ResponseWriter, r *http.Request, projectID, prevTargetID string) (bool, bool) {
	if d.s == nil {
		return false, false
	}
	return d.s.authorizeStoredExecTargetForUpdate(w, r, projectID, prevTargetID)
}

func (d triggerDeps) PairDispatchActions(w http.ResponseWriter, prevActions []store.TriggerAction, specs []TriggerActionSpec) (map[int]TriggerDispatchActionPairing, bool) {
	if d.s == nil {
		return nil, false
	}
	pairings, pairErr := pairDispatchActions(
		dispatchInputsFromTriggerActions(prevActions),
		dispatchInputsFromTriggerActionSpecs(specs),
	)
	if pairErr != nil {
		writeError(w, pairErr.status, pairErr.code, pairErr.message, pairErr.details)
		return nil, false
	}
	out := make(map[int]TriggerDispatchActionPairing, len(pairings))
	for i, p := range pairings {
		out[i] = TriggerDispatchActionPairing{
			Mode: int(p.Mode),
			Prev: p.Prev,
		}
	}
	return out, true
}

func (d triggerDeps) AuthorizeTriggerMessageAuthoring(
	w http.ResponseWriter,
	r *http.Request,
	projectID, prevSourceKind, sourceKind string,
	ep *store.WebhookEndpoint,
	spec *TriggerActionSpec,
	ceiling store.EffectCeiling,
	prov store.AuthorityProvenance,
	prevPayload *DispatchAgentEventPayload,
	pairingMode int,
) (string, bool, string, bool) {
	if d.s == nil {
		return "", false, "", false
	}
	payload, changed, cause, ok := d.s.authorizeTriggerMessageAuthoring(
		w, r, projectID, prevSourceKind, sourceKind, ep, spec, ceiling, prov, prevPayload, dispatchActionPairingMode(pairingMode),
	)
	return payload, changed, string(cause), ok
}

func (d triggerDeps) AuthorizeTriggerDispatchAgentAuthoring(
	w http.ResponseWriter,
	r *http.Request,
	projectID, prevSourceKind, sourceKind string,
	ep *store.WebhookEndpoint,
	spec *TriggerActionSpec,
	ceiling store.EffectCeiling,
	prov store.AuthorityProvenance,
	prevPayload *DispatchAgentEventPayload,
	pairingMode int,
) (string, bool, string, bool) {
	if d.s == nil {
		return "", false, "", false
	}
	payload, changed, cause, ok := d.s.authorizeTriggerDispatchAgentAuthoring(
		w, r, projectID, prevSourceKind, sourceKind, ep, spec, ceiling, prov, prevPayload, dispatchActionPairingMode(pairingMode),
	)
	return payload, changed, string(cause), ok
}

func (d triggerDeps) AuthorizeTriggerExecAuthoring(
	w http.ResponseWriter,
	r *http.Request,
	projectID, sourceKind string,
	ep *store.WebhookEndpoint,
	subjectMode string,
	spec *TriggerActionSpec,
	ceiling store.EffectCeiling,
	prov store.AuthorityProvenance,
) (string, string, bool) {
	if d.s == nil {
		return "", "", false
	}
	return d.s.authorizeTriggerExecAuthoring(w, r, projectID, sourceKind, ep, subjectMode, spec, ceiling, prov)
}

func (d triggerDeps) AuthorizeTriggerGitHubCommentAuthoring(
	w http.ResponseWriter,
	r *http.Request,
	projectID, sourceKind string,
	matchTypes []string,
	spec *TriggerActionSpec,
) (string, bool) {
	if d.s == nil {
		return "", false
	}
	return d.s.authorizeTriggerGitHubCommentAuthoring(w, r, projectID, sourceKind, matchTypes, spec)
}

func (d triggerDeps) AuthorizeTriggerReactAuthoring(
	w http.ResponseWriter,
	r *http.Request,
	projectID, sourceKind string,
	spec *TriggerActionSpec,
) (string, bool) {
	if d.s == nil {
		return "", false
	}
	return (&reactAction{srv: d.s}).authorizeAuthoring(w, r, projectID, sourceKind, spec)
}

func (d triggerDeps) EmitTriggerAgentRoleChangeAudits(
	ctx context.Context,
	projectID, triggerID string,
	newActions []store.TriggerAction,
	records []TriggerDispatchRoleChangeRecord,
) {
	if d.s == nil || len(records) == 0 {
		return
	}
	hubRecords := make([]dispatchRoleChangeRecord, len(records))
	for i, rec := range records {
		hubRecords[i] = dispatchRoleChangeRecord{
			ActionIndex: rec.ActionIndex,
			Prev:        rec.Prev,
			Mode:        dispatchActionPairingMode(rec.Mode),
			Changed:     rec.Changed,
			Cause:       dispatchRoleChangeCause(rec.Cause),
		}
	}
	d.s.emitTriggerAgentRoleChangeAudits(ctx, projectID, triggerID, newActions, hubRecords)
}

func (d triggerDeps) ValidateTriggerSourceCreate(w http.ResponseWriter, r *http.Request, sourceKind, reqSourceID string) bool {
	if d.s == nil {
		return false
	}
	if reg, hasReg := LookupTriggerSourceHub(sourceKind); hasReg && reg.Authoring != nil && reg.Authoring.ValidateCreate != nil {
		return reg.Authoring.ValidateCreate(w, r, d.s, reqSourceID)
	}
	return true
}

func (d triggerDeps) AuthorizeTriggerSourceCreate(w http.ResponseWriter, r *http.Request, sourceKind string, project *store.Project, reqSourceID string) (string, bool) {
	if d.s == nil {
		return "", false
	}
	reg, hasReg := LookupTriggerSourceHub(sourceKind)
	if !hasReg || reg.Authoring == nil || reg.Authoring.AuthorizeCreate == nil {
		slog.ErrorContext(r.Context(), "trigger source kind missing required AuthorizeCreate hook", "source_kind", sourceKind)
		InternalError(w)
		return "", false
	}
	return reg.Authoring.AuthorizeCreate(w, r, d.s, project, reqSourceID)
}

func (d triggerDeps) ValidateAndAuthorizeTriggerSourceUpdate(w http.ResponseWriter, r *http.Request, sourceKind, projectID, oldSourceKind, reqSourceID string, matchTypesProvided bool) (string, bool) {
	if d.s == nil {
		return "", false
	}
	reg, hasReg := LookupTriggerSourceHub(sourceKind)
	if !hasReg || reg.Authoring == nil || reg.Authoring.ValidateAndAuthorizeUpdate == nil {
		slog.ErrorContext(r.Context(), "trigger source kind missing required ValidateAndAuthorizeUpdate hook", "source_kind", sourceKind)
		InternalError(w)
		return "", false
	}
	return reg.Authoring.ValidateAndAuthorizeUpdate(w, r, d.s, projectID, oldSourceKind, reqSourceID, matchTypesProvided)
}

func (d triggerDeps) ReauthorizeStoredTriggerSource(w http.ResponseWriter, r *http.Request, sourceKind, projectID string, tr *store.Trigger) bool {
	if d.s == nil {
		return false
	}
	reg, hasReg := LookupTriggerSourceHub(sourceKind)
	if !hasReg || reg.Authoring == nil || reg.Authoring.ReauthorizeStored == nil {
		slog.ErrorContext(r.Context(), "trigger source kind missing required ReauthorizeStored hook", "source_kind", sourceKind)
		InternalError(w)
		return false
	}
	return reg.Authoring.ReauthorizeStored(w, r, d.s, projectID, tr)
}

func (d triggerDeps) ValidateTriggerSourceChangeWithoutActions(w http.ResponseWriter, r *http.Request, sourceKind, oldSourceKind string, tr *store.Trigger, oldActions []store.TriggerAction) bool {
	if d.s == nil {
		return false
	}
	if reg, hasReg := LookupTriggerSourceHub(sourceKind); hasReg && reg.Authoring != nil && reg.Authoring.ValidateSourceChangeWithoutActions != nil {
		return reg.Authoring.ValidateSourceChangeWithoutActions(w, r, oldSourceKind, tr, oldActions)
	}
	return true
}

func (d triggerDeps) AuthorizeTriggerSourceResume(w http.ResponseWriter, r *http.Request, sourceKind, projectID string, tr *store.Trigger) bool {
	if d.s == nil {
		return false
	}
	reg, hasReg := LookupTriggerSourceHub(sourceKind)
	if !hasReg || reg.Authoring == nil || reg.Authoring.AuthorizeResume == nil {
		slog.ErrorContext(r.Context(), "trigger source kind missing required AuthorizeResume hook", "source_kind", sourceKind)
		InternalError(w)
		return false
	}
	return reg.Authoring.AuthorizeResume(w, r, d.s, projectID, tr)
}

func (d triggerDeps) TriggerSourceLimitMessage(sourceKind string) string {
	if d.s == nil {
		return ""
	}
	if reg, ok := LookupTriggerSourceHub(sourceKind); ok && reg.Authoring != nil && reg.Authoring.SourceLimitMessage != nil {
		return reg.Authoring.SourceLimitMessage()
	}
	return ""
}

func (d triggerDeps) TriggerSourceAuthoringWarnings(sourceKind string, matchTypes []string) []TriggerLintWarning {
	if d.s == nil {
		return nil
	}
	if reg, ok := LookupTriggerSourceHub(sourceKind); ok && reg.Authoring != nil && reg.Authoring.AuthoringWarnings != nil {
		return reg.Authoring.AuthoringWarnings(d.s, matchTypes)
	}
	return nil
}

func (d triggerDeps) NewInitiatorAttribution(ctx context.Context) store.InitiatorAttribution {
	if d.s == nil {
		return store.InitiatorAttribution{}
	}
	return newInitiatorAttribution(ctx)
}

func (d triggerDeps) NewTriggerAudit(ctx context.Context, mutationType, triggerID string) *store.MutationAuditRecord {
	if d.s == nil {
		return nil
	}
	return newTriggerAudit(ctx, mutationType, triggerID)
}

func (d triggerDeps) InvalidateTriggerRuleCache(projectID, triggerID string, revision int64) {
	if d.s == nil {
		return
	}
	d.s.invalidateTriggerRuleCache(projectID, triggerID, revision)
}

func (d triggerDeps) StampTrigger(ctx context.Context, tx store.Store, tr *store.Trigger) error {
	if d.s == nil || tx == nil {
		return errFixtureRootUnresolved
	}
	return stampTrigger(ctx, tx, tr, fixturePrincipalFromContext(ctx))
}

func (d triggerDeps) WriteFixtureRootError(w http.ResponseWriter, err error) bool {
	if d.s == nil {
		return false
	}
	return writeFixtureRootError(w, err)
}

func (d triggerDeps) CheckTriggerExecCapsInTx(ctx context.Context, tx store.Store, projectID string, newActions []store.TriggerAction, excludeTriggerID string) error {
	if d.s == nil || tx == nil {
		return errTriggerExecCapsServerNil
	}
	err := checkTriggerExecCapsInTx(ctx, tx, projectID, newActions, excludeTriggerID)
	if errors.Is(err, errTriggerExecProjectCapExceeded) {
		return triggerhandlers.ErrTriggerExecProjectCap
	}
	if errors.Is(err, errTriggerExecTargetCapExceeded) {
		return triggerhandlers.ErrTriggerExecTargetCap
	}
	return err
}

func triggerPresetCompileErrorView(cErr *TriggerPresetCompileError) *TriggerPresetCompileErrorView {
	if cErr == nil {
		return nil
	}
	var fields []TriggerPresetFieldErrorView
	if cErr.Fields != nil {
		fields = make([]TriggerPresetFieldErrorView, len(cErr.Fields))
		for i, f := range cErr.Fields {
			fields[i] = TriggerPresetFieldErrorView(f)
		}
	}
	return &TriggerPresetCompileErrorView{
		Message: cErr.Message,
		Fields:  fields,
	}
}

func (s *Server) triggerSvc() triggerService {
	return newTriggerService(triggerDeps{s: s})
}

// --- Thin *Server forwarders to triggerService ---

func (s *Server) handleListTriggerPresets(w http.ResponseWriter, r *http.Request) {
	s.triggerSvc().HandleListTriggerPresets(w, r)
}

func (s *Server) handleCompileTriggerPreset(w http.ResponseWriter, r *http.Request) {
	s.triggerSvc().HandleCompileTriggerPreset(w, r)
}

func (s *Server) handleTriggerEvents(w http.ResponseWriter, r *http.Request, projectID, eventPath string) {
	s.triggerSvc().HandleTriggerEvents(w, r, projectID, eventPath)
}

func (s *Server) handleTriggerFires(w http.ResponseWriter, r *http.Request, projectID, firePath string) {
	s.triggerSvc().HandleTriggerFires(w, r, projectID, firePath)
}

func (s *Server) pauseTriggersAuthoredByAgent(ctx context.Context, agent *store.Agent) {
	s.triggerSvc().PauseTriggersAuthoredByAgent(ctx, agent)
}

func (s *Server) pauseTriggersAuthoredByUser(ctx context.Context, userID string) {
	s.triggerSvc().PauseTriggersAuthoredByUser(ctx, userID)
}

func (s *Server) pauseTriggersTargetingAgent(ctx context.Context, agent *store.Agent) {
	s.triggerSvc().PauseTriggersTargetingAgent(ctx, agent)
}

func (s *Server) pauseTriggerWithReason(ctx context.Context, ts store.TriggerStore, tr store.Trigger, reason string) error {
	return s.triggerSvc().PauseTriggerWithReason(ctx, ts, tr, reason)
}

func (s *Server) compileTriggerMatchRule(ctx context.Context, dialect, expr string) error {
	return s.triggerSvc().CompileTriggerMatchRule(ctx, dialect, expr)
}

func (s *Server) writeAndValidateTriggerMatch(
	w http.ResponseWriter,
	ctx context.Context,
	projectID string,
	spec *TriggerMatchSpec,
	opts TriggerMatchValidationOpts,
) ([]string, []store.TriggerMatchRule, bool) {
	return s.triggerSvc().WriteAndValidateTriggerMatch(w, ctx, projectID, spec, opts)
}

func (s *Server) writeAndValidateTriggerSubject(w http.ResponseWriter, ctx context.Context, sourceKind string, spec *TriggerSubjectSpec, explicitDialect bool) (string, string, string, int, bool) {
	return s.triggerSvc().WriteAndValidateTriggerSubject(w, ctx, sourceKind, spec, explicitDialect)
}

// --- P2b forwarders ---

// SetTriggerSimulateAuditSink overrides the audit sink used for
// trigger.simulate records (primarily for tests). Passing nil restores the
// default SlogAuditSink.
func (s *Server) SetTriggerSimulateAuditSink(sink trigger.SimulateAuditSink) {
	s.triggerSvc().SetTriggerSimulateAuditSink(sink)
}

// SetTriggerSimulateRateWindow overrides the dry-run replica rate window for
// POST /triggers/simulate and POST /triggers/validate (test helper). Zero uses
// the 250ms default; a negative duration disables the cap for tests that issue
// rapid sequential calls against the same project.
func (s *Server) SetTriggerSimulateRateWindow(d time.Duration) {
	s.triggerSvc().SetTriggerSimulateRateWindow(d)
}

func (s *Server) handleProjectGitHubTriggerSettings(w http.ResponseWriter, r *http.Request, projectID string) {
	s.triggerSvc().HandleProjectGitHubTriggerSettings(w, r, projectID)
}

// --- P2d forwarders ---

func (s *Server) handleTriggers(w http.ResponseWriter, r *http.Request, projectID, triggerPath string) {
	s.triggerSvc().HandleTriggers(w, r, projectID, triggerPath)
}

func (s *Server) createTriggerCore(
	w http.ResponseWriter,
	r *http.Request,
	projectID string,
	req *CreateTriggerRequest,
	rawBody []byte,
	hooks *TriggerTxHooks,
) (*store.Trigger, bool) {
	return s.triggerSvc().CreateTriggerCore(w, r, projectID, req, rawBody, hooks)
}

func (s *Server) updateTriggerCore(
	w http.ResponseWriter,
	r *http.Request,
	projectID string,
	tr *store.Trigger,
	req *UpdateTriggerRequest,
	expectedRevision int64,
	hooks *TriggerTxHooks,
) (*store.Trigger, bool) {
	return s.triggerSvc().UpdateTriggerCore(w, r, projectID, tr, req, expectedRevision, hooks)
}

func (s *Server) pauseTriggerCore(
	w http.ResponseWriter,
	r *http.Request,
	projectID string,
	tr *store.Trigger,
	expectedRevision int64,
	hooks *TriggerTxHooks,
) (*store.Trigger, bool) {
	return s.triggerSvc().PauseTriggerCore(w, r, projectID, tr, expectedRevision, hooks)
}

func (s *Server) resumeTriggerCore(
	w http.ResponseWriter,
	r *http.Request,
	projectID string,
	tr *store.Trigger,
	expectedRevision int64,
	hooks *TriggerTxHooks,
) (*store.Trigger, bool) {
	return s.triggerSvc().ResumeTriggerCore(w, r, projectID, tr, expectedRevision, hooks)
}

func (s *Server) deleteTriggerCore(
	w http.ResponseWriter,
	r *http.Request,
	projectID string,
	tr *store.Trigger,
	expectedRevision int64,
	hooks *TriggerTxHooks,
) bool {
	return s.triggerSvc().DeleteTriggerCore(w, r, projectID, tr, expectedRevision, hooks)
}
