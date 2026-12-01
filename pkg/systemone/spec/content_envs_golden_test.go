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

package spec_test

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"
)

type goldenContentEnvField struct {
	Path     string `json:"path"`
	Type     string `json:"type"`
	Grade    string `json:"grade"`
	MaxBytes int    `json:"max_bytes"`
}

type goldenContentEnv struct {
	Name          string                  `json:"name"`
	Version       int                     `json:"version"`
	Fields        []goldenContentEnvField `json:"fields"`
	MaxTotalBytes int                     `json:"max_total_bytes"`
}

func toGoldenContentEnv(env spec.ContentEnvironment) goldenContentEnv {
	fields := make([]goldenContentEnvField, 0, len(env.Fields))
	for _, f := range env.Fields {
		fields = append(fields, goldenContentEnvField{
			Path:     f.Name,
			Type:     string(f.Kind),
			Grade:    string(f.Trust),
			MaxBytes: f.MaxBytes,
		})
	}
	return goldenContentEnv{
		Name:          env.Name,
		Version:       env.Version,
		Fields:        fields,
		MaxTotalBytes: env.MaxTotalBytes,
	}
}

// rulefactsRootNames lists the reserved rulefacts CEL fact roots that
// non-facts System One content environments must never declare (design §5
// condition 2).
var rulefactsRootNames = map[string]bool{
	"message":      true,
	"event":        true,
	"sender":       true,
	"recipient":    true,
	"actor":        true,
	"target":       true,
	"conversation": true,
	"delivery":     true,
	"mentions":     true,
}

// TestContentEnvsGolden_AppendOnlyAndNonFacts pins the append-only System One
// content environment golden (pkg/systemone/spec/testdata/content_envs.golden.json)
// for consumers in scope (currently system_one_evaluate only; ptone/scion#10138,
// design §5 condition 2):
//   - every in-scope registered content environment has an entry keyed as
//     "<consumer>/<env>@v<version>";
//   - existing entries are byte-identical (modifying a field set requires a new
//     @v2 entry, never editing @v1);
//   - evaluate@v1 declares no choice sets, no rulefacts root names, and only
//     untrusted content fields.
func TestContentEnvsGolden_AppendOnlyAndNonFacts(t *testing.T) {
	inScope := []struct {
		consumer string
		env      spec.ContentEnvironment
	}{
		{
			consumer: spec.EvaluateConsumerName,
			env:      spec.EvaluateContentEnv(),
		},
	}

	goldenPath := filepath.Join("testdata", "content_envs.golden.json")
	rawGolden, err := os.ReadFile(goldenPath)
	require.NoError(t, err, "read %s", goldenPath)

	var goldenMap map[string]json.RawMessage
	require.NoError(t, json.Unmarshal(rawGolden, &goldenMap), "parse %s", goldenPath)

	for _, item := range inScope {
		require.NoError(t, item.env.Validate(), "env %s/%s must be valid", item.consumer, item.env.Name)
		assert.Empty(t, item.env.ChoiceSets, "env %s/%s must declare no choice sets (draft 3 §4.2)", item.consumer, item.env.Name)

		for _, f := range item.env.Fields {
			assert.Equal(t, spec.TrustUntrusted, f.Trust,
				"field %q in %s/%s must be untrusted content", f.Name, item.consumer, item.env.Name)
			root := strings.Split(f.Name, ".")[0]
			assert.False(t, rulefactsRootNames[root],
				"field %q in %s/%s must not use reserved rulefacts root %q", f.Name, item.consumer, item.env.Name, root)
			assert.False(t, rulefactsRootNames[f.Name],
				"field %q in %s/%s must not use reserved rulefacts name", f.Name, item.consumer, item.env.Name)
		}

		key := fmt.Sprintf("%s/%s@v%d", item.consumer, item.env.Name, item.env.Version)
		rawEntry, ok := goldenMap[key]
		require.True(t, ok, "missing append-only golden entry %q in %s", key, goldenPath)

		gotBytes, err := json.Marshal(toGoldenContentEnv(item.env))
		require.NoError(t, err)
		var wantCanonical, gotCanonical any
		require.NoError(t, json.Unmarshal(rawEntry, &wantCanonical))
		require.NoError(t, json.Unmarshal(gotBytes, &gotCanonical))
		wantNorm, err := json.Marshal(wantCanonical)
		require.NoError(t, err)
		gotNorm, err := json.Marshal(gotCanonical)
		require.NoError(t, err)

		assert.Equal(t, string(wantNorm), string(gotNorm),
			"content environment %q drifted from append-only golden %s; bump version (@v%d) instead of editing existing entry",
			key, goldenPath, item.env.Version+1)
	}
}
