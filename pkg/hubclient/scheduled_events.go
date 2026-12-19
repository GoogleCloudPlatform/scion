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
	"fmt"
	"net/url"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/apiclient"
)

// ScheduledEventService handles scheduled event operations scoped to a project.
type ScheduledEventService interface {
	// Create creates a new scheduled event.
	Create(ctx context.Context, req *CreateScheduledEventRequest) (*ScheduledEvent, error)

	// Get retrieves a scheduled event by ID.
	Get(ctx context.Context, id string) (*ScheduledEvent, error)

	// GetOutput retrieves the captured output of an exec scheduled event.
	// Requires scheduled_event.read and live agent.attach on the target agent.
	GetOutput(ctx context.Context, id string) (*ExecOutput, error)

	// List returns scheduled events matching the filter criteria.
	List(ctx context.Context, opts *ListScheduledEventsOptions) (*ListScheduledEventsResponse, error)

	// Cancel cancels a pending scheduled event.
	Cancel(ctx context.Context, id string) error
}

// scheduledEventService is the implementation of ScheduledEventService.
type scheduledEventService struct {
	c         *client
	projectID string
}

func (s *scheduledEventService) basePath() string {
	return fmt.Sprintf("/api/v1/projects/%s/scheduled-events", url.PathEscape(s.projectID))
}

// CreateScheduledEventRequest is the client-side request for creating a scheduled event.
type CreateScheduledEventRequest struct {
	Name           string   `json:"name,omitempty"`
	EventType      string   `json:"eventType"`
	FireAt         string   `json:"fireAt,omitempty"`
	FireIn         string   `json:"fireIn,omitempty"`
	Payload        string   `json:"payload,omitempty"`
	AgentID        string   `json:"agentId,omitempty"`
	AgentName      string   `json:"agentName,omitempty"`
	Message        string   `json:"message,omitempty"`
	Interrupt      bool     `json:"interrupt,omitempty"`
	Plain          bool     `json:"plain,omitempty"`
	Wake           bool     `json:"wake,omitempty"`
	Template       string   `json:"template,omitempty"`
	Task           string   `json:"task,omitempty"`
	Branch         string   `json:"branch,omitempty"`
	Command        []string `json:"command,omitempty"`
	TimeoutSeconds int      `json:"timeoutSeconds,omitempty"`
	CaptureOutput  string   `json:"captureOutput,omitempty"`
}

// ExecSummary is the non-secret summary of a scheduled exec event's run.
type ExecSummary struct {
	Outcome      string     `json:"outcome"`
	ExitCode     *int       `json:"exitCode,omitempty"`
	DurationMS   *int64     `json:"durationMs,omitempty"`
	OutputBytes  *int64     `json:"outputBytes,omitempty"`
	CaptureMode  string     `json:"captureMode,omitempty"`
	OutputStatus string     `json:"outputStatus,omitempty"`
	StartedAt    time.Time  `json:"startedAt"`
	FinishedAt   *time.Time `json:"finishedAt,omitempty"`
}

// ExecOutput is the attach-gated captured output returned by
// GET /api/v1/projects/{projectId}/scheduled-events/{id}/output.
type ExecOutput struct {
	CaptureMode  string          `json:"captureMode"`
	OutputStatus string          `json:"outputStatus,omitempty"`
	Output       json.RawMessage `json:"output,omitempty"`
}

// ScheduledEvent represents a scheduled event returned by the Hub API.
type ScheduledEvent struct {
	ID              string       `json:"id"`
	ProjectID       string       `json:"projectId"`
	Name            string       `json:"name,omitempty"`
	EventType       string       `json:"eventType"`
	FireAt          time.Time    `json:"fireAt"`
	Payload         string       `json:"payload"`
	Status          string       `json:"status"`
	CreatedAt       time.Time    `json:"createdAt"`
	CreatedBy       string       `json:"createdBy"`
	FiredAt         *time.Time   `json:"firedAt,omitempty"`
	Error           string       `json:"error,omitempty"`
	ScheduleID      string       `json:"scheduleId,omitempty"`
	Manual          bool         `json:"manual,omitempty"`
	RetryCount      int          `json:"retryCount,omitempty"`
	NextRetryAt     *time.Time   `json:"nextRetryAt,omitempty"`
	RetryDeadlineAt *time.Time   `json:"retryDeadlineAt,omitempty"`
	FailureReason   string       `json:"failureReason,omitempty"`
	ExecSummary     *ExecSummary `json:"execSummary,omitempty"`
}

// ListScheduledEventsOptions configures scheduled event listing.
type ListScheduledEventsOptions struct {
	Status    string
	Group     string
	Sort      string
	EventType string
	Page      apiclient.PageOptions
}

// ListScheduledEventsResponse is the response from listing scheduled events.
type ListScheduledEventsResponse struct {
	Scope      string           `json:"scope,omitempty"`
	Events     []ScheduledEvent `json:"events"`
	NextCursor string           `json:"nextCursor,omitempty"`
	TotalCount int              `json:"totalCount,omitempty"`
	ServerTime time.Time        `json:"serverTime"`
}

// Create creates a new scheduled event.
func (s *scheduledEventService) Create(ctx context.Context, req *CreateScheduledEventRequest) (*ScheduledEvent, error) {
	resp, err := s.c.post(ctx, s.basePath(), req, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ScheduledEvent](resp)
}

// Get retrieves a scheduled event by ID.
func (s *scheduledEventService) Get(ctx context.Context, id string) (*ScheduledEvent, error) {
	resp, err := s.c.get(ctx, s.basePath()+"/"+url.PathEscape(id), nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ScheduledEvent](resp)
}

// GetOutput retrieves the captured output of an exec scheduled event.
func (s *scheduledEventService) GetOutput(ctx context.Context, id string) (*ExecOutput, error) {
	resp, err := s.c.get(ctx, s.basePath()+"/"+url.PathEscape(id)+"/output", nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ExecOutput](resp)
}

// List returns scheduled events matching the filter criteria.
func (s *scheduledEventService) List(ctx context.Context, opts *ListScheduledEventsOptions) (*ListScheduledEventsResponse, error) {
	query := url.Values{}
	if opts != nil {
		if opts.Status != "" {
			query.Set("status", opts.Status)
		}
		if opts.Group != "" {
			query.Set("group", opts.Group)
		}
		if opts.Sort != "" {
			query.Set("sort", opts.Sort)
		}
		if opts.EventType != "" {
			query.Set("eventType", opts.EventType)
		}
		opts.Page.ToQuery(query)
	}

	resp, err := s.c.getWithQuery(ctx, s.basePath(), query, nil)
	if err != nil {
		return nil, err
	}
	return apiclient.DecodeRequired[ListScheduledEventsResponse](resp)
}

// Cancel cancels a pending scheduled event.
func (s *scheduledEventService) Cancel(ctx context.Context, id string) error {
	resp, err := s.c.delete(ctx, s.basePath()+"/"+url.PathEscape(id), nil)
	if err != nil {
		return err
	}
	return apiclient.CheckResponse(resp)
}
