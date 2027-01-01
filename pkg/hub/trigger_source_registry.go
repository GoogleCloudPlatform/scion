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
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"reflect"
	"slices"
	"strings"
	"sync"

	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/hubfire"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	triglifecycle "github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/lifecycle"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/triggertemplate"
	"github.com/google/uuid"
)

// TriggerSourceAuthorizer performs fire-time association authorization for a
// registered source kind whose SourceKindPolicy sets RequiresAssociationAuth.
type TriggerSourceAuthorizer func(ctx context.Context, srv *Server, ev *store.TriggerEvent) (bool, error)

// TriggerSourceRecordedAuthorityChecker performs fire-time recorded-authority
// and source-invariant checks for a registered source kind whose
// SourceKindPolicy sets AlwaysCheckRecordedAuthority.
type TriggerSourceRecordedAuthorityChecker func(ctx context.Context, srv *Server, tr *store.Trigger) (refusal string, err error)

// TriggerSourcePostEvalHook is invoked after trigger evaluation completes with
// zero matches and zero recorded fires (e.g. GitHub unmatched slash-command
// guidance replies).
type TriggerSourcePostEvalHook func(ctx context.Context, srv *Server, ev *store.TriggerEvent, attempts int)

// TriggerSourcePostEnqueueHook is invoked synchronously after a source webhook
// event is durably committed and queued for a target project (outside the
// enqueue transaction) and before the 202 Accepted webhook response is written.
// Implementations must be local-store only, bounded (e.g. an indexed query per
// target with no external I/O), context-aware (honoring ctx cancellation), and
// idempotent; they must log any errors rather than returning them and must not
// affect the webhook response.
type TriggerSourcePostEnqueueHook func(ctx context.Context, srv *Server, ev *store.TriggerEvent)

// TriggerSourceSettingsHandler handles GET/PUT
// /api/v1/projects/{id}/trigger-sources/{kind} for a registered source kind.
type TriggerSourceSettingsHandler func(srv *Server, w http.ResponseWriter, r *http.Request, projectID string)

// TriggerSourceAuthoringHooks holds per-kind trigger authoring validation and
// authorization callbacks consumed by neutral handlers in handlers_triggers.go.
type TriggerSourceAuthoringHooks struct {
	// ValidateCreate validates source fields before match/subject validation on
	// trigger creation. Writes an HTTP error and returns false on failure.
	ValidateCreate func(w http.ResponseWriter, r *http.Request, srv *Server, reqSourceID string) bool
	// AuthorizeCreate authorizes the trigger source on creation and returns the
	// canonical stored source_id. Writes an HTTP error and returns false on failure.
	AuthorizeCreate func(w http.ResponseWriter, r *http.Request, srv *Server, project *store.Project, reqSourceID string) (resolvedSourceID string, ok bool)
	// ValidateAndAuthorizeUpdate validates and authorizes a req.Source update,
	// returning the canonical stored source_id. Writes an HTTP error and returns
	// false on failure.
	ValidateAndAuthorizeUpdate func(w http.ResponseWriter, r *http.Request, srv *Server, projectID, oldSourceKind, reqSourceID string, matchTypesProvided bool) (resolvedSourceID string, ok bool)
	// ReauthorizeStored re-authorizes an existing trigger's stored source when
	// an update changes future dispatch without modifying req.Source.
	ReauthorizeStored func(w http.ResponseWriter, r *http.Request, srv *Server, projectID string, tr *store.Trigger) bool
	// ValidateSourceChangeWithoutActions validates switching into this source
	// kind on an update that did not supply a replacement action payload.
	ValidateSourceChangeWithoutActions func(w http.ResponseWriter, r *http.Request, oldSourceKind string, tr *store.Trigger, oldActions []store.TriggerAction) bool
	// AuthorizeResume authorizes resuming/re-enabling a trigger for this source
	// kind (including provider-specific source_deleted checks).
	AuthorizeResume func(w http.ResponseWriter, r *http.Request, srv *Server, projectID string, tr *store.Trigger) bool
	// SourceLimitMessage returns the active-trigger-limit error message for this
	// source kind. When nil, a default message is formatted from DisplayName.
	SourceLimitMessage func() string
	// AuthoringWarnings returns non-blocking advisory warnings for the given
	// match event types using only cached in-memory state (must never perform
	// outbound network or store I/O so dry-run validate stays side-effect-free).
	AuthoringWarnings func(srv *Server, matchTypes []string) []TriggerLintWarning
}

// TriggerSourceAckCommentHook encapsulates provider-specific dispatch_agent
// ackComment authoring validation, permission checking, and post-record fire
// hook. Only providers that support ackComment register this hook (GitHub
// today, behind the M4.3 ProviderAction.Fire AfterRecord exception).
type TriggerSourceAckCommentHook struct {
	// ParsePayload validates and parses the ackComment payload template.
	ParsePayload func(ack *DispatchAgentAckComment) (*triggertemplate.Template, error)
	// AuthorizeAuthoring enforces provider-specific comment authoring
	// permissions. Writes an HTTP error and returns false on failure.
	AuthorizeAuthoring func(w http.ResponseWriter, r *http.Request, srv *Server, projectID string) bool
	// AfterRecord builds the bounded post-record callback for dispatch_agent
	// fires, or returns nil when ackComment should not fire.
	AfterRecord func(srv *Server, req hubfire.FireRequest, da *dispatchAgentAuthorized, createdAgent *store.Agent) func(context.Context)
}

