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
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
)

// Workspace migration lifecycle state constants (ptone/scion#10857).
const (
	WorkspaceMigrationStateClaimed               = "claimed"
	WorkspaceMigrationStateMoving                = "moving"
	WorkspaceMigrationStateCommitting            = "committing"
	WorkspaceMigrationStateReincarnating         = "reincarnating"
	WorkspaceMigrationStateRollingBack           = "rolling_back"
	WorkspaceMigrationStateCompleted             = "completed"
	WorkspaceMigrationStateCompletedWithWarnings = "completed_with_warnings"
	WorkspaceMigrationStateFailed                = "failed"
	WorkspaceMigrationStateNeedsAttention        = "needs_attention"
)

// Workspace migration preflight check statuses.
const (
	WorkspaceMigrationCheckOK    = "ok"
	WorkspaceMigrationCheckWarn  = "warn"
	WorkspaceMigrationCheckBlock = "block"
)

// Workspace migration reincarnation outcome values.
const (
	WorkspaceMigrationReincarnationOutcomePending   = "pending"
	WorkspaceMigrationReincarnationOutcomeCompleted = "completed"
	WorkspaceMigrationReincarnationOutcomeFailed    = "failed"
	WorkspaceMigrationReincarnationOutcomeSkipped   = "skipped"
)

// WorkspaceMigrationPreflightCheck is one evaluated preflight item returned by
// the Hub on dry-run or 409 preflight block responses.
type WorkspaceMigrationPreflightCheck struct {
	Check  string   `json:"check"`
	Status string   `json:"status"`
	Detail string   `json:"detail,omitempty"`
	Agents []string `json:"agents,omitempty"`
}

// WorkspaceMigrationReincarnation records the outcome of one agent's
// post-commit reincarnation in a workspace migration.
type WorkspaceMigrationReincarnation struct {
	AgentID         string `json:"agentId"`
	ReincarnationID string `json:"reincarnationId,omitempty"`
	Outcome         string `json:"outcome"`
	Detail          string `json:"detail,omitempty"`
}

// WorkspaceMigration represents a project workspace migration record returned
// by the Hub API.
type WorkspaceMigration struct {
	ID               string                            `json:"id"`
	ProjectID        string                            `json:"projectId"`
	FromMode         string                            `json:"fromMode"`
	ToMode           string                            `json:"toMode"`
	GitRemote        string                            `json:"gitRemote"`
	DefaultBranch    string                            `json:"defaultBranch"`
	PreserveAs       string                            `json:"preserveAs"`
	State            string                            `json:"state"`
	Step             string                            `json:"step,omitempty"`
	ErrorCode        string                            `json:"errorCode,omitempty"`
	ErrorDetail      string                            `json:"errorDetail,omitempty"`
	LeaseOwner       string                            `json:"leaseOwner,omitempty"`
	LeaseExpiresAt   *time.Time                        `json:"leaseExpiresAt,omitempty"`
	ReincarnateScope string                            `json:"reincarnateScope,omitempty"`
	Reincarnations   []WorkspaceMigrationReincarnation `json:"reincarnations,omitempty"`
	InitiatorID      string                            `json:"initiatorId,omitempty"`
	CreatedAt        time.Time                         `json:"createdAt"`
	UpdatedAt        time.Time                         `json:"updatedAt"`
	CompletedAt      *time.Time                        `json:"completedAt,omitempty"`
	StaleAgentCount  int                               `json:"staleAgentCount"`
	StaleAgentIDs    []string                          `json:"staleAgentIds,omitempty"`
}

// StartWorkspaceMigrationRequest is the request body for
// POST /api/v1/projects/{id}/workspace-migrations.
type StartWorkspaceMigrationRequest struct {
	TargetMode    string `json:"targetMode"`
	GitRemote     string `json:"gitRemote,omitempty"`
	DefaultBranch string `json:"defaultBranch,omitempty"`
	PreserveAs    string `json:"preserveAs,omitempty"`
	Reincarnate   string `json:"reincarnate,omitempty"`
	DryRun        bool   `json:"dryRun,omitempty"`
}

