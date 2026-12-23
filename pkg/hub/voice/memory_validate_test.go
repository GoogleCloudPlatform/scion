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

package voice

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateMemoryContent_CJKNotRejectedAsHighEntropySecret(t *testing.T) {
	// CJK sentences written without spaces exceed 32 bytes and even 24 runes
	// while containing ASCII letters and digits; they must not trigger the
	// ASCII high-entropy secret heuristic.
	cjkCases := []string{
		"毎週木曜日にプロジェクトAlpha2のリリースノートを確認してください",
		"请用简短的两句话回复我关于Release3和Atlas9的所有项目进度更新说明",
		"프로젝트Alpha1의릴리스노트는매주목요일오후3시에확인하고요약해주세요",
	}
	for _, tc := range cjkCases {
		require.NoError(t, ValidateMemoryContent("release notes", tc, tc),
			"legitimate CJK memory text %q must not be rejected as a secret", tc)
	}

	// Genuine ASCII high-entropy tokens must still be rejected.
	err := ValidateMemoryContent("api", "aB3dE5fG7hI9jK1lM3nO5pQ7rS9tU1vW", "display")
	require.Error(t, err)
	assert.Equal(t, secretRejectionMessage, err.Error())
}