// TriggerSourceDispatchHooks holds per-kind dispatch_agent credential-mode
// defaults that live in pkg/hub without coupling provider-free pkg/hub/trigger
// to provider names. Only GitHub supplies values today; action_dispatch_agent
// maps the returned credential mode onto the stored payload field githubToken.
type TriggerSourceDispatchHooks struct {
	// DefaultCredentialModeOnAuthoring is the default credential mode (in the
	// source kind's credential-mode vocabulary) when omitted during trigger
	// authoring. Empty falls back to user_preferred.
	DefaultCredentialModeOnAuthoring string
	// DefaultCredentialModeAtRuntime is the effective credential mode when a
	// stored dispatch_agent payload has an empty credential mode.
	DefaultCredentialModeAtRuntime string
}

// TriggerPresetFieldError describes a content-free validation error on a single
// preset form field.
type TriggerPresetFieldError struct {
	Field   string `json:"field"`
	Code    string `json:"code"`
	Message string `json:"message"`
}

// TriggerPresetCompileError is the provider-neutral validation error returned
// by a registered TriggerSourcePresetProvider.Compile callback.
type TriggerPresetCompileError struct {
	Message string                    `json:"message"`
	Fields  []TriggerPresetFieldError `json:"fields,omitempty"`
}

func (e *TriggerPresetCompileError) Error() string {
	if e == nil {
		return ""
	}
	return e.Message
}

// TriggerSourcePresetProvider pairs a provider's source.Presets catalog with
// its HTTP compile adapter for POST /api/v1/trigger-presets/compile.
type TriggerSourcePresetProvider struct {
	// Catalog exposes the provider's preset schemas via source.Presets.List.
	Catalog source.Presets
	// Compile compiles a preset ID and form fields into the JSON-serializable
	// compiled preset response body.
	Compile func(presetID string, fields map[string]any) (any, *TriggerPresetCompileError)
	// ResolveFields optionally resolves provider-specific server-side field
	// defaults before Compile runs when POST /api/v1/trigger-presets/compile is
	// called with a project_id. A non-nil *TriggerPresetCompileError is a
	// caller-correctable validation failure (400). A non-nil error is an
	// infrastructure failure (store, context, secret backend) and is mapped by
	// writeErrorFromErr (5xx); it must never wrap a business state in
	// store.ErrNotFound, which would surface as 404. Compile is not called
	// when either is returned.
	ResolveFields func(ctx context.Context, srv *Server, projectID, presetID string, fields map[string]any) (map[string]any, *TriggerPresetCompileError, error)
}

// TriggerSourceSimulateError is a content-free HTTP error classification
// returned by TriggerSourceTesterProvider callbacks so neutral simulate
// handlers never import provider packages or echo untrusted payload bytes.
type TriggerSourceSimulateError struct {
	Status  int
	Code    string
	Message string
	Field   string // optional validation field (e.g. "source.id", "sample", "payload")
}

// TriggerSourceTesterProvider pairs a provider's stateless source.Tester with
// its read-only project-scoped instance resolver and content-free error mapper.
type TriggerSourceTesterProvider struct {
	Tester          source.Tester
	ResolveInstance func(ctx context.Context, srv *Server, roStore store.Store, projectID, sourceID string) (source.Instance, *TriggerSourceSimulateError, error)
	MapError        func(err error) *TriggerSourceSimulateError
}

// TriggerSourceHubRegistration groups all hub-layer hooks and sibling
// registries for one trigger source kind.
type TriggerSourceHubRegistration struct {
	Authorizer               TriggerSourceAuthorizer
	RecordedAuthorityChecker TriggerSourceRecordedAuthorityChecker
	PostEvalHook             TriggerSourcePostEvalHook
	PostEnqueueHook          TriggerSourcePostEnqueueHook
	Authoring                *TriggerSourceAuthoringHooks
	AckComment               *TriggerSourceAckCommentHook
	Dispatch                 *TriggerSourceDispatchHooks
	Presets                  *TriggerSourcePresetProvider
	Tester                   *TriggerSourceTesterProvider
	SettingsHandler          TriggerSourceSettingsHandler
}

var (
	triggerSourceHubMu    sync.RWMutex
	triggerSourceHubRegs  = map[string]TriggerSourceHubRegistration{}
	triggerSourceHubOrder []string
)

func hubFuncPtrEqual(a, b any) bool {
	va, vb := reflect.ValueOf(a), reflect.ValueOf(b)
	aNil := !va.IsValid() || va.IsNil()
	bNil := !vb.IsValid() || vb.IsNil()
	if aNil || bNil {
		return aNil == bNil
	}
	return va.Pointer() == vb.Pointer()
}

