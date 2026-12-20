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

package workspacesync

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/api"
	"github.com/GoogleCloudPlatform/scion/pkg/hub/apierr"
	"github.com/GoogleCloudPlatform/scion/pkg/storage"
	"github.com/GoogleCloudPlatform/scion/pkg/store"
	"github.com/GoogleCloudPlatform/scion/pkg/transfer"
)

// ErrCodeWorkspaceDownloadUnsupported is the 409 code returned when a Hub's
// storage backend cannot issue remote signed URLs (e.g. local storage).
const ErrCodeWorkspaceDownloadUnsupported = "workspace_download_unsupported"

// workspaceUploadMaxBody bounds a workspace-upload batch request body (1 MiB).
const workspaceUploadMaxBody = 1 << 20

// maxWorkspaceUploadFileSize bounds a single workspace-upload file (5 GiB,
// matching the single-PUT maximum enforced by GCS and S3).
const maxWorkspaceUploadFileSize int64 = 5 << 30

// Fixed client texts of the workspace-upload endpoint. None names a path,
// bucket, object, or URL.
const (
	workspaceUploadUnavailableMessage = "The agent is not running or is being deleted"
	workspaceUploadUnsupportedMessage = "This Hub's storage cannot issue workspace sync signed URLs; remote object storage (GCS or S3) is required"
	workspaceUploadBadRequestMessage  = "Invalid workspace upload request"
	workspaceUploadSignFailedMessage  = "Failed to issue workspace upload URLs"
)

// Deps supplies the Hub dependencies needed by HandleUpload without importing
// pkg/hub.
type Deps struct {
	Store           store.Store
	Storage         storage.Storage
	HubID           string
	SignedURLExpiry time.Duration
	Log             *slog.Logger
	// CallerBrokerID returns the authenticated broker ID from ctx, if the
	// caller authenticated with a broker HMAC identity.
	CallerBrokerID func(ctx context.Context) (string, bool)
	// LogAuthzDenial records a structured authorization denial audit log.
	LogAuthzDenial func(r *http.Request, brokerID, reason string)
}

