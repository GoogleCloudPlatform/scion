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
}
