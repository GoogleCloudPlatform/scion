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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/config"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/authzop"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/brokersettings"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/desktops"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// ---------------------------------------------------------------------------
// Broker settings API types (design.md §5.4)
// ---------------------------------------------------------------------------

// EffectiveSetting is the resolved value of one broker-settings key plus the
// precedence step that produced it (design.md §5.2, §5.9).
type EffectiveSetting struct {
	// Value is nil only when effectiveBrokerLimit itself errors (a store
	// failure) — Source is then "" too. Every other outcome, including "no
	// quota service configured" and "no matching limit definition" (both
	// reported as Source "unlimited"), resolves to a concrete number: a
	// resolved-but-unlimited value is 0, not omitted, so the UI can always
	// show a number next to Source.
	Value  *int64 `json:"value"`
	Source string `json:"source"`
	// Count is the current active-reservation count for this key (nil when
	// resolution failed or the key isn't quota-backed). It is the same
	// CountActiveReservations value Reserve itself counts against, shared
	// via brokerCapacity (design.md §5.9, AC-P2-9/AC-P2-10) — the broker
	// detail page must render this rather than compute its own count from a
	// visibility-filtered agent list.
	Count *int64 `json:"count,omitempty"`
	// Inherited is what Value/Source would be if this key's own broker
	// setting were cleared — the entitlement-engine resolution (bindings,
	// then the hub-wide default), skipping the broker-override precedence
	// step. It is populated in every state, including while an override is
	// currently active, so the UI can always label "Use hub default (N)"
	// (or the entitlement value) correctly — not just after the override is
	// cleared (design.md §5.6, review round 2, R2).
	Inherited InheritedSetting `json:"inherited"`
}

// InheritedSetting is EffectiveSetting.Inherited's shape: a value/source pair
// with no Count of its own (usage is about the currently active setting,
// regardless of what clearing it would fall back to).
type InheritedSetting struct {
	// Value is nil only when resolution errors; Source is then "" too.
	Value  *int64 `json:"value"`
	Source string `json:"source"`
}

// BrokerSettingsEffective holds the effective value for every registered
// broker-settings key. New keys get a new field here alongside a new field
// on store.BrokerSettings and a new brokersettings.KeyDef.
type BrokerSettingsEffective struct {
	MaxAgents EffectiveSetting `json:"maxAgents"`
}

// brokerSettingsCapabilities reports, per key, whether the caller may write
// it — design.md §5.4's `_capabilities` shape. Kept local to this file
// rather than reusing the generic Capabilities{Actions} type: the broker
// settings document is keyed, not action-keyed, and per-key growth
// (design.md §5.1) fits a bool-per-key map better as new keys are added.
type brokerSettingsCapabilities struct {
	// Update reports whether the caller can write maxAgents (quota.update).
	// Kept unchanged for backward compatibility with existing capacity
	// callers; per-key capabilities live in Keys.
	Update bool `json:"update"`
	// Keys reports write capability per registered broker-settings key.
	Keys map[string]bool `json:"keys,omitempty"`
}

// BrokerSettingsResponse is the GET/PATCH/PUT response body.
type BrokerSettingsResponse struct {
	BrokerID  string                  `json:"brokerId"`
	Settings  store.BrokerSettings    `json:"settings"`
	Effective BrokerSettingsEffective `json:"effective"`
	Revision  int64                   `json:"revision"`
	UpdatedBy string                  `json:"updatedBy,omitempty"`
	// Updated is nil when the broker has no settings row yet (no write has
	// ever happened, so there is no timestamp to report).
	Updated      *time.Time                 `json:"updated,omitempty"`
	Capabilities brokerSettingsCapabilities `json:"_capabilities"`
}

// brokerSettingsPutRequest is the PUT/PATCH request body. Settings is decoded
// as a raw map, not directly into store.BrokerSettings, so that a key absent
// from the brokersettings registry can be rejected with 400 rather than
// silently dropped (encoding/json ignores unknown struct fields by default).
type brokerSettingsPutRequest struct {
	Settings         map[string]json.RawMessage `json:"settings"`
	ExpectedRevision int64                      `json:"expectedRevision"`
}

// ---------------------------------------------------------------------------
// Handler
// ---------------------------------------------------------------------------

