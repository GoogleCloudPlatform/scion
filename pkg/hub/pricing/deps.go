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

package pricing

import (
	"net/http"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// CallerIdentity identifies the authenticated hub admin performing a pricing
// configuration mutation.
type CallerIdentity struct {
	UserID string
	Email  string
}

// Deps is everything the Hub pricing admin endpoints need from *hub.Server.
// Package hub implements it with a live view over *Server.
type Deps interface {
	// Store returns the Hub's composite store (for PricingConfigStore + WithTx).
	Store() store.Store
	// Provider returns the Hub's cached runtime PricingResolver provider.
	Provider() *Provider
	// ExperimentEnabled reports whether the named experiment is currently enabled.
	ExperimentEnabled(name string) bool
	// RequirePricingWrite checks hub.config.update permission for the caller.
	// On denial it writes the HTTP error response and returns false.
	RequirePricingWrite(w http.ResponseWriter, r *http.Request) (CallerIdentity, bool)
}
