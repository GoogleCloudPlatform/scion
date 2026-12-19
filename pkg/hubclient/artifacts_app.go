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
// Exactly one of Result or Error must be set.
type ArtifactAppRespondRequest struct {
	Result json.RawMessage `json:"result,omitempty"`
	Error  string          `json:"error,omitempty"`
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
