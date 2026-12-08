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
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// schedulerServiceDeps is the hub-side dependency boundary for schedulerService
// (ptone/scion#4279, R2-2). Methods are added only when a consumer in the
// scheduler area calls them — no speculative methods.
//
// Production code implements this interface solely via schedulerDeps in
// pkg/hub/deps_scheduler.go (enforced by scheduler_deps_guard_test.go).
type schedulerServiceDeps interface {
	Store() store.Store
	Callers() hubdeps.Callers
	AuthorizeScheduledEventRow(w http.ResponseWriter, r *http.Request, projectID string, action authzkernel.Action, row firepayload.ScheduledRowView) bool
	ScheduledEventAccess(ctx context.Context, projectID string, action authzkernel.Action, row firepayload.ScheduledRowView) firepayload.ScheduledAccessView
	ListOptionsFromQuery(query url.Values) store.ListOptions
	NewExecRevealer(ctx context.Context) firepayload.Revealer
	Logger() *slog.Logger
	ScheduledInitiator(attr store.InitiatorAttribution) firepayload.ScheduledInitiator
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

// isAgentCaller reports whether the authenticated identity in ctx is an agent.
func (svc schedulerService) isAgentCaller(ctx context.Context) bool {
	if svc.d == nil {
		return false
	}
	callers := svc.d.Callers()
	if callers == nil {
		return false
	}
	id := callers.Identity(ctx)
	return !principal.IsNilIdentity(id) && id.Type() == "agent"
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
