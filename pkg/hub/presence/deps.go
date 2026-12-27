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

// Package presence implements Scion-wide coarse user presence leases,
// materialized state transitions, advisory-locked expiry sweeps, project-scoped
// snapshot reads, and SSE fan-out (ptone/scion#12774).
package presence

import (
	"context"
	"net/http"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	trigpresence "github.com/GoogleCloudPlatform/scion/pkg/hub/trigger/userpresence"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// State is the canonical coarse user presence state.
type State = store.PresenceState

// Reader is the narrow optional read-only interface for backend consumers
// (e.g. future Voice/Live integration; no v1 wiring required).
type Reader interface {
	GetUserState(ctx context.Context, userID string) (State, error)
}

// PresenceEvent is the closed-set JSON payload published on
// project.<projectId>.presence SSE subjects (SEC-8).
type PresenceEvent struct {
	UserID string `json:"userId"`
	State  State  `json:"state"`
}

// Deps abstracts the Hub dependencies required by the presence area package.
type Deps interface {
	Store() store.Store
	PresenceStore() store.PresenceStore
	CheckProjectRead(ctx context.Context, identity principal.Identity, proj *store.Project) bool
	ExperimentEnabled(name string) bool
	CallerIdentity(ctx context.Context) principal.Identity
	RequireWriteSession(w http.ResponseWriter, r *http.Request) (principal.UserIdentity, bool)
	RequireHumanReadSession(w http.ResponseWriter, r *http.Request) (principal.UserIdentity, bool)
	ValidateWriteOriginAndContentType(r *http.Request) (status int, code, msg string)
	PublishProjectPresence(projectID string, evt PresenceEvent)
	EnqueuePresenceTriggerEvent(ctx context.Context, ev trigpresence.BuiltEvent) error
	Now() time.Time
}
