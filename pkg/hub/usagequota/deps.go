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

package usagequota

import (
	"context"
	"net/http"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// CallerIdentity identifies the authenticated hub admin performing a quota
// weight schedule mutation.
type CallerIdentity struct {
	UserID string
	Email  string
}

// Deps is everything the Hub operational-quota endpoints need from *hub.Server.
// Package hub implements it with a live view over *Server in deps_usagequota.go.
type Deps interface {
	// Store returns the Hub's composite store.
	Store() store.Store
	// ExperimentEnabled reports whether the named experiment is currently enabled.
	ExperimentEnabled(name string) bool
	// RequireQuotaUpdate checks quota.update on the hub-scoped quota target.
	// On denial it writes the HTTP error response and returns false.
	RequireQuotaUpdate(w http.ResponseWriter, r *http.Request) (CallerIdentity, bool)
	// RecordWeightAudit emits a structured audit log for a weight schedule update.
	RecordWeightAudit(ctx context.Context, actor CallerIdentity, before, after *store.QuotaWeightRevision)
}
