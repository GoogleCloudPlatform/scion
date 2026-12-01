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

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/hubdeps"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
)

// baseDeps is the live view of *Server that implements every hubdeps
// capability. Rules (P3-1 §2.2): read at call time, never snapshot; never
// return a typed nil inside an interface; call the original function; no
// side effects; no package state; value receiver (zero alloc).
type baseDeps struct {
	s *Server //nolint:unused // reserved for A4/R2 getters (design §3.2.2)
}

var (
	_ hubdeps.Attestor = baseDeps{}
	_ hubdeps.Callers  = baseDeps{}
)

func (baseDeps) AncestryIsHubAttested(id principal.Identity) bool { return AncestryIsHubAttested(id) }
func (baseDeps) Identity(ctx context.Context) principal.Identity  { return GetIdentityFromContext(ctx) }
func (baseDeps) User(ctx context.Context) principal.UserIdentity {
	return GetUserIdentityFromContext(ctx)
}
