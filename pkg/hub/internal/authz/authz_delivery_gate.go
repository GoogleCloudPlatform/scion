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

import (
	"sync"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/authzkernel"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/internal/principal"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/permissions"
)

// Delivery credential gate (ptone/scion#2228).
//
// A request whose action is ActionDeliver, or whose permission is registered
// with the deliver action, is admitted only when the credential kind is a
// member of DeliveryCredentialKinds. Decide applies the gate after resolving
// the permission and before any grant stage (role bindings, agent synthetic
// bindings, relationship candidates), so no grant path can admit a deliver
// permission for a credential kind outside the set. This covers every
// principal, including hub administrators holding a role binding.
//
// The set holds only the internal delivery credential kind,
// CredentialKindHubDelivery (ptone/scion#2228 part 2). The gate is a
// precondition for deliver, never a grant: a request that passes it needs
// every later stage to admit it.
//
// The kind is admitted together with the rest of its contract, which a
// kind-only set cannot express:
//
//   - BoundAgentID: the delivery credential names the agent it delivers
//     to, and a deliver request is denied unless BoundAgentID equals the
//     principal agent ID.
//   - Non-attestation: the delivery credential attests nothing about
//     ancestry, scopes or roles; it only restricts. It is not a source of
//     hub-attested facts for relationship evaluation.
//   - Non-substitution: holding a *.deliver permission in a role never
//     substitutes for the association, progeny or skill-default grant
//     required for the selected item. A role binding alone must not admit
//     deliver, for any credential kind, including the delivery kind; part 2
//     enforces this before its kind joins the set, and
//     TestDeliveryGate_Part2RoleDoesNotSubstituteForItemGrant pins it.
//
// Binding preconditions for any kind in this set (ptone/scion#2228 part 2
// scope), met for CredentialKindHubDelivery:
//
//   - The kind is bound to the credential type. Decide takes the gated
//     kind from the unexported delivery credential type or its
//     constructor, or rejects a request whose supplied Credential.Kind
//     does not match the identity, in the same way the principal kind is
//     cross-checked. The free request field alone never admits deliver.
//   - The F design section 4.6 deliver effect ceiling is enforced: the
//     EffectCeiling contains the exact deliver permission, and the source
//     authority is live. The generic Step 10 delegation ceiling ("the
//     delegator holds the permission") does not meet this; the
//     hub_delivery step-10 arm (hubDeliveryAdmission) does.
//
// The TestDeliveryGate_Part2* tests in authz_delivery_gate_test.go state
// these rules and cite ptone/scion#2228.
var DeliveryCredentialKinds = map[principal.CredentialKind]struct{}{
	principal.CredentialKindHubDelivery: {},
}

// DeliveryCredentialKindsMu guards DeliveryCredentialKinds: every read of
// the set (DeliveryCredentialAdmitted) takes an RLock, and every write
// (withDeliveryCredentialKinds in tests) takes the write Lock around the
// swap, so a concurrent read and write cannot race.
var DeliveryCredentialKindsMu sync.RWMutex

// DeliveryGateReason is the deny reason recorded when the gate rejects a
// request.
const DeliveryGateReason = "deliver permissions require a delivery credential"

// DeliverPermissionIDs lists the registered permissions whose action is
// deliver. Derived from the registry so a new deliver permission is gated
// without a separate list.
var DeliverPermissionIDs = func() map[string]struct{} {
	ids := map[string]struct{}{}
	for _, p := range permissions.Registry {
		if authzkernel.Action(p.Action) == authzkernel.ActionDeliver {
			ids[p.ID] = struct{}{}
		}
	}
	return ids
}()

// isDeliverRequest reports whether the request action or the resolved
// permission is a deliver operation.
func isDeliverRequest(permissionID string, action authzkernel.Action) bool {
	if action == authzkernel.ActionDeliver {
		return true
	}
	_, ok := DeliverPermissionIDs[permissionID]
	return ok
}

// DeliverRoleGrantReason is the deny reason Decide's Step 8b records when a
// role grant would otherwise admit a deliver request. A role binding, for
// any credential kind, never substitutes for the association, progeny or
// skill-default grant required for the selected item.
const DeliverRoleGrantReason = "role grants do not satisfy deliver permissions"

// excludeKernelGrantForDeliver turns a kernel allow for a deliver request
// into a deny, so Decide's Step 9 evaluates the relationship candidates
// instead of accepting the role grant. The role binding the kernel matched
// is kept in Provenance.Grants, so explain shows it, but every field
// that would otherwise name it as the granting source is cleared.
func excludeKernelGrantForDeliver(d *Decision) {
	d.Allowed = false
	d.Reason = DeliverRoleGrantReason
	d.MatchedGrant, d.RoleName, d.BindingID, d.Scope = "", "", "", ""
	if d.Provenance != nil {
		d.Provenance.StatusRestrictions = append(d.Provenance.StatusRestrictions, RestrictionProvenance{
			Kind: "delivery_item_grant", Description: DeliverRoleGrantReason, Applied: true,
		})
		d.Provenance.DenyReasons = append([]string{DeliverRoleGrantReason}, d.Provenance.DenyReasons...)
	}
}

// DeliveryCredentialAdmitted reports whether a deliver request may proceed
// to grant evaluation for the given credential kind. Non-deliver requests
// are always admitted by this gate.
func DeliveryCredentialAdmitted(permissionID string, action authzkernel.Action, kind principal.CredentialKind) bool {
	if !isDeliverRequest(permissionID, action) {
		return true
	}
	DeliveryCredentialKindsMu.RLock()
	defer DeliveryCredentialKindsMu.RUnlock()
	_, ok := DeliveryCredentialKinds[kind]
	return ok
}
