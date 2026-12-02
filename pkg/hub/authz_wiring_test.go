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
	"log/slog"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// newTestAuthzServiceWith builds a standalone AuthzService for hub tests over
// newAuthzServiceWith, so tests can supply construction-time wiring without
// relying on post-construction mutators.
func newTestAuthzServiceWith(s store.Store, logger *slog.Logger, w authzWiring) *AuthzService {
	return newAuthzServiceWith(s, logger, w)
}

// setDevLocalAuthorityEnabled updates the server's dev-local authority flag
// for hub tests. Production code sets Server.devLocalAuthority once in
// Server.New and never mutates it afterwards.
func (s *Server) setDevLocalAuthorityEnabled(enabled bool) {
	s.devLocalAuthority.Store(enabled)
}

// setAuthzTestAdminTier is a test-only helper for tests that toggle the admin
// test-identity tier switch on an existing Server's AuthzService mid-test.
// Production code wires this exclusively at construction via authzWiring.
func setAuthzTestAdminTier(svc *AuthzService, enabled func(kind string) bool, now func() time.Time) {
	c := svc.kindCache()
	if c == nil {
		return
	}
	c.mu.Lock()
	c.adminTier = enabled
	c.now = now
	c.mu.Unlock()
}
