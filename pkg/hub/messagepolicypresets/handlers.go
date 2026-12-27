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

// Package messagepolicypresets serves the read-only built-in message policy
// preset catalog (GET /api/v1/message-policy-presets).
package messagepolicypresets

import (
	"net/http"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/messagepolicy"
)

// ListResponse is the JSON response body for GET /api/v1/message-policy-presets.
type ListResponse struct {
	Presets []messagepolicy.Preset `json:"presets"`
}

// HandleList serves GET /api/v1/message-policy-presets.
//
// The route is classified RouteAuthenticated and gated by
// requireExperiment(experiments.MessagePolicies) in pkg/hub/server.go: listing
// the static built-in preset catalog reads no tenant records and mutates no
// server state, so any authenticated user or agent identity may call it.
func HandleList(w http.ResponseWriter, r *http.Request) {
	if r.Method != http.MethodGet {
		apierr.MethodNotAllowed(w, http.MethodGet)
		return
	}
	apierr.WriteJSON(w, http.StatusOK, ListResponse{
		Presets: messagepolicy.Presets(),
	})
}
