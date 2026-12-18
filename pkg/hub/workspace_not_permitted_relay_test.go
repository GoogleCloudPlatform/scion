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
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRelayBrokerRefusal_WorkspaceNotPermitted(t *testing.T) {
	reasons := []string{
		api.WorkspaceNotPermittedReasonProjectPathUnresolved,
		api.WorkspaceNotPermittedReasonRootsUnresolved,
		api.WorkspaceNotPermittedReasonOutsidePermittedRoots,
		api.WorkspaceNotPermittedReasonInvalidSource,
	}

	for _, reason := range reasons {
		t.Run("reason_"+reason, func(t *testing.T) {
			body, err := json.Marshal(map[string]interface{}{
				"error": map[string]interface{}{
					"code":    api.LaunchCodeWorkspaceNotPermitted,
					"message": "broker raw text with /home/scion/.scion/projects/secret",
					"details": map[string]interface{}{
						api.BrokerErrDetailReason: reason,
						"leaked_path":             "/home/scion/.scion/projects/secret",
					},
				},
			})
			require.NoError(t, err)

			se := &brokerStatusError{StatusCode: http.StatusBadRequest, Body: string(body)}
			rec := httptest.NewRecorder()
			relayed := relayBrokerRefusal(rec, se)
			require.True(t, relayed)
			assert.Equal(t, http.StatusBadRequest, rec.Code)

			var resp struct {
				Error struct {
					Code    string                 `json:"code"`
					Message string                 `json:"message"`
					Details map[string]interface{} `json:"details"`
				} `json:"error"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
			assert.Equal(t, api.LaunchCodeWorkspaceNotPermitted, resp.Error.Code)
			assert.Equal(t, api.WorkspaceNotPermittedMessage(reason), resp.Error.Message)
			assert.Equal(t, map[string]interface{}{api.BrokerErrDetailReason: reason}, resp.Error.Details)
			assert.NotContains(t, rec.Body.String(), "/home/scion")
			assert.NotContains(t, rec.Body.String(), "secret")

			// dispatchFailureText and brokerFailureDetails stay path-free too.
			txt := dispatchFailureText(se)
			assert.Equal(t, api.LaunchCodeWorkspaceNotPermitted+": "+api.WorkspaceNotPermittedMessage(reason), txt)
			assert.NotContains(t, txt, "/home/scion")
			assert.Equal(t, map[string]interface{}{api.BrokerErrDetailReason: reason}, brokerFailureDetails(se))
		})
	}

	t.Run("unrecognized_or_path_bearing_reason_is_dropped", func(t *testing.T) {
		body, err := json.Marshal(map[string]interface{}{
			"error": map[string]interface{}{
				"code":    api.LaunchCodeWorkspaceNotPermitted,
				"message": "outside /home/scion/.scion/projects/secret",
				"details": map[string]interface{}{
					api.BrokerErrDetailReason: "/home/scion/.scion/projects/secret",
				},
			},
		})
		require.NoError(t, err)

		se := &brokerStatusError{StatusCode: http.StatusBadRequest, Body: string(body)}
		rec := httptest.NewRecorder()
		require.True(t, relayBrokerRefusal(rec, se))
		assert.Equal(t, http.StatusBadRequest, rec.Code)

		var resp struct {
			Error struct {
				Code    string                 `json:"code"`
				Message string                 `json:"message"`
				Details map[string]interface{} `json:"details"`
			} `json:"error"`
		}
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, api.LaunchCodeWorkspaceNotPermitted, resp.Error.Code)
		assert.Equal(t, api.WorkspaceNotPermittedMessage(""), resp.Error.Message)
		assert.Nil(t, resp.Error.Details)
		assert.NotContains(t, rec.Body.String(), "/home/scion")
		assert.Nil(t, brokerFailureDetails(se))
		assert.Equal(t, api.LaunchCodeWorkspaceNotPermitted+": "+api.WorkspaceNotPermittedMessage(""), dispatchFailureText(se))
	})

	t.Run("missing_reason_falls_back_to_generic_remediation", func(t *testing.T) {
		se := &brokerStatusError{
			StatusCode: http.StatusBadRequest,
			Body:       `{"error":{"code":"workspace_not_permitted","message":"the agent workspace path is not permitted"}}`,
		}
		rec := httptest.NewRecorder()
		require.True(t, relayBrokerRefusal(rec, se))
		assert.Equal(t, http.StatusBadRequest, rec.Code)
		assert.Contains(t, rec.Body.String(), api.WorkspaceNotPermittedMessage(""))
		assert.Nil(t, brokerFailureDetails(se))
	})
}
