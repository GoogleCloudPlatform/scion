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
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/config/opsettings"
	"github.com/GoogleCloudPlatform/scion/pkg/experiments"
	hubvoice "github.com/GoogleCloudPlatform/scion/pkg/hub/voice"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/voiceproto"
)

func effectiveExperimentValue(reg *experiments.Registry, overrides map[string]bool, name string) bool {
	if v, ok := overrides[name]; ok {
		return v
	}
	if def, ok := reg.Lookup(name); ok {
		return def.Default
	}
	return false
}

func auditVoiceModeExperimentChange(ctx context.Context, st store.Store, mutation string, before, after bool) error {
	if st == nil {
		return errors.New("no store for voice mode experiment audit record")
	}
	rec := &store.MutationAuditRecord{
		MutationType:  mutation,
		TargetType:    gcpIAMAuditTarget,
		TargetID:      experiments.VoiceMode,
		BeforeSummary: fmt.Sprintf("%s=%t", experiments.VoiceMode, before),
		AfterSummary:  fmt.Sprintf("%s=%t", experiments.VoiceMode, after),
		ExecutorKind:  gcpIAMSurfaceKind,
		ExecutorID:    "admin-experiments",
	}
	auditActorFromContext(ctx).ApplyActor(rec)
	if rec.ActorPrincipalKind == "" || rec.ActorPrincipalID == "" {
		return errors.New("recording voice mode experiment change: no actor")
	}
	rec.Timestamp = time.Now().UTC()
	if err := st.CreateMutationAudit(ctx, rec); err != nil {
		return fmt.Errorf("recording voice mode experiment change: %w", err)
	}
	return nil
}

// handleAdminExperiments handles GET/PUT/DELETE /api/v1/admin/experiments
// (ptone/scion#2217). Route metadata (RouteHubAdmin, permission
// hub.experiments.update) authorizes the caller before the handler runs; the
// handler adds no extra super-admin check, matching handleAdminMessaging.
func (s *Server) handleAdminExperiments(w http.ResponseWriter, r *http.Request) {
	switch r.Method {
	case http.MethodGet:
		s.handleGetAdminExperiments(w, r)
	case http.MethodPut:
		s.handlePutAdminExperiments(w, r)
	case http.MethodDelete:
		s.handleDeleteAdminExperiments(w, r)
	default:
		MethodNotAllowed(w, http.MethodGet, http.MethodPut, http.MethodDelete)
	}
}

// adminExperimentEntry is one row of the admin GET/PUT/DELETE response.
type adminExperimentEntry struct {
	Name          string   `json:"name"`
	Title         string   `json:"title"`
	Description   string   `json:"description"`
	Layers        []string `json:"layers"`
	Stage         string   `json:"stage"`
	Default       bool     `json:"default"`
	Override      *bool    `json:"override"`
	Enabled       bool     `json:"enabled"`
	Issue         string   `json:"issue"`
	Owner         string   `json:"owner"`
	ReviewBy      string   `json:"review_by"`
	ReviewOverdue bool     `json:"review_overdue"`
	Warning       string   `json:"warning,omitempty"`
}

// adminExperimentsResponse is the GET/PUT/DELETE response shape.
type adminExperimentsResponse struct {
	Revision         int64                  `json:"revision"`
	Malformed        bool                   `json:"malformed"`
	Experiments      []adminExperimentEntry `json:"experiments"`
	UnknownOverrides map[string]bool        `json:"unknown_overrides"`
	UpdatedAt        *time.Time             `json:"updated_at"`
	UpdatedBy        *string                `json:"updated_by"`
}

