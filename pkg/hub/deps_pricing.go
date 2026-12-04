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

	hubpricing "github.com/GoogleCloudPlatform/scion/pkg/hub/pricing"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// pricingDeps implements hubpricing.Deps as a live view over *Server.
type pricingDeps struct {
	s *Server
}

var _ hubpricing.Deps = pricingDeps{}

func (d pricingDeps) Store() store.Store { return d.s.store }

func (d pricingDeps) Provider() *hubpricing.Provider { return d.s.PricingProvider() }

func (d pricingDeps) ExperimentEnabled(name string) bool { return d.s.experimentEnabled(name) }

func (d pricingDeps) RequirePricingWrite(w http.ResponseWriter, r *http.Request) (hubpricing.CallerIdentity, bool) {
	identity := GetIdentityFromContext(r.Context())
	if identity == nil {
		writeError(w, http.StatusUnauthorized, ErrCodeUnauthorized, "authentication required", nil)
		return hubpricing.CallerIdentity{}, false
	}
	user, ok := identity.(UserIdentity)
	if !ok {
		Forbidden(w)
		return hubpricing.CallerIdentity{}, false
	}
	if d.s.authzService == nil {
		Forbidden(w)
		return hubpricing.CallerIdentity{}, false
	}
	decision := d.s.authzService.Decide(r.Context(), AuthzRequest{
		Principal:  principalContextForIdentity(user),
		Credential: credentialContextForIdentity(user),
		Resource:   Resource{Type: "hub", ID: "hub"},
		Action:     ActionUpdate,
		Permission: "hub.config.update",
	})
	if !decision.Allowed {
		Forbidden(w)
		return hubpricing.CallerIdentity{}, false
	}
	return hubpricing.CallerIdentity{
		UserID: user.ID(),
		Email:  user.Email(),
	}, true
}

func (s *Server) ensurePricingInitialized() {
	s.pricingOnce.Do(func() {
		if s.pricingProvider == nil {
			s.pricingProvider = hubpricing.NewProvider(s.store)
		}
		if s.pricingHandlers == nil {
			s.pricingHandlers = hubpricing.NewHandlers(pricingDeps{s})
		}
	})
}

// PricingProvider returns the server's cached runtime pricing Resolver provider.
// Downstream Hub subsystems (such as usage ingest pricing) call
// s.PricingProvider().Current(ctx) to obtain the active (*pricing.Resolver, revision, error).
func (s *Server) PricingProvider() *hubpricing.Provider {
	s.ensurePricingInitialized()
	return s.pricingProvider
}

// CheckPricingConfigStartup inspects stored operator pricing aliases against
// the embedded pricing snapshots at Hub startup and logs any conflicts that
// would cause pricing to fail closed with pricing_config_invalid after an
// upgrade. Non-fatal so administrators can still repair the configuration via
// the Hub admin pricing API or CLI.
func (s *Server) CheckPricingConfigStartup(ctx context.Context) {
	if s.store == nil {
		return
	}
	hubpricing.CheckStartupAliases(ctx, s.store, slog.Default())
}

func (s *Server) pricingArea() *hubpricing.Handlers {
	s.ensurePricingInitialized()
	return s.pricingHandlers
}

func (s *Server) handleAdminPricingOverrides(w http.ResponseWriter, r *http.Request) {
	s.pricingArea().HandleOverrides(w, r)
}

func (s *Server) handleAdminPricingOverrideByID(w http.ResponseWriter, r *http.Request) {
	s.pricingArea().HandleOverrideByID(w, r)
}

func (s *Server) handleAdminPricingAliases(w http.ResponseWriter, r *http.Request) {
	s.pricingArea().HandleAliases(w, r)
}

func (s *Server) handleAdminPricingAliasByID(w http.ResponseWriter, r *http.Request) {
	s.pricingArea().HandleAliasByID(w, r)
}

func (s *Server) handleAdminPricingCatalog(w http.ResponseWriter, r *http.Request) {
	s.pricingArea().HandleCatalog(w, r)
}

func (s *Server) handleAdminPricingQuote(w http.ResponseWriter, r *http.Request) {
	s.pricingArea().HandleQuote(w, r)
}

func (s *Server) handleAdminPricingExport(w http.ResponseWriter, r *http.Request) {
	s.pricingArea().HandleExport(w, r)
}

func (s *Server) handleAdminPricingImport(w http.ResponseWriter, r *http.Request) {
	s.pricingArea().HandleImport(w, r)
}
