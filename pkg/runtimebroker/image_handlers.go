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

package runtimebroker

import (
	"net/http"
)

// ImageStatusResponse is the response for GET /api/v1/images/status.
type ImageStatusResponse struct {
	LocalShort *ImageEntityState `json:"local_short,omitempty"`
	LocalLong  *ImageEntityState `json:"local_long,omitempty"`
}

// ImageEntityState represents the local state of a single image reference.
type ImageEntityState struct {
	Exists bool   `json:"exists"`
	Hash   string `json:"hash,omitempty"`
}

// ImagePullRequest is the request body for POST /api/v1/images/pull.
type ImagePullRequest struct {
	Image string `json:"image"`
}

// ImageDeleteRequest is the request body for DELETE /api/v1/images/local.
type ImageDeleteRequest struct {
	Image string `json:"image"`
}

func (s *Server) handleImageStatus(w http.ResponseWriter, r *http.Request) {
	defRT := s.currentRuntime()
	if r.Method != http.MethodGet {
		MethodNotAllowed(w, http.MethodGet)
		return
	}

	ctx := r.Context()
	query := r.URL.Query()
	shortImage := query.Get("short")
	longImage := query.Get("long")

	if shortImage == "" && longImage == "" {
		BadRequest(w, "at least one of 'short' or 'long' query parameters is required")
		return
	}

	resp := ImageStatusResponse{}

	if shortImage != "" {
		state := &ImageEntityState{}
		exists, err := defRT.ImageExists(ctx, shortImage)
		if err != nil {
			s.agentLifecycleLog.Warn("failed to check image", "image", sanitizeFailureCause(shortImage), "error", sanitizeFailureCause(err.Error()))
			RuntimeError(w, runtimeOpError("check image", err).Error())
			return
		}
		state.Exists = exists
		if exists {
			if hash, err := defRT.ImageID(ctx, shortImage); err == nil {
				state.Hash = hash
			}
		}
		resp.LocalShort = state
	}

	if longImage != "" {
		state := &ImageEntityState{}
		exists, err := defRT.ImageExists(ctx, longImage)
		if err != nil {
			s.agentLifecycleLog.Warn("failed to check image", "image", sanitizeFailureCause(longImage), "error", sanitizeFailureCause(err.Error()))
			RuntimeError(w, runtimeOpError("check image", err).Error())
			return
		}
		state.Exists = exists
		if exists {
			if hash, err := defRT.ImageID(ctx, longImage); err == nil {
				state.Hash = hash
			}
		}
		resp.LocalLong = state
	}

	writeJSON(w, http.StatusOK, resp)
}

func (s *Server) handleImagePull(w http.ResponseWriter, r *http.Request) {
	defRT := s.currentRuntime()
	if r.Method != http.MethodPost {
		MethodNotAllowed(w, http.MethodPost)
		return
	}

	var req ImagePullRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Image == "" {
		ValidationError(w, "image is required", nil)
		return
	}

	ctx := r.Context()
	if err := defRT.PullImage(ctx, req.Image); err != nil {
		s.agentLifecycleLog.Warn("failed to pull image", "image", sanitizeFailureCause(req.Image), "error", sanitizeFailureCause(err.Error()))
		RuntimeError(w, runtimeOpError("pull image", err).Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "pulled", "image": req.Image})
}

func (s *Server) handleImageDeleteLocal(w http.ResponseWriter, r *http.Request) {
	defRT := s.currentRuntime()
	if r.Method != http.MethodDelete {
		MethodNotAllowed(w, http.MethodDelete)
		return
	}

	var req ImageDeleteRequest
	if !decodeJSON(w, r, &req) {
		return
	}
	if req.Image == "" {
		ValidationError(w, "image is required", nil)
		return
	}

	ctx := r.Context()

	exists, err := defRT.ImageExists(ctx, req.Image)
	if err != nil {
		s.agentLifecycleLog.Warn("failed to check image", "image", sanitizeFailureCause(req.Image), "error", sanitizeFailureCause(err.Error()))
		RuntimeError(w, runtimeOpError("check image", err).Error())
		return
	}
	if !exists {
		writeJSON(w, http.StatusOK, map[string]string{"status": "not_found", "image": req.Image})
		return
	}

	if err := defRT.RemoveImage(ctx, req.Image); err != nil {
		s.agentLifecycleLog.Warn("failed to remove image", "image", sanitizeFailureCause(req.Image), "error", sanitizeFailureCause(err.Error()))
		RuntimeError(w, runtimeOpError("remove image", err).Error())
		return
	}

	writeJSON(w, http.StatusOK, map[string]string{"status": "removed", "image": req.Image})
}