// buildAdminExperimentsResponse builds the response from one consistent view
// of the section (overrides, revision, malformed flag, metadata), so
// `enabled` never mixes two refreshes and always agrees with experimentEnabled
// and GET /api/v1/experiments.
func (s *Server) buildAdminExperimentsResponse(overrides map[string]bool, revision int64, malformed, present bool, updatedAt time.Time, updatedBy string) adminExperimentsResponse {
	reg := s.experimentRegistry()
	snap := ExperimentsSnapshot{Overrides: overrides, Malformed: malformed}

	all := reg.All()
	entries := make([]adminExperimentEntry, 0, len(all))
	known := make(map[string]bool, len(all))
	now := time.Now() // one consistent instant for every entry in this response
	for _, exp := range all {
		known[exp.Name] = true

		var override *bool
		if v, ok := overrides[exp.Name]; ok {
			vv := v
			override = &vv
		}

		layers := make([]string, len(exp.Layers))
		for i, l := range exp.Layers {
			layers[i] = string(l)
		}

		entries = append(entries, adminExperimentEntry{
			Name:          exp.Name,
			Title:         exp.Title,
			Description:   exp.Description,
			Layers:        layers,
			Stage:         string(exp.Stage),
			Default:       s.experimentDefault(exp),
			Override:      override,
			Enabled:       s.experimentEnabledIn(snap, exp.Name),
			Issue:         exp.Issue,
			Owner:         exp.Owner,
			ReviewBy:      exp.ReviewBy,
			ReviewOverdue: exp.ReviewOverdue(now),
		})
	}

	// unknown_overrides: stored pattern-valid names this binary does not
	// know. Retired names are excluded — they are pruned on the next PUT,
	// so they are never "kept". A pattern-invalid key should never reach
	// storage (PUT drops it), but is excluded defensively if one is found.
	unknown := make(map[string]bool)
	for name, v := range overrides {
		if known[name] || reg.IsRetired(name) || !experiments.ValidName(name) {
			continue
		}
		unknown[name] = v
	}

	resp := adminExperimentsResponse{
		Revision:         revision,
		Malformed:        malformed,
		Experiments:      entries,
		UnknownOverrides: unknown,
	}
	if present {
		t := updatedAt
		b := updatedBy
		resp.UpdatedAt = &t
		resp.UpdatedBy = &b
	}
	return resp
}

// buildAdminExperimentsResponseAfterWrite builds the PUT/DELETE response.
// Update() refreshes the writing replica's cache synchronously before it
// returns, so the snapshot normally already reflects this write. If a later
// refresh landed in between (the snapshot's revision no longer matches the
// revision this write produced), attribute the response to the caller and
// now instead of a possibly different writer.
func (s *Server) buildAdminExperimentsResponseAfterWrite(overrides map[string]bool, revision int64, callerEmail string, ops *OperationalSettings) adminExperimentsResponse {
	updatedAt := time.Now()
	updatedBy := callerEmail
	if snap := ops.ExperimentsSnapshot(); snap.Present && snap.Revision == revision {
		updatedAt = snap.UpdatedAt
		updatedBy = snap.UpdatedBy
	}
	return s.buildAdminExperimentsResponse(overrides, revision, false, true, updatedAt, updatedBy)
}

// handleGetAdminExperiments returns the current experiments settings, built
// from the cache (a lagging replica is acceptable here; PUT checks
// authoritatively).
func (s *Server) handleGetAdminExperiments(w http.ResponseWriter, r *http.Request) {
	ops := s.GetOperationalSettings()
	if ops == nil {
		writeError(w, http.StatusServiceUnavailable, "settings_unavailable", "Experiment settings are not available", nil)
		return
	}
	snap := ops.ExperimentsSnapshot()
	resp := s.buildAdminExperimentsResponse(snap.Overrides, snap.Revision, snap.Malformed, snap.Present, snap.UpdatedAt, snap.UpdatedBy)
	populateAdminExperimentWarnings(r.Context(), s.store, resp.Experiments)
	writeJSON(w, http.StatusOK, resp)
}

// adminExperimentsPutRequest is the PUT request body. Overrides maps a name
// to true/false (set) or JSON null (remove, decoded as a nil pointer);
// omitted names are left unchanged. ExpectedRevision is required.
type adminExperimentsPutRequest struct {
	Overrides        map[string]*bool `json:"overrides"`
	ExpectedRevision *int64           `json:"expected_revision"`
}

