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

package templateoverrides

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hubclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func intPtr(v int) *int { return &v }

func TestDecodeStrictJSON_ValidNormalizationAndPruning(t *testing.T) {
	raw := json.RawMessage(`{
		" Developer ": {"harnessConfig": " antigravity ", "model": " large ", "thinkingLevel": 50},
		"v1.coordinator_2-rc": {"model": "medium"},
		"empty-pruned": {"harnessConfig": "", "model": "  ", "thinkingLevel": null},
		"empty-obj": {}
	}`)
	got, err := DecodeStrictJSON(raw)
	require.NoError(t, err)
	require.Len(t, got, 2)
	assert.Equal(t, hubclient.ProjectTemplateOverride{
		HarnessConfig: "antigravity",
		Model:         "large",
		ThinkingLevel: intPtr(50),
	}, got["developer"])
	assert.Equal(t, hubclient.ProjectTemplateOverride{
		Model: "medium",
	}, got["v1.coordinator_2-rc"])
	assert.NotContains(t, got, "empty-pruned")
	assert.NotContains(t, got, "empty-obj")
}

func TestDecodeStrictJSON_NullAndEmptyObject(t *testing.T) {
	gotNull, err := DecodeStrictJSON(json.RawMessage(`null`))
	require.NoError(t, err)
	assert.Nil(t, gotNull)

	gotEmpty, err := DecodeStrictJSON(json.RawMessage(`{}`))
	require.NoError(t, err)
	assert.NotNil(t, gotEmpty)
	assert.Empty(t, gotEmpty)
}

func TestDecodeStrictJSON_RejectsInvalidInputs(t *testing.T) {
	cases := []struct {
		name    string
		raw     string
		wantSub string
	}{
		{
			name:    "not an object",
			raw:     `["developer"]`,
			wantSub: "JSON object",
		},
		{
			name:    "null entry value",
			raw:     `{"developer": null}`,
			wantSub: "not null",
		},
		{
			name:    "invalid slug leading dash",
			raw:     `{"-dev": {"model": "large"}}`,
			wantSub: "invalid template slug",
		},
		{
			name:    "invalid slug slash",
			raw:     `{"a/b": {"model": "large"}}`,
			wantSub: "invalid template slug",
		},
		{
			name:    "invalid slug too long",
			raw:     fmt.Sprintf(`{%q: {"model": "large"}}`, strings.Repeat("a", MaxSlugLen+1)),
			wantSub: "invalid template slug",
		},
		{
			name:    "case folding collision",
			raw:     `{"Developer": {"model": "large"}, "developer": {"model": "medium"}}`,
			wantSub: "duplicate template slug",
		},
		{
			name:    "unknown disallowed field env",
			raw:     `{"developer": {"env": {"FOO": "bar"}}}`,
			wantSub: `unknown or disallowed field "env"`,
		},
		{
			name:    "unknown disallowed field image",
			raw:     `{"developer": {"image": "evil:latest"}}`,
			wantSub: `unknown or disallowed field "image"`,
		},
		{
			name:    "snake case typo harness_config",
			raw:     `{"developer": {"harness_config": "antigravity"}}`,
			wantSub: `unknown or disallowed field "harness_config"`,
		},
		{
			name:    "case variant field Model",
			raw:     `{"developer": {"Model": "large"}}`,
			wantSub: `unknown or disallowed field "Model"`,
		},
		{
			name:    "reserved shell harnessConfig lowercase",
			raw:     `{"developer": {"harnessConfig": "shell"}}`,
			wantSub: "reserved",
		},
		{
			name:    "reserved shell harnessConfig uppercase",
			raw:     `{"developer": {"harnessConfig": "SHELL"}}`,
			wantSub: "reserved",
		},
		{
			name:    "path traversal harnessConfig",
			raw:     `{"developer": {"harnessConfig": "../evil"}}`,
			wantSub: "single valid harness-config name",
		},
		{
			name:    "harnessConfig too long",
			raw:     fmt.Sprintf(`{"developer": {"harnessConfig": %q}}`, strings.Repeat("a", MaxHarnessConfigLen+1)),
			wantSub: "exceeds maximum length",
		},
		{
			name:    "harnessConfig control char",
			raw:     `{"developer": {"harnessConfig": "foo\u0007bar"}}`,
			wantSub: "control characters",
		},
		{
			name:    "model leading dash",
			raw:     `{"developer": {"model": "--dangerously-skip-permissions"}}`,
			wantSub: "must not start with '-'",
		},
		{
			name:    "model internal space",
			raw:     `{"developer": {"model": "gpt 5"}}`,
			wantSub: "must not contain whitespace",
		},
		{
			name:    "model internal tab",
			raw:     `{"developer": {"model": "gpt\t5"}}`,
			wantSub: "control characters",
		},
		{
			name:    "model too long",
			raw:     fmt.Sprintf(`{"developer": {"model": %q}}`, strings.Repeat("m", MaxModelLen+1)),
			wantSub: "exceeds maximum length",
		},
		{
			name:    "thinkingLevel zero",
			raw:     `{"developer": {"thinkingLevel": 0}}`,
			wantSub: "between 1 and 100",
		},
		{
			name:    "thinkingLevel negative",
			raw:     `{"developer": {"thinkingLevel": -5}}`,
			wantSub: "between 1 and 100",
		},
		{
			name:    "thinkingLevel over 100",
			raw:     `{"developer": {"thinkingLevel": 101}}`,
			wantSub: "between 1 and 100",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := DecodeStrictJSON(json.RawMessage(tc.raw))
			require.Error(t, err)
			assert.Contains(t, err.Error(), tc.wantSub)
		})
	}
}

