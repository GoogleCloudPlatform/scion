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

package cmd

import (
	"bytes"
	"encoding/json"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestWriteAPIErrorJSON(t *testing.T) {
	t.Run("injects_request_id_preserving_raw_field_order", func(t *testing.T) {
		raw := []byte(`{"error":{"message":"bad spec","code":"invalid_rule","details":{"path":"spec.version"}},"meta":1}`)
		apiErr := &apiclient.APIError{
			StatusCode: 400,
			Code:       "invalid_rule",
			Message:    "bad spec",
			RequestID:  "req-hdr-400",
		}
		var out bytes.Buffer
		require.NoError(t, writeAPIErrorJSON(&out, raw, apiErr))
		assert.Equal(t,
			`{"error":{"message":"bad spec","code":"invalid_rule","details":{"path":"spec.version"},"request_id":"req-hdr-400"},"meta":1}`+"\n",
			out.String(),
		)
	})

	t.Run("preserves_existing_request_id_without_duplicating", func(t *testing.T) {
		raw := []byte(`{"error":{"code":"forbidden","message":"nope","request_id":"req-body"}}`)
		apiErr := &apiclient.APIError{
			StatusCode: 403,
			Code:       "forbidden",
			Message:    "nope",
			RequestID:  "req-hdr",
		}
		var out bytes.Buffer
		require.NoError(t, writeAPIErrorJSON(&out, raw, apiErr))
		assert.Equal(t, string(raw)+"\n", out.String())
	})

	t.Run("empty_error_object_receives_request_id", func(t *testing.T) {
		raw := []byte(`{"error":{}}`)
		apiErr := &apiclient.APIError{StatusCode: 400, RequestID: "req-empty"}
		var out bytes.Buffer
		require.NoError(t, writeAPIErrorJSON(&out, raw, apiErr))
		assert.Equal(t, `{"error":{"request_id":"req-empty"}}`+"\n", out.String())
	})

	t.Run("omits_request_id_when_absent", func(t *testing.T) {
		raw := []byte(`{"error":{"code":"not_found","message":"Endpoint not found"}}`)
		apiErr := &apiclient.APIError{StatusCode: 404, Code: "not_found", Message: "Endpoint not found"}
		var out bytes.Buffer
		require.NoError(t, writeAPIErrorJSON(&out, raw, apiErr))
		assert.Equal(t, string(raw)+"\n", out.String())
	})

	t.Run("non_json_fallback_uses_snake_case_request_id", func(t *testing.T) {
		apiErr := &apiclient.APIError{
			StatusCode: 502,
			Code:       "internal_error",
			Message:    "<html>bad gateway</html>",
			RequestID:  "req-502",
		}
		var out bytes.Buffer
		require.NoError(t, writeAPIErrorJSON(&out, []byte("<html>bad gateway</html>"), apiErr))

		var decoded map[string]map[string]any
		require.NoError(t, json.Unmarshal(out.Bytes(), &decoded))
		assert.Equal(t, "internal_error", decoded["error"]["code"])
		assert.Equal(t, "<html>bad gateway</html>", decoded["error"]["message"])
		assert.Equal(t, "req-502", decoded["error"]["request_id"])
		_, hasCamel := decoded["error"]["requestId"]
		assert.False(t, hasCamel, "fallback envelope must use snake_case request_id, not requestId")
	})

	t.Run("non_json_fallback_omits_request_id_when_absent", func(t *testing.T) {
		apiErr := &apiclient.APIError{
			StatusCode: 502,
			Code:       "internal_error",
			Message:    "bad gateway",
		}
		var out bytes.Buffer
		require.NoError(t, writeAPIErrorJSON(&out, []byte("bad gateway"), apiErr))

		var decoded map[string]map[string]any
		require.NoError(t, json.Unmarshal(out.Bytes(), &decoded))
		_, hasReqID := decoded["error"]["request_id"]
		assert.False(t, hasReqID)
	})

	t.Run("does_not_html_escape_injected_request_id_or_fallback", func(t *testing.T) {
		raw := []byte(`{"error":{"code":"invalid_rule","message":"bad"}}`)
		apiErr := &apiclient.APIError{
			StatusCode: 400,
			Code:       "invalid_rule",
			Message:    "bad",
			RequestID:  "req<1>&2",
		}
		var out bytes.Buffer
		require.NoError(t, writeAPIErrorJSON(&out, raw, apiErr))
		assert.Contains(t, out.String(), `"request_id":"req<1>&2"`)
		assert.NotContains(t, out.String(), `\u003c`)
		assert.NotContains(t, out.String(), `\u003e`)
		assert.NotContains(t, out.String(), `\u0026`)

		fallbackErr := &apiclient.APIError{
			StatusCode: 502,
			Code:       "internal_error",
			Message:    "<html>a&b</html>",
			RequestID:  "req<1>&2",
		}
		var fallbackOut bytes.Buffer
		require.NoError(t, writeAPIErrorJSON(&fallbackOut, []byte("<html>a&b</html>"), fallbackErr))
		assert.Contains(t, fallbackOut.String(), `"message": "<html>a&b</html>"`)
		assert.Contains(t, fallbackOut.String(), `"request_id": "req<1>&2"`)
		assert.NotContains(t, fallbackOut.String(), `\u003c`)
		assert.NotContains(t, fallbackOut.String(), `\u003e`)
		assert.NotContains(t, fallbackOut.String(), `\u0026`)
	})

	t.Run("indented_json_receives_request_id", func(t *testing.T) {
		raw := []byte("{\n  \"error\": {\n    \"code\": \"invalid_rule\",\n    \"message\": \"bad spec\"\n  }\n}")
		apiErr := &apiclient.APIError{StatusCode: 400, RequestID: "req-pretty"}
		var out bytes.Buffer
		require.NoError(t, writeAPIErrorJSON(&out, raw, apiErr))

		var decoded map[string]map[string]any
		require.NoError(t, json.Unmarshal(out.Bytes(), &decoded), "output=%s", out.String())
		assert.Equal(t, "invalid_rule", decoded["error"]["code"])
		assert.Equal(t, "bad spec", decoded["error"]["message"])
		assert.Equal(t, "req-pretty", decoded["error"]["request_id"])
	})

	t.Run("non_object_error_preserved_unchanged", func(t *testing.T) {
		for _, tc := range []struct {
			name string
			raw  string
		}{
			{name: "string", raw: `{"error":"something went wrong"}`},
			{name: "null", raw: `{"error":null}`},
		} {
			t.Run(tc.name, func(t *testing.T) {
				apiErr := &apiclient.APIError{StatusCode: 400, RequestID: "req-non-obj"}
				var out bytes.Buffer
				require.NoError(t, writeAPIErrorJSON(&out, []byte(tc.raw), apiErr))
				assert.Equal(t, tc.raw+"\n", out.String())
			})
		}
	})

	t.Run("nested_error_without_top_level_error_preserved_unchanged", func(t *testing.T) {
		raw := `{"outer":{"error":{"code":"inner","message":"nested"}},"status":"fail"}`
		apiErr := &apiclient.APIError{StatusCode: 400, RequestID: "req-nested"}
		var out bytes.Buffer
		require.NoError(t, writeAPIErrorJSON(&out, []byte(raw), apiErr))
		assert.Equal(t, raw+"\n", out.String())
	})

	t.Run("top_level_array_preserved_unchanged", func(t *testing.T) {
		raw := `[{"error":{"code":"bad","message":"array element"}}]`
		apiErr := &apiclient.APIError{StatusCode: 400, RequestID: "req-array"}
		var out bytes.Buffer
		require.NoError(t, writeAPIErrorJSON(&out, []byte(raw), apiErr))
		assert.Equal(t, raw+"\n", out.String())
	})
}