// handlePutAdminExperiments implements the write algorithm for
// ptone/scion#2217: an authoritative (store, not cache) compare-and-set
// against expected_revision.
func (s *Server) handlePutAdminExperiments(w http.ResponseWriter, r *http.Request) {
	ops := s.GetOperationalSettings()
	if ops == nil {
		writeError(w, http.StatusServiceUnavailable, "settings_unavailable", "Experiment settings are not available", nil)
		return
	}

	rawBody, err := readRawBody(w, r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "validation_failed", "Invalid request body", nil)
		return
	}
	var body adminExperimentsPutRequest
	if err := json.Unmarshal(rawBody, &body); err != nil {
		writeError(w, http.StatusBadRequest, "validation_failed", "Invalid request body: overrides must be an object of name to true, false, or null", nil)
		return
	}
	if body.ExpectedRevision == nil {
		writeError(w, http.StatusBadRequest, "validation_failed", "expected_revision is required", nil)
		return
	}
	if len(body.Overrides) == 0 {
		writeError(w, http.StatusBadRequest, "validation_failed", "overrides must not be empty", nil)
		return
	}

	// Test identities with admin roles change no experiment (test-admin
	// policy).
	names := make([]string, 0, len(body.Overrides))
	for name := range body.Overrides {
		names = append(names, name)
	}
	if s.rejectTestAdminSettingsWrite(w, r, nil, names) {
		return
	}

	reg := s.experimentRegistry()
	for name, valPtr := range body.Overrides {
		if valPtr == nil {
			if !experiments.ValidName(name) {
				writeError(w, http.StatusBadRequest, "validation_failed",
					fmt.Sprintf("%q does not match the experiment name pattern", name),
					map[string]interface{}{"name": name})
				return
			}
			continue
		}
		if _, ok := reg.Lookup(name); !ok {
			writeError(w, http.StatusBadRequest, "validation_failed",
				fmt.Sprintf("%q is not a registered experiment", name),
				map[string]interface{}{"name": name})
			return
		}
	}

	ctx := r.Context()
	res := ops.ReadAuthoritativeExperiments(ctx)
	if res.Err != nil {
		writeError(w, http.StatusServiceUnavailable, "settings_unavailable", "Failed to read experiment settings", nil)
		return
	}
	if res.Malformed {
		writeError(w, http.StatusConflict, "experiments_malformed",
			"Stored experiment settings are unreadable; reset all experiments to defaults to continue.", nil)
		return
	}
	if *body.ExpectedRevision != res.Revision {
		writeError(w, http.StatusConflict, "revision_conflict",
			"The experiment settings were modified concurrently. Please refresh and retry.", nil)
		return
	}

	merged := mergeExperimentOverrides(res.Overrides, body.Overrides)
	pruneStoredExperimentOverrides(merged, reg)

	doc, err := json.Marshal(opsettings.ExperimentsSettings{Overrides: merged})
	if err != nil {
		slog.Error("PUT experiments: failed to marshal experiment settings", "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to marshal experiment settings", nil)
		return
	}
	if errs := opsettings.Validate("experiments", doc); len(errs) > 0 {
		writeError(w, http.StatusBadRequest, "validation_failed", "Invalid experiment settings", map[string]interface{}{"errors": errs})
		return
	}

	caller := GetUserIdentityFromContext(ctx)
	updatedBy := ""
	if caller != nil {
		updatedBy = caller.Email()
	}

	voiceBefore := effectiveExperimentValue(reg, res.Overrides, experiments.VoiceMode)
	voiceAfter := effectiveExperimentValue(reg, merged, experiments.VoiceMode)
	voiceChanged := voiceBefore != voiceAfter
	if voiceChanged {
		if err := auditVoiceModeExperimentChange(ctx, s.store, gcpIAMAuditMutation, voiceBefore, voiceAfter); err != nil {
			slog.Error("PUT experiments: voice mode audit record failed; settings not changed", "error", err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
				"Failed to record voice mode experiment change; settings not changed", nil)
			return
		}
	}

	newRevision, err := ops.Update(ctx, "experiments", doc, updatedBy, res.Revision, "managed")
	if err != nil {
		if voiceChanged {
			if aerr := auditVoiceModeExperimentChange(ctx, s.store, gcpIAMNotAppliedMutation, voiceBefore, voiceAfter); aerr != nil {
				slog.Error("PUT experiments: not-applied voice mode audit record failed", "error", aerr)
			}
		}
		if errors.Is(err, store.ErrRevisionConflict) {
			writeError(w, http.StatusConflict, "revision_conflict",
				"The experiment settings were modified concurrently. Please refresh and retry.", nil)
			return
		}
		slog.Error("Failed to update experiment settings", "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to update experiment settings", nil)
		return
	}

	if voiceBefore && !voiceAfter {
		s.closeVoiceSessions(hubvoice.WSCloseExperimentOff, string(voiceproto.ErrCodeExperimentDisabled), "voice mode experiment has been disabled")
	}
	if effectiveExperimentValue(reg, res.Overrides, experiments.Desktops) && !effectiveExperimentValue(reg, merged, experiments.Desktops) {
		_ = desktopsArea(s).DisableAllLiveDesktops(context.WithoutCancel(ctx))
	}

	logExperimentOverrideChanges(res.Overrides, merged, body.Overrides, updatedBy)

	resp := s.buildAdminExperimentsResponseAfterWrite(merged, newRevision, updatedBy, ops)
	populateAdminExperimentWarnings(ctx, s.store, resp.Experiments)
	writeJSON(w, http.StatusOK, resp)
}

