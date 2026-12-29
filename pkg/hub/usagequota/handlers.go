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

package usagequota

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
)

const (
	errCodePreconditionRequired = "precondition_required"
	errCodePreconditionFailed   = "precondition_failed"
	maxQuotaWeightsBodyBytes    = 16 * 1024
)

// Handlers serves the Hub operational-quota admin endpoints under
// /api/v1/admin/quota-weights and owns the replica's WeightedGroupResolver.
type Handlers struct {
	d              Deps
	weightedGroups *WeightedGroupResolver
}

// NewHandlers constructs the Hub operational-quota handlers over d.
func NewHandlers(d Deps) *Handlers {
	return &Handlers{
		d:              d,
		weightedGroups: NewWeightedGroupResolverFunc(d.Store),
	}
}

// WeightedGroups returns this replica's independent WeightedGroupResolver.
func (h *Handlers) WeightedGroups() *WeightedGroupResolver {
	if h == nil {
		return nil
	}
	return h.weightedGroups
}

// QuotaWeightsResponse is returned by GET and PUT /api/v1/admin/quota-weights.
type QuotaWeightsResponse struct {
	Revision      int64     `json:"revision"`
	EffectiveFrom time.Time `json:"effective_from"`
	Input         string    `json:"input"`
	Output        string    `json:"output"`
	CacheRead     string    `json:"cache_read"`
	CacheWrite    string    `json:"cache_write"`
}

// QuotaWeightsUpdateRequest is the strict payload for PUT /api/v1/admin/quota-weights.
type QuotaWeightsUpdateRequest struct {
	Input      *string `json:"input"`
	Output     *string `json:"output"`
	CacheRead  *string `json:"cache_read"`
	CacheWrite *string `json:"cache_write"`
}

func quotaWeightsResponseFromStore(rev *store.QuotaWeightRevision) QuotaWeightsResponse {
	return QuotaWeightsResponse{
		Revision:      rev.Revision,
		EffectiveFrom: rev.EffectiveFrom.UTC(),
		Input:         FormatQuotaMillisDecimal(rev.InputWeightMillis),
		Output:        FormatQuotaMillisDecimal(rev.OutputWeightMillis),
		CacheRead:     FormatQuotaMillisDecimal(rev.CacheReadWeightMillis),
		CacheWrite:    FormatQuotaMillisDecimal(rev.CacheWriteWeightMillis),
	}
}

// HandleQuotaWeights handles GET and PUT /api/v1/admin/quota-weights.
// Authorization: the route guard checks quota.read on the hub-scoped quota
// target; PUT additionally checks quota.update via Deps.RequireQuotaUpdate.
func (h *Handlers) HandleQuotaWeights(w http.ResponseWriter, r *http.Request) {
	if !Enabled(h.d.ExperimentEnabled) {
		apierr.NotFound(w, "route")
		return
	}
	switch r.Method {
	case http.MethodGet:
		h.getQuotaWeights(w, r)
	case http.MethodPut:
		actor, ok := h.d.RequireQuotaUpdate(w, r)
		if !ok {
			return
		}
		h.putQuotaWeights(w, r, actor)
	default:
		apierr.MethodNotAllowed(w, http.MethodGet, http.MethodPut)
	}
}

func (h *Handlers) getQuotaWeights(w http.ResponseWriter, r *http.Request) {
	rev, err := h.d.Store().GetCurrentQuotaWeights(r.Context())
	if err != nil {
		apierr.InternalError(w)
		return
	}
	w.Header().Set("ETag", FormatWeightRevisionETag(rev.Revision))
	apierr.WriteJSON(w, http.StatusOK, quotaWeightsResponseFromStore(rev))
}

func (h *Handlers) putQuotaWeights(w http.ResponseWriter, r *http.Request, actor CallerIdentity) {
	rawIfMatch := strings.TrimSpace(r.Header.Get("If-Match"))
	if rawIfMatch == "" {
		apierr.WriteError(w, http.StatusPreconditionRequired, errCodePreconditionRequired,
			"If-Match header with strong revision ETag is required", nil)
		return
	}
	expectedRev, err := ParseWeightRevisionIfMatch(rawIfMatch)
	if err != nil {
		apierr.BadRequest(w, err.Error())
		return
	}

	var req QuotaWeightsUpdateRequest
	dec := json.NewDecoder(io.LimitReader(r.Body, maxQuotaWeightsBodyBytes+1))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&req); err != nil {
		apierr.BadRequest(w, "invalid request body: "+err.Error())
		return
	}
	var extra any
	if err := dec.Decode(&extra); err != io.EOF {
		apierr.BadRequest(w, "request body must contain a single JSON object")
		return
	}

	if req.Input == nil || req.Output == nil || req.CacheRead == nil || req.CacheWrite == nil {
		apierr.BadRequest(w, "input, output, cache_read, and cache_write are all required")
		return
	}
	inMillis, err := ParseQuotaWeightDecimal(*req.Input)
	if err != nil {
		apierr.BadRequest(w, "invalid input weight: "+err.Error())
		return
	}
	outMillis, err := ParseQuotaWeightDecimal(*req.Output)
	if err != nil {
		apierr.BadRequest(w, "invalid output weight: "+err.Error())
		return
	}
	crMillis, err := ParseQuotaWeightDecimal(*req.CacheRead)
	if err != nil {
		apierr.BadRequest(w, "invalid cache_read weight: "+err.Error())
		return
	}
	cwMillis, err := ParseQuotaWeightDecimal(*req.CacheWrite)
	if err != nil {
		apierr.BadRequest(w, "invalid cache_write weight: "+err.Error())
		return
	}

	before, err := h.d.Store().GetCurrentQuotaWeights(r.Context())
	if err != nil {
		apierr.InternalError(w)
		return
	}
	if before.Revision != expectedRev {
		apierr.WriteError(w, http.StatusPreconditionFailed, errCodePreconditionFailed,
			"quota weights were modified concurrently; refresh and retry with current ETag", nil)
		return
	}

	after, err := h.d.Store().UpdateQuotaWeightsCAS(
		r.Context(),
		expectedRev,
		inMillis,
		outMillis,
		crMillis,
		cwMillis,
		actor.UserID,
	)
	if err != nil {
		switch {
		case errors.Is(err, store.ErrVersionConflict):
			apierr.WriteError(w, http.StatusPreconditionFailed, errCodePreconditionFailed,
				"quota weights were modified concurrently; refresh and retry with current ETag", nil)
		case errors.Is(err, store.ErrInvalidInput):
			apierr.BadRequest(w, err.Error())
		default:
			apierr.InternalError(w)
		}
		return
	}

	h.d.RecordWeightAudit(r.Context(), actor, before, after)
	w.Header().Set("ETag", FormatWeightRevisionETag(after.Revision))
	apierr.WriteJSON(w, http.StatusOK, quotaWeightsResponseFromStore(after))
}
