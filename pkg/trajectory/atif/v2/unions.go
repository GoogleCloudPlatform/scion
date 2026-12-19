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

// Package v2 provides Go types, streaming NDJSON codec, 4-step format
// detection, and strict/lenient JSON Schema + semantic validation for Harbor's
// ATIF-v2.0 (Agent Trajectory Interchange Format) specification.
//
//go:generate go run gen_types.go
package v2

import "encoding/json"

// AtifRecord is the universal ATIF v2.0 NDJSON line envelope covering all six
// record types: meta, event, session, trajectory, step, and extension.
//
// Exactly one payload pointer matching Type is populated on valid records.
// UnknownMetaFields holds unrecognized DocumentMeta fields preserved only by
// the lenient forward-compatible reader (never emitted by strict writers unless
// explicitly populated).
type AtifRecord struct {
	Type         string            `json:"type"`
	SessionID    *string           `json:"session_id,omitempty"`
	TrajectoryID *string           `json:"trajectory_id,omitempty"`
	Meta         *DocumentMeta     `json:"meta,omitempty"`
	Event        *TrajectoryEvent  `json:"event,omitempty"`
	Session      *Session          `json:"session,omitempty"`
	Trajectory   *Trajectory       `json:"trajectory,omitempty"`
	Step         *Step             `json:"step,omitempty"`
	Extension    *ExtensionPayload `json:"extension,omitempty"`

	// UnknownMetaFields preserves unknown DocumentMeta properties when parsed
	// by the lenient forward-compatible reader. It is not part of the strict
	// schema.
	UnknownMetaFields map[string]any `json:"-"`
}

// ContentPart represents the 8-variant ATIF v2.0 content union:
// text | reasoning | data | image | audio | video | document | action.
//
// In consolidated trajectories documents, Type is required. In streaming events
// documents, Type may be omitted and inferred from the populated payload key.
type ContentPart struct {
	Type           string                       `json:"type,omitempty"`
	Text           *string                      `json:"text,omitempty"`
	Reasoning      *ReasoningContent            `json:"reasoning,omitempty"`
	Data           map[string]any               `json:"data,omitempty"`
	Source         *MediaSource                 `json:"source,omitempty"`
	ActionID       *string                      `json:"action_id,omitempty"`
	ModifiedFields map[string]FieldModification `json:"modified_fields,omitempty"`
	Extensions     map[string]map[string]any    `json:"extensions,omitempty"`
}

// TextPart returns a consolidated text ContentPart.
func TextPart(text string) ContentPart {
	return ContentPart{Type: "text", Text: &text}
}

// ReasoningPart returns a consolidated reasoning ContentPart.
func ReasoningPart(r ReasoningContent) ContentPart {
	return ContentPart{Type: "reasoning", Reasoning: &r}
}

// DataPart returns a consolidated structured data ContentPart.
func DataPart(data map[string]any) ContentPart {
	return ContentPart{Type: "data", Data: data}
}

// MediaPart returns a consolidated media ContentPart (image, audio, video, or document).
func MediaPart(partType string, src MediaSource) ContentPart {
	return ContentPart{Type: partType, Source: &src}
}

// ActionPart returns an inline action marker ContentPart referencing actionID.
func ActionPart(actionID string) ContentPart {
	return ContentPart{Type: "action", ActionID: &actionID}
}

// EffectiveType returns Type if set, or infers the variant from the populated
// payload field when Type is omitted (as permitted in events mode).
func (p ContentPart) EffectiveType() string {
	if p.Type != "" {
		return p.Type
	}
	switch {
	case p.Text != nil:
		return "text"
	case p.Reasoning != nil:
		return "reasoning"
	case p.Data != nil:
		return "data"
	case p.ActionID != nil:
		return "action"
	case p.Source != nil:
		return "media"
	default:
		return ""
	}
}

// MarshalJSON preserves an empty "data":{} object whenever Type == "data" or
// Data is non-nil (Go's json omitempty otherwise drops empty maps).
func (p ContentPart) MarshalJSON() ([]byte, error) {
	type contentPartWire struct {
		Type           string                       `json:"type,omitempty"`
		Text           *string                      `json:"text,omitempty"`
		Reasoning      *ReasoningContent            `json:"reasoning,omitempty"`
		Data           *map[string]any              `json:"data,omitempty"`
		Source         *MediaSource                 `json:"source,omitempty"`
		ActionID       *string                      `json:"action_id,omitempty"`
		ModifiedFields map[string]FieldModification `json:"modified_fields,omitempty"`
		Extensions     map[string]map[string]any    `json:"extensions,omitempty"`
	}
	w := contentPartWire{
		Type:           p.Type,
		Text:           p.Text,
		Reasoning:      p.Reasoning,
		Source:         p.Source,
		ActionID:       p.ActionID,
		ModifiedFields: p.ModifiedFields,
		Extensions:     p.Extensions,
	}
	if p.Data != nil || p.Type == "data" {
		d := p.Data
		if d == nil {
			d = map[string]any{}
		}
		w.Data = &d
	}
	return json.Marshal(w)
}