func authoringHooksEqual(a, b *TriggerSourceAuthoringHooks) bool {
	if a == nil || b == nil {
		return a == b
	}
	return hubFuncPtrEqual(a.ValidateCreate, b.ValidateCreate) &&
		hubFuncPtrEqual(a.AuthorizeCreate, b.AuthorizeCreate) &&
		hubFuncPtrEqual(a.ValidateAndAuthorizeUpdate, b.ValidateAndAuthorizeUpdate) &&
		hubFuncPtrEqual(a.ReauthorizeStored, b.ReauthorizeStored) &&
		hubFuncPtrEqual(a.ValidateSourceChangeWithoutActions, b.ValidateSourceChangeWithoutActions) &&
		hubFuncPtrEqual(a.AuthorizeResume, b.AuthorizeResume) &&
		hubFuncPtrEqual(a.SourceLimitMessage, b.SourceLimitMessage) &&
		hubFuncPtrEqual(a.AuthoringWarnings, b.AuthoringWarnings)
}

func ackCommentHookEqual(a, b *TriggerSourceAckCommentHook) bool {
	if a == nil || b == nil {
		return a == b
	}
	return hubFuncPtrEqual(a.ParsePayload, b.ParsePayload) &&
		hubFuncPtrEqual(a.AuthorizeAuthoring, b.AuthorizeAuthoring) &&
		hubFuncPtrEqual(a.AfterRecord, b.AfterRecord)
}

func dispatchHooksEqual(a, b *TriggerSourceDispatchHooks) bool {
	if a == nil || b == nil {
		return a == b
	}
	return *a == *b
}

func presetProviderEqual(a, b *TriggerSourcePresetProvider) bool {
	if a == nil || b == nil {
		return a == b
	}
	return reflect.TypeOf(a.Catalog) == reflect.TypeOf(b.Catalog) &&
		hubFuncPtrEqual(a.Compile, b.Compile) &&
		hubFuncPtrEqual(a.ResolveFields, b.ResolveFields)
}

func testerProviderEqual(a, b *TriggerSourceTesterProvider) bool {
	if a == nil || b == nil {
		return a == b
	}
	return reflect.TypeOf(a.Tester) == reflect.TypeOf(b.Tester) &&
		hubFuncPtrEqual(a.ResolveInstance, b.ResolveInstance) &&
		hubFuncPtrEqual(a.MapError, b.MapError)
}

func triggerSourceHubRegEqual(a, b TriggerSourceHubRegistration) bool {
	return hubFuncPtrEqual(a.Authorizer, b.Authorizer) &&
		hubFuncPtrEqual(a.RecordedAuthorityChecker, b.RecordedAuthorityChecker) &&
		hubFuncPtrEqual(a.PostEvalHook, b.PostEvalHook) &&
		hubFuncPtrEqual(a.PostEnqueueHook, b.PostEnqueueHook) &&
		authoringHooksEqual(a.Authoring, b.Authoring) &&
		ackCommentHookEqual(a.AckComment, b.AckComment) &&
		dispatchHooksEqual(a.Dispatch, b.Dispatch) &&
		presetProviderEqual(a.Presets, b.Presets) &&
		testerProviderEqual(a.Tester, b.Tester) &&
		hubFuncPtrEqual(a.SettingsHandler, b.SettingsHandler)
}

// RegisterTriggerSourceHub registers hub-layer hooks for a trigger source kind.
// Re-registering an identical registration for the same kind is a no-op;
// registering a conflicting registration for an already-registered kind panics.
//
// Hook functions MUST be top-level package functions (not closures capturing
// state or bound method values) and Presets.Catalog / Tester.Tester
// implementations MUST be stateless, because identical-registration detection
// compares function code pointers (reflect.Value.Pointer()) and dynamic types:
// two closures from the same literal with differing captured state share a code
// pointer, compare equal, and the conflicting re-registration is silently
// ignored as a no-op instead of panicking.
func RegisterTriggerSourceHub(kind string, reg TriggerSourceHubRegistration) {
	k := strings.TrimSpace(kind)
	if k == "" {
		return
	}
	if reg.AckComment != nil && (reg.AckComment.ParsePayload == nil || reg.AckComment.AuthorizeAuthoring == nil || reg.AckComment.AfterRecord == nil) {
		panic(fmt.Sprintf("hub: incomplete TriggerSourceAckCommentHook registration for source kind %q: ParsePayload, AuthorizeAuthoring, and AfterRecord are all required", k))
	}
	if reg.Tester != nil && (reg.Tester.Tester == nil || reg.Tester.ResolveInstance == nil || reg.Tester.MapError == nil) {
		panic(fmt.Sprintf("hub: incomplete TriggerSourceTesterProvider registration for source kind %q: Tester, ResolveInstance, and MapError are all required", k))
	}
	triggerSourceHubMu.Lock()
	defer triggerSourceHubMu.Unlock()
	if existing, exists := triggerSourceHubRegs[k]; exists {
		if triggerSourceHubRegEqual(existing, reg) {
			return
		}
		panic(fmt.Sprintf("hub: conflicting TriggerSourceHubRegistration for source kind %q", k))
	}
	triggerSourceHubOrder = append(triggerSourceHubOrder, k)
	triggerSourceHubRegs[k] = reg
}