func TestDecodeStrictJSON_MaxEntriesEnforced(t *testing.T) {
	m := make(map[string]map[string]string, MaxEntries+1)
	for i := 0; i <= MaxEntries; i++ {
		m[fmt.Sprintf("tmpl-%03d", i)] = map[string]string{"model": "large"}
	}
	b, err := json.Marshal(m)
	require.NoError(t, err)

	_, err = DecodeStrictJSON(b)
	require.Error(t, err)
	assert.Contains(t, err.Error(), "at most 100 entries")

	delete(m, fmt.Sprintf("tmpl-%03d", MaxEntries))
	b, err = json.Marshal(m)
	require.NoError(t, err)
	got, err := DecodeStrictJSON(b)
	require.NoError(t, err)
	assert.Len(t, got, MaxEntries)
}

func TestMarshalParseLookupEqual(t *testing.T) {
	orig := map[string]hubclient.ProjectTemplateOverride{
		"developer":   {HarnessConfig: "antigravity", Model: "large", ThinkingLevel: intPtr(60)},
		"coordinator": {HarnessConfig: "antigravity", Model: "medium"},
	}
	encoded, err := MarshalAnnotation(orig)
	require.NoError(t, err)
	assert.Equal(t, `{"coordinator":{"harnessConfig":"antigravity","model":"medium"},"developer":{"harnessConfig":"antigravity","model":"large","thinkingLevel":60}}`, encoded)

	parsed, err := ParseAnnotation(encoded)
	require.NoError(t, err)
	assert.True(t, Equal(orig, parsed))

	ov, err := Lookup(encoded, "Developer")
	require.NoError(t, err)
	require.NotNil(t, ov)
	assert.Equal(t, "antigravity", ov.HarnessConfig)
	assert.Equal(t, "large", ov.Model)
	require.NotNil(t, ov.ThinkingLevel)
	assert.Equal(t, 60, *ov.ThinkingLevel)

	missing, err := Lookup(encoded, "unknown")
	require.NoError(t, err)
	assert.Nil(t, missing)

	_, err = Lookup("{bad-json", "developer")
	require.Error(t, err)

	assert.True(t, Equal(nil, map[string]hubclient.ProjectTemplateOverride{}))
	assert.False(t, Equal(orig, map[string]hubclient.ProjectTemplateOverride{}))
}
