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

package mcpserver

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/artifacts"
)

const maxFindAppResponseBytes = 256 * 1024

// FindAppRequest is the closed request body sent to POST /api/v1/artifacts/find-app.
type FindAppRequest struct {
	Query     string `json:"query,omitempty"`
	Publisher string `json:"publisher,omitempty"`
	ProjectID string `json:"project_id,omitempty"`
	Latest    bool   `json:"latest,omitempty"`
	Browse    bool   `json:"browse,omitempty"`
}

// FindAppMatch is one readable current-version interactive app candidate.
type FindAppMatch struct {
	ArtifactID         string `json:"artifact_id"`
	Seq                int    `json:"seq"`
	Title              string `json:"title,omitempty"`
	Publisher          string `json:"publisher,omitempty"`
	Project            string `json:"project,omitempty"`
	PublishedAt        string `json:"published_at"`
	PreferredPlacement string `json:"preferred_placement,omitempty"`
}

// FindAppOpenArgs carries the exact pinned pair for open_app when status is unique.
type FindAppOpenArgs struct {
	ArtifactID string `json:"artifact_id"`
	Seq        int    `json:"seq"`
}

// FindAppResult is the structured result returned by POST /api/v1/artifacts/find-app.
type FindAppResult struct {
	Status    string           `json:"status"`
	Matches   []FindAppMatch   `json:"matches"`
	Truncated bool             `json:"truncated"`
	OpenArgs  *FindAppOpenArgs `json:"open_args,omitempty"`
}

func (b *hubBackend) FindApps(ctx context.Context, c Credential, req FindAppRequest) (*FindAppResult, error) {
	payload, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	resp, err := b.doAuthenticatedHubRequest(ctx, c, http.MethodPost, "/api/v1/artifacts/find-app", bytes.NewReader(payload))
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusNotFound || resp.StatusCode == http.StatusMethodNotAllowed {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		apiErr := &apiclient.APIError{
			StatusCode: resp.StatusCode,
			Code:       "discovery_unavailable",
			Message:    "app discovery is not available on this Hub",
		}
		return nil, &hubHintError{
			cause: apiErr,
			msg:   "app discovery is not available on this Hub",
		}
	}
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		// Delegate non-2xx Hub error decoding to apiclient for consistent error formatting.
		_, decErr := apiclient.DecodeRequired[FindAppResult](resp)
		return nil, decErr
	}
	defer func() { _ = resp.Body.Close() }()

	raw, err := io.ReadAll(io.LimitReader(resp.Body, maxFindAppResponseBytes+1))
	if err != nil {
		return nil, fmt.Errorf("read app discovery response: %w", err)
	}
	if len(raw) > maxFindAppResponseBytes {
		return nil, errors.New("unexpected response from Hub app discovery: response too large")
	}
	return decodeAndValidateFindAppResponse(raw, req.Browse)
}

func decodeAndValidateFindAppResponse(raw []byte, browse bool) (*FindAppResult, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	var out FindAppResult
	if err := dec.Decode(&out); err != nil {
		return nil, errors.New("unexpected response from Hub app discovery")
	}
	if extra, err := dec.Token(); err != io.EOF || extra != nil {
		return nil, errors.New("unexpected response from Hub app discovery")
	}
	if out.Matches == nil {
		return nil, errors.New("unexpected response from Hub app discovery")
	}
	for i := range out.Matches {
		m := &out.Matches[i]
		if m.ArtifactID == "" || m.Seq <= 0 {
			return nil, errors.New("unexpected response from Hub app discovery")
		}
		if m.PreferredPlacement != "" && !artifacts.IsValidAppPreferredPlacement(m.PreferredPlacement) {
			// Unknown or future placement hints degrade to absent (host defaults to inline).
			m.PreferredPlacement = ""
		}
	}
	switch out.Status {
	case artifacts.FindAppStatusNone:
		if len(out.Matches) != 0 || out.OpenArgs != nil || out.Truncated {
			return nil, errors.New("unexpected response from Hub app discovery")
		}
	case artifacts.FindAppStatusUnique:
		if browse || len(out.Matches) != 1 || out.Truncated || out.OpenArgs == nil {
			return nil, errors.New("unexpected response from Hub app discovery")
		}
		if out.OpenArgs.ArtifactID == "" || out.OpenArgs.Seq <= 0 ||
			out.OpenArgs.ArtifactID != out.Matches[0].ArtifactID ||
			out.OpenArgs.Seq != out.Matches[0].Seq {
			return nil, errors.New("unexpected response from Hub app discovery")
		}
	case artifacts.FindAppStatusMultiple:
		if len(out.Matches) == 0 || out.OpenArgs != nil {
			return nil, errors.New("unexpected response from Hub app discovery")
		}
	case artifacts.FindAppStatusIncomplete:
		if out.OpenArgs != nil {
			return nil, errors.New("unexpected response from Hub app discovery")
		}
	default:
		return nil, errors.New("unexpected response from Hub app discovery")
	}
	return &out, nil
}