// mergeExperimentOverrides applies a PUT request onto the authoritative
// overrides map (never mutating it), returning a new map. true/false sets an
// override; a nil pointer (JSON null) removes it (a no-op if absent). Names
// omitted from the request are left unchanged.
func mergeExperimentOverrides(current map[string]bool, req map[string]*bool) map[string]bool {
	merged := make(map[string]bool, len(current)+len(req))
	for k, v := range current {
		merged[k] = v
	}
	for name, valPtr := range req {
		if valPtr == nil {
			delete(merged, name)
			continue
		}
		merged[name] = *valPtr
	}
	return merged
}

// pruneStoredExperimentOverrides removes, in place, names that must never
// stay stored: retired names (permanently dead) and keys that fail the
// name pattern (never any version's experiment name; warned, not silently
// dropped). Pattern-valid names unknown to this binary's registry are
// preserved verbatim — a newer or rolled-back replica may still read them
// (ptone/scion#2217).
func pruneStoredExperimentOverrides(overrides map[string]bool, reg *experiments.Registry) {
	for name := range overrides {
		switch {
		case reg.IsRetired(name):
			delete(overrides, name)
		case !experiments.ValidName(name):
			slog.Warn("experiments: dropping stored override with an invalid name", "name", name)
			delete(overrides, name)
		}
	}
}

// logExperimentOverrideChanges writes one slog.Info per name the request
// actually changed. Names the request mentioned that produced
// no change (for example null for a name that was already absent) are not
// logged.
func logExperimentOverrideChanges(before, after map[string]bool, req map[string]*bool, actor string) {
	for name := range req {
		beforeVal, hadBefore := before[name]
		afterVal, hasAfter := after[name]
		switch {
		case hadBefore && !hasAfter:
			slog.Info("experiment override removed", "experiment", name, "from_enabled", beforeVal, "actor", actor)
		case !hadBefore && hasAfter:
			slog.Info("experiment override set", "experiment", name, "to_enabled", afterVal, "actor", actor)
		case hadBefore && hasAfter && beforeVal != afterVal:
			slog.Info("experiment override changed", "experiment", name, "from_enabled", beforeVal, "to_enabled", afterVal, "actor", actor)
		}
	}
}

// adminExperimentsDeleteRequest is the DELETE request body. A healthy
// section requires ExpectedRevision; a malformed one requires
// ConfirmResetMalformed instead, because it has no trustworthy value to
// compare against.
type adminExperimentsDeleteRequest struct {
	ExpectedRevision      *int64 `json:"expected_revision"`
	ConfirmResetMalformed bool   `json:"confirm_reset_malformed"`
}

