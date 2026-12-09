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
	_ triggerServiceDeps = triggerDeps{}
	_ triggerAuthz       = (*AuthzService)(nil)
	_ TriggerRevealer    = (*execRevealer)(nil)
	_ TriggerRevealer    = noOpTriggerRevealer{}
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
