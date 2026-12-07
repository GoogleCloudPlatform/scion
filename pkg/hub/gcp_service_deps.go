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

import "github.com/GoogleCloudPlatform/scion/pkg/store"

// GCPConfig is a per-call value snapshot of the ServerConfig fields consumed
// by gcpService. It is built fresh on each Config() call so tests that mutate
// Server.config after New() are observed immediately.
type GCPConfig struct {
	GCPProjectID         string
	GCPMintCapGlobal     int
	GCPMintCapPerProject int
}

// gcpServiceDeps is the hub-side dependency boundary for gcpService
// (ptone/scion#4280, R2-1). Methods are added only when a consumer in the
// moved GCP cluster calls them.
//
// Production code implements this interface solely via gcpDeps in
// pkg/hub/deps_gcp.go (enforced by gcp_deps_guard_test.go).
type gcpServiceDeps interface {
	Store() store.Store
	IAMAdmin() GCPServiceAccountAdmin
	Config() GCPConfig
}

// gcpService holds GCP identity and quota handlers decoupled from *Server via
// gcpServiceDeps. It is a stateless value struct; all mutable state stays on
// *Server and is read live through gcpServiceDeps. A nil receiver or nil deps
// fails closed on every method.
type gcpService struct {
	d gcpServiceDeps
}

// newGCPService constructs a gcpService backed by d. In production code this
// constructor is called solely by (*Server).gcpSvc in pkg/hub/deps_gcp.go
// (enforced by gcp_deps_guard_test.go).
func newGCPService(d gcpServiceDeps) gcpService {
	return gcpService{d: d}
}