// handleDeleteAdminExperiments resets every stored override to the registry
// defaults. It is the only reset path for the "experiments" section;
// the generic per-section reset route rejects it (see
// handleAdminServerConfigSectionReset).
func (s *Server) handleDeleteAdminExperiments(w http.ResponseWriter, r *http.Request) {
	ops := s.GetOperationalSettings()
	if ops == nil {
		writeError(w, http.StatusServiceUnavailable, "settings_unavailable", "Experiment settings are not available", nil)
		return
	}

	rawBody, err := readRawBody(w, r)
	if err != nil {
		writeError(w, http.StatusBadRequest, "validation_failed", "Invalid request body", nil)
		return
	}
	var body adminExperimentsDeleteRequest
	if len(rawBody) > 0 {
		if err := json.Unmarshal(rawBody, &body); err != nil {
			writeError(w, http.StatusBadRequest, "validation_failed", "Invalid request body", nil)
			return
		}
	}
	// A reset touches every experiment: refused to test identities with
	// admin roles (test-admin policy).
	var resetNames []string
	for _, e := range s.experimentRegistry().All() {
		resetNames = append(resetNames, e.Name)
	}
	if s.rejectTestAdminSettingsWrite(w, r, nil, resetNames) {
		return
	}

	ctx := r.Context()
	res := ops.ReadAuthoritativeExperiments(ctx)
	if res.Err != nil {
		writeError(w, http.StatusServiceUnavailable, "settings_unavailable", "Failed to read experiment settings", nil)
		return
	}

	if res.Malformed {
		if !body.ConfirmResetMalformed {
			writeError(w, http.StatusBadRequest, "validation_failed",
				"confirm_reset_malformed is required to reset a malformed section", nil)
			return
		}
	} else {
		if body.ConfirmResetMalformed {
			// The row is healthy (for example another admin already reset
			// it): confirm_reset_malformed no longer applies. Nothing is
			// written; the caller reloads and sees the current state.
			writeError(w, http.StatusConflict, "revision_conflict",
				"The experiment settings are not malformed. Refresh and retry with expected_revision.", nil)
			return
		}
		if body.ExpectedRevision == nil {
			writeError(w, http.StatusBadRequest, "validation_failed", "expected_revision is required", nil)
			return
		}
		if *body.ExpectedRevision != res.Revision {
			writeError(w, http.StatusConflict, "revision_conflict",
				"The experiment settings were modified concurrently. Please refresh and retry.", nil)
			return
		}
	}

	doc, err := json.Marshal(opsettings.ExperimentsSettings{})
	if err != nil {
		slog.Error("DELETE experiments: failed to marshal experiment settings", "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to marshal experiment settings", nil)
		return
	}

	caller := GetUserIdentityFromContext(ctx)
	updatedBy := ""
	if caller != nil {
		updatedBy = caller.Email()
	}

	reg := s.experimentRegistry()
	voiceBefore := effectiveExperimentValue(reg, res.Overrides, experiments.VoiceMode)
	voiceAfter := effectiveExperimentValue(reg, map[string]bool{}, experiments.VoiceMode)
	voiceChanged := voiceBefore != voiceAfter
	if voiceChanged {
		if err := auditVoiceModeExperimentChange(ctx, s.store, gcpIAMAuditMutation, voiceBefore, voiceAfter); err != nil {
			slog.Error("DELETE experiments: voice mode audit record failed; settings not changed", "error", err)
			writeError(w, http.StatusInternalServerError, ErrCodeInternalError,
				"Failed to record voice mode experiment reset; settings not changed", nil)
			return
		}
	}

	newRevision, err := ops.Update(ctx, "experiments", doc, updatedBy, res.Revision, "managed")
	if err != nil {
		if voiceChanged {
			if aerr := auditVoiceModeExperimentChange(ctx, s.store, gcpIAMNotAppliedMutation, voiceBefore, voiceAfter); aerr != nil {
				slog.Error("DELETE experiments: not-applied voice mode audit record failed", "error", aerr)
			}
		}
		if errors.Is(err, store.ErrRevisionConflict) {
			writeError(w, http.StatusConflict, "revision_conflict",
				"The experiment settings were modified concurrently. Please refresh and retry.", nil)
			return
		}
		slog.Error("Failed to reset experiment settings", "error", err)
		writeError(w, http.StatusInternalServerError, ErrCodeInternalError, "Failed to reset experiment settings", nil)
		return
	}

	if voiceBefore && !voiceAfter {
		s.closeVoiceSessions(hubvoice.WSCloseExperimentOff, string(voiceproto.ErrCodeExperimentDisabled), "voice mode experiment has been disabled")
	}
	if effectiveExperimentValue(reg, res.Overrides, experiments.Desktops) && !effectiveExperimentValue(reg, map[string]bool{}, experiments.Desktops) {
		_ = desktopsArea(s).DisableAllLiveDesktops(context.WithoutCancel(ctx))
	}

	slog.Warn("experiments: reset all overrides to defaults", "actor", updatedBy, "was_malformed", res.Malformed)

	resp := s.buildAdminExperimentsResponseAfterWrite(map[string]bool{}, newRevision, updatedBy, ops)
	populateAdminExperimentWarnings(ctx, s.store, resp.Experiments)
	writeJSON(w, http.StatusOK, resp)
}

