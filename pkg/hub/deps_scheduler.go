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

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubdeps"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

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
	_ schedulerServiceDeps  = schedulerDeps{}
	_ schedulerExecRevealer = (*execRevealer)(nil)
	_ schedulerExecRevealer = noOpExecRevealer{}
)

// noOpExecRevealer is a zero-alloc fail-closed schedulerExecRevealer returned
// when *Server or its store is nil.
type noOpExecRevealer struct{}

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

func (d schedulerDeps) AuthorizeScheduledEventRow(w http.ResponseWriter, r *http.Request, projectID string, action authzkernel.Action, row ScheduledRowView) bool {
	if d.s == nil {
		return false
	}
	return d.s.authorizeScheduledEventRow(w, r, projectID, action, &scheduledEventRow{
		attribution: row.Attribution,
		edit:        row.Edit,
	})
}

func (d schedulerDeps) NewExecRevealer(ctx context.Context) schedulerExecRevealer {
	if d.s == nil || d.s.store == nil {
		return noOpExecRevealer{}
	}
	return d.s.newExecRevealer(ctx)
}

func (s *Server) schedSvc() schedulerService {
	return newSchedulerService(schedulerDeps{s: s})
}

// --- Thin *Server forwarders to schedulerService ---

func (s *Server) getScheduledEventOutput(w http.ResponseWriter, r *http.Request, projectID, eventID string) {
	s.schedSvc().getScheduledEventOutput(w, r, projectID, eventID)
}

func (s *Server) loadScheduledEventForProject(w http.ResponseWriter, r *http.Request, projectID, eventID string) (*store.ScheduledEvent, bool) {
	return s.schedSvc().loadScheduledEventForProject(w, r, projectID, eventID)
}
