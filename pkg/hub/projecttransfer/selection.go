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
	"fmt"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/projectbundle"
)

// Item portability modes reported in ExportInventory and ImportPlan.
const (
	ItemModeFull        = "full"
	ItemModeDeclaration = "declaration"
	ItemModeExcluded    = "excluded"
)

// Selection controls which bundle items are included during export or import.
//
// When Include is empty, all default-selected items minus Exclude are chosen.
// When Include is non-empty, only items in Include minus Exclude are chosen.
// Selecting an excluded-mode item returns a *SelectionError (HTTP 422).
type Selection struct {
	Include []string `json:"include,omitempty"`
	Exclude []string `json:"exclude,omitempty"`
}

// IsEmpty reports whether no include or exclude filters were specified.
func (s *Selection) IsEmpty() bool {
	return s == nil || (len(s.Include) == 0 && len(s.Exclude) == 0)
}

// SelectionError is returned when a caller explicitly selects an excluded-mode
// item or supplies an invalid selection.
type SelectionError struct {
	ItemID  string
	Message string
}

func (e *SelectionError) Error() string { return e.Message }

// InventoryItem describes one candidate item for export in ExportInventory.
type InventoryItem struct {
	ID              string   `json:"id"`
	Kind            string   `json:"kind"`
	Slug            string   `json:"slug"`
	Name            string   `json:"name,omitempty"`
	Description     string   `json:"description,omitempty"`
	Mode            string   `json:"mode"` // "full" | "declaration" | "excluded"
	DefaultSelected bool     `json:"defaultSelected"`
	Selected        bool     `json:"selected"`
	Reason          string   `json:"reason,omitempty"`
	Warnings        []string `json:"warnings,omitempty"`
	DependsOn       []string `json:"dependsOn,omitempty"`
	FileCount       int      `json:"fileCount,omitempty"`
}

// ExportMetadataDefaults holds the default manifest metadata derived from the
// source project for prefilling export forms.
type ExportMetadataDefaults struct {
	Name        string `json:"name"`
	DisplayName string `json:"displayName,omitempty"`
	Description string `json:"description,omitempty"`
}

// ExportInventory is the response payload for
// GET /api/v1/projects/{id}/export-inventory.
type ExportInventory struct {
	Items            []InventoryItem             `json:"items"`
	Requirements     *projectbundle.Requirements `json:"requirements,omitempty"`
	MetadataDefaults ExportMetadataDefaults      `json:"metadataDefaults"`
	Warnings         []string                    `json:"warnings,omitempty"`
}

// selectionMatcher evaluates Selection rules against item IDs.
type selectionMatcher struct {
	hasInclude bool
	include    map[string]bool
	exclude    map[string]bool
}

func newSelectionMatcher(sel *Selection) selectionMatcher {
	m := selectionMatcher{
		include: make(map[string]bool),
		exclude: make(map[string]bool),
	}
	if sel == nil {
		return m
	}
	for _, raw := range sel.Include {
		if id := strings.TrimSpace(raw); id != "" {
			m.include[id] = true
			m.hasInclude = true
		}
	}
	for _, raw := range sel.Exclude {
		if id := strings.TrimSpace(raw); id != "" {
			m.exclude[id] = true
		}
	}
	return m
}

// validateNotExcluded returns a *SelectionError if sel explicitly includes an
// item in excludedReasons.
func (m selectionMatcher) validateNotExcluded(excludedReasons map[string]string) error {
	if !m.hasInclude {
		return nil
	}
	for id := range m.include {
		if reason, isExcluded := excludedReasons[id]; isExcluded {
			msg := fmt.Sprintf("item %q is excluded and cannot be selected", id)
			if reason != "" {
				msg += ": " + reason
			}
			return &SelectionError{ItemID: id, Message: msg}
		}
	}
	return nil
}

// isSelected reports whether an item with defaultSelected is selected.
func (m selectionMatcher) isSelected(id string, defaultSelected bool) bool {
	if m.exclude[id] {
		return false
	}
	if m.hasInclude {
		return m.include[id]
	}
	return defaultSelected
}
