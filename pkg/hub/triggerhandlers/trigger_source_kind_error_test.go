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

package triggerhandlers

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestUnsupportedTriggerSourceKindError_LengthCap(t *testing.T) {
	decodeMsg := func(t *testing.T, rec *httptest.ResponseRecorder) string {
		t.Helper()
		require.Equal(t, http.StatusBadRequest, rec.Code)
		var env struct {
			Error struct {
				Code    string `json:"code"`
				Message string `json:"message"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
		return env.Error.Message
	}

	t.Run("short_kind_preserved", func(t *testing.T) {
		rec := httptest.NewRecorder()
		UnsupportedTriggerSourceKindError(rec, "slack")
		msg := decodeMsg(t, rec)
		assert.Contains(t, msg, `unsupported source kind "slack"`)
		assert.NotContains(t, msg, "...")
	})

	t.Run("exact_cap_preserved", func(t *testing.T) {
		exact := strings.Repeat("a", 64)
		rec := httptest.NewRecorder()
		UnsupportedTriggerSourceKindError(rec, exact)
		msg := decodeMsg(t, rec)
		assert.Contains(t, msg, `unsupported source kind "`+exact+`"`)
		assert.NotContains(t, msg, "...")
	})

	t.Run("oversized_ascii_truncated", func(t *testing.T) {
		oversized := strings.Repeat("x", 1024) + "TAIL_CANARY_MUST_NOT_ECHO"
		rec := httptest.NewRecorder()
		UnsupportedTriggerSourceKindError(rec, oversized)
		msg := decodeMsg(t, rec)
		wantPrefix := `unsupported source kind "` + strings.Repeat("x", 64) + `..."`
		assert.Contains(t, msg, wantPrefix)
		assert.NotContains(t, msg, "TAIL_CANARY_MUST_NOT_ECHO")
		assert.Less(t, len(msg), 256, "error message must stay bounded")
	})

	t.Run("multibyte_utf8_boundary", func(t *testing.T) {
		// 63 ASCII bytes + 2-byte UTF-8 rune 'é' straddles the 64-byte boundary.
		oversized := strings.Repeat("a", 63) + "é" + "TAIL_UTF8"
		rec := httptest.NewRecorder()
		UnsupportedTriggerSourceKindError(rec, oversized)
		msg := decodeMsg(t, rec)
		assert.True(t, utf8.ValidString(msg), "truncated message must be valid UTF-8")
		wantPrefix := `unsupported source kind "` + strings.Repeat("a", 63) + `..."`
		assert.Contains(t, msg, wantPrefix)
		assert.NotContains(t, msg, "TAIL_UTF8")
	})
}
