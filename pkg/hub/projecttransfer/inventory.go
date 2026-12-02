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

package projecttransfer

import (
	"context"
	"fmt"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

// Inventory inspects the source project without downloading file blobs for
// store-backed resources and returns every candidate item (full, declaration,
// and excluded with reasons), the dependency graph (dependsOn), computed
// requirements, metadata defaults, and dependency-closure warnings for sel.
//
// Inventory and CollectWithSelection share a single evaluation pass so their
// item IDs, exclusion decisions, selection closure, and warnings cannot drift.
// If sel explicitly includes an excluded-mode item or references an unknown
// item ID, Inventory returns a *SelectionError.
func (c *Collector) Inventory(ctx context.Context, src ExportSource, projectID string, sel *Selection) (*ExportInventory, error) {
	eval, err := c.evaluateExport(ctx, src, projectID, nil, sel, false)
	if err != nil {
		return nil, err
	}
	return eval.inventory, nil
}

func mergeRequiredSecret(secretMap map[string]api.RequiredSecret, rs api.RequiredSecret) {
	key := strings.TrimSpace(rs.Key)
	if key == "" {
		return
	}
	rs.Key = key
	if rs.Type == "" {
		rs.Type = store.SecretTypeEnvironment
	}
	if existing, ok := secretMap[key]; ok {
		if existing.Description == "" && rs.Description != "" {
			existing.Description = rs.Description
		}
		if existing.Target == "" && rs.Target != "" {
			existing.Target = rs.Target
		}
		if len(existing.AlternativeEnvKeys) == 0 && len(rs.AlternativeEnvKeys) > 0 {
			existing.AlternativeEnvKeys = append([]string(nil), rs.AlternativeEnvKeys...)
		}
		secretMap[key] = existing
		return
	}
	if len(rs.AlternativeEnvKeys) > 0 {
		rs.AlternativeEnvKeys = append([]string(nil), rs.AlternativeEnvKeys...)
	}
	secretMap[key] = rs
}

func invalidRequiredSecretReason(rs api.RequiredSecret) string {
	switch rs.Type {
	case "", store.SecretTypeEnvironment:
		eff := rs.Target
		if eff == "" {
			eff = rs.Key
		}
		if isReservedEnvKey(eff) {
			return fmt.Sprintf("reserved required secret %q is omitted", rs.Key)
		}
	case store.SecretTypeFile:
		if err := projectbundle.ValidateFileSecretTarget(rs.Target); err != nil {
			return fmt.Sprintf("invalid file target: %v", err)
		}
	case store.SecretTypeOnDemand:
		if rs.Target != "" && rs.Target != rs.Key {
			return "on_demand required secret has mismatched target"
		}
	default:
		return fmt.Sprintf("unsupported secret type %q", rs.Type)
	}
	return ""
}

func resolveHookSlug(hook *store.ProjectPreStartHook) string {
	hookSlug := api.Slugify(hook.Slug)
	if hookSlug == "" {
		hookSlug = api.Slugify(hook.Name)
	}
	if hookSlug == "" {
		hookSlug = "pre-start"
	}
	return hookSlug
}

// sanitizeExcludedInjectionSlug produces a safe, token-free slug for an
// excluded skill injection in ExportInventory.
func sanitizeExcludedInjectionSlug(rawURI string, seq int) string {
	trimmed := strings.TrimSpace(rawURI)
	lower := strings.ToLower(trimmed)
	if strings.HasPrefix(lower, "gh://") ||
		strings.HasPrefix(lower, "https://github.com/") ||
		strings.HasPrefix(lower, "http://github.com/") {
		// Never echo query parameters (e.g. ?token=...).
		clean := api.SkillURIWithoutQuery(trimmed)
		if clean != "" {
			return clean
		}
		return fmt.Sprintf("github-source-%d", seq)
	}
	sanitized := stripSkillURIUserinfo(trimmed)
	if normalized, err := api.NormalizeSkillURI(sanitized); err == nil && normalized != "" {
		return normalized
	}
	return fmt.Sprintf("excluded-%d", seq)
}
