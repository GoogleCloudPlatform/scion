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
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/messaging"
)

// divergenceBoardCaveats contains the machine-readable caveats that accompany
// every divergence board response. They are constant — the board's structural
// limitations do not change at runtime.
type divergenceBoardCaveats struct {
	Scope                   string `json:"scope"`
	ScopeDetail             string `json:"scope_detail"`
	RoutingKeyTautology     string `json:"routing_key_tautology"`
	NotGoNoGo               string `json:"not_go_no_go"`
	CounterSnapshot         string `json:"counter_snapshot"`
	ExplicitRoutingAdoption string `json:"explicit_routing_adoption"`
}

// divergenceBoardResponse is the JSON shape returned by
// GET /api/v1/admin/messaging/divergence.
type divergenceBoardResponse struct {
	HubID            string                 `json:"hub_id"`
	ProcessStartTime string                 `json:"process_start_time"`
	ProcessUptime    string                 `json:"process_uptime"`
	Matches          int64                  `json:"matches"`
	Mismatches       int64                  `json:"mismatches"`
	Comparisons      int64                  `json:"comparisons"`
	Fallbacks        int64                  `json:"fallbacks"`
	ExplicitRoutes   int64                  `json:"explicit_routes"`
	DerivedRoutes    int64                  `json:"derived_routes"`
	Caveats          divergenceBoardCaveats `json:"caveats"`
}

// caveats is the singleton caveat block. These are structural properties of
// the counter, not runtime values — they never change.
var divergenceCaveats = divergenceBoardCaveats{
	Scope:       "per_replica_since_boot",
	ScopeDetail: "These counters live in process memory and reset when the replica restarts. They reflect only this replica's traffic, identified by hub_id.",
	RoutingKeyTautology: "The matches/mismatches counters from ComputeDivergenceMatch " +
		"compare routing keys that are both derived from the same input fields " +
		"(sender, recipient, thread_id) within the same request. The old-model " +
		"routing key is built from those fields, and the new-model external_ref " +
		"was upserted from those same fields moments earlier. The comparison " +
		"therefore cannot disagree under normal conditions, and a match count " +
		"of N means N tautological comparisons, not N confirmed agreements.",
	NotGoNoGo: "This board is NOT the Tranche G go/no-go input. " +
		"The offline recomputation report is the artifact that answers " +
		"the go/no-go question.",
	CounterSnapshot: "All counters are read independently via separate atomic loads " +
		"and may not correspond to a single instant. comparisons is computed as " +
		"matches + mismatches from those independent reads, so the triple is " +
		"arithmetically consistent but not a true snapshot. Ratios derived from " +
		"these values (e.g. mismatch rate, fallback percentage) are approximate.",
	ExplicitRoutingAdoption: "explicit_routes counts CALLER ASSERTIONS ONLY — " +
		"messages whose ConversationID was named by the caller and authorized " +
		"by the handler (DEF-138 P-2). derived_routes counts messages whose " +
		"ConversationID was derived by the hub from message fields " +
		"(DeriveConversationKey) and propagated via P-3. Together they cover " +
		"the outbound agent→user path. " +
		"explicit_routes / (explicit_routes + derived_routes) is the adoption " +
		"ratio — it measures whether agents are adopting explicit conversation " +
		"routing, and it can go down.",
}

// handleAdminMessagingDivergence handles GET /api/v1/admin/messaging/divergence.
// It returns a read-only snapshot of the in-memory divergence counters with
// structural caveats about what the numbers mean and do not mean.
//
// Authorization: enforced by routeGuard via hub.diagnostics.read permission.
func (s *Server) handleAdminMessagingDivergence(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}

	// Load matches and mismatches once so that comparisons = matches + mismatches
	// is arithmetically consistent in the response. Each is an atomic load from
	// DivergenceMetrics; loading them separately means a concurrent Inc could
	// land between the two reads, but the triple is internally consistent.
	m := messaging.DivergenceMetrics
	matches := m.Matches()
	mismatches := m.Mismatches()
	fallbacks := m.Fallbacks()
	explicitRoutes := m.ExplicitRoutes()
	derivedRoutes := m.DerivedRoutes()

	writeJSON(w, http.StatusOK, divergenceBoardResponse{
		HubID:            s.HubID(),
		ProcessStartTime: s.startTime.UTC().Format(time.RFC3339),
		ProcessUptime:    time.Since(s.startTime).Round(time.Second).String(),
		Matches:          matches,
		Mismatches:       mismatches,
		Comparisons:      matches + mismatches,
		Fallbacks:        fallbacks,
		ExplicitRoutes:   explicitRoutes,
		DerivedRoutes:    derivedRoutes,
		Caveats:          divergenceCaveats,
	})
}
