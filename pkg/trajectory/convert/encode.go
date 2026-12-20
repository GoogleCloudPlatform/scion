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

package convert

import (
	"encoding/json"
	"fmt"

	"github.com/GoogleCloudPlatform/scion/pkg/telemetrycontract"
	atifv18 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v1_8"
	atifv2 "github.com/GoogleCloudPlatform/scion/pkg/trajectory/atif/v2"
)

// UsageRecordLine is the JSONL stdout envelope for a usage_record line.
// It embeds telemetrycontract.UsageRecordInput so wire fields stay in lockstep
// with the L1 contract without duplication.
type UsageRecordLine struct {
	Type string `json:"type"`
	telemetrycontract.UsageRecordInput
}

// ATIFStepLine is the JSONL stdout envelope for an atif_step (v1.8) line.
type ATIFStepLine struct {
	Type      string        `json:"type"`
	SessionID string        `json:"session_id"`
	Step      *atifv18.Step `json:"step"`
}

// ATIFV2StepLine is the JSONL stdout envelope for an atif_v2_step (v2.0) line.
type ATIFV2StepLine struct {
	Type         string       `json:"type"`
	SessionID    string       `json:"session_id"`
	TrajectoryID string       `json:"trajectory_id"`
	Step         *atifv2.Step `json:"step"`
}

// SessionMetaLine is the JSONL stdout envelope for a v1.8 session_meta line.
type SessionMetaLine struct {
	Type               string         `json:"type"`
	SessionID          string         `json:"session_id"`
	NativeRelativePath string         `json:"native_relative_path"`
	Agent              atifv18.Agent  `json:"agent"`
	IsSubagent         bool           `json:"is_subagent"`
	ParentSessionID    *string        `json:"parent_session_id"`
	Stats              map[string]any `json:"stats,omitempty"`
}

// SessionMetaV2Line is the JSONL stdout envelope for a v2.0 session_meta line.
type SessionMetaV2Line struct {
	Type               string                         `json:"type"`
	SessionID          string                         `json:"session_id"`
	TrajectoryID       string                         `json:"trajectory_id"`
	NativeRelativePath string                         `json:"native_relative_path"`
	Agent              atifv2.AgentMetadata           `json:"agent"`
	Environments       []atifv2.EnvironmentDefinition `json:"environments,omitempty"`
	IsSubagent         bool                           `json:"is_subagent"`
	ParentSessionID    *string                        `json:"parent_session_id"`
	Stats              map[string]any                 `json:"stats,omitempty"`
}

// MarshalRecord encodes rec into its canonical JSONL wire envelope bytes
// (without a trailing newline). It returns (nil, nil) when the typed payload
// pointer for a known record type is nil.
func MarshalRecord(rec Record) ([]byte, error) {
	switch rec.Type {
	case RecordTypeUsage:
		if rec.Usage == nil {
			return nil, nil
		}
		return json.Marshal(UsageRecordLine{
			Type:             RecordTypeUsage,
			UsageRecordInput: *rec.Usage,
		})
	case RecordTypeATIFStep:
		if rec.ATIFStep == nil {
			return nil, nil
		}
		return json.Marshal(ATIFStepLine{
			Type:      RecordTypeATIFStep,
			SessionID: rec.SessionID,
			Step:      rec.ATIFStep,
		})
	case RecordTypeATIFV2Step:
		if rec.ATIFV2Step == nil {
			return nil, nil
		}
		return json.Marshal(ATIFV2StepLine{
			Type:         RecordTypeATIFV2Step,
			SessionID:    rec.SessionID,
			TrajectoryID: rec.TrajectoryID,
			Step:         rec.ATIFV2Step,
		})
	case RecordTypeSessionMeta:
		if rec.SessionMetaV2 != nil {
			m := rec.SessionMetaV2
			return json.Marshal(SessionMetaV2Line{
				Type:               RecordTypeSessionMeta,
				SessionID:          m.SessionID,
				TrajectoryID:       m.TrajectoryID,
				NativeRelativePath: m.NativeRelativePath,
				Agent:              m.Agent,
				Environments:       m.Environments,
				IsSubagent:         m.IsSubagent,
				ParentSessionID:    m.ParentSessionID,
				Stats:              m.Stats,
			})
		}
		if rec.SessionMeta == nil {
			return nil, nil
		}
		m := rec.SessionMeta
		return json.Marshal(SessionMetaLine{
			Type:               RecordTypeSessionMeta,
			SessionID:          m.SessionID,
			NativeRelativePath: m.NativeRelativePath,
			Agent:              m.Agent,
			IsSubagent:         m.IsSubagent,
			ParentSessionID:    m.ParentSessionID,
			Stats:              m.Stats,
		})
	default:
		return nil, fmt.Errorf("unknown converter record type %q", rec.Type)
	}
}

// ValidateRecordLine validates an encoded JSONL envelope line against the
// 1 MiB line cap, the matching L1 validator in pkg/telemetrycontract, and (for
// atif_step / atif_v2_step) the ATIF JSON Schema and step semantics.
func ValidateRecordLine(recordType string, line []byte, harness string, prevStepID int) error {
	if len(line) > telemetrycontract.MaxNormalizerLineBytes {
		return fmt.Errorf("%s line exceeds MaxNormalizerLineBytes (%d > %d)", recordType, len(line), telemetrycontract.MaxNormalizerLineBytes)
	}
	switch recordType {
	case RecordTypeUsage:
		_, _, err := telemetrycontract.ValidateUsageRecordLine(line, harness)
		return err
	case RecordTypeATIFStep:
		_, step, err := telemetrycontract.ValidateATIFStepLine(line, prevStepID)
		if err != nil {
			return err
		}
		return atifv18.ValidateStepJSON(step.Raw)
	case RecordTypeATIFV2Step:
		_, err := telemetrycontract.ValidateATIFV2StepLine(line, prevStepID)
		return err
	case RecordTypeSessionMeta:
		_, _, err := telemetrycontract.ValidateSessionMetaLine(line, harness)
		return err
	default:
		return fmt.Errorf("unknown converter record type %q", recordType)
	}
}

// ValidateRecordLineV2 validates an encoded interface_version 2 (ATIF-v2.0)
// JSONL envelope line against the 1 MiB line cap and the matching v2 L1
// validator in pkg/telemetrycontract.
func ValidateRecordLineV2(recordType string, line []byte, harness string, prevStepID int) error {
	if len(line) > telemetrycontract.MaxNormalizerLineBytes {
		return fmt.Errorf("%s line exceeds MaxNormalizerLineBytes (%d > %d)", recordType, len(line), telemetrycontract.MaxNormalizerLineBytes)
	}
	switch recordType {
	case RecordTypeUsage:
		_, _, err := telemetrycontract.ValidateUsageRecordLine(line, harness)
		return err
	case RecordTypeATIFV2Step:
		_, err := telemetrycontract.ValidateATIFV2StepLine(line, prevStepID)
		return err
	case RecordTypeSessionMeta:
		_, _, err := telemetrycontract.ValidateSessionMetaV2Line(line, harness)
		return err
	default:
		return fmt.Errorf("unknown v2 converter record type %q", recordType)
	}
}
