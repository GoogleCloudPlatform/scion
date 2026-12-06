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

package jira

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

type fieldPaletteDescriptor struct {
	Path        string `json:"path"`
	Description string `json:"description,omitempty"`
}

type fieldPaletteFixture struct {
	EventTypes []string                 `json:"eventTypes"`
	Attributes []fieldPaletteDescriptor `json:"attributes"`
	Lists      []fieldPaletteDescriptor `json:"lists"`
}

// TestFieldPaletteFixtureMatchesNormalizer pins the web Jira CEL field palette
// (web/src/components/triggers/jira/field-palette.json) against the Go Jira
// normalizer so event types, event.attributes.* paths, and event.lists.* paths
// cannot drift apart.
func TestFieldPaletteFixtureMatchesNormalizer(t *testing.T) {
	palettePath := filepath.Join("..", "..", "..", "..", "web", "src", "components", "triggers", "jira", "field-palette.json")
	raw, err := os.ReadFile(palettePath)
	require.NoError(t, err, "read Jira field-palette.json at %s", palettePath)

	var palette fieldPaletteFixture
	require.NoError(t, json.Unmarshal(raw, &palette), "decode Jira field-palette.json")

	// 1. Event types must match the normalizer's supported canonical event-type set.
	wantTypes := append([]string(nil), supportedCanonicalTypes...)
	gotTypes := append([]string(nil), palette.EventTypes...)
	sort.Strings(wantTypes)
	sort.Strings(gotTypes)
	assert.Equal(t, wantTypes, gotTypes, "field-palette.json eventTypes must match supportedCanonicalTypes")

	// 2. Collect every attribute and list key actually emitted by Normalize across
	// all golden fixtures in testdata/.
	matches, err := filepath.Glob(filepath.Join("testdata", "*.payload.json"))
	require.NoError(t, err)
	require.NotEmpty(t, matches)

	fixedNow := time.Date(2026, 6, 1, 12, 1, 0, 0, time.UTC)
	emittedAttrs := make(map[string]bool)
	emittedLists := make(map[string]bool)

	for _, payloadPath := range matches {
		payload, readErr := os.ReadFile(payloadPath)
		require.NoError(t, readErr)

		res, normErr := Normalize(payload, Options{
			Now:              fixedNow,
			ExpectedSiteHost: "acme.atlassian.net",
			CloudID:          "11111111-2222-3333-4444-555555555555",
			DeliveryID:       "WH-palette-check",
			Retry:            "1",
		})
		require.NoError(t, normErr, "normalize %s", payloadPath)
		require.True(t, res.Handled, "expected %s to be handled", payloadPath)

		for k := range res.Event.Attributes {
			emittedAttrs[k] = true
		}
		for k := range res.Event.Lists {
			emittedLists[k] = true
		}
	}

	// 3. Verify every declared attribute path has form "event.attributes.<key>",
	// no duplicates, and resolves against the emitted trigger@v3 attributes.
	const attrPrefix = "event.attributes."
	declaredAttrs := make(map[string]bool, len(palette.Attributes))
	for _, desc := range palette.Attributes {
		require.True(t, strings.HasPrefix(desc.Path, attrPrefix),
			"attribute path %q must start with %q", desc.Path, attrPrefix)
		key := strings.TrimPrefix(desc.Path, attrPrefix)
		require.NotEmpty(t, key, "attribute path %q must name a key", desc.Path)
		assert.False(t, strings.Contains(key, "."), "attribute key %q must be a flat key", key)
		assert.False(t, declaredAttrs[key], "duplicate attribute path %q in field-palette.json", desc.Path)
		declaredAttrs[key] = true
		assert.True(t, emittedAttrs[key],
			"attribute %q declared in field-palette.json was never emitted by Normalize across golden fixtures", desc.Path)
	}
	for emittedKey := range emittedAttrs {
		assert.True(t, declaredAttrs[emittedKey],
			"attribute %q emitted by Normalize is missing from field-palette.json", attrPrefix+emittedKey)
	}

	// 4. Verify every declared list path has form "event.lists.<key>",
	// no duplicates, and resolves against the emitted trigger@v3 lists.
	const listPrefix = "event.lists."
	declaredLists := make(map[string]bool, len(palette.Lists))
	for _, desc := range palette.Lists {
		require.True(t, strings.HasPrefix(desc.Path, listPrefix),
			"list path %q must start with %q", desc.Path, listPrefix)
		key := strings.TrimPrefix(desc.Path, listPrefix)
		require.NotEmpty(t, key, "list path %q must name a key", desc.Path)
		assert.False(t, strings.Contains(key, "."), "list key %q must be a flat key", key)
		assert.False(t, declaredLists[key], "duplicate list path %q in field-palette.json", desc.Path)
		declaredLists[key] = true
		assert.True(t, emittedLists[key],
			"list %q declared in field-palette.json was never emitted by Normalize across golden fixtures", desc.Path)
	}
	for emittedKey := range emittedLists {
		assert.True(t, declaredLists[emittedKey],
			"list %q emitted by Normalize is missing from field-palette.json", listPrefix+emittedKey)
	}
}
