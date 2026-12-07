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

package hub

import (
	"errors"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestNormalizeUserDisplayName(t *testing.T) {
	exact128 := strings.Repeat("a", 128)
	tooLong129 := strings.Repeat("a", 129)
	exact128Unicode := strings.Repeat("é", 128)
	tooLong129Unicode := strings.Repeat("é", 129)
	// NFD "e" + combining acute accent (U+0301) -> NFC "é" (U+00E9)
	nfdJose := "Jose\u0301 Garci\u0301a"
	nfcJose := "Jos\u00e9 Garc\u00eda"
	// 128 NFD "e\u0301" pairs = 256 runes before NFC, 128 runes after NFC
	exact128NFD := strings.Repeat("e\u0301", 128)

	tests := []struct {
		name       string
		input      string
		want       string
		wantErr    error
		wantReason string
	}{
		{
			name:  "simple ascii name",
			input: "Alice Smith",
			want:  "Alice Smith",
		},
		{
			name:  "trims leading and trailing spaces and collapses internal spaces",
			input: "  Alice   Smith  ",
			want:  "Alice Smith",
		},
		{
			name:  "collapses NBSP and ideographic spaces",
			input: "\u00a0Alice\u00a0\u3000Smith\u00a0",
			want:  "Alice Smith",
		},
		{
			name:  "NFC normalizes decomposed unicode",
			input: nfdJose,
			want:  nfcJose,
		},
		{
			name:  "valid unicode scripts and punctuation",
			input: "O'Brien-Müller (田中 太郎)",
			want:  "O'Brien-Müller (田中 太郎)",
		},
		{
			name:  "single character name",
			input: "X",
			want:  "X",
		},
		{
			name:  "exact 128 ascii runes allowed",
			input: exact128,
			want:  exact128,
		},
		{
			name:  "exact 128 runes with surrounding spaces allowed",
			input: "  " + exact128 + "  ",
			want:  exact128,
		},
		{
			name:  "exact 128 multibyte runes allowed",
			input: exact128Unicode,
			want:  exact128Unicode,
		},
		{
			name:  "128 NFD pairs normalize to 128 NFC runes and pass",
			input: exact128NFD,
			want:  exact128Unicode,
		},
		{
			name:       "empty string rejected as blank",
			input:      "",
			wantErr:    ErrDisplayNameBlank,
			wantReason: "blank",
		},
		{
			name:       "spaces only rejected as blank",
			input:      "   \u00a0  ",
			wantErr:    ErrDisplayNameBlank,
			wantReason: "blank",
		},
		{
			name:       "129 ascii runes rejected as too_long",
			input:      tooLong129,
			wantErr:    ErrDisplayNameTooLong,
			wantReason: "too_long",
		},
		{
			name:       "129 multibyte runes rejected as too_long",
			input:      tooLong129Unicode,
			wantErr:    ErrDisplayNameTooLong,
			wantReason: "too_long",
		},
		{
			name:       "contains at sign rejected",
			input:      "alice@example.com",
			wantErr:    ErrDisplayNameAt,
			wantReason: "at_sign",
		},
		{
			name:       "standalone at sign rejected",
			input:      "@",
			wantErr:    ErrDisplayNameAt,
			wantReason: "at_sign",
		},
		{
			name:       "newline rejected as invalid_char",
			input:      "Alice\nSmith",
			wantErr:    ErrDisplayNameInvalidChar,
			wantReason: "invalid_char",
		},
		{
			name:       "carriage return rejected as invalid_char",
			input:      "Alice\rSmith",
			wantErr:    ErrDisplayNameInvalidChar,
			wantReason: "invalid_char",
		},
		{
			name:       "tab rejected as invalid_char",
			input:      "Alice\tSmith",
			wantErr:    ErrDisplayNameInvalidChar,
			wantReason: "invalid_char",
		},
		{
			name:       "NUL control char rejected as invalid_char",
			input:      "Alice\x00Smith",
			wantErr:    ErrDisplayNameInvalidChar,
			wantReason: "invalid_char",
		},
		{
			name:       "DEL control char rejected as invalid_char",
			input:      "Alice\x7fSmith",
			wantErr:    ErrDisplayNameInvalidChar,
			wantReason: "invalid_char",
		},
		{
			name:       "bidi RLO U+202E rejected as invalid_char",
			input:      "Alice \u202eSmith",
			wantErr:    ErrDisplayNameInvalidChar,
			wantReason: "invalid_char",
		},
		{
			name:       "bidi LRI U+2066 rejected as invalid_char",
			input:      "Alice \u2066Smith",
			wantErr:    ErrDisplayNameInvalidChar,
			wantReason: "invalid_char",
		},
		{
			name:       "zero-width space U+200B rejected as invalid_char",
			input:      "Alice\u200bSmith",
			wantErr:    ErrDisplayNameInvalidChar,
			wantReason: "invalid_char",
		},
		{
			name:       "BOM U+FEFF rejected as invalid_char",
			input:      "\ufeffAlice",
			wantErr:    ErrDisplayNameInvalidChar,
			wantReason: "invalid_char",
		},
		{
			name:       "line separator U+2028 rejected as invalid_char",
			input:      "Alice\u2028Smith",
			wantErr:    ErrDisplayNameInvalidChar,
			wantReason: "invalid_char",
		},
		{
			name:       "paragraph separator U+2029 rejected as invalid_char",
			input:      "Alice\u2029Smith",
			wantErr:    ErrDisplayNameInvalidChar,
			wantReason: "invalid_char",
		},
		{
			name:       "invalid UTF-8 rejected as invalid_char",
			input:      "Alice\xffSmith",
			wantErr:    ErrDisplayNameInvalidChar,
			wantReason: "invalid_char",
		},
	}

	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got, err := NormalizeUserDisplayName(tc.input)
			if tc.wantErr != nil {
				require.Error(t, err)
				assert.True(t, errors.Is(err, tc.wantErr), "got error %v, want %v", err, tc.wantErr)
				assert.Equal(t, tc.wantReason, displayNameValidationReason(err))
				assert.Empty(t, got)
				return
			}
			require.NoError(t, err)
			assert.Equal(t, tc.want, got)
		})
	}
}
