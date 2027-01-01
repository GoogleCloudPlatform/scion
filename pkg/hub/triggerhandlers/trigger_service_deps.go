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

package triggerhandlers

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"net/url"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/agentrole"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authz"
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

// TriggerPresetFieldErrorView is the seam-local representation of a
// content-free validation error on a single preset form field.
type TriggerPresetFieldErrorView struct {
	Field   string `json:"field"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// TriggerPresetCompileErrorView is the seam-local representation of a
// provider-neutral preset validation error.
type TriggerPresetCompileErrorView struct {
	Message string                        `json:"message"`
	Fields  []TriggerPresetFieldErrorView `json:"fields,omitempty"`
}

// TriggerSimulateErrorView is the seam-local representation of a content-free
// HTTP error classification returned when synthesizing a dry-run trigger event.
type TriggerSimulateErrorView struct {
	Status  int
	Code    string
	Message string
	Field   string
}

// TriggerAuthz is the narrow authorization decider consumed by Service.
// *AuthzService satisfies it.
type TriggerAuthz interface {
	CheckAccess(ctx context.Context, identity principal.Identity, resource authzkernel.Resource, action authzkernel.Action) authz.Decision
	ComputeCapabilities(ctx context.Context, identity principal.Identity, resource authzkernel.Resource) *authz.Capabilities
	ComputeScopeCapabilities(ctx context.Context, identity principal.Identity, scopeType, scopeID, resourceType string) *authz.Capabilities
}

// TriggerDispatchActionPairing carries the single-pass pairing outcome for a
// submitted dispatch-class action against previous stored actions.
type TriggerDispatchActionPairing struct {
	Mode int
	Prev *firepayload.DispatchAgentEventPayload
}

// TriggerDispatchRoleChangeRecord carries the single-pass pairing and role
// resolution outcome from AuthorizeTriggerActionSpecs / AuthorizeStoredTriggerActions
// to EmitTriggerAgentRoleChangeAudits.
type TriggerDispatchRoleChangeRecord struct {
	ActionIndex int
	Prev        *firepayload.DispatchAgentEventPayload
	Mode        int
	Changed     bool
	Cause       string
}

var (
	ErrTriggerExecProjectCap = errors.New("project active exec trigger limit exceeded")
	ErrTriggerExecTargetCap  = errors.New("target agent active exec trigger limit exceeded")
)

// FireActionPreview is the seam-local representation of a side-effect-free
// action validation and recorded-authority preview result.
type FireActionPreview struct {
	Validate  string // "ok" | "failed"
	Authority string // "ok" | "refused" | "skipped"
	Note      string
}

// TriggerEventPublisher is the narrow project-event publisher consumed by
// Service when persisting GitHub trigger source settings.
type TriggerEventPublisher interface {
	PublishProjectUpdated(ctx context.Context, project *store.Project)
}

// TriggerRevealer is the area-facing contract for per-request exec argv
// redaction and live dispatch_agent effective role/token presentation.
// Implemented in package hub by *execRevealer.
type TriggerRevealer interface {
	firepayload.Revealer
	EffectiveDispatchAgentRole(tr store.Trigger, spec TriggerActionSpec) string
	ResolveEffectiveDispatchGitHubToken(stored, sourceKind string) string
}

// NoOpTriggerRevealer is a zero-alloc fail-closed TriggerRevealer returned
// when *Server or its store is nil, or when a caller passes a nil revealer.
// Its exec redaction matches noOpExecRevealer byte-for-byte.
type NoOpTriggerRevealer struct{}

var _ TriggerRevealer = NoOpTriggerRevealer{}

func (NoOpTriggerRevealer) PayloadFor(eventType, raw string) string {
	if eventType != firepayload.ScheduledEventTypeExec && !firepayload.PayloadHasExecContent(raw) {
		return raw
	}
	return firepayload.RedactExecPayload(raw)
}

func (NoOpTriggerRevealer) ResolveCreator(string) (string, string) { return "", "" }

func (NoOpTriggerRevealer) PreloadCreators([]store.Schedule) {}

func (NoOpTriggerRevealer) Reveals(string) bool { return false }

func (NoOpTriggerRevealer) EffectiveDispatchAgentRole(_ store.Trigger, spec TriggerActionSpec) string {
	if spec.NoAuth {
		return string(agentrole.AgentRoleNone)
	}
	return spec.AgentRole
}

func (NoOpTriggerRevealer) ResolveEffectiveDispatchGitHubToken(stored, _ string) string {
	if stored != "" {
		return stored
	}
	return firepayload.DispatchAgentGitHubTokenUserPreferred
}

// AgentAuthoringFlipOutcome reports whether a trigger write path may proceed
// directly or was already handled (proposed, refused, or errored) by the
// authoring-flip gate (enforced by hack/checktriggerflip).
type AgentAuthoringFlipOutcome int

const (
	AgentAuthoringFlipContinue AgentAuthoringFlipOutcome = iota
	AgentAuthoringFlipHandled
)

// AgentAuthoringFlipRequest describes a trigger-mutating operation evaluated
// by Deps.AgentAuthoringFlip.
type AgentAuthoringFlipRequest struct {
	ProjectID          string
	Verb               string
	Target             *store.Trigger
	RawPayload         []byte
	MatchRules         []store.TriggerMatchRule
	ActionSpecs        []TriggerActionSpec
	Notify             *TriggerNotifySpec
	CreateReq          *CreateTriggerRequest
	UpdateReq          *UpdateTriggerRequest
	EnableTarget       *bool
	RequireCreateCheck bool
	DeferredDirectAuth bool
	RefuseIfNotDirect  bool
	RefuseField        string
	RefuseMessage      string
}

// Deps is the hub-side dependency boundary for Service
// (ptone/scion#11464, R2-3). Methods are added only when a consumer in the
// trigger handler surface calls them — no speculative methods.
//
// Production code implements this interface solely via triggerDeps in
// pkg/hub/deps_triggers.go (enforced by trigger_deps_guard_test.go).
type Deps interface {
	Store() store.Store
	Authz() TriggerAuthz
	Callers() hubdeps.Callers
	Storage() storage.Storage
	ExperimentEnabled(name string) bool
	ListOptionsFromQuery(query url.Values) store.ListOptions
	RefuseVisitor(w http.ResponseWriter, identity principal.Identity) bool
	SourceKindPolicyEnabled(ctx context.Context, policy trigger.SourceKindPolicy) bool
	RegisteredTriggerSourcePresetKinds() []string
	LookupTriggerPresetCatalog(kind string) source.Presets
	CompileTriggerPreset(ctx context.Context, kind, projectID, presetID string, fields map[string]any) (compiled any, compileErr *TriggerPresetCompileErrorView, found bool, resolveErr error)
	AuthorizeTriggerAccess(w http.ResponseWriter, r *http.Request, projectID string, action authzkernel.Action) bool
	TriggerAccessDecision(ctx context.Context, projectID string, action authzkernel.Action, tr *store.Trigger) bool
	AuthorizeTriggerEventAccess(w http.ResponseWriter, r *http.Request, projectID string, action authzkernel.Action) bool
	AuthorizeTriggerEventRow(w http.ResponseWriter, r *http.Request, projectID string, action authzkernel.Action, ev *store.TriggerEvent) bool
	TriggerEventAccessDecision(ctx context.Context, projectID string, action authzkernel.Action, ev *store.TriggerEvent) bool
	WebhookEndpointAccessDecision(ctx context.Context, projectID string, action authzkernel.Action, ep *store.WebhookEndpoint) bool
	NewTriggerRevealer(ctx context.Context) TriggerRevealer
	Logger() *slog.Logger
	ScheduledInitiator(attr store.InitiatorAttribution) firepayload.ScheduledInitiator
	TriggerRules() *triggerrule.Rules
	RuleEngine() *ruleengine.Engine
	RuleProposalsEnabled() bool
	AgentHoldsDirectRuleAuthoring(ctx context.Context, projectID, opPerm string) bool
	ReattributeInitiator(ctx context.Context, prev store.InitiatorAttribution) store.InitiatorAttribution
	AgentAuthoringFlip(w http.ResponseWriter, r *http.Request, req AgentAuthoringFlipRequest) AgentAuthoringFlipOutcome

	// --- P2b: render, simulate, GitHub trigger settings ---
	AuthorizeTriggerRow(w http.ResponseWriter, r *http.Request, projectID string, action authzkernel.Action, tr *store.Trigger) bool
	AuthorizeTriggerTargetRead(w http.ResponseWriter, r *http.Request, projectID string, tr *store.Trigger) bool
	TriggerTargetReadDecision(ctx context.Context, projectID string, tr *store.Trigger) bool
	BuildDispatchTemplateVars(req hubfire.FireRequest, projectName, sourceName, signatureMode string) triggertemplate.Vars
	BuildDispatchFrameContext(sourceKind, sourceName, signatureMode, eventID string, githubAccessUnavailable bool) triggertemplate.FrameContext
	BuildGitHubCommentTemplateVars(ev *hubfire.FireEvent, project *store.Project) triggertemplate.Vars
	ResolveEffectiveDispatchGitHubToken(stored, sourceKind string) string
	ResolveEffectiveDispatchRole(project *store.Project, payload firepayload.DispatchAgentEventPayload, effectiveGitHubToken string) (effective, stored, source string)
	HasProjectGitHubMintInstallation(project *store.Project) bool
	SetTriggerSimulateAuditSink(sink trigger.SimulateAuditSink)
	TriggerSimulateAudit() trigger.SimulateAuditSink
	SetTriggerSimulateRateWindow(d time.Duration)
	AllowTriggerSimulate(projectID, principalID string) bool
	AllowTriggerSimulateSynthetic(projectID, principalID string) bool
	SynthesizeTriggerSourceEvent(ctx context.Context, roStore store.Store, projectID, sourceKind, sourceID string, sample source.Sample) (ev *hubfire.FireEvent, simErr *TriggerSimulateErrorView, supported bool, infraErr error)
	TriggerPreFireRefuser() trigger.PreFireRefuser
	AuthorizeEventSource(ctx context.Context, ev *store.TriggerEvent) (bool, error)
	NeedsTriggerEventEnrichment(ev *hubfire.FireEvent) bool
	EnrichTriggerEvent(ctx context.Context, ev *hubfire.FireEvent) (map[string]string, map[string][]string, error)
	CheckTriggerRecordedAuthority(ctx context.Context, tr *store.Trigger) (string, error)
	PreviewFireAction(ctx context.Context, req hubfire.FireRequest) FireActionPreview
	CountLiveAgentsMatching(ctx context.Context, filter store.AgentFilter) (int, error)
	Now() time.Time
	Authorize(w http.ResponseWriter, r *http.Request, resource authzkernel.Resource, action authzkernel.Action) bool
	AuditActorPrincipal(ctx context.Context) (kind, id string)
	ApplyAuditActor(ctx context.Context, rec *store.MutationAuditRecord)
	Events() TriggerEventPublisher
	GitHubTriggersProjectReadiness(ctx context.Context) firepayload.GitHubTriggersProjectReadiness
	GitHubOwnerRepo(remote string) string
	IsGitHubTriggerCandidate(installationID int64, proj *store.Project, repo string) bool
	ApplyGitHubPrimaryRouting(candidates []store.Project, routing map[string]store.GitHubTriggerRoute, repo string) (selected []store.Project, bypassed []string, status string, isOK bool)

	// --- P2d: core trigger authoring CRUD (handlers_triggers.go) ---
	AuthorizeTriggerEditRow(w http.ResponseWriter, r *http.Request, projectID string, action authzkernel.Action, tr *store.Trigger) bool
	IsRuleProposalAgentCaller(ctx context.Context) bool
	CheckAgentAuthoringFloor(w http.ResponseWriter, r *http.Request) bool
	AuthorizeDeferredAuthoringCredential(w http.ResponseWriter, r *http.Request) bool
	ReadRawTriggerRequestJSON(w http.ResponseWriter, r *http.Request, v any) ([]byte, bool)
	TriggerRevisionAuthorityCeiling(w http.ResponseWriter, r *http.Request, projectID string, action authzkernel.Action) (store.EffectCeiling, store.AuthorityProvenance, bool)
	ResolveTriggerWebhookSource(w http.ResponseWriter, r *http.Request, projectID, idOrName string) (*store.WebhookEndpoint, bool)
	AuthorizeTriggerNotifyAuthoring(w http.ResponseWriter, r *http.Request, projectID, sourceKind string, spec *TriggerNotifySpec) (*store.TriggerNotifyPolicy, bool)
	AuthorizeStoredExecTargetForUpdate(w http.ResponseWriter, r *http.Request, projectID, prevTargetID string) (prevLive bool, ok bool)
	PairDispatchActions(w http.ResponseWriter, prevActions []store.TriggerAction, specs []TriggerActionSpec) (map[int]TriggerDispatchActionPairing, bool)
	AuthorizeTriggerMessageAuthoring(w http.ResponseWriter, r *http.Request, projectID, prevSourceKind, sourceKind string, ep *store.WebhookEndpoint, spec *TriggerActionSpec, ceiling store.EffectCeiling, prov store.AuthorityProvenance, prevPayload *firepayload.DispatchAgentEventPayload, pairingMode int) (payload string, changed bool, cause string, ok bool)
	AuthorizeTriggerDispatchAgentAuthoring(w http.ResponseWriter, r *http.Request, projectID, prevSourceKind, sourceKind string, ep *store.WebhookEndpoint, spec *TriggerActionSpec, ceiling store.EffectCeiling, prov store.AuthorityProvenance, prevPayload *firepayload.DispatchAgentEventPayload, pairingMode int) (payload string, changed bool, cause string, ok bool)
	AuthorizeTriggerExecAuthoring(w http.ResponseWriter, r *http.Request, projectID, sourceKind string, ep *store.WebhookEndpoint, subjectMode string, spec *TriggerActionSpec, ceiling store.EffectCeiling, prov store.AuthorityProvenance) (payload string, targetAgentID string, ok bool)
	AuthorizeTriggerGitHubCommentAuthoring(w http.ResponseWriter, r *http.Request, projectID, sourceKind string, matchTypes []string, spec *TriggerActionSpec) (payload string, ok bool)
	AuthorizeTriggerReactAuthoring(w http.ResponseWriter, r *http.Request, projectID, sourceKind string, spec *TriggerActionSpec) (payload string, ok bool)
	EmitTriggerAgentRoleChangeAudits(ctx context.Context, projectID, triggerID string, newActions []store.TriggerAction, records []TriggerDispatchRoleChangeRecord)
	ValidateTriggerSourceCreate(w http.ResponseWriter, r *http.Request, sourceKind, reqSourceID string) bool
	AuthorizeTriggerSourceCreate(w http.ResponseWriter, r *http.Request, sourceKind string, project *store.Project, reqSourceID string) (resolvedSourceID string, ok bool)
	ValidateAndAuthorizeTriggerSourceUpdate(w http.ResponseWriter, r *http.Request, sourceKind, projectID, oldSourceKind, reqSourceID string, matchTypesProvided bool) (resolvedSourceID string, ok bool)
	ReauthorizeStoredTriggerSource(w http.ResponseWriter, r *http.Request, sourceKind, projectID string, tr *store.Trigger) bool
	ValidateTriggerSourceChangeWithoutActions(w http.ResponseWriter, r *http.Request, sourceKind, oldSourceKind string, tr *store.Trigger, oldActions []store.TriggerAction) bool
	AuthorizeTriggerSourceResume(w http.ResponseWriter, r *http.Request, sourceKind, projectID string, tr *store.Trigger) bool
	TriggerSourceLimitMessage(sourceKind string) string
	TriggerSourceAuthoringWarnings(sourceKind string, matchTypes []string) []TriggerLintWarning
	NewInitiatorAttribution(ctx context.Context) store.InitiatorAttribution
	NewTriggerAudit(ctx context.Context, mutationType, triggerID string) *store.MutationAuditRecord
	InvalidateTriggerRuleCache(projectID, triggerID string, revision int64)
	StampTrigger(ctx context.Context, tx store.Store, tr *store.Trigger) error
	WriteFixtureRootError(w http.ResponseWriter, err error) bool
	CheckTriggerExecCapsInTx(ctx context.Context, tx store.Store, projectID string, newActions []store.TriggerAction, excludeTriggerID string) error

	// --- Webhook endpoint live test send (ptone/scion#9790 P-C) ---
	AuthorizeWebhookEndpointRow(w http.ResponseWriter, r *http.Request, projectID string, action authzkernel.Action, ep *store.WebhookEndpoint) bool
	SendWebhookTest(ctx context.Context, req trigger.TestSendRequest) (trigger.DeliverResult, *trigger.DeliverError)
}

// Service holds trigger HTTP and authoring handlers decoupled from
// *Server via Deps. It is a stateless value struct; all mutable
// state stays on *Server and is read live through Deps. A zero
// value (nil deps) fails closed on every method.
type Service struct {
	d Deps
}

// New constructs a Service backed by d. In production
// code this constructor is called solely by (*Server).triggerSvc in
// pkg/hub/deps_triggers.go (enforced by trigger_deps_guard_test.go).
func New(d Deps) Service {
	return Service{d: d}
}

// identityFromContext returns the authenticated identity from ctx via
// Deps.Callers(), stripping typed-nil identities and failing
// closed on nil deps.
func (svc Service) identityFromContext(ctx context.Context) principal.Identity {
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
func (svc Service) agentIdentityFromContext(ctx context.Context) principal.AgentIdentity {
	id := svc.identityFromContext(ctx)
	if id == nil {
		return nil
	}
	if agent, ok := id.(principal.AgentIdentity); ok {
		return agent
	}
	return nil
}

// isAgentCaller reports whether the authenticated identity in ctx is an agent.
func (svc Service) isAgentCaller(ctx context.Context) bool {
	id := svc.identityFromContext(ctx)
	return id != nil && id.Type() == "agent"
}

// checkAgentReadScope enforces that agent callers hold ScopeProjectRead.
func (svc Service) checkAgentReadScope(w http.ResponseWriter, r *http.Request) bool {
	if agentIdent := svc.agentIdentityFromContext(r.Context()); agentIdent != nil {
		if !agentIdent.HasScope(principal.ScopeProjectRead) {
			apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden,
				"Missing required scope: project:read", nil)
			return false
		}
	}
	return true
}

// Logger returns the server's lifecycle logger via Deps.Logger(),
// falling back to slog.Default() when deps or its logger is nil.
func (svc Service) Logger() *slog.Logger {
	if svc.d != nil {
		if l := svc.d.Logger(); l != nil {
			return l
		}
	}
	return slog.Default()
}

// loadTriggerForProject loads triggerID and verifies it belongs to projectID,
// writing 503/500/404 responses on failure.
func (svc Service) loadTriggerForProject(w http.ResponseWriter, r *http.Request, projectID, triggerID string) (*store.Trigger, bool) {
	if svc.d == nil {
		apierr.WriteError(w, http.StatusServiceUnavailable, apierr.ErrCodeUnavailable, "Trigger service unavailable", nil)
		return nil, false
	}
	st := svc.d.Store()
	if st == nil {
		apierr.InternalError(w)
		return nil, false
	}
	tr, err := st.GetTrigger(r.Context(), triggerID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			apierr.NotFound(w, "Trigger")
			return nil, false
		}
		apierr.WriteErrorFromErr(w, err, "")
		return nil, false
	}
	if tr.ProjectID != projectID {
		apierr.NotFound(w, "Trigger")
		return nil, false
	}
	return tr, true
}