// handleBrokerSettings handles GET/PATCH/PUT /api/v1/runtime-brokers/{id}/settings
// (ptone/scion#2061 P2, ptone/scion#2177, ptone/scion#12041).
func (s *Server) handleBrokerSettings(w http.ResponseWriter, r *http.Request, brokerID string) {
	switch r.Method {
	case http.MethodGet:
		s.handleGetBrokerSettings(w, r, brokerID)
	case http.MethodPut, http.MethodPatch:
		s.handlePutBrokerSettings(w, r, brokerID)
	default:
		MethodNotAllowed(w, http.MethodGet, http.MethodPut, http.MethodPatch)
	}
}

// handleGetBrokerSettings returns the settings document and effective values
// for the broker at the given path segment. Requires broker.read. 404 if the
// broker doesn't exist; settings={} and revision=0 when the broker has no
// settings row.
func (s *Server) handleGetBrokerSettings(w http.ResponseWriter, r *http.Request, pathBrokerID string) {
	ctx := r.Context()

	broker, err := s.store.GetRuntimeBroker(ctx, pathBrokerID)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	if !s.authorize(w, r, brokerResource(broker), ActionRead) {
		return
	}

	// Use the canonical ID the lookup resolved to, not the raw path segment:
	// GetRuntimeBroker's UUID parsing accepts uppercase/braced/urn forms, and
	// every other reader/writer of broker settings (Reserve, the providers
	// listing) keys off store.RuntimeBroker.ID. Keying this handler off the
	// raw segment instead would silently write/read a different row than the
	// one enforcement uses.
	brokerID := broker.ID

	rec, err := s.store.GetBrokerSettings(ctx, brokerID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		writeErrorFromErr(w, err, "")
		return
	}

	writeJSON(w, http.StatusOK, s.buildBrokerSettingsResponse(r, broker, rec))
}

