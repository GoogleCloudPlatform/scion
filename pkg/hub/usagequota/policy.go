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
	"errors"
	"fmt"
	"log/slog"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// ValidateOperationalQuotaBindingShape enforces valid (subject_type, subject_id,
// scope_type, scope_id) pairings for operational weighted quota definitions
// (llm_units_*):
//   - llm_units_per_agent_*: system_default at system (scope_id="") or project (scope_id!="")
//   - llm_units_per_user_*: user, group, or system_default at system (scope_id="") only
//   - llm_units_per_user_project_*: user, group, or system_default at system (scope_id="") or project (scope_id!="")
//   - llm_units_per_project_*: system_default at system (scope_id="") or project (scope_id!="")
//   - llm_units_per_group_*: explicit group (subject_id!="") at system (scope_id="") or project (scope_id!="")
func ValidateOperationalQuotaBindingShape(
	ctx context.Context,
	st store.Store,
	limitName, subjectType, subjectID, scopeType, scopeID string,
) error {
	spec, ok := store.UsageBudgetLimitSpecByName(limitName)
	if !ok || !spec.RequiresOperationalQuotas {
		return nil
	}

	validateSystemOrProjectScope := func() error {
		switch scopeType {
		case store.QuotaScopeSystem:
			if scopeID != "" {
				return fmt.Errorf("%w: %s with scope_type %q requires an empty scope_id", store.ErrInvalidInput, limitName, store.QuotaScopeSystem)
			}
			return nil
		case store.QuotaScopeProject:
			if scopeID == "" {
				return fmt.Errorf("%w: %s with scope_type %q requires a non-empty project scope_id", store.ErrInvalidInput, limitName, store.QuotaScopeProject)
			}
			return nil
		default:
			return fmt.Errorf("%w: %s requires scope_type %q or %q", store.ErrInvalidInput, limitName, store.QuotaScopeSystem, store.QuotaScopeProject)
		}
	}

	switch spec.ScopeKind {
	case store.UsageScopeKindAgent, store.UsageScopeKindProject:
		if subjectType != store.EntitlementSubjectSystemDefault || subjectID != "" {
			return fmt.Errorf("%w: %s requires subject_type %q with empty subject_id", store.ErrInvalidInput, limitName, store.EntitlementSubjectSystemDefault)
		}
		return validateSystemOrProjectScope()

	case store.UsageScopeKindUser:
		switch subjectType {
		case store.EntitlementSubjectSystemDefault:
			if subjectID != "" {
				return fmt.Errorf("%w: %s with subject_type %q requires an empty subject_id", store.ErrInvalidInput, limitName, store.EntitlementSubjectSystemDefault)
			}
		case store.EntitlementSubjectUser, store.EntitlementSubjectGroup:
			if subjectID == "" {
				return fmt.Errorf("%w: %s with subject_type %q requires a non-empty subject_id", store.ErrInvalidInput, limitName, subjectType)
			}
		default:
			return fmt.Errorf("%w: %s requires subject_type %q, %q, or %q", store.ErrInvalidInput, limitName, store.EntitlementSubjectUser, store.EntitlementSubjectGroup, store.EntitlementSubjectSystemDefault)
		}
		if scopeType != store.QuotaScopeSystem || scopeID != "" {
			return fmt.Errorf("%w: %s requires scope_type %q with empty scope_id", store.ErrInvalidInput, limitName, store.QuotaScopeSystem)
		}
		return nil

	case store.UsageScopeKindUserProject:
		switch subjectType {
		case store.EntitlementSubjectSystemDefault:
			if subjectID != "" {
				return fmt.Errorf("%w: %s with subject_type %q requires an empty subject_id", store.ErrInvalidInput, limitName, store.EntitlementSubjectSystemDefault)
			}
		case store.EntitlementSubjectUser, store.EntitlementSubjectGroup:
			if subjectID == "" {
				return fmt.Errorf("%w: %s with subject_type %q requires a non-empty subject_id", store.ErrInvalidInput, limitName, subjectType)
			}
		default:
			return fmt.Errorf("%w: %s requires subject_type %q, %q, or %q", store.ErrInvalidInput, limitName, store.EntitlementSubjectUser, store.EntitlementSubjectGroup, store.EntitlementSubjectSystemDefault)
		}
		return validateSystemOrProjectScope()

	case store.UsageScopeKindGroup:
		if subjectType != store.EntitlementSubjectGroup || subjectID == "" {
			return fmt.Errorf("%w: %s requires subject_type %q and a non-empty group subject_id", store.ErrInvalidInput, limitName, store.EntitlementSubjectGroup)
		}
		if err := validateSystemOrProjectScope(); err != nil {
			return err
		}
		if st != nil {
			grp, err := st.GetGroup(ctx, subjectID)
			if err != nil {
				if errors.Is(err, store.ErrNotFound) {
					return fmt.Errorf("%w: group %q not found", store.ErrInvalidInput, subjectID)
				}
				return fmt.Errorf("failed to verify group %q: %w", subjectID, err)
			}
			if grp.GroupType != store.GroupTypeExplicit {
				return fmt.Errorf("%w: %s applies only to explicit user groups (not %q)", store.ErrInvalidInput, limitName, grp.GroupType)
			}
		}
		return nil

	default:
		return nil
	}
}

func bindingProjectScopeID(b *store.EntitlementBinding) string {
	if b == nil || b.ScopeType != store.QuotaScopeProject {
		return ""
	}
	return b.ScopeID
}

