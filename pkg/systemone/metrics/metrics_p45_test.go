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

package metrics_test

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/systemone/metrics"
)

func TestPortableMetricDecls_SingleSource(t *testing.T) {
	decls := metrics.PortableMetricDecls()
	require.Len(t, decls, 3)

	computed, err := metrics.Compute(map[string]float64{"true": 0.8, "false": 0.2})
	require.NoError(t, err)
	require.Len(t, computed, len(decls))

	byName := make(map[string]metrics.PortableMetricDecl, len(decls))
	for _, d := range decls {
		byName[d.Name] = d
		assert.True(t, metrics.IsPortableMetric(d.Name), "decl %q must be portable", d.Name)
		got, ok := metrics.LookupPortableMetricDecl(d.Name)
		require.True(t, ok)
		assert.Equal(t, d, got)

		m, exists := computed[d.Name]
		require.True(t, exists, "Compute must emit metric %q", d.Name)
		assert.Equal(t, m.Unit, d.Unit)
		assert.Equal(t, m.Min, d.Min)
		assert.Equal(t, m.Max, d.Max)
		assert.Equal(t, []string{"bool", "choice"}, d.Primitives)
		assert.Equal(t, "returns_distribution", d.Requires)
	}

	assert.Equal(t, "higher_stronger", byName[metrics.NamePTop].Direction)
	assert.Equal(t, "higher_stronger", byName[metrics.NameMargin].Direction)
	assert.Equal(t, "lower_stronger", byName[metrics.NameNormEntropy].Direction)

	// Defensive copy check: mutating returned slice must not affect subsequent calls.
	decls[0].Name = "mutated"
	decls[0].Primitives[0] = "mutated"
	fresh := metrics.PortableMetricDecls()
	assert.Equal(t, metrics.NamePTop, fresh[0].Name)
	assert.Equal(t, "bool", fresh[0].Primitives[0])
}