// handlePutBrokerSettings handles PUT (full replace) and PATCH (merge) on the
// settings document for the broker at the given path segment. Every present
// key must be a known brokersettings key (400 otherwise) and pass its own
// validation (400).
//
// On PUT, omitted keys are cleared (full replace), so the permission check
// runs over the keys that actually change between the stored document and the
// new one. On PATCH, omitted keys are preserved untouched from the stored
// document and do not require those keys' permissions. A no-op write (zero
// changed keys) requires write permission on at least one registered key so
// read-only callers still receive 403. Optimistic concurrency (409 on a stale
// expectedRevision, with the current record in the body).
func (s *Server) handlePutBrokerSettings(w http.ResponseWriter, r *http.Request, pathBrokerID string) {
	ctx := r.Context()
	isPatch := r.Method == http.MethodPatch

	broker, err := s.store.GetRuntimeBroker(ctx, pathBrokerID)
	if err != nil {
		writeErrorFromErr(w, err, "")
		return
	}
	// GET-level read access is a precondition for writing at all; the
	// per-key, diff-based permission check below is the real write gate.
	if !s.authorize(w, r, brokerResource(broker), ActionRead) {
		return
	}

	// See handleGetBrokerSettings: always key store calls off the canonical
	// ID, never the raw path segment.
	brokerID := broker.ID

	var req brokerSettingsPutRequest
	if err := readJSON(r, &req); err != nil {
		BadRequest(w, "Invalid request body: "+err.Error())
		return
	}

	// Parse and validate every present key first (400s only — no permission
	// checks yet, since permission is decided by what *changes*, computed
	// below against the currently stored document).
	var (
		hasMaxAgents        bool
		parsedMaxAgents     *int64
		hasKSAMappings      bool
		parsedKSAMappings   map[string]string
		hasDesktopDrain     bool
		parsedDesktopDrain  bool
		hasDesktopBudget    bool
		parsedDesktopBudget *store.BrokerDesktopBudget
	)
	for key, raw := range req.Settings {
		if _, ok := brokersettings.Lookup(key); !ok {
			BadRequest(w, fmt.Sprintf("unknown broker setting %q", key))
			return
		}
		switch key {
		case brokersettings.MaxAgents.Name:
			var value *int64
			if err := json.Unmarshal(raw, &value); err != nil {
				BadRequest(w, fmt.Sprintf("invalid value for %q: must be a number or null", key))
				return
			}
			if err := brokersettings.ValidateMaxAgents(value); err != nil {
				BadRequest(w, err.Error())
				return
			}
			hasMaxAgents = true
			parsedMaxAgents = value
		case brokersettings.KubernetesServiceAccountMappings.Name:
			var mappings map[string]string
			if err := json.Unmarshal(raw, &mappings); err != nil {
				BadRequest(w, fmt.Sprintf("invalid value for %q: must be an object mapping strings to strings or null", key))
				return
			}
			mappings = brokersettings.NormalizeKubernetesServiceAccountMappings(mappings)
			if len(mappings) > 0 && (broker.RuntimeTarget == nil || broker.RuntimeTarget.Type != config.RuntimeTargetTypeKubernetes) {
				BadRequest(w, "kubernetesServiceAccountMappings is only supported for Kubernetes Runtime Brokers")
				return
			}
			if err := brokersettings.ValidateKubernetesServiceAccountMappings(mappings); err != nil {
				BadRequest(w, err.Error())
				return
			}
			hasKSAMappings = true
			parsedKSAMappings = mappings
		case brokersettings.DesktopDrain.Name:
			// null clears the drain, as for every other key.
			var value *bool
			if err := json.Unmarshal(raw, &value); err != nil {
				BadRequest(w, fmt.Sprintf("invalid value for %q: must be a boolean or null", key))
				return
			}
			hasDesktopDrain = true
			parsedDesktopDrain = value != nil && *value
		case brokersettings.DesktopBudget.Name:
			var value *store.BrokerDesktopBudget
			dec := json.NewDecoder(bytes.NewReader(raw))
			dec.DisallowUnknownFields()
			if err := dec.Decode(&value); err != nil {
				BadRequest(w, fmt.Sprintf("invalid value for %q: must be a desktop budget object or null", key))
				return
			}
			if err := brokersettings.ValidateDesktopBudget(value); err != nil {
				BadRequest(w, err.Error())
				return
			}
			hasDesktopBudget = true
			parsedDesktopBudget = value
		}
	}

	current, err := s.store.GetBrokerSettings(ctx, brokerID)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		writeErrorFromErr(w, err, "")
		return
	}
	currentRev := int64(0)
	var oldSettings store.BrokerSettings
	if current != nil {
		currentRev = current.Revision
		oldSettings = current.Settings
	}

	// Build the candidate document: PATCH preserves omitted keys from
	// oldSettings; PUT replaces the entire document.
	var newSettings store.BrokerSettings
	if isPatch {
		newSettings = store.BrokerSettings{
			MaxAgents:                        oldSettings.MaxAgents,
			KubernetesServiceAccountMappings: brokersettings.NormalizeKubernetesServiceAccountMappings(oldSettings.KubernetesServiceAccountMappings),
			DesktopDrain:                     oldSettings.DesktopDrain,
			DesktopBudget:                    oldSettings.DesktopBudget,
		}
		if hasMaxAgents {
			newSettings.MaxAgents = parsedMaxAgents
		}
		if hasKSAMappings {
			newSettings.KubernetesServiceAccountMappings = parsedKSAMappings
		}
		if hasDesktopDrain {
			newSettings.DesktopDrain = parsedDesktopDrain
		}
		if hasDesktopBudget {
			newSettings.DesktopBudget = parsedDesktopBudget
		}
	} else {
		newSettings = store.BrokerSettings{
			MaxAgents:                        parsedMaxAgents,
			KubernetesServiceAccountMappings: parsedKSAMappings,
			DesktopDrain:                     parsedDesktopDrain,
			DesktopBudget:                    parsedDesktopBudget,
		}
	}

	// R1 (review round 2): the permission diff below is only a valid
	// authorization decision for the document expectedRevision claims to
	// replace. Reject a mismatch here, before authorization, rather than
	// letting a caller declare a revision that doesn't match what was just
	// read — otherwise the diff could be computed against a stale
	// snapshot while a same-numbered concurrent write lands underneath,
	// letting the write proceed against content it was never authorized
	// against. The store's own CAS (below) still independently guards the
	// narrower remaining window between this read and the actual write:
	// if the revision has moved again by then, that write fails with a
	// plain 409, never a bypass.
	if req.ExpectedRevision != currentRev {
		writeJSON(w, http.StatusConflict, map[string]interface{}{
			"error":   ErrCodeRevisionConflict,
			"message": "Broker settings were modified concurrently. Refresh and retry.",
			"current": s.buildBrokerSettingsResponse(r, broker, current),
		})
		return
	}

	// Authorize each changed key against its own (Permission, Target,
	// CredentialPolicy). For a no-op write (0 changed keys), require write
	// permission on at least one registered key so read-only callers still
	// receive 403.
	changed := changedBrokerSettingsKeys(oldSettings, newSettings)
	if !authorizeBrokerSettingsWriteForBroker(s, w, r, broker, changed, isPatch) {
		return
	}

	// C1 (review round 2): nothing changed, so skip the write entirely —
	// no revision bump, no updatedBy rewrite (which would misattribute an
	// admin-set value to whoever merely re-sent it), no audit event, and
	// no empty row created for a broker that never had one.
	if len(changed) == 0 {
		writeJSON(w, http.StatusOK, s.buildBrokerSettingsResponse(r, broker, current))
		return
	}

	updatedBy := ""
	if identity := GetIdentityFromContext(ctx); identity != nil {
		updatedBy = identity.ID()
	}

	rec, err := s.store.PutBrokerSettings(ctx, brokerID, newSettings, req.ExpectedRevision, updatedBy)
	if err != nil {
		if errors.Is(err, store.ErrRevisionConflict) {
			latest, getErr := s.store.GetBrokerSettings(ctx, brokerID)
			if getErr != nil && !errors.Is(getErr, store.ErrNotFound) {
				RuntimeError(w, "Failed to load current broker settings")
				return
			}
			writeJSON(w, http.StatusConflict, map[string]interface{}{
				"error":   ErrCodeRevisionConflict,
				"message": "Broker settings were modified concurrently. Refresh and retry.",
				"current": s.buildBrokerSettingsResponse(r, broker, latest),
			})
			return
		}
		writeErrorFromErr(w, err, "")
		return
	}

	s.emitMutationAudit(ctx, &store.MutationAuditRecord{
		MutationType: "broker_settings_update",
		TargetType:   "runtime_broker",
		TargetID:     brokerID,
	})

	// Push the persisted drain to the co-located desktop provider's local
	// gate (ptone/scion#12807). The settings document stays authoritative:
	// desktop placement re-reads it on every create, so a missed push can
	// only make the local gate stricter, never looser.
	if oldSettings.DesktopDrain != newSettings.DesktopDrain {
		if dc, ok := s.desktopBrokerAdapter.(desktops.DrainController); ok {
			dc.SetBrokerDraining(brokerID, newSettings.DesktopDrain)
		}
	}
	// A changed (added, removed or re-added) budget reconciles the broker's
	// charges before its next admission, so desktops placed before the
	// budget existed are charged first (ptone/scion#13027).
	if s.desktopBudgetLedger != nil {
		for _, key := range changed {
			if key.Name == brokersettings.DesktopBudget.Name {
				s.desktopBudgetLedger.InvalidateBroker(brokerID)
			}
		}
	}

	writeJSON(w, http.StatusOK, s.buildBrokerSettingsResponse(r, broker, rec))
}

