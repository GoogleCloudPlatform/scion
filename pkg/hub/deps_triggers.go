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
	_ TriggerEventPublisher = noopEventPublisher{}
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
	if out == agentAuthoringFlipHandled {
		return AgentAuthoringFlipHandled
	}
	return AgentAuthoringFlipContinue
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

func (d triggerDeps) AllowTriggerSimulate(projectID string) bool {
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
		d.s.triggers.simulateLastAt = make(map[string]time.Time)
	}
	if last, ok := d.s.triggers.simulateLastAt[projectID]; ok && now.Sub(last) < win {
		return false
	}
	if len(d.s.triggers.simulateLastAt) >= 1000 {
		for k, ts := range d.s.triggers.simulateLastAt {
			if now.Sub(ts) >= win {
				delete(d.s.triggers.simulateLastAt, k)
			}
		}
	}
	d.s.triggers.simulateLastAt[projectID] = now
	return true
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
	res := d.s.previewFireAction(ctx, req)
	return FireActionPreview{
		Validate:  res.Validate,
		Authority: res.Authority,
		Note:      res.Note,
	}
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
	if cep, ok := d.s.events.(*ChannelEventPublisher); ok && cep == nil {
		return nil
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
	s.triggerSvc().handleListTriggerPresets(w, r)
}

func (s *Server) handleCompileTriggerPreset(w http.ResponseWriter, r *http.Request) {
	s.triggerSvc().handleCompileTriggerPreset(w, r)
}

func (s *Server) handleTriggerEvents(w http.ResponseWriter, r *http.Request, projectID, eventPath string) {
	s.triggerSvc().handleTriggerEvents(w, r, projectID, eventPath)
}

func (s *Server) handleTriggerFires(w http.ResponseWriter, r *http.Request, projectID, firePath string) {
	s.triggerSvc().handleTriggerFires(w, r, projectID, firePath)
}

func (s *Server) buildTriggerFireResponsesWithFacts(ctx context.Context, fires []store.TriggerFire, hydrateChatFacts bool) []TriggerFireResponse {
	return s.triggerSvc().buildTriggerFireResponsesWithFacts(ctx, fires, hydrateChatFacts)
}

func (s *Server) pauseTriggersAuthoredByAgent(ctx context.Context, agent *store.Agent) {
	s.triggerSvc().pauseTriggersAuthoredByAgent(ctx, agent)
}

func (s *Server) pauseTriggersAuthoredByUser(ctx context.Context, userID string) {
	s.triggerSvc().pauseTriggersAuthoredByUser(ctx, userID)
}

func (s *Server) pauseTriggersTargetingAgent(ctx context.Context, agent *store.Agent) {
	s.triggerSvc().pauseTriggersTargetingAgent(ctx, agent)
}

func (s *Server) pauseTriggerWithReason(ctx context.Context, ts store.TriggerStore, tr store.Trigger, reason string) error {
	return s.triggerSvc().pauseTriggerWithReason(ctx, ts, tr, reason)
}

func (s *Server) triggerDialectCapabilities(ctx context.Context, projectID string) ([]TriggerDialectCapability, error) {
	return s.triggerSvc().triggerDialectCapabilities(ctx, projectID)
}

func (s *Server) compileTriggerMatchRule(ctx context.Context, dialect, expr string) error {
	return s.triggerSvc().compileTriggerMatchRule(ctx, dialect, expr)
}

func (s *Server) lintStoredTriggerRules(ctx context.Context, tr store.Trigger) []TriggerLintWarning {
	return s.triggerSvc().lintStoredTriggerRules(ctx, tr)
}

func (s *Server) writeAndValidateTriggerMatch(
	w http.ResponseWriter,
	ctx context.Context,
	projectID string,
	spec *TriggerMatchSpec,
	opts TriggerMatchValidationOpts,
) ([]string, []store.TriggerMatchRule, bool) {
	return s.triggerSvc().writeAndValidateTriggerMatch(w, ctx, projectID, spec, opts)
}

func (s *Server) writeAndValidateTriggerSubject(w http.ResponseWriter, ctx context.Context, spec *TriggerSubjectSpec, explicitDialect bool) (string, string, string, int, bool) {
	return s.triggerSvc().writeAndValidateTriggerSubject(w, ctx, spec, explicitDialect)
}

// --- P2b forwarders ---

func (s *Server) renderTrigger(w http.ResponseWriter, r *http.Request, projectID, triggerID string) {
	s.triggerSvc().renderTrigger(w, r, projectID, triggerID)
}

func (s *Server) simulateTriggers(w http.ResponseWriter, r *http.Request, projectID string) {
	s.triggerSvc().simulateTriggers(w, r, projectID)
}

// SetTriggerSimulateAuditSink overrides the audit sink used for
// trigger.simulate records (primarily for tests). Passing nil restores the
// default SlogAuditSink.
func (s *Server) SetTriggerSimulateAuditSink(sink trigger.SimulateAuditSink) {
	s.triggerSvc().SetTriggerSimulateAuditSink(sink)
}

// SetTriggerSimulateRateWindow overrides the per-project replica rate window
// for POST /triggers/simulate (test helper). Zero uses the 250ms default; a
// negative duration disables the cap for tests that issue rapid sequential
// simulate calls against the same project.
func (s *Server) SetTriggerSimulateRateWindow(d time.Duration) {
	s.triggerSvc().SetTriggerSimulateRateWindow(d)
}

func (s *Server) handleProjectGitHubTriggerSettings(w http.ResponseWriter, r *http.Request, projectID string) {
	s.triggerSvc().handleProjectGitHubTriggerSettings(w, r, projectID)
}