// OutputContentPart represents the 7-variant Action.output content union:
// text | reasoning | data | image | audio | video | document (excludes action).
type OutputContentPart struct {
	Type           string                       `json:"type,omitempty"`
	Text           *string                      `json:"text,omitempty"`
	Reasoning      *ReasoningContent            `json:"reasoning,omitempty"`
	Data           map[string]any               `json:"data,omitempty"`
	Source         *MediaSource                 `json:"source,omitempty"`
	ModifiedFields map[string]FieldModification `json:"modified_fields,omitempty"`
	Extensions     map[string]map[string]any    `json:"extensions,omitempty"`
}

// OutputTextPart returns a consolidated text OutputContentPart.
func OutputTextPart(text string) OutputContentPart {
	return OutputContentPart{Type: "text", Text: &text}
}

// OutputDataPart returns a consolidated structured data OutputContentPart.
func OutputDataPart(data map[string]any) OutputContentPart {
	return OutputContentPart{Type: "data", Data: data}
}

// MarshalJSON preserves an empty "data":{} object whenever Type == "data" or
// Data is non-nil (Go's json omitempty otherwise drops empty maps).
func (p OutputContentPart) MarshalJSON() ([]byte, error) {
	type outputContentPartWire struct {
		Type           string                       `json:"type,omitempty"`
		Text           *string                      `json:"text,omitempty"`
		Reasoning      *ReasoningContent            `json:"reasoning,omitempty"`
		Data           *map[string]any              `json:"data,omitempty"`
		Source         *MediaSource                 `json:"source,omitempty"`
		ModifiedFields map[string]FieldModification `json:"modified_fields,omitempty"`
		Extensions     map[string]map[string]any    `json:"extensions,omitempty"`
	}
	w := outputContentPartWire{
		Type:           p.Type,
		Text:           p.Text,
		Reasoning:      p.Reasoning,
		Source:         p.Source,
		ModifiedFields: p.ModifiedFields,
		Extensions:     p.Extensions,
	}
	if p.Data != nil || p.Type == "data" {
		d := p.Data
		if d == nil {
			d = map[string]any{}
		}
		w.Data = &d
	}
	return json.Marshal(w)
}

// BlobReference references an external or content-addressed binary/text blob.
// At least one of Digest (urn:sha256:<64-hex>) or URI must be non-empty.
type BlobReference struct {
	Digest    *string `json:"digest,omitempty"`
	URI       *string `json:"uri,omitempty"`
	MediaType string  `json:"media_type"`
	SizeBytes *int64  `json:"size_bytes,omitempty"`
	Filename  *string `json:"filename,omitempty"`
}

// MediaSource references an image, audio, video, or document media asset.
// Extends BlobReference with optional DurationSec for audio/video assets.
type MediaSource struct {
	Digest      *string  `json:"digest,omitempty"`
	URI         *string  `json:"uri,omitempty"`
	MediaType   string   `json:"media_type"`
	SizeBytes   *int64   `json:"size_bytes,omitempty"`
	Filename    *string  `json:"filename,omitempty"`
	DurationSec *float64 `json:"duration_sec,omitempty"`
}

// FieldModification records truncation and/or redaction applied to a specific
// field path in a modified_fields map. At least one of Truncation, Redactions,
// or Extensions must be populated.
type FieldModification struct {
	Truncation *TruncationInfo           `json:"truncation,omitempty"`
	Redactions []RedactionInfo           `json:"redactions,omitempty"`
	Extensions map[string]map[string]any `json:"extensions,omitempty"`
}

