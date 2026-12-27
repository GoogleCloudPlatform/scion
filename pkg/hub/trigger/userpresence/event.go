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

// Package userpresence holds pure, store-free projection and event-building
// logic for the built-in user_presence trigger source (ptone/scion#12774).
package userpresence

import (
	"errors"
	"fmt"
	"strings"
	"time"
)

// SourceKind is the registered trigger source kind for user presence edge events.
const SourceKind = "user_presence"

// Canonical debounced edge values and trigger event types.
const (
	EdgeOnline  = "online"
	EdgeOffline = "offline"

	EventTypeOnline  = "user_presence.online"
	EventTypeOffline = "user_presence.offline"
)

// BuildInput supplies the minimal, content-free fields required to construct
// one user_presence trigger event for a single project.
type BuildInput struct {
	ProjectID  string
	UserID     string
	Edge       string
	EdgeSeq    int64
	OccurredAt time.Time
}

// BuiltEvent is the store-free, closed-set projection of a user_presence
// trigger edge event. Attributes strictly contain only user_id, edge,
// previous_state, and current_state (SEC-8).
type BuiltEvent struct {
	ProjectID  string            `json:"projectId"`
	SourceKind string            `json:"sourceKind"`
	SourceID   string            `json:"sourceId"`
	Type       string            `json:"type"`
	Subject    string            `json:"subject"`
	DedupKey   string            `json:"dedupKey"`
	OccurredAt time.Time         `json:"occurredAt"`
	Attributes map[string]string `json:"attributes"`
}

// BuildEvent builds a content-free, edge-only user_presence trigger event.
func BuildEvent(in BuildInput) (BuiltEvent, error) {
	projectID := strings.TrimSpace(in.ProjectID)
	userID := strings.TrimSpace(in.UserID)
	if projectID == "" {
		return BuiltEvent{}, errors.New("presence trigger: project_id is required")
	}
	if userID == "" {
		return BuiltEvent{}, errors.New("presence trigger: user_id is required")
	}
	if in.EdgeSeq <= 0 {
		return BuiltEvent{}, errors.New("presence trigger: edge_seq must be positive")
	}

	var (
		eventType string
		prevState string
		currState string
	)
	switch strings.TrimSpace(in.Edge) {
	case EdgeOnline:
		eventType = EventTypeOnline
		prevState = EdgeOffline
		currState = EdgeOnline
	case EdgeOffline:
		eventType = EventTypeOffline
		prevState = EdgeOnline
		currState = EdgeOffline
	default:
		return BuiltEvent{}, fmt.Errorf("presence trigger: unsupported edge %q", in.Edge)
	}

	occurredAt := in.OccurredAt.UTC()
	if occurredAt.IsZero() {
		occurredAt = time.Now().UTC()
	}

	return BuiltEvent{
		ProjectID:  projectID,
		SourceKind: SourceKind,
		SourceID:   projectID,
		Type:       eventType,
		Subject:    "user:" + userID,
		DedupKey:   fmt.Sprintf("user_presence:%s:%s:%d", projectID, userID, in.EdgeSeq),
		OccurredAt: occurredAt,
		Attributes: map[string]string{
			"user_id":        userID,
			"edge":           currState,
			"previous_state": prevState,
			"current_state":  currState,
		},
	}, nil
}
