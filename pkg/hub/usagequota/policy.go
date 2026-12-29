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
	if !ok || spec.ResourceType != store.LimitResourceTypeLLMUnits {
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
