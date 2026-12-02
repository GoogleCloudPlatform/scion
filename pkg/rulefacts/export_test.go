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

package rulefacts

import (
	"slices"

	"github.com/GoogleCloudPlatform/scion/pkg/celengine"
)

// Test-only accessors for closed-enum tables so external parity tests in
// package rulefacts_test can verify 1:1 equality against the hub's own enum
// definitions without relaxing pkg/rulefacts's leaf-package import rules.

func sortedKeys[K ~string](m map[K]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, string(k))
	}
	slices.Sort(out)
	return out
}

func ExportValidMessageKinds() []string           { return sortedKeys(validMessageKinds) }
func ExportValidMessageTypes() []string           { return sortedKeys(validMessageTypes) }
func ExportValidReactionTypes() []string          { return sortedKeys(validReactionTypes) }
func ExportValidConversationKinds() []string      { return sortedKeys(validConversationKinds) }
func ExportValidConversationSurfaces() []string   { return sortedKeys(validConversationSurfaces) }
func ExportValidDeliverySurfaces() []string       { return sortedKeys(validDeliverySurfaces) }
func ExportValidDeliveryVias() []string           { return sortedKeys(validDeliveryVias) }
func ExportValidBodySources() []string            { return sortedKeys(validBodySources) }
func ExportValidSystemCategories() []string       { return sortedKeys(validSystemCategories) }
func ExportValidEndKinds() []string               { return sortedKeys(validEndKinds) }
func ExportValidTemplateLookupStatuses() []string { return sortedKeys(validTemplateLookupStatuses) }
func ExportValidTextIntents() []string            { return sortedKeys(validTextIntents) }
func ExportValidEventTypes() []string             { return sortedKeys(validEventTypes) }
func ExportValidInteractionKinds() []string       { return sortedKeys(validInteractionKinds) }

func ExportTypeSetForFields(scope Scope, fields []Field, roots []string) ([]celengine.ObjectTypeDecl, error) {
	return typeSetForFields(scope, fields, roots)
}