// RegisterTestTriggerSourceHub installs reg for kind for the duration of test t
// and restores the previous registry state in t.Cleanup.
func RegisterTestTriggerSourceHub(t trigger.TestCleanup, kind string, reg TriggerSourceHubRegistration) {
	t.Helper()
	k := strings.TrimSpace(kind)
	if k == "" {
		return
	}
	triggerSourceHubMu.Lock()
	prev, hadPrev := triggerSourceHubRegs[k]
	prevOrder := append([]string(nil), triggerSourceHubOrder...)
	if !hadPrev {
		triggerSourceHubOrder = append(triggerSourceHubOrder, k)
	}
	triggerSourceHubRegs[k] = reg
	triggerSourceHubMu.Unlock()

	t.Cleanup(func() {
		triggerSourceHubMu.Lock()
		if hadPrev {
			triggerSourceHubRegs[k] = prev
		} else {
			delete(triggerSourceHubRegs, k)
		}
		triggerSourceHubOrder = prevOrder
		triggerSourceHubMu.Unlock()
	})
}

// LookupTriggerSourceHub returns the registered hub-layer hooks for kind.
func LookupTriggerSourceHub(kind string) (TriggerSourceHubRegistration, bool) {
	triggerSourceHubMu.RLock()
	reg, ok := triggerSourceHubRegs[kind]
	triggerSourceHubMu.RUnlock()
	return reg, ok
}

// registeredTriggerSourcePresetKinds returns registered source kinds that
// provide a preset catalog, in deterministic registration order.
func registeredTriggerSourcePresetKinds() []string {
	triggerSourceHubMu.RLock()
	defer triggerSourceHubMu.RUnlock()
	out := make([]string, 0, len(triggerSourceHubOrder))
	for _, k := range triggerSourceHubOrder {
		if triggerSourceHubRegs[k].Presets != nil && triggerSourceHubRegs[k].Presets.Catalog != nil {
			out = append(out, k)
		}
	}
	return out
}

// sourceKindPolicyEnabled reports whether policy is enabled on s.
func (s *Server) sourceKindPolicyEnabled(ctx context.Context, policy trigger.SourceKindPolicy) bool {
	if policy.Enabled != nil {
		return policy.Enabled(ctx)
	}
	if s == nil {
		return policy.CheckExperiments(nil)
	}
	return policy.CheckExperiments(s.experimentEnabled)
}

// anyTriggerSourcePresetsEnabled reports whether at least one registered
// trigger-source preset provider has its source-kind policy enabled.
func (s *Server) anyTriggerSourcePresetsEnabled(ctx context.Context) bool {
	triggerSourceHubMu.RLock()
	kinds := make([]string, 0, len(triggerSourceHubOrder))
	for _, k := range triggerSourceHubOrder {
		if triggerSourceHubRegs[k].Presets != nil {
			kinds = append(kinds, k)
		}
	}
	triggerSourceHubMu.RUnlock()
	for _, k := range kinds {
		if policy, ok := trigger.LookupSourceKind(k); ok && s.sourceKindPolicyEnabled(ctx, policy) {
			return true
		}
	}
	return false
}

// requireAnyTriggerPresets gates the shared trigger-presets endpoints so they
// return 404 route not found when no registered preset provider's source-kind
// policy is enabled.
func (s *Server) requireAnyTriggerPresets(next http.HandlerFunc) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		if !s.anyTriggerSourcePresetsEnabled(r.Context()) {
			NotFound(w, "route")
			return
		}
		next(w, r)
	}
}

// anyTriggerSourceSettingsEnabled reports whether at least one registered
// trigger-source settings handler has its source-kind policy enabled.
func (s *Server) anyTriggerSourceSettingsEnabled(ctx context.Context) bool {
	triggerSourceHubMu.RLock()
	kinds := make([]string, 0, len(triggerSourceHubOrder))
	for _, k := range triggerSourceHubOrder {
		if triggerSourceHubRegs[k].SettingsHandler != nil {
			kinds = append(kinds, k)
		}
	}
	triggerSourceHubMu.RUnlock()
	for _, k := range kinds {
		if policy, ok := trigger.LookupSourceKind(k); ok && s.sourceKindPolicyEnabled(ctx, policy) {
			return true
		}
	}
	return false
}

