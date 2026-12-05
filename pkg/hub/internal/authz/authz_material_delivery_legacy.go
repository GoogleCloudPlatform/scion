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

package authz

// Legacy fallback for launch material delivery.
//
// Launch selection (material_delivery.go) admits each project, hub and
// broker item through the delivery admission walk (HubDeliveryChainWalk),
// which needs recorded delegation provenance at every hop. Agents written
// before provenance was recorded, or whose recorded ceiling cannot carry the
// deliver permissions for a legacy reason, would lose every such item at
// their next start or restart, although they received them before. The
// fallback keeps that delivery for them, with a rate-limited Warn per item,
// until their edges are re-recorded by a later backfill.
//
// The fallback is a second, legacy-tolerant run of the same walk
// (HubDeliveryWalk with a HubDeliveryLegacyNote). It applies only when:
//
//   - the credential is a launch selection credential for a purpose
//     LegacyDeliveryFallbackPurpose names (start, restart, their provision
//     credentials, the availability probe of those); no other caller of
//     Decide gets it;
//   - every Decide step before step 10 allowed the item (the association,
//     relationship and restriction stages, explicit access constraints
//     included), and the step-10 gate conditions passed: the fallback runs
//     inside hubDeliveryAdmission, after both;
//   - the strict walk denied with a cause a legacy hop produces
//     (LegacyFallbackCauses), and the tolerant walk passes having tolerated
//     at least one legacy hop.
//
// A legacy hop is exactly one of (the cohort names are logged and reported
// by the census, authz_delivery_census.go):
//
//   - legacy_no_edge: the hop's agent has no active edge in the project;
//   - legacy_sentinel_edge: its only active edge is the delegation-edge
//     backfill's migration sentinel (user:system/migration);
//   - legacy_unadopted_edge: its only active edge has unrecorded provenance
//     (version 0, or no known effect ceiling kind), the shape older writers
//     left and that adoption excluded, legacy scheduled children with role
//     none included;
//   - legacy_adopted_readonly, legacy_adopted_baseline, legacy_adopted_capped:
//     its only active edge was written by adoption (source system_migration)
//     with a bounded ceiling that lacks the deliver permission only because
//     of the compatibility policy V1 cap or intersection: the ceiling is
//     within the V1 row of the edge's own role (legacyAdoptedCohort). The
//     cohort is keyed on the ceiling, never on the edge role: adoption
//     keeps the edge role and caps the ceiling at the lower of the edge and
//     applied roles, and intersects a child's ceiling with its adopted
//     parent's, so a full edge can carry the baseline or readonly row. The
//     cohort names the lowest V1 row the ceiling fits in (readonly, then
//     baseline); legacy_adopted_capped is a ceiling within the edge role's
//     row that fits in neither.
//
// A hop recorded from a user access token is not a legacy hop: the deliver
// permissions are intrinsic to it (UatIntrinsicPermissionIDs), so the strict
// walk admits it, exactly as for a session-created agent.
//
// Everything else is enforced as before, on the strict and tolerant walk
// alike: a held agent at any hop, a deleted, missing or held delegator or
// ancestor agent, an inactive delegator or root user, more than one active
// edge (withheld for now, with the Warn naming ceiling_provenance_ambiguous,
// and counted by the census), local-development provenance this server does
// not admit, the depth bound and cycles, and every recorded non-legacy hop's
// effect ceiling (an agent-recorded edge whose ceiling lacks the permission
// denies). A chain with no legacy hop never takes the fallback, so its provenance
// root admission (ResolveProvenanceRoot) still applies.
//
// When the walk cannot follow edges any further (legacy_no_edge,
// legacy_sentinel_edge), the hop agent's stored ancestry stands in for the
// rest of the chain (hubDeliveryLegacyAncestry): its root user must exist
// and be active, and every ancestor agent must exist, not be deleted and
// not be held. An agent without stored ancestry is denied. The root user's
// project membership is not required on the fallback (it was not before);
// a chain with no legacy hop still requires it.