// populateAdminExperimentWarnings attaches live, counts-only advisory
// warnings to admin experiment entries where applicable.
func populateAdminExperimentWarnings(ctx context.Context, st store.Store, entries []adminExperimentEntry) {
	for i := range entries {
		if entries[i].Name == experiments.K8sNFSHome && entries[i].Enabled {
			entries[i].Warning = k8sNFSHomeBrokerWarning(ctx, st)
		}
	}
}

// k8sNFSHomeBrokerWarning counts online Kubernetes-applicable Runtime
// Brokers whose last reported WorkspaceStorage.Homes is not "nfs". It
// returns a counts-only advisory string (never broker names, hostnames,
// paths, or NFS export values) because GET /api/v1/admin/experiments is
// authorized on hub.experiments.update rather than broker.read.
func k8sNFSHomeBrokerWarning(ctx context.Context, st store.Store) string {
	if st == nil {
		return ""
	}
	nonNFSCount := 0
	cursor := ""
	for {
		page, err := st.ListRuntimeBrokers(
			ctx,
			store.RuntimeBrokerFilter{Status: store.BrokerStatusOnline},
			store.ListOptions{Limit: 200, Cursor: cursor, SkipTotalCount: true},
		)
		if err != nil {
			slog.Warn("admin experiments: failed to list online runtime brokers for k8s_nfs_home warning", "error", err)
			return ""
		}
		if page == nil {
			break
		}
		for i := range page.Items {
			b := &page.Items[i]
			if b.Status != store.BrokerStatusOnline {
				continue
			}
			if !brokerApplicableToK8sNFSHome(b) {
				continue
			}
			if b.WorkspaceStorage == nil || b.WorkspaceStorage.Invalid || b.WorkspaceStorage.Homes != api.WorkspaceStorageBackendNFS {
				nonNFSCount++
			}
		}
		if page.NextCursor == "" || len(page.Items) == 0 {
			break
		}
		cursor = page.NextCursor
	}
	if nonNFSCount == 0 {
		return ""
	}
	if nonNFSCount == 1 {
		return "1 online broker does not report homes: nfs (persistent NFS homes are not active for new agents on that broker)."
	}
	return fmt.Sprintf("%d online brokers do not report homes: nfs (persistent NFS homes are not active for new agents on those brokers).", nonNFSCount)
}

// brokerApplicableToK8sNFSHome reports whether a Runtime Broker can run
// Kubernetes agents where hub.k8s_nfs_home applies. Flat brokers with a
// non-Kubernetes RuntimeTarget.Type (such as docker or cloudrun) are
// excluded; flat Kubernetes brokers and legacy multi-profile brokers
// (no RuntimeTarget) are included.
func brokerApplicableToK8sNFSHome(b *store.RuntimeBroker) bool {
	if b.RuntimeTarget == nil || strings.TrimSpace(b.RuntimeTarget.Type) == "" {
		return true
	}
	return isKubernetesRuntimeType(strings.ToLower(strings.TrimSpace(b.RuntimeTarget.Type)))
}