// handleProjectTriggerSourcesRoutes dispatches
// /api/v1/projects/{id}/trigger-sources/{kind} to the registered per-kind
// settings handler after checking the source kind's experiment gate.
// When no registered settings source kind is enabled, all paths under
// trigger-sources return NotFound(w, "route") to avoid leaking route existence.
// When at least one settings source kind is enabled, disabled, unconfigured,
// and unknown kinds all return NotFound(w, "Trigger source") so the 404 body
// does not distinguish a disabled kind from an unknown kind.
func (s *Server) handleProjectTriggerSourcesRoutes(w http.ResponseWriter, r *http.Request, projectID, subPath string) {
	if !s.anyTriggerSourceSettingsEnabled(r.Context()) {
		NotFound(w, "route")
		return
	}
	kind, ok := strings.CutPrefix(subPath, "trigger-sources/")
	if !ok || kind == "" || strings.Contains(kind, "/") {
		NotFound(w, "Trigger source")
		return
	}
	reg, hasReg := LookupTriggerSourceHub(kind)
	if !hasReg || reg.SettingsHandler == nil {
		NotFound(w, "Trigger source")
		return
	}
	policy, hasPolicy := trigger.LookupSourceKind(kind)
	if !hasPolicy || !s.sourceKindPolicyEnabled(r.Context(), policy) {
		NotFound(w, "Trigger source")
		return
	}
	reg.SettingsHandler(s, w, r, projectID)
}

func init() {
	registerLifecycleTriggerSource()
	registerUserPresenceTriggerSource()
}

// registerLifecycleTriggerSource registers the built-in agent_lifecycle source
// kind's SourceKindPolicy and hub-layer hooks (ptone/scion#8606 P1).
func registerLifecycleTriggerSource() {
	trigger.RegisterSourceKind(store.TriggerSourceKindAgentLifecycle, trigger.SourceKindPolicy{
		ExperimentName:            experiments.LifecycleTriggers,
		RequiredExperiments:       []string{experiments.Triggers, experiments.LifecycleTriggers},
		RequiresAssociationAuth:   true,
		MatchesAnySourceID:        false,
		ReplayProtected:           true,
		MetricsLabel:              store.TriggerSourceKindAgentLifecycle,
		AuthoringSupported:        true,
		DisplayName:               "Agent lifecycle",
		FrameSourceLabel:          "Agent",
		AgentCallerSelfTargetOnly: true,
	})

	RegisterTriggerSourceHub(store.TriggerSourceKindAgentLifecycle, TriggerSourceHubRegistration{
		Authorizer: authorizeLifecycleEventSource,
		Authoring: &TriggerSourceAuthoringHooks{
			ValidateCreate:             validateLifecycleTriggerCreate,
			AuthorizeCreate:            authorizeLifecycleTriggerCreate,
			ValidateAndAuthorizeUpdate: validateAndAuthorizeLifecycleTriggerUpdate,
			ReauthorizeStored:          reauthorizeLifecycleTriggerStored,
			AuthorizeResume:            authorizeLifecycleTriggerResume,
			SourceLimitMessage:         lifecycleTriggerSourceLimitMessage,
		},
		Presets: &TriggerSourcePresetProvider{
			Catalog: &triglifecycle.PresetCatalog{},
			Compile: compileLifecycleTriggerPreset,
		},
	})
}

func compileLifecycleTriggerPreset(presetID string, fields map[string]any) (any, *TriggerPresetCompileError) {
	compiled, err := triglifecycle.CompilePreset(triglifecycle.CompilePresetRequest{
		Preset: presetID,
		Fields: fields,
	})
	if err != nil {
		var cErr *triglifecycle.PresetCompileError
		if errors.As(err, &cErr) {
			fieldErrs := make([]TriggerPresetFieldError, len(cErr.Fields))
			for i, f := range cErr.Fields {
				fieldErrs[i] = TriggerPresetFieldError{
					Field:   f.Field,
					Code:    f.Code,
					Message: f.Message,
				}
			}
			return nil, &TriggerPresetCompileError{
				Message: cErr.Message,
				Fields:  fieldErrs,
			}
		}
		return nil, &TriggerPresetCompileError{
			Message: "preset compilation failed",
		}
	}
	return compiled, nil
}

func lifecycleTriggersEnabled(s *Server) bool {
	if s == nil {
		return false
	}
	return s.experimentEnabled(experiments.Triggers) && s.experimentEnabled(experiments.LifecycleTriggers)
}

// authorizeLifecycleEventSource enforces Decision 1 (same_project_only): an
// agent_lifecycle event is authorized only while hub.lifecycle_triggers (and
// hub.triggers) is enabled and ev.SourceID == ev.ProjectID.
func authorizeLifecycleEventSource(_ context.Context, srv *Server, ev *store.TriggerEvent) (bool, error) {
	if ev == nil {
		return false, nil
	}
	if ev.SourceKind != store.TriggerSourceKindAgentLifecycle {
		return true, nil
	}
	if srv == nil || !lifecycleTriggersEnabled(srv) {
		return false, nil
	}
	projID := strings.TrimSpace(ev.ProjectID)
	return projID != "" && ev.SourceID == projID, nil
}

func validateLifecycleTriggerCreate(w http.ResponseWriter, _ *http.Request, _ *Server, reqSourceID string) bool {
	id := strings.TrimSpace(reqSourceID)
	if id != "" {
		if _, err := uuid.Parse(id); err != nil {
			ValidationError(w, "source.id for agent_lifecycle triggers must match the project ID or be omitted", nil)
			return false
		}
	}
	return true
}

