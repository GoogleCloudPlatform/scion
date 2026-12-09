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
	"net/http"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubdeps"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/source"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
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

// triggerAuthz is the narrow authorization decider consumed by triggerService.
// *AuthzService satisfies it.
type triggerAuthz interface {
	CheckAccess(ctx context.Context, identity principal.Identity, resource authzkernel.Resource, action authzkernel.Action) Decision
}

// triggerServiceDeps is the hub-side dependency boundary for triggerService
// (ptone/scion#11464, R2-3). Methods are added only when a consumer in the
// trigger handler surface calls them — no speculative methods.
//
// Production code implements this interface solely via triggerDeps in
// pkg/hub/deps_triggers.go (enforced by trigger_deps_guard_test.go).
type triggerServiceDeps interface {
	Store() store.Store
	Authz() triggerAuthz
	Callers() hubdeps.Callers
	RefuseVisitor(w http.ResponseWriter, identity principal.Identity) bool
	SourceKindPolicyEnabled(ctx context.Context, policy trigger.SourceKindPolicy) bool
	RegisteredTriggerSourcePresetKinds() []string
	LookupTriggerPresetCatalog(kind string) source.Presets
	CompileTriggerPreset(ctx context.Context, kind, projectID, presetID string, fields map[string]any) (compiled any, compileErr *TriggerPresetCompileErrorView, found bool, resolveErr error)
}

// triggerService holds trigger HTTP and authoring handlers decoupled from
// *Server via triggerServiceDeps. It is a stateless value struct; all mutable
// state stays on *Server and is read live through triggerServiceDeps. A zero
// value (nil deps) fails closed on every method.
type triggerService struct {
	d triggerServiceDeps
}

// newTriggerService constructs a triggerService backed by d. In production
// code this constructor is called solely by (*Server).triggerSvc in
// pkg/hub/deps_triggers.go (enforced by trigger_deps_guard_test.go).
func newTriggerService(d triggerServiceDeps) triggerService {
	return triggerService{d: d}
}

// identityFromContext returns the authenticated identity from ctx via
// triggerServiceDeps.Callers(), stripping typed-nil identities and failing
// closed on nil deps.
func (svc triggerService) identityFromContext(ctx context.Context) principal.Identity {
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
// via triggerServiceDeps.Callers(), stripping typed-nil identities.
func (svc triggerService) agentIdentityFromContext(ctx context.Context) principal.AgentIdentity {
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
func (svc triggerService) checkAgentReadScope(w http.ResponseWriter, r *http.Request) bool {
	if agentIdent := svc.agentIdentityFromContext(r.Context()); agentIdent != nil {
		if !agentIdent.HasScope(principal.ScopeProjectRead) {
			apierr.WriteError(w, http.StatusForbidden, apierr.ErrCodeForbidden,
				"Missing required scope: project:read", nil)
			return false
		}
	}
	return true
}
