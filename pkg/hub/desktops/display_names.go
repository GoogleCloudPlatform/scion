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

package desktops

import (
	"context"
	"fmt"
	"sort"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/desktop"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// resolvePrincipalDisplayName returns the sanitized human display name or
// agent slug for principalID. It never returns an empty string, a raw UUID,
// or private contact data: blank, identifier-shaped and email-shaped names
// collapse to the neutral "Participant" / "Agent" label through
// desktop.SanitizeDisplayName, the same sanitizer that allocates tab labels,
// so the roster, active operator summary, control requests, recipient picker
// and receiving tab always agree.
func (h *Handlers) resolvePrincipalDisplayName(ctx context.Context, principalID, principalKind string) string {
	raw := ""
	switch principalKind {
	case store.DesktopPrincipalHuman:
		if u, err := h.deps.Store().GetUser(ctx, principalID); err == nil && u != nil {
			raw = u.DisplayName
		}
	case store.DesktopPrincipalAgent:
		if ag, err := h.deps.Store().GetAgent(ctx, principalID); err == nil && ag != nil {
			raw = ag.Slug
			if strings.TrimSpace(raw) == "" {
				raw = ag.Name
			}
		}
	}
	return desktop.SanitizeDisplayName(raw, principalKind)
}

// rosterDisplayNames returns the display name for every participant row in
// participants: sanitized, then disambiguated in grant order by
// disambiguateDisplayNames. It is a pure read over the rows it is given (no
// eligibility queries, no sweep, no host revocation), so it is safe on the
// stream connect and Ask for Control paths. It is the single numbering source
// for the roster, the active operator summary, control requests and (through
// resolveViewerDisplayIdentity at stream registration) the gate's tab labels
// and recipient picker, so all four surfaces agree even when participants
// connect in a different order than they were granted. An unswept stale row
// keeps its ordinal until the next status read sweeps it. Follow-on edge, not
// solved here: removing an earlier duplicate re-numbers the roster on the next
// read while already-registered tabs keep the label they connected with.
func (h *Handlers) rosterDisplayNames(ctx context.Context, participants []*store.DesktopParticipant) map[string]string {
	rows := make([]*DesktopParticipantResponse, 0, len(participants))
	for _, p := range participants {
		rows = append(rows, &DesktopParticipantResponse{
			PrincipalID: p.PrincipalID,
			DisplayName: h.resolvePrincipalDisplayName(ctx, p.PrincipalID, p.PrincipalKind),
			CreatedAt:   p.CreatedAt,
		})
	}
	disambiguateDisplayNames(rows)
	out := make(map[string]string, len(rows))
	for _, pr := range rows {
		out[pr.PrincipalID] = pr.DisplayName
	}
	return out
}

// loadRosterDisplayNames lists d's participant rows (a single read) and
// numbers them with rosterDisplayNames.
func (h *Handlers) loadRosterDisplayNames(ctx context.Context, d *store.Desktop) (map[string]string, error) {
	raw, err := h.deps.Store().ListDesktopParticipants(ctx, d.ID)
	if err != nil {
		return nil, err
	}
	return h.rosterDisplayNames(ctx, raw), nil
}

// disambiguateDisplayNames suffixes duplicate display names (compared
// case-insensitively) with " (2)", " (3)", … in stable grant order
// (CreatedAt, then PrincipalID) so a roster never shows two identical labels
// and never falls back to raw identifiers. The first grant keeps the plain
// name. Suffixed candidates skip any label already present in the roster.
func disambiguateDisplayNames(participants []*DesktopParticipantResponse) {
	if len(participants) < 2 {
		return
	}
	order := make([]*DesktopParticipantResponse, len(participants))
	copy(order, participants)
	sort.SliceStable(order, func(i, j int) bool {
		if !order[i].CreatedAt.Equal(order[j].CreatedAt) {
			return order[i].CreatedAt.Before(order[j].CreatedAt)
		}
		return order[i].PrincipalID < order[j].PrincipalID
	})
	counts := make(map[string]int, len(order))
	for _, p := range order {
		counts[strings.ToLower(p.DisplayName)]++
	}
	taken := make(map[string]bool, len(order))
	for _, p := range order {
		taken[strings.ToLower(p.DisplayName)] = true
	}
	seen := make(map[string]int, len(order))
	for _, p := range order {
		key := strings.ToLower(p.DisplayName)
		if counts[key] < 2 {
			continue
		}
		seen[key]++
		if seen[key] == 1 {
			continue
		}
		for n := seen[key]; ; n++ {
			cand := fmt.Sprintf("%s (%d)", p.DisplayName, n)
			if !taken[strings.ToLower(cand)] {
				taken[strings.ToLower(cand)] = true
				p.DisplayName = cand
				break
			}
		}
	}
}