// changedBrokerSettingsKeys returns the registry KeyDef for every field that
// differs between oldSettings and newSettings.
func changedBrokerSettingsKeys(oldSettings, newSettings store.BrokerSettings) []brokersettings.KeyDef {
	return brokersettings.ChangedKeys(oldSettings, newSettings)
}

// brokerSettingsWritePermission is the hub-quota write permission required for
// maxAgents and legacy no-broker authorization checks.
const brokerSettingsWritePermission = "quota.update"

// brokerSettingsTarget is the hub-scoped quota target checked for
// ScopeHubQuota keys (e.g. maxAgents). A user access token is admitted only
// with the permission's selector on a hub boundary.
func brokerSettingsTarget() Resource {
	return hubScopedResource("quota", "hub")
}

// brokerSettingsTestAdminRefused reports whether the test-admin policy refuses
// a broker-scoped settings write by actor on broker. A test identity with an
// admin role may update broker-scoped settings only on a broker it registered.
func brokerSettingsTestAdminRefused(s *Server, ctx context.Context, broker *store.RuntimeBroker, actor UserIdentity) bool {
	return broker != nil && broker.CreatedBy != actor.ID() && s.testAdminPolicyRefuses(ctx, "broker_settings_handlers.go:brokerSettingsTestAdminRefused")
}