// OnWeightedGroupBindingCreated updates observation episodes and invalidates
// the weighted-group cache when a weighted pooled group binding is created.
func (h *Handlers) OnWeightedGroupBindingCreated(ctx context.Context, def *store.LimitDefinition, created *store.EntitlementBinding) {
	if h == nil || def == nil || created == nil || !store.IsWeightedPooledGroupBudgetLimit(def.Name) {
		return
	}
	h.WeightedGroups().InvalidateAll()
	if created.Value <= 0 || created.SubjectID == "" {
		return
	}
	spec, ok := store.UsageBudgetLimitSpecByName(def.Name)
	if !ok {
		return
	}
	now := h.observationNow(ctx)
	projScope := bindingProjectScopeID(created)
	if _, err := h.d.Store().RecordQuotaPoolObservationStart(ctx, created.SubjectID, projScope, string(spec.WindowKind), now); err != nil {
		slog.Warn("failed to record weighted quota pool observation start on binding create",
			"binding_id", created.ID, "group_id", created.SubjectID, "project_scope_id", projScope, "error", err)
	}
}

// OnWeightedGroupBindingUpdated updates observation episodes and invalidates
// the weighted-group cache when a weighted pooled group binding is updated.
func (h *Handlers) OnWeightedGroupBindingUpdated(ctx context.Context, def *store.LimitDefinition, prev, updated *store.EntitlementBinding) {
	if h == nil || def == nil || prev == nil || updated == nil || !store.IsWeightedPooledGroupBudgetLimit(def.Name) {
		return
	}
	h.WeightedGroups().InvalidateAll()
	spec, ok := store.UsageBudgetLimitSpecByName(def.Name)
	if !ok {
		return
	}
	now := h.observationNow(ctx)
	prevProj := bindingProjectScopeID(prev)
	nextProj := bindingProjectScopeID(updated)

	if updated.Value > 0 && updated.SubjectID != "" {
		if _, err := h.d.Store().RecordQuotaPoolObservationStart(ctx, updated.SubjectID, nextProj, string(spec.WindowKind), now); err != nil {
			slog.Warn("failed to record weighted quota pool observation start on binding update",
				"binding_id", updated.ID, "group_id", updated.SubjectID, "project_scope_id", nextProj, "error", err)
		}
	}

	if prev.Value > 0 && prev.SubjectID != "" &&
		(updated.Value <= 0 || prev.SubjectID != updated.SubjectID || prevProj != nextProj) {
		h.endObservationIfNoPositiveBinding(ctx, prev.SubjectID, prevProj, spec.WindowKind, now)
	}
}

// OnWeightedGroupBindingDeleted updates observation episodes and invalidates
// the weighted-group cache when a weighted pooled group binding is deleted.
// Never deletes quota_usage_daily rows.
func (h *Handlers) OnWeightedGroupBindingDeleted(ctx context.Context, def *store.LimitDefinition, deleted *store.EntitlementBinding) {
	if h == nil || def == nil || deleted == nil || !store.IsWeightedPooledGroupBudgetLimit(def.Name) {
		return
	}
	h.WeightedGroups().InvalidateAll()
	if deleted.Value <= 0 || deleted.SubjectID == "" {
		return
	}
	spec, ok := store.UsageBudgetLimitSpecByName(def.Name)
	if !ok {
		return
	}
	now := h.observationNow(ctx)
	h.endObservationIfNoPositiveBinding(ctx, deleted.SubjectID, bindingProjectScopeID(deleted), spec.WindowKind, now)
}

func (h *Handlers) observationNow(ctx context.Context) time.Time {
	if st := h.d.Store(); st != nil {
		if t, err := st.DBNow(ctx); err == nil && !t.IsZero() {
			return t.UTC().Truncate(time.Microsecond)
		}
	}
	return time.Now().UTC().Truncate(time.Microsecond)
}

func (h *Handlers) endObservationIfNoPositiveBinding(
	ctx context.Context,
	groupID, projectScopeID string,
	windowKind store.UsageBudgetWindowKind,
	now time.Time,
) {
	st := h.d.Store()
	if st == nil || groupID == "" {
		return
	}
	for _, limitName := range store.WeightedPooledGroupBudgetLimitNames() {
		spec, ok := store.UsageBudgetLimitSpecByName(limitName)
		if !ok || spec.WindowKind != windowKind {
			continue
		}
		def, err := st.GetLimitDefinitionByName(ctx, limitName)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) {
				continue
			}
			slog.Warn("failed to check remaining weighted group bindings",
				"limit", limitName, "group_id", groupID, "error", err)
			return
		}
		if def == nil {
			continue
		}
		bindings, err := st.ListEntitlementBindings(ctx, def.ID)
		if err != nil {
			slog.Warn("failed to list remaining weighted group bindings",
				"limit", limitName, "group_id", groupID, "error", err)
			return
		}
		for _, b := range bindings {
			if b != nil &&
				b.SubjectType == store.EntitlementSubjectGroup &&
				b.SubjectID == groupID &&
				bindingProjectScopeID(b) == projectScopeID &&
				b.Value > 0 {
				return
			}
		}
	}
	if err := st.EndQuotaPoolObservation(ctx, groupID, projectScopeID, string(windowKind), now); err != nil {
		slog.Warn("failed to end weighted quota pool observation",
			"group_id", groupID, "project_scope_id", projectScopeID, "window_kind", windowKind, "error", err)
	}
}
