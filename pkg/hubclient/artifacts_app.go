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
	"net/url"
	"strconv"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
)

// ArtifactAppRequest mirrors the Hub's projection from
// GET /api/v1/artifacts/{id}/app/requests/{requestId}.
// Optional fields depend on caller role (owning agent active vs terminal, or viewer).
type ArtifactAppRequest struct {
	ID          string          `json:"id"`
	Seq         int             `json:"seq"`
	Action      string          `json:"action,omitempty"`
	Input       json.RawMessage `json:"input,omitempty"`
	State       string          `json:"state"`
	Revision    int             `json:"revision"`
	CreatedAt   string          `json:"createdAt,omitempty"`
	Deadline    string          `json:"deadline,omitempty"`
	CompletedAt string          `json:"completedAt,omitempty"`
	Result      json.RawMessage `json:"result,omitempty"`
	Error       string          `json:"error,omitempty"`
}

// ArtifactAppRespondRequest is the JSON body of
// POST /api/v1/artifacts/{id}/app/requests/{requestId}/response.
// Exactly one of Result or Error must be set; State is optional alongside Result.
type ArtifactAppRespondRequest struct {
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
	State  json.RawMessage `json:"state,omitempty"`
}

// ArtifactAppState mirrors GET/PUT /api/v1/artifacts/{id}/app/state
// (ptone/scion#12473).
type ArtifactAppState struct {
	Seq       int             `json:"seq"`
	Scope     string          `json:"scope"`
	State     json.RawMessage `json:"state,omitempty"`
	Revision  int             `json:"revision"`
	UpdatedAt string          `json:"updatedAt,omitempty"`
}

// ArtifactAppRespondReceipt mirrors the Hub's response to RespondAppRequest.
type ArtifactAppRespondReceipt struct {
	ID          string `json:"id"`
	Seq         int    `json:"seq"`
	State       string `json:"state"`
	Revision    int    `json:"revision"`
	CompletedAt string `json:"completedAt,omitempty"`
}

// FinalizeAppVersion implements ArtifactService: finalizes pending version seq
// with explicit interactive app opt-in ({"app": true}).
func (s *artifactService) FinalizeAppVersion(ctx context.Context, id string, seq int) (*ArtifactResponse, error) {
	resp, err := s.longTransport().PostNoRetry(ctx, artifactPath(id)+"/versions/"+strconv.Itoa(seq)+"/finalize",
		map[string]bool{"app": true}, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ArtifactResponse](resp)
}

// GetAppRequest implements ArtifactService: fetches an interactive app request
// via GET /api/v1/artifacts/{id}/app/requests/{requestId}.
func (s *artifactService) GetAppRequest(ctx context.Context, id, requestID string) (*ArtifactAppRequest, error) {
	p := artifactPath(id) + "/app/requests/" + url.PathEscape(requestID)
	resp, err := s.c.get(ctx, p, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ArtifactAppRequest](resp)
}

// RespondAppRequest implements ArtifactService: submits a typed response or
// bounded error via POST /api/v1/artifacts/{id}/app/requests/{requestId}/response.
func (s *artifactService) RespondAppRequest(ctx context.Context, id, requestID string, req *ArtifactAppRespondRequest) (*ArtifactAppRespondReceipt, error) {
	p := artifactPath(id) + "/app/requests/" + url.PathEscape(requestID) + "/response"
	resp, err := s.c.postNoRetry(ctx, p, req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ArtifactAppRespondReceipt](resp)
}

// ArtifactAppHandler mirrors the Hub's safe handler summary DTO (never carries
// raw argv; exposes argvDigest only).
type ArtifactAppHandler struct {
	Action     string `json:"action"`
	ArgvDigest string `json:"argvDigest"`
	Workdir    string `json:"workdir"`
	TimeoutS   int    `json:"timeoutS"`
	UpdatedAt  string `json:"updatedAt"`
}

// SetAppHandlerRequest is the JSON body of PUT /api/v1/artifacts/{id}/app/handlers.
type SetAppHandlerRequest struct {
	Action   string   `json:"action"`
	Argv     []string `json:"argv"`
	Workdir  string   `json:"workdir,omitempty"`
	TimeoutS int      `json:"timeoutS,omitempty"`
}