func authorizeLifecycleTriggerSource(w http.ResponseWriter, srv *Server, projectID, reqSourceID string) (string, bool) {
	if !lifecycleTriggersEnabled(srv) {
		ValidationError(w, "Agent lifecycle triggers require the "+experiments.LifecycleTriggers+" experiment to be enabled", nil)
		return "", false
	}
	projID := strings.TrimSpace(projectID)
	if projID == "" {
		ValidationError(w, "project is required for agent_lifecycle triggers", nil)
		return "", false
	}
	id := strings.TrimSpace(reqSourceID)
	if id == "" || id == projID {
		return projID, true
	}
	ValidationError(w, "source.id for agent_lifecycle triggers must match the project ID or be omitted", nil)
	return "", false
}

func authorizeLifecycleTriggerCreate(w http.ResponseWriter, _ *http.Request, srv *Server, project *store.Project, reqSourceID string) (string, bool) {
	if project == nil || strings.TrimSpace(project.ID) == "" {
		ValidationError(w, "project is required for agent_lifecycle triggers", nil)
		return "", false
	}
	return authorizeLifecycleTriggerSource(w, srv, project.ID, reqSourceID)
}

func validateAndAuthorizeLifecycleTriggerUpdate(
	w http.ResponseWriter,
	_ *http.Request,
	srv *Server,
	projectID, oldSourceKind, reqSourceID string,
	matchTypesProvided bool,
) (string, bool) {
	if oldSourceKind != store.TriggerSourceKindAgentLifecycle && !matchTypesProvided {
		ValidationError(w, "match.types is required when changing source.kind to agent_lifecycle", nil)
		return "", false
	}
	return authorizeLifecycleTriggerSource(w, srv, projectID, reqSourceID)
}

func reauthorizeLifecycleTriggerStored(w http.ResponseWriter, _ *http.Request, srv *Server, projectID string, tr *store.Trigger) bool {
	if tr == nil || strings.TrimSpace(tr.SourceID) == "" {
		ValidationError(w, "source.id for agent_lifecycle triggers must match the project ID", nil)
		return false
	}
	_, ok := authorizeLifecycleTriggerSource(w, srv, projectID, tr.SourceID)
	return ok
}

func authorizeLifecycleTriggerResume(w http.ResponseWriter, _ *http.Request, srv *Server, projectID string, tr *store.Trigger) bool {
	if tr == nil || strings.TrimSpace(tr.SourceID) == "" {
		ValidationError(w, "source.id for agent_lifecycle triggers must match the project ID", nil)
		return false
	}
	_, ok := authorizeLifecycleTriggerSource(w, srv, projectID, tr.SourceID)
	return ok
}

func lifecycleTriggerSourceLimitMessage() string {
	return fmt.Sprintf("Agent lifecycle trigger source has reached the maximum of %d active triggers", store.MaxActiveTriggersPerSource)
}

// registerUserPresenceTriggerSource registers the built-in user_presence source
// kind's SourceKindPolicy and hub-layer hooks (ptone/scion#12774 PR 4).
func registerUserPresenceTriggerSource() {
	trigger.RegisterSourceKind(store.TriggerSourceKindUserPresence, trigger.SourceKindPolicy{
		ExperimentName:               experiments.PresenceTriggers,
		RequiredExperiments:          []string{experiments.Triggers, experiments.UserPresence, experiments.PresenceTriggers},
		RequiresAssociationAuth:      true,
		AlwaysCheckRecordedAuthority: true,
		MatchesAnySourceID:           false,
		ReplayProtected:              false,
		MetricsLabel:                 store.TriggerSourceKindUserPresence,
		AuthoringSupported:           true,
		DisplayName:                  "User presence",
		FrameSourceLabel:             "User presence",
		AgentCallerSelfTargetOnly:    true,
		NonDispatchMessageOnly:       true,
		HideStoredEvents:             true,
	})

	RegisterTriggerSourceHub(store.TriggerSourceKindUserPresence, TriggerSourceHubRegistration{
		Authorizer:               authorizeUserPresenceEventSource,
		RecordedAuthorityChecker: checkUserPresenceTriggerRecordedAuthority,
		Authoring: &TriggerSourceAuthoringHooks{
			ValidateCreate:                     validateUserPresenceTriggerCreate,
			AuthorizeCreate:                    authorizeUserPresenceTriggerCreate,
			ValidateAndAuthorizeUpdate:         validateAndAuthorizeUserPresenceTriggerUpdate,
			ReauthorizeStored:                  reauthorizeUserPresenceTriggerStored,
			ValidateSourceChangeWithoutActions: validateUserPresenceTriggerSourceChangeWithoutActions,
			AuthorizeResume:                    authorizeUserPresenceTriggerResume,
			SourceLimitMessage:                 userPresenceTriggerSourceLimitMessage,
		},
	})
}

func userPresenceTriggersEnabled(s *Server) bool {
	if s == nil {
		return false
	}
	return s.experimentEnabled(experiments.Triggers) &&
		s.experimentEnabled(experiments.UserPresence) &&
		s.experimentEnabled(experiments.PresenceTriggers)
}

