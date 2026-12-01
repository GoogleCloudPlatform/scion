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
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"unicode"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

// TrajectoryListOptions configures pagination for trajectory list endpoints.
type TrajectoryListOptions struct {
	Limit  int
	Cursor string
}

// TrajectoryDownloadOptions optionally pins a specific (parser_version,
// inventory_seq) release when requesting a signed ATIF download URL.
type TrajectoryDownloadOptions struct {
	ParserVersion string
	InventorySeq  *int
}

// TrajectoryService provides read access to Track 2 trajectory runs, converted
// ATIF sessions, and signed ATIF downloads.
type TrajectoryService interface {
	// ListRuns lists trajectory runs and conversion status for an agent
	// (GET /api/v1/agents/{id}/trajectory/runs).
	ListRuns(ctx context.Context, agentID string, opts *TrajectoryListOptions) (*telemetrycontract.TrajectoryRunsListResponse, error)

	// ListRunSessions lists converted ATIF sessions for a run from its latest
	// complete session index (GET /api/v1/agents/{id}/trajectory/runs/{runId}/sessions).
	ListRunSessions(ctx context.Context, agentID, runID string, opts *TrajectoryListOptions) (*telemetrycontract.TrajectoryRunSessionsResponse, error)

	// GetSessionATIFDownload issues an audit-logged short-lived signed GET URL
	// for one session's ATIF object
	// (GET /api/v1/agents/{id}/trajectory/runs/{runId}/sessions/{sessionId}/download).
	GetSessionATIFDownload(ctx context.Context, agentID, runID, sessionID string, opts *TrajectoryDownloadOptions) (*telemetrycontract.TrajectorySessionATIFDownloadResponse, error)

	// DownloadSignedURL streams bytes from a signed trajectory download URL
	// without attaching Hub Authorization headers.
	DownloadSignedURL(ctx context.Context, rawURL string) (io.ReadCloser, error)
}

type trajectoryService struct {
	c *client
}

func (s *trajectoryService) ListRuns(ctx context.Context, agentID string, opts *TrajectoryListOptions) (*telemetrycontract.TrajectoryRunsListResponse, error) {
	if agentID == "" {
		return nil, fmt.Errorf("agentID is required")
	}
	q := url.Values{}
	if opts != nil {
		if opts.Limit > 0 {
			q.Set("limit", strconv.Itoa(opts.Limit))
		}
		if opts.Cursor != "" {
			q.Set("cursor", opts.Cursor)
		}
	}
	resp, err := s.c.getWithQuery(ctx, telemetrycontract.TrajectoryRunsListAgentPath(agentID), q, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[telemetrycontract.TrajectoryRunsListResponse](resp)
}

func (s *trajectoryService) ListRunSessions(ctx context.Context, agentID, runID string, opts *TrajectoryListOptions) (*telemetrycontract.TrajectoryRunSessionsResponse, error) {
	if agentID == "" {
		return nil, fmt.Errorf("agentID is required")
	}
	if runID == "" {
		return nil, fmt.Errorf("runID is required")
	}
	q := url.Values{}
	if opts != nil {
		if opts.Limit > 0 {
			q.Set("limit", strconv.Itoa(opts.Limit))
		}
		if opts.Cursor != "" {
			q.Set("cursor", opts.Cursor)
		}
	}
	resp, err := s.c.getWithQuery(ctx, telemetrycontract.TrajectoryRunSessionsListAgentPath(agentID, runID), q, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[telemetrycontract.TrajectoryRunSessionsResponse](resp)
}

func (s *trajectoryService) GetSessionATIFDownload(ctx context.Context, agentID, runID, sessionID string, opts *TrajectoryDownloadOptions) (*telemetrycontract.TrajectorySessionATIFDownloadResponse, error) {
	if agentID == "" {
		return nil, fmt.Errorf("agentID is required")
	}
	if runID == "" {
		return nil, fmt.Errorf("runID is required")
	}
	if sessionID == "" {
		return nil, fmt.Errorf("sessionID is required")
	}
	q := url.Values{}
	if opts != nil {
		if opts.ParserVersion != "" {
			q.Set("parser_version", opts.ParserVersion)
		}
		if opts.InventorySeq != nil {
			q.Set("inventory_seq", strconv.Itoa(*opts.InventorySeq))
		}
	}
	resp, err := s.c.getWithQuery(ctx, telemetrycontract.TrajectorySessionATIFDownloadAgentPath(agentID, runID, sessionID), q, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[telemetrycontract.TrajectorySessionATIFDownloadResponse](resp)
}

func (s *trajectoryService) DownloadSignedURL(ctx context.Context, rawURL string) (io.ReadCloser, error) {
	if rawURL == "" {
		return nil, fmt.Errorf("download URL is required")
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, rawURL, nil)
	if err != nil {
		return nil, err
	}
	httpClient := http.DefaultClient
	if s.c != nil && s.c.transport != nil && s.c.transport.HTTPClient != nil {
		// Copy the underlying HTTPClient without adding Hub auth headers;
		// signed GCS and Hub capability URLs are self-authenticating.
		httpClient = &http.Client{
			Timeout: s.c.transport.HTTPClient.Timeout,
		}
	}
	resp, err := httpClient.Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode != http.StatusOK {
		body, _ := io.ReadAll(io.LimitReader(resp.Body, 4096))
		_ = resp.Body.Close()
		return nil, fmt.Errorf("download failed with status %d: %s", resp.StatusCode, sanitizeErrorBody(body))
	}
	return resp.Body, nil
}

// sanitizeErrorBody makes an untrusted response body safe to print: control
// characters (including terminal escapes) become spaces and the length is capped.
func sanitizeErrorBody(body []byte) string {
	const maxLen = 512
	out := make([]rune, 0, maxLen)
	for _, r := range string(body) {
		if len(out) >= maxLen {
			out = append(out, '…')
			break
		}
		if unicode.IsControl(r) {
			r = ' '
		}
		out = append(out, r)
	}
	return string(out)
}
