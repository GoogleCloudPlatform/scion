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

package hubclient

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestRuntimeBrokerService_ConversionAdoption(t *testing.T) {
	var gotPath string
	var gotReq ConversionAdoptionRequest

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		require.Equal(t, http.MethodPost, r.Method)
		require.NoError(t, json.NewDecoder(r.Body).Decode(&gotReq))
		w.Header().Set("Content-Type", "application/json")
		switch r.URL.Path {
		case "/api/v1/runtime-brokers/legacy-1/conversion-adoption/apply":
			_ = json.NewEncoder(w).Encode(ConversionAdoptionApplyResponse{
				Adopted:       gotReq.AgentIDs,
				AlreadyPinned: []string{},
			})
		case "/api/v1/runtime-brokers/legacy-1/conversion-adoption/rollback":
			_ = json.NewEncoder(w).Encode(ConversionAdoptionRollbackResponse{
				Reverted:        gotReq.AgentIDs,
				AlreadyUnpinned: []string{},
			})
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	c, err := New(srv.URL)
	require.NoError(t, err)

	adopter, ok := c.RuntimeBrokers().(RuntimeBrokerConversionAdopter)
	require.True(t, ok, "RuntimeBrokerService must implement RuntimeBrokerConversionAdopter")

	req := &ConversionAdoptionRequest{
		FlatBrokerID:          "flat-1",
		FlatRuntimeTargetID:   "target-1",
		FlatRuntimeTargetType: "docker",
		AgentIDs:              []string{"a-1", "a-2"},
	}

	applyResp, err := adopter.ApplyConversionAdoption(context.Background(), "legacy-1", req)
	require.NoError(t, err)
	assert.Equal(t, "/api/v1/runtime-brokers/legacy-1/conversion-adoption/apply", gotPath)
	assert.Equal(t, []string{"a-1", "a-2"}, applyResp.Adopted)

	rbResp, err := adopter.RollbackConversionAdoption(context.Background(), "legacy-1", req)
	require.NoError(t, err)
	assert.Equal(t, "/api/v1/runtime-brokers/legacy-1/conversion-adoption/rollback", gotPath)
	assert.Equal(t, []string{"a-1", "a-2"}, rbResp.Reverted)
}