import (
	"container/list"
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/agentrole"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// MaterialPurpose identifies why material selection is running. Runtime
// material reads use only the runtime-read purpose; launch-delivery purposes
// follow below.
type MaterialPurpose string

// Launch-delivery purposes (material_delivery.go). Each is authorized under
// the internal delivery credential (HubDeliveryIdentity), never under an
// agent token.
const (
	// PurposeDispatch is the material assembled for an agent start
	// (buildStartEnv at the start mint site).
	PurposeDispatch MaterialPurpose = "dispatch"
	// PurposeRestart is the material assembled for an agent restart
	// (buildStartEnv at the restart mint site).
	PurposeRestart MaterialPurpose = "restart"
	// PurposeAvailabilityProbe asks whether a key would be delivered,
	// without ever reading a value (the hub-side auth credential probe).
	PurposeAvailabilityProbe MaterialPurpose = "availability_probe"
	// PurposeProvisionCredential is the project-scope secrets the broker
	// uses as GitHub credentials to fetch the agent's gh:// skills
	// (resolveProvisionCredentials); never placed in the container.
	PurposeProvisionCredential MaterialPurpose = "provision_credential"
)

// Fallback cohorts (see the file comment).
const (
	LegacyDeliveryCohortNoEdge          = "legacy_no_edge"
	LegacyDeliveryCohortSentinelEdge    = "legacy_sentinel_edge"
	LegacyDeliveryCohortUnadoptedEdge   = "legacy_unadopted_edge"
	LegacyDeliveryCohortAdoptedBaseline = "legacy_adopted_baseline"
	LegacyDeliveryCohortAdoptedReadOnly = "legacy_adopted_readonly"
	legacyDeliveryCohortAdoptedCapped   = "legacy_adopted_capped"
)

// Fallback Warn rate limit: one line per agent, cohort and item per window,
// remembering at most legacyDeliveryLogDedupSize keys (least recently
// logged evicted first).
const (
	legacyDeliveryLogDedupWindow = time.Hour
	legacyDeliveryLogDedupSize   = 16384
)

// LegacyFallbackCauses are the strict walk's deny causes a legacy hop
// produces. A strict deny with any other cause (held agent, ambiguous
// edges, local-development provenance, an inactive delegator, a lookup
// error, the depth bound) never takes the fallback.
var LegacyFallbackCauses = map[DenyCause]bool{
	DenyCauseCeilingProvenanceMissing: true, // no edge
	DenyCauseCeilingOrphaned:          true, // sentinel edge (or a real orphan, which the tolerant walk denies again)
	DenyCauseCeilingUnrecorded:        true, // unadopted edge
	DenyCauseCeilingEffectExceeded:    true, // adopted baseline/readonly, UAT descendant
}

// legacyFallbackPermission reports whether permissionID is one the fallback
// may admit: exactly the three deliver permissions (HubDeliveryPermissionIDs).
// The step-10 gate already limits the delivery credential to them; this
// bound keeps the fallback itself from admitting any other permission
// whatever its caller.
func legacyFallbackPermission(permissionID string) bool {
	_, ok := HubDeliveryPermissionIDs[permissionID]
	return ok
}

// LegacyDeliveryFallbackPurpose reports whether launch selection for
// purpose takes the legacy fallback: the start and restart selection, the
// provision credentials sent with them for the broker's skill fetch, and
// the create-time availability probe, which must agree with what a start
// delivers.
func LegacyDeliveryFallbackPurpose(p MaterialPurpose) bool {
	switch p {
	case PurposeDispatch, PurposeRestart, PurposeProvisionCredential, PurposeAvailabilityProbe:
		return true
	}
	return false
}

// HubDeliveryLegacyNote collects the first legacy hop of a tolerant walk.
type HubDeliveryLegacyNote struct {
	cohort string
	depth  int
}

// Cohort returns the recorded legacy cohort, if any.
func (n HubDeliveryLegacyNote) Cohort() string { return n.cohort }

func (n *HubDeliveryLegacyNote) note(cohort string, depth int) {
	if n.cohort == "" {
		n.cohort, n.depth = cohort, depth
	}
}

// LegacyBoundedEdgeCohort returns the legacy cohort of a recorded bounded
// edge whose ceiling does not allow permissionID, or "" when the edge is
// not legacy (its deny stands).
//
// Only the three deliver permissions are ever tolerated
// (legacyFallbackPermission): the adopted cohort deliberately serves them
// beyond the V1 baseline and readonly rows, which never carry them (that is
// the ruled legacy gap), and nothing else may ride on it.
func LegacyBoundedEdgeCohort(edge *store.DelegationEdge, permissionID string) string {
	if !legacyFallbackPermission(permissionID) {
		return ""
	}
	if edge.SourceCredentialKind == store.SourceCredentialSystemMigration {
		return legacyAdoptedCohort(edge)
	}
	return ""
}

// legacyAdoptedCohort returns the adopted cohort of a system_migration
// bounded edge whose ceiling lacks a deliver permission, or "" when its
// ceiling is not within the compatibility policy V1 row of the edge's own
// role (it was not capped or intersected by V1, so its deny stands).
func legacyAdoptedCohort(edge *store.DelegationEdge) string {
	ids := edge.PermissionIDs
	if !withinCompatibilityV1Row(ids, agentrole.AgentRole(edge.Role)) {
		return ""
	}
	switch {
	case withinCompatibilityV1Row(ids, agentrole.AgentRoleReadOnly):
		return LegacyDeliveryCohortAdoptedReadOnly
	case withinCompatibilityV1Row(ids, agentrole.AgentRoleBaseline):
		return LegacyDeliveryCohortAdoptedBaseline
	}
	return legacyDeliveryCohortAdoptedCapped
}

// withinCompatibilityV1Row reports whether every ID in ids is in the
// compatibility policy V1 row of role, assigned service account permissions
// included. An unknown role (none included) has no row.
func withinCompatibilityV1Row(ids []string, role agentrole.AgentRole) bool {
	row, ok := permissions.CompatibilityCeiling(permissions.CompatibilityPolicyV1, string(role), true)
	if !ok {
		return false
	}
	in := make(map[string]bool, len(row))
	for _, id := range row {
		in[id] = true
	}
	for _, id := range ids {
		if !in[id] {
			return false
		}
	}
	return true
}

// hubDeliveryLegacyAncestry ends a tolerant walk at agentID, whose chain
// cannot be followed by edges: the agent's stored ancestry stands in for
// the rest of the chain. The root user (position 0) must exist and be
// active; every ancestor agent (later positions) must exist, not be
// deleted and not be held. deny and failClosed are the walk's.
func (a *AuthzService) hubDeliveryLegacyAncestry(
	ctx context.Context,
	agentID string,
	deny func(string, DenyCause) (bool, string, DenyCause),
	failClosed func(error) (bool, string, DenyCause),
) (bool, string, DenyCause) {
	ag, err := a.store.GetAgent(ctx, agentID)
	if err != nil {
		return failClosed(fmt.Errorf("agent %s lookup: %w", agentID, err))
	}
	if ag == nil || !ag.DeletedAt.IsZero() {
		return deny(fmt.Sprintf("agent %s is not live", agentID), DenyCauseCeilingOrphaned)
	}
	if len(ag.Ancestry) == 0 || ag.Ancestry[0] == "" {
		return deny(fmt.Sprintf("legacy fallback: agent %s has no stored ancestry", agentID), DenyCauseCeilingProvenanceMissing)
	}
	for i, id := range ag.Ancestry {
		typ := store.DelegationPrincipalAgent
		if i == 0 {
			typ = store.DelegationPrincipalUser
		}
		live, status, err := a.hubDeliveryDelegatorLiveness(ctx, typ, id)
		if err != nil {
			return failClosed(err)
		}
		switch live {
		case hdDelegatorLive:
		case hdDelegatorHeld:
			return deny(fmt.Sprintf("ancestor agent %s is held", id), DenyCauseCeilingOrphaned)
		case hdDelegatorInactive:
			return deny(fmt.Sprintf("root user %s is %s", id, status), DenyCauseCeilingDelegatorLacksPermission)
		default:
			return deny(fmt.Sprintf("ancestor %s is not live", id), DenyCauseCeilingOrphaned)
		}
	}
	return true, "delivery legacy ancestry passed", ""
}

// hubDeliveryLegacyFallback is the legacy fallback for one permission (see
// the file comment). strict is the strict admission's deny; it is returned
// unchanged unless the tolerant walk passes with a legacy hop.
func (a *AuthzService) hubDeliveryLegacyFallback(
	ctx context.Context,
	h *HubDeliveryIdentity,
	permissionID string,
	agentID string,
	strict hubDeliveryAdmissionOutcome,
	explain *[]DecisionStep,
) hubDeliveryAdmissionOutcome {
	if !LegacyFallbackCauses[strict.cause] || !legacyFallbackPermission(permissionID) {
		return strict
	}
	var (
		note HubDeliveryLegacyNote
		obs  hubDeliveryWalkObservation
	)
	ok, _, _ := a.hubDeliveryWalkObserved(ctx, agentID, h.deliveryProjectID, permissionID, nil, &note, &obs)
	if !ok || note.cohort == "" {
		return strict
	}
	reason := "delivery legacy fallback: " + note.cohort
	if note.depth > 0 {
		reason += fmt.Sprintf(" at depth %d", note.depth)
	}
	if explain != nil {
		*explain = append(*explain, DecisionStep{Step: "delegation_ceiling_delivery_legacy_fallback", Detail: reason})
	}
	return hubDeliveryAdmissionOutcome{ok: true, reason: reason, legacyCohort: note.cohort, uatIntrinsic: obs.uatIntrinsic}
}

// DeliveryLogDedup remembers recently logged keys for the fallback Warn: a
// key logged within window is not logged again. It holds at most max keys;
// when full it evicts the least recently logged key, so a hub with more
// keys than max degrades to re-logging only its oldest items, never to
// clearing everything.
type DeliveryLogDedup struct {
	mu     sync.Mutex
	max    int
	window time.Duration
	order  *list.List // front = most recently logged; values are *deliveryLogEntry
	byKey  map[string]*list.Element
}

// OrderLen returns the number of entries in the dedup LRU order list.
func (d *DeliveryLogDedup) OrderLen() int {
	if d == nil {
		return 0
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return d.order.Len()
}

// KeyCount returns the number of keys currently tracked in the dedup map.
func (d *DeliveryLogDedup) KeyCount() int {
	if d == nil {
		return 0
	}
	d.mu.Lock()
	defer d.mu.Unlock()
	return len(d.byKey)
}

// LegacyDeliveryLogFirst reports whether dedupKey has not been logged within
// the legacy-delivery warning dedup window (returning true when no dedup
// limiter is configured).
func (a *AuthzService) LegacyDeliveryLogFirst(dedupKey string, now time.Time) bool {
	if a == nil || a.legacyDeliveryLog == nil {
		return true
	}
	return a.legacyDeliveryLog.First(dedupKey, now)
}

type deliveryLogEntry struct {
	key string
	at  time.Time
}

func NewDeliveryLogDedup(max int, window time.Duration) *DeliveryLogDedup {
	return &DeliveryLogDedup{max: max, window: window, order: list.New(), byKey: make(map[string]*list.Element)}
}

// First reports whether key was not logged within the window, and records
// it as logged at now when so.
func (d *DeliveryLogDedup) First(key string, now time.Time) bool {
	d.mu.Lock()
	defer d.mu.Unlock()
	if el, ok := d.byKey[key]; ok {
		e := el.Value.(*deliveryLogEntry)
		if now.Sub(e.at) < d.window {
			return false
		}
		e.at = now
		d.order.MoveToFront(el)
		return true
	}
	d.byKey[key] = d.order.PushFront(&deliveryLogEntry{key: key, at: now})
	for d.order.Len() > d.max {
		oldest := d.order.Back()
		d.order.Remove(oldest)
		delete(d.byKey, oldest.Value.(*deliveryLogEntry).key)
	}
	return true
}