// HandleUpload implements the broker-self workspace upload endpoint:
// POST /api/v1/runtime-brokers/{brokerId}/agents/{agentId}/workspace-upload
// (authz operation broker.agent.workspaceupload).
//
// The checks run in this order and all fail closed:
//  1. the caller is the broker itself (HMAC identity for brokerID), else 403;
//  2. the agent exists and is assigned to that broker, else 404;
//  3. the broker still provides for the agent's project, else 403;
//  4. the agent is running and not being deleted, else 409;
//  5. the Hub's storage supports remote signed URLs (GCS or S3), else 409;
//  6. the request body is within 1 MiB, lists 1..500 unique valid non-excluded
//     relative paths with sizes in 0..5 GiB, else 400;
//  7. the prefix is derived server-side from HubID, agent.ProjectID, and
//     agent.ID, and each file is signed with exact ContentLengthRange{Min,Max};
//  8. returns signed PUT URLs + required headers; never logs URLs or raw
//     storage errors.
func HandleUpload(w http.ResponseWriter, r *http.Request, deps Deps, brokerID, agentID string) {
	ctx := r.Context()
	log := deps.Log
	if log == nil {
		log = slog.Default()
	}

	// 1. Caller broker HMAC self-identity must match brokerID.
	callerID, ok := "", false
	if deps.CallerBrokerID != nil {
		callerID, ok = deps.CallerBrokerID(ctx)
	}
	if !ok || callerID != brokerID {
		if deps.LogAuthzDenial != nil {
			deps.LogAuthzDenial(r, brokerID, "a workspace upload may only be requested by the broker itself")
		}
		apierr.Forbidden(w)
		return
	}

	// 2. Agent must exist and be assigned to brokerID (404 avoids cross-broker disclosure).
	agent, err := deps.Store.GetAgent(ctx, agentID)
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			apierr.NotFound(w, "Agent")
			return
		}
		log.Error("Workspace upload: failed to read the agent", "agent_id", agentID, "broker_id", brokerID, "error", err)
		apierr.InternalError(w)
		return
	}
	if agent.RuntimeBrokerID != brokerID {
		apierr.NotFound(w, "Agent")
		return
	}

	// 3. Broker must still provide for the agent's project.
	if _, err := deps.Store.GetProjectProvider(ctx, agent.ProjectID, brokerID); err != nil {
		if !errors.Is(err, store.ErrNotFound) {
			log.Error("Workspace upload: failed to read the project provider", "agent_id", agentID, "broker_id", brokerID, "error", err)
			apierr.InternalError(w)
			return
		}
		if deps.LogAuthzDenial != nil {
			deps.LogAuthzDenial(r, brokerID, "the broker no longer provides for the agent's project")
		}
		apierr.Forbidden(w)
		return
	}

	// 4. Agent must be running and not being deleted.
	if agent.Phase != string(state.PhaseRunning) || isAgentDeleting(agent) {
		apierr.Conflict(w, workspaceUploadUnavailableMessage)
		return
	}

	// 5. Storage must be configured and support remote signed URLs (GCS or S3).
	if deps.Storage == nil || !storage.SupportsRemoteSignedURLs(deps.Storage) {
		apierr.WriteError(w, http.StatusConflict, ErrCodeWorkspaceDownloadUnsupported, workspaceUploadUnsupportedMessage, nil)
		return
	}

	// 6. Decode and validate request body.
	req, valid := readUploadRequest(w, r)
	if !valid {
		apierr.BadRequest(w, workspaceUploadBadRequestMessage)
		return
	}

	// 7. Derive prefix server-side and sign PUT URLs with exact ContentLengthRange.
	expiry := deps.SignedURLExpiry
	if expiry <= 0 {
		expiry = 15 * time.Minute
	}
	prefix := storage.WorkspaceStoragePath(deps.HubID, agent.ProjectID, agent.ID)
	filesPrefix := prefix + "/files/"
	expires := time.Now().Add(expiry)
	files := make([]api.WorkspaceUploadFile, 0, len(req.Files))

	for _, f := range req.Files {
		objectPath := filesPrefix + f.Path
		signed, err := deps.Storage.GenerateSignedURL(ctx, objectPath, storage.SignedURLOptions{
			Method:             http.MethodPut,
			Expires:            expiry,
			ContentType:        "application/octet-stream",
			ContentLengthRange: &storage.ContentLengthRange{Min: f.Size, Max: f.Size},
		})
		if err != nil || signed == nil || signed.URL == "" {
			log.Error("Workspace upload: failed to sign an upload URL", "agent_id", agent.ID, "broker_id", brokerID,
				"error_class", storageErrorClass(err))
			apierr.RuntimeError(w, workspaceUploadSignFailedMessage)
			return
		}
		files = append(files, api.WorkspaceUploadFile{
			Path:    f.Path,
			URL:     signed.URL,
			Headers: signed.Headers,
		})
	}

	// 8. Log counts and expiry only (never URLs or paths) and return batch.
	log.Info("Workspace upload batch issued", "agent_id", agent.ID, "broker_id", brokerID,
		"files", len(files), "expires", expires.UTC().Format(time.RFC3339))
	apierr.WriteJSON(w, http.StatusOK, api.WorkspaceUploadResponse{
		Files:            files,
		Expires:          expires,
		ExpiresInSeconds: int(expiry / time.Second),
	})
}

func readUploadRequest(w http.ResponseWriter, r *http.Request) (*api.WorkspaceUploadRequest, bool) {
	if r.Body == nil {
		return nil, false
	}
	body, err := io.ReadAll(http.MaxBytesReader(w, r.Body, workspaceUploadMaxBody))
	if err != nil || len(strings.TrimSpace(string(body))) == 0 {
		return nil, false
	}
	var req api.WorkspaceUploadRequest
	if err := json.Unmarshal(body, &req); err != nil {
		return nil, false
	}
	if len(req.Files) == 0 || len(req.Files) > api.WorkspaceUploadBatchSize {
		return nil, false
	}
	seen := make(map[string]struct{}, len(req.Files))
	for _, f := range req.Files {
		if f.Size < 0 || f.Size > maxWorkspaceUploadFileSize {
			return nil, false
		}
		if err := transfer.ValidateRelPath(f.Path); err != nil {
			return nil, false
		}
		if transfer.ExcludeWorkspaceObject(f.Path) != transfer.WorkspaceObjectKept {
			return nil, false
		}
		if _, dup := seen[f.Path]; dup {
			return nil, false
		}
		seen[f.Path] = struct{}{}
	}
	return &req, true
}

func isAgentDeleting(agent *store.Agent) bool {
	return !agent.DeletedAt.IsZero() || agent.DeletionState != store.DeletionStateNone
}

func storageErrorClass(err error) string {
	switch {
	case err == nil:
		return "no_url"
	case errors.Is(err, context.Canceled):
		return "canceled"
	case errors.Is(err, context.DeadlineExceeded):
		return "timeout"
	case errors.Is(err, storage.ErrNotFound):
		return "not_found"
	}
	return "storage_error"
}
