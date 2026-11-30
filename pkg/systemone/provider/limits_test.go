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

package provider_test

import (
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/systemone/provider"
	"github.com/GoogleCloudPlatform/scion/pkg/systemone/spec"
	"github.com/stretchr/testify/assert"
)

func TestQuestionLimits(t *testing.T) {
	t.Run("SingleSpecQuestionLimit", func(t *testing.T) {
		assert.Equal(t, spec.MaxQuestionsPerSpec, provider.SingleSpecQuestionLimit(provider.Capabilities{MaxQuestionsPerRequest: 64}))
		assert.Equal(t, spec.MaxQuestionsPerSpec, provider.SingleSpecQuestionLimit(provider.Capabilities{MaxQuestionsPerRequest: 0}))
		assert.Equal(t, 4, provider.SingleSpecQuestionLimit(provider.Capabilities{MaxQuestionsPerRequest: 4}))
		assert.Equal(t, 8, provider.SingleSpecQuestionLimit(provider.Capabilities{MaxQuestionsPerRequest: 8}))
	})

	t.Run("UnionQuestionLimit", func(t *testing.T) {
		caps64 := provider.Capabilities{MaxQuestionsPerRequest: 64}
		// Unattested (<= 0) -> 0 (ineligible).
		assert.Equal(t, 0, provider.UnionQuestionLimit(caps64, 0))
		assert.Equal(t, 0, provider.UnionQuestionLimit(caps64, -1))
		// Adapter with 0 cap -> 0.
		assert.Equal(t, 0, provider.UnionQuestionLimit(provider.Capabilities{MaxQuestionsPerRequest: 0}, 16))
		// Attested 16 with adapter 64 -> 16 (never capped at spec.MaxQuestionsPerSpec = 8).
		assert.Equal(t, 16, provider.UnionQuestionLimit(caps64, 16))
		// Attested 64 with adapter 64 -> clamped to MaxBatchQuestionsCeiling (32).
		assert.Equal(t, provider.MaxBatchQuestionsCeiling, provider.UnionQuestionLimit(caps64, 64))
		// Adapter cap smaller than attested -> adapter cap wins.
		assert.Equal(t, 12, provider.UnionQuestionLimit(provider.Capabilities{MaxQuestionsPerRequest: 12}, 16))
	})

	t.Run("CodecRequestQuestionCap", func(t *testing.T) {
		assert.Equal(t, 32, provider.CodecRequestQuestionCap(provider.Capabilities{MaxQuestionsPerRequest: 64}))
		assert.Equal(t, 32, provider.CodecRequestQuestionCap(provider.Capabilities{MaxQuestionsPerRequest: 32}))
		assert.Equal(t, 32, provider.CodecRequestQuestionCap(provider.Capabilities{MaxQuestionsPerRequest: 0}))
		assert.Equal(t, 16, provider.CodecRequestQuestionCap(provider.Capabilities{MaxQuestionsPerRequest: 16}))
	})
}
