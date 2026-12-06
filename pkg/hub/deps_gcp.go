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
	"net/http"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// gcpDeps is the live view of *Server that implements gcpServiceDeps
// (ptone/scion#4280, R2-1):
//   - reads *Server fields at call time (never snapshots);
//   - never returns a typed nil inside an interface;
//   - value receiver, zero allocations;
//   - no package state or side effects;
//   - nil *Server fails closed.
type gcpDeps struct {
	s *Server
}

var _ gcpServiceDeps = gcpDeps{}

func (d gcpDeps) Store() store.Store {
	if d.s == nil {
		return nil
	}
	return d.s.store
}

func (d gcpDeps) IAMAdmin() GCPServiceAccountAdmin {
	if d.s == nil || d.s.gcpIAMAdmin == nil {
		return nil
	}
	return d.s.gcpIAMAdmin
}

func (d gcpDeps) Config() GCPConfig {
	if d.s == nil {
		return GCPConfig{}
	}
	return GCPConfig{
		GCPProjectID:         d.s.config.GCPProjectID,
		GCPMintCapGlobal:     d.s.config.GCPMintCapGlobal,
		GCPMintCapPerProject: d.s.config.GCPMintCapPerProject,
	}
}

func (s *Server) gcpSvc() gcpService {
	return newGCPService(gcpDeps{s: s})
}

// --- Thin *Server forwarders to (*gcpService) ---

func (s *Server) handleAdminGCPQuota(w http.ResponseWriter, r *http.Request) {
	svc := s.gcpSvc()
	svc.handleAdminGCPQuota(w, r)
}