// WorkspaceMigrationResponse is the response body for
// POST /api/v1/projects/{id}/workspace-migrations (200 dry-run, 200 replay, or 202 accepted).
type WorkspaceMigrationResponse struct {
	Migration *WorkspaceMigration                `json:"migration"`
	Preflight []WorkspaceMigrationPreflightCheck `json:"preflight,omitempty"`
}

// WorkspaceMigrationPreflightError is returned when
// POST /api/v1/projects/{id}/workspace-migrations responds with HTTP 409 and
// preflight block details.
type WorkspaceMigrationPreflightError struct {
	Code      string                             `json:"code"`
	Preflight []WorkspaceMigrationPreflightCheck `json:"preflight"`
}

// Error implements the error interface.
func (e *WorkspaceMigrationPreflightError) Error() string {
	if e.Code != "" {
		return fmt.Sprintf("workspace migration preflight blocked (%s)", e.Code)
	}
	return "workspace migration preflight blocked"
}

// ReincarnateWorkspaceMigrationRequest is the request body for
// POST /api/v1/projects/{id}/workspace-migrations/{mid}/reincarnate.
type ReincarnateWorkspaceMigrationRequest struct {
	Scope string `json:"scope"`
}

type workspaceMigrationEnvelope struct {
	Migration *WorkspaceMigration `json:"migration"`
}

func (s *projectService) StartWorkspaceMigration(ctx context.Context, projectID string, req *StartWorkspaceMigrationRequest) (*WorkspaceMigrationResponse, error) {
	if projectID == "" {
		return nil, errors.New("project ID is required")
	}
	if req == nil {
		return nil, errors.New("request is required")
	}
	path := "/api/v1/projects/" + url.PathEscape(projectID) + "/workspace-migrations"
	resp, err := s.c.post(ctx, path, req, nil)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode == http.StatusConflict {
		body, readErr := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if readErr != nil {
			return nil, fmt.Errorf("failed to read conflict response: %w", readErr)
		}
		var preflightErr WorkspaceMigrationPreflightError
		if json.Unmarshal(body, &preflightErr) == nil && (preflightErr.Code != "" || len(preflightErr.Preflight) > 0) {
			return nil, &preflightErr
		}
		// Fall back to standard APIError parsing for non-preflight 409 responses.
		resp.Body = io.NopCloser(bytes.NewReader(body))
		return nil, apiclient.CheckResponse(resp)
	}
	return apiclient.DecodeRequired[WorkspaceMigrationResponse](resp)
}

func (s *projectService) GetLatestWorkspaceMigration(ctx context.Context, projectID string) (*WorkspaceMigration, error) {
	if projectID == "" {
		return nil, errors.New("project ID is required")
	}
	path := "/api/v1/projects/" + url.PathEscape(projectID) + "/workspace-migrations/latest"
	resp, err := s.c.get(ctx, path, nil)
	if err != nil {
		return nil, err
	}
	env, err := apiclient.DecodeRequired[workspaceMigrationEnvelope](resp)
	if err != nil {
		return nil, err
	}
	if env.Migration == nil {
		return nil, errors.New("hub returned empty workspace migration response")
	}
	return env.Migration, nil
}

func (s *projectService) ReincarnateWorkspaceMigration(ctx context.Context, projectID, migrationID string, req *ReincarnateWorkspaceMigrationRequest) (*WorkspaceMigration, error) {
	if projectID == "" {
		return nil, errors.New("project ID is required")
	}
	if migrationID == "" {
		return nil, errors.New("migration ID is required")
	}
	if req == nil {
		return nil, errors.New("request is required")
	}
	path := "/api/v1/projects/" + url.PathEscape(projectID) + "/workspace-migrations/" + url.PathEscape(migrationID) + "/reincarnate"
	resp, err := s.c.post(ctx, path, req, nil)
	if err != nil {
		return nil, err
	}
	env, err := apiclient.DecodeRequired[workspaceMigrationEnvelope](resp)
	if err != nil {
		return nil, err
	}
	if env.Migration == nil {
		return nil, errors.New("hub returned empty workspace migration response")
	}
	return env.Migration, nil
}
