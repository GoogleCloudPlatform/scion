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

// Package lifecycle holds pure, store-free projection and event-building logic
// for the built-in agent_lifecycle trigger source (ptone/scion#8606).
package lifecycle

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strconv"
	"strings"
	"time"
)

// SourceKind is the registered trigger source kind for agent lifecycle events.
const SourceKind = "agent_lifecycle"

// MaxCauseDepth is the maximum causal chain depth emitted to triggers.
// Rows with Cause.Depth > MaxCauseDepth are skipped at tee time.
const MaxCauseDepth = 3

// TriggerCause mirrors lifecycleevents.TriggerCause for store-free decoding.
type TriggerCause struct {
	TriggerID string `json:"trigger_id"`
	FireID    string `json:"fire_id"`
	Depth     int    `json:"depth"`
}

// TriggerExt mirrors lifecycleevents.TriggerExt for store-free decoding.
type TriggerExt struct {
	Version          int           `json:"v"`
	Stage            string        `json:"stage,omitempty"`
	ProjectID        string        `json:"project_id,omitempty"`
	Transition       string        `json:"transition,omitempty"`
	StopKind         string        `json:"stop_kind,omitempty"`
	Activity         string        `json:"activity,omitempty"`
	PreviousActivity string        `json:"previous_activity,omitempty"`
	DeleteMode       string        `json:"delete_mode,omitempty"`
	ErrorCode        string        `json:"error_code,omitempty"`
	Cause            *TriggerCause `json:"cause,omitempty"`
}

// AgentProjection carries only the closed-set, content-free agent metadata
// permitted on agent_lifecycle trigger events (A5). Free-text fields such as
// display name, status message, env, and config values are excluded by type.
type AgentProjection struct {
	Slug          string
	Template      string
	ParentAgentID string
	Labels        map[string]string
}

// BuildInput supplies one leased outbox row's fields and optional best-effort
// agent metadata for BuildEvent.
type BuildInput struct {
	EventID    string
	AgentID    string
	CreatedAt  time.Time
	Payload    []byte
	TriggerExt []byte
	Agent      *AgentProjection
}

// BuiltEvent is the store-free projection of an agent_lifecycle trigger event.
type BuiltEvent struct {
	ProjectID  string
	SourceKind string
	SourceID   string
	Type       string
	Subject    string
	DedupKey   string
	OccurredAt time.Time
	Attributes map[string]string
	Lists      map[string][]string
}

// ParseTriggerExt decodes trigger_ext JSON bytes.
func ParseTriggerExt(raw []byte) (TriggerExt, error) {
	if len(raw) == 0 {
		return TriggerExt{}, nil
	}
	var ext TriggerExt
	if err := json.Unmarshal(raw, &ext); err != nil {
		return TriggerExt{}, fmt.Errorf("lifecycle trigger: decode trigger_ext: %w", err)
	}
	return ext, nil
}

// BuildEvent builds a content-free agent_lifecycle trigger event from an outbox
// row. It returns (ev, false, nil) when the row is telemetry-only (empty
// trigger_ext or empty stage) or exceeds MaxCauseDepth.
func BuildEvent(in BuildInput) (BuiltEvent, bool, error) {
	if len(in.TriggerExt) == 0 {
		return BuiltEvent{}, false, nil
	}
	ext, err := ParseTriggerExt(in.TriggerExt)
	if err != nil {
		return BuiltEvent{}, false, err
	}
	stage := strings.TrimSpace(ext.Stage)
	if stage == "" {
		return BuiltEvent{}, false, nil
	}
	if ext.Cause != nil && ext.Cause.Depth > MaxCauseDepth {
		return BuiltEvent{}, false, nil
	}
	eventID := strings.TrimSpace(in.EventID)
	agentID := strings.TrimSpace(in.AgentID)
	if eventID == "" || agentID == "" {
		return BuiltEvent{}, false, errors.New("lifecycle trigger: event_id and agent_id are required")
	}

	projectID := strings.TrimSpace(ext.ProjectID)
	occurredAt := in.CreatedAt.UTC()
	if len(in.Payload) > 0 {
		var env struct {
			ProjectID string `json:"project_id"`
			EventTS   string `json:"event_ts"`
		}
		if json.Unmarshal(in.Payload, &env) == nil {
			if projectID == "" {
				projectID = strings.TrimSpace(env.ProjectID)
			}
			if env.EventTS != "" {
				if parsed, pErr := time.Parse(time.RFC3339Nano, env.EventTS); pErr == nil {
					occurredAt = parsed.UTC()
				}
			}
		}
	}
	if projectID == "" {
		return BuiltEvent{}, false, errors.New("lifecycle trigger: project_id is required")
	}

	attrs := map[string]string{
		"agent_id": agentID,
		"stage":    stage,
	}
	setIfNonEmpty(attrs, "transition", ext.Transition)
	setIfNonEmpty(attrs, "stop_kind", ext.StopKind)
	setIfNonEmpty(attrs, "activity", ext.Activity)
	setIfNonEmpty(attrs, "previous_activity", ext.PreviousActivity)
	setIfNonEmpty(attrs, "delete_mode", ext.DeleteMode)
	setIfNonEmpty(attrs, "error_code", ext.ErrorCode)
	if ext.Cause != nil {
		setIfNonEmpty(attrs, "cause_trigger_id", ext.Cause.TriggerID)
		setIfNonEmpty(attrs, "cause_fire_id", ext.Cause.FireID)
		if ext.Cause.Depth > 0 {
			attrs["cause_depth"] = strconv.Itoa(ext.Cause.Depth)
		}
	}
	if in.Agent != nil {
		setIfNonEmpty(attrs, "agent_slug", in.Agent.Slug)
		setIfNonEmpty(attrs, "template", in.Agent.Template)
		setIfNonEmpty(attrs, "parent_agent_id", in.Agent.ParentAgentID)
	}

	lists := map[string][]string{}
	if in.Agent != nil && len(in.Agent.Labels) > 0 {
		labels := make([]string, 0, len(in.Agent.Labels))
		for k, v := range in.Agent.Labels {
			k = strings.TrimSpace(k)
			if k == "" {
				continue
			}
			labels = append(labels, k+"="+v)
		}
		sort.Strings(labels)
		if len(labels) > 0 {
			lists["labels"] = labels
		}
	}

	return BuiltEvent{
		ProjectID:  projectID,
		SourceKind: SourceKind,
		SourceID:   projectID,
		Type:       "agent." + stage,
		Subject:    "agent:" + agentID,
		DedupKey:   eventID,
		OccurredAt: occurredAt,
		Attributes: attrs,
		Lists:      lists,
	}, true, nil
}

func setIfNonEmpty(m map[string]string, k, v string) {
	if s := strings.TrimSpace(v); s != "" {
		m[k] = s
	}
}