// authorizeUserPresenceEventSource enforces fire-time audience, consent, user
// status, and project-boundary invariants for user_presence events (SEC-4):
//   - hub.triggers, hub.user_presence, and hub.presence_triggers must all be enabled.
//   - ev.SourceID must equal ev.ProjectID.
//   - target user_id must exist, have status == active, have
//     presence.visibility == shared_projects, and still be an active member of
//     ev.ProjectID.
func authorizeUserPresenceEventSource(ctx context.Context, srv *Server, ev *store.TriggerEvent) (bool, error) {
	if ev == nil {
		return false, nil
	}
	if ev.SourceKind != store.TriggerSourceKindUserPresence {
		return true, nil
	}
	if srv == nil || srv.store == nil || !userPresenceTriggersEnabled(srv) {
		return false, nil
	}
	projID := strings.TrimSpace(ev.ProjectID)
	if projID == "" || ev.SourceID != projID {
		return false, nil
	}
	userID := strings.TrimSpace(ev.Attributes["user_id"])
	if userID == "" {
		return false, nil
	}
	u, err := srv.store.GetUser(ctx, userID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) || errors.Is(err, store.ErrInvalidInput) {
			return false, nil
		}
		return false, err
	}
	if u == nil || u.Status != store.UserStatusActive {
		return false, nil
	}
	if store.EffectivePresenceVisibility(u.Preferences) != store.PresenceVisibilitySharedProjects {
		return false, nil
	}
	p, ok := srv.store.(presenceStoreProvider)
	if !ok || p == nil || p.Presence() == nil {
		return false, nil
	}
	projectIDs, err := p.Presence().ListUserActiveProjectIDs(ctx, userID)
	if err != nil {
		return false, err
	}
	return slices.Contains(projectIDs, projID), nil
}

// checkUserPresenceTriggerRecordedAuthority enforces per-trigger fire-time
// invariants for user_presence triggers (SEC-4):
//   - Every action must be a non-dispatch, non-wake message action.
//   - Recorded owner/authority must still hold ActionRead on tr.ProjectID.
//   - For agent-authored triggers, the agent must be in good standing in
//     tr.ProjectID with ScopeProjectRead and every message action must target
//     that agent itself.
func checkUserPresenceTriggerRecordedAuthority(ctx context.Context, srv *Server, tr *store.Trigger) (string, error) {
	if srv == nil || srv.store == nil || tr == nil {
		return "", errors.New("user_presence recorded authority checker unavailable")
	}
	if !userPresenceTriggersEnabled(srv) {
		return trigger.ErrFireRecordedAuthorityRefused, nil
	}
	actions, err := triggerActions(*tr)
	if err != nil || len(actions) == 0 {
		return trigger.ErrFireRecordedAuthorityRefused, nil
	}
	targetAgentIDs := make([]string, 0, len(actions))
	for _, act := range actions {
		if act.Type != store.TriggerActionMessage || trigger.ActionIsDispatchClass(act) {
			return trigger.ErrFireRecordedAuthorityRefused, nil
		}
		var p MessageEventPayload
		if err := json.Unmarshal([]byte(act.Payload), &p); err != nil || p.Wake {
			return trigger.ErrFireRecordedAuthorityRefused, nil
		}
		targetAgentIDs = append(targetAgentIDs, strings.TrimSpace(p.AgentID))
	}

	initiator := srv.scheduledInitiator(tr.InitiatorAttribution)
	if initiator.LegacyUnknown || initiator.PrincipalID == "" {
		return trigger.ErrFireRecordedAuthorityRefused, nil
	}
	rec := hubfire.RecordedAuthority{
		DefinitionKind: hubfire.DefinitionKindTrigger,
		DefinitionID:   tr.ID,
		Attribution:    tr.InitiatorAttribution,
		Ceiling:        tr.AuthorityCeiling,
	}

	switch initiator.PrincipalKind {
	case store.DelegationPrincipalAgent:
		for _, tid := range targetAgentIDs {
			if tid == "" || tid != initiator.PrincipalID {
				return trigger.ErrFireRecordedAuthorityRefused, nil
			}
		}
		if srv.authzService == nil {
			return "", errors.New("authorization service is uninitialized")
		}
		auth := FireAuthority{
			PrincipalKind:  initiator.PrincipalKind,
			PrincipalID:    initiator.PrincipalID,
			CredentialKind: initiator.CredentialKind,
			CredentialID:   initiator.CredentialID,
			Ceiling:        rec.Ceiling,
			Revision:       rec.Attribution.AuthorizationRevision,
			ProjectID:      tr.ProjectID,
			Recorded:       rec,
		}
		if err := fireRevisionCeilingConsistent(auth.CredentialKind, auth.Ceiling); err != nil {
			return trigger.ErrFireRecordedAuthorityRefused, nil
		}
		identity, err := srv.resolveFireAgent(ctx, &auth, tr.ProjectID)
		if err != nil {
			if errors.Is(err, errScheduledAuthorityDenied) || errors.Is(err, errScheduledAuthorityUnrecorded) {
				return trigger.ErrFireRecordedAuthorityRefused, nil
			}
			return "", err
		}
		agentIdent, ok := identity.(AgentIdentity)
		if !ok || !agentIdent.HasScope(ScopeProjectRead) {
			return trigger.ErrFireRecordedAuthorityRefused, nil
		}
		if standErr := srv.agentStanding(ctx, initiator.PrincipalID); standErr != nil {
			return trigger.ErrFireRecordedAuthorityRefused, nil
		}
		return "", nil

	case store.DelegationPrincipalUser:
		allowed, err := checkRecordedTriggerProjectReadAuthority(ctx, srv, tr.ProjectID, rec)
		if err != nil {
			return "", err
		}
		if !allowed {
			return trigger.ErrFireRecordedAuthorityRefused, nil
		}
		return "", nil

	default:
		return trigger.ErrFireRecordedAuthorityRefused, nil
	}
}

