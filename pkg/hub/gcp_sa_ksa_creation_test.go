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

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/runtimebroker"
)

func TestWithDispatchCreateKSA_WireCompatible(t *testing.T) {
	assert.Nil(t, withDispatchCreateKSA(nil, false), "false must leave empty wire defaults nil for file-mode parity")

	hd := withDispatchCreateKSA(nil, true)
	require.NotNil(t, hd)
	assert.True(t, hd.CreateKSA)

	blob, err := json.Marshal(&RemoteAgentConfig{HubAgentDefaults: hd})
	require.NoError(t, err)
	assert.Contains(t, string(blob), `"createKSA":true`)

	var decoded runtimebroker.CreateAgentConfig
	require.NoError(t, json.Unmarshal(blob, &decoded))
	require.NotNil(t, decoded.HubAgentDefaults)
	assert.True(t, decoded.HubAgentDefaults.CreateKSA)
}

func TestIdentityMappingDispatchError_KSAConflictAndPermissions(t *testing.T) {
	t.Run("identity_ksa_conflict relays 400 with conflicting KSA and namespace and no raw broker text", func(t *testing.T) {
		details := map[string]any{
			api.BrokerErrDetailServiceAccount: "scion-worker@hub-proj.iam.gserviceaccount.com",
			api.BrokerErrDetailProfile:        "gke",
			api.BrokerErrDetailRuntimeEntry:   "k8s",
			api.BrokerErrDetailBroker:         "broker-a",
			api.BrokerErrDetailConflictingKSA: "scion-worker",
			api.BrokerErrDetailNamespace:      "agents",
		}
		body, _ := json.Marshal(map[string]any{"error": map[string]any{
			"code":    ErrCodeIdentityKSAConflict,
			"message": "raw broker operator text must not leak",
			"details": details,
		}})
		err := &brokerStatusError{StatusCode: http.StatusBadRequest, Body: string(body)}

		rec := httptest.NewRecorder()
		require.True(t, relayIdentityMappingError(rec, err))
		require.Equal(t, http.StatusBadRequest, rec.Code)

		var resp ErrorResponse
		require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &resp))
		assert.Equal(t, ErrCodeIdentityKSAConflict, resp.Error.Code)
		assert.Contains(t, resp.Error.Message, `"scion-worker"`)
		assert.Contains(t, resp.Error.Message, `namespace "agents"`)
		assert.Contains(t, resp.Error.Message, "kubernetes_service_account_mappings")
		assert.NotContains(t, resp.Error.Message, "raw broker operator text")
		assert.Equal(t, "scion-worker", resp.Error.Details[api.BrokerErrDetailConflictingKSA])
		assert.Equal(t, "agents", resp.Error.Details[api.BrokerErrDetailNamespace])
	})

	t.Run("identity_not_mapped with missingPermission preserves detail and names RBAC permission", func(t *testing.T) {
		for _, perm := range []string{api.BrokerKSAPermissionCreate, api.BrokerKSAPermissionGet} {
			details := map[string]any{
				api.BrokerErrDetailServiceAccount:    "scion-worker@hub-proj.iam.gserviceaccount.com",
				api.BrokerErrDetailProfile:           "gke",
				api.BrokerErrDetailBroker:            "broker-a",
				api.BrokerErrDetailDiscovery:         api.BrokerKSADiscoveryNoMatch,
				api.BrokerErrDetailNamespace:         "agents",
				api.BrokerErrDetailMissingPermission: perm,
			}
			body, _ := json.Marshal(map[string]any{"error": map[string]any{
				"code":    ErrCodeIdentityNotMapped,
				"message": "raw apiserver forbidden text",
				"details": details,
			}})
			err := &brokerStatusError{StatusCode: http.StatusBadRequest, Body: string(body)}

			ime, ok := identityMappingDispatchError(err)
			require.True(t, ok)
			assert.Equal(t, ErrCodeIdentityNotMapped, ime.Code)
			assert.Equal(t, perm, ime.Details[api.BrokerErrDetailMissingPermission])
			assert.Contains(t, ime.Message, perm)
			assert.Contains(t, ime.Message, `namespace "agents"`)
			assert.NotContains(t, ime.Message, "raw apiserver forbidden text")
		}
	})

	t.Run("identity_ksa_mismatch with created source", func(t *testing.T) {
		details := map[string]any{
			api.BrokerErrDetailServiceAccount: "scion-worker@hub-proj.iam.gserviceaccount.com",
			api.BrokerErrDetailProfile:        "gke",
			api.BrokerErrDetailBroker:         "broker-a",
			api.BrokerErrDetailRequestedKSA:   "custom-ksa",
			api.BrokerErrDetailMappedKSA:      "scion-worker",
			api.BrokerErrDetailKSASource:      api.BrokerKSASourceCreated,
			api.BrokerErrDetailNamespace:      "agents",
		}
		body, _ := json.Marshal(map[string]any{"error": map[string]any{
			"code":    ErrCodeIdentityKSAMismatch,
			"message": "broker operator text",
			"details": details,
		}})
		err := &brokerStatusError{StatusCode: http.StatusBadRequest, Body: string(body)}
		ime, ok := identityMappingDispatchError(err)
		require.True(t, ok)
		assert.Equal(t, ErrCodeIdentityKSAMismatch, ime.Code)
		assert.Equal(t, api.BrokerKSASourceCreated, ime.Details[api.BrokerErrDetailKSASource])
		assert.Contains(t, ime.Message, `"scion-worker"`)
		assert.Contains(t, ime.Message, "conventional")
	})

	t.Run("flat broker conflict and missingPermission omit discovery/list wording", func(t *testing.T) {
		conflictBody, _ := json.Marshal(map[string]any{"error": map[string]any{
			"code":    ErrCodeIdentityKSAConflict,
			"message": "raw flat broker text",
			"details": map[string]any{
				api.BrokerErrDetailServiceAccount: "scion-worker@hub-proj.iam.gserviceaccount.com",
				api.BrokerErrDetailBroker:         "flat-k8s-a",
				api.BrokerErrDetailConflictingKSA: "scion-worker",
				api.BrokerErrDetailNamespace:      "agents",
			},
		}})
		imeConflict, ok := identityMappingDispatchError(&brokerStatusError{StatusCode: http.StatusBadRequest, Body: string(conflictBody)})
		require.True(t, ok)
		assert.Equal(t, ErrCodeIdentityKSAConflict, imeConflict.Code)
		assert.Contains(t, imeConflict.Message, `"scion-worker"`)
		assert.Contains(t, imeConflict.Message, `namespace "agents"`)
		assert.Contains(t, imeConflict.Message, "cannot be reused")
		assert.NotContains(t, imeConflict.Message, "annotate it with iam.gke.io/gcp-service-account")
		assert.NotContains(t, imeConflict.Message, "raw flat broker text")

		for _, perm := range []string{api.BrokerKSAPermissionCreate, api.BrokerKSAPermissionGet} {
			permBody, _ := json.Marshal(map[string]any{"error": map[string]any{
				"code":    ErrCodeIdentityNotMapped,
				"message": "raw apiserver forbidden text",
				"details": map[string]any{
					api.BrokerErrDetailServiceAccount:    "scion-worker@hub-proj.iam.gserviceaccount.com",
					api.BrokerErrDetailBroker:            "flat-k8s-a",
					api.BrokerErrDetailNamespace:         "agents",
					api.BrokerErrDetailMissingPermission: perm,
				},
			}})
			imePerm, ok := identityMappingDispatchError(&brokerStatusError{StatusCode: http.StatusBadRequest, Body: string(permBody)})
			require.True(t, ok)
			assert.Equal(t, ErrCodeIdentityNotMapped, imePerm.Code)
			assert.Contains(t, imePerm.Message, "grant get and create on serviceaccounts")
			assert.NotContains(t, imePerm.Message, "list")
			assert.NotContains(t, imePerm.Message, "raw apiserver forbidden text")
		}
	})
}
