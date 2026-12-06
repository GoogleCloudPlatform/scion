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

package scimserver

import (
	"net/http"
	"strings"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/scim"
)

// HandleServiceProviderConfig handles GET /scim/v2/ServiceProviderConfig.
func (h *SCIMHandlers) HandleServiceProviderConfig(w http.ResponseWriter, _ *http.Request) {
	if !h.requireEnabled(w) {
		return
	}
	scim.WriteJSON(w, http.StatusOK, scim.DefaultServiceProviderConfig(h.scimBaseURL()))
}

// HandleListResourceTypes handles GET /scim/v2/ResourceTypes.
func (h *SCIMHandlers) HandleListResourceTypes(w http.ResponseWriter, _ *http.Request) {
	if !h.requireEnabled(w) {
		return
	}
	rts := scim.DefaultResourceTypes(h.scimBaseURL())
	scim.WriteJSON(w, http.StatusOK, scim.NewListResponse(rts, len(rts), 1))
}

// HandleGetResourceType handles GET /scim/v2/ResourceTypes/{id}.
func (h *SCIMHandlers) HandleGetResourceType(w http.ResponseWriter, r *http.Request) {
	if !h.requireEnabled(w) {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	for _, rt := range scim.DefaultResourceTypes(h.scimBaseURL()) {
		if strings.EqualFold(rt.ID, id) || strings.EqualFold(rt.Name, id) {
			scim.WriteJSON(w, http.StatusOK, rt)
			return
		}
	}
	scim.WriteError(w, &scim.ProtocolError{
		Status: http.StatusNotFound,
		Detail: "resource type not found",
	})
}

// HandleListSchemas handles GET /scim/v2/Schemas.
func (h *SCIMHandlers) HandleListSchemas(w http.ResponseWriter, _ *http.Request) {
	if !h.requireEnabled(w) {
		return
	}
	schemas := scim.DefaultSchemas(h.scimBaseURL())
	scim.WriteJSON(w, http.StatusOK, scim.NewListResponse(schemas, len(schemas), 1))
}

// HandleGetSchema handles GET /scim/v2/Schemas/{id}.
func (h *SCIMHandlers) HandleGetSchema(w http.ResponseWriter, r *http.Request) {
	if !h.requireEnabled(w) {
		return
	}
	id := strings.TrimSpace(r.PathValue("id"))
	for _, s := range scim.DefaultSchemas(h.scimBaseURL()) {
		if strings.EqualFold(s.ID, id) {
			scim.WriteJSON(w, http.StatusOK, s)
			return
		}
	}
	scim.WriteError(w, &scim.ProtocolError{
		Status: http.StatusNotFound,
		Detail: "schema not found",
	})
}