func validateUserPresenceTriggerCreate(w http.ResponseWriter, _ *http.Request, _ *Server, reqSourceID string) bool {
	id := strings.TrimSpace(reqSourceID)
	if id != "" {
		if _, err := uuid.Parse(id); err != nil {
			ValidationError(w, "source.id for user_presence triggers must match the project ID or be omitted", nil)
			return false
		}
	}
	return true
}

func authorizeUserPresenceTriggerSource(w http.ResponseWriter, srv *Server, projectID, reqSourceID string) (string, bool) {
	if !userPresenceTriggersEnabled(srv) {
		ValidationError(w, "User presence triggers require the "+experiments.PresenceTriggers+" experiment to be enabled", nil)
		return "", false
	}
	projID := strings.TrimSpace(projectID)
	if projID == "" {
		ValidationError(w, "project is required for user_presence triggers", nil)
		return "", false
	}
	id := strings.TrimSpace(reqSourceID)
	if id == "" || id == projID {
		return projID, true
	}
	ValidationError(w, "source.id for user_presence triggers must match the project ID or be omitted", nil)
	return "", false
}

func authorizeUserPresenceTriggerCreate(w http.ResponseWriter, _ *http.Request, srv *Server, project *store.Project, reqSourceID string) (string, bool) {
	if project == nil || strings.TrimSpace(project.ID) == "" {
		ValidationError(w, "project is required for user_presence triggers", nil)
		return "", false
	}
	return authorizeUserPresenceTriggerSource(w, srv, project.ID, reqSourceID)
}

func validateAndAuthorizeUserPresenceTriggerUpdate(
	w http.ResponseWriter,
	_ *http.Request,
	srv *Server,
	projectID, oldSourceKind, reqSourceID string,
	matchTypesProvided bool,
) (string, bool) {
	if oldSourceKind != store.TriggerSourceKindUserPresence && !matchTypesProvided {
		ValidationError(w, "match.types is required when changing source.kind to user_presence", nil)
		return "", false
	}
	return authorizeUserPresenceTriggerSource(w, srv, projectID, reqSourceID)
}

func reauthorizeUserPresenceTriggerStored(w http.ResponseWriter, _ *http.Request, srv *Server, projectID string, tr *store.Trigger) bool {
	if tr == nil || strings.TrimSpace(tr.SourceID) == "" {
		ValidationError(w, "source.id for user_presence triggers must match the project ID", nil)
		return false
	}
	_, ok := authorizeUserPresenceTriggerSource(w, srv, projectID, tr.SourceID)
	return ok
}

func validateUserPresenceTriggerSourceChangeWithoutActions(
	w http.ResponseWriter,
	_ *http.Request,
	_ string,
	_ *store.Trigger,
	oldActions []store.TriggerAction,
) bool {
	for _, act := range oldActions {
		if act.Type != store.TriggerActionMessage {
			ValidationError(w, "user_presence triggers only support non-dispatch message actions", nil)
			return false
		}
		if trigger.ActionIsDispatchClass(act) {
			ValidationError(w, "user_presence triggers do not allow dispatch-class or wake message actions", nil)
			return false
		}
		var p MessageEventPayload
		if err := json.Unmarshal([]byte(act.Payload), &p); err != nil {
			ValidationError(w, "user_presence triggers require a valid non-dispatch message action payload", nil)
			return false
		}
		if p.Wake {
			ValidationError(w, "user_presence triggers do not allow dispatch-class or wake message actions", nil)
			return false
		}
	}
	return true
}

func authorizeUserPresenceTriggerResume(w http.ResponseWriter, _ *http.Request, srv *Server, projectID string, tr *store.Trigger) bool {
	if tr == nil || strings.TrimSpace(tr.SourceID) == "" {
		ValidationError(w, "source.id for user_presence triggers must match the project ID", nil)
		return false
	}
	_, ok := authorizeUserPresenceTriggerSource(w, srv, projectID, tr.SourceID)
	return ok
}

func userPresenceTriggerSourceLimitMessage() string {
	return fmt.Sprintf("User presence trigger source has reached the maximum of %d active triggers", store.MaxActiveTriggersPerSource)
}