// ListAppHandlersResponse mirrors GET /api/v1/artifacts/{id}/app/handlers.
type ListAppHandlersResponse struct {
	Handlers []ArtifactAppHandler `json:"handlers"`
}

// DeleteAppHandlerResponse mirrors DELETE /api/v1/artifacts/{id}/app/handlers/{action}.
type DeleteAppHandlerResponse struct {
	Deleted bool   `json:"deleted"`
	Action  string `json:"action"`
}

// TestAppHandlerRequest is the JSON body of POST /api/v1/artifacts/{id}/app/handlers/test.
type TestAppHandlerRequest struct {
	Action string          `json:"action"`
	Input  json.RawMessage `json:"input,omitempty"`
}

// TestAppHandlerResponse mirrors POST /api/v1/artifacts/{id}/app/handlers/test.
type TestAppHandlerResponse struct {
	RequestID  string          `json:"requestId"`
	ArtifactID string          `json:"artifactId"`
	Seq        int             `json:"seq"`
	Action     string          `json:"action"`
	ArgvDigest string          `json:"argvDigest"`
	State      string          `json:"state"`
	Result     json.RawMessage `json:"result,omitempty"`
	Error      string          `json:"error,omitempty"`
	Detail     string          `json:"detail,omitempty"`
	DurationMS int64           `json:"durationMs"`
}

// SetAppHandler implements ArtifactService: registers or updates a
// deterministic exec handler via PUT /api/v1/artifacts/{id}/app/handlers.
func (s *artifactService) SetAppHandler(ctx context.Context, id string, req *SetAppHandlerRequest) (*ArtifactAppHandler, error) {
	p := artifactPath(id) + "/app/handlers"
	resp, err := s.c.put(ctx, p, req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ArtifactAppHandler](resp)
}

// ListAppHandlers implements ArtifactService: lists registered deterministic
// exec handlers via GET /api/v1/artifacts/{id}/app/handlers.
func (s *artifactService) ListAppHandlers(ctx context.Context, id string) (*ListAppHandlersResponse, error) {
	p := artifactPath(id) + "/app/handlers"
	resp, err := s.c.get(ctx, p, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ListAppHandlersResponse](resp)
}

// DeleteAppHandler implements ArtifactService: removes a deterministic exec
// handler via DELETE /api/v1/artifacts/{id}/app/handlers/{action}.
func (s *artifactService) DeleteAppHandler(ctx context.Context, id, action string) (*DeleteAppHandlerResponse, error) {
	p := artifactPath(id) + "/app/handlers/" + url.PathEscape(action)
	resp, err := s.c.delete(ctx, p, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[DeleteAppHandlerResponse](resp)
}

// TestAppHandler implements ArtifactService: runs a registered deterministic
// exec handler through the real dispatch path via
// POST /api/v1/artifacts/{id}/app/handlers/test.
func (s *artifactService) TestAppHandler(ctx context.Context, id string, req *TestAppHandlerRequest) (*TestAppHandlerResponse, error) {
	p := artifactPath(id) + "/app/handlers/test"
	resp, err := s.longTransport().PostNoRetry(ctx, p, req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[TestAppHandlerResponse](resp)
}

// GetAppState implements ArtifactService: reads the current shared app state
// snapshot via GET /api/v1/artifacts/{id}/app/state.
func (s *artifactService) GetAppState(ctx context.Context, id string) (*ArtifactAppState, error) {
	p := artifactPath(id) + "/app/state"
	resp, err := s.c.get(ctx, p, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ArtifactAppState](resp)
}

// PutAppState implements ArtifactService: writes the shared app state snapshot
// via PUT /api/v1/artifacts/{id}/app/state.
func (s *artifactService) PutAppState(ctx context.Context, id string, stateJSON json.RawMessage) (*ArtifactAppState, error) {
	p := artifactPath(id) + "/app/state"
	resp, err := s.c.put(ctx, p, stateJSON, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ArtifactAppState](resp)
}
