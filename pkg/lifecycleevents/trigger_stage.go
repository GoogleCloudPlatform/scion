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

package lifecycleevents

import (
	"encoding/json"
	"fmt"
	"time"

	"github.com/GoogleCloudPlatform/scion/pkg/agent/state"
	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
)

// Trigger stage names emitted by the agent_lifecycle trigger source
// (ptone/scion#8606).
const (
	TriggerStageCreated   = "created"
	TriggerStageStarted   = "started"
	TriggerStageResumed   = "resumed"
	TriggerStageSuspended = "suspended"
	TriggerStageStopped   = "stopped"
	TriggerStageErrored   = "errored"
	TriggerStageStalled   = "stalled"
	TriggerStageDeleted   = "deleted"
)

// AttributionWindow is the lookback window used when attributing a lifecycle
// transition to the most recent fired trigger targeting that agent.
const AttributionWindow = 10 * time.Minute

// MaxTriggerCauseDepth is the maximum causal chain depth emitted to triggers.
// Outbox rows with Cause.Depth > MaxTriggerCauseDepth are skipped by the tee
// while telemetry delivery continues unaffected.
const MaxTriggerCauseDepth = 3

// TriggerExtVersion is the wire schema version of agent_lifecycle_outbox.trigger_ext.
const TriggerExtVersion = 1

// TriggerCause records the trigger fire that caused an agent transition.
type TriggerCause struct {
	TriggerID string `json:"trigger_id"`
	FireID    string `json:"fire_id"`
	Depth     int    `json:"depth"`
}

// TriggerExt is the optional sidecar JSON stored in
// agent_lifecycle_outbox.trigger_ext when hub.lifecycle_triggers is enabled.
// An empty Stage means telemetry-only; the drainer tee skips the row.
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

// DeriveTriggerStage maps a planned lifecycle transition (and the effective
// prior row phase) to its operational trigger stage, or "" when the transition
// does not produce a trigger event.
func DeriveTriggerStage(p Planned, beforePhase string) string {
	switch p.Transition {
	case telemetrycontract.TransitionCreated:
		return TriggerStageCreated
	case telemetrycontract.TransitionStarted:
		if beforePhase == string(state.PhaseSuspended) {
			return TriggerStageResumed
		}
		return TriggerStageStarted
	case telemetrycontract.TransitionStopped:
		switch p.StopKind {
		case telemetrycontract.StopKindStopped, telemetrycontract.StopKindSuperseded:
			return TriggerStageStopped
		case telemetrycontract.StopKindSuspended:
			return TriggerStageSuspended
		case telemetrycontract.StopKindError:
			return TriggerStageErrored
		default:
			return ""
		}
	case telemetrycontract.TransitionHalted:
		return TriggerStageStopped
	case telemetrycontract.TransitionLaunchFailed:
		return TriggerStageErrored
	case telemetrycontract.TransitionActivityChanged:
		if p.Activity == string(state.ActivityStalled) {
			return TriggerStageStalled
		}
		return ""
	case telemetrycontract.TransitionDeleted:
		return TriggerStageDeleted
	default:
		return ""
	}
}

// MarshalTriggerExt serializes ext as compact JSON for storage in trigger_ext.
func MarshalTriggerExt(ext TriggerExt) ([]byte, error) {
	if ext.Version == 0 {
		ext.Version = TriggerExtVersion
	}
	b, err := json.Marshal(ext)
	if err != nil {
		return nil, fmt.Errorf("lifecycleevents: marshal trigger_ext: %w", err)
	}
	return b, nil
}

// UnmarshalTriggerExt parses trigger_ext bytes. Empty input returns a zero
// TriggerExt and nil error.
func UnmarshalTriggerExt(raw []byte) (TriggerExt, error) {
	if len(raw) == 0 {
		return TriggerExt{}, nil
	}
	var ext TriggerExt
	if err := json.Unmarshal(raw, &ext); err != nil {
		return TriggerExt{}, fmt.Errorf("lifecycleevents: unmarshal trigger_ext: %w", err)
	}
	return ext, nil
}