// canWriteBrokerSettings reports whether identity holds permission on
// brokerSettingsTarget, without writing an HTTP response.
func (s *Server) canWriteBrokerSettings(ctx context.Context, identity Identity, permission string) bool {
	if identity == nil || s.authzService == nil || permission == "" {
		return false
	}
	decision := s.authzService.Decide(ctx, AuthzRequest{
		Principal:  principalContextForIdentity(identity),
		Credential: credentialContextForIdentity(identity),
		Resource:   brokerSettingsTarget(),
		Action:     ActionUpdate,
		Permission: permission,
	})
	return decision.Allowed
}

// canWriteBrokerSettingKey reports whether identity holds def's declared
// write permission on the hub-scoped target, without writing an HTTP response.
func (s *Server) canWriteBrokerSettingKey(ctx context.Context, identity Identity, def brokersettings.KeyDef) bool {
	return canWriteBrokerSettingKeyForBroker(s, ctx, identity, nil, def)
}

// canWriteBrokerSettingKeyForBroker reports whether identity may write def on
// broker without writing an HTTP response. Used for _capabilities.keys and
// no-op write authorization.
func canWriteBrokerSettingKeyForBroker(s *Server, ctx context.Context, identity Identity, broker *store.RuntimeBroker, def brokersettings.KeyDef) bool {
	if identity == nil || s.authzService == nil || def.Permission == "" {
		return false
	}
	switch def.Scope {
	case brokersettings.ScopeBroker:
		if broker == nil {
			return false
		}
		actor, ok := identity.(UserIdentity)
		if !ok || !sessionCredentialAllowed(ctx) {
			return false
		}
		if brokerSettingsTestAdminRefused(s, ctx, broker, actor) {
			return false
		}
		decision := s.authzService.Decide(ctx, AuthzRequest{
			Principal:  principalContextForIdentity(identity),
			Credential: credentialContextForIdentity(identity),
			Resource:   brokerResource(broker),
			Action:     ActionUpdate,
			Permission: def.Permission,
		})
		return decision.Allowed
	default:
		return s.canWriteBrokerSettings(ctx, identity, def.Permission)
	}
}

// authorizeBrokerSettingsWrite authorizes hub-scoped broker settings writes
// (retaining the 3-argument signature used by unit tests).
func (s *Server) authorizeBrokerSettingsWrite(w http.ResponseWriter, r *http.Request, changed []brokersettings.KeyDef) bool {
	return authorizeBrokerSettingsWriteForBroker(s, w, r, nil, changed, false)
}