// CanonicalAction represents the 28-variant ATIF v2.0 Action.canonical union
// plus orthogonal MCP provenance.
//
// In consolidated trajectories documents (CanonicalActionStrict), Type is
// required and must match the populated variant (or "mcp_tool" when only MCP
// is populated). In streaming events documents (CanonicalActionPartial), Type
// and inner required fields may be omitted for incremental updates.
type CanonicalAction struct {
	Type              string                      `json:"type,omitempty"`
	Reason            *string                     `json:"reason,omitempty"`
	MCP               *CanonicalMcpProvenance     `json:"mcp,omitempty"`
	Multi             *CanonicalMultiAction       `json:"multi,omitempty"`
	Subagent          *CanonicalSubagent          `json:"subagent,omitempty"`
	MessageSend       *CanonicalMessageSend       `json:"message_send,omitempty"`
	MessageRead       *CanonicalMessageRead       `json:"message_read,omitempty"`
	Elicitation       *CanonicalElicitation       `json:"elicitation,omitempty"`
	Timer             *CanonicalTimer             `json:"timer,omitempty"`
	SyntheticContext  *CanonicalSyntheticContext  `json:"synthetic_context,omitempty"`
	TaskStatus        *CanonicalTaskStatus        `json:"task_status,omitempty"`
	TaskList          *CanonicalTaskList          `json:"task_list,omitempty"`
	TaskStop          *CanonicalTaskStop          `json:"task_stop,omitempty"`
	ShellCommand      *CanonicalShellCommand      `json:"shell_command,omitempty"`
	ShellSendInput    *CanonicalShellSendInput    `json:"shell_send_input,omitempty"`
	ScriptExec        *CanonicalScriptExec        `json:"script_exec,omitempty"`
	FileRead          *CanonicalFileRead          `json:"file_read,omitempty"`
	FileWrite         *CanonicalFileWrite         `json:"file_write,omitempty"`
	FileSearch        *CanonicalFileSearch        `json:"file_search,omitempty"`
	FileList          *CanonicalFileList          `json:"file_list,omitempty"`
	FileMove          *CanonicalFileMove          `json:"file_move,omitempty"`
	FileDelete        *CanonicalFileDelete        `json:"file_delete,omitempty"`
	Search            *CanonicalSearch            `json:"search,omitempty"`
	WebFetch          *CanonicalWebFetch          `json:"web_fetch,omitempty"`
	SkillActivate     *CanonicalSkillActivate     `json:"skill_activate,omitempty"`
	SkillReference    *CanonicalSkillReference    `json:"skill_reference,omitempty"`
	SkillScript       *CanonicalSkillScript       `json:"skill_script,omitempty"`
	GenerateMedia     *CanonicalGenerateMedia     `json:"generate_media,omitempty"`
	Extension         *CanonicalExtension         `json:"extension,omitempty"`
	ResourceDiscovery *CanonicalResourceDiscovery `json:"resource_discovery,omitempty"`
	Extensions        map[string]map[string]any   `json:"extensions,omitempty"`
}

// EffectiveType returns Type if set, or infers the canonical action type from
// the populated variant field.
func (c CanonicalAction) EffectiveType() string {
	if c.Type != "" {
		return c.Type
	}
	switch {
	case c.Multi != nil:
		return "multi"
	case c.Subagent != nil:
		return "subagent"
	case c.MessageSend != nil:
		return "message_send"
	case c.MessageRead != nil:
		return "message_read"
	case c.Elicitation != nil:
		return "elicitation"
	case c.Timer != nil:
		return "timer"
	case c.SyntheticContext != nil:
		return "synthetic_context"
	case c.TaskStatus != nil:
		return "task_status"
	case c.TaskList != nil:
		return "task_list"
	case c.TaskStop != nil:
		return "task_stop"
	case c.ShellCommand != nil:
		return "shell_command"
	case c.ShellSendInput != nil:
		return "shell_send_input"
	case c.ScriptExec != nil:
		return "script_exec"
	case c.FileRead != nil:
		return "file_read"
	case c.FileWrite != nil:
		return "file_write"
	case c.FileSearch != nil:
		return "file_search"
	case c.FileList != nil:
		return "file_list"
	case c.FileMove != nil:
		return "file_move"
	case c.FileDelete != nil:
		return "file_delete"
	case c.Search != nil:
		return "search"
	case c.WebFetch != nil:
		return "web_fetch"
	case c.SkillActivate != nil:
		return "skill_activate"
	case c.SkillReference != nil:
		return "skill_reference"
	case c.SkillScript != nil:
		return "skill_script"
	case c.GenerateMedia != nil:
		return "generate_media"
	case c.Extension != nil:
		return "extension"
	case c.ResourceDiscovery != nil:
		return "resource_discovery"
	case c.MCP != nil:
		return "mcp_tool"
	default:
		return ""
	}
}
