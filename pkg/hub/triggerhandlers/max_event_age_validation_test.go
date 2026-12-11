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
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestValidateTriggerMaxEventAge(t *testing.T) {
	t.Parallel()

	cases := []struct {
		name    string
		value   int
		wantErr bool
	}{
		{name: "zero_default", value: 0, wantErr: false},
		{name: "negative", value: -1, wantErr: true},
		{name: "below_min_59", value: 59, wantErr: true},
		{name: "exact_min_60", value: 60, wantErr: false},
		{name: "default_equivalent_600", value: 600, wantErr: false},
		{name: "exact_max_86400", value: 86400, wantErr: false},
		{name: "above_max_86401", value: 86401, wantErr: true},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			err := ValidateTriggerMaxEventAge(tc.value)
			if tc.wantErr {
				require.Error(t, err)
				assert.Contains(t, err.Error(), "maxEventAgeSeconds")
			} else {
				require.NoError(t, err)
			}
		})
	}
}

func TestValidateTriggerMatchRoute_MaxEventAgeSeconds(t *testing.T) {
	t.Parallel()

	svc := New(&fakeDeps{})
	projectID := "proj-validate-max-age"

	postValidate := func(body map[string]any) *httptest.ResponseRecorder {
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		req := httptest.NewRequest(http.MethodPost, "/api/v1/projects/"+projectID+"/triggers/validate", bytes.NewReader(raw))
		rec := httptest.NewRecorder()
		svc.ValidateTriggerMatch(rec, req, projectID)
		return rec
	}

	t.Run("accepts_valid_override", func(t *testing.T) {
		rec := postValidate(map[string]any{
			"sourceKind":         "webhook",
			"maxEventAgeSeconds": 3600,
			"match": map[string]any{
				"types": []string{"webhook.received"},
			},
		})
		require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
		var resp ValidateTriggerMatchResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.True(t, resp.Valid)
	})

	for _, invalid := range []int{59, 86401, -10} {
		t.Run("rejects_out_of_range", func(t *testing.T) {
			rec := postValidate(map[string]any{
				"sourceKind":         "webhook",
				"maxEventAgeSeconds": invalid,
				"match": map[string]any{
					"types": []string{"webhook.received"},
				},
			})
			require.Equal(t, http.StatusBadRequest, rec.Code, rec.Body.String())
			var env struct {
				Error struct {
					Code    string         `json:"code"`
					Details map[string]any `json:"details"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &env))
			assert.Equal(t, apierr.ErrCodeValidationError, env.Error.Code)
			assert.Equal(t, "maxEventAgeSeconds", env.Error.Details["field"])
		})
	}
}