// authorizeBrokerSettingsWriteForBroker authorizes a broker settings PUT/PATCH
// whose changed keys are changed. Each changed key is checked against its own
// (Permission, Target, CredentialPolicy):
//   - ScopeHubQuota (and custom test KeyDefs with empty Scope): permission on
//     hubScopedResource("quota", "hub"), session JWT or scoped UAT.
//   - ScopeBroker: interactive session or dev credential (ReasonGovernancePending),
//     test-admin policy containment when broker.CreatedBy != actor.ID(), and
//     permission on brokerResource(broker).
//
// For a no-op write (len(changed) == 0):
//   - PUT preserves the legacy requirement of quota.update on the hub-scoped
//     quota target;
//   - PATCH requires write capability on at least one registered key so
//     read-only callers still receive 403 while both quota admins and broker
//     owners can send idempotent patches.
func authorizeBrokerSettingsWriteForBroker(s *Server, w http.ResponseWriter, r *http.Request, broker *store.RuntimeBroker, changed []brokersettings.KeyDef, isPatch bool) bool {
	ctx := r.Context()
	identity := GetIdentityFromContext(ctx)
	if identity == nil {
		Unauthorized(w)
		return false
	}

	if len(changed) == 0 {
		if !isPatch || broker == nil {
			if !s.canWriteBrokerSettings(ctx, identity, brokerSettingsWritePermission) {
				logAuthzDenial(r, identity, brokerSettingsTarget(), ActionUpdate, "missing "+brokerSettingsWritePermission)
				Forbidden(w)
				return false
			}
			return true
		}
		for _, def := range brokersettings.All() {
			if canWriteBrokerSettingKeyForBroker(s, ctx, identity, broker, def) {
				return true
			}
		}
		logAuthzDenial(r, identity, brokerResource(broker), ActionUpdate, "missing broker settings write permission")
		Forbidden(w)
		return false
	}

	for _, def := range changed {
		switch def.Scope {
		case brokersettings.ScopeBroker:
			actor, ok := s.requireSessionCredentialFor(w, ctx, authzop.ReasonGovernancePending)
			if !ok {
				return false
			}
			if brokerSettingsTestAdminRefused(s, ctx, broker, actor) {
				logAuthzDenial(r, identity, brokerResource(broker), ActionUpdate, "test-admin policy")
				Forbidden(w)
				return false
			}
			if broker == nil || s.authzService == nil {
				Forbidden(w)
				return false
			}
			decision := s.authzService.Decide(ctx, AuthzRequest{
				Principal:  principalContextForIdentity(identity),
				Credential: credentialContextForIdentity(identity),
				Resource:   brokerResource(broker),
				Action:     ActionUpdate,
				Permission: def.Permission,
			})
			if !decision.Allowed {
				logAuthzDenial(r, identity, brokerResource(broker), ActionUpdate, "missing "+def.Permission)
				Forbidden(w)
				return false
			}
		default:
			if !s.canWriteBrokerSettings(ctx, identity, def.Permission) {
				logAuthzDenial(r, identity, brokerSettingsTarget(), ActionUpdate, "missing "+def.Permission)
				Forbidden(w)
				return false
			}
		}
	}
	return true
}

// buildBrokerSettingsResponse assembles the GET/PATCH/PUT response for broker.
// rec is nil when the broker has no settings row (settings={}, revision=0).
// The effective value comes from brokerCapacity (broker_capacity.go), the
// same read model the providers listing and Reserve use (AC-P2-10); this
// never fails the request outright — a resolution failure just leaves
// Effective.MaxAgents.Value unset, matching how resolveBrokerCapacity treats
// per-provider failures in the providers listing.
func (s *Server) buildBrokerSettingsResponse(r *http.Request, broker *store.RuntimeBroker, rec *store.BrokerSettingsRecord) BrokerSettingsResponse {
	ctx := r.Context()
	brokerID := broker.ID

	resp := BrokerSettingsResponse{BrokerID: brokerID}
	if rec != nil {
		resp.Settings = rec.Settings
		resp.Revision = rec.Revision
		resp.UpdatedBy = rec.UpdatedBy
		updated := rec.Updated
		resp.Updated = &updated
	}

	limitDef := s.lookupAgentLimitDefinition(ctx)
	bc := s.brokerCapacity(ctx, brokerID, limitDef)
	resp.Effective.MaxAgents = EffectiveSetting{Source: bc.Source, Count: bc.Count}
	if bc.Source != "" {
		// bc.Limit is nil to mean unlimited (providers-listing convention);
		// the settings API instead always shows a concrete number when
		// resolution succeeded, with 0 meaning unlimited (design.md §5.4).
		value := int64(0)
		if bc.Limit != nil {
			value = *bc.Limit
		}
		resp.Effective.MaxAgents.Value = &value
	}

	if inheritedValue, inheritedSource, err := s.inheritedBrokerLimit(ctx, brokerID, limitDef); err == nil {
		v := inheritedValue
		resp.Effective.MaxAgents.Inherited = InheritedSetting{Value: &v, Source: inheritedSource}
	}
	// else: leave the zero value (Value nil, Source "") — resolution failed,
	// same convention as the top-level Value/Source.

	identity := GetIdentityFromContext(ctx)
	allKeys := brokersettings.All()
	keyCaps := make(map[string]bool, len(allKeys))
	for _, def := range allKeys {
		keyCaps[def.Name] = canWriteBrokerSettingKeyForBroker(s, ctx, identity, broker, def)
	}
	resp.Capabilities = brokerSettingsCapabilities{
		Update: keyCaps[brokersettings.MaxAgents.Name],
		Keys:   keyCaps,
	}

	return resp
}
